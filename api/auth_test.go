package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRegisterAndLogin(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	creds := obj{"email": "ada@example.com", "password": testPassword}
	a.want(t, 201, "POST", "/v1/users", "", creds)
	login := a.want(t, 201, "POST", "/v1/sessions", "", creds)
	expires, err := time.Parse(time.RFC3339, login["expires_at"].(string))
	if err != nil || time.Until(expires) < 23*time.Hour || time.Until(expires) > 25*time.Hour {
		t.Errorf("expires_at %v, %v", login["expires_at"], err)
	}
	a.want(t, 200, "GET", "/v1/accounts", login["token"].(string), nil)
	a.want(t, 401, "GET", "/v1/accounts", "", nil)
	a.want(t, 401, "GET", "/v1/accounts", "ses_wrong", nil)
}

func TestRegisterValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	for _, c := range []obj{
		{"email": "not-an-email", "password": testPassword},
		{"email": "Ada <ada@example.com>", "password": testPassword},
		{"email": "", "password": testPassword},
		{"email": strings.Repeat("a", 250) + "@example.com", "password": testPassword},
		{"email": "ada@example.com", "password": "seven77"},
		{"email": "ada@example.com", "password": strings.Repeat("x", 129)},
	} {
		a.want(t, 422, "POST", "/v1/users", "", c)
	}
}

func TestDuplicateEmail(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.want(t, 201, "POST", "/v1/users", "", obj{"email": "a@x.com", "password": testPassword})
	a.want(t, 409, "POST", "/v1/users", "", obj{"email": "A@x.com", "password": testPassword})

	var mu sync.Mutex
	got := map[int]int{}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			status, _ := a.do("POST", "/v1/users", "", obj{"email": "b@x.com", "password": testPassword})
			mu.Lock()
			got[status]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if got[201] != 1 || got[409] != 9 {
		t.Errorf("got %v", got)
	}
}

// Both failures must look the same and cost the same, or a stranger could find out who has an account.
func TestLoginSameAnswer(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.want(t, 201, "POST", "/v1/users", "", obj{"email": "a@x.com", "password": testPassword})

	before := a.passwords.runs.Load()
	s1, wrongPassword := a.do("POST", "/v1/sessions", "", obj{"email": "a@x.com", "password": "wrong horse"})
	middle := a.passwords.runs.Load()
	s2, unknownEmail := a.do("POST", "/v1/sessions", "", obj{"email": "b@x.com", "password": "wrong horse"})
	after := a.passwords.runs.Load()

	if s1 != 401 || s2 != 401 || !sameProblem(t, wrongPassword, unknownEmail) {
		t.Errorf("%d %s\n%d %s", s1, wrongPassword, s2, unknownEmail)
	}
	if middle-before != 1 || after-middle != 1 {
		t.Errorf("hashes run: %d and %d, want 1 and 1", middle-before, after-middle)
	}
}

func TestLogout(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
	a.want(t, 401, "GET", "/v1/accounts", token, nil)
}

func TestExpiredSession(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	if _, err := a.pool.Exec(context.Background(), "update sessions set expires_at = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	a.want(t, 401, "GET", "/v1/accounts", token, nil)
}

func TestTokensAreStoredHashed(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	key := a.want(t, 201, "POST", "/v1/api-keys", token, obj{"name": "ci", "scope": "read"})["key"].(string)
	var stored string
	err := a.pool.QueryRow(context.Background(), `select string_agg(s::text, '') || (select string_agg(k::text, '') from api_keys k)
		|| (select string_agg(encode(token_hash, 'escape'), '') from sessions) from sessions s`).Scan(&stored)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{token, key} {
		if strings.Contains(stored, secret[4:]) {
			t.Error("a token is stored in readable form")
		}
	}
}

func TestPasswordHash(t *testing.T) {
	t.Parallel()
	ctx, p := context.Background(), newPasswords()
	one, err := p.hash(ctx, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	two, _ := p.hash(ctx, testPassword)
	if one == two || !strings.HasPrefix(one, "$argon2id$v=19$m=19456,t=2,p=1$") || bytes.Contains([]byte(one), []byte(testPassword)) {
		t.Errorf("%s\n%s", one, two)
	}
	for pw, want := range map[string]bool{testPassword: true, "wrong": false, "": false} {
		if ok, err := p.check(ctx, pw, one); ok != want || err != nil {
			t.Errorf("%q: %v %v", pw, ok, err)
		}
	}
	if _, err := p.check(ctx, "x", "damaged"); err == nil {
		t.Error("a damaged hash must be an error")
	}
}

// With every slot taken, the next hash must wait, and give up when its request's time is over.
func TestPasswordHashesAreLimited(t *testing.T) {
	t.Parallel()
	p := newPasswords()
	for range cap(p.slots) {
		p.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.hash(ctx, testPassword); !errors.Is(err, context.DeadlineExceeded) || p.runs.Load() != 0 {
		t.Errorf("got %v after %d hashes", err, p.runs.Load())
	}
}
