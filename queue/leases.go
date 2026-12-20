package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: claim
// picked is a "with" query and not a subquery inside the update. Postgres could run a subquery again for each
// row, and lease more jobs than the limit. This one runs exactly once.
const claimSQL = `with picked as materialized (
		select id from jobs where queue = $1 and state = 'ready' and run_at <= now()
			and (first_attempt_at is null or first_attempt_at > now() - make_interval(days => $5))
		order by run_at, id limit $2 for update skip locked)
	update jobs j set state = 'leased', attempts = j.attempts + 1, worker = $3,
		lease_token = gen_random_uuid(), lease_until = now() + make_interval(secs => $4),
		first_attempt_at = coalesce(j.first_attempt_at, now())
	from picked where j.id = picked.id
	returning j.lease_token, j.id, j.kind, j.payload, j.attempts`

// claim leases up to max jobs to a worker.
func (a *App) claim(ctx context.Context, queue, worker string, max int) ([]lease, error) {
	rows, _ := a.pool.Query(ctx, claimSQL, queue, max, worker, a.cfg.lease.Seconds(), retireDays) // CollectRows returns Query's error
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (lease, error) {
		l := lease{LeaseSeconds: int(a.cfg.lease.Seconds())}
		return l, row.Scan(&l.Token, &l.Job.ID, &l.Job.Kind, &l.Job.Payload, &l.Job.Attempt)
	})
}

// ANCHOR_END: claim

var errLost = fail(http.StatusConflict, "lease_lost", "this attempt is over; stop working on the job")

// leaseToken returns {token} from the path.
func leaseToken(r *http.Request) (string, error) {
	token := r.PathValue("token")
	if !uuidPattern.MatchString(token) {
		return "", errLost
	}
	return token, nil
}

// ANCHOR: finish
// The three reports all look for the token, not for the job. A worker that was away too long holds an old
// token, finds nothing, and can't disturb whoever has the job now.

func (a *App) renewLease(w http.ResponseWriter, r *http.Request) error {
	token, err := leaseToken(r)
	if err != nil {
		return err
	}
	tag, err := a.pool.Exec(r.Context(), `update jobs set lease_until = now() + make_interval(secs => $2)
		where lease_token = $1 and state = 'leased'`, token, a.cfg.lease.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errLost
	}
	return writeJSON(w, http.StatusOK, map[string]int{"lease_seconds": int(a.cfg.lease.Seconds())})
}

func (a *App) completeLease(w http.ResponseWriter, r *http.Request) error {
	token, err := leaseToken(r)
	if err != nil {
		return err
	}
	tag, err := a.pool.Exec(r.Context(), `update jobs set state = 'done', finished_at = coalesce(finished_at, now()), lease_until = null
		where lease_token = $1 and state in ('leased', 'done')`, token) // done: our first answer got lost, say it again
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errLost
	}
	return writeJSON(w, http.StatusOK, struct{}{})
}

func (a *App) failLease(w http.ResponseWriter, r *http.Request) error {
	token, err := leaseToken(r)
	if err != nil {
		return err
	}
	var req struct {
		Error   string `json:"error"`
		ForGood bool   `json:"for_good"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if text := []rune(req.Error); len(text) > 1000 {
		req.Error = string(text[:1000])
	}
	err = pgx.BeginFunc(r.Context(), a.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(r.Context(), `select id, attempts, max_attempts from jobs
			where lease_token = $1 and state = 'leased' for update`, token)
		j, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[attempt])
		if errors.Is(err, pgx.ErrNoRows) {
			return errLost
		} else if err != nil {
			return err
		}
		return failed(r.Context(), tx, []attempt{j}, req.Error, req.ForGood)
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, struct{}{})
}

// ANCHOR_END: finish
