package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

const upkeepBatch = 1000

// ANCHOR: expire
// expireLeases takes back the jobs of workers that went silent. It counts as a failed attempt: otherwise a
// job that crashes its worker would go around forever, taking one worker after another with it.
func (a *App) expireLeases(ctx context.Context) (n int, err error) {
	err = pgx.BeginFunc(ctx, a.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `select id, attempts, max_attempts from jobs
			where state = 'leased' and lease_until <= now() order by lease_until limit $1 for update skip locked`, upkeepBatch)
		silent, err := pgx.CollectRows(rows, pgx.RowToStructByPos[attempt])
		if err != nil || len(silent) == 0 {
			return err
		}
		n = len(silent)
		return failed(ctx, tx, silent, "the worker went silent and its lease ran out", false)
	})
	return n, err
}

// ANCHOR_END: expire

// ANCHOR: delete_old

// ctid is where a row is stored. Our lock keeps the row there, and with it Postgres goes straight to the
// batch. With "id in (...)" instead, it read the whole table for every batch.
const deleteOldSQL = `delete from jobs where ctid = any(array(select ctid from jobs
	where finished_at < now() - interval '7 days' and (state <> 'dead' or finished_at < now() - interval '30 days')
	limit $1 for update skip locked))`

// deleteOld removes finished jobs: done and cancelled ones after a week, dead ones after a month.
func (a *App) deleteOld(ctx context.Context) (n int64, err error) {
	for {
		tag, err := a.pool.Exec(ctx, deleteOldSQL, upkeepBatch)
		n += tag.RowsAffected()
		if err != nil || tag.RowsAffected() < upkeepBatch {
			return n, err
		}
	}
}

// ANCHOR_END: delete_old

// ANCHOR: upkeep
// every runs task now and then again after each pause, until ctx ends. An error is logged and the next
// round tries again: the database may be back by then. Every copy of the service runs these loops, which
// is safe because each task locks the rows it works on.
func (a *App) every(ctx context.Context, pause time.Duration, name string, task func(context.Context) error) {
	for {
		limited, cancel := context.WithTimeout(ctx, time.Minute)
		if err := task(limited); err != nil && ctx.Err() == nil {
			a.log.Error("upkeep failed", "task", name, "error", err.Error())
		}
		cancel()
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
	}
}

// ANCHOR_END: upkeep
