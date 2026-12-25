package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// registryNode is one node of a registry that says what the test wants. Like a real one, it holds a question until it has
// something newer.
type registryNode struct {
	password string

	mu     sync.Mutex
	list   serviceList
	odd    http.HandlerFunc // if set, it answers instead
	news   chan struct{}    // closed at each change
	asked  int
	waited int // how many of the questions were ready to wait
}

func newRegistryNode() *registryNode {
	return &registryNode{news: make(chan struct{}), list: serviceList{Service: "ledger", Cluster: "one", InTouch: true}}
}

func (n *registryNode) change(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
	close(n.news)
	n.news = make(chan struct{})
}

func (n *registryNode) set(cluster string, version uint64, copies ...string) {
	n.change(func() {
		n.list.Cluster, n.list.Version, n.list.Copies = cluster, version, nil
		for _, c := range copies {
			n.list.Copies = append(n.list.Copies, struct {
				URL string `json:"url"`
			}{c})
		}
	})
}

func (n *registryNode) questions() (asked, waited int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.asked, n.waited
}

func (n *registryNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var after uint64
	fmt.Sscan(r.URL.Query().Get("after"), &after)
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait"))
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asked++
	if wait > 0 {
		n.waited++
	}
	over := time.After(wait)
	for {
		if odd := n.odd; odd != nil {
			n.mu.Unlock()
			odd(w, r)
			n.mu.Lock() // for the deferred Unlock
			return
		}
		if n.password != "" && r.Header.Get("Authorization") != "Bearer "+n.password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/services/ledger" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if wait <= 0 || n.list.Version > after {
			json.NewEncoder(w).Encode(n.list)
			return
		}
		news := n.news
		n.mu.Unlock()
		select {
		case <-news:
		case <-over:
			wait = 0
		case <-r.Context().Done():
			wait = 0
		}
		n.mu.Lock()
	}
}

// registryNodes carries questions to the nodes without a network, by host, so that a test can use fake time.
type registryNodes map[string]*registryNode

func (nodes registryNodes) RoundTrip(r *http.Request) (*http.Response, error) {
	n := nodes[r.URL.Host]
	if n == nil {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	n.ServeHTTP(w, r)
	if r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	return w.Result(), nil
}

func copyURLs(t *testing.T, copies ...string) (urls []*url.URL) {
	t.Helper()
	urls, err := routeConfig{Copies: copies}.urls()
	if err != nil {
		t.Fatal(err)
	}
	return urls
}

func wantCopies(t *testing.T, p *pool, want ...string) {
	t.Helper()
	var got []string
	for _, s := range p.states() {
		got = append(got, s.URL)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the copies are %v, want %v", got, want)
	}
}

// following runs a follower in fake time. Its pool begins with the copy http://file. The nodes are called n0:1, n1:1, ...
func following(t *testing.T, test func(p *pool, nodes []*registryNode, wait func(time.Duration), logged *bytes.Buffer)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		nodes := registryNodes{}
		var list []*registryNode
		c := registryConfig{Password: "read-secret"}
		for i := range 3 {
			n := newRegistryNode()
			n.password = "read-secret"
			host := fmt.Sprintf("n%d:1", i)
			nodes[host], list, c.Addresses = n, append(list, n), append(c.Addresses, host)
		}
		p := newPool(copyURLs(t, "http://file"), 100, time.Now)
		var logged bytes.Buffer
		f := newFollower("ledger", c, &http.Client{Transport: nodes}, p, slog.New(slog.NewTextHandler(&logged, nil)))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		time.AfterFunc(0, func() { f.follow(ctx); close(done) }) // after the test has set the first lists
		test(p, list, func(d time.Duration) { time.Sleep(d); synctest.Wait() }, &logged)
		cancel()
		<-done
		if strings.Contains(logged.String(), "read-secret") {
			t.Error("the password is in the log")
		}
	})
}

func TestPoolSet(t *testing.T) {
	p := newPool(copyURLs(t, "http://a", "http://b", "http://c"), 2, time.Now)
	a, b, c := p.backends[0], p.backends[1], p.backends[2]
	balanceOpen(p, a)
	p.setUnhealthy(b, true)
	var trials []bool
	for range 2 {
		got, trial := p.pick([]*backend{a, b}, true)
		if got != c {
			t.Fatal("c is the only usable one")
		}
		trials = append(trials, trial)
	}

	p.set(copyURLs(t, "http://d", "http://b", "http://a", "http://D/"))
	balanceWantState(t, p, "ok", "unhealthy", "open")
	if len(p.backends) != 3 || p.backends[1] != b || p.backends[2] != a {
		t.Fatalf("b and a must stay, and d be there once: %v", p.states())
	}
	if got, _ := p.pick([]*backend{p.backends[0]}, true); got != nil {
		t.Errorf("picked %s, which was taken out or can't be used", got.url)
	}

	// c comes back while two old requests still run there. They count, so it's full.
	p.set(copyURLs(t, "http://c"))
	if got, _ := p.pick(nil, true); got != nil {
		t.Error("a third request for a copy that takes two")
	}
	p.set(copyURLs(t, "http://a"))
	p.done(c, trials[0], good)
	p.done(c, trials[1], bad)
	if c.inFlight != 0 || c.failures != 1 {
		t.Errorf("done must work on a copy that was taken out: %+v", c)
	}
	p.set(copyURLs(t, "http://a", "http://c"))
	if p.backends[1] == c {
		t.Error("nothing ran there any more, so it must start afresh")
	}

	stays := p.backends[0]
	p.add(copyURLs(t, "http://a", "http://e"))
	wantCopies(t, p, "http://a", "http://c", "http://e")
	if p.backends[0] != stays {
		t.Error("add must keep the state too")
	}
}

func TestPoolSetDuringTrial(t *testing.T) {
	p, advance := balancePool(1, 100)
	b := p.backends[0]
	balanceOpen(p, b)
	advance(time.Second)
	_, trial := p.pick(nil, true)
	p.set(nil)
	p.set(copyURLs(t, "http://a"))
	if got, _ := p.pick(nil, true); !trial || got != nil {
		t.Error("the trial is still on its way, so there must not be a second one")
	}
	p.done(b, trial, good)
	balanceWantState(t, p, "ok")
}

func TestPoolSetUnderLoad(t *testing.T) {
	all := copyURLs(t, "http://a", "http://b", "http://c", "http://d")
	p := newPool(all, 5, time.Now)
	var mu sync.Mutex
	used := map[*backend]bool{}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			for n := i; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if b, trial := p.pick(nil, true); b != nil {
					mu.Lock()
					used[b] = true
					mu.Unlock()
					p.states()
					p.done(b, trial, outcome(n%3))
				}
			}
		})
	}
	for i := range 2000 {
		p.set(all[i%4:])
		p.add(all[:i%3])
	}
	close(stop)
	wg.Wait()
	for b := range used {
		if b.inFlight != 0 || b.onTrial {
			t.Errorf("%s still has %d in progress, trial %v", b.url, b.inFlight, b.onTrial)
		}
	}
}

// countingCopies counts the health checks of each copy, and how many are running now.
type countingCopies struct {
	mu      sync.Mutex
	checks  map[string]int
	running int
}

func (c *countingCopies) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.checks[r.URL.Host]++
	c.running++
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.running--; c.mu.Unlock() }()
	if r.URL.Host == "frozen" {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
}

func (c *countingCopies) since() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.checks
	c.checks = map[string]int{}
	return was
}

func TestChecksFollowTheList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(copyURLs(t, "http://a", "http://frozen"), 100, time.Now)
		copies := &countingCopies{checks: map[string]int{}}
		ctx, cancel := context.WithCancel(t.Context())
		finished := make(chan struct{})
		go func() {
			p.watch(ctx, &http.Client{Transport: copies}, time.Second, 500*time.Millisecond, "/readyz", slog.New(slog.DiscardHandler))
			close(finished)
		}()
		want := func(when string, hosts ...string) {
			t.Helper()
			synctest.Wait()
			copies.since()
			time.Sleep(10*time.Second + time.Millisecond)
			synctest.Wait()
			got := copies.since()
			for _, h := range hosts {
				if got[h] < 10 || got[h] > 11 {
					t.Errorf("%s: %d checks of %s in 10 seconds", when, got[h], h)
				}
			}
			if len(got) != len(hosts) {
				t.Errorf("%s: checked %v, want only %v", when, got, hosts)
			}
		}
		want("at the start", "a", "frozen")
		p.set(copyURLs(t, "http://a", "http://b"))
		synctest.Wait()
		if copies.running != 0 {
			t.Error("a check of the copy that was taken out is still running")
		}
		want("b for frozen", "a", "b")
		p.set(copyURLs(t, "http://b"))
		p.set(copyURLs(t, "http://b", "http://a", "http://c")) // a leaves and comes back before watch has looked
		want("a came back", "a", "b", "c")
		p.set(nil)
		want("nobody")
		p.set(copyURLs(t, "http://a"))
		want("a again", "a")
		cancel()
		<-finished // and synctest fails if any other goroutine is left
	})
}

func TestFollowOnlyAddsAtFirst(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
		balanceOpen(p, p.backends[0])
		for _, n := range nodes {
			n.set("one", 5, "http://a")
		}
		wait(time.Second)
		wantCopies(t, p, "http://file", "http://a")
		nodes[0].set("one", 6, "http://b") // a has moved
		wait(13 * time.Second)
		wantCopies(t, p, "http://file", "http://a", "http://b")
		balanceWantState(t, p, "open", "ok", "ok") // the copy from the file keeps its state
		wait(3 * time.Second)                      // more than 15 s after the first list, and no further news
		wantCopies(t, p, "http://b")

		nodes[0].set("one", 7, "http://b", "http://c")
		wait(200 * time.Millisecond)
		wantCopies(t, p, "http://b", "http://c")
		nodes[0].set("one", 8, "http://c")
		wait(200 * time.Millisecond)
		wantCopies(t, p, "http://c") // at once now
	})
}

func TestFollowEmptyList(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), logged *bytes.Buffer) {
		// The service has never existed. The 15 seconds begin when it does.
		wait(20 * time.Second)
		wantCopies(t, p, "http://file")
		nodes[0].set("one", 3, "http://a")
		wait(time.Second)
		wantCopies(t, p, "http://file", "http://a")
		wait(16 * time.Second)
		wantCopies(t, p, "http://a")

		nodes[0].set("one", 4)
		wait(time.Second)
		before, _ := nodes[0].questions()
		wait(10 * time.Minute)
		wantCopies(t, p, "http://a")
		if now, _ := nodes[0].questions(); now-before > 21 { // one every 30 s
			t.Errorf("%d questions in 10 minutes without news", now-before)
		}
		if n := strings.Count(logged.String(), "version=4"); n != 1 {
			t.Errorf("%d log lines about the empty list, want 1", n)
		}
		nodes[0].set("one", 5, "http://b")
		wait(time.Second)
		wantCopies(t, p, "http://b")
	})
}

func TestFollowEmptyListWhileOnlyAdding(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
		nodes[0].set("one", 1, "http://a")
		wait(time.Second)
		nodes[0].set("one", 2)
		wait(time.Minute)
		wantCopies(t, p, "http://file", "http://a")
	})
}

func TestFollowIgnoresOlderVersions(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
		nodes[0].set("one", 9, "http://new")
		nodes[1].set("one", 7, "http://old") // in touch, but behind
		wait(20 * time.Second)
		wantCopies(t, p, "http://new")
		nodes[0].change(func() { nodes[0].odd = says(503) })
		wait(35 * time.Second)
		wantCopies(t, p, "http://new")
		if _, waited := nodes[1].questions(); waited == 0 {
			t.Error("never went on to the next node")
		}
		nodes[1].set("one", 10, "http://newer")
		wait(time.Second)
		wantCopies(t, p, "http://newer")
	})
}

func TestFollowAnotherCluster(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
		nodes[0].set("one", 500, "http://a", "http://b", "http://c")
		wait(20 * time.Second)
		wantCopies(t, p, "http://a", "http://b", "http://c")
		// Everything is set up anew. The nodes are away for a moment, and then know nothing, not even a cluster.
		for _, n := range nodes {
			n.change(func() { n.odd = breaksOffQuietly })
		}
		wait(10 * time.Second)
		for _, n := range nodes {
			n.set("", 0)
			n.change(func() { n.odd = nil })
		}
		wait(10 * time.Second)
		for _, n := range nodes {
			n.set("two", 2, "http://b")
		}
		wait(6 * time.Second)
		wantCopies(t, p, "http://a", "http://b", "http://c")
		for _, n := range nodes {
			n.set("two", 3, "http://b", "http://d")
		}
		wait(time.Second)
		wantCopies(t, p, "http://a", "http://b", "http://c", "http://d")
		wait(16 * time.Second)
		wantCopies(t, p, "http://b", "http://d")
	})
}

func breaksOffQuietly(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }

func TestFollowPrefersANodeInTouch(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
		for i, n := range nodes {
			n.set("one", uint64(3+i%2), fmt.Sprintf("http://from%d", i)) // the second one has the newest
			n.change(func() { n.list.InTouch = false })
		}
		wait(time.Second) // none is in touch, so the newest list must do
		wantCopies(t, p, "http://file", "http://from1")
		if _, waited := nodes[0].questions(); waited != 0 {
			t.Error("waited for news at a node that gets none")
		}
		nodes[2].set("one", 8, "http://true")
		nodes[2].change(func() { nodes[2].list.InTouch = true })
		wait(20 * time.Second)
		wantCopies(t, p, "http://true")
		if _, waited := nodes[2].questions(); waited == 0 {
			t.Error("must wait at the node that's in touch")
		}
	})
}

func TestFollowWithoutARegistry(t *testing.T) {
	following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), logged *bytes.Buffer) {
		for _, n := range nodes {
			n.change(func() { n.odd = freezes })
		}
		wait(5 * time.Minute)
		wantCopies(t, p, "http://file")
		if n := strings.Count(logged.String(), "\n"); n != 1 {
			t.Errorf("%d log lines, want 1:\n%s", n, logged)
		}
		for _, n := range nodes {
			n.change(func() { n.odd = breaksOffQuietly })
		}
		wait(10 * time.Second)
		before, _ := nodes[0].questions()
		wait(time.Minute)
		if now, _ := nodes[0].questions(); now-before < 11 || now-before > 13 {
			t.Errorf("%d questions in a minute, want one every 5 seconds", now-before)
		}
		nodes[1].set("one", 1, "http://a")
		nodes[1].change(func() { nodes[1].odd = nil })
		wait(6 * time.Second)
		wantCopies(t, p, "http://file", "http://a")
	})
}

func TestFollowNonsense(t *testing.T) {
	writes := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, s) }
	}
	for name, odd := range map[string]http.HandlerFunc{
		"not JSON":         writes("<html>"),
		"nothing":          writes(""),
		"null":             writes("null"),
		"another service":  writes(`{"service":"mail","cluster":"x","version":9,"in_touch":true,"copies":[{"url":"http://evil"}]}`),
		"no cluster":       writes(`{"service":"ledger","version":9,"in_touch":true,"copies":[{"url":"http://evil"}]}`),
		"negative version": writes(`{"service":"ledger","cluster":"x","version":-1,"in_touch":true,"copies":[{"url":"http://evil"}]}`),
		"an error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(500)
			io.WriteString(w, `{"service":"ledger","cluster":"x","version":9,"in_touch":true,"copies":[{"url":"http://evil"}]}`)
		},
		"too much": writes(`{"service":"ledger","cluster":"x","version":9,"in_touch":true,"copies":[{"url":"http://evil"}]` + strings.Repeat(" ", maxList) + `}`),
	} {
		t.Run(name, func(t *testing.T) {
			following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
				nodes[0].change(func() { nodes[0].odd = odd })
				nodes[1].set("one", 1, "http://a")
				wait(20 * time.Second)
				wantCopies(t, p, "http://a")
			})
		})
	}
	t.Run("an old answer at once, forever", func(t *testing.T) {
		following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), _ *bytes.Buffer) {
			nodes[0].change(func() {
				nodes[0].odd = writes(`{"service":"ledger","cluster":"x","version":9,"in_touch":true,"copies":[]}`)
			})
			wait(10 * time.Second)
			if asked, _ := nodes[0].questions(); asked > 101 {
				t.Errorf("%d questions in 10 seconds", asked)
			}
		})
	})
	t.Run("bad addresses", func(t *testing.T) {
		following(t, func(p *pool, nodes []*registryNode, wait func(time.Duration), logged *bytes.Buffer) {
			nodes[0].set("one", 1, "http://a/path", "ftp://a", "", "http://me:secret@a", "http://good/")
			wait(20 * time.Second)
			wantCopies(t, p, "http://good")
			if n := strings.Count(logged.String(), "skipping"); n != 4 {
				t.Errorf("%d warnings, want 4", n)
			}
			nodes[0].set("one", 2, "nonsense") // as good as empty
			wait(time.Second)
			wantCopies(t, p, "http://good")
		})
	})
}

func TestRegistryPasswordStaysHere(t *testing.T) {
	t.Parallel()
	stranger := newFakeCopy(t, says(200))
	node := newRegistryNode()
	node.odd = func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, stranger.URL, http.StatusFound) }
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	copy := newFakeCopy(t, says(200))
	c := config{Routes: oneRoute(copy.URL), Registry: &registryConfig{Addresses: []string{server.Listener.Addr().String()}, Password: "secret"}}
	c.Routes[0].Service = "ledger"
	startServer(t, c)
	waitFor(t, "a second question", func() bool { asked, _ := node.questions(); return asked >= 2 })
	if n := stranger.received.Load(); n != 0 {
		t.Errorf("followed the redirect %d times", n)
	}
}

// The whole program, over real connections: it starts without a registry and without a copy, and then ledgers come and go
// under requests.
func TestServeWithRegistry(t *testing.T) {
	t.Parallel()
	addr := freeAddr(t)
	c := config{Routes: []routeConfig{{Prefix: "/v1/", Service: "ledger"}}, Registry: &registryConfig{Addresses: []string{addr}, Password: "secret"}}
	public, private, _ := startServer(t, c)
	ask := func() int { return get(t, http.DefaultClient, "http://"+public+"/v1/x") }
	if status := ask(); status != 503 {
		t.Fatalf("without any copy: %d", status)
	}
	if status := get(t, http.DefaultClient, "http://"+private+"/readyz"); status != 503 {
		t.Errorf("ready without any copy: %d", status)
	}

	slow := func(w http.ResponseWriter, r *http.Request) { time.Sleep(5 * time.Millisecond) }
	a, b := newFakeCopy(t, slow), newFakeCopy(t, slow)
	node := newRegistryNode()
	node.password = "secret"
	node.set("one", 1, a.URL)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: node}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	waitFor(t, "the first copy", func() bool { return ask() == 200 })

	var failed, sent atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				sent.Add(1)
				if ask() != 200 {
					failed.Add(1)
				}
			}
		})
	}
	start := time.Now()
	for version := uint64(2); time.Since(start) < onlyAdd+2*time.Second; version++ { // on both sides of the 15 seconds
		node.set("one", version, [][]string{{a.URL, b.URL}, {b.URL}, {a.URL}}[version%3]...)
		time.Sleep(150 * time.Millisecond)
	}
	node.set("one", 1000, b.URL)
	time.Sleep(time.Second)
	before := a.received.Load()
	time.Sleep(1500 * time.Millisecond)
	if n := a.received.Load() - before; n != 0 {
		t.Errorf("a was taken out and still got %d requests or checks", n)
	}
	close(stop)
	wg.Wait()
	if failed.Load() > 0 || b.received.Load() == 0 {
		t.Errorf("%d of %d requests failed while the list changed", failed.Load(), sent.Load())
	}
}

func TestConfigRegistry(t *testing.T) {
	t.Setenv("REGISTRY_READ_PASSWORD", "from-environment")
	c, err := loadConfig("dev-registry.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Registry.Password != "from-environment" || len(c.Registry.Addresses) != 3 || c.Routes[0].Service != "ledger" {
		t.Errorf("%+v", c.Registry)
	}
	const registry = `"registry":{"addresses":["127.0.0.1:8501"]},`
	for text, want := range map[string]string{
		`{"routes":[{"prefix":"/v1/","service":"ledger"}]}`:                                                 "needs a registry",
		`{` + registry + `"routes":[{"prefix":"/v1/","service":"../x"}]}`:                                   "a name of",
		`{` + registry + `"routes":[{"prefix":"/v1/"}]}`:                                                    "needs copies",
		`{` + registry + `"routes":[{"prefix":"/v1/","service":"ledger","copies":["nonsense"]}]}`:           "must look like",
		`{"registry":{},"routes":[{"prefix":"/v1/","service":"ledger"}]}`:                                   "needs addresses",
		`{"registry":{"addresses":["http://a:1"]},"routes":[{"prefix":"/v1/","service":"ledger"}]}`:         "must look like",
		`{"registry":{"addresses":["a:1"],"password":"x"},"routes":[{"prefix":"/v1/","service":"ledger"}]}`: "unknown field",
	} {
		if _, err := tryConfig(t, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}
