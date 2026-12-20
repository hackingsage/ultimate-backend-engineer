package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ANCHOR: test_pool
// testSchema makes an empty schema of its own for one test and returns a connection string that uses it.
// Tests can then run in parallel without seeing each other's rows.
func testSchema(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		// Fail, don't skip: a skipped test looks green while proving nothing.
		t.Fatal("TEST_DATABASE_URL is not set; see the README's quick start")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "drop schema "+schema+" cascade"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "search_path=" + schema
}

func openPool(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := connect(context.Background(), url+"&pool_max_conns=10")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := openPool(t, testSchema(t))
	if err := migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// ANCHOR_END: test_pool

// ANCHOR: test_app
const (
	testProducer = "test-producer-token"
	testWorker   = "test-worker-token"
)

// testApp is the whole service over a database of its own. Requests go straight to the handler, without a network.
type testApp struct {
	*App
	h http.Handler
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	cfg := config{producerToken: testProducer, workerToken: testWorker, lease: 30 * time.Second}
	a := newApp(testPool(t), slog.New(slog.DiscardHandler), cfg)
	return &testApp{a, a.routes()}
}

// do sends one request. A string body is sent as it is, anything else as JSON.
func (a *testApp) do(method, path, token string, body any) (int, []byte) {
	return a.send(context.Background(), method, path, token, body)
}

func (a *testApp) send(ctx context.Context, method, path, token string, body any) (int, []byte) {
	var raw []byte
	if s, ok := body.(string); ok {
		raw = []byte(s)
	} else if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(raw))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := serveOne(a.h, r)
	return w.Code, w.Body.Bytes()
}

// ANCHOR_END: test_app

type obj = map[string]any

// want sends a request, checks the status, and returns the decoded body.
func (a *testApp) want(t *testing.T, status int, method, path, token string, body any) obj {
	t.Helper()
	code, raw := a.do(method, path, token, body)
	if code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, code, status, raw)
	}
	var out obj
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: %v in %q", method, path, err, raw)
		}
	}
	return out
}

func code(raw []byte) string {
	var p problem
	json.Unmarshal(raw, &p)
	return p.Code
}

// number runs a query that returns one number.
func (a *testApp) number(t *testing.T, sql string, args ...any) (n int64) {
	t.Helper()
	if err := a.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func decodeObj(t *testing.T, raw []byte) (o obj) {
	t.Helper()
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return o
}

func serveOne(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
