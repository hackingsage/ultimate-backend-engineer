package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type testBroker struct {
	t   *testing.T
	url string
	dir string
	b   *broker
}

// startBroker runs a broker on a free port, with its data in dir, until the test ends or stop is called.
func startBroker(t *testing.T, dir string, change func(*config)) (*testBroker, func()) {
	t.Helper()
	c := config{Addr: "127.0.0.1:0", DataDir: dir, Topics: []topicConfig{{Name: "t", Partitions: 4}}}
	if change != nil {
		change(&c)
	}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c, osFS{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.serve(ctx, ln); close(done) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done; b.close() }) }
	t.Cleanup(stop)
	return &testBroker{t: t, url: "http://" + ln.Addr().String(), dir: dir, b: b}, stop
}

// call sends a request and decodes the answer into out, if out isn't nil. It returns the status.
func (tb *testBroker) call(method, path, password string, body any, out any) int {
	tb.t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, tb.url+path, r)
	if password != "" {
		req.Header.Set("Authorization", "Bearer "+password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tb.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			tb.t.Fatal(err)
		}
	}
	return resp.StatusCode
}

type produced struct{ Events []placed }
type fetched struct {
	Events []stored
	Next   int64
}

func events(keys ...string) map[string]any {
	var es []event
	for i, k := range keys {
		es = append(es, event{Key: k, Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))})
	}
	return map[string]any{"events": es}
}

func TestProduceAndFetch(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	var p produced
	if s := tb.call("POST", "/topics/t/events", "", events("a", "b", "a", "c", "a"), &p); s != 200 || len(p.Events) != 5 {
		t.Fatalf("%d %+v", s, p)
	}
	// The same key, the same partition, offsets in the order of the request.
	if p.Events[0].Partition != p.Events[2].Partition || p.Events[2].Offset != p.Events[0].Offset+1 || p.Events[4].Offset != p.Events[2].Offset+1 {
		t.Errorf("a's events: %+v", p.Events)
	}
	var f fetched
	tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=0", p.Events[0].Partition), "", nil, &f)
	var got []string
	for _, e := range f.Events {
		if e.Key == "a" {
			got = append(got, string(e.Value))
		}
	}
	if strings.Join(got, " ") != `{"n":0} {"n":2} {"n":4}` || f.Next != f.Events[len(f.Events)-1].Offset+1 {
		t.Errorf("read %v, next %d", got, f.Next)
	}
}

func TestEventsSurviveARestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tb, stop := startBroker(t, dir, nil)
	var p produced
	tb.call("POST", "/topics/t/events", "", events("k"), &p)
	stop()
	tb, _ = startBroker(t, dir, nil)
	var f fetched
	tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=0", p.Events[0].Partition), "", nil, &f)
	if len(f.Events) != 1 || string(f.Events[0].Value) != `{"n":0}` {
		t.Errorf("after a restart: %+v", f)
	}
}

func TestWaitingForNews(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	p := partitionOf("k", 4)
	start := time.Now()
	got := make(chan fetched)
	go func() {
		var f fetched
		tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=0&wait_ms=5000", p), "", nil, &f)
		got <- f
	}()
	time.Sleep(200 * time.Millisecond)
	tb.call("POST", "/topics/t/events", "", events("k"), nil)
	f := <-got
	if len(f.Events) != 1 || time.Since(start) > 3*time.Second {
		t.Errorf("after %v: %+v", time.Since(start), f)
	}

	start = time.Now() // nothing comes: an empty answer once the time is up
	tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=1&wait_ms=300", p), "", nil, &f)
	if took := time.Since(start); len(f.Events) != 0 || f.Next != 1 || took < 250*time.Millisecond || took > 2*time.Second {
		t.Errorf("after %v: %+v", took, f)
	}
}

// A reader that hangs up while it waits doesn't keep its place in the line.
func TestGoneReadersDontWait(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	for range 50 {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", tb.url+"/topics/t/partitions/0/events?offset=0&wait_ms=10000", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
		cancel()
	}
	deadline := time.Now().Add(2 * time.Second)
	for tb.b.waits.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := tb.b.waits.Load(); n != 0 {
		t.Errorf("%d readers still wait for somebody who's gone", n)
	}
}

func TestBadReads(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	tb.call("POST", "/topics/t/events", "", events("k"), nil)
	p := partitionOf("k", 4)
	for path, want := range map[string]int{
		fmt.Sprintf("/topics/t/partitions/%d/events?offset=5", p):               422, // beyond the end
		fmt.Sprintf("/topics/t/partitions/%d/events?offset=-1", p):              422,
		fmt.Sprintf("/topics/t/partitions/%d/events?offset=x", p):               422,
		fmt.Sprintf("/topics/t/partitions/%d/events?offset=0&wait_ms=99999", p): 422,
		fmt.Sprintf("/topics/t/partitions/%d/events?offset=0&max_bytes=0", p):   422,
		"/topics/t/partitions/4/events?offset=0":                                404,
		"/topics/nope/partitions/0/events?offset=0":                             404,
	} {
		var e apiError
		if s := tb.call("GET", path, "", nil, &e); s != want {
			t.Errorf("%s: %d %+v", path, s, e)
		}
	}
	var e apiError
	tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=7", p), "", nil, &e)
	if e.Next == nil || *e.Next != 1 {
		t.Errorf("beyond the end, it should say where the end is: %+v", e)
	}
}

func TestTooLargeOverHTTP(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	big := strings.Repeat("x", maxEvent)
	for name, body := range map[string]any{
		"one large event": map[string]any{"events": []event{{Key: "k", Value: json.RawMessage(`"` + big + `"`)}}},
		"a large batch":   map[string]any{"events": slicesOf(5, event{Key: "k", Value: json.RawMessage(`"` + big[:maxEvent-100] + `"`)})},
		"nothing":         map[string]any{"events": []event{}},
		"not JSON":        map[string]any{"events": []map[string]string{{"key": "k"}}},
	} {
		if s := tb.call("POST", "/topics/t/events", "", body, nil); s < 400 || s >= 500 {
			t.Errorf("%s: %d", name, s)
		}
	}
}

func slicesOf[T any](n int, v T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestPasswords(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), func(c *config) { c.WritePassword, c.ReadPassword = "w-secret", "r-secret" })
	for _, c := range []struct {
		method, path, password string
		want                   int
	}{
		{"POST", "/topics/t/events", "", 401},
		{"POST", "/topics/t/events", "r-secret", 401}, // readers can't write
		{"POST", "/topics/t/events", "w-secret", 200},
		{"GET", "/topics/t/partitions/0/events?offset=0", "", 401},
		{"GET", "/topics/t/partitions/0/events?offset=0", "wrong", 401},
		{"GET", "/topics/t/partitions/0/events?offset=0", "r-secret", 200},
		{"GET", "/topics/t/partitions/0/events?offset=0", "w-secret", 200},
		{"POST", "/groups/g/join", "", 401},
	} {
		var body any
		if c.method == "POST" {
			body = events("k")
		}
		if s := tb.call(c.method, c.path, c.password, body, nil); s != c.want {
			t.Errorf("%s %s with %q: %d, want %d", c.method, c.path, c.password, s, c.want)
		}
	}
}

func TestNoPasswordsOnlyHere(t *testing.T) {
	c := config{Addr: "0.0.0.0:9001", Topics: []topicConfig{{Name: "t", Partitions: 1}}}
	if c.check() == nil {
		t.Error("a broker without passwords listens to everybody")
	}
	c.WritePassword, c.ReadPassword = "a", "b"
	if err := c.check(); err != nil {
		t.Error(err)
	}
	for _, name := range []string{"", "../x", "a b", strings.Repeat("x", 101)} {
		c := config{Addr: "127.0.0.1:1", Topics: []topicConfig{{Name: name, Partitions: 1}}}
		if c.check() == nil {
			t.Errorf("topic %q was accepted", name)
		}
	}
}

type joined struct {
	Generation int64
	Partitions map[string][]int
}

// The whole story of a group, through HTTP: a reader that was frozen can't commit any more.
func TestGroupOverHTTP(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	tb.call("POST", "/topics/t/events", "", events("a", "b", "c", "d", "e", "f"), nil)
	var one joined
	if s := tb.call("POST", "/groups/g/join", "", map[string]any{"member": "one", "topics": []string{"t"}}, &one); s != 200 || len(one.Partitions["t"]) != 4 {
		t.Fatalf("%d %+v", s, one)
	}
	p := one.Partitions["t"][0]
	commit := func(member string, generation, offset int64) int {
		return tb.call("POST", "/groups/g/commit", "", map[string]any{"member": member, "generation": generation,
			"progress": map[string]map[int]int64{"t": {p: offset}}}, nil)
	}
	if s := commit("one", one.Generation, 0); s != 200 {
		t.Fatalf("commit: %d", s)
	}
	var two joined
	tb.call("POST", "/groups/g/join", "", map[string]any{"member": "two", "topics": []string{"t"}}, &two)
	if s := tb.call("POST", "/groups/g/heartbeat", "", map[string]any{"member": "one", "generation": one.Generation}, nil); s != 409 {
		t.Errorf("heartbeat after somebody joined: %d", s)
	}
	if s := commit("one", one.Generation, 1); s != 409 {
		t.Errorf("a commit with an old generation: %d", s)
	}
	if s := commit("one", one.Generation+1, 99); s != 422 {
		t.Errorf("a commit beyond the end: %d", s)
	}
	var progress struct{ Progress map[string]map[int]int64 }
	tb.call("GET", "/groups/g/progress", "", nil, &progress)
	if progress.Progress["t"][p] != 0 {
		t.Errorf("progress: %+v", progress)
	}
	if s := tb.call("POST", "/groups/g/join", "", map[string]any{"member": "three", "topics": []string{"nope"}}, nil); s != 404 {
		t.Errorf("unknown topic: %d", s)
	}
	if s := tb.call("POST", "/groups/b%20d/join", "", map[string]any{"member": "x", "topics": []string{"t"}}, nil); s != 422 {
		t.Errorf("bad group name: %d", s)
	}
}

// Many producers at once: every event lands exactly once, and the order of each producer's key is kept.
func TestManyProducers(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := range 20 {
				body := map[string]any{"events": []event{{Key: fmt.Sprint("k", w), Value: json.RawMessage(fmt.Sprint(i))}}}
				if s := tb.call("POST", "/topics/t/events", "", body, nil); s != 200 {
					t.Errorf("%d", s)
				}
			}
		})
	}
	wg.Wait()
	seen := map[string][]string{}
	for p := range 4 {
		var f fetched
		tb.call("GET", fmt.Sprintf("/topics/t/partitions/%d/events?offset=0&max_bytes=4194304", p), "", nil, &f)
		for _, e := range f.Events {
			seen[e.Key] = append(seen[e.Key], string(e.Value))
		}
	}
	for w := range 16 {
		got := strings.Join(seen[fmt.Sprint("k", w)], ",")
		if want := strings.Trim(strings.Join(strings.Fields(fmt.Sprint(rangeTo(20))), ","), "[]"); got != want {
			t.Errorf("k%d: %s", w, got)
		}
	}
}

func rangeTo(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// Keys would move to other partitions, and one key's events would no longer be in order. So the number can't change.
func TestPartitionsCantChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, stop := startBroker(t, dir, nil)
	stop()
	for _, n := range []int{5, 3} {
		c := config{Addr: "127.0.0.1:0", DataDir: dir, Topics: []topicConfig{{Name: "t", Partitions: n}}}
		if err := c.check(); err != nil {
			t.Fatal(err)
		}
		if b, err := newBroker(c, osFS{}, slog.New(slog.DiscardHandler)); err == nil {
			b.close()
			t.Errorf("it started with %d partitions instead of 4", n)
		}
	}
}

func TestJoinAnswersInLowercase(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	var raw map[string]any
	tb.call("POST", "/groups/g/join", "", map[string]any{"member": "one", "topics": []string{"t"}}, &raw)
	if _, ok := raw["generation"]; !ok || raw["partitions"] == nil {
		t.Errorf("%v", raw)
	}
}

func TestTopicNamesInLowerCase(t *testing.T) {
	c := config{Addr: "127.0.0.1:1", Topics: []topicConfig{{Name: "Ledger", Partitions: 1}}}
	if c.check() == nil {
		t.Error("a topic name with a capital was accepted: on Windows, Ledger and ledger would share a folder")
	}
}

// Readers turned away because too many wait already mustn't come back at once, again and again.
func TestTurnedAwayReadersWait(t *testing.T) {
	t.Parallel()
	tb, _ := startBroker(t, t.TempDir(), nil)
	tb.b.waiting = make(chan struct{}) // no room for anybody
	start := time.Now()
	var f fetched
	tb.call("GET", "/topics/t/partitions/0/events?offset=0&wait_ms=5000", "", nil, &f)
	if took := time.Since(start); took < 50*time.Millisecond {
		t.Errorf("answered after %v", took)
	}
}
