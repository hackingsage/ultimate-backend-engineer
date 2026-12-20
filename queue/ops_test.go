package main

import (
	"context"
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

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("gave up waiting for " + what)
		}
	}
}

// poll asks for one job and waits up to the given number of seconds for it.
func (a *testApp) poll(ctx context.Context, seconds int) (int, []byte) {
	return a.send(ctx, "POST", "/v1/leases", testWorker, obj{"queue": "q", "worker": "w", "max": 1, "wait_seconds": seconds})
}

func leaseCount(t *testing.T, raw []byte) int {
	t.Helper()
	return len(decodeObj(t, raw)["leases"].([]any))
}

func TestLeaseValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	for _, body := range []obj{
		{"queue": "Q!", "worker": "w", "max": 1}, {"queue": "q", "worker": "", "max": 1}, {"queue": "q", "worker": "w", "max": 0},
		{"queue": "q", "worker": "w", "max": 101}, {"queue": "q", "worker": "w", "max": 1, "wait_seconds": 21},
		{"queue": "q", "worker": "w", "max": 1, "wait_seconds": -1},
	} {
		if status, raw := a.do("POST", "/v1/leases", testWorker, body); status != 422 {
			t.Errorf("%v: %d %s", body, status, raw)
		}
	}
}

func TestLongPollEmpty(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	start := time.Now()
	status, raw := a.poll(context.Background(), 1)
	if took := time.Since(start); status != 200 || leaseCount(t, raw) != 0 || took < 900*time.Millisecond || took > 3*time.Second {
		t.Errorf("%d %s after %v", status, raw, took)
	}
}

// background starts what `queue serve` runs next to the HTTP server.
func (a *testApp) background(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.runBackground(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
}

// ANCHOR: wakes
func TestLongPollWakes(t *testing.T) {
	t.Parallel()
	waiting := newTestApp(t)
	waiting.pollEvery = time.Minute // so that only a notification can wake it in time
	waiting.background(t)
	// A second copy of the service, over the same database.
	other := &testApp{App: newApp(waiting.pool, waiting.log, waiting.cfg)}
	other.h = other.routes()
	waitFor(t, "the listener", func() bool { return waiting.wake.listening.Load() })

	type answer struct {
		raw []byte
		at  time.Time
	}
	got := make(chan answer, 1)
	go func() {
		_, raw := waiting.poll(context.Background(), 10)
		got <- answer{raw, time.Now()}
	}()
	time.Sleep(200 * time.Millisecond) // let it start waiting
	added := time.Now()
	other.addJob(t, nil)
	a := <-got
	if leaseCount(t, a.raw) != 1 || a.at.Sub(added) > 500*time.Millisecond {
		t.Errorf("%s after %v", a.raw, a.at.Sub(added))
	}
}

// ANCHOR_END: wakes

func TestDelayedJobWakes(t *testing.T) {
	t.Parallel()
	a := newTestApp(t) // no background: this one has to work by looking
	a.addJob(t, obj{"run_at": time.Now().Add(time.Second)})
	start := time.Now()
	_, raw := a.poll(context.Background(), 10)
	if took := time.Since(start); leaseCount(t, raw) != 1 || took > 3*time.Second {
		t.Errorf("%s after %v", raw, took)
	}
}

func TestGoneClient(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx, hangUp := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.poll(ctx, 10); close(done) }()
	time.Sleep(200 * time.Millisecond)
	hangUp()
	<-done
	id := a.addJob(t, nil)
	time.Sleep(1200 * time.Millisecond) // longer than one look
	if got := a.view(t, id); got["state"] != "ready" || got["attempts"] != 0.0 {
		t.Errorf("%v", got)
	}
}

func TestShutdownEndsPolls(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, shutDown := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- a.serve(ctx, ln) }()

	status := make(chan int, 1)
	go func() {
		r, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/v1/leases",
			strings.NewReader(`{"queue":"q","worker":"w","max":1,"wait_seconds":20}`))
		r.Header.Set("Authorization", "Bearer "+testWorker)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Error(err)
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	shutDown()
	if got := <-status; got != 200 {
		t.Errorf("the waiting worker got %d", got)
	}
	if err := <-served; err != nil || time.Since(start) > 2*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

func TestRecoversAfterDatabaseOutage(t *testing.T) {
	t.Parallel()
	url := testSchema(t)
	direct := openPool(t, url)
	if err := migrate(context.Background(), direct); err != nil {
		t.Fatal(err)
	}
	cfg := direct.Config().ConnConfig
	target := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	if !strings.Contains(url, target) {
		t.Fatalf("TEST_DATABASE_URL must spell out its host and port, like %s", target)
	}
	f := &forwarder{addr: "127.0.0.1:0", target: target}
	f.start(t)
	inner := newApp(openPool(t, strings.Replace(url, target, f.addr, 1)), slog.New(slog.DiscardHandler),
		config{producerToken: testProducer, workerToken: testWorker, lease: 30 * time.Second})
	a := &testApp{inner, inner.routes()}
	a.background(t)
	waitFor(t, "the listener", func() bool { return a.wake.listening.Load() })

	f.stop()
	waitFor(t, "the listener to notice", func() bool { return !a.wake.listening.Load() })
	if status, _ := a.poll(context.Background(), 0); status != 503 {
		t.Errorf("without a database: %d", status)
	}
	f.start(t)
	waitFor(t, "the listener to come back", func() bool { return a.wake.listening.Load() })
	a.addJob(t, nil)
	a.take(t, 1)
	a.exec(t, "update jobs set lease_until = now()")
	waitFor(t, "upkeep to expire the lease", func() bool { return a.number(t, "select count(*) from jobs where state = 'ready'") == 1 })
}

func TestQueueMetrics(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addJob(t, obj{"run_at": time.Now().Add(-time.Minute)})
	a.addJob(t, nil)
	a.take(t, 1)
	a.addJob(t, obj{"run_at": time.Now().Add(time.Hour)})
	_, raw := a.do("GET", "/metrics", "", nil)
	for _, line := range []string{
		`queue_jobs{queue="q",state="leased"} 1`, `queue_jobs{queue="q",state="ready"} 2`, `queue_oldest_ready_seconds{queue="q"} `,
	} {
		if !strings.Contains(string(raw), "\n"+line) {
			t.Errorf("missing %s in\n%s", line, raw)
		}
	}
}
