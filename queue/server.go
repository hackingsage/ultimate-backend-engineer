package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// App holds what the handlers share.
type App struct {
	pool      *pgxpool.Pool
	log       *slog.Logger
	cfg       config
	metrics   *metrics
	closing   chan struct{} // closed when the server is told to stop
	wake      *waker
	pollEvery time.Duration // how often a waiting request looks by itself
}

func newApp(pool *pgxpool.Pool, log *slog.Logger, cfg config) *App {
	return &App{pool: pool, log: log, cfg: cfg, metrics: newMetrics(), closing: make(chan struct{}),
		wake: &waker{waiting: map[string]chan struct{}{}}, pollEvery: time.Second}
}

// ANCHOR: routes
// handler is an http.HandlerFunc that may fail. handle turns the error into a response.
type handler func(w http.ResponseWriter, r *http.Request) error

type route struct {
	method, path string
	h            handler
}

func (a *App) routeTable() []route {
	return []route{
		{"POST", "/v1/jobs", a.allow(a.cfg.producerToken, a.createJob)},
		{"GET", "/v1/jobs", a.allow(a.cfg.producerToken, a.listJobs)},
		{"GET", "/v1/jobs/{id}", a.allow(a.cfg.producerToken, a.getJob)},
		{"DELETE", "/v1/jobs/{id}", a.allow(a.cfg.producerToken, a.cancelJob)},
		{"POST", "/v1/jobs/{id}/retry", a.allow(a.cfg.producerToken, a.rerunJob)},
		{"POST", "/v1/schedules", a.allow(a.cfg.producerToken, a.createSchedule)},
		{"GET", "/v1/schedules", a.allow(a.cfg.producerToken, a.listSchedules)},
		{"DELETE", "/v1/schedules/{id}", a.allow(a.cfg.producerToken, a.deleteSchedule)},
		{"POST", "/v1/leases", a.allow(a.cfg.workerToken, a.takeLeases)},
		{"POST", "/v1/leases/{token}/renew", a.allow(a.cfg.workerToken, a.renewLease)},
		{"POST", "/v1/leases/{token}/complete", a.allow(a.cfg.workerToken, a.completeLease)},
		{"POST", "/v1/leases/{token}/fail", a.allow(a.cfg.workerToken, a.failLease)},
		{"GET", "/healthz", a.healthz},
		{"GET", "/readyz", a.readyz},
		{"GET", "/metrics", a.serveMetrics},
	}
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	methods := map[string][]string{}
	for _, rt := range a.routeTable() {
		mux.Handle(rt.method+" "+rt.path, a.handle(rt.h))
		methods[rt.path] = append(methods[rt.path], rt.method)
	}
	// A path without a method is less specific, so it catches only the methods not listed above.
	for path, allowed := range methods {
		mux.Handle(path, a.handle(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			return fail(http.StatusMethodNotAllowed, "method_not_allowed", "")
		}))
	}
	mux.Handle("/", a.handle(func(http.ResponseWriter, *http.Request) error {
		return fail(http.StatusNotFound, "not_found", "no such route")
	}))
	return a.middleware(mux)
}

// ANCHOR_END: routes

// ANCHOR: allow
// allow runs h only for requests that carry this token.
func (a *App) allow(token string, h handler) handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	return func(w http.ResponseWriter, r *http.Request) error {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 { // equal lengths, so the time gives nothing away
			w.Header().Set("WWW-Authenticate", "Bearer")
			return fail(http.StatusUnauthorized, "unauthorized", "missing token, or not the one for this route")
		}
		return h(w, r)
	}
}

// ANCHOR_END: allow

// ANCHOR: health
// healthz says "the program runs". If it fails, restart the program.
func (a *App) healthz(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readyz says "send me requests". It fails while Postgres is away, when a restart wouldn't help.
func (a *App) readyz(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.pool.Ping(ctx); err != nil {
		a.log.Error("not ready", "error", err.Error())
		return fail(http.StatusServiceUnavailable, "unavailable", "the database can't be reached")
	}
	return writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ANCHOR_END: health

// ANCHOR: handle
func (a *App) handle(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			a.writeError(w, r, err)
		}
	})
}

func (a *App) writeError(w http.ResponseWriter, r *http.Request, err error) {
	id := requestID(r.Context())
	p := toProblem(err)
	p.RequestID = id
	if p.Status >= 500 {
		a.log.Error("request failed", "request_id", id, "error", err.Error())
	}
	body, _ := json.Marshal(p) // strings and an int: can't fail
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	w.Write(append(body, '\n'))
}

// ANCHOR_END: handle

// ANCHOR: middleware
const requestTimeout = (maxWait + 5) * time.Second // a request for jobs may wait for maxWait

type requestIDKey struct{}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

var goodRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// middleware gives each request an id, a deadline, protection from panics, and one log line.
func (a *App) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-ID")
		if !goodRequestID.MatchString(id) {
			id = rand.Text()
		}
		w.Header().Set("X-Request-ID", id)

		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), requestIDKey{}, id), requestTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		rec := &recorder{ResponseWriter: w}

		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v) // net/http's own way to drop a connection
				}
				a.log.Error("panic", "request_id", id, "panic", v, "stack", string(debug.Stack()))
				if rec.status == 0 {
					a.writeError(rec, r, errors.New("panic"))
				}
			}
			took := time.Since(start)
			a.metrics.observe(r.Pattern, r.Method, rec.status, took) // the mux filled in r.Pattern
			a.log.Info("request", "request_id", id, "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "ms", took.Milliseconds())
		}()
		next.ServeHTTP(rec, r)
	})
}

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

// ANCHOR_END: middleware
