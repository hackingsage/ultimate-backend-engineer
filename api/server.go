package main

import (
	"context"
	"crypto/rand"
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
	passwords *passwords
	metrics   *metrics
	tokens    *tokenCache // nil: ask Postgres every time
	events    *sender     // nil: no broker
}

func newApp(pool *pgxpool.Pool, log *slog.Logger) *App {
	return &App{pool: pool, log: log, passwords: newPasswords(), metrics: newMetrics()}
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
		{"POST", "/v1/users", a.register},
		{"POST", "/v1/sessions", a.login},
		{"DELETE", "/v1/sessions/current", a.auth(needSession, a.logout)},
		{"POST", "/v1/api-keys", a.auth(needSession, a.createAPIKey)},
		{"GET", "/v1/api-keys", a.auth(needSession, a.listAPIKeys)},
		{"DELETE", "/v1/api-keys/{id}", a.auth(needSession, a.revokeAPIKey)},
		{"POST", "/v1/accounts", a.auth(needWrite, a.createAccount)},
		{"GET", "/v1/accounts", a.auth(needRead, a.listAccounts)},
		{"GET", "/v1/accounts/{id}", a.auth(needRead, a.getAccount)},
		{"POST", "/v1/transfers", a.auth(needWrite, a.createTransfer)},
		{"GET", "/v1/transfers/{id}", a.auth(needRead, a.getTransfer)},
		{"POST", "/v1/deposits", a.auth(needAdmin, a.createDeposit)},
		{"GET", "/v1/accounts/{id}/entries", a.auth(needRead, a.listEntries)},
		{"DELETE", "/v1/idempotency-keys", a.auth(needAdmin, a.cleanIdempotencyKeys)},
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
const requestTimeout = 10 * time.Second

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
