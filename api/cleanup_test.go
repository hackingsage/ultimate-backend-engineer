package main

import (
	"context"
	"testing"
)

// oldKeys saves n idempotency keys for the user, each used the given number of days ago.
func (a *testApp) oldKeys(t *testing.T, userID string, n, days int) {
	t.Helper()
	if _, err := a.pool.Exec(context.Background(), `insert into idempotency_keys (user_id, key, request_hash, status, response, created_at)
		select $1, $3::int || ' days ago, ' || i, '', 201, '{}', now() - make_interval(days => $3) from generate_series(1, $2) i`,
		userID, n, days); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteOldKeysRefused(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	user, token := a.user(t)
	admin := a.admin(t)
	a.oldKeys(t, user, 1, 4000)
	readKey := a.want(t, 201, "POST", "/v1/api-keys", admin, obj{"name": "r", "scope": "read"})["key"].(string)
	for _, c := range []struct {
		name, token, query string
		status             int
		code               string
	}{
		{"no token", "", "?older_than_days=30", 401, "unauthorized"},
		{"not an admin", token, "?older_than_days=30", 403, "admin_required"},
		{"an admin's read key", readKey, "?older_than_days=30", 403, "insufficient_scope"},
		{"missing", admin, "", 422, "invalid_age"},
		{"empty", admin, "?older_than_days=", 422, "invalid_age"},
		{"too short", admin, "?older_than_days=29", 422, "invalid_age"},
		{"too long", admin, "?older_than_days=3651", 422, "invalid_age"},
		{"negative", admin, "?older_than_days=-30", 422, "invalid_age"},
		{"not whole", admin, "?older_than_days=30.5", 422, "invalid_age"},
		{"text", admin, "?older_than_days=month", 422, "invalid_age"},
		{"huge", admin, "?older_than_days=99999999999999999999", 422, "invalid_age"},
	} {
		status, raw := a.do("DELETE", "/v1/idempotency-keys"+c.query, c.token, nil)
		if status != c.status || code(raw) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, status, raw, c.status, c.code)
		}
	}
	if n := a.number(t, "select count(*) from idempotency_keys"); n != 1 {
		t.Error("a refused request deleted the key")
	}
}

func TestDeleteOldKeys(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	user, _ := a.user(t)
	admin := a.admin(t)
	a.oldKeys(t, user, 2500, 31) // three batches
	a.oldKeys(t, user, 5, 29)
	for _, want := range []float64{2500, 0} { // a second call finds nothing left
		got := a.want(t, 200, "DELETE", "/v1/idempotency-keys?older_than_days=30", admin, nil)
		if got["deleted"] != want || got["more"] != false {
			t.Errorf("got %v, want %v deleted and no more", got, want)
		}
	}
	if n := a.number(t, "select count(*) from idempotency_keys where key like '29 days%'"); n != 5 {
		t.Errorf("%d of the 5 newer keys are left", n)
	}
}

func TestDeleteOldKeysOutOfTime(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	user, _ := a.user(t)
	a.oldKeys(t, user, 2500, 31)
	n, more, err := a.deleteOld(context.Background(), cleanupSQL, 30, 0) // no time at all: one batch, then stop
	if n != 1000 || !more || err != nil {
		t.Errorf("got %d %t %v, want 1000 true", n, more, err)
	}
}

func TestDeleteOldKeysSkipsLocked(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx := context.Background()
	user, _ := a.user(t)
	a.oldKeys(t, user, 3, 31)
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "select 1 from idempotency_keys where key = '31 days ago, 2' for update"); err != nil {
		t.Fatal(err)
	}
	// If this waited for the lock, it would wait until the request's deadline and answer 503.
	if got := a.want(t, 200, "DELETE", "/v1/idempotency-keys?older_than_days=30", a.admin(t), nil); got["deleted"] != 2.0 {
		t.Errorf("got %v, want the 2 keys that aren't locked", got)
	}
}

// ANCHOR: forgotten_key

// Once its key is deleted, a retry is a new payment. So a key must outlive every client that may still retry.
func TestForgottenKeyPaysTwice(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	pay := func() {
		t.Helper()
		if status, raw := p.transfer(p.alice, "k", p.from, p.to, 30); status != 201 {
			t.Fatalf("%d %s", status, raw)
		}
	}
	pay()
	pay()
	if got := p.balance(t, p.to); got != 30 {
		t.Fatalf("Bob has %d, want 30: the key should have stopped the second payment", got)
	}
	if _, err := p.pool.Exec(context.Background(),
		"update idempotency_keys set created_at = now() - interval '31 days' where key = 'k'"); err != nil {
		t.Fatal(err)
	}
	p.want(t, 200, "DELETE", "/v1/idempotency-keys?older_than_days=30", p.admin, nil)
	pay()
	if got := p.balance(t, p.to); got != 60 {
		t.Errorf("Bob has %d, want 60", got)
	}
}

// ANCHOR_END: forgotten_key

func TestCleanupForgetsOldOutboxRows(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	admin := a.admin(t)
	_, token := a.user(t)
	a.deposit(t, admin, a.account(t, token, "INR"), 5)
	a.deposit(t, admin, a.account(t, token, "INR"), 5)
	if _, err := a.pool.Exec(context.Background(), `update outbox set created_at = now() - interval '8 days'
		where entry_id = (select min(entry_id) from outbox)`); err != nil {
		t.Fatal(err)
	}
	a.want(t, 200, "DELETE", "/v1/idempotency-keys?older_than_days=30", admin, nil)
	if n := a.number(t, "select count(*) from outbox where created_at > now() - interval '1 day'"); n != 1 || a.number(t, "select count(*) from outbox") != 1 {
		t.Error("want only the row from 8 days ago gone")
	}
}
