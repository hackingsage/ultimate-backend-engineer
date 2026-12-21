package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReconcileFindsDamage(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.transfer(p.alice, "k", p.from, p.to, 30)
	ctx := context.Background()
	if got, err := reconcile(ctx, p.pool); len(got) != 0 || err != nil {
		t.Fatalf("clean books: %v %v", got, err)
	}
	if _, err := p.pool.Exec(ctx, "update accounts set balance = balance + 1 where id = $1", p.to); err != nil {
		t.Fatal(err)
	}
	if got, err := reconcile(ctx, p.pool); len(got) != 1 || !strings.Contains(got[0], p.to) || err != nil {
		t.Errorf("changed balance: %v %v", got, err)
	}
	// Repair the balance by adding an entry that belongs to nothing: now the transfer is wrong instead.
	if _, err := p.pool.Exec(ctx, `insert into entries (transfer_id, account_id, amount, balance_after)
		select id, to_account, 1, 31 from transfers where kind = 'transfer'`); err != nil {
		t.Fatal(err)
	}
	if got, err := reconcile(ctx, p.pool); len(got) != 1 || !strings.Contains(got[0], "transfer ") || err != nil {
		t.Errorf("extra entry: %v %v", got, err)
	}
}

func TestMetrics(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	id := a.account(t, token, "INR")
	for range 3 {
		a.do("GET", "/v1/accounts/"+id, token, nil)
	}
	a.do("GET", "/made/up/path", "", nil)
	a.do("BREW", "/v1/accounts", "", nil)
	_, raw := a.do("GET", "/metrics", "", nil)
	text := string(raw)
	for _, line := range []string{
		`http_requests_total{route="/v1/accounts/{id}",method="GET",status="200"} 3`,
		`http_requests_total{route="/",method="GET",status="404"} 1`,
		`http_requests_total{route="/v1/accounts",method="other",status="405"} 1`,
		`http_request_duration_seconds_count{route="/v1/accounts/{id}"} 3`,
		`http_request_duration_seconds_bucket{route="/v1/accounts/{id}",le="+Inf"} 3`,
		`db_pool_connections{state="in_use"} 0`,
		`password_hashes_total 2`,
	} {
		if !strings.Contains(text, line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
	if strings.Contains(text, id) || strings.Contains(text, "made/up") || strings.Contains(text, "BREW") {
		t.Error("text chosen by a client became a label")
	}
	if t.Failed() {
		t.Log(text)
	}
}

// forwarder passes connections on to Postgres until it is stopped. start may be called again.
type forwarder struct {
	addr, target string
	ln           net.Listener
	mu           sync.Mutex
	conns        []net.Conn
}

func (f *forwarder) start(t *testing.T) {
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	f.ln, f.addr = ln, ln.Addr().String()
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", f.target)
			if err != nil {
				in.Close()
				continue
			}
			f.mu.Lock()
			f.conns = append(f.conns, in, out)
			f.mu.Unlock()
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
}

func (f *forwarder) stop() {
	f.ln.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.Close()
	}
	f.conns = nil
}

func TestHealthWithoutDatabase(t *testing.T) {
	t.Parallel()
	url := testSchema(t)
	if err := migrate(context.Background(), openPool(t, url)); err != nil {
		t.Fatal(err)
	}
	direct := openPool(t, url).Config().ConnConfig
	target := fmt.Sprintf("%s:%d", direct.Host, direct.Port)
	if !strings.Contains(url, target) {
		t.Fatalf("TEST_DATABASE_URL must spell out its host and port, like %s", target)
	}
	f := &forwarder{addr: "127.0.0.1:0", target: target}
	f.start(t)
	a := newApp(openPool(t, strings.Replace(url, target, f.addr, 1)), slog.New(slog.DiscardHandler))
	app := &testApp{a, a.routes()}
	app.cacheForSuite(t)
	_, token := app.user(t)

	check := func(when string, healthz, readyz, accounts int) {
		t.Helper()
		for path, want := range map[string]int{"/healthz": healthz, "/readyz": readyz, "/v1/accounts": accounts} {
			if got, raw := app.do("GET", path, token, nil); got != want {
				t.Errorf("%s: %s got %d, want %d: %s", when, path, got, want, raw)
			}
		}
	}
	check("up", 200, 200, 200)
	f.stop()
	check("down", 200, 503, 503)
	f.start(t)
	check("up again", 200, 200, 200)
}

func TestGracefulShutdown(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, shutDown := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, ln, p.h) }()

	holder, err := p.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	if _, err := holder.Exec(context.Background(), "select 1 from accounts where id = $1 for update", p.from); err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 1)
	go func() {
		s, _, err := post("http://"+ln.Addr().String()+"/v1/transfers", p.alice,
			obj{"from_account": p.from, "to_account": p.to, "amount": 1, "currency": "INR"})
		if err != nil {
			t.Error(err)
		}
		status <- s
	}()
	waitFor(t, "the transfer to wait for the lock", func() bool {
		return p.number(t, "select count(*) from pg_stat_activity where $1::int = any(pg_blocking_pids(pid))",
			int32(holder.Conn().PgConn().PID())) == 1
	})

	shutDown()
	waitFor(t, "new connections to be refused", func() bool {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
	holder.Rollback(context.Background())
	if got := <-status; got != 201 {
		t.Errorf("the request in progress got %d", got)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("gave up waiting for " + what)
		}
	}
}

func post(url, token string, body any) (int, []byte, error) {
	raw, _ := json.Marshal(body)
	r, _ := http.NewRequest("POST", url, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Idempotency-Key", rand.Text())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// ANCHOR: kill
func TestKillDuringTransfers(t *testing.T) {
	t.Parallel()
	url := testSchema(t)
	program := filepath.Join(t.TempDir(), "api.exe")
	if out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	env := append(os.Environ(), "DATABASE_URL="+url, "ADDR=127.0.0.1:0")
	migrateCmd := exec.Command(program, "migrate")
	migrateCmd.Env = env
	if out, err := migrateCmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	// Set the scene without the program, over the same tables.
	a := newApp(openPool(t, url), slog.New(slog.DiscardHandler))
	app := &testApp{a, a.routes()}
	env = append(env, app.cacheForSuite(t)...) // nothing, unless the whole suite runs with a cache
	admin := app.admin(t)
	_, token := app.user(t)
	from, to := app.account(t, token, "INR"), app.account(t, token, "INR")
	app.deposit(t, admin, from, 1_000_000)

	server := exec.Command(program, "serve")
	server.Env = env
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Process.Kill()
	lines := bufio.NewReader(stdout)
	first, err := lines.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	address := decodeObj(t, first)["addr"].(string)
	go io.Copy(io.Discard, lines)

	var mu sync.Mutex
	var confirmed []string
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for {
				status, raw, err := post("http://"+address+"/v1/transfers", token,
					obj{"from_account": from, "to_account": to, "amount": 1, "currency": "INR"})
				if err != nil {
					return // the server is gone
				}
				if status != 201 {
					t.Errorf("%d %s", status, raw)
					return
				}
				var made transfer
				json.Unmarshal(raw, &made)
				mu.Lock()
				confirmed = append(confirmed, made.ID)
				mu.Unlock()
			}
		})
	}
	time.Sleep(2 * time.Second)
	server.Process.Kill() // no warning, no cleanup
	wg.Wait()
	server.Wait()

	if got, err := reconcile(context.Background(), app.pool); len(got) != 0 || err != nil {
		t.Errorf("the books don't balance: %v %v", got, err)
	}
	stored := app.number(t, "select count(*) from transfers where id = any($1::uuid[])", confirmed)
	if len(confirmed) == 0 || stored != int64(len(confirmed)) {
		t.Errorf("clients were told about %d transfers, the database has %d of them", len(confirmed), stored)
	}
	t.Logf("%d transfers confirmed before the kill", len(confirmed))
}

// ANCHOR_END: kill

func TestCreateAdmin(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx := context.Background()
	if err := createAdmin(ctx, a.App, "root@example.com", strings.NewReader(testPassword+"\r\n")); err != nil {
		t.Fatal(err)
	}
	token := a.want(t, 201, "POST", "/v1/sessions", "", obj{"email": "root@example.com", "password": testPassword})["token"].(string)
	a.deposit(t, token, a.account(t, token, "INR"), 5)

	var p *problem
	if err := createAdmin(ctx, a.App, "root@example.com", strings.NewReader(testPassword)); !errors.As(err, &p) || p.Code != "email_taken" {
		t.Errorf("second time: %v", err)
	}
	if err := createAdmin(ctx, a.App, "b@example.com", strings.NewReader("")); !errors.As(err, &p) || p.Code != "invalid_password" {
		t.Errorf("no password: %v", err)
	}
}
