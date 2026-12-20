package main

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

var currencies = []string{"INR", "USD", "EUR"} // the accounts table lists them too

var errCurrency = fail(http.StatusUnprocessableEntity, "invalid_currency", "currency must be one of "+strings.Join(currencies, ", "))

func validCurrency(c string) bool { return slices.Contains(currencies, c) }

type account struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Currency  string    `json:"currency"`
	Balance   int64     `json:"balance"` // in the smallest unit: paise, cents
	CreatedAt time.Time `json:"created_at"`
}

// ANCHOR: path_id
// The same answer for "doesn't exist", "isn't yours" and "isn't even an id", so ids can't be probed.
var errNotFound = fail(http.StatusNotFound, "not_found", "nothing here, or it isn't yours")

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// pathID returns {id} from the path. Postgres would answer a malformed one with an error, and we with a 500.
func pathID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		return "", errNotFound
	}
	return id, nil
}

// ANCHOR_END: path_id

func checkName(name string) error {
	if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 100 {
		return fail(http.StatusUnprocessableEntity, "invalid_name", "name must be 1 to 100 characters")
	}
	return nil
}

// ANCHOR: accounts
func (a *App) createAccount(w http.ResponseWriter, r *http.Request, p principal) error {
	var req struct{ Name, Currency string }
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if err := checkName(req.Name); err != nil {
		return err
	}
	if !validCurrency(req.Currency) {
		return errCurrency
	}
	acc := account{Name: req.Name, Currency: req.Currency}
	err := a.pool.QueryRow(r.Context(), "insert into accounts (user_id, name, currency) values ($1, $2, $3) returning id, created_at",
		p.UserID, req.Name, req.Currency).Scan(&acc.ID, &acc.CreatedAt)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, acc)
}

// shortcut: lists every account on one page, add a cursor like the one in entries.go if users open hundreds
func (a *App) listAccounts(w http.ResponseWriter, r *http.Request, p principal) error {
	rows, _ := a.pool.Query(r.Context(), `select id, name, currency, balance, created_at from accounts
		where user_id = $1 order by id`, p.UserID) // CollectRows returns Query's error
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByName[account])
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

func (a *App) getAccount(w http.ResponseWriter, r *http.Request, p principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	rows, _ := a.pool.Query(r.Context(), `select id, name, currency, balance, created_at from accounts
		where id = $1 and user_id = $2`, id, p.UserID)
	acc, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[account])
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, acc)
}

// ANCHOR_END: accounts
