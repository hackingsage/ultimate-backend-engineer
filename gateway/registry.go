package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"time"
)

const (
	onlyAdd       = 15 * time.Second // after the first list of a registry
	waitForNews   = 30 * time.Second // that long, a node may hold our question
	askLimit      = 2 * time.Second  // for everything else about a question
	shortestPause = 100 * time.Millisecond
	longestPause  = 5 * time.Second
	maxList       = 4 << 20 // shortcut: about 20,000 copies, twice what the registry takes. Read in pieces if it ever takes more
)

// serviceList is what a node of the registry answers.
type serviceList struct {
	Service string `json:"service"`
	Cluster string `json:"cluster"`  // made up when the registry was set up
	Version uint64 `json:"version"`  // counts up within a cluster
	InTouch bool   `json:"in_touch"` // false: this node has no leader, and its list may be old
	Copies  []struct {
		URL string `json:"url"` // "unsure" copies are used like all others: our own checks decide
	} `json:"copies"`
}

// follower keeps a pool's copies as the registry has them. Everything in it belongs to follow's goroutine. No request ever
// waits for it: whatever goes wrong here, the pool still has its last addresses.
type follower struct {
	service string
	nodes   []string
	secret  string
	client  *http.Client // it mustn't follow redirects, or a stranger could get the password
	pool    *pool
	log     *slog.Logger

	node    int  // the one that we ask next
	staying bool // it was in touch, so wait for news there
	away    bool // nobody answered last time

	cluster  string
	version  uint64
	latest   []*url.URL // the newest list, if the pool isn't exactly that yet
	addUntil time.Time  // zero: this cluster hasn't named any copy yet
}

func newFollower(service string, c registryConfig, client *http.Client, p *pool, log *slog.Logger) *follower {
	return &follower{service: service, nodes: c.Addresses, secret: c.Password, client: client, pool: p, log: log.With("service", service)}
}

// ANCHOR: follow

// follow asks for news until ctx ends.
func (f *follower) follow(ctx context.Context) {
	pause := shortestPause
	for {
		list, err := f.news(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			f.use(list)
		}
		if f.latest != nil && !time.Now().Before(f.addUntil) {
			f.pool.set(f.latest)
			f.latest = nil
		}
		if f.away != (err != nil) {
			f.away = err != nil
			if f.away {
				f.log.Warn("the registry doesn't answer; keeping the addresses", "error", err.Error())
			} else {
				f.log.Info("the registry answers")
			}
		}
		if f.staying {
			pause = shortestPause // even then a short one, in case a node answers at once instead of waiting
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		pause = min(2*pause, longestPause)
	}
}

// ANCHOR_END: follow

// ANCHOR: use

// use takes over a list, if it's news.
func (f *follower) use(list serviceList) {
	if list.Cluster != f.cluster { // the registry was set up anew, and its versions begin again
		f.cluster, f.addUntil = list.Cluster, time.Time{}
	} else if list.Version <= f.version {
		return // from a node that's behind
	}
	f.version = list.Version // of an empty list too, or we'd get the same one again at once, forever
	f.latest = nil

	var urls []*url.URL
	for _, c := range list.Copies {
		u, err := copyURL(c.URL)
		if err != nil {
			f.log.Warn("skipping a copy from the registry", "error", err.Error())
			continue
		}
		urls = append(urls, u)
	}
	if len(urls) == 0 {
		// If they really are all gone, calling the old addresses fails just the same.
		f.log.Warn("the registry has no copies; keeping the addresses", "version", list.Version)
		return
	}
	f.log.Info("news from the registry", "version", list.Version, "copies", len(urls))
	if f.addUntil.IsZero() { // a registry that was just set up knows one copy before it knows three
		f.addUntil = time.Now().Add(onlyAdd)
	}
	f.pool.add(urls)
	f.latest = urls // follow makes it the whole list, as soon as it may
}

// ANCHOR_END: use

// ANCHOR: news

// news waits at a node that's in touch with the others. Without one, it asks them all. If none is in touch, the newest of
// their lists must do.
func (f *follower) news(ctx context.Context) (best serviceList, err error) {
	if f.staying {
		wait := waitForNews
		if f.latest != nil { // be back when the pool may get the whole list
			wait = min(wait, max(time.Second, time.Until(f.addUntil)))
		}
		if list, err := f.ask(ctx, wait); err == nil && list.InTouch {
			return list, nil
		}
		f.staying = false
		f.node++
	}
	found := false
	var problems error
	for range f.nodes {
		list, err := f.ask(ctx, 0)
		if err == nil && list.InTouch {
			f.staying = true
			return list, nil
		}
		if err != nil {
			problems = errors.Join(problems, err)
		} else if !found || list.Cluster == best.Cluster && list.Version > best.Version {
			best, found = list, true
		}
		f.node++
	}
	if found {
		return best, nil
	}
	return best, problems
}

// ANCHOR_END: news

// ask gets the list from one node: at once, or with wait, as soon as there's a newer one than ours.
func (f *follower) ask(ctx context.Context, wait time.Duration) (list serviceList, err error) {
	ctx, cancel := context.WithTimeout(ctx, wait+askLimit)
	defer cancel()
	node := f.nodes[f.node%len(f.nodes)]
	target := "http://" + node + "/v1/services/" + f.service
	if wait > 0 {
		target += fmt.Sprintf("?after=%d&wait=%ds", f.version, int(math.Ceil(wait.Seconds())))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return list, err
	}
	if f.secret != "" {
		req.Header.Set("Authorization", "Bearer "+f.secret)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return list, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return list, fmt.Errorf("%s answered %d", node, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxList+1))
	if err != nil {
		return list, fmt.Errorf("%s: %w", node, err)
	}
	if len(raw) > maxList {
		return list, fmt.Errorf("%s sent more than %d bytes", node, maxList)
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return list, fmt.Errorf("%s sent something else than a list: %w", node, err)
	}
	if list.Service != f.service || list.Cluster == "" { // no cluster: a new or wiped node that knows nothing yet
		return list, fmt.Errorf("%s has no list of %s yet", node, f.service)
	}
	return list, nil
}
