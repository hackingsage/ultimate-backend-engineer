package main

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: backoff
// backoff says how long to wait after a failed attempt: anything from nothing to a limit that doubles each
// time. random is between 0 and 1. Without it, jobs that failed together would come back together.
func backoff(attempt int, random float64) time.Duration {
	limit := min(time.Hour, time.Second<<attempt) // 2 s, 4 s, 8 s, ...
	return time.Duration(random * float64(limit))
}

// ANCHOR_END: backoff

// attempt is one that has just failed.
type attempt struct {
	ID          string
	Attempts    int
	MaxAttempts int
}

// ANCHOR: failed
// failed sends jobs back to wait for their next attempt, or to the dead if there is none.
// Their rows must be locked by tx.
func failed(ctx context.Context, tx pgx.Tx, jobs []attempt, why string, forGood bool) error {
	ids, waits, dead := make([]string, len(jobs)), make([]float64, len(jobs)), make([]bool, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
		waits[i] = backoff(j.Attempts, rand.Float64()).Seconds()
		dead[i] = forGood || j.Attempts >= j.MaxAttempts
	}
	_, err := tx.Exec(ctx, `update jobs j set
			state       = case when f.dead then 'dead' else 'ready' end,
			run_at      = case when f.dead then j.run_at else now() + make_interval(secs => f.wait) end,
			finished_at = case when f.dead then now() end,
			last_error  = $4, lease_token = null, lease_until = null
		from unnest($1::uuid[], $2::float8[], $3::bool[]) f(id, wait, dead) where j.id = f.id`, ids, waits, dead, why)
	return err
}

// ANCHOR_END: failed
