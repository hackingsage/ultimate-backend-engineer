package main

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// ANCHOR: cleanup
const cleanupBatch = 1000

// Each batch is its own short transaction. A retry that needs one of these keys meanwhile waits for one batch, not for all.
// skip locked: if another cleanup is deleting a key already, leave it to that one.
// ctid is where a row is stored. Our lock keeps the row there, and with it Postgres goes straight to the 1,000 rows;
// joining on the primary key instead can make it read the whole table for every batch.
const cleanupSQL = `delete from idempotency_keys where ctid = any(array(
	select ctid from idempotency_keys where created_at < now() - make_interval(days => $1)
	order by created_at limit $2 for update skip locked))`

// The outbox's rows wait 7 days for a broker, then go the same way. `api events resend` can bring them back.
const outboxDays = 7
const outboxCleanupSQL = `delete from outbox where ctid = any(array(
	select ctid from outbox where created_at < now() - make_interval(days => $1)
	order by created_at limit $2 for update skip locked))`

func (a *App) cleanIdempotencyKeys(w http.ResponseWriter, r *http.Request, _ principal) error {
	// 30 days, because a forgotten key means that a late retry pays twice.
	days, err := strconv.Atoi(r.URL.Query().Get("older_than_days"))
	if err != nil || days < 30 || days > 3650 {
		return fail(http.StatusUnprocessableEntity, "invalid_age", "older_than_days must be a whole number from 30 to 3650")
	}
	// Well under the request's own deadline, so that the caller always hears how far we got.
	deleted, more, err := a.deleteOld(r.Context(), cleanupSQL, days, 5*time.Second)
	if err == nil && !more { // the outbox's turn comes when the keys are done
		_, more, err = a.deleteOld(r.Context(), outboxCleanupSQL, outboxDays, time.Second)
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "more": more})
}

// deleteOld runs sql until nothing is left or the time is up. more means that there may be more to delete.
func (a *App) deleteOld(ctx context.Context, sql string, days int, limit time.Duration) (deleted int64, more bool, err error) {
	for start := time.Now(); ; {
		tag, err := a.pool.Exec(ctx, sql, days, cleanupBatch)
		if err != nil {
			return deleted, false, err
		}
		deleted += tag.RowsAffected()
		if tag.RowsAffected() < cleanupBatch {
			return deleted, false, nil
		}
		if time.Since(start) >= limit {
			return deleted, true, nil
		}
	}
}

// ANCHOR_END: cleanup
