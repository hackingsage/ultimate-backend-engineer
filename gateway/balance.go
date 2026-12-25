package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	breakAfter  = 5               // bad outcomes in a row
	firstWait   = time.Second     // before the first trial
	longestWait = 5 * time.Second // between trials
)

// outcome is what a request says about the copy that it was sent to.
type outcome int

const (
	good    outcome = iota
	bad             // no connection, timeout, 502, 503 or 504
	unknown         // the client hung up, which says nothing about the copy
)

// ANCHOR: pool

// backend is one copy of a service. The pool's lock protects everything except the URL.
type backend struct {
	url       *url.URL
	inFlight  int
	unhealthy bool // says the health check

	// The circuit breaker. It's open when wait isn't 0.
	failures int           // bad outcomes in a row
	wait     time.Duration // from opening until the next trial
	trialAt  time.Time
	onTrial  bool // a trial request is on its way
}

// pool is all the copies of one service.
type pool struct {
	maxInFlight int // per copy
	now         func() time.Time
	mu          sync.Mutex
	backends    []*backend    // set puts a new slice here and never changes the old one
	leaving     []*backend    // taken out, but with requests in progress
	changed     chan struct{} // tells watch that backends has changed
}

// ANCHOR_END: pool

func newPool(urls []*url.URL, maxInFlight int, now func() time.Time) *pool {
	p := &pool{maxInFlight: maxInFlight, now: now, changed: make(chan struct{}, 1)}
	for _, u := range urls {
		p.backends = append(p.backends, &backend{url: u})
	}
	return p
}

// ANCHOR: set

// set makes these the copies of the service. Those that stay keep their state. Those that are missing get no new requests,
// but finish the ones they have: done needs only the *backend, which the request still holds.
func (p *pool) set(urls []*url.URL) {
	address := func(u *url.URL) string { return u.Scheme + "://" + strings.ToLower(u.Host) }
	p.mu.Lock()
	defer p.mu.Unlock()
	known := map[string]*backend{}
	for _, b := range p.leaving {
		if b.inFlight > 0 { // if it comes back, these requests still count, because they still keep it busy
			known[address(b.url)] = b
		}
	}
	for _, b := range p.backends {
		known[address(b.url)] = b
	}
	listed := map[string]bool{}
	p.backends, p.leaving = nil, nil
	for _, u := range urls {
		a := address(u)
		if listed[a] {
			continue // two entries for one address are one copy
		}
		listed[a] = true
		b := known[a]
		if b == nil {
			b = &backend{url: u}
		}
		delete(known, a)
		p.backends = append(p.backends, b)
	}
	for _, b := range known {
		if b.inFlight > 0 {
			p.leaving = append(p.leaving, b)
		}
	}
	select {
	case p.changed <- struct{}{}:
	default: // watch hasn't looked since the last change, and will see both
	}
}

// ANCHOR_END: set

// add is set, but nobody leaves. Only one goroutine may change a pool's copies.
func (p *pool) add(urls []*url.URL) {
	p.mu.Lock()
	var all []*url.URL
	for _, b := range p.backends {
		all = append(all, b.url)
	}
	p.mu.Unlock()
	p.set(append(all, urls...))
}

// ANCHOR: pick

// pick chooses a copy that isn't in tried, and counts the request as in progress there until done is
// called. It returns nil if no copy is usable. A trial finds out whether a broken copy works again.
func (p *pool) pick(tried []*backend, repeatable bool) (b *backend, trial bool) {
	p.mu.Lock() // until the request is counted, or many requests would all choose the same idle copy
	defer p.mu.Unlock()
	now := p.now()
	var usable, due []*backend
	for _, b := range p.backends {
		switch {
		case b.unhealthy || b.inFlight >= p.maxInFlight || slices.Contains(tried, b):
		case b.wait == 0:
			usable = append(usable, b)
		case !b.onTrial && !now.Before(b.trialAt):
			due = append(due, b)
		}
	}
	switch {
	// A trial may well fail. If the request can be repeated, the client won't notice.
	case len(due) > 0 && (repeatable || len(usable) == 0):
		b, trial = due[0], true
		b.onTrial = true
	case len(usable) > 0:
		rand.Shuffle(len(usable), func(i, j int) { usable[i], usable[j] = usable[j], usable[i] })
		b = usable[0]
		if len(usable) > 1 && usable[1].inFlight < b.inFlight {
			b = usable[1]
		}
	default:
		return nil, false
	}
	b.inFlight++
	return b, trial
}

// ANCHOR_END: pick

// ANCHOR: done

// done must be called once for every pick, with the trial that pick returned.
func (p *pool) done(b *backend, trial bool, o outcome) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b.inFlight--
	if trial {
		b.onTrial = false
	} else if b.wait > 0 {
		return // it was sent before the breaker opened, so it's old news
	}
	switch o {
	case good:
		b.failures, b.wait = 0, 0
	case bad:
		b.failures++ // only a good outcome sets it back, so one bad trial is enough to open again
		if b.failures >= breakAfter {
			b.wait = min(max(firstWait, 2*b.wait), longestWait) // 1 s, 2 s, 4 s, 5 s, 5 s, ...
			b.trialAt = p.now().Add(b.wait)
		}
	}
}

// ANCHOR_END: done

// ANCHOR: watch_all

// watch checks every copy until ctx ends. A copy that joins gets a check of its own, which ends when the copy is taken out.
func (p *pool) watch(ctx context.Context, client *http.Client, every, limit time.Duration, path string, log *slog.Logger) {
	var checks sync.WaitGroup
	defer checks.Wait()
	stops := map[*backend]context.CancelFunc{}
	for {
		p.mu.Lock()
		current := p.backends
		p.mu.Unlock()
		for b, stop := range stops {
			if !slices.Contains(current, b) {
				stop()
				delete(stops, b)
			}
		}
		for _, b := range current {
			if stops[b] == nil {
				own, stop := context.WithCancel(ctx)
				stops[b] = stop
				checks.Go(func() { p.watchCopy(own, b, client, every, limit, path, log) })
			}
		}
		select {
		case <-p.changed:
		case <-ctx.Done():
			return
		}
	}
}

// ANCHOR_END: watch_all

// ANCHOR: watch

// watchCopy asks one copy for path, again and again, until ctx ends. Two failures in a row take it out, and one
// success brings it back. Each copy has its own goroutine for this, so that a frozen one doesn't delay the others.
func (p *pool) watchCopy(ctx context.Context, b *backend, client *http.Client, every, limit time.Duration, path string, log *slog.Logger) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	failures := 0
	for {
		err := check(ctx, client, limit, b.url.JoinPath(path).String())
		if ctx.Err() != nil {
			return // we stopped the check ourselves, so it says nothing about the copy
		}
		if err == nil {
			failures = 0
			if p.setUnhealthy(b, false) {
				log.Info("copy is back", "url", b.url.String())
			}
		} else if failures++; failures >= 2 && p.setUnhealthy(b, true) {
			log.Warn("copy is out", "url", b.url.String(), "error", err.Error())
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

func check(ctx context.Context, client *http.Client, limit time.Duration, url string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.CopyN(io.Discard, resp.Body, 4096) // a connection can only be used again once its answer was read
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %d", resp.StatusCode)
	}
	return nil
}

// ANCHOR_END: watch

// setUnhealthy says whether that changed anything.
func (p *pool) setUnhealthy(b *backend, unhealthy bool) (changed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed = b.unhealthy != unhealthy
	b.unhealthy = unhealthy
	return changed
}

// backendState is for the metrics.
type backendState struct {
	URL      string
	State    string // ok, unhealthy, open or trial
	InFlight int
}

func (p *pool) states() []backendState {
	p.mu.Lock()
	defer p.mu.Unlock()
	var all []backendState
	for _, b := range p.backends {
		state := "ok"
		switch {
		case b.unhealthy:
			state = "unhealthy"
		case b.onTrial:
			state = "trial"
		case b.wait > 0:
			state = "open"
		}
		all = append(all, backendState{b.url.String(), state, b.inFlight})
	}
	return all
}
