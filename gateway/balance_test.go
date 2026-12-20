package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// balancePool makes a pool of n copies. Move its clock with the returned function.
func balancePool(n, maxInFlight int) (*pool, func(time.Duration)) {
	var urls []*url.URL
	for i := range n {
		urls = append(urls, &url.URL{Scheme: "http", Host: string(rune('a' + i))})
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := newPool(urls, maxInFlight, func() time.Time { return now })
	return p, func(d time.Duration) { now = now.Add(d) }
}

// balanceOpen breaks a copy's circuit with five failures.
func balanceOpen(p *pool, b *backend) {
	for range 5 {
		balanceSend(p, b, bad)
	}
}

// balanceSend is one ordinary request to a certain copy.
func balanceSend(p *pool, b *backend, o outcome) {
	p.mu.Lock()
	b.inFlight++
	p.mu.Unlock()
	p.done(b, false, o)
}

func balanceWantState(t *testing.T, p *pool, want ...string) {
	t.Helper()
	for i, s := range p.states() {
		if s.State != want[i] {
			t.Errorf("copy %s is %q, want %q", s.URL, s.State, want[i])
		}
	}
}

func TestBalanceTwoRandomChoices(t *testing.T) {
	p, _ := balancePool(4, 100)
	for i, b := range p.backends {
		b.inFlight = i
	}
	const picks = 6000
	got := map[*backend]int{}
	for range picks {
		b, trial := p.pick(nil, true)
		if b == nil || trial {
			t.Fatalf("got %v, trial %v from a pool where all is well", b, trial)
		}
		got[b]++
		p.done(b, false, good)
	}
	// Of the six possible pairs, the idlest copy wins three, the next one two, then one, then none.
	// The bounds are more than ten standard deviations wide.
	for i, want := range []int{3000, 2000, 1000, 0} {
		n := got[p.backends[i]]
		if n < want-400 || n > want+400 || want == 0 && n != 0 {
			t.Errorf("copy with %d in progress got %d of %d, want about %d", i, n, picks, want)
		}
	}
}

func TestBalanceLeavesOut(t *testing.T) {
	p, _ := balancePool(3, 2)
	a, b, c := p.backends[0], p.backends[1], p.backends[2]
	for range 50 {
		if got, _ := p.pick([]*backend{a, c}, true); got != b {
			t.Fatal("picked a copy that was tried before")
		}
		p.done(b, false, good)
	}
	if got, _ := p.pick([]*backend{a, b, c}, true); got != nil {
		t.Error("all were tried, and still got one")
	}

	// Six places in all.
	for range 6 {
		if got, _ := p.pick(nil, true); got == nil {
			t.Fatal("nothing left, although there's room")
		}
	}
	for _, s := range p.states() {
		if s.InFlight != 2 {
			t.Errorf("%s has %d in progress, want 2", s.URL, s.InFlight)
		}
	}
	if got, _ := p.pick(nil, true); got != nil {
		t.Error("picked a copy that is full")
	}
	p.done(b, false, good)
	if got, _ := p.pick(nil, true); got != b {
		t.Error("didn't pick the only copy with room")
	}
}

func TestBalanceBreakerCountsFailuresInARow(t *testing.T) {
	p, _ := balancePool(1, 100)
	b := p.backends[0]
	for _, o := range []outcome{bad, bad, bad, bad, good, bad, bad, unknown, bad, bad} {
		balanceSend(p, b, o)
		balanceWantState(t, p, "ok")
	}
	balanceSend(p, b, bad)
	balanceWantState(t, p, "open")
	if got, _ := p.pick(nil, true); got != nil {
		t.Error("picked a copy whose breaker is open")
	}
}

func TestBalanceBreakerWaits(t *testing.T) {
	p, advance := balancePool(1, 100)
	b := p.backends[0]
	for round := range 2 { // after a good trial everything starts from the beginning
		balanceOpen(p, b)
		for _, wait := range []time.Duration{1, 2, 4, 5, 5} {
			advance(wait*time.Second - 1)
			if got, _ := p.pick(nil, true); got != nil {
				t.Fatalf("round %d: a trial before %d s were over", round, wait)
			}
			advance(1)
			balanceWantState(t, p, "open")
			got, trial := p.pick(nil, true)
			if got != b || !trial {
				t.Fatalf("round %d: no trial after %d s", round, wait)
			}
			balanceWantState(t, p, "trial")
			p.done(b, true, bad)
			balanceWantState(t, p, "open")
		}
		advance(5 * time.Second)
		p.pick(nil, true)
		p.done(b, true, good)
		balanceWantState(t, p, "ok")
		if got, trial := p.pick(nil, true); got != b || trial {
			t.Fatal("not back to normal after a good trial")
		}
		p.done(b, false, good)
	}
}

func TestBalanceUnknownTrial(t *testing.T) {
	p, advance := balancePool(1, 100)
	b := p.backends[0]
	balanceOpen(p, b)
	advance(time.Second)
	p.pick(nil, true)
	p.done(b, true, unknown)
	if got, trial := p.pick(nil, true); got != b || !trial {
		t.Fatal("the next request didn't get the trial")
	}
	p.done(b, true, bad)
	advance(2*time.Second - 1)
	if got, _ := p.pick(nil, true); got != nil {
		t.Error("the trial that said nothing changed the wait")
	}
	advance(1)
	if got, _ := p.pick(nil, true); got == nil {
		t.Error("the trial that said nothing made the wait longer")
	}
}

func TestBalanceLateOutcomesChangeNothing(t *testing.T) {
	p, advance := balancePool(1, 100)
	b := p.backends[0]
	for range 20 {
		p.pick(nil, true)
	}
	for range 5 {
		p.done(b, false, bad)
	}
	advance(900 * time.Millisecond)
	for range 7 {
		p.done(b, false, bad)
	}
	p.done(b, false, good)
	balanceWantState(t, p, "open")
	advance(100 * time.Millisecond)
	if got, trial := p.pick(nil, true); got != b || !trial {
		t.Fatal("late failures made the wait longer")
	}
	p.done(b, false, bad) // while the trial is on its way
	p.done(b, false, unknown)
	balanceWantState(t, p, "trial")
	p.done(b, true, bad)
	advance(2 * time.Second)
	if got, trial := p.pick(nil, true); got != b || !trial {
		t.Error("late failures counted as failed trials")
	}
}

func TestBalanceWhoGetsTheTrial(t *testing.T) {
	p, advance := balancePool(2, 10)
	a, b := p.backends[0], p.backends[1]
	balanceOpen(p, a)
	advance(time.Second)
	for range 10 {
		if got, trial := p.pick(nil, false); got != b || trial {
			t.Fatal("risked a request that can't be repeated, although another copy works")
		}
	}
	if got, trial := p.pick(nil, false); got != a || !trial { // b is full
		t.Error("no trial, although no other copy is usable")
	}
	p.done(a, true, unknown)
	p.done(b, false, good)
	if got, _ := p.pick([]*backend{a}, true); got != b {
		t.Error("a trial on a copy that this request has tried before")
	}
	p.done(b, false, good)
	if got, trial := p.pick(nil, true); got != a || !trial {
		t.Error("a request that can be repeated should find out if the copy is back")
	}
}

func TestBalanceOneTrialAmongMany(t *testing.T) {
	for _, copies := range []int{1, 3} {
		p, advance := balancePool(copies, 1000)
		balanceOpen(p, p.backends[0])
		advance(time.Second)
		var trials, nothing atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 100 {
			wg.Go(func() {
				<-start
				b, trial := p.pick(nil, true)
				if trial {
					trials.Add(1)
				}
				if b == nil {
					nothing.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		if trials.Load() != 1 {
			t.Errorf("%d copies: %d trials, want 1", copies, trials.Load())
		}
		if want := int32(99); copies == 1 && nothing.Load() != want {
			t.Errorf("%d requests got nothing, want %d", nothing.Load(), want)
		}
	}
}

func TestBalanceCountsUnderLoad(t *testing.T) {
	const most = 5
	p, _ := balancePool(3, most)
	inUse := map[*backend]*atomic.Int32{}
	for _, b := range p.backends {
		inUse[b] = new(atomic.Int32)
	}
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			for j := range 200 {
				b, trial := p.pick(nil, true)
				if b == nil {
					continue
				}
				if n := inUse[b].Add(1); n > most {
					t.Errorf("%d requests at once, want at most %d", n, most)
				}
				p.states()
				inUse[b].Add(-1)
				p.done(b, trial, outcome((i+j)%3))
			}
		})
	}
	wg.Wait()
	for _, s := range p.states() {
		if s.InFlight != 0 {
			t.Errorf("%s still has %d in progress", s.URL, s.InFlight)
		}
	}
}

// balanceCopies answers health checks without a network: 200, another status, 0 for a copy that is
// frozen, or -1 for a refused connection.
type balanceCopies struct {
	mu     sync.Mutex
	status map[string]int
}

func (c *balanceCopies) set(host string, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status[host] = status
}

func (c *balanceCopies) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	status := c.status[r.URL.Host]
	c.mu.Unlock()
	if r.URL.Path != "/readyz" {
		status = http.StatusNotFound
	}
	switch status {
	case 0:
		<-r.Context().Done()
		return nil, r.Context().Err()
	case -1:
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: status, Body: http.NoBody, Request: r}, nil
}

func TestBalanceWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // time in here is fake, and jumps ahead when everybody waits
		p, _ := balancePool(4, 100)
		copies := &balanceCopies{status: map[string]int{"a": 0, "b": 503, "c": -1, "d": 200}}
		var logged bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		finished := make(chan struct{})
		go func() {
			p.watch(ctx, &http.Client{Transport: copies}, time.Second, 500*time.Millisecond, "/readyz",
				slog.New(slog.NewTextHandler(&logged, nil)))
			close(finished)
		}()
		wait := func(d time.Duration) { time.Sleep(d); synctest.Wait() }

		wait(900 * time.Millisecond)
		balanceWantState(t, p, "ok", "ok", "ok", "ok") // one failure isn't enough
		wait(100 * time.Millisecond)                   // 1 s: a is frozen, and nobody else waits for it
		balanceWantState(t, p, "ok", "unhealthy", "unhealthy", "ok")
		wait(500 * time.Millisecond) // 1.5 s
		balanceWantState(t, p, "unhealthy", "unhealthy", "unhealthy", "ok")
		for range 50 {
			if got, _ := p.pick(nil, true); got != p.backends[3] {
				t.Fatal("picked an unhealthy copy")
			}
		}
		copies.set("a", 200)
		wait(500 * time.Millisecond) // 2 s: one success is enough
		balanceWantState(t, p, "ok", "unhealthy", "unhealthy", "ok")
		wait(10 * time.Second)
		if n := strings.Count(logged.String(), "\n"); n != 4 {
			t.Errorf("%d log lines for 4 changes:\n%s", n, logged.String())
		}

		// Stop during a's second failure in a row, which then is our doing, not a's.
		copies.set("a", 0)
		wait(2200 * time.Millisecond)
		cancel()
		synctest.Wait()
		select {
		case <-finished:
		default:
			t.Error("watch is still running")
		}
		balanceWantState(t, p, "ok", "unhealthy", "unhealthy", "ok")
	})
}
