package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"
)

const mostBetweenNodes = 16 << 20 // bytes. A snapshot of a full list has about 2 million

// ANCHOR: peers

// peers sends to the other nodes. Each has a short queue and one goroutine, so that a slow node holds up nobody else.
type peers struct {
	self     int
	urls     []string
	password string
	client   *http.Client
	queues   []chan message
	log      *slog.Logger
}

func newPeers(self int, addrs []string, password string, log *slog.Logger) *peers {
	p := &peers{self: self, password: password, log: log, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}} // or a stranger could get the password
	for _, addr := range addrs {
		p.urls = append(p.urls, "http://"+addr)
		p.queues = append(p.queues, make(chan message, 64))
	}
	return p
}

// send never waits. If a queue is full, the message is dropped: whoever has something to say in Raft says it again.
func (p *peers) send(messages []message) {
	for _, m := range messages {
		select {
		case p.queues[m.To] <- m:
		default:
		}
	}
}

// run sends to one other node until ctx ends.
func (p *peers) run(ctx context.Context, to int) {
	away := false
	for {
		var batch []message
		select {
		case m := <-p.queues[to]:
			batch = append(batch, m)
		case <-ctx.Done():
			return
		}
		for range len(p.queues[to]) { // everything that waits goes along
			batch = append(batch, <-p.queues[to])
		}
		limited, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := p.ask(limited, to, "/raft", batch, nil)
		cancel()
		if ctx.Err() == nil && away != (err != nil) {
			if away = err != nil; away {
				p.log.Warn("can't reach a node, trying on", "peer", p.urls[to], "error", err.Error())
			} else {
				p.log.Info("a node answers again", "peer", p.urls[to])
			}
		}
	}
}

// ANCHOR_END: peers

// peerAnswer is what the leader says to a node that passes something on.
type peerAnswer struct {
	Index uint64 `json:"index"`
	Error string `json:"error,omitempty"`
}

// The errors that keep their meaning on the way from the leader to the client.
var passedOn = []error{errNoLeader, errMaybe, errNotListed, errFull}

func (p *peers) ask(ctx context.Context, to int, path string, question, answer any) error {
	body, err := json.Marshal(question)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.urls[to]+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.password)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return errors.New("answered " + resp.Status)
	}
	if answer != nil {
		return json.Unmarshal(raw, answer)
	}
	return nil
}

// passOn asks the leader, once. If the way breaks, we can't know whether it heard us.
func (p *peers) passOn(ctx context.Context, leader int, path string, c change) (uint64, error) {
	var a peerAnswer
	if err := p.ask(ctx, leader, path, c, &a); err != nil {
		return 0, errMaybe
	}
	if a.Error == "" {
		return a.Index, nil
	}
	for _, err := range passedOn {
		if a.Error == err.Error() {
			return 0, err
		}
	}
	return 0, badRequest{a.Error}
}

func (p *peers) change(ctx context.Context, leader int, c change) (uint64, error) {
	return p.passOn(ctx, leader, "/change", c)
}

func (p *peers) alive(ctx context.Context, leader int, c change) error {
	_, err := p.passOn(ctx, leader, "/alive", c)
	return err
}

func (p *peers) confirmed(ctx context.Context, leader int) (uint64, error) {
	index, err := p.passOn(ctx, leader, "/confirmed", change{})
	if err != nil {
		return 0, errNoLeader // a read changes nothing, so there's no "maybe"
	}
	return index, nil
}

// peerRoutes is what this node answers to the others. It never passes anything on again.
func (n *node) peerRoutes(password string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /raft", func(w http.ResponseWriter, r *http.Request) {
		var batch []message
		if !readJSON(w, r, mostBetweenNodes, &batch) {
			return
		}
		select {
		case n.calls <- func(now time.Time) {
			for _, m := range batch {
				if m.To == n.self && m.From != n.self && m.From >= 0 && m.From < len(n.peers.urls) {
					n.raft.receive(m, now)
				}
			}
		}:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	leader := func(f func(ctx context.Context, c change) (uint64, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var c change
			if !readJSON(w, r, 1<<16, &c) {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), changeLimit)
			defer cancel()
			var a peerAnswer
			var err error
			if a.Index, err = f(ctx, c); err != nil {
				a.Error = err.Error()
			}
			writeJSON(w, http.StatusOK, a)
		}
	}
	mux.HandleFunc("POST /change", leader(n.changeHere))
	mux.HandleFunc("POST /alive", leader(func(ctx context.Context, c change) (uint64, error) {
		return 0, n.aliveHere(ctx, c.Service, c.ID)
	}))
	mux.HandleFunc("POST /confirmed", leader(func(ctx context.Context, _ change) (uint64, error) { return n.confirmedHere(ctx) }))
	return needPassword(mux, password)
}
