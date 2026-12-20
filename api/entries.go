package main

import (
	"encoding/base64"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type entry struct {
	ID           int64     `json:"id"`
	TransferID   string    `json:"transfer_id"`
	Amount       int64     `json:"amount"` // negative: money went out
	BalanceAfter int64     `json:"balance_after"`
	CreatedAt    time.Time `json:"created_at"`
}

// ANCHOR: entries
const entriesSQL = `select id, transfer_id, amount, balance_after, created_at from entries
	where account_id = $1 and id < $2 order by id desc limit $3`

func (a *App) listEntries(w http.ResponseWriter, r *http.Request, p principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	limit, before, err := pageParams(r)
	if err != nil {
		return err
	}
	if err := a.ownsAccount(r, id, p); err != nil {
		return err
	}
	// Ask for one more than we'll show: if it exists, there is a next page.
	rows, _ := a.pool.Query(r.Context(), entriesSQL, id, before, limit+1) // CollectRows returns Query's error
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
	if err != nil {
		return err
	}
	page := map[string]any{"entries": entries}
	if len(entries) > limit {
		page["entries"] = entries[:limit]
		page["next_cursor"] = encodeCursor(entries[limit-1].ID)
	}
	return writeJSON(w, http.StatusOK, page)
}

// ANCHOR_END: entries

// ANCHOR: cursor
// A cursor is the id of the last entry already seen. It is encoded so that clients treat it as a
// bookmark, not as a number to do arithmetic with. It needs no signature: it grants no access.
func encodeCursor(id int64) string {
	return base64.RawURLEncoding.EncodeToString(strconv.AppendInt(nil, id, 10))
}

func pageParams(r *http.Request) (limit int, before int64, err error) {
	limit, before = 50, math.MaxInt64
	q := r.URL.Query()
	if s := q.Get("limit"); s != "" {
		if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
			return 0, 0, fail(http.StatusBadRequest, "invalid_limit", "limit must be 1 to 100")
		}
	}
	if s := q.Get("cursor"); s != "" {
		raw, err1 := base64.RawURLEncoding.DecodeString(s)
		id, err2 := strconv.ParseInt(string(raw), 10, 64)
		if err1 != nil || err2 != nil || id < 1 {
			return 0, 0, fail(http.StatusBadRequest, "invalid_cursor", "use next_cursor from the previous page, unchanged")
		}
		before = id
	}
	return limit, before, nil
}

// ANCHOR_END: cursor

func (a *App) ownsAccount(r *http.Request, id string, p principal) error {
	var owns bool
	if err := a.pool.QueryRow(r.Context(), "select exists (select 1 from accounts where id = $1 and user_id = $2)",
		id, p.UserID).Scan(&owns); err != nil {
		return err
	}
	if !owns {
		return errNotFound
	}
	return nil
}
