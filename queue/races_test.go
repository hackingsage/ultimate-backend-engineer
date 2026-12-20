package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// This test runs code that is wrong on purpose, one step at a time, so that the bug happens every time.
// The book's chapter on claiming walks through it. The real code is claim.

// ANCHOR: naive
func TestNaiveClaimTakesOneJobTwice(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addJob(t, nil)
	ctx := context.Background()

	look := func(tx pgx.Tx) (id string) {
		if err := tx.QueryRow(ctx, "select id from jobs where state = 'ready' order by run_at limit 1").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	take := func(tx pgx.Tx, id string) {
		if _, err := tx.Exec(ctx, "update jobs set state = 'leased', lease_until = now() + interval '30 seconds' where id = $1", id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	begin := func() pgx.Tx {
		tx, err := a.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}

	one, two := begin(), begin()
	first, second := look(one), look(two) // both see the same ready job
	take(one, first)
	take(two, second)
	if first != second {
		t.Error("this demonstration should give the same job to both workers")
	}
}

// ANCHOR_END: naive
