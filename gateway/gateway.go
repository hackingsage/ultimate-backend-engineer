package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	connectTimeout = time.Second
	maxBody        = 64 << 10
)

type gateway struct {
	routes                []*route // the longest prefix first
	forwarder             *forwarder
	address, login, token *limit
	cache                 *cache // nil: each gateway counts alone
	metrics               *metrics
	log                   *slog.Logger
}

type route struct {
	cfg    routeConfig
	pool   *pool
	budget *budget
}

func newGateway(c config, log *slog.Logger) (*gateway, error) {
	g := &gateway{forwarder: newForwarder(connectTimeout), metrics: newMetrics(), log: log,
		address: newLimit("address", c.Limits.Address), login: newLimit("login", c.Limits.Login), token: newLimit("token", c.Limits.Token)}
	if c.Cache != nil {
		g.cache = newCache(c.Cache.Addresses, c.Cache.Password, log)
	}
	for _, rc := range c.Routes {
		urls, err := rc.urls()
		if err != nil {
			return nil, err
		}
		g.routes = append(g.routes, &route{cfg: rc, pool: newPool(urls, rc.MaxInFlight, time.Now), budget: newBudget()})
	}
	slices.SortFunc(g.routes, func(a, b *route) int { return len(b.cfg.Prefix) - len(a.cfg.Prefix) })
	return g, nil
}

var goodRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Decide only on what the copy will see too. A client can make us remove any header by naming it in Connection, and
	// a request whose Idempotency-Key gets lost on the way isn't safe to repeat.
	r = r.Clone(r.Context())
	cleanHeaders(r.Header)

	id := r.Header.Get("X-Request-ID")
	if !goodRequestID.MatchString(id) {
		id = rand.Text()
	}
	w.Header().Set("X-Request-ID", id)
	rec := &recorder{ResponseWriter: w}
	name, tries := "none", 0
	defer func() { // also when we cut the connection by panicking with http.ErrAbortHandler
		took := time.Since(start)
		g.metrics.observe(name, r.Method, rec.status, took)
		g.log.Info("request", "request_id", id, "method", r.Method, "path", r.URL.Path, "status", rec.status, "tries", tries, "ms", took.Milliseconds())
	}()

	rt, p := g.route(r)
	if rt != nil {
		name = rt.cfg.Prefix
	}
	if p == nil {
		p = g.limit(rec, r, rt)
	}
	if p == nil {
		tries, p = g.relay(rec, r, rt, id)
	}
	if p != nil {
		p.send(rec, id)
	}
}

// ANCHOR: route
// route finds where a request belongs. Everything that isn't listed doesn't exist: a service's /metrics, for example.
func (g *gateway) route(r *http.Request) (*route, *problem) {
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace {
		return nil, fail(http.StatusMethodNotAllowed, "method_not_allowed", "")
	}
	// "/v1/../metrics" begins with /v1/ and leads somewhere else. No honest client sends such a path, so don't
	// repair it: whatever we understood, the copy might understand something different.
	if clean := path.Clean(r.URL.Path); r.URL.Path != clean && r.URL.Path != clean+"/" {
		return nil, fail(http.StatusBadRequest, "bad_path", "the path must not contain empty or dot segments")
	}
	if r.URL.RawPath != "" && r.URL.EscapedPath() != r.URL.RawPath { // Go would rewrite it, and turn %2F into a slash
		return nil, fail(http.StatusBadRequest, "bad_path", "the path has characters that must be escaped")
	}
	for _, rt := range g.routes {
		if strings.HasPrefix(r.URL.Path, rt.cfg.Prefix) {
			return rt, nil
		}
	}
	return nil, fail(http.StatusNotFound, "not_found", "no such route")
}

// ANCHOR_END: route

// ANCHOR: limit
// limit checks the caller's allowances. The address comes from the connection itself, never from a header,
// because a header says whatever the client wants it to say.
func (g *gateway) limit(w http.ResponseWriter, r *http.Request, rt *route) *problem {
	address := clientAddress(r.RemoteAddr)
	var deadline time.Time
	if g.cache != nil {
		deadline = time.Now().Add(g.cache.timeout) // for all checks of this request together
	}
	// Each check is a trip to the cache of its own. One trip for all of them would be faster, but it would take a token
	// from every bucket, even if the first limit already refuses the request.
	check := func(l *limit, key string) *problem {
		ok, wait := g.allow(l, key, deadline)
		if ok {
			return nil
		}
		g.metrics.count(fmt.Sprintf("gateway_limited_total{limit=%q}", l.name))
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		return fail(http.StatusTooManyRequests, "too_many_requests", "slow down; Retry-After says how long to wait")
	}
	if p := check(g.address, address); p != nil { // first, or made-up tokens would each get a fresh allowance
		return p
	}
	if slices.Contains(rt.cfg.LoginPaths, r.Method+" "+strings.TrimSuffix(r.URL.Path, "/")) {
		if p := check(g.login, address); p != nil {
			return p
		}
	}
	if token := r.Header.Get("Authorization"); token != "" {
		hash := sha256.Sum256([]byte(token)) // so that no token stays in our memory, or in the cache
		return check(g.token, hex.EncodeToString(hash[:]))
	}
	return nil
}

// ANCHOR_END: limit

// ANCHOR: relay
// relay sends the request to one copy, and perhaps to another, and passes the answer on. It returns a problem
// if there is no answer to pass on, and how often it tried.
func (g *gateway) relay(w http.ResponseWriter, r *http.Request, rt *route, id string) (int, *problem) {
	// We keep the body, because a retry has to send it again.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return 0, fail(http.StatusRequestEntityTooLarge, "body_too_large", "the limit is 64 KiB")
	} else if err != nil {
		return 0, fail(http.StatusBadRequest, "unreadable_body", "the request body could not be read")
	}
	ctx, cancel := context.WithTimeout(r.Context(), rt.cfg.TotalTimeout.Duration)
	defer cancel()
	safe := repeatable(r)
	limit := rt.cfg.TotalTimeout.Duration // giving up early on a request that nobody may repeat helps nobody
	if safe {
		limit = rt.cfg.TryTimeout.Duration
	}
	rt.budget.earn()

	var tried []*backend
	p := fail(http.StatusServiceUnavailable, "no_copy", "no copy of the service can take this request now; nothing was done")
	seen := false    // has any copy received it?
	var sick *answer // the last 502, 503 or 504. If there's nothing better, the client gets it as it is.
	defer func() {
		if sick != nil {
			sick.close()
		}
	}()
	for {
		b, trial := rt.pool.pick(tried, safe)
		if b != nil && len(tried) > 0 && !rt.budget.spend() {
			rt.pool.done(b, trial, unknown)
			g.metrics.count(`gateway_retries_total{result="over_budget"}`)
			b = nil
		}
		if b == nil {
			break
		}
		if len(tried) > 0 {
			g.metrics.count(`gateway_retries_total{result="sent"}`)
		}
		tried = append(tried, b)
		ans, arrived, err := g.forwarder.try(ctx, b.url, r, body, id, limit)
		seen = seen || arrived
		result := judge(r, ans, err)
		g.metrics.count(fmt.Sprintf("gateway_tries_total{copy=%q,outcome=%q}", b.url, result))
		// The copy has done its work, and its place is free. From here on, only the client's speed matters, and a client
		// that reads slowly, or never, must not keep the place from others or make the copy look broken.
		rt.pool.done(b, trial, result)
		if result == good {
			passOn(w, ans)
			return len(tried), nil
		}
		if result == unknown {
			return len(tried), fail(499, "client_closed_request", "") // nobody is listening; the number is nginx's, for the log
		}
		if ans != nil {
			if sick != nil {
				sick.close()
			}
			sick = ans
		} else {
			p = explain(err, seen, safe)
		}
		if len(tried) > maxRetries || ctx.Err() != nil || arrived && !safe {
			break
		}
	}
	if sick != nil {
		passOn(w, sick)
		return len(tried), nil
	}
	if p.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	return len(tried), p
}

// passOn sends the answer to the client. If that fails halfway, it breaks the connection, so that nobody takes the
// half for the whole.
// shortcut: up to 64 KiB wait in memory for each slow client, until the server's write timeout. The address limit bounds
// how many one client can have; give each piece a deadline of its own if that's still too much
func passOn(w http.ResponseWriter, a *answer) {
	if err := a.send(w); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// ANCHOR_END: relay

// ANCHOR: judge
// judge decides what a try says about the copy. A 500 is an answer, and perhaps a bug in the service: another copy
// has the same bug. 502, 503 and 504 mean that this copy can't work at the moment.
func judge(r *http.Request, ans *answer, err error) outcome {
	switch {
	case r.Context().Err() != nil:
		return unknown
	case err != nil:
		return bad
	case ans.status == http.StatusBadGateway || ans.status == http.StatusServiceUnavailable || ans.status == http.StatusGatewayTimeout:
		return bad
	}
	return good
}

// explain tells the client the one thing it needs to know: can it send the request again?
func explain(err error, arrived, safe bool) *problem {
	detail := "it may have worked; check before you send it again"
	if safe {
		detail = "it is safe to send it again, unchanged"
	}
	switch {
	case !arrived:
		return fail(http.StatusBadGateway, "unreachable", "the request was not sent, because no copy could be reached")
	case errors.Is(err, context.DeadlineExceeded):
		return fail(http.StatusGatewayTimeout, "copy_timeout", "the service took too long to answer; "+detail)
	}
	return fail(http.StatusBadGateway, "copy_failed", "the connection to the service broke; "+detail)
}

// ANCHOR_END: judge

func (o outcome) String() string { return [...]string{good: "good", bad: "bad", unknown: "unknown"}[o] }

// recorder remembers the status code, for the log.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
