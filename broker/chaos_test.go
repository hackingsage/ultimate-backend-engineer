package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The chaos test runs the real programs: a broker, two ledgers that send their events to it, and readers in a group. It kills
// them again and again while customers move money. In the end, the readers must know every account's balance exactly.
// It needs the ledger's database: TEST_DATABASE_URL, as for api/.

var nextPort atomic.Int64

func init() { nextPort.Store(24000 + randv2.Int64N(4000)) }

// freeAddr finds an address that a program can come back to after a restart. The system takes ports for outgoing connections
// from 32768 upwards, so one of those could be gone by then.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", nextPort.Add(1))
		if ln, err := net.Listen("tcp", addr); err == nil {
			ln.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

func build(t *testing.T, dir, name string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = dir
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, msg)
	}
	return out
}

// proc is a program that the test can kill and start again.
type proc struct {
	t       *testing.T
	program string
	args    []string
	env     []string
	ready   string // a word in the line that it prints once it's listening
	mu      sync.Mutex
	cmd     *exec.Cmd
}

// start starts the program, and waits until it listens. Right after a kill, Windows may still hold on to the old port for a
// moment: then it tries again.
func (p *proc) start() {
	p.t.Helper()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		said, ok := p.try()
		if ok {
			return
		}
		if !strings.Contains(said, "bind") || time.Since(start) > 5*time.Second {
			p.t.Fatalf("%s did not start:\n%s", filepath.Base(p.program), said)
		}
	}
}

func (p *proc) try() (said string, ok bool) {
	cmd := exec.Command(p.program, p.args...)
	cmd.Env = p.env
	out, err := cmd.StdoutPipe()
	if err != nil {
		p.t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	var all strings.Builder
	for {
		line, err := lines.ReadString('\n')
		all.WriteString(line)
		if err != nil {
			cmd.Wait()
			return all.String(), false
		}
		if strings.Contains(line, p.ready) {
			break
		}
	}
	go io.Copy(io.Discard, lines)
	p.mu.Lock()
	p.cmd = cmd
	p.mu.Unlock()
	return "", true
}

func (p *proc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		p.cmd = nil
	}
}

// ANCHOR: reader

// balances is what the readers know: their own little database, shared by all members of the group.
type balances struct {
	mu      sync.Mutex
	last    map[string]int64 // per account: the last entry applied
	balance map[string]int64 // per account: the sum of what was applied
	gaps    []string
	applied atomic.Int64
	skipped atomic.Int64 // duplicates
}

type ledgerEvent struct {
	Entry        int64  `json:"entry"`
	Previous     int64  `json:"previous"`
	Account      string `json:"account"`
	Amount       int64  `json:"amount"`
	BalanceAfter int64  `json:"balance_after"`
}

// apply counts an event once: an entry that isn't newer than the last one is a duplicate, and one whose previous entry
// isn't the last one means that something is missing.
func (b *balances) apply(e ledgerEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := b.last[e.Account]
	switch {
	case e.Entry <= last:
		b.skipped.Add(1)
		return
	case e.Previous != last:
		b.gaps = append(b.gaps, fmt.Sprintf("account %s: entry %d follows %d, but we last saw %d", e.Account, e.Entry, e.Previous, last))
		return // and never move past it: everything after it would be wrong too
	}
	b.last[e.Account] = e.Entry
	b.balance[e.Account] += e.Amount
	if b.balance[e.Account] != e.BalanceAfter {
		b.gaps = append(b.gaps, fmt.Sprintf("account %s: the sum is %d, the event says %d", e.Account, b.balance[e.Account], e.BalanceAfter))
	}
	b.applied.Add(1)
}

// ANCHOR_END: reader

type client struct {
	base, password string
	http           *http.Client
}

// call sends JSON and decodes the answer. It returns the status, or an error if there was no answer.
func (c client) call(ctx context.Context, method, path string, body, out any) (int, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.password)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode < 300 {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, err
}

// member reads its partitions until ctx ends, and starts again whenever the group changes or the broker is gone.
func member(ctx context.Context, c client, group, name string, b *balances) {
	for ctx.Err() == nil {
		var a struct {
			Generation int64
			Partitions map[string][]int
		}
		if s, err := c.call(ctx, "POST", "/groups/"+group+"/join", map[string]any{"member": name, "topics": []string{"ledger.entries"}}, &a); err != nil || s != 200 {
			pauseFor(ctx, 100*time.Millisecond)
			continue
		}
		var p struct{ Progress map[string]map[int]int64 }
		if s, err := c.call(ctx, "GET", "/groups/"+group+"/progress", nil, &p); err != nil || s != 200 {
			continue
		}
		progress := p.Progress["ledger.entries"]
		if progress == nil {
			progress = map[int]int64{} // nobody has committed anything yet
		}
		read(ctx, c, group, name, a.Generation, a.Partitions["ledger.entries"], progress, b)
	}
}

// read goes round its partitions until something goes wrong. Then the member joins again.
func read(ctx context.Context, c client, group, name string, generation int64, partitions []int, progress map[int]int64, b *balances) {
	beat := time.Now()
	for ctx.Err() == nil {
		for _, p := range partitions {
			var f struct {
				Events []struct{ Value ledgerEvent }
				Next   int64
			}
			s, err := c.call(ctx, "GET", fmt.Sprintf("/topics/ledger.entries/partitions/%d/events?offset=%d&wait_ms=50", p, progress[p]), nil, &f)
			if err != nil || s != 200 {
				return
			}
			for _, e := range f.Events {
				b.apply(e.Value)
			}
			if f.Next == progress[p] {
				continue
			}
			progress[p] = f.Next
			body := map[string]any{"member": name, "generation": generation, "progress": map[string]map[int]int64{"ledger.entries": {p: f.Next}}}
			if s, err := c.call(ctx, "POST", "/groups/"+group+"/commit", body, nil); err != nil || s != 200 {
				return
			}
		}
		if time.Since(beat) > 2*time.Second {
			if s, err := c.call(ctx, "POST", "/groups/"+group+"/heartbeat", map[string]any{"member": name, "generation": generation}, nil); err != nil || s != 200 {
				return
			}
			beat = time.Now()
		}
	}
}

func pauseFor(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

type chaos struct {
	t        *testing.T
	api      string
	env      []string
	broker   *proc
	brokerAt string
	dataDir  string
	ledgers  []*proc
	ledgerAt []string
	readPass string
	db       *pgx.Conn
}

func startChaos(t *testing.T) *chaos {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("TEST_DATABASE_URL is not set; the broker's chaos test uses the ledger's test database")
	}
	c := &chaos{t: t, api: build(t, "../api", "api.exe"), readPass: rand.Text(), dataDir: filepath.Join(t.TempDir(), "data")}
	program := build(t, ".", "broker.exe")
	writePass := rand.Text()
	c.brokerAt = freeAddr(t)
	cfg, _ := json.Marshal(map[string]any{"addr": c.brokerAt, "data_dir": c.dataDir,
		"topics": []map[string]any{{"name": "ledger.entries", "partitions": 4}}})
	cfgFile := filepath.Join(t.TempDir(), "broker.json")
	if err := os.WriteFile(cfgFile, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	c.broker = &proc{t: t, program: program, args: []string{"serve", cfgFile}, ready: "listening",
		env: append(os.Environ(), "BROKER_WRITE_PASSWORD="+writePass, "BROKER_READ_PASSWORD="+c.readPass)}
	c.broker.start()
	t.Cleanup(c.broker.kill)

	// Ledgers in a schema of their own.
	schema := "test_" + strings.ToLower(rand.Text())
	url := base + "?search_path=" + schema
	db, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	c.db = db
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "drop schema "+schema+" cascade"); err != nil {
			t.Error(err)
		}
		db.Close(context.Background())
	})
	c.env = append(os.Environ(), "DATABASE_URL="+url+"&pool_max_conns=10", "BROKER_URL=http://"+c.brokerAt, "BROKER_PASSWORD="+writePass)
	c.run("", "migrate")
	return c
}

// run runs a command of the ledger's and returns what it printed.
func (c *chaos) run(stdin string, args ...string) string {
	c.t.Helper()
	cmd := exec.Command(c.api, args...)
	cmd.Env, cmd.Stdin = c.env, strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.t.Fatalf("api %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// ANCHOR: chaos
func TestChaos(t *testing.T) {
	c := startChaos(t)
	adminPassword := rand.Text()
	c.run(adminPassword, "create-admin", "admin@example.com")
	for range 2 {
		addr := freeAddr(t)
		l := &proc{t: t, program: c.api, args: []string{"serve"}, env: append(slices.Clip(c.env), "ADDR="+addr), ready: "listening"} // Clip: each its own copy
		l.start()
		t.Cleanup(l.kill)
		c.ledgers, c.ledgerAt = append(c.ledgers, l), append(c.ledgerAt, addr)
	}
	httpc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	ledger := func(i int) client { return client{base: "http://" + c.ledgerAt[i%2], http: httpc} }

	// Customers: thirty accounts with money in them.
	var token struct{ Token string }
	if s, err := ledger(0).call(context.Background(), "POST", "/v1/sessions", map[string]string{"email": "admin@example.com", "password": adminPassword}, &token); err != nil || s != 201 {
		t.Fatalf("login: %d %v", s, err)
	}
	// keep sends a request to one ledger after the other until one answers. The key makes repeating it safe.
	keep := func(path string, body, out any) int {
		key := rand.Text()
		for i := randv2.IntN(2); ; i++ {
			raw, _ := json.Marshal(body)
			req, _ := http.NewRequest("POST", ledger(i).base+path, bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+token.Token)
			req.Header.Set("Idempotency-Key", key)
			resp, err := httpc.Do(req)
			if err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if out != nil && resp.StatusCode < 300 {
				json.NewDecoder(resp.Body).Decode(out)
			}
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return resp.StatusCode
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	var accounts []string
	for range 30 {
		var a struct{ ID string }
		if s := keep("/v1/accounts", map[string]string{"name": "customer", "currency": "INR"}, &a); s != 201 {
			t.Fatalf("account: %d", s)
		}
		accounts = append(accounts, a.ID)
		if s := keep("/v1/deposits", map[string]any{"to_account": a.ID, "amount": 10_000, "currency": "INR"}, nil); s != 201 {
			t.Fatalf("deposit: %d", s)
		}
	}

	// Readers: three members of one group, each of which can be killed and replaced.
	b := &balances{last: map[string]int64{}, balance: map[string]int64{}}
	reader := client{base: "http://" + c.brokerAt, password: c.readPass, http: httpc}
	type running struct{ stop context.CancelFunc }
	var readers [3]running
	var readersDone sync.WaitGroup
	startReader := func(i int) {
		ctx, stop := context.WithCancel(context.Background())
		readers[i] = running{stop}
		name := fmt.Sprintf("reader-%d-%s", i, rand.Text()[:6]) // a new name: the old one died without leaving
		readersDone.Go(func() { member(ctx, reader, "balances", name, b) })
	}
	for i := range readers {
		startReader(i)
	}

	// Customers move money between their accounts, all the time.
	var over atomic.Bool
	var made, refused atomic.Int64
	var work sync.WaitGroup
	for range 12 {
		work.Go(func() {
			for !over.Load() {
				from, to := randv2.IntN(30), randv2.IntN(29)
				if to >= from {
					to++
				}
				switch s := keep("/v1/transfers", map[string]any{"from_account": accounts[from], "to_account": accounts[to],
					"amount": 1 + randv2.IntN(500), "currency": "INR"}, nil); s {
				case 201:
					made.Add(1)
				case 422:
					refused.Add(1) // not enough money: fine
				default:
					t.Errorf("transfer: %d", s)
				}
			}
		})
	}

	// Meanwhile, something dies.
	rounds := map[string]int{}
	for i := range 15 {
		time.Sleep(time.Duration(800+randv2.IntN(800)) * time.Millisecond)
		switch what := c.name(i); what {
		case "broker":
			c.broker.kill()
			time.Sleep(time.Duration(randv2.IntN(800)) * time.Millisecond)
			c.broker.start()
		case "ledger":
			n := randv2.IntN(2)
			c.ledgers[n].kill()
			time.Sleep(time.Duration(randv2.IntN(800)) * time.Millisecond)
			c.ledgers[n].start()
		case "reader":
			n := randv2.IntN(3)
			readers[n].stop()
			startReader(n)
		case "readers away": // they come back to a backlog in every partition. Readers that keep right up never notice
			// whether one account's events are spread over several partitions.
			for n := range readers {
				readers[n].stop()
			}
			time.Sleep(1500 * time.Millisecond)
			for n := range readers {
				startReader(n)
			}
		case "all at once":
			n, r := randv2.IntN(2), randv2.IntN(3)
			c.broker.kill()
			c.ledgers[n].kill()
			readers[r].stop()
			time.Sleep(500 * time.Millisecond)
			c.broker.start()
			c.ledgers[n].start()
			startReader(r)
		default:
			t.Fatal(what)
		}
		rounds[c.name(i)]++
	}
	over.Store(true)
	work.Wait()

	// Now everything must arrive: the outbox empties, and the readers catch up.
	c.caughtUp(b, accounts, 60*time.Second)
	for i := range readers {
		readers[i].stop()
	}
	readersDone.Wait()
	c.check(b, accounts, "the readers")
	t.Logf("%v; %d transfers, %d refused; readers applied %d events and skipped %d duplicates",
		rounds, made.Load(), refused.Load(), b.applied.Load(), b.skipped.Load())

	// ANCHOR_END: chaos

	// ANCHOR: lost_disk
	// The broker's disk is lost. The book's order: readers stop (they have), resend runs, the new broker starts, the readers
	// start over from nothing.
	c.broker.kill()
	if err := os.RemoveAll(c.dataDir); err != nil {
		t.Fatal(err)
	}
	t.Log(strings.TrimSpace(c.run("", "events", "resend", "--since", "2000-01-01T00:00:00Z")))
	c.broker.start()
	fresh := &balances{last: map[string]int64{}, balance: map[string]int64{}}
	ctx, stop := context.WithCancel(context.Background())
	var again sync.WaitGroup
	again.Go(func() { member(ctx, reader, "balances", "after-the-loss", fresh) })
	c.caughtUp(fresh, accounts, 60*time.Second)
	stop()
	again.Wait()
	c.check(fresh, accounts, "after the lost disk")
	// ANCHOR_END: lost_disk
	c.run("", "reconcile")
}

func (c *chaos) name(i int) string {
	return []string{"broker", "ledger", "reader", "readers away", "all at once"}[i%5]
}

// caughtUp waits until the outbox is empty and the readers know the last entry of every account.
func (c *chaos) caughtUp(b *balances, accounts []string, limit time.Duration) {
	c.t.Helper()
	want := c.lastEntries(accounts)
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		b.mu.Lock()
		done, gaps := true, len(b.gaps)
		for a, entry := range want {
			done = done && b.last[a] == entry
		}
		b.mu.Unlock()
		if done || gaps > 0 {
			return
		}
		if time.Since(start) > limit {
			c.t.Fatalf("the readers didn't catch up in %v", limit)
		}
	}
}

// check compares what the readers know with the ledger's books.
func (c *chaos) check(b *balances, accounts []string, who string) {
	c.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, g := range b.gaps {
		c.t.Errorf("%s: %s", who, g)
	}
	balances := c.balances(accounts)
	for _, a := range accounts {
		if b.balance[a] != balances[a] {
			c.t.Errorf("%s: account %s holds %d, the readers think %d", who, a, balances[a], b.balance[a])
		}
	}
}

func (c *chaos) lastEntries(accounts []string) map[string]int64 {
	return c.query(accounts, "select coalesce(max(id), 0) from entries where account_id = $1")
}

func (c *chaos) balances(accounts []string) map[string]int64 {
	return c.query(accounts, "select balance from accounts where id = $1")
}

func (c *chaos) query(accounts []string, sql string) map[string]int64 {
	c.t.Helper()
	out := map[string]int64{}
	for _, a := range accounts {
		var n int64
		if err := c.db.QueryRow(context.Background(), sql, a).Scan(&n); err != nil {
			c.t.Fatal(err)
		}
		out[a] = n
	}
	return out
}
