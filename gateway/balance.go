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
	backends    []*backend
}

// ANCHOR_END: pool

func newPool(urls []*url.URL, maxInFlight int, now func() time.Time) *pool {
	p := &pool{maxInFlight: maxInFlight, now: now}
	for _, u := range urls {
		p.backends = append(p.backends, &backend{url: u})
	}
	return p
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

// ANCHOR: watch

// watch asks every copy for path, again and again, until ctx ends. Two failures in a row take a copy out,
// and one success brings it back.
func (p *pool) watch(ctx context.Context, client *http.Client, every, limit time.Duration, path string, log *slog.Logger) {
	var wg sync.WaitGroup
	for _, b := range p.backends {
		wg.Go(func() { // each copy has its own, so that a frozen one doesn't delay the others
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
		})
	}
	wg.Wait()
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
