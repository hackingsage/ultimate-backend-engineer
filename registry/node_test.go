package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// freeAddr finds a port below 32768: the system gives the higher ones to anybody at any time.
func freeAddr(t *testing.T) string {
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000))
		if l, err := net.Listen("tcp", addr); err == nil {
			l.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

// stuckFS is the real disk, until stuck: then no Sync returns.
type stuckFS struct {
	osFS
	gate sync.RWMutex
}

type stuckFile struct {
	file
	fs *stuckFS
}

func (s *stuckFS) OpenFile(name string, flag int) (file, error) {
	f, err := s.osFS.OpenFile(name, flag)
	if err != nil {
		return nil, err
	}
	return stuckFile{f, s}, nil
}

func (f stuckFile) Sync() error {
	f.fs.gate.RLock()
	defer f.fs.gate.RUnlock()
	return f.file.Sync()
}

// trio is three real nodes in this process, with real ports and files.
type trio struct {
	t     *testing.T
	c     config
	disks [3]*stuckFS
	stop  [3]func()
}

func newTrio(t *testing.T) *trio {
	small := maxAppend // the simulation's. Real nodes would need many seconds to catch up in such pieces
	maxAppend = 1 << 20
	t.Cleanup(func() { maxAppend = small }) // runs last, when all nodes have stopped
	tr := &trio{t: t, c: config{writePassword: "write", readPassword: "read", peerPassword: "peer"}}
	for i := range 3 {
		tr.c.Nodes = append(tr.c.Nodes, nodeConfig{Name: string(rune('a' + i)), Client: freeAddr(t), Peer: freeAddr(t), Dir: filepath.Join(t.TempDir(), "node")})
		tr.disks[i] = &stuckFS{}
	}
	must(t, tr.c.check())
	for i := range 3 {
		tr.start(i)
	}
	t.Cleanup(func() {
		for i := range 3 {
			tr.stop[i]()
		}
	})
	return tr
}

func (tr *trio) start(i int) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	log := slog.New(slog.NewTextHandler(tr.t.Output(), nil))
	go func() { done <- serve(ctx, tr.c, tr.c.Nodes[i].Name, tr.disks[i], log) }()
	tr.stop[i] = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			tr.t.Errorf("node %d: %v", i, err)
		}
	})
}

// It keeps enough connections open for all of a test's clients. With a new one for each request, Windows runs out of ports.
var testClient = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 200}}

// ask sends one request to one node. Its code is 0 if there's no answer.
func (tr *trio) ask(i int, password, method, path, body string) (code int, answer string) {
	req, err := http.NewRequest(method, "http://"+tr.c.Nodes[i].Client+path, strings.NewReader(body))
	must(tr.t, err)
	if password != "" {
		req.Header.Set("Authorization", "Bearer "+password)
	}
	resp, err := testClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (tr *trio) want(code, i int, method, path, body string) string {
	tr.t.Helper()
	got, answer := tr.ask(i, "write", method, path, body)
	if got != code {
		tr.t.Fatalf("%s %s at node %d: %d %s, want %d", method, path, i, got, answer, code)
	}
	return answer
}

func (tr *trio) list(i int, query string) (a answer) {
	tr.t.Helper()
	must(tr.t, json.Unmarshal([]byte(tr.want(200, i, "GET", "/v1/services/ledger"+query, "")), &a))
	return a
}

// leader waits until these nodes are in touch with the same leader, which can take changes, and returns it.
func (tr *trio) leader(nodes ...int) int {
	tr.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var leaders []int
		for _, i := range nodes {
			var s status
			if code, raw := tr.ask(i, "read", "GET", "/v1/status", ""); code == 200 && json.Unmarshal([]byte(raw), &s) == nil && s.InTouch && s.Leader != nil {
				leaders = append(leaders, *s.Leader)
			}
		}
		if len(leaders) == len(nodes) && len(slices.Compact(leaders)) == 1 {
			if code, _ := tr.ask(leaders[0], "read", "GET", "/v1/services/ledger?confirmed=true", ""); code == 200 {
				return leaders[0]
			}
		}
	}
	tr.t.Fatal("no leader after 20 seconds")
	return 0
}

func others(i int) (a, b int) { return (i + 1) % 3, (i + 2) % 3 }

const copy1, copy2 = "/v1/services/ledger/copies/one", "/v1/services/ledger/copies/two"

func TestThreeNodes(t *testing.T) {
	tr := newTrio(t)
	leader := tr.leader(0, 1, 2)
	a, b := others(leader)

	// Through a follower, and that follower knows it at once. A confirmed read shows it everywhere.
	tr.want(204, a, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	if l := tr.list(a, ""); len(l.Copies) != 1 || l.Copies[0] != (copyOf{"one", "http://127.0.0.1:8081", stateOK}) || !l.InTouch {
		t.Errorf("the node that made the change says %+v", l)
	}
	for i := range 3 {
		if l := tr.list(i, "?confirmed=true"); len(l.Copies) != 1 || l.Cluster == "" {
			t.Errorf("node %d says %+v", i, l)
		}
		tr.want(204, i, "POST", copy1+"/alive", "")
		tr.want(404, i, "POST", copy2+"/alive", "")
		tr.want(400, i, "PUT", copy2, `{"url":"file:///etc/passwd"}`)
	}
	tr.want(204, b, "DELETE", copy2, "") // it was never there, which is fine

	// Whoever waits hears of a change at once, and with nothing new, after the time.
	version := tr.list(b, "?confirmed=true").Version
	began := time.Now()
	if l := tr.list(b, fmt.Sprintf("?after=%d&wait=1s", version)); l.Version != version || time.Since(began) < time.Second {
		t.Errorf("nothing new, but %+v after %v", l, time.Since(began))
	}
	news := make(chan answer)
	go func() { news <- tr.list(b, fmt.Sprintf("?after=%d&wait=30s", version)) }()
	time.Sleep(200 * time.Millisecond)
	tr.want(204, a, "PUT", copy2, `{"url":"http://127.0.0.1:8082"}`)
	select {
	case l := <-news:
		if len(l.Copies) != 2 || l.Version <= version {
			t.Errorf("the news is %+v", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no news after 2 seconds")
	}

	// Without the leader, the others choose a new one. When it's back, it catches up.
	tr.stop[leader]()
	tr.leader(a, b)
	tr.want(204, a, "DELETE", copy1, "")
	tr.start(leader)
	tr.leader(0, 1, 2)
	if l := tr.list(leader, "?confirmed=true"); len(l.Copies) != 1 || l.Copies[0].ID != "two" {
		t.Errorf("the node that was away says %+v", l)
	}
}

func TestNoMajority(t *testing.T) {
	tr := newTrio(t)
	leader := tr.leader(0, 1, 2)
	a, b := others(leader)
	tr.want(204, leader, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	version := tr.list(leader, "").Version
	waiting := make(chan time.Duration)
	go func() {
		began := time.Now()
		tr.list(leader, fmt.Sprintf("?after=%d&wait=30s", version))
		waiting <- time.Since(began)
	}()
	time.Sleep(200 * time.Millisecond)
	tr.stop[a]()
	tr.stop[b]()
	if took := <-waiting; took > 8*time.Second {
		t.Errorf("who waited was told only after %v that this node is alone", took)
	}
	if l := tr.list(leader, ""); len(l.Copies) != 1 || l.InTouch {
		t.Errorf("a node that's alone says %+v", l)
	}
	tr.want(503, leader, "PUT", copy2, `{"url":"http://127.0.0.1:8082"}`)
	tr.want(503, leader, "GET", "/v1/services/ledger?confirmed=true", "")
	tr.start(a)
	tr.leader(leader, a)
	tr.want(204, leader, "PUT", copy2, `{"url":"http://127.0.0.1:8082"}`)
}

// ANCHOR: stuck_disk

// TestStuckDisk: the leader's disk doesn't answer any more, but its other goroutines still do. They mustn't pretend that all is well.
func TestStuckDisk(t *testing.T) {
	tr := newTrio(t)
	leader := tr.leader(0, 1, 2)
	a, b := others(leader)
	tr.want(204, leader, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	tr.disks[leader].gate.Lock()
	free := sync.OnceFunc(tr.disks[leader].gate.Unlock)
	defer free()
	if code, _ := tr.ask(leader, "write", "PUT", copy2, `{"url":"http://127.0.0.1:8082"}`); code != 503 {
		t.Errorf("a leader that can't save says %d to a change", code)
	}
	tr.leader(a, b)
	tr.want(204, a, "DELETE", copy1, "")
	if l := tr.list(leader, ""); l.InTouch {
		t.Errorf("a node with a stuck disk says %+v", l)
	}
	tr.want(503, leader, "GET", "/v1/services/ledger?confirmed=true", "")
	free()
	tr.leader(0, 1, 2)
	for _, c := range tr.list(leader, "?confirmed=true").Copies {
		if c.ID == "one" {
			t.Error("the old leader still has the copy that signed off")
		}
	}
}

// ANCHOR_END: stuck_disk

// TestLostFolder: a node whose disk is new gets everything back from the others.
func TestLostFolder(t *testing.T) {
	tr := newTrio(t)
	tr.leader(0, 1, 2)
	tr.want(204, 0, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	tr.stop[2]()
	must(t, os.RemoveAll(tr.c.Nodes[2].Dir))
	tr.start(2)
	tr.leader(0, 1, 2)
	if l := tr.list(2, "?confirmed=true"); len(l.Copies) != 1 {
		t.Errorf("the node with the new disk says %+v", l)
	}
}

// TestSnapshots: more entries than a log keeps, then all nodes start again, and one that missed everything catches up.
func TestSnapshots(t *testing.T) {
	tr := newTrio(t)
	tr.leader(0, 1, 2)
	tr.stop[2]()
	tr.leader(0, 1)
	var clients sync.WaitGroup
	for c := range 100 {
		clients.Go(func() {
			for range snapshotEvery / 100 {
				path := fmt.Sprintf("/v1/services/ledger/copies/c%d", c)
				if code, raw := tr.ask(c%2, "write", "PUT", path, fmt.Sprintf(`{"url":"http://127.0.0.1:%d"}`, 1000+c)); code != 204 {
					t.Errorf("%d %s", code, raw)
					return
				}
				if code, raw := tr.ask(c%2, "write", "DELETE", path, ""); code != 204 {
					t.Errorf("%d %s", code, raw)
					return
				}
			}
		})
	}
	clients.Wait()
	tr.want(204, 0, "PUT", copy1, `{"url":"http://127.0.0.1:8081"}`)
	before := tr.list(0, "")
	if _, err := os.Stat(filepath.Join(tr.c.Nodes[0].Dir, "snapshot.json")); err != nil {
		t.Error("there's no snapshot after so many entries:", err)
	}
	tr.start(2)
	tr.leader(0, 1, 2)
	if l := tr.list(2, "?confirmed=true"); l.Version != before.Version || !slices.Equal(l.Copies, before.Copies) {
		t.Errorf("the node that missed everything says %+v, want %+v", l, before)
	}
	for i := range 3 {
		tr.stop[i]()
	}
	for i := range 3 {
		tr.start(i)
	}
	tr.leader(0, 1, 2)
	for i := range 3 {
		if l := tr.list(i, "?confirmed=true"); l.Version != before.Version || l.Cluster != before.Cluster || !slices.Equal(l.Copies, before.Copies) {
			t.Errorf("after the restart, node %d says %+v, want %+v", i, l, before)
		}
	}
}

func TestOpenAPIMatchesRoutes(t *testing.T) {
	raw, err := os.ReadFile("openapi.yaml")
	must(t, err)
	var described, served []string
	path := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if m := regexp.MustCompile(`^  (/\S*):\s*$`).FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if m := regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`).FindStringSubmatch(line); m != nil && path != "" {
			described = append(described, strings.ToUpper(m[1])+" "+path)
		} else if regexp.MustCompile(`^\S`).MatchString(line) {
			path = ""
		}
	}
	for _, r := range (&node{}).routes() {
		served = append(served, r.method+" "+r.path)
	}
	slices.Sort(described)
	slices.Sort(served)
	if !slices.Equal(described, served) {
		t.Errorf("openapi.yaml: %q\nserver:       %q", described, served)
	}
}

// TestAccessMatrix asks every route with no password, a wrong one, and each of the three. A new route fails it until it has a row.
func TestAccessMatrix(t *testing.T) {
	tr := newTrio(t)
	passwords := []string{"", "wrong", "read", "write", "peer"}
	type want [5]bool // is this caller let in?
	read, write := want{2: true, 3: true}, want{3: true}
	table := map[string]want{
		"PUT /v1/services/{name}/copies/{id}":        write,
		"POST /v1/services/{name}/copies/{id}/alive": write,
		"DELETE /v1/services/{name}/copies/{id}":     write,
		"GET /v1/services/{name}":                    read,
		"GET /v1/services":                           read,
		"GET /v1/status":                             read,
		"GET /metrics":                               read,
		"GET /healthz":                               {true, true, true, true, true},
	}
	tr.leader(0, 1, 2)
	for _, r := range (&node{}).routes() {
		row, there := table[r.method+" "+r.path]
		if !there {
			t.Errorf("%s %s has no row in this test", r.method, r.path)
		}
		for i, password := range passwords {
			code, _ := tr.ask(0, password, r.method, strings.NewReplacer("{name}", "ledger", "{id}", "one").Replace(r.path), "")
			if in := code != 401; code == 0 || in != row[i] {
				t.Errorf("%s %s with password %q: %d", r.method, r.path, password, code)
			}
		}
	}
	for _, path := range []string{"/raft", "/change", "/alive", "/confirmed"} {
		for _, password := range passwords {
			req, err := http.NewRequest("POST", "http://"+tr.c.Nodes[0].Peer+path, strings.NewReader("[]"))
			must(t, err)
			req.Header.Set("Authorization", "Bearer "+password)
			resp, err := http.DefaultClient.Do(req)
			must(t, err)
			resp.Body.Close()
			if in := resp.StatusCode != 401; in != (password == "peer") {
				t.Errorf("%s between nodes with password %q: %d", path, password, resp.StatusCode)
			}
		}
	}
}

func TestConfig(t *testing.T) {
	c, err := loadConfig("dev.json")
	must(t, err)
	if c.writePassword == "" && len(c.Nodes) != 3 {
		t.Errorf("%+v", c)
	}
	for name, spoil := range map[string]func(*config){
		"an even number":               func(c *config) { c.Nodes = c.Nodes[:2] },
		"a name twice":                 func(c *config) { c.Nodes[1].Name = c.Nodes[0].Name },
		"a folder twice":               func(c *config) { c.Nodes[1].Dir = c.Nodes[0].Dir },
		"an address twice":             func(c *config) { c.Nodes[1].Peer = c.Nodes[0].Client },
		"no port":                      func(c *config) { c.Nodes[1].Peer = "127.0.0.1" },
		"every address, no passwords":  func(c *config) { c.Nodes[1].Peer = "0.0.0.0:8601" },
		"another machine, no password": func(c *config) { c.Nodes[1].Client = "10.0.0.5:8501" },
	} {
		bad := config{Nodes: slices.Clone(c.Nodes)}
		spoil(&bad)
		if bad.check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// TestSavedBeforeSent: while the disk is stuck, the node must not let a vote or a "got it" out. The others would count on something that a
// power cut takes back.
func TestSavedBeforeSent(t *testing.T) {
	fs := &stuckFS{}
	d, v, s, log, err := openDisk(fs, t.TempDir())
	must(t, err)
	defer d.close()
	must(t, d.save(work{Vote: &vote{Term: 1, For: nobody, State: member}}))
	v = vote{Term: 1, For: nobody, State: member}
	quiet := slog.New(slog.DiscardHandler)
	p := newPeers(0, []string{"a", "b", "c"}, "", quiet) // nobody takes from its queues
	n, err := newNode(0, []string{"a", "b", "c"}, d, v, s, log, p, quiet)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error)
	go func() { ended <- n.run(ctx) }()
	defer func() { cancel(); must(t, <-ended) }()

	answers := map[string]string{msgAsk: msgVote, msgAppend: msgGot}
	yes := func(kind string) bool { // whether an answer of this kind has gone out
		for range len(p.queues[1]) {
			if m := <-p.queues[1]; m.Kind == kind && m.Yes {
				return true
			}
		}
		return false
	}
	// ANCHOR: saved_before_sent
	for _, m := range []message{
		{Kind: msgAsk, From: 1, Term: 5, State: member, Round: 1},
		{Kind: msgAppend, From: 1, Term: 5, State: member, Round: 2, Entries: []entry{{Index: 1, Term: 5}}},
	} {
		fs.gate.Lock()
		n.calls <- func(now time.Time) { n.raft.receive(m, now) }
		time.Sleep(300 * time.Millisecond)
		early := yes(answers[m.Kind])
		fs.gate.Unlock()
		if early {
			t.Errorf("the answer to %q went out before the disk had it", m.Kind)
		}
		for end := time.Now().Add(2 * time.Second); !yes(answers[m.Kind]); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no answer to %q, even with the disk working", m.Kind)
			}
		}
	}
	// ANCHOR_END: saved_before_sent
}

// ANCHOR: overtakes

// TestSignOffOvertakes: a copy signs off while its registration waits for the other nodes' disks. The list doesn't have it yet, but the log
// does, so "it isn't there anyway" would be wrong.
func TestSignOffOvertakes(t *testing.T) {
	tr := newTrio(t)
	leader := tr.leader(0, 1, 2)
	a, b := others(leader)
	tr.disks[a].gate.Lock()
	tr.disks[b].gate.Lock()
	var both sync.WaitGroup
	for _, method := range []string{"PUT", "DELETE"} {
		both.Go(func() {
			if code, raw := tr.ask(leader, "write", method, copy1, `{"url":"http://127.0.0.1:8081"}`); code != 204 {
				t.Errorf("%s: %d %s", method, code, raw)
			}
		})
		time.Sleep(200 * time.Millisecond)
	}
	tr.disks[a].gate.Unlock()
	tr.disks[b].gate.Unlock()
	both.Wait()
	if l := tr.list(leader, "?confirmed=true"); len(l.Copies) != 0 {
		t.Errorf("signed off, and still on the list: %+v", l.Copies)
	}
}

// ANCHOR_END: overtakes

// TestReadsShareARound: a hundred reads that wait at the same time must not cost a hundred trips to the other nodes.
func TestReadsShareARound(t *testing.T) {
	d, v, s, log, err := openDisk(osFS{}, t.TempDir())
	must(t, err)
	defer d.close()
	quiet := slog.New(slog.DiscardHandler)
	n, err := newNode(0, []string{"a"}, d, v, s, log, newPeers(0, []string{"a"}, "", quiet), quiet)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error)
	go func() { ended <- n.run(ctx) }()
	defer func() { cancel(); must(t, <-ended) }()
	eventually(t, "a leader", func() bool { return n.confirmedRead(ctx) == nil })

	var before, after uint64
	busy := make(chan struct{})
	n.calls <- func(time.Time) { before = n.raft.round; <-busy }
	var reads sync.WaitGroup
	for range 100 {
		reads.Go(func() {
			if err := n.confirmedRead(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	eventually(t, "all reads to wait", func() bool { return len(n.calls) == 100 })
	close(busy)
	reads.Wait()
	must(t, n.do(ctx, func(time.Time) { after = n.raft.round }))
	if after-before > 10 { // a few greetings may come in between
		t.Errorf("100 reads took %d rounds", after-before)
	}
}

// TestSignOffChecksNames: whatever goes into the log costs disk space on all nodes, even if it does nothing.
func TestSignOffChecksNames(t *testing.T) {
	tr := newTrio(t)
	tr.want(400, tr.leader(0, 1, 2), "DELETE", "/v1/services/ledger/copies/"+strings.Repeat("x", 5000), "")
}
