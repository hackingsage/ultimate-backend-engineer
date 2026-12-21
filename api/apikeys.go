package main

import (
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: apikeys
type apiKey struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Scope     string    `json:"scope"`
	CreatedAt time.Time `json:"created_at"`
	Key       string    `json:"key,omitempty" db:"-"` // only in the response that creates it
}

func (a *App) createAPIKey(w http.ResponseWriter, r *http.Request, p principal) error {
	var req struct{ Name, Scope string }
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if err := checkName(req.Name); err != nil {
		return err
	}
	if req.Scope != "read" && req.Scope != "write" {
		return fail(http.StatusUnprocessableEntity, "invalid_scope", "scope must be read or write")
	}
	key, hash := newToken("key_")
	k := apiKey{Name: req.Name, Scope: req.Scope, Key: key}
	err := a.pool.QueryRow(r.Context(), `insert into api_keys (user_id, name, token_hash, scope) values ($1, $2, $3, $4)
		returning id, created_at`, p.UserID, req.Name, hash, req.Scope).Scan(&k.ID, &k.CreatedAt)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, k)
}

// shortcut: lists every key on one page, add a cursor like the one in entries.go if users keep hundreds
func (a *App) listAPIKeys(w http.ResponseWriter, r *http.Request, p principal) error {
	rows, _ := a.pool.Query(r.Context(), `select id, name, scope, created_at from api_keys
		where user_id = $1 and revoked_at is null order by id`, p.UserID) // CollectRows returns Query's error
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByName[apiKey])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"api_keys": keys})
}

func (a *App) revokeAPIKey(w http.ResponseWriter, r *http.Request, p principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var hash []byte
	err = a.pool.QueryRow(r.Context(), `update api_keys set revoked_at = now() where id = $1 and user_id = $2 and revoked_at is null
		returning token_hash`, id, p.UserID).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	if a.tokens != nil {
		a.tokens.over(hash)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ANCHOR_END: apikeys
