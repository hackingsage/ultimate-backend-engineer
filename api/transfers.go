package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: types
type transferRequest struct {
	From     string `json:"from_account"`
	To       string `json:"to_account"`
	Amount   int64  `json:"amount"` // in the smallest unit: paise, cents
	Currency string `json:"currency"`
	Memo     string `json:"memo"`
}

type depositRequest struct {
	To       string `json:"to_account"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	Memo     string `json:"memo"`
}

type transfer struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	From      string    `json:"from_account"`
	To        string    `json:"to_account"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
	Memo      string    `json:"memo"`
	CreatedAt time.Time `json:"created_at"`
}

// ANCHOR_END: types

const maxAmount = 1_000_000_000_000

// ANCHOR: post_transfer
// postTransfer moves money. Every movement in the ledger goes through here.
// createdBy must own the source account, unless kind is "deposit".
func postTransfer(ctx context.Context, tx pgx.Tx, kind, from, to string, amount int64, currency, memo, createdBy string) (transfer, error) {
	none := transfer{}
	from, to = strings.ToLower(from), strings.ToLower(to)
	switch {
	case amount < 1 || amount > maxAmount:
		return none, fail(http.StatusUnprocessableEntity, "invalid_amount", "amount must be a whole number from 1 to 1000000000000")
	case utf8.RuneCountInString(memo) > 200:
		return none, fail(http.StatusUnprocessableEntity, "invalid_memo", "memo can be at most 200 characters")
	case !uuidPattern.MatchString(from):
		return none, noAccount("from_account")
	case !uuidPattern.MatchString(to):
		return none, noAccount("to_account")
	case from == to:
		return none, fail(http.StatusUnprocessableEntity, "same_account", "from_account and to_account must differ")
	}

	// Lock both rows, always in id order. Nobody else can change them until we finish, and two
	// transfers in opposite directions can't each hold the row the other one needs.
	type side struct {
		ID       string
		Owner    *string // nil: a system account
		Currency string
		Balance  int64
	}
	rows, _ := tx.Query(ctx, `select id, user_id, currency, balance from accounts
		where id = any($1::uuid[]) order by id for update`, []string{from, to}) // CollectRows returns Query's error
	locked, err := pgx.CollectRows(rows, pgx.RowToStructByPos[side])
	if err != nil {
		return none, err
	}
	var source, target *side
	for i := range locked {
		if locked[i].ID == from {
			source = &locked[i]
		} else {
			target = &locked[i]
		}
	}

	deposit := kind == "deposit"
	switch {
	case source == nil || !deposit && (source.Owner == nil || *source.Owner != createdBy):
		return none, noAccount("from_account")
	case target == nil || target.Owner == nil:
		return none, noAccount("to_account")
	case source.Currency != currency || target.Currency != currency:
		return none, fail(http.StatusUnprocessableEntity, "currency_mismatch", "both accounts and the request must use the same currency")
	case !deposit && source.Balance < amount:
		return none, fail(http.StatusUnprocessableEntity, "insufficient_funds", "from_account doesn't hold enough")
	case target.Balance > math.MaxInt64-amount || source.Balance < math.MinInt64+amount:
		return none, fail(http.StatusUnprocessableEntity, "balance_limit", "the balance would be too large to store")
	}

	t := transfer{Kind: kind, From: from, To: to, Amount: amount, Currency: currency, Memo: memo}
	if err := tx.QueryRow(ctx, `insert into transfers (kind, from_account, to_account, amount, memo, created_by)
		values ($1, $2, $3, $4, $5, $6) returning id, created_at`, kind, from, to, amount, memo, createdBy).Scan(&t.ID, &t.CreatedAt); err != nil {
		return none, err
	}
	// ANCHOR: outbox_insert
	// The outbox gets the entries of customers' accounts, in this same transaction: both happen, or neither.
	if _, err := tx.Exec(ctx, `with e as (insert into entries (transfer_id, account_id, amount, balance_after)
		values ($1, $2, $3, $4), ($1, $5, $6, $7) returning id, account_id)
		insert into outbox (entry_id) select e.id from e join accounts a on a.id = e.account_id where a.user_id is not null`,
		t.ID, from, -amount, source.Balance-amount, to, amount, target.Balance+amount); err != nil {
		return none, err
	}
	// ANCHOR_END: outbox_insert
	_, err = tx.Exec(ctx, "update accounts set balance = balance + case when id = $1 then -$3::bigint else $3 end where id in ($1, $2)",
		from, to, amount)
	return t, err
}

// ANCHOR_END: post_transfer

func noAccount(field string) error {
	return fail(http.StatusNotFound, "account_not_found", field+" doesn't exist or can't be used here")
}

// ANCHOR: handlers
func (a *App) createTransfer(w http.ResponseWriter, r *http.Request, p principal) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var req transferRequest
	if err := decodeBytes(body, &req); err != nil {
		return err
	}
	return a.idempotent(w, r, p, body, func(tx pgx.Tx) (any, error) {
		return postTransfer(r.Context(), tx, "transfer", req.From, req.To, req.Amount, req.Currency, req.Memo, p.UserID)
	})
}

// createDeposit brings play money in from the currency's system account, which goes below zero by that much.
func (a *App) createDeposit(w http.ResponseWriter, r *http.Request, p principal) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var req depositRequest
	if err := decodeBytes(body, &req); err != nil {
		return err
	}
	return a.idempotent(w, r, p, body, func(tx pgx.Tx) (any, error) {
		system, err := systemAccount(r.Context(), tx, req.Currency)
		if err != nil {
			return nil, err
		}
		return postTransfer(r.Context(), tx, "deposit", system, req.To, req.Amount, req.Currency, req.Memo, p.UserID)
	})
}

// ANCHOR_END: handlers

// systemAccount returns the id of the currency's system account, and opens it the first time.
func systemAccount(ctx context.Context, tx pgx.Tx, currency string) (id string, err error) {
	if !validCurrency(currency) {
		return "", errCurrency
	}
	if _, err := tx.Exec(ctx, `insert into accounts (name, currency) values ('system', $1)
		on conflict (currency) where user_id is null do nothing`, currency); err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx, "select id from accounts where currency = $1 and user_id is null", currency).Scan(&id)
	return id, err
}

func (a *App) getTransfer(w http.ResponseWriter, r *http.Request, p principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	// Visible to whoever made it, and to the owner of either side.
	rows, _ := a.pool.Query(r.Context(), `select t.id, t.kind, t.from_account, t.to_account, t.amount, f.currency, t.memo, t.created_at
		from transfers t join accounts f on f.id = t.from_account join accounts d on d.id = t.to_account
		where t.id = $1 and $2::uuid in (t.created_by, f.user_id, d.user_id)`, id, p.UserID)
	t, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[transfer])
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, t)
}
