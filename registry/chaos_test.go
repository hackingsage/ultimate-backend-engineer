package main

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// relay passes connections on to an address, until it's cut: then it breaks those it has, and takes no new ones.
type relay struct {
	ln  net.Listener
	mu  sync.Mutex
	off bool
	all map[net.Conn]bool
}

func newRelay(t *testing.T, target string) *relay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	r := &relay{ln: ln, all: map[net.Conn]bool{}}
	t.Cleanup(func() { ln.Close(); r.cut(true) })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer r.drop(in)
				if !r.take(in) {
					return
				}
				out, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer r.drop(out)
				if !r.take(out) {
					return
				}
				go func() { io.Copy(out, in); out.Close() }()
				io.Copy(in, out)
			}()
		}
	}()
	return r
}

func (r *relay) addr() string { return r.ln.Addr().String() }

func (r *relay) take(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.off {
		r.all[c] = true
	}
	return !r.off
}

func (r *relay) drop(c net.Conn) {
	c.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.all, c)
}

func (r *relay) cut(off bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.off = off; off {
		for c := range r.all {
			c.Close()
		}
	}
}

// town is everything as separate programs: three nodes, the ledgers with their `run`, and the gateway.
type town struct {
	t                  *testing.T
	registry, api      string // the programs
	gateway            string
	env, ledgerEnv     []string
	nodes              [3]*exec.Cmd
	dirs               [3]string
	configs            [3]string
	clients            [3]string    // where the nodes listen
	front              [3]*relay    // the way of the gateway and of every run to a node
	between            [3][3]*relay // the way of one node to another
	ledgers            map[string]*ledger
	gatewayAt, adminAt string
	db                 *pgx.Conn
}

// ledger is one copy: a `registry run` with a ledger in it.
type ledger struct {
	run *exec.Cmd
	pid int // of the ledger itself
}

func newTown(t *testing.T) *town {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("TEST_DATABASE_URL is not set; the chaos test uses the ledger's test database")
	}
	w := &town{t: t, ledgers: map[string]*ledger{}, env: append(os.Environ(), "REGISTRY_WRITE_PASSWORD=write", "REGISTRY_READ_PASSWORD=read", "REGISTRY_PEER_PASSWORD=peer")}
	bin := t.TempDir()
	build := func(name, dir string) string {
		cmd := exec.Command("go", "build", "-o", filepath.Join(bin, name+".exe"), ".")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return filepath.Join(bin, name+".exe")
	}
	w.registry, w.api, w.gateway = build("registry", "."), build("api", "../api"), build("gateway", "../gateway")

	var peers, addrs [3]string
	for i := range 3 {
		w.clients[i], peers[i], w.dirs[i] = freeAddr(t), freeAddr(t), filepath.Join(bin, "node"+strconv.Itoa(i))
		w.front[i] = newRelay(t, w.clients[i])
		addrs[i] = w.front[i].addr()
	}
	for i := range 3 {
		var c config // each node has its own: it reaches the others only through relays
		for j := range 3 {
			peer := peers[j]
			if i != j {
				w.between[i][j] = newRelay(t, peers[j])
				peer = w.between[i][j].addr()
			}
			c.Nodes = append(c.Nodes, nodeConfig{Name: string(rune('a' + j)), Client: w.clients[j], Peer: peer, Dir: w.dirs[j]})
		}
		w.configs[i] = w.write("node"+strconv.Itoa(i)+".json", c)
	}
	w.env = append(w.env, "REGISTRY_ADDRESSES="+strings.Join(addrs[:], ","))
	t.Cleanup(w.end)
	for i := range 3 {
		w.startNode(i)
	}

	ctx := context.Background()
	schema := "test_" + strings.ToLower(crand.Text())
	url := base + "?search_path=" + schema
	var err error
	w.db, err = pgx.Connect(ctx, url)
	must(t, err)
	_, err = w.db.Exec(ctx, "create schema "+schema)
	must(t, err)
	t.Cleanup(func() {
		if _, err := w.db.Exec(ctx, "drop schema "+schema+" cascade"); err != nil {
			t.Error(err)
		}
		w.db.Close(ctx)
	})
	w.ledgerEnv = append(slices.Clone(w.env), "DATABASE_URL="+url+"&pool_max_conns=10")

	w.gatewayAt, w.adminAt = freeAddr(t), freeAddr(t)
	plenty := map[string]int{"per_minute": 1e9, "burst": 1e9}
	settings := w.write("gateway.json", map[string]any{"listen": w.gatewayAt, "admin": w.adminAt, "registry": map[string]any{"addresses": addrs},
		"limits": map[string]any{"address": plenty, "login": plenty, "token": plenty},
		"routes": []any{map[string]any{"prefix": "/v1/", "service": "ledger", "try_timeout": "1s", "total_timeout": "10s"}}})
	gateway := w.command(w.env, w.gateway, "serve", settings)
	must(t, gateway.Start())
	t.Cleanup(func() { gateway.Process.Kill(); gateway.Wait() })
	return w
}

func (w *town) write(name string, v any) string {
	raw, err := json.Marshal(v)
	must(w.t, err)
	path := filepath.Join(filepath.Dir(w.registry), name)
	must(w.t, os.WriteFile(path, raw, 0o600))
	return path
}

func (w *town) command(env []string, program string, args ...string) *exec.Cmd {
	cmd := exec.Command(program, args...)
	cmd.Env = env
	return cmd
}

func (w *town) startNode(i int) {
	w.nodes[i] = w.command(w.env, w.registry, "serve", w.configs[i], string(rune('a'+i)))
	must(w.t, w.nodes[i].Start())
}

func (w *town) killNode(i int) {
	w.nodes[i].Process.Kill()
	w.nodes[i].Wait()
}

var pidInLog = regexp.MustCompile(`msg=started.* pid=(\d+)`)

// startLedger starts a copy at a new port, and returns its URL.
func (w *town) startLedger() string {
	addr := freeAddr(w.t)
	url := "http://" + addr
	cmd := w.command(append(slices.Clone(w.ledgerEnv), "ADDR="+addr), w.registry, "run", "--name", "ledger", "--url", url, "--ready", "/readyz", "--", w.api, "serve")
	out, err := cmd.StderrPipe()
	must(w.t, err)
	must(w.t, cmd.Start())
	l := &ledger{run: cmd}
	w.ledgers[url] = l
	lines := bufio.NewScanner(out)
	for l.pid == 0 && lines.Scan() {
		if m := pidInLog.FindStringSubmatch(lines.Text()); m != nil {
			l.pid, _ = strconv.Atoi(m[1])
		}
	}
	if l.pid == 0 {
		w.t.Fatal("run didn't say which program it started")
	}
	go io.Copy(io.Discard, out)
	return url
}

// killLedger kills the ledger, and first its `run` too if the whole machine is supposed to die.
func (w *town) killLedger(url string, machine bool) {
	l := w.ledgers[url]
	delete(w.ledgers, url)
	if machine {
		l.run.Process.Kill()
	}
	if p, err := os.FindProcess(l.pid); err == nil {
		p.Kill()
		p.Release()
	}
	go l.run.Wait()
}

func (w *town) end() {
	for url := range w.ledgers {
		w.killLedger(url, true)
	}
	for i := range 3 {
		if w.nodes[i] != nil {
			w.killNode(i)
		}
	}
	time.Sleep(300 * time.Millisecond) // Windows lets go of the files a moment later
}

func (w *town) get(addr, path string) []byte {
	req, err := http.NewRequest("GET", "http://"+addr+path, nil)
	must(w.t, err)
	req.Header.Set("Authorization", "Bearer read")
	resp, err := testClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil
	}
	return raw
}

func (w *town) answer(i int, query string) (a answer) {
	json.Unmarshal(w.get(w.clients[i], "/v1/services/ledger"+query), &a) // without an answer, it's empty
	return a
}

// listed is the state of every copy that this node has on its list, by URL.
func (w *town) listed(i int, query string) map[string]string {
	a := w.answer(i, query)
	states := map[string]string{}
	for _, c := range a.Copies {
		states[c.URL] = c.State
	}
	return states
}

var copyInMetrics = regexp.MustCompile(`gateway_copy_state\{copy="([^"]+)",state="([^"]+)"`)

// atGateway is the state of every copy that the gateway knows, by URL.
func (w *town) atGateway() map[string]string {
	states := map[string]string{}
	for _, m := range copyInMetrics.FindAllStringSubmatch(string(w.get(w.adminAt, "/metrics")), -1) {
		states[m[1]] = m[2]
	}
	return states
}

func (w *town) waitFor(what string, limit time.Duration, done func() bool) {
	w.t.Helper()
	for start := time.Now(); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > limit {
			w.t.Fatalf("gave up waiting for %s. Running: %v; listed: %v, %v, %v; the gateway has %v", what, slices.Sorted(maps.Keys(w.ledgers)),
				w.listed(0, ""), w.listed(1, ""), w.listed(2, ""), w.atGateway())
		}
	}
}

// settled says whether the registry and the gateway know exactly the ledgers that run.
func (w *town) settled() bool {
	lists := []map[string]string{w.atGateway()}
	for i := range 3 {
		lists = append(lists, w.listed(i, "?confirmed=true"))
	}
	for _, list := range lists {
		if len(list) != len(w.ledgers) {
			return false
		}
		for url := range w.ledgers {
			if list[url] != stateOK {
				return false
			}
		}
	}
	return true
}

// ANCHOR: chaos

// TestChaos: people pay through the gateway for minutes. Meanwhile ledgers come, go, die and move to other ports, and nodes of the
// registry are killed and cut off. No payment may fail or happen twice.
func TestChaos(t *testing.T) {
	w := newTown(t)
	password := crand.Text()
	for _, args := range [][]string{{"migrate"}, {"create-admin", "admin@example.com"}} {
		cmd := w.command(w.ledgerEnv, w.api, args...)
		cmd.Stdin = strings.NewReader(password)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	for range 3 {
		w.startLedger()
	}
	w.waitFor("the first three ledgers", 40*time.Second, w.settled)

	var token string
	send := func(method, path, key string, body any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, "http://"+w.gatewayAt+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := testClient.Do(req)
		if err != nil {
			return 0, map[string]any{"error": err.Error()}
		}
		defer resp.Body.Close()
		var answer map[string]any
		json.NewDecoder(resp.Body).Decode(&answer)
		return resp.StatusCode, answer
	}
	prepare := func(path string, body map[string]any) map[string]any {
		code, answer := send("POST", path, "start", body)
		if code/100 != 2 {
			t.Fatalf("%s: %d %v", path, code, answer)
		}
		return answer
	}
	token = prepare("/v1/sessions", map[string]any{"email": "admin@example.com", "password": password})["token"].(string)
	from := prepare("/v1/accounts", map[string]any{"name": "from", "currency": "INR"})["id"]
	to := prepare("/v1/accounts", map[string]any{"name": "to", "currency": "INR"})["id"]
	prepare("/v1/deposits", map[string]any{"to_account": from, "amount": 100_000_000, "currency": "INR"})

	var paid, failed atomic.Int64
	var over atomic.Bool
	var people sync.WaitGroup
	for range 8 {
		people.Go(func() {
			for !over.Load() {
				code, answer := send("POST", "/v1/transfers", crand.Text(), map[string]any{"from_account": from, "to_account": to, "amount": 1, "currency": "INR"})
				if code == 201 {
					paid.Add(1)
				} else if failed.Add(1) <= 5 {
					t.Errorf("paying: %d %v", code, answer)
				}
				time.Sleep(20 * time.Millisecond) // the registry is on trial here, not the ledger's speed
			}
		})
	}
	defer func() { over.Store(true); people.Wait() }()

	some := func() string { return slices.Collect(maps.Keys(w.ledgers))[rand.IntN(len(w.ledgers))] }
	step := func(name string, limit time.Duration, trouble func()) {
		began, before := time.Now(), paid.Load()
		trouble()
		w.waitFor("a true list after: "+name, limit, w.settled)
		t.Logf("%-60s %5.1f s, %d payments", name, time.Since(began).Seconds(), paid.Load()-before)
	}
	soon := 20 * time.Second // less than it takes to remove a silent copy, so that a lost sign-off is noticed
	for range 2 {
		step("a ledger crashes, and starts again at another port", soon, func() {
			w.killLedger(some(), false)
			w.startLedger()
		})
		step("a node dies while a ledger moves", soon, func() {
			i := rand.IntN(3)
			w.killNode(i)
			w.startLedger()
			w.killLedger(some(), false)
			w.startNode(i)
		})
		step("a node is cut off from the others, but not from programs", soon, func() {
			i := rand.IntN(3)
			cut := func(off bool) {
				for j := range 3 {
					if i != j {
						w.between[i][j].cut(off)
						w.between[j][i].cut(off)
					}
				}
			}
			cut(true)
			w.startLedger()
			w.killLedger(some(), false)
			time.Sleep(4 * time.Second)
			cut(false)
		})
		step("a node loses its disk", soon, func() {
			i := rand.IntN(3)
			w.killNode(i)
			w.waitFor("the folder to be free", 5*time.Second, func() bool { return os.RemoveAll(w.dirs[i]) == nil })
			w.startLedger()
			w.startNode(i)
			w.killLedger(some(), false)
		})
	}
	step("a whole machine dies, so nobody signs its ledger off", 70*time.Second, func() {
		w.startLedger()
		w.killLedger(some(), true)
	})

	// ANCHOR: chaos_away
	// For 40 seconds, nobody reaches the registry: longer than it takes to remove a silent copy.
	before := paid.Load()
	running := slices.Sorted(maps.Keys(w.ledgers))
	step("nobody reaches the registry for 40 seconds", 60*time.Second, func() {
		for _, r := range w.front {
			r.cut(true)
		}
		time.Sleep(40 * time.Second)
		for i := range 3 {
			states := w.listed(i, "")
			if !slices.Equal(slices.Sorted(maps.Keys(states)), running) {
				t.Errorf("node %d has forgotten healthy ledgers: %v, want %v", i, states, running)
			}
			for url, state := range states {
				if state != stateUnsure {
					t.Errorf("node %d says %s about %s, which was silent for 40 seconds", i, state, url)
				}
			}
		}
		for _, r := range w.front {
			r.cut(false)
		}
	})
	if n := paid.Load() - before; n < 1000 {
		t.Errorf("only %d payments while the registry was away", n)
	}
	// ANCHOR_END: chaos_away

	old := w.answer(0, "?confirmed=true")
	step("all nodes start again at once", soon, func() {
		for i := range 3 {
			w.killNode(i)
		}
		for i := range 3 {
			w.startNode(i)
		}
	})

	// If they had forgotten everything, the programs would have registered again, and nobody would have noticed.
	if now := w.answer(0, "?confirmed=true"); now.Cluster != old.Cluster || now.Version < old.Version {
		t.Errorf("after the restart, the registry is %s at version %d, and not %s at %d", now.Cluster, now.Version, old.Cluster, old.Version)
	}

	over.Store(true)
	people.Wait()
	var inBooks int64
	must(t, w.db.QueryRow(context.Background(), "select count(*) from transfers where kind = 'transfer'").Scan(&inBooks))
	if inBooks != paid.Load() || failed.Load() > 0 {
		t.Errorf("%d payments were confirmed and %d failed; the ledger has %d", paid.Load(), failed.Load(), inBooks)
	}
	if out, err := w.command(w.ledgerEnv, w.api, "reconcile").CombinedOutput(); err != nil {
		t.Errorf("the ledger's books: %v\n%s", err, out)
	}
	fmt.Fprintf(t.Output(), "%d payments, each exactly once\n", inBooks)
}

// ANCHOR_END: chaos
