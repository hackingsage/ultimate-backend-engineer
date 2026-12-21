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
	"reflect"
	"strings"
	"testing"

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
// testApp is the whole API over a database of its own. Requests go straight to the handler, without a network.
type testApp struct {
	*App
	h http.Handler
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	a := newApp(testPool(t), slog.New(slog.DiscardHandler))
	app := &testApp{a, a.routes()}
	app.cacheForSuite(t)
	return app
}

// do sends one request. A string body is sent as it is, anything else as JSON.
func (a *testApp) do(method, path, token string, body any) (int, []byte) {
	return a.send(context.Background(), method, path, token, "", body)
}

func (a *testApp) send(ctx context.Context, method, path, token, key string, body any) (int, []byte) {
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
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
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

const testPassword = "correct horse"

// user registers and logs in somebody new.
func (a *testApp) user(t *testing.T) (id, token string) {
	t.Helper()
	body := obj{"email": strings.ToLower(rand.Text()) + "@example.com", "password": testPassword}
	id = a.want(t, 201, "POST", "/v1/users", "", body)["id"].(string)
	return id, a.want(t, 201, "POST", "/v1/sessions", "", body)["token"].(string)
}

func (a *testApp) account(t *testing.T, token, currency string) string {
	t.Helper()
	return a.want(t, 201, "POST", "/v1/accounts", token, obj{"name": "main", "currency": currency})["id"].(string)
}

// sameProblem reports whether two error bodies are equal once the request id is removed.
func sameProblem(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y obj
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		t.Fatalf("not JSON: %s / %s", a, b)
	}
	delete(x, "request_id")
	delete(y, "request_id")
	return reflect.DeepEqual(x, y)
}

func code(raw []byte) string {
	var p problem
	json.Unmarshal(raw, &p)
	return p.Code
}

// admin is a user who may make deposits.
func (a *testApp) admin(t *testing.T) (token string) {
	t.Helper()
	id, token := a.user(t)
	if _, err := a.pool.Exec(context.Background(), "update users set is_admin = true where id = $1", id); err != nil {
		t.Fatal(err)
	}
	return token
}

func (a *testApp) deposit(t *testing.T, adminToken, account string, amount int64) {
	t.Helper()
	body := obj{"to_account": account, "amount": amount, "currency": "INR"}
	if status, raw := a.send(context.Background(), "POST", "/v1/deposits", adminToken, rand.Text(), body); status != 201 {
		t.Fatalf("deposit: %d %s", status, raw)
	}
}

func (a *testApp) transfer(token, key, from, to string, amount int64) (int, []byte) {
	return a.send(context.Background(), "POST", "/v1/transfers", token, key,
		obj{"from_account": from, "to_account": to, "amount": amount, "currency": "INR"})
}

// number runs a query that returns one number.
func (a *testApp) number(t *testing.T, sql string, args ...any) (n int64) {
	t.Helper()
	if err := a.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (a *testApp) balance(t *testing.T, account string) int64 {
	t.Helper()
	return a.number(t, "select balance from accounts where id = $1", account)
}

func decodeObj(t *testing.T, raw []byte) (o obj) {
	t.Helper()
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return o
}
