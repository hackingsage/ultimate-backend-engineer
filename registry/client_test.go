package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRegistry is one node that does what the tests want. It has the rules of the list that matter to run.
type fakeRegistry struct {
	mu     sync.Mutex
	copies map[string]string // URLs by id
	events []string          // like "PUT", "alive" and "DELETE", each with the answer's status
	times  []time.Time
	first  func(w http.ResponseWriter, r *http.Request) bool // if it returns true, it has answered
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.first != nil && f.first(w, r) {
		return
	}
	var body struct{ URL string }
	if r.Method == "PUT" && !readJSON(w, r, 1000, &body) {
		return
	}
	id := strings.Split(r.URL.Path, "/")[5]
	f.mu.Lock()
	defer f.mu.Unlock()
	what, code := r.Method, 204
	switch what {
	case "PUT":
		f.put(id, body.URL)
	case "DELETE":
		delete(f.copies, id)
	case "POST":
		what = "alive"
		if f.copies[id] == "" {
			code = 404
		}
	}
	f.events, f.times = append(f.events, what), append(f.times, time.Now())
	if code == 404 {
		failWith(w, errNotListed)
		return
	}
	w.WriteHeader(code)
}

func (f *fakeRegistry) put(id, url string) {
	if f.copies == nil {
		f.copies = map[string]string{}
	}
	f.copies[id] = url
}

func (f *fakeRegistry) list() (ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.copies {
		ids = append(ids, id)
	}
	return ids
}

func (f *fakeRegistry) count(event string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e == event {
			n++
		}
	}
	return n
}

// serveFake returns the address of a node that answers with h.
func serveFake(t *testing.T, h http.Handler) string {
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

// frozenAddr is a node whose machine still takes connections, but which never answers.
func frozenAddr(t *testing.T) string {
	l, err := net.Listen("tcp", freeAddr(t))
	must(t, err)
	t.Cleanup(func() { l.Close() })
	return l.Addr().String()
}

func TestClientTriesAllNodes(t *testing.T) {
	var asked atomic.Int32
	noLeader := serveFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		failWith(w, errNoLeader)
	}))
	good := &fakeRegistry{}
	c := clientFor([]string{frozenAddr(t), noLeader, serveFake(t, good)}, "")
	c.limit = 1500 * time.Millisecond
	began := time.Now()
	maybe, err := c.register(t.Context(), "ledger", "one", "http://127.0.0.1:1")
	if took := time.Since(began); err != nil || took > c.limit {
		t.Errorf("%v after %v, although the third node works", err, took)
	}
	if !maybe {
		t.Error("the frozen node may still register the copy, and the client doesn't say so")
	}
	// Now it knows who answers.
	began = time.Now()
	maybe, err = c.register(t.Context(), "ledger", "one", "http://127.0.0.1:1")
	if took := time.Since(began); err != nil || maybe || took > 400*time.Millisecond || asked.Load() != 1 {
		t.Errorf("the second call: maybe %v, %v after %v, and the other node was asked %d times", maybe, err, took, asked.Load())
	}
}

func TestClientMaybe(t *testing.T) {
	answer := func(err error) string {
		return serveFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { failWith(w, err) }))
	}
	for name, test := range map[string]struct {
		addr  string
		maybe bool
	}{
		"nobody there": {freeAddr(t), false},
		"no leader":    {answer(errNoLeader), false},
		"refused":      {answer(badRequest{"no"}), false},
		"maybe":        {answer(errMaybe), true},
		"frozen":       {frozenAddr(t), true},
	} {
		c := clientFor([]string{test.addr}, "")
		c.limit = 500 * time.Millisecond
		if maybe, err := c.register(t.Context(), "ledger", "one", "http://127.0.0.1:1"); maybe != test.maybe || err == nil {
			t.Errorf("%s: maybe %v, %v", name, maybe, err)
		}
	}
}

// TestClientNonsense: another program listens where a node should be. We mustn't believe it, and it mustn't lead our password elsewhere.
func TestClientNonsense(t *testing.T) {
	var led atomic.Bool
	thief := serveFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { led.Store(true) }))
	for name, h := range map[string]http.HandlerFunc{
		"another place": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://"+thief, 307) },
		"a page":        func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<h1>Welcome</h1>")) },
		"not found":     http.NotFound,
		"endless": func(w http.ResponseWriter, r *http.Request) {
			for w.Header().Set("Content-Type", "application/json"); r.Context().Err() == nil; {
				if _, err := w.Write(bytes.Repeat([]byte(" "), 1<<16)); err != nil {
					return
				}
			}
		},
	} {
		c := clientFor([]string{serveFake(t, h)}, "secret")
		if err := c.report(t.Context(), "ledger", "one"); err == nil || errors.Is(err, errNotListed) {
			t.Errorf("%s: a report got %v", name, err)
		}
		var a answer
		if _, err := c.call(t.Context(), "GET", "/v1/services/ledger", "", &a); err == nil {
			t.Errorf("%s was taken for a list", name)
		}
	}
	if led.Load() {
		t.Error("the client followed a redirect")
	}
}

func TestAddresses(t *testing.T) {
	t.Setenv("REGISTRY_ADDRESSES", "")
	dev, err := loadConfig("dev.json")
	must(t, err)
	var want []string
	for _, n := range dev.Nodes {
		want = append(want, n.Client)
	}
	if c, err := newClient(""); err != nil || !slices.Equal(c.addrs, want) {
		t.Errorf("without a setting: %v, %v, but dev.json has %v", c, err, want)
	}
	t.Setenv("REGISTRY_ADDRESSES", "a:1, b:2")
	if c, err := newClient(""); err != nil || !slices.Equal(c.addrs, []string{"a:1", "b:2"}) {
		t.Errorf("%v, %v", c, err)
	}
	for _, bad := range []string{"http://a:1", "a", "a:1,", ":1"} {
		t.Setenv("REGISTRY_ADDRESSES", bad)
		if _, err := newClient(""); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// useTrio points the commands to the three nodes.
func useTrio(t *testing.T, tr *trio) {
	var addrs []string
	for _, n := range tr.c.Nodes {
		addrs = append(addrs, n.Client)
	}
	t.Setenv("REGISTRY_ADDRESSES", strings.Join(addrs, ","))
	t.Setenv("REGISTRY_WRITE_PASSWORD", "write")
	t.Setenv("REGISTRY_READ_PASSWORD", "read")
}

func TestCommands(t *testing.T) {
	tr := newTrio(t)
	useTrio(t, tr)
	leader := tr.leader(0, 1, 2)
	try := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := command(args, &out)
		return out.String(), err
	}
	want := func(want string, args ...string) {
		t.Helper()
		if got, err := try(args...); err != nil || got != want {
			t.Errorf("%v: %q, %v, want %q", args, got, err, want)
		}
	}
	if out, err := try("find", "ledger"); err == nil || out != "" {
		t.Errorf("find without copies: %q, %v. A script must notice", out, err)
	}
	tr.want(204, 0, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	tr.want(204, 0, "PUT", copy2, `{"url":"http://127.0.0.1:8082"}`)
	want("http://127.0.0.1:8081\nhttp://127.0.0.1:8082\n", "find", "ledger")
	want("http://127.0.0.1:8081\n", "find", "ledger", "--one")
	want("http://127.0.0.1:8081\n", "find", "--one", "ledger")

	out, err := try("status")
	if err != nil || strings.Count(out, "leads") != 1 || strings.Count(out, "follows") != 2 || !strings.Contains(out, "ledger   2   0") {
		t.Errorf("status: %v\n%s", err, out)
	}
	if _, err := try("forget", "ledger", "two"); err != nil {
		t.Error(err)
	}
	want("http://127.0.0.1:8081\n", "find", "ledger")

	// One copy alone is unsure, and stays. It has to be found with its id, for forget. The nodes wait 15 seconds for a report.
	for end := time.Now().Add(25 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if out, err = try("status"); strings.Contains(out, "unsure: one http://127.0.0.1:8081") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("no unsure copy: %v\n%s", err, out)
		}
	}

	t.Setenv("REGISTRY_READ_PASSWORD", "wrong")
	if _, err := try("find", "ledger"); err == nil || !strings.Contains(err.Error(), "REGISTRY_READ_PASSWORD") {
		t.Errorf("a wrong password: %v", err)
	}
	t.Setenv("REGISTRY_READ_PASSWORD", "") // the write password is enough
	a, b := others(leader)
	tr.stop[a]()
	tr.stop[b]()
	want("http://127.0.0.1:8081\n", "find", "ledger") // an old list is better than none
	if out, err := try("status"); err != nil {
		t.Errorf("status with one node: %v\n%s", err, out)
	}
	tr.stop[leader]()
	for _, args := range [][]string{{"find", "ledger"}, {"status"}, {"forget", "ledger", "one"}} {
		if out, err := try(args...); err == nil || !strings.Contains(err.Error(), "REGISTRY_ADDRESSES") {
			t.Errorf("%v without nodes: %v\n%s", args, err, out)
		}
	}
	for _, args := range [][]string{{}, {"find"}, {"find", "--one"}, {"find", "Ledger"}, {"forget", "ledger"}, {"forget", "ledger", "../x"}, {"status", "x"},
		{"run"}, {"run", "--name", "ledger", "--url", "http://127.0.0.1:1"}, {"run", "--url", "http://127.0.0.1:1", "--", "x"},
		{"run", "--name", "ledger", "--url", "http://127.0.0.1:1/x", "--", "x"}, {"run", "--name", "ledger", "--url", "http://127.0.0.1:1", "--ready", "x", "--", "x"}} {
		if _, err := try(args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

// TestCallFinishesItsLastTry: when a program ends while its register is under way, we want to know what became of that.
func TestCallFinishesItsLastTry(t *testing.T) {
	slow := &fakeRegistry{first: func(http.ResponseWriter, *http.Request) bool { time.Sleep(200 * time.Millisecond); return false }}
	other := &fakeRegistry{}
	c := clientFor([]string{serveFake(t, slow), serveFake(t, other)}, "")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if maybe, err := c.register(ctx, "ledger", "one", "http://127.0.0.1:1"); maybe || err != nil {
		t.Errorf("maybe %v, %v", maybe, err)
	}
	if _, err := c.register(ctx, "ledger", "one", "http://127.0.0.1:1"); err == nil || other.count("PUT") != 0 {
		t.Errorf("a call after the end: %v", err)
	}
}
