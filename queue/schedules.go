package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

type schedule struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Cron        string          `json:"cron"` // five fields, in UTC
	Queue       string          `json:"queue"`
	Kind        string          `json:"kind"`
	Payload     json.RawMessage `json:"payload"`
	MaxAttempts int             `json:"max_attempts"`
	NextAt      time.Time       `json:"next_at"`
}

const scheduleColumns = "id, name, cron, queue, kind, payload, max_attempts, next_at"

func (a *App) createSchedule(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name        string          `json:"name"`
		Cron        string          `json:"cron"`
		Queue       string          `json:"queue"`
		Kind        string          `json:"kind"`
		Payload     json.RawMessage `json:"payload"`
		MaxAttempts *int            `json:"max_attempts"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	same := addRequest{Queue: req.Queue, Kind: req.Kind, Payload: req.Payload, MaxAttempts: req.MaxAttempts}
	if err := same.validate(); err != nil { // the jobs it makes must be valid ones
		return err
	}
	if !goodName.MatchString(req.Name) {
		return fail(http.StatusUnprocessableEntity, "invalid_name", "name must be 1 to 64 of a-z, 0-9, dot, dash and underscore")
	}
	c, err := parseCron(req.Cron)
	if err != nil {
		return fail(http.StatusUnprocessableEntity, "invalid_cron", err.Error())
	}
	var now time.Time
	if err := a.pool.QueryRow(r.Context(), "select now()").Scan(&now); err != nil {
		return err
	}
	next, ok := c.next(now)
	if !ok {
		return fail(http.StatusUnprocessableEntity, "invalid_cron", "there is no such time in the next 5 years")
	}
	rows, _ := a.pool.Query(r.Context(), `insert into schedules (name, cron, queue, kind, payload, max_attempts, next_at)
		values ($1, $2, $3, $4, $5, $6, $7) returning `+scheduleColumns,
		req.Name, req.Cron, req.Queue, req.Kind, req.Payload, *same.MaxAttempts, next)
	s, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[schedule])
	if sqlState(err) == "23505" {
		return fail(http.StatusConflict, "name_taken", "there is already a schedule with this name")
	} else if err != nil {
		return badPayload(err)
	}
	return writeJSON(w, http.StatusCreated, s)
}

func (a *App) listSchedules(w http.ResponseWriter, r *http.Request) error {
	rows, _ := a.pool.Query(r.Context(), "select "+scheduleColumns+" from schedules order by name")
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[schedule])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"schedules": all})
}

func (a *App) deleteSchedule(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	tag, err := a.pool.Exec(r.Context(), "delete from schedules where id = $1", id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ANCHOR: run_schedules
// runSchedules adds the jobs whose time has come. The job and the schedule's next time are saved together,
// so a crash can't lose a job or make it twice.
func (a *App) runSchedules(ctx context.Context) error {
	return pgx.BeginFunc(ctx, a.pool, func(tx pgx.Tx) error {
		var now time.Time
		if err := tx.QueryRow(ctx, "select now()").Scan(&now); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, "select "+scheduleColumns+` from schedules where next_at <= now()
			order by next_at limit $1 for update skip locked`, upkeepBatch)
		due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[schedule])
		if err != nil {
			return err
		}
		for _, s := range due {
			c, err := parseCron(s.Cron)
			if err != nil {
				return err // it was checked when it was saved
			}
			// After an outage, several times may have passed. Run the latest one only.
			at := s.NextAt
			next, ok := c.next(at)
			for ok && !next.After(now) {
				at = next
				next, ok = c.next(at)
			}
			if !ok {
				next = now.AddDate(100, 0, 0) // a rare date has come for the last time in years
			}
			if _, err := tx.Exec(ctx, `insert into jobs (queue, kind, payload, max_attempts, schedule_id, scheduled_for)
				values ($1, $2, $3, $4, $5, $6) on conflict do nothing`, s.Queue, s.Kind, s.Payload, s.MaxAttempts, s.ID, at); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "update schedules set next_at = $2 where id = $1", s.ID, next); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "select pg_notify($1, $2)", wakeChannel, s.Queue); err != nil {
				return err
			}
		}
		return nil
	})
}

// ANCHOR_END: run_schedules
