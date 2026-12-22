package main

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests run code that is wrong on purpose, one step at a time, so that the bug happens every time.
// The book's chapter on transactions walks through the first two, whose real code is postTransfer.
// The third is about the cache. Its real code is tokenCache.over. The fourth is about events. Its real code is sender.sendBatch.

// threeAccounts makes accounts A and B holding 100 each, and C holding nothing.
func threeAccounts(t *testing.T, a *testApp) (ids [3]string) {
	t.Helper()
	_, token := a.user(t)
	admin := a.admin(t)
	for i, amount := range []int64{100, 100, 0} {
		ids[i] = a.account(t, token, "INR")
		if amount > 0 {
			a.deposit(t, admin, ids[i], amount)
		}
	}
	return ids
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// ANCHOR: lost_update
func TestNaiveTransferLosesMoney(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ids := threeAccounts(t, a)
	ctx := context.Background()

	read := func(tx pgx.Tx, id string) (balance int64) {
		if err := tx.QueryRow(ctx, "select balance from accounts where id = $1", id).Scan(&balance); err != nil {
			t.Fatal(err)
		}
		return balance
	}
	write := func(tx pgx.Tx, id string, balance int64) {
		must[pgconn.CommandTag](t)(tx.Exec(ctx, "update accounts set balance = $2 where id = $1", id, balance))
	}

	one := must[pgx.Tx](t)(a.pool.Begin(ctx)) // moves 30 from A to C
	two := must[pgx.Tx](t)(a.pool.Begin(ctx)) // moves 50 from B to C
	fromA, toC1 := read(one, ids[0]), read(one, ids[2])
	fromB, toC2 := read(two, ids[1]), read(two, ids[2]) // also sees 0 in C

	write(one, ids[0], fromA-30)
	write(one, ids[2], toC1+30)
	if err := one.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	write(two, ids[1], fromB-50)
	write(two, ids[2], toC2+50) // overwrites the 30 that arrived in between
	if err := two.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	total := a.balance(t, ids[0]) + a.balance(t, ids[1]) + a.balance(t, ids[2])
	if total != 170 {
		t.Errorf("total is %d; this demonstration should turn 200 into 170", total)
	}
}

// ANCHOR_END: lost_update

// ANCHOR: deadlock
func TestUnorderedLocksDeadlock(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ids := threeAccounts(t, a)
	ctx := context.Background()
	lock := func(tx pgx.Tx, id string) error {
		_, err := tx.Exec(ctx, "select 1 from accounts where id = $1 for update", id)
		return err
	}

	one := must[pgx.Tx](t)(a.pool.Begin(ctx)) // A to B: locks A, then B
	two := must[pgx.Tx](t)(a.pool.Begin(ctx)) // B to A: locks B, then A
	defer one.Rollback(ctx)
	defer two.Rollback(ctx)
	if err := lock(one, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := lock(two, ids[1]); err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() {
		err := lock(one, ids[1]) // waits for two
		one.Rollback(ctx)
		first <- err
	}()
	err2 := lock(two, ids[0]) // waits for one: nobody can move
	two.Rollback(ctx)
	err1 := <-first

	// Postgres notices after a second and sacrifices one of them.
	if (sqlState(err1) == "40P01") == (sqlState(err2) == "40P01") {
		t.Errorf("want exactly one deadlock error, got %v and %v", err1, err2)
	}
}

// ANCHOR_END: deadlock

// ANCHOR: deleting_is_not_enough

// Logging out by deleting the remembered answer. TestMarkerStopsOldAnswers has the same steps, and the right ending.
func TestDeletingIsNotEnough(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	ctx := context.Background()
	_, token := a.user(t)
	hash := hashToken(token)

	at := a.tokens.now()
	old, left, err := a.lookUp(ctx, token) // a slow request reads: this token is fine
	if err != nil {
		t.Fatal(err)
	}

	// Meanwhile, the user logs out.
	must[pgconn.CommandTag](t)(a.pool.Exec(ctx, "delete from sessions where token_hash = $1", hash))
	must[[]any](t)(a.tokens.cache.askNow([]string{"DEL", cacheName(hash)}))

	a.tokens.store(hash, old, at, left) // the slow request goes on. NX doesn't help, because there's nothing there.

	if got := a.status(token); got != 200 {
		t.Errorf("the token got %d; this demonstration should let it in after logging out", got)
	}
}

// ANCHOR_END: deleting_is_not_enough

// ANCHOR: after_last_id

// fourAccounts belong to one user and hold 100 each.
func fourAccounts(t *testing.T, a *testApp) (userID string, ids [4]string) {
	t.Helper()
	userID, token := a.user(t)
	admin := a.admin(t)
	for i := range ids {
		ids[i] = a.account(t, token, "INR")
		a.deposit(t, admin, ids[i], 100)
	}
	return userID, ids
}

// twoTransfers starts moving 10 from the first account to the second, and doesn't commit yet. Then it moves 10 from the third
// to the fourth, and commits that. The second transfer's entries have the higher ids, and become visible first.
func twoTransfers(t *testing.T, a *testApp, userID string, ids [4]string) (first pgx.Tx) {
	t.Helper()
	ctx := context.Background()
	move := func(from, to string) pgx.Tx {
		tx := must[pgx.Tx](t)(a.pool.Begin(ctx))
		must[transfer](t)(postTransfer(ctx, tx, "transfer", from, to, 10, "INR", "", userID))
		return tx
	}
	first = move(ids[0], ids[1])
	t.Cleanup(func() { first.Rollback(ctx) })
	if err := move(ids[2], ids[3]).Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return first
}

// Sending the entries "after the last id I sent". TestOutboxSendsBoth has the same steps, and the right ending.
func TestAfterLastIDLosesEntries(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx := context.Background()
	userID, ids := fourAccounts(t, a)
	start := a.number(t, "select max(id) from entries")
	sent := start // everything so far went out

	readAfter := func() int {
		rows, _ := a.pool.Query(ctx, "select id from entries where id > $1 order by id", sent)
		got := must[[]int64](t)(pgx.CollectRows(rows, pgx.RowTo[int64]))
		if len(got) > 0 {
			sent = got[len(got)-1] // the last id I sent
		}
		return len(got)
	}
	first := twoTransfers(t, a, userID, ids)
	seen := readAfter() // the second transfer's two entries
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	seen += readAfter() // the first transfer's entries have lower ids than the last one sent

	if all := a.number(t, "select count(*) from entries where id > $1", start); seen != 2 || all != 4 {
		t.Errorf("sent %d entries of %d; this demonstration should lose two", seen, all)
	}
}

// ANCHOR_END: after_last_id

// ANCHOR: outbox_sends_both
func TestOutboxSendsBoth(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeBroker(t)
	ctx := context.Background()
	s := newSender(a.pool, f.URL, "secret", slog.New(slog.DiscardHandler))
	userID, ids := fourAccounts(t, a)
	must[int](t)(s.sendBatch(ctx)) // everything so far went out
	before := len(f.got())

	first := twoTransfers(t, a, userID, ids)
	must[int](t)(s.sendBatch(ctx)) // the second transfer's entries
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	must[int](t)(s.sendBatch(ctx)) // the first transfer's entries are still in the outbox

	if got := len(f.got()) - before; got != 4 {
		t.Errorf("sent %d entries; want all 4", got)
	}
}

// ANCHOR_END: outbox_sends_both
