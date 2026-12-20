package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func (a *testApp) login(email, password string) (int, []byte) {
	return a.do("POST", "/v1/sessions", "", obj{"email": email, "password": password})
}

func TestLoginLimit(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	for _, email := range []string{"ada@x.com", "bob@x.com"} {
		a.want(t, 201, "POST", "/v1/users", "", obj{"email": email, "password": testPassword})
	}
	_, raw := a.login("ada@x.com", testPassword)
	session := decodeObj(t, raw)["token"].(string)

	for _, email := range []string{"ada@x.com", "nobody@x.com"} { // the limit must not reveal who has an account
		for i := range 10 {
			if status, raw := a.login(strings.ToUpper(email[:1])+email[1:], "wrong horse"); status != 401 {
				t.Fatalf("%s, guess %d: %d %s", email, i+1, status, raw)
			}
		}
		r := httptest.NewRequest("POST", "/v1/sessions", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, email, testPassword)))
		w := serveOne(a.h, r)
		wait, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if w.Code != 429 || code(w.Body.Bytes()) != "too_many_logins" || err != nil || wait < 890 || wait > 900 {
			t.Errorf("%s: %d %s, Retry-After %q", email, w.Code, w.Body, w.Header().Get("Retry-After"))
		}
	}
	if status, raw := a.login("bob@x.com", testPassword); status != 201 {
		t.Errorf("somebody else: %d %s", status, raw)
	}
	a.want(t, 200, "GET", "/v1/accounts", session, nil)

	if _, err := a.pool.Exec(context.Background(), "update login_attempts set since = since - interval '15 minutes'"); err != nil {
		t.Fatal(err)
	}
	if status, raw := a.login("ada@x.com", testPassword); status != 201 {
		t.Errorf("after 15 minutes: %d %s", status, raw)
	}
}

func TestLoginResetsTheCount(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.want(t, 201, "POST", "/v1/users", "", obj{"email": "ada@x.com", "password": testPassword})
	for range 3 {
		for range 9 {
			a.login("ada@x.com", "wrong horse")
		}
		if status, raw := a.login("ada@x.com", testPassword); status != 201 {
			t.Fatalf("%d %s", status, raw)
		}
	}
}

// Counting after the check would let all of these through: each would see that nobody has failed yet.
func TestManyGuessesAtOnce(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.want(t, 201, "POST", "/v1/users", "", obj{"email": "ada@x.com", "password": testPassword})
	before := a.passwords.runs.Load()
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() { a.login("ada@x.com", "wrong horse") })
	}
	wg.Wait()
	if n := a.passwords.runs.Load() - before; n != 10 {
		t.Errorf("%d passwords were checked, want 10", n)
	}
}

func TestOldLoginAttemptsAreForgotten(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	if _, err := a.pool.Exec(context.Background(), `insert into login_attempts (email_hash, attempts, since)
		select sha256(n::text::bytea), 1, now() - interval '1 day' from generate_series(1, 20) n`); err != nil {
		t.Fatal(err)
	}
	for i := range 11 {
		a.login(fmt.Sprintf("u%d@x.com", i), "wrong horse")
	}
	if n := a.number(t, "select count(*) from login_attempts where since < now() - interval '1 hour'"); n != 0 {
		t.Errorf("%d old rows left", n)
	}
}
