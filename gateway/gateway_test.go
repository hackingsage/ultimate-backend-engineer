package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCopy is a ledger that does what the test says, and counts what it receives.
type fakeCopy struct {
	*httptest.Server
	received atomic.Int64
}

func newFakeCopy(t *testing.T, h http.HandlerFunc) *fakeCopy {
	t.Helper()
	f := &fakeCopy{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.received.Add(1)
		io.Copy(io.Discard, r.Body)
		h(w, r)
	}))
	t.Cleanup(func() { f.CloseClientConnections(); f.Close() })
	return f
}

func says(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprintf(w, "status %d", status)
	}
}

// breaksOff reads the request and closes the connection: it may have done the work, and nobody will ever know.
func breaksOff(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// freezes accepts the request and says nothing until the caller gives up.
func freezes(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// nobody is an address where no connection can be made.
func nobody(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return "http://" + ln.Addr().String()
}

func newTestGateway(t *testing.T, change func(*config), copies ...string) *gateway {
	t.Helper()
	plenty := rate{1e9, 1e9}
	c := config{Listen: "127.0.0.1:0", Admin: "127.0.0.1:0", Limits: limitsConfig{Address: plenty, Login: plenty, Token: plenty},
		Routes: []routeConfig{{Prefix: "/v1/", Copies: copies, TryTimeout: duration{300 * time.Millisecond}, TotalTimeout: duration{900 * time.Millisecond},
			LoginPaths: []string{"POST /v1/sessions"}}}}
	if change != nil {
		change(&c)
	}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
	g, err := newGateway(c, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if g.cache == nil && os.Getenv("TEST_CACHE") != "" { // runs all the other tests with a cache, too
		g.cache = patient(testCache("", newFakeCache(t).addr))
	}
	return g
}

func ask(g http.Handler, method, path, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(`{"a":1}`))
	if method == "GET" {
		r = httptest.NewRequest(method, path, nil)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func problemCode(w *httptest.ResponseRecorder) string {
	var p problem
	json.Unmarshal(w.Body.Bytes(), &p)
	return p.Code
}

// ANCHOR: retry_table
func TestRetryRules(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		method, key string
		sick        http.HandlerFunc // nil: no connection is possible
		healthyGets int64            // how many requests the healthy copy receives
		status      int
	}{
		{"read, connection refused", "GET", "", nil, 1, 200},
		{"read, breaks off", "GET", "", breaksOff, 1, 200},
		{"read, frozen", "GET", "", freezes, 1, 200},
		{"read, 503", "GET", "", says(503), 1, 200},
		{"read, 502", "GET", "", says(502), 1, 200},
		{"read, 504", "GET", "", says(504), 1, 200},
		{"read, 500 is an answer", "GET", "", says(500), 0, 500},
		{"read, 404 is an answer", "GET", "", says(404), 0, 404},
		{"read, 429 is an answer", "GET", "", says(429), 0, 429},
		{"with a key, breaks off", "POST", "k", breaksOff, 1, 200},
		{"with a key, frozen", "POST", "k", freezes, 1, 200},
		{"with a key, 503", "POST", "k", says(503), 1, 200},
		{"without a key, refused: it can't have arrived", "POST", "", nil, 1, 200},
		{"without a key, breaks off", "POST", "", breaksOff, 0, 502},
		{"without a key, frozen", "POST", "", freezes, 0, 504},
		{"without a key, 503", "POST", "", says(503), 0, 503},
		{"delete, breaks off", "DELETE", "", breaksOff, 0, 502},
		{"delete, refused", "DELETE", "", nil, 1, 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			healthy := newFakeCopy(t, says(200))
			address := nobody(t)
			var sick *fakeCopy
			if c.sick != nil {
				sick = newFakeCopy(t, c.sick)
				address = sick.URL
			}
			// Which copy comes first is random, so ask until the sick one was asked.
			for range 100 {
				g := newTestGateway(t, nil, address, healthy.URL)
				before := healthy.received.Load()
				w := ask(g, c.method, "/v1/x", c.key)
				if g.metrics.get(`gateway_tries_total{copy="`+address+`"`) == 0 {
					continue
				}
				if got := healthy.received.Load() - before; got != c.healthyGets || w.Code != c.status {
					t.Errorf("the healthy copy got %d requests, want %d; the client got %d, want %d: %s", got, c.healthyGets, w.Code, c.status, w.Body)
				}
				if sick != nil && sick.received.Load() != 1 {
					t.Errorf("the sick copy got %d requests, want 1", sick.received.Load())
				}
				return
			}
			t.Fatal("the sick copy was never asked")
		})
	}
}

// ANCHOR_END: retry_table

func TestHonestErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, key string
		sick      string
		status    int
		code      string
		says      string
	}{
		{"nothing arrived", "", nobody(t), 502, "unreachable", "was not sent"},
		{"may have worked", "", newFakeCopy(t, breaksOff).URL, 502, "copy_failed", "may have worked"},
		{"may have worked, slowly", "", newFakeCopy(t, freezes).URL, 504, "copy_timeout", "may have worked"},
		{"safe to repeat", "k", newFakeCopy(t, breaksOff).URL, 502, "copy_failed", "safe to send it again"},
	} {
		w := ask(newTestGateway(t, nil, c.sick), "POST", "/v1/x", c.key)
		if w.Code != c.status || problemCode(w) != c.code || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
}

// ANCHOR: budget_test
func TestRetryBudget(t *testing.T) {
	t.Parallel()
	a, b, c := newFakeCopy(t, says(503)), newFakeCopy(t, says(503)), newFakeCopy(t, says(503))
	g := newTestGateway(t, nil, a.URL, b.URL, c.URL)
	urls, _ := g.routes[0].cfg.urls()
	const requests = 2000
	for range requests {
		g.routes[0].pool = newPool(urls, 100, time.Now) // a fresh breaker each time, so that only the budget holds back
		ask(g, "GET", "/v1/x", "")
	}
	got := a.received.Load() + b.received.Load() + c.received.Load()
	if most := int64(requests*1.1 + retryReserve + 1); got > most || got < requests {
		t.Errorf("%d requests became %d, want at most %d", requests, got, most)
	}
}

// ANCHOR_END: budget_test

func TestNoCopyLeft(t *testing.T) {
	t.Parallel()
	sick := newFakeCopy(t, says(503))
	g := newTestGateway(t, nil, sick.URL)
	for range 5 {
		ask(g, "GET", "/v1/x", "")
	}
	start := time.Now()
	w := ask(g, "GET", "/v1/x", "")
	if w.Code != 503 || problemCode(w) != "no_copy" || w.Header().Get("Retry-After") == "" || time.Since(start) > 100*time.Millisecond || sick.received.Load() != 5 {
		t.Errorf("%d %s after %v, %d requests", w.Code, w.Body, time.Since(start), sick.received.Load())
	}
}

func TestClientHangsUp(t *testing.T) {
	t.Parallel()
	arrived, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	slow := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-r.Context().Done()
		ended <- struct{}{}
	})
	g := newTestGateway(t, func(c *config) {
		c.Routes[0].TryTimeout.Duration, c.Routes[0].TotalTimeout.Duration = 5*time.Second, 9*time.Second
	}, slow.URL)
	for range 6 { // more often than the breaker allows failures
		ctx, hangUp := context.WithCancel(context.Background())
		go func() { <-arrived; hangUp() }()
		g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/v1/x", nil))
		select {
		case <-ended:
		case <-time.After(2 * time.Second):
			t.Fatal("the copy goes on working for nobody")
		}
	}
	if s := g.routes[0].pool.states()[0]; s.State != "ok" || s.InFlight != 0 {
		t.Errorf("impatient clients were held against the copy: %+v", s)
	}
}

func TestOnlyTheRoutes(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, says(200))
	g := newTestGateway(t, nil, copy.URL)
	for _, path := range []string{"/metrics", "/", "/v1", "/v2/x", "/v1/../metrics", "/v1/%2e%2e/metrics", "/v1/..%2fmetrics", "/v1/x/./y", "/v1//x", "/v1/a%2f..%2f..%2fmetrics"} {
		if w := ask(g, "GET", path, ""); w.Code != 404 && w.Code != 400 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	for _, method := range []string{"TRACE", "CONNECT"} {
		if w := ask(g, method, "/v1/x", ""); w.Code != 405 {
			t.Errorf("%s: %d", method, w.Code)
		}
	}
	if n := copy.received.Load(); n != 0 {
		t.Errorf("%d of them arrived", n)
	}
	for _, path := range []string{"/v1/x", "/v1/x/", "/v1/", "/v1/a%20b?q=/../x"} {
		if w := ask(g, "GET", path, ""); w.Code != 200 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, says(200))
	g := newTestGateway(t, nil, copy.URL)
	r := httptest.NewRequest("POST", "/v1/x", strings.NewReader(strings.Repeat("x", 64<<10+1)))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 413 || problemCode(w) != "body_too_large" || copy.received.Load() != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, says(200))
	few := rate{PerMinute: 60, Burst: 3}
	send := func(g *gateway, method, path, from, token, forged string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = from + ":1234"
		r.Header.Set("X-Forwarded-For", forged)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		name   string
		change func(*config)
		try    func(g *gateway, i int) *httptest.ResponseRecorder
		other  func(g *gateway) *httptest.ResponseRecorder // isn't affected
	}{
		{"address, with a new forged address and a new token each time", func(c *config) { c.Limits.Address = few },
			func(g *gateway, i int) *httptest.ResponseRecorder {
				return send(g, "GET", "/v1/x", "10.0.0.1", "t"+strconv.Itoa(i), "1.1.1."+strconv.Itoa(i))
			},
			func(g *gateway) *httptest.ResponseRecorder { return send(g, "GET", "/v1/x", "10.0.0.2", "", "") }},
		{"login", func(c *config) { c.Limits.Login = few },
			func(g *gateway, i int) *httptest.ResponseRecorder {
				return send(g, "POST", "/v1/sessions", "10.0.0.1", "", "")
			},
			func(g *gateway) *httptest.ResponseRecorder { return send(g, "GET", "/v1/sessions", "10.0.0.1", "", "") }},
		{"token, from a new address each time", func(c *config) { c.Limits.Token = few },
			func(g *gateway, i int) *httptest.ResponseRecorder {
				return send(g, "GET", "/v1/x", "10.0.0."+strconv.Itoa(i), "t", "")
			},
			func(g *gateway) *httptest.ResponseRecorder { return send(g, "GET", "/v1/x", "10.0.0.1", "other", "") }},
	} {
		g := newTestGateway(t, c.change, copy.URL)
		for i := range 4 {
			w := c.try(g, i)
			if i < 3 && w.Code != 200 || i == 3 && (w.Code != 429 || problemCode(w) != "too_many_requests" || w.Header().Get("Retry-After") != "1") {
				t.Errorf("%s, request %d: %d %s, Retry-After %q", c.name, i+1, w.Code, w.Body, w.Header().Get("Retry-After"))
			}
		}
		if w := c.other(g); w.Code != 200 {
			t.Errorf("%s: somebody else got %d", c.name, w.Code)
		}
	}
}

// A copy that breaks off in the middle of a long answer. The client must notice.
func TestBrokenAnswerLooksBroken(t *testing.T) {
	t.Parallel()
	for _, status := range []int{200, 503} {
		copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write(make([]byte, 200<<10)) // more than the gateway holds back
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		front := httptest.NewServer(newTestGateway(t, nil, copy.URL))
		defer front.Close()
		resp, err := http.Get(front.URL + "/v1/x")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if n, err := io.Copy(io.Discard, resp.Body); err == nil {
			t.Errorf("status %d: the client got %d bytes and thinks that's all", status, n)
		}
	}
}

func TestRequestIDReachesTheCopy(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID")) // as the ledger does
		io.WriteString(w, r.Header.Get("X-Request-ID"))
	})
	g := newTestGateway(t, nil, copy.URL)
	for sent, kept := range map[string]bool{"abc-123": true, "bad id!": false, "": false} {
		r := httptest.NewRequest("GET", "/v1/x", nil)
		r.Header.Set("X-Request-ID", sent)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		got := w.Header().Values("X-Request-ID")
		if len(got) != 1 || got[0] != w.Body.String() || got[0] == "" || (got[0] == sent) != kept {
			t.Errorf("sent %q: header %q, the copy saw %q", sent, got, w.Body)
		}
	}
}

// A client may name any header in Connection, and then we must not pass it on. If the retry rules still saw the
// key, the gateway would repeat a request that reaches the ledger without one, and it would be paid twice.
func TestKeyThatDoesNotArrive(t *testing.T) {
	t.Parallel()
	sick, other := newFakeCopy(t, breaksOff), newFakeCopy(t, breaksOff)
	for range 20 {
		r := httptest.NewRequest("POST", "/v1/transfers", strings.NewReader("{}"))
		r.Header.Set("Idempotency-Key", "k")
		r.Header.Set("Connection", "idempotency-key, x-request-id")
		r.Header.Set("X-Request-ID", "my-id")
		before := sick.received.Load() + other.received.Load()
		w := httptest.NewRecorder()
		newTestGateway(t, nil, sick.URL, other.URL).ServeHTTP(w, r)
		if w.Header().Get("X-Request-ID") == "my-id" {
			t.Error("the gateway used a header that it must remove")
		}
		if n := sick.received.Load() + other.received.Load() - before; n != 1 {
			t.Fatalf("it was sent %d times", n)
		}
	}
}

func TestPathsThatWouldChange(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.RequestURI) })
	front := httptest.NewServer(newTestGateway(t, nil, copy.URL))
	defer front.Close()
	for path, want := range map[string]int{"/v1/a%2Fb": 200, "/v1/a%2Fb|c": 400} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", path)
		answer, _ := io.ReadAll(conn)
		conn.Close()
		if !strings.HasPrefix(string(answer), fmt.Sprintf("HTTP/1.1 %d ", want)) || want == 200 && !strings.HasSuffix(string(answer), path) {
			t.Errorf("%s: %s", path, answer)
		}
	}
}

// slowReader is a client that asks, and then doesn't read the answer until it is allowed to.
type slowReader struct {
	*httptest.ResponseRecorder
	wait <-chan struct{}
}

func (s slowReader) Write(b []byte) (int, error) {
	<-s.wait
	return s.ResponseRecorder.Write(b)
}

// ANCHOR: slow_reader

// Somebody who doesn't read their answers must not use up the copies for everybody else.
func TestSlowReadersHarmNobody(t *testing.T) {
	t.Parallel()
	for name, size := range map[string]int{"short answers": 5 << 10, "long answers": 200 << 10} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/big" {
					w.Write(make([]byte, size))
				}
			})
			g := newTestGateway(t, func(c *config) { c.Routes[0].MaxInFlight = 5 }, copy.URL)
			read := make(chan struct{})
			var wg sync.WaitGroup
			for range 5 {
				wg.Go(func() {
					defer func() { recover() }() // a long answer breaks when its time is up, and that's right
					g.ServeHTTP(slowReader{httptest.NewRecorder(), read}, httptest.NewRequest("GET", "/v1/big", nil))
				})
			}
			waitFor(t, "all answers", func() bool { return copy.received.Load() == 5 })
			time.Sleep(100 * time.Millisecond)
			if w := ask(g, "GET", "/v1/x", ""); w.Code != 200 {
				t.Errorf("while they don't read, somebody else got %d %s", w.Code, w.Body)
			}
			time.Sleep(time.Second) // longer than the total timeout of these answers
			close(read)
			wg.Wait()
			if w := ask(g, "GET", "/v1/x", ""); w.Code != 200 {
				t.Errorf("afterwards, somebody else got %d %s", w.Code, w.Body)
			}
		})
	}
}

// ANCHOR_END: slow_reader

// The first copy gets the payment and breaks off. The second can't be reached. "It was not sent" would be a lie.
func TestHonestAfterSeveralTries(t *testing.T) {
	t.Parallel()
	for range 20 { // until the copy that breaks off comes first
		sick := newFakeCopy(t, breaksOff)
		w := ask(newTestGateway(t, nil, sick.URL, nobody(t)), "POST", "/v1/x", "k")
		if sick.received.Load() > 0 && (problemCode(w) == "unreachable" || strings.Contains(w.Body.String(), "not sent")) {
			t.Fatalf("a copy received it, and the client hears: %s", w.Body)
		}
	}
}
