package main

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func sqlState(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

func TestMigrateTwice(t *testing.T) {
	t.Parallel()
	pool := testPool(t)
	if err := migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	files, _ := fs.Glob(migrationFiles, "migrations/*.sql")
	var n int
	if err := pool.QueryRow(context.Background(), "select count(*) from schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(files) || n == 0 {
		t.Fatalf("%d rows for %d files", n, len(files))
	}
}

func TestMigrateConcurrently(t *testing.T) {
	t.Parallel()
	pool := openPool(t, testSchema(t))
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := migrate(context.Background(), pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

// rows inserts a user with two accounts holding one posted transfer, using SQL only.
const rows = `
with u as (insert into users (email, password_hash) values ('a@x.com', 'x') returning id),
     a as (insert into accounts (user_id, name, currency, balance) select id, 'a', 'INR', 0 from u returning id),
     b as (insert into accounts (user_id, name, currency, balance) select id, 'b', 'INR', 5 from u returning id),
     t as (insert into transfers (kind, from_account, to_account, amount, created_by)
           select 'transfer', a.id, b.id, 5, u.id from a, b, u returning id)
insert into entries (transfer_id, account_id, amount, balance_after)
select t.id, a.id, -5, 0 from t, a union all select t.id, b.id, 5, 5 from t, b`

func TestUserBalanceCannotGoNegative(t *testing.T) {
	t.Parallel()
	ctx, pool := context.Background(), testPool(t)
	if _, err := pool.Exec(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "insert into accounts (name, currency) values ('system', 'INR')"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "update accounts set balance = -1 where user_id is not null"); sqlState(err) != "23514" {
		t.Errorf("user account: got %v, want a check violation", err)
	}
	if _, err := pool.Exec(ctx, "update accounts set balance = -1 where user_id is null"); err != nil {
		t.Errorf("system account: %v", err)
	}
}

func TestEntriesAreImmutable(t *testing.T) {
	t.Parallel()
	ctx, pool := context.Background(), testPool(t)
	if _, err := pool.Exec(ctx, rows); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"update entries set amount = 1", "delete from entries", "truncate entries",
		"update transfers set amount = 1", "delete from transfers", "truncate transfers cascade",
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: worked, want an error", sql)
		}
	}
}
