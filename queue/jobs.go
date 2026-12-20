package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	goodName    = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	errNotFound = fail(http.StatusNotFound, "not_found", "there is nothing with this id")
)

const jobColumns = `id, queue, kind, payload, state, run_at, attempts, max_attempts, unique_key, worker, last_error,
	created_at, first_attempt_at, finished_at`

type addRequest struct {
	Queue       string          `json:"queue"`
	Kind        string          `json:"kind"`
	Payload     json.RawMessage `json:"payload"`
	RunAt       *time.Time      `json:"run_at"` // missing: now
	MaxAttempts *int            `json:"max_attempts"`
	UniqueKey   *string         `json:"unique_key"`
}

func (r *addRequest) validate() error {
	if r.MaxAttempts == nil {
		ten := 10
		r.MaxAttempts = &ten
	}
	switch {
	case !goodName.MatchString(r.Queue) || !goodName.MatchString(r.Kind):
		return fail(http.StatusUnprocessableEntity, "invalid_name", "queue and kind must be 1 to 64 of a-z, 0-9, dot, dash and underscore")
	case len(r.Payload) == 0:
		return fail(http.StatusUnprocessableEntity, "payload_required", "send a payload, even if it's null")
	case *r.MaxAttempts < 1 || *r.MaxAttempts > 25:
		return fail(http.StatusUnprocessableEntity, "invalid_max_attempts", "max_attempts must be 1 to 25")
	case r.UniqueKey != nil && (len(*r.UniqueKey) < 1 || len(*r.UniqueKey) > 255):
		return fail(http.StatusUnprocessableEntity, "invalid_unique_key", "unique_key must be 1 to 255 bytes")
	case r.RunAt != nil && (r.RunAt.UTC().Year() < 2000 || r.RunAt.UTC().Year() > 2200):
		return fail(http.StatusUnprocessableEntity, "invalid_run_at", "run_at must be between the years 2000 and 2200")
	}
	return nil
}

// hash is a fingerprint of everything that makes this job what it is, apart from its key.
func (r *addRequest) hash() []byte {
	var payload bytes.Buffer
	json.Compact(&payload, r.Payload) // it was decoded from valid JSON
	when := "now"
	if r.RunAt != nil {
		when = r.RunAt.UTC().String() // the same moment can be written in many ways
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d %s %s", r.Kind, *r.MaxAttempts, when, &payload))
	return sum[:]
}

// ANCHOR: add
func (a *App) createJob(w http.ResponseWriter, r *http.Request) error {
	var req addRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if err := req.validate(); err != nil {
		return err
	}
	var j job
	status := http.StatusCreated
	err := pgx.BeginFunc(r.Context(), a.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(r.Context(), `insert into jobs (queue, kind, payload, run_at, max_attempts, unique_key, request_hash)
			values ($1, $2, $3, coalesce($4, now()), $5, $6, $7) on conflict (queue, unique_key) do nothing returning `+jobColumns,
			req.Queue, req.Kind, req.Payload, req.RunAt, *req.MaxAttempts, req.UniqueKey, req.hash())
		var err error
		j, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[job])
		if errors.Is(err, pgx.ErrNoRows) { // somebody added it before
			status = http.StatusOK
			j, err = sameJob(r.Context(), tx, req)
			return err
		} else if err != nil {
			return badPayload(err)
		}
		// Delivered when we commit, and not at all if we don't.
		_, err = tx.Exec(r.Context(), "select pg_notify($1, $2)", wakeChannel, j.Queue)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, status, j)
}

// ANCHOR_END: add

// badPayload turns Postgres's "this value is out of range" into the client's error. JSON allows numbers that jsonb can't hold.
func badPayload(err error) error {
	if sqlState(err) == "22003" {
		return fail(http.StatusUnprocessableEntity, "invalid_payload", "the payload has a number that is too large")
	}
	return err
}

// sameJob returns the job that already has this unique key, if it really is the same one.
func sameJob(ctx context.Context, tx pgx.Tx, req addRequest) (job, error) {
	rows, _ := tx.Query(ctx, "select "+jobColumns+" from jobs where queue = $1 and unique_key = $2 and request_hash = $3",
		req.Queue, req.UniqueKey, req.hash())
	j, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[job])
	if errors.Is(err, pgx.ErrNoRows) {
		err = fail(http.StatusUnprocessableEntity, "unique_key_reused", "this queue already has a different job with this unique_key")
	}
	return j, err
}

func pathID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		return "", errNotFound
	}
	return id, nil
}

func (a *App) getJob(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	rows, _ := a.pool.Query(r.Context(), "select "+jobColumns+" from jobs where id = $1", id)
	j, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[job])
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, j)
}

var states = []string{"", "ready", "leased", "done", "dead", "cancelled"}

// listJobs shows jobs newest first. An empty filter matches everything.
// shortcut: no index for listing one queue or state, add one when somebody lists millions of jobs often
func (a *App) listJobs(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	limit := 50
	if s := q.Get("limit"); s != "" {
		var err error
		if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
			return fail(http.StatusBadRequest, "invalid_limit", "limit must be 1 to 100")
		}
	}
	if !slices.Contains(states, q.Get("state")) {
		return fail(http.StatusBadRequest, "invalid_state", "state must be ready, leased, done, dead or cancelled")
	}
	before := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	if s := q.Get("cursor"); s != "" {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if before = string(raw); err != nil || !uuidPattern.MatchString(before) {
			return fail(http.StatusBadRequest, "invalid_cursor", "use next_cursor from the previous page, unchanged")
		}
	}
	rows, _ := a.pool.Query(r.Context(), "select "+jobColumns+` from jobs
		where id < $1 and ($2 = '' or queue = $2) and ($3 = '' or state = $3) order by id desc limit $4`,
		before, q.Get("queue"), q.Get("state"), limit+1)
	jobs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[job])
	if err != nil {
		return err
	}
	page := map[string]any{"jobs": jobs}
	if len(jobs) > limit {
		page["jobs"] = jobs[:limit]
		page["next_cursor"] = base64.RawURLEncoding.EncodeToString([]byte(jobs[limit-1].ID))
	}
	return writeJSON(w, http.StatusOK, page)
}

// ANCHOR: cancel

// cancelJob stops a job that nobody has tried yet. After an attempt, even a failed one, the work may have been done:
// perhaps only the answer got lost. "Cancelled" would then be a lie.
func (a *App) cancelJob(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	tag, err := a.pool.Exec(r.Context(), "update jobs set state = 'cancelled', finished_at = now() where id = $1 and state = 'ready' and first_attempt_at is null", id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return a.whyNot(r.Context(), id, "already_tried", "only a job that nobody has tried yet can be cancelled")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ANCHOR_END: cancel

// ANCHOR: rerun
// rerunDays must stay well below the 30 days for which the ledger remembers idempotency keys. A job that
// runs after its key is forgotten pays a second time.
const rerunDays = 14

func (a *App) rerunJob(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var j job
	err = pgx.BeginFunc(r.Context(), a.pool, func(tx pgx.Tx) error {
		var old bool
		err := tx.QueryRow(r.Context(), `select first_attempt_at < now() - make_interval(days => $2) from jobs
			where id = $1 and state = 'dead' for update`, id, rerunDays).Scan(&old)
		if errors.Is(err, pgx.ErrNoRows) {
			return a.whyNot(r.Context(), id, "not_dead", "only a dead job can be run again")
		} else if err != nil {
			return err
		}
		if old {
			return fail(http.StatusConflict, "too_old", fmt.Sprintf("its first attempt was more than %d days ago; the work may have been done, so check that before adding a new job", rerunDays))
		}
		rows, _ := tx.Query(r.Context(), `update jobs set state = 'ready', attempts = 0, run_at = now(), finished_at = null
			where id = $1 returning `+jobColumns, id)
		if j, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[job]); err != nil {
			return err
		}
		_, err = tx.Exec(r.Context(), "select pg_notify($1, $2)", wakeChannel, j.Queue)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, j)
}

// ANCHOR_END: rerun

// whyNot explains an update that found nothing: no such job, or one in the wrong state.
func (a *App) whyNot(ctx context.Context, id, errCode, detail string) error {
	var exists bool
	if err := a.pool.QueryRow(ctx, "select exists (select 1 from jobs where id = $1)", id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errNotFound
	}
	return fail(http.StatusConflict, errCode, detail)
}
