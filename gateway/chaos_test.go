package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: relay
// relay sits between the gateway and a ledger, and can misbehave in ways that a killed program can't.
type relay struct {
	ln     net.Listener
	target string
	frozen atomic.Bool // passes nothing on, in either direction, and keeps all connections open
	mute   atomic.Bool // passes requests on, but no answers: the work gets done and nobody hears of it
}

func (r *relay) run() {
	for {
		in, err := r.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer in.Close()
			out, err := net.Dial("tcp", r.target)
			if err != nil {
				return // the ledger is dead: the gateway sees a connection that breaks at once
			}
			defer out.Close()
			go func() {
				r.pass(out, in, &r.frozen)
				out.Close()
			}()
			r.pass(in, out, &r.frozen, &r.mute)
		}()
	}
}

// pass copies from one side to the other, and waits while any of the switches is on.
func (r *relay) pass(to, from net.Conn, switches ...*atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		for _, s := range switches {
			for s.Load() {
				time.Sleep(5 * time.Millisecond)
			}
		}
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// ANCHOR_END: relay

// ledgers is three real ledgers over one database.
type ledgers struct {
	program string
	env     []string
	db      *pgx.Conn
	procs   [3]*exec.Cmd
	addrs   [3]string
	relays  [3]*relay
}

var nextPort atomic.Int64

func init() { nextPort.Store(10000 + randv2.Int64N(4000)) }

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

func startLedgers(t *testing.T) (l *ledgers, adminPassword string) {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("TEST_DATABASE_URL is not set; the gateway's tests use the ledger's test database")
	}
	ctx := context.Background()
	schema := "test_" + strings.ToLower(rand.Text())
	url := base + "?search_path=" + schema
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(ctx, "drop schema "+schema+" cascade"); err != nil {
			t.Error(err)
		}
		db.Close(ctx)
	})
	l = &ledgers{db: db, program: filepath.Join(t.TempDir(), "api.exe"), env: append(os.Environ(), "DATABASE_URL="+url+"&pool_max_conns=10")}
	build := exec.Command("go", "build", "-o", l.program, ".")
	build.Dir = "../api"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	adminPassword = rand.Text()
	for _, args := range [][]string{{"migrate"}, {"create-admin", "admin@example.com"}} {
		cmd := exec.Command(l.program, args...)
		cmd.Env, cmd.Stdin = l.env, strings.NewReader(adminPassword)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	for i := range l.procs {
		l.addrs[i] = freeAddr(t)
		l.start(t, i)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		l.relays[i] = &relay{ln: ln, target: l.addrs[i]}
		go l.relays[i].run()
	}
	t.Cleanup(func() {
		for i := range l.procs {
			l.relays[i].ln.Close()
			l.kill(i)
		}
	})
	return l, adminPassword
}

func (l *ledgers) start(t *testing.T, i int) {
	t.Helper()
	cmd := exec.Command(l.program, "serve")
	cmd.Env = append(l.env, "ADDR="+l.addrs[i])
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	if _, err := lines.ReadBytes('\n'); err != nil {
		t.Fatalf("ledger %d did not start: %v", i, err)
	}
	go io.Copy(io.Discard, lines)
	l.procs[i] = cmd
}

func (l *ledgers) kill(i int) {
	l.procs[i].Process.Kill()
	l.procs[i].Wait()
}

func (l *ledgers) number(t *testing.T, sql string) (n int64) {
	t.Helper()
	if err := l.db.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type user struct {
	url, token string
	http       *http.Client
}

func (u user) send(method, path, key string, body any) (int, map[string]any, error) {
	raw, _ := json.Marshal(body)
	r, err := http.NewRequest(method, u.url+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	r.Header.Set("Authorization", "Bearer "+u.token)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	resp, err := u.http.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	var answer map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &answer)
	}
	return resp.StatusCode, answer, err
}

func (u user) must(t *testing.T, method, path, key string, body any) map[string]any {
	t.Helper()
	status, answer, err := u.send(method, path, key, body)
	if err != nil || status >= 300 {
		t.Fatalf("%s %s: %d %v %v", method, path, status, answer, err)
	}
	return answer
}

// ANCHOR: chaos
func TestChaos(t *testing.T) {
	l, adminPassword := startLedgers(t)
	c := config{Listen: freeAddr(t), Admin: freeAddr(t), Routes: []routeConfig{{Prefix: "/v1/",
		TryTimeout: duration{time.Second}, TotalTimeout: duration{6 * time.Second}}}}
	plenty := rate{1e9, 1e9}
	c.Limits = limitsConfig{plenty, plenty, plenty}
	for _, r := range l.relays {
		c.Routes[0].Copies = append(c.Routes[0].Copies, "http://"+r.ln.Addr().String())
	}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, c, slog.New(slog.DiscardHandler)) }()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()

	// Everything goes through the gateway, the preparations too.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 100}}
	login := func(email, password string) user {
		u := user{"http://" + c.Listen, "", client}
		u.token = u.must(t, "POST", "/v1/sessions", "", map[string]string{"email": email, "password": password})["token"].(string)
		return u
	}
	waitFor(t, "the gateway", func() bool {
		conn, err := net.Dial("tcp", c.Listen)
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
	admin := login("admin@example.com", adminPassword)
	from := admin.must(t, "POST", "/v1/accounts", "", map[string]string{"name": "from", "currency": "INR"})["id"]
	to := admin.must(t, "POST", "/v1/accounts", "", map[string]string{"name": "to", "currency": "INR"})["id"]
	admin.must(t, "POST", "/v1/deposits", "start", map[string]any{"to_account": from, "amount": 1_000_000, "currency": "INR"})

	var transfers, reads, opened, unsure atomic.Int64
	open := func() { // not safe to repeat: it may fail, but it must never happen twice
		status, answer, err := admin.send("POST", "/v1/accounts", "", map[string]string{"name": "account " + rand.Text(), "currency": "INR"})
		if err == nil && status == 201 {
			opened.Add(1)
		} else if err == nil && status >= 500 {
			unsure.Add(1)
		} else {
			t.Errorf("opening an account: %d %v %v", status, answer, err)
		}
	}
	var over atomic.Bool
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for i := 0; !over.Load(); i++ {
				switch i % 10 {
				case 0:
					open()
				case 1, 2, 3: // safe: must always work
					if status, answer, err := admin.send("GET", "/v1/transfers/00000000-0000-7000-8000-000000000000", "", nil); status != 404 || err != nil {
						t.Errorf("reading: %d %v %v", status, answer, err)
					}
					reads.Add(1)
				default: // safe, because of the key
					if status, answer, err := admin.send("POST", "/v1/transfers", rand.Text(),
						map[string]any{"from_account": from, "to_account": to, "amount": 1, "currency": "INR"}); status != 201 || err != nil {
						t.Errorf("paying: %d %v %v", status, answer, err)
					}
					transfers.Add(1)
				}
			}
		})
	}

	// Meanwhile, something goes wrong with one of the three, and sometimes with two.
	rounds := map[string]int{}
	for i := range 8 {
		// Begin when all three are in use. If one is still being avoided, then breaking it would prove nothing.
		waitFor(t, "all copies to be in use", func() bool {
			resp, err := client.Get("http://" + c.Admin + "/metrics")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			text, _ := io.ReadAll(resp.Body)
			return strings.Count(string(text), `state="ok"`) == 3
		})
		sick := randv2.IntN(3)
		switch []string{"killed", "frozen", "mute", "two at once"}[i%4] {
		case "killed":
			rounds["killed"]++
			l.kill(sick)
			time.Sleep(700 * time.Millisecond)
			l.start(t, sick)
		case "frozen":
			rounds["frozen"]++
			l.relays[sick].frozen.Store(true)
			time.Sleep(1200 * time.Millisecond)
			l.relays[sick].frozen.Store(false)
		case "mute":
			rounds["mute"]++
			l.relays[sick].mute.Store(true)
			for range 20 { // opening an account is so quick that chance alone would hardly ever catch one here
				wg.Go(open)
			}
			time.Sleep(1200 * time.Millisecond)
			l.relays[sick].mute.Store(false)
		case "two at once":
			rounds["two at once"]++
			l.relays[sick].mute.Store(true)
			l.kill((sick + 1) % 3)
			time.Sleep(700 * time.Millisecond)
			l.start(t, (sick+1)%3)
			l.relays[sick].mute.Store(false)
		}
	}
	over.Store(true)
	wg.Wait()

	if n := l.number(t, "select count(*) from transfers where kind = 'transfer'"); n != transfers.Load() {
		t.Errorf("clients made %d transfers, the ledger has %d", transfers.Load(), n)
	}
	if n := l.number(t, "select count(*) - count(distinct name) from accounts where name like 'account %'"); n != 0 {
		t.Errorf("%d accounts were opened twice", n)
	}
	if n := l.number(t, "select count(*) from accounts where name like 'account %'"); n < opened.Load() || n > opened.Load()+unsure.Load() {
		t.Errorf("%d accounts exist; %d were confirmed and %d are unsure", n, opened.Load(), unsure.Load())
	}
	if unsure.Load() == 0 {
		t.Error("no request that isn't safe to repeat was ever caught in a failure, so this test has proved nothing")
	}
	reconcile := exec.Command(l.program, "reconcile")
	reconcile.Env = l.env
	if out, err := reconcile.CombinedOutput(); err != nil {
		t.Errorf("the ledger's books: %v\n%s", err, out)
	}
	t.Logf("%v; %d transfers, %d reads, %d accounts opened and %d unsure", rounds, transfers.Load(), reads.Load(), opened.Load(), unsure.Load())
}

// ANCHOR_END: chaos

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("gave up waiting for " + what)
		}
	}
}
