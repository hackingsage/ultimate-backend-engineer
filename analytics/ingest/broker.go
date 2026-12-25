package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	askBytes = 4 << 20  // the most that the broker gives at once
	maxBytes = 32 << 20 // of an answer: JSON can write one byte as six, and there's more around each event
	answerIn = 10 * time.Second
)

// client reads from the broker over one connection, one request at a time.
type client struct {
	topic, password string
	http            *http.Client
	dials           atomic.Int64 // how many connections there have been
}

func newClient(c config) *client {
	b := &client{topic: c.broker + "/topics/" + url.PathEscape(c.topic), password: c.password}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	b.http = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // the password is for this address
		Transport: &http.Transport{MaxConnsPerHost: 1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			b.dials.Add(1)
			return dialer.DialContext(ctx, network, addr)
		}}}
	return b
}

func (b *client) close() { b.http.CloseIdleConnections() }

// awayError: the broker can't be reached or can't answer now. Everything else won't get better by itself.
type awayError struct{ error }

// refusal is what the broker says when it doesn't give us what we asked for.
type refusal struct {
	status int
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Oldest int64  `json:"oldest"`
}

func (r *refusal) Error() string {
	return fmt.Sprintf("the broker answered %d %s: %s", r.status, r.Code, r.Detail)
}

func refused(err error, code string) *refusal {
	var r *refusal
	if errors.As(err, &r) && r.Code == code {
		return r
	}
	return nil
}

func (b *client) get(ctx context.Context, path string, wait time.Duration, into any) error {
	ctx, stop := context.WithTimeout(ctx, wait+answerIn)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, "GET", b.topic+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.password)
	resp, err := b.http.Do(req)
	if err != nil {
		return awayError{err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	switch {
	case err != nil:
		return awayError{err}
	case len(body) > maxBytes:
		return fmt.Errorf("the broker's answer is larger than %d bytes", maxBytes)
	case resp.StatusCode != http.StatusOK:
		r := &refusal{status: resp.StatusCode}
		json.Unmarshal(body, r) // if it isn't JSON, the status has to do
		if r.status >= 500 {
			return awayError{r}
		}
		return r
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("the broker's answer can't be understood: %w", err)
	}
	return nil
}

type extent struct{ Oldest, Next int64 }

func (b *client) extent(ctx context.Context, partition int) (e extent, err error) {
	return e, b.get(ctx, fmt.Sprintf("/partitions/%d", partition), 0, &e)
}

// extents asks for one partition after the other until there's no next one: the broker doesn't say how many it has.
func (b *client) extents(ctx context.Context) ([]extent, error) {
	var all []extent
	for len(all) < 10_000 {
		e, err := b.extent(ctx, len(all))
		if refused(err, "no_partition") != nil && len(all) > 0 {
			return all, nil
		}
		if err != nil {
			return nil, err
		}
		all = append(all, e)
	}
	return nil, errors.New("this isn't a broker: it says yes to every partition")
}

type event struct {
	lastRead // where the broker has it, and since when
	row      row
}

// badEvent stops ingest. To skip an event would make every later number wrong, and nobody would notice.
type badEvent struct {
	partition int
	offset    int64
	err       error
}

func (e *badEvent) Error() string {
	return fmt.Sprintf("the event at offset %d of partition %d can't be understood: %v", e.offset, e.partition, e.err)
}

// fetch returns events from an offset on. If there are none yet, the broker waits for one, up to wait.
func (b *client) fetch(ctx context.Context, partition int, offset int64, size int, wait time.Duration) ([]event, error) {
	var answer struct {
		Events []struct {
			Offset int64
			Time   time.Time
			Value  json.RawMessage
		}
	}
	path := fmt.Sprintf("/partitions/%d/events?offset=%d&max_bytes=%d&wait_ms=%d", partition, offset, size, wait.Milliseconds())
	if err := b.get(ctx, path, wait, &answer); err != nil {
		return nil, err
	}
	out := make([]event, len(answer.Events))
	for i, e := range answer.Events {
		if want := offset + int64(i); e.Offset != want {
			return nil, fmt.Errorf("the broker gave offset %d of partition %d, where %d should be", e.Offset, partition, want)
		}
		r, err := parse(e.Value)
		if err != nil {
			return nil, &badEvent{partition, e.Offset, err}
		}
		out[i] = event{lastRead{e.Offset, e.Time.UnixMicro(), r.Entry}, r}
	}
	return out, nil
}

// ANCHOR: parse
func parse(raw []byte) (r row, err error) {
	var e struct {
		Entry, Previous, Amount int64
		Account, Kind, Currency string
		Other                   string `json:"other_account"`
		Time                    time.Time
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return r, err
	}
	r = row{Time: e.Time.UnixMicro(), Entry: e.Entry, Previous: e.Previous, Amount: e.Amount, Kind: e.Kind, Currency: e.Currency}
	if r.Account, err = parseID(e.Account); err != nil {
		return r, fmt.Errorf("account: %w", err)
	}
	if r.Other, err = parseID(e.Other); err != nil {
		return r, fmt.Errorf("other_account: %w", err)
	}
	switch {
	case e.Entry < 1 || e.Previous < 0 || e.Previous >= e.Entry:
		err = fmt.Errorf("entry %d can't come after entry %d", e.Entry, e.Previous)
	case e.Amount == 0:
		err = errors.New("no amount")
	case e.Time.IsZero():
		err = errors.New("no time")
	case e.Kind == "" || e.Currency == "":
		err = errors.New("no kind or no currency")
	}
	return r, err
}

// ANCHOR_END: parse

// parseID reads an id as PostgreSQL writes it.
func parseID(s string) (id [16]byte, err error) {
	raw, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(raw) != 16 || s != formatID([16]byte(raw)) {
		return id, errors.New("not an id")
	}
	return [16]byte(raw), nil
}

func formatID(id [16]byte) string {
	h := hex.EncodeToString(id[:])
	return strings.Join([]string{h[:8], h[8:12], h[12:16], h[16:20], h[20:]}, "-")
}
