package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ANCHOR: migrate

//go:embed migrations/*.sql
var migrationFiles embed.FS

const migrateLock = 7_201_001 // any number works, as long as every copy of this program uses the same one

// migrate applies the files that haven't run yet, in name order. It is all or nothing.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql") // already sorted by name
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// A second copy waits here until the first commits, then finds nothing left to do.
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock($1)", migrateLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `create table if not exists schema_migrations (
			name text primary key, applied_at timestamptz not null default now())`); err != nil {
			return err
		}
		for _, name := range files {
			tag, err := tx.Exec(ctx, "insert into schema_migrations (name) values ($1) on conflict do nothing", name)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue // applied earlier
			}
			sql, err := migrationFiles.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
}

// ANCHOR_END: migrate
