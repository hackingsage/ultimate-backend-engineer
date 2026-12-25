package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const tryLong = 10 * time.Second // a limit that no test should reach

func tryURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func tryForwarder(t *testing.T) *forwarder {
	f := newForwarder(time.Second)
	t.Cleanup(f.transport.CloseIdleConnections)
	return f
}

// tryCopy is a service made of one handler.
func tryCopy(t *testing.T, h http.HandlerFunc) *url.URL {
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return tryURL(t, s.URL)
}

// tryRawCopy is a service that can misbehave, because it has the connection itself.
func tryRawCopy(t *testing.T, serve func(net.Conn)) *url.URL {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				serve(conn)
			}()
		}
	}()
	return tryURL(t, "http://"+l.Addr().String())
}

// tryFrozen takes everything and never answers.
func tryFrozen(conn net.Conn) { io.Copy(io.Discard, conn) }

// tryAnswering reads one request, sends this text, and hangs up.
func tryAnswering(t *testing.T, text string) *url.URL {
	return tryRawCopy(t, func(conn net.Conn) {
		if tryRead(bufio.NewReader(conn)) {
			io.WriteString(conn, text)
		}
	})
}

func tryRead(r *bufio.Reader) bool {
	req, err := http.ReadRequest(r)
	if err != nil {
		return false
	}
	_, err = io.Copy(io.Discard, req.Body)
	return err == nil
}

// tryGateway is the smallest gateway around try and send.
func tryGateway(f *forwarder, target *url.URL, limit time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		a, _, err := f.try(r.Context(), target, r, body, "id-1", limit)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if a.send(w) != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func tryWait(t *testing.T, ended chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("the copy went on working")
	}
}

func TestTrySendsTheRequest(t *testing.T) {
	t.Parallel()
	type arrival struct {
		r    *http.Request
		body string
	}
	arrivals := make(chan arrival, 1)
	target := tryCopy(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		arrivals <- arrival{r, string(body)}
	})
	const uri = "/v1//a%2Fb/../%C3%A9%20x?b=2&a=%2f;&&c"
	in := httptest.NewRequest("PATCH", uri, nil)
	in.RemoteAddr = "[2001:db8::7]:4711"
	in.Host = "bank.example"
	in.TLS = &tls.ConnectionState{}
	in.Header = http.Header{
		"Connection":          {"close, x-private ,Nothing", "X-Request-Id, X-Forwarded-For"},
		"X-Private":           {"1"},
		"Proxy-Connection":    {"keep-alive"},
		"Keep-Alive":          {"timeout=5"},
		"Proxy-Authenticate":  {"Basic"},
		"Proxy-Authorization": {"Basic eDp5"},
		"Te":                  {"trailers"},
		"Trailer":             {"X-End"},
		"Transfer-Encoding":   {"chunked"},
		"Upgrade":             {"websocket"},
		"Expect":              {"100-continue"},
		"Forwarded":           {"for=1.2.3.4"},
		"X-Forwarded-For":     {"1.2.3.4"},
		"X-Forwarded-Host":    {"evil.example"},
		"X-Forwarded-Proto":   {"gopher"},
		"X-Forwarded-Port":    {"1"},
		"X-Real-Ip":           {"1.2.3.4"},
		"X-Request-Id":        {"theirs"},
		"X-Twice":             {"a", "b"},
		"Authorization":       {"Bearer x"},
	}
	before := in.Clone(context.Background())

	a, arrived, err := tryForwarder(t).try(context.Background(), target, in, []byte("hello"), "ours", tryLong)
	if err != nil || !arrived {
		t.Fatalf("arrived %v, error %v", arrived, err)
	}
	a.close()

	got := <-arrivals
	if got.r.Method != "PATCH" || got.r.RequestURI != uri {
		t.Errorf("got %s %s", got.r.Method, got.r.RequestURI)
	}
	if got.body != "hello" || got.r.ContentLength != 5 || got.r.TransferEncoding != nil {
		t.Errorf("got body %q, length %d, encoding %v", got.body, got.r.ContentLength, got.r.TransferEncoding)
	}
	want := http.Header{
		"Authorization":     {"Bearer x"},
		"Content-Length":    {"5"},
		"X-Forwarded-For":   {"2001:db8::7"},
		"X-Forwarded-Host":  {"bank.example"},
		"X-Forwarded-Proto": {"https"},
		"X-Request-Id":      {"ours"},
		"X-Twice":           {"a", "b"},
	} // and no User-Agent or Accept-Encoding, because the client sent none
	if !reflect.DeepEqual(got.r.Header, want) {
		t.Errorf("got headers  %v\nwant %v", got.r.Header, want)
	}
	if !reflect.DeepEqual(in.Header, before.Header) || !reflect.DeepEqual(in.URL, before.URL) {
		t.Error("try changed the incoming request")
	}
}

// An empty POST must still say that it's empty. Some servers answer 411 otherwise.
func TestTryEmptyBodyHasALength(t *testing.T) {
	t.Parallel()
	arrivals := make(chan *http.Request, 1)
	target := tryCopy(t, func(w http.ResponseWriter, r *http.Request) { arrivals <- r })
	a, _, err := tryForwarder(t).try(context.Background(), target, httptest.NewRequest("POST", "/", nil), nil, "id", tryLong)
	if err != nil {
		t.Fatal(err)
	}
	a.close()
	got := <-arrivals
	if !reflect.DeepEqual(got.Header["Content-Length"], []string{"0"}) || got.TransferEncoding != nil {
		t.Errorf("Content-Length %v, Transfer-Encoding %v", got.Header["Content-Length"], got.TransferEncoding)
	}
}

func TestTryErrors(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusing := tryURL(t, "http://"+l.Addr().String())
	l.Close()

	const ok = "HTTP/1.1 200 OK\r\n"
	part := strings.Repeat("x", 100)
	for _, c := range []struct {
		name    string
		target  *url.URL
		limit   time.Duration
		arrived bool
		timeout bool
	}{
		{"refused", refusing, tryLong, false, false},
		// It takes the connection but never finishes the TLS handshake, so the request was never sent.
		{"frozen before the request", tryURL(t, "https://"+tryRawCopy(t, tryFrozen).Host), 300 * time.Millisecond, false, true},
		{"frozen", tryRawCopy(t, tryFrozen), 300 * time.Millisecond, true, true},
		{"freezes in the body", tryRawCopy(t, func(conn net.Conn) {
			tryRead(bufio.NewReader(conn)) // an answer that comes before the question is a different error
			io.WriteString(conn, ok+"Content-Length: 200\r\n\r\n"+part)
			tryFrozen(conn)
		}), 300 * time.Millisecond, true, true},
		{"hangs up without an answer", tryAnswering(t, ""), tryLong, true, false},
		{"breaks off in the headers", tryAnswering(t, ok+"X-A"), tryLong, true, false},
		{"breaks off in a counted body", tryAnswering(t, ok+"Content-Length: 200\r\n\r\n"+part), tryLong, true, false},
		{"breaks off in a chunk", tryAnswering(t, ok+"Transfer-Encoding: chunked\r\n\r\nc8\r\n"+part), tryLong, true, false},
		{"breaks off between chunks", tryAnswering(t, ok+"Transfer-Encoding: chunked\r\n\r\n64\r\n"+part+"\r\n"), tryLong, true, false},
		{"switches protocols", tryRawCopy(t, func(conn net.Conn) {
			tryRead(bufio.NewReader(conn))
			io.WriteString(conn, "HTTP/1.1 101 Go\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
			tryFrozen(conn)
		}), tryLong, true, false},
		{"impossible status", tryAnswering(t, "HTTP/1.1 042 What\r\nContent-Length: 0\r\n\r\n"), tryLong, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			a, arrived, err := tryForwarder(t).try(context.Background(), c.target, httptest.NewRequest("GET", "/", nil), nil, "id", c.limit)
			if err == nil || a != nil {
				t.Fatalf("got answer %v, error %v", a, err)
			}
			if arrived != c.arrived {
				t.Errorf("arrived is %v (%v)", arrived, err)
			}
			if errors.Is(err, context.DeadlineExceeded) != c.timeout || errors.Is(err, context.Canceled) {
				t.Errorf("wrong kind of error: %v", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

func TestTryConnectTimeout(t *testing.T) {
	t.Parallel()
	const over = -time.Second // connecting to this machine is so quick that it can win against any real limit
	target := tryRawCopy(t, tryFrozen)
	_, arrived, err := newForwarder(over).try(context.Background(), target, httptest.NewRequest("GET", "/", nil), nil, "id", tryLong)
	if arrived || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("arrived %v, error %v", arrived, err)
	}
}

// The gateway has a time for everything together. When that ends a try, it's a timeout too.
func TestTryTotalTime(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second) // enough to connect, even on a busy machine
	defer cancel()
	_, arrived, err := tryForwarder(t).try(ctx, tryRawCopy(t, tryFrozen), httptest.NewRequest("GET", "/", nil), nil, "id", tryLong)
	if !arrived || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("arrived %v, error %v", arrived, err)
	}
}

func TestTryClientHangsUp(t *testing.T) {
	t.Parallel()
	ended := make(chan struct{})
	ctx, hangUp := context.WithCancelCause(context.Background())
	target := tryCopy(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)    // until then, Go's server doesn't notice that a client is gone
		hangUp(errors.New("a reason")) // which must not hide that this is context.Canceled
		<-r.Context().Done()
		close(ended)
	})
	_, arrived, err := tryForwarder(t).try(ctx, target, httptest.NewRequest("POST", "/", nil), []byte("x"), "id", tryLong)
	if !arrived || !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("arrived %v, error %v", arrived, err)
	}
	tryWait(t, ended)
}

// Go's transport sends some requests again when a connection that it has used before breaks. The retry budget has to see
// each of those, so try must never do it.
func TestTrySendsOnlyOnce(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, method, key, body string }{
		{"GET", "GET", "", ""},
		{"HEAD", "HEAD", "", ""},
		{"POST with a key", "POST", "k", "pay"},
		{"empty POST with a key", "POST", "k", ""},
	} {
		// breaking answers the first request. Every later one it reads, and hangs up.
		breaking := func(t *testing.T) (*url.URL, *atomic.Int32) {
			received := new(atomic.Int32)
			return tryRawCopy(t, func(conn net.Conn) {
				for r := bufio.NewReader(conn); tryRead(r); {
					if received.Add(1) > 1 {
						return
					}
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
				}
			}), received
		}
		header := http.Header{}
		if c.key != "" {
			header.Set("Idempotency-Key", c.key)
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			target, received := breaking(t)
			f := tryForwarder(t)
			in := httptest.NewRequest(c.method, "/", nil)
			in.Header = header
			a, _, err := f.try(context.Background(), target, in, []byte(c.body), "id", tryLong)
			if err != nil {
				t.Fatal(err)
			}
			a.close()
			_, arrived, err := f.try(context.Background(), target, in, []byte(c.body), "id", tryLong)
			if err == nil || !arrived {
				t.Errorf("arrived %v, error %v", arrived, err)
			}
			if n := received.Load(); n != 2 {
				t.Errorf("the copy received %d requests, want 2", n)
			}
		})
		// The same with Go's own settings. If this one fails, the one above proves nothing.
		t.Run(c.name+", as Go does it", func(t *testing.T) {
			t.Parallel()
			target, received := breaking(t)
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			for range 2 {
				r, _ := http.NewRequest(c.method, target.String(), strings.NewReader(c.body))
				r.Header = header.Clone()
				if resp, err := transport.RoundTrip(r); err == nil {
					resp.Body.Close()
				}
			}
			if n := received.Load(); n != 3 {
				t.Errorf("the copy received %d requests, want 3", n)
			}
		})
	}
}

func TestTryReusesConnections(t *testing.T) {
	t.Parallel()
	var connections atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, len(r.URL.Path)*1000))
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	s.Start()
	defer s.Close()
	f, target := tryForwarder(t), tryURL(t, s.URL)
	for range 10 {
		for _, path := range []string{"/", "/" + strings.Repeat("x", 99)} { // 1 KB, and more than the first part
			a, _, err := f.try(context.Background(), target, httptest.NewRequest("GET", path, nil), nil, "id", tryLong)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			if err := a.send(w); err != nil || w.Body.Len() != len(path)*1000 {
				t.Fatalf("%d bytes, error %v", w.Body.Len(), err)
			}
		}
	}
	if n := connections.Load(); n != 1 {
		t.Errorf("20 requests took %d connections", n)
	}
}

func TestSendAnswer(t *testing.T) {
	t.Parallel()
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	io.WriteString(z, strings.Repeat("hello ", 100))
	z.Close()
	zippedLength := fmt.Sprint(zipped.Len())
	for _, c := range []struct {
		name, method, raw string
		status            int
		header            http.Header
		body              string
	}{
		{"headers of the connection", "GET", "200 OK\r\nConnection: X-Private\r\nX-Private: 1\r\nKeep-Alive: timeout=5\r\n" +
			"Proxy-Authenticate: Basic\r\nUpgrade: h2c\r\nX-Twice: a\r\nX-Twice: b\r\nContent-Type: x/y\r\nContent-Length: 2\r\n\r\nok",
			200, http.Header{"X-Twice": {"a", "b"}, "Content-Type": {"x/y"}, "Content-Length": {"2"}}, "ok"},
		{"redirect", "GET", "302 Found\r\nLocation: /else\r\nContent-Length: 0\r\n\r\n",
			302, http.Header{"Location": {"/else"}, "Content-Length": {"0"}}, ""},
		{"gzip", "GET", "200 OK\r\nContent-Encoding: gzip\r\nContent-Length: " + zippedLength + "\r\n\r\n" + zipped.String(),
			200, http.Header{"Content-Encoding": {"gzip"}, "Content-Length": {zippedLength}}, zipped.String()},
		{"no content type", "GET", "200 OK\r\nContent-Length: 6\r\n\r\n<html>",
			200, http.Header{"Content-Length": {"6"}}, "<html>"},
		{"HEAD", "HEAD", "200 OK\r\nContent-Length: 70000\r\n\r\n", 200, http.Header{"Content-Length": {"70000"}}, ""},
		{"204", "GET", "204 No Content\r\nX-A: 1\r\n\r\n", 204, http.Header{"X-A": {"1"}}, ""},
		{"304", "GET", "304 Not Modified\r\nEtag: \"1\"\r\n\r\n", 304, http.Header{"Etag": {`"1"`}}, ""},
	} {
		for _, http2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, HTTP/2 %v", c.name, http2), func(t *testing.T) {
				t.Parallel()
				target := tryAnswering(t, "HTTP/1.1 "+c.raw)
				f := tryForwarder(t)
				sent := make(chan error, 1)
				s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					a, _, err := f.try(r.Context(), target, r, nil, "id", tryLong)
					if err == nil {
						err = a.send(w)
					}
					sent <- err
				}))
				s.EnableHTTP2 = http2
				s.StartTLS()
				defer s.Close()
				r, _ := http.NewRequest(c.method, s.URL, nil)
				transport := s.Client().Transport.(*http.Transport)
				transport.DisableCompression = true
				resp, err := transport.RoundTrip(r)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if err := <-sent; err != nil {
					t.Errorf("send: %v", err)
				}
				resp.Header.Del("Date") // Go's server adds one
				if resp.StatusCode != c.status || string(body) != c.body || (resp.ProtoMajor == 2) != http2 {
					t.Errorf("got %s %d, body %q", resp.Proto, resp.StatusCode, body)
				}
				if !reflect.DeepEqual(resp.Header, c.header) {
					t.Errorf("got headers  %v\nwant %v", resp.Header, c.header)
				}
			})
		}
	}
}

// The copy sends one piece and waits until the client has it. If anything on the way collects pieces, nobody moves.
func TestSendStreams(t *testing.T) {
	t.Parallel()
	const pieces, size = 5, 10 // small, or the pieces wouldn't fit into Go's buffers and come out by themselves
	seen := make(chan struct{})
	target := tryCopy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, firstPart)) // exactly, so that nothing is left over when try returns
		for range pieces {
			w.(http.Flusher).Flush()
			select {
			case <-seen:
			case <-r.Context().Done():
				return
			}
			w.Write(make([]byte, size))
		}
	})
	const limit = 400 * time.Millisecond // for the first part only: the client below takes longer for the rest
	s := httptest.NewServer(tryGateway(tryForwarder(t), target, limit))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "GET", s.URL, nil)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, firstPart)); err != nil {
		t.Fatal("first part:", err)
	}
	for i := range pieces {
		time.Sleep(limit / 4)
		select {
		case seen <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("the copy is gone")
		}
		if _, err := io.ReadFull(resp.Body, make([]byte, size)); err != nil {
			t.Fatalf("piece %d: %v", i, err)
		}
	}
	if n, err := io.Copy(io.Discard, resp.Body); n != 0 || err != nil {
		t.Errorf("after the end: %d bytes, %v", n, err)
	}
}

// When the copy breaks off in the middle, the client must be able to tell.
func TestSendBrokenAnswer(t *testing.T) {
	t.Parallel()
	const sent = firstPart + 50_000
	body := strings.Repeat("x", sent)
	for name, raw := range map[string]string{
		"counted":        fmt.Sprintf("Content-Length: %d\r\n\r\n%s", sent+1, body),
		"between chunks": fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", sent, body),
		"inside a chunk": fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s", sent+1, body),
	} {
		for _, http2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, HTTP/2 %v", name, http2), func(t *testing.T) {
				t.Parallel()
				target := tryAnswering(t, "HTTP/1.1 200 OK\r\n"+raw)
				s := httptest.NewUnstartedServer(tryGateway(tryForwarder(t), target, tryLong))
				s.EnableHTTP2 = http2
				s.StartTLS()
				defer s.Close()
				resp, err := s.Client().Get(s.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				if resp.StatusCode != 200 || err == nil {
					t.Errorf("status %d, and %d bytes that look complete", resp.StatusCode, len(got))
				}
			})
		}
	}
}

// tryEndless sends the first part of an answer and then nothing, until nobody waits for it any more.
func tryEndless(t *testing.T) (target *url.URL, ended chan struct{}) {
	ended = make(chan struct{})
	return tryCopy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, firstPart))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(ended)
	}), ended
}

func TestSendClientHangsUp(t *testing.T) {
	t.Parallel()
	target, ended := tryEndless(t)
	s := httptest.NewServer(tryGateway(tryForwarder(t), target, tryLong))
	defer s.Close()
	resp, err := http.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close() // before its end, which closes the connection
	tryWait(t, ended)
}

func TestAnswerClose(t *testing.T) {
	t.Parallel()
	target, ended := tryEndless(t)
	a, _, err := tryForwarder(t).try(context.Background(), target, httptest.NewRequest("GET", "/", nil), nil, "id", tryLong)
	if err != nil {
		t.Fatal(err)
	}
	a.close()
	tryWait(t, ended)
}
