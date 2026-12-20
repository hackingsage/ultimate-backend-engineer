package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"

	"github.com/jackc/pgx/v5"
)

var goodKey = regexp.MustCompile(`^[ -~]{1,255}$`) // printable ASCII

// ANCHOR: idempotent
// idempotent runs fn once per Idempotency-Key, however often the request is sent. The key, the money and
// the saved response are committed together, so after a crash either all three exist or none do.
// Keys are deleted through DELETE /v1/idempotency-keys, after at least 30 days. From then on, the same request runs again.
func (a *App) idempotent(w http.ResponseWriter, r *http.Request, p principal, body []byte,
	fn func(tx pgx.Tx) (any, error)) error {

	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return fail(http.StatusBadRequest, "idempotency_key_required", "send an Idempotency-Key header, and the same one when you retry")
	}
	if !goodKey.MatchString(key) {
		return fail(http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key must be 1 to 255 printable ASCII characters")
	}
	hash := sha256.Sum256(fmt.Appendf(nil, "%s %s\n%s", r.Method, r.URL.Path, body))

	var status int
	var response []byte
	err := pgx.BeginFunc(r.Context(), a.pool, func(tx pgx.Tx) error {
		// If the same key is being used right now, this insert waits until that transaction ends.
		tag, err := tx.Exec(r.Context(), `insert into idempotency_keys (user_id, key, request_hash) values ($1, $2, $3)
			on conflict do nothing`, p.UserID, key, hash[:])
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // done before: answer as we did then
			var saved []byte
			if err := tx.QueryRow(r.Context(), "select request_hash, status, response from idempotency_keys where user_id = $1 and key = $2",
				p.UserID, key).Scan(&saved, &status, &response); err != nil {
				return err
			}
			if !bytes.Equal(saved, hash[:]) {
				return fail(http.StatusUnprocessableEntity, "idempotency_key_reused", "this key was already used for a different request")
			}
			return nil
		}

		result, err := fn(tx)
		if err != nil {
			return err // rolls back the key too, so the client may try again with it
		}
		status = http.StatusCreated
		if response, err = json.Marshal(result); err != nil {
			return err
		}
		_, err = tx.Exec(r.Context(), "update idempotency_keys set status = $3, response = $4 where user_id = $1 and key = $2",
			p.UserID, key, status, response)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, status, json.RawMessage(response)) // only after the commit
}

// ANCHOR_END: idempotent
