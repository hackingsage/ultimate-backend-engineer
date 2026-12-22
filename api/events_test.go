package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testSendTimeout = 200 * time.Millisecond

type brokerEvent struct {
	Key   string `json:"key"`
	Value event  `json:"value"`
}

// fakeBroker keeps the events it was sent, in the order it stored them.
type fakeBroker struct {
	*httptest.Server
	mu     sync.Mutex
	events []brokerEvent
	memo   bool          // a body mentioned a memo
	wait   chan struct{} // nil, or requests wait until it's closed, or until the sender gives up
	down   atomic.Bool   // answers 503
	flaky  atomic.Bool   // half the requests fail, time out, or are stored and answered too late
	held   atomic.Int64  // requests that have waited for wait
}

func newFakeBroker(t *testing.T) *fakeBroker {
	f := &fakeBroker{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeBroker) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.Path != "/topics/ledger.entries/events" || r.Header.Get("Authorization") != "Bearer secret" {
		http.Error(w, "wrong request", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	f.mu.Lock()
	wait := f.wait
	f.mu.Unlock()
	if wait != nil {
		f.held.Add(1)
		select {
		case <-wait:
		case <-r.Context().Done():
			return
		}
	}
	trouble := 0
	if f.flaky.Load() && mrand.IntN(2) == 0 {
		trouble = 1 + mrand.IntN(3)
	}
	switch {
	case f.down.Load() || trouble == 1:
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	case trouble == 2:
		time.Sleep(2 * testSendTimeout) // never answers in time, stores nothing
		return
	}
	var req struct{ Events []brokerEvent }
	if err := json.Unmarshal(body, &req); err != nil || len(req.Events) == 0 {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var answer struct {
		Events []map[string]int `json:"events"`
	}
	f.mu.Lock()
	f.memo = f.memo || bytes.Contains(body, []byte("memo")) || bytes.Contains(body, []byte("lunch"))
	for _, e := range req.Events {
		answer.Events = append(answer.Events, map[string]int{"partition": 0, "offset": len(f.events)})
		f.events = append(f.events, e)
	}
	f.mu.Unlock()
	if trouble == 3 {
		time.Sleep(2 * testSendTimeout) // stored, but the answer comes too late
	}
	json.NewEncoder(w).Encode(answer)
}

func (f *fakeBroker) got() []brokerEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]brokerEvent(nil), f.events...)
}

// startSender runs a sender until the test ends.
func startSender(t *testing.T, pool *pgxpool.Pool, f *fakeBroker) *sender {
	t.Helper()
	s := newSender(pool, f.URL, "secret", slog.New(slog.DiscardHandler))
	s.timeout, s.pause = testSendTimeout, 10*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return s
}

// traffic makes six accounts and n transfers between them.
func (a *testApp) traffic(t *testing.T, n int) (token string, accounts []string) {
	t.Helper()
	_, token = a.user(t)
	admin := a.admin(t)
	for range 6 {
		id := a.account(t, token, "INR")
		a.deposit(t, admin, id, 10_000)
		accounts = append(accounts, id)
	}
	a.transfers(t, token, accounts, n)
	return token, accounts
}

// transfers makes n transfers between the accounts, eight at a time.
func (a *testApp) transfers(t *testing.T, token string, accounts []string, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := w; i < n; i += 8 {
				from := mrand.IntN(6)
				to := (from + 1 + mrand.IntN(5)) % 6
				status, raw := a.send(context.Background(), "POST", "/v1/transfers", token, rand.Text(), obj{"from_account": accounts[from],
					"to_account": accounts[to], "amount": 1 + mrand.IntN(50), "currency": "INR", "memo": "lunch"})
				if status != 201 {
					t.Errorf("transfer: %d %s", status, raw)
				}
			}
		})
	}
	wg.Wait()
}

// drained waits until the outbox is empty.
func (a *testApp) drained(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); a.number(t, "select count(*) from outbox") > 0; {
		if time.Now().After(deadline) {
			t.Fatalf("%d rows are still in the outbox", a.number(t, "select count(*) from outbox"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// wantEvents builds every event that should exist from the database, without the sender's code.
func (a *testApp) wantEvents(t *testing.T) map[int64]event {
	t.Helper()
	rows, _ := a.pool.Query(context.Background(), `select e.id, coalesce(lag(e.id) over (partition by e.account_id order by e.id), 0),
		e.account_id, e.transfer_id, t.kind, e.amount, a.currency, e.balance_after,
		case when e.account_id = t.from_account then t.to_account else t.from_account end, e.created_at
		from entries e join transfers t on t.id = e.transfer_id join accounts a on a.id = e.account_id
		where a.user_id is not null`)
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]event{}
	for _, e := range all {
		want[e.Entry] = e
	}
	return want
}

// checkEvents reads the events as a reader would: per account, ignore what isn't newer than the last one applied, and stop
// at a gap. strict: a gap is an error. Otherwise the event is skipped, and the test expects it to come again.
// exact: no duplicates either.
func (a *testApp) checkEvents(t *testing.T, got []brokerEvent, strict, exact bool) {
	t.Helper()
	want := a.wantEvents(t)
	last := map[string]int64{}
	applied := 0
	for _, g := range got {
		e, ok := want[g.Value.Entry]
		if !ok {
			t.Fatalf("an event that shouldn't exist: %+v", g)
		}
		if g.Key != e.Account || !g.Value.Time.Equal(e.Time) {
			t.Fatalf("got %+v, want %+v", g, e)
		}
		g.Value.Time = e.Time
		if g.Value != e {
			t.Fatalf("got %+v, want %+v", g.Value, e)
		}
		switch {
		case e.Entry <= last[e.Account]:
			if exact {
				t.Errorf("entry %d arrived twice", e.Entry)
			}
		case e.Previous != last[e.Account]:
			if strict {
				t.Fatalf("account %s: entry %d says the one before is %d, the reader has %d", e.Account, e.Entry, e.Previous, last[e.Account])
			}
		default:
			last[e.Account] = e.Entry
			applied++
		}
	}
	if applied != len(want) || len(want) == 0 {
		t.Errorf("a reader applied %d events of %d", applied, len(want))
	}
}

func TestOutboxWithoutBroker(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.traffic(t, 40)
	customers := a.number(t, "select count(*) from entries e join accounts a on a.id = e.account_id where a.user_id is not null")
	if n := a.number(t, "select count(*) from outbox"); n != customers || n != 6+2*40 {
		t.Errorf("%d rows in the outbox for %d entries of customers", n, customers)
	}
	if n := a.number(t, "select count(*) from outbox o join entries e on e.id = o.entry_id join accounts a on a.id = e.account_id where a.user_id is null"); n != 0 {
		t.Errorf("%d rows for system accounts", n)
	}
}

func TestEventsExactlyOnce(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeBroker(t)
	s := startSender(t, a.pool, f)
	a.traffic(t, 300)
	a.drained(t)
	a.checkEvents(t, f.got(), true, true)
	if f.memo {
		t.Error("an event carried the memo")
	}
	if s.sent.Load() != int64(len(f.got())) {
		t.Errorf("the metric counted %d events, the broker has %d", s.sent.Load(), len(f.got()))
	}
}

// Two ledgers over one database send at once, to a broker that fails in every way it can.
func TestEventsAtLeastOnceInOrder(t *testing.T) {
	t.Parallel()
	url := testSchema(t)
	one := newApp(openPool(t, url), slog.New(slog.DiscardHandler))
	if err := migrate(context.Background(), one.pool); err != nil {
		t.Fatal(err)
	}
	a := &testApp{one, one.routes()}
	f := newFakeBroker(t)
	f.flaky.Store(true)
	startSender(t, one.pool, f)
	startSender(t, openPool(t, url), f)
	a.traffic(t, 300)
	a.drained(t)
	a.checkEvents(t, f.got(), true, false)
	t.Logf("%d events stored for %d entries", len(f.got()), len(a.wantEvents(t)))
}

func TestEventsWhileBrokerDown(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeBroker(t)
	f.down.Store(true)
	s := startSender(t, a.pool, f)
	a.events = s     // for the metrics
	a.traffic(t, 50) // fails the test if a transfer fails
	time.Sleep(100 * time.Millisecond)
	if n := a.number(t, "select count(*) from outbox"); n != 6+2*50 {
		t.Errorf("%d rows waiting", n)
	}
	_, raw := a.do("GET", "/metrics", "", nil)
	if !strings.Contains(string(raw), "\noutbox_oldest_seconds ") || !strings.Contains(string(raw), "\nevent_send_failures_total ") ||
		s.failures.Load() == 0 {
		t.Errorf("the metrics don't show the backlog: %s", raw)
	}
	f.down.Store(false)
	a.drained(t)
	a.checkEvents(t, f.got(), true, true)
}

// The broker lost its disk. As the book says: readers stop, resend runs, the new broker starts, readers start over.
// Meanwhile a sender is frozen between reading the outbox and sending what it read.
func TestResendAfterLostDisk(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeBroker(t)
	start := time.Now().Add(-time.Minute)
	startSender(t, a.pool, f)
	token, accounts := a.traffic(t, 50)
	a.drained(t)

	f.mu.Lock()
	f.events, f.wait = nil, make(chan struct{}) // the new broker isn't there yet: requests hang
	f.mu.Unlock()
	a.transfers(t, token, accounts, 20)
	// The second request from now on read the outbox after these transfers. It hangs while resend runs.
	for held, deadline := f.held.Load(), time.Now().Add(10*time.Second); f.held.Load() < held+2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sender sent nothing")
		}
	}
	n, err := resend(context.Background(), a.pool, start)
	if err != nil || n == 0 {
		t.Fatalf("resend: %d %v", n, err)
	}
	close(f.wait) // the new broker starts
	a.drained(t)
	a.checkEvents(t, f.got(), true, false) // every event, in order: the gaps are filled
}

// api serve starts the sender when BROKER_URL is set.
func TestServeSendsEvents(t *testing.T) {
	url := testSchema(t)
	f := newFakeBroker(t)
	t.Setenv("DATABASE_URL", url)
	t.Setenv("ADDR", "127.0.0.1:0")
	t.Setenv("BROKER_URL", f.URL)
	t.Setenv("BROKER_PASSWORD", "secret")
	ctx, cancel := context.WithCancel(context.Background())
	if err := run(ctx, []string{"migrate"}); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- run(ctx, []string{"serve"}) }()
	a := newApp(openPool(t, url), slog.New(slog.DiscardHandler))
	app := &testApp{a, a.routes()}
	app.traffic(t, 5)
	app.drained(t)
	app.checkEvents(t, f.got(), true, true)
	if err := run(ctx, []string{"events", "resend", "--since", "yesterday"}); err == nil {
		t.Error("resend took a time that isn't RFC 3339")
	}
	if err := run(ctx, []string{"reconcile"}); err != nil { // the other commands still work
		t.Error(err)
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}

// Each ledger's outbox is its own: a sender doesn't wait for the senders of a ledger in another schema.
func TestSendersOfOtherLedgersDontWait(t *testing.T) {
	t.Parallel()
	a, other, f := newTestApp(t), newTestApp(t), newFakeBroker(t)
	tx, err := other.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), outboxLockSQL); err != nil { // the other ledger is sending, and takes its time
		t.Fatal(err)
	}
	startSender(t, a.pool, f)
	a.traffic(t, 5)
	start := time.Now()
	for a.number(t, "select count(*) from outbox") > 0 {
		if time.Since(start) > 3*time.Second {
			t.Fatal("our sender waits for another ledger's")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
