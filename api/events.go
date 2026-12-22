package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ANCHOR: event
// event is what readers learn about one entry of a customer's account. The memo stays out: it's free text that people
// write, and no reader needs it.
type event struct {
	Entry        int64     `json:"entry"`    // grows for each account: a reader ignores an event that isn't newer than the last
	Previous     int64     `json:"previous"` // the account's entry before this one, 0 if none: a reader that sees a gap stops
	Account      string    `json:"account"`
	Transfer     string    `json:"transfer"`
	Kind         string    `json:"kind"`
	Amount       int64     `json:"amount"` // below zero when money left the account
	Currency     string    `json:"currency"`
	BalanceAfter int64     `json:"balance_after"`
	OtherAccount string    `json:"other_account"`
	Time         time.Time `json:"time"`
}

// ANCHOR_END: event

// ANCHOR: sender
const (
	eventBatch  = 500
	eventsTopic = "ledger.entries"
)

// The oldest rows first. previous is cheap: entries_account_id_id_idx keeps an account's entries in order.
const eventsSQL = `select e.id,
	coalesce((select p.id from entries p where p.account_id = e.account_id and p.id < e.id order by p.id desc limit 1), 0),
	e.account_id, e.transfer_id, t.kind, e.amount, a.currency, e.balance_after,
	case when e.account_id = t.from_account then t.to_account else t.from_account end, e.created_at
	from outbox o join entries e on e.id = o.entry_id join transfers t on t.id = e.transfer_id join accounts a on a.id = e.account_id
	order by o.entry_id limit $1`

// sender moves the outbox to the broker. It's never needed for a transfer: while the broker is away, the outbox grows.
type sender struct {
	pool           *pgxpool.Pool
	url, password  string
	client         *http.Client
	timeout, pause time.Duration
	log            *slog.Logger
	sent, failures atomic.Int64
}

func newSender(pool *pgxpool.Pool, url, password string, log *slog.Logger) *sender {
	return &sender{pool: pool, url: url + "/topics/" + eventsTopic + "/events", password: password, client: &http.Client{},
		timeout: 5 * time.Second, pause: time.Second, log: log}
}

// run sends until ctx ends: right away again after a full batch, a little later when there was less, a second later after a failure.
func (s *sender) run(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := s.sendBatch(ctx)
		wait := 100 * time.Millisecond
		switch {
		case err != nil && ctx.Err() == nil:
			s.failures.Add(1)
			s.log.Warn("sending events failed", "err", err)
			wait = s.pause
		case n == eventBatch:
			wait = 0
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// outboxLockSQL is held while sending, and by resend. Its second number is the schema's: a ledger in another schema has an outbox of
// its own, and its senders mustn't make ours wait.
const outboxLockSQL = "select pg_advisory_xact_lock(7201002, hashtext(current_schema()))"

// sendBatch sends the oldest rows of the outbox, and deletes them once the broker has them on disk. The lock makes the
// senders of all ledgers that share this outbox take turns, so one account's events are never in two requests at once.
func (s *sender) sendBatch(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, outboxLockSQL); err != nil {
		return 0, err
	}
	rows, _ := tx.Query(ctx, eventsSQL, eventBatch) // CollectRows returns Query's error
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	if err != nil || len(events) == 0 {
		return 0, err
	}
	if err := s.post(ctx, events); err != nil {
		return 0, err
	}
	ids := make([]int64, len(events))
	for i, e := range events {
		ids[i] = e.Entry
	}
	if _, err := tx.Exec(ctx, "delete from outbox where entry_id = any($1)", ids); err != nil {
		return 0, err
	}
	// If we die before this commit, the rows stay and go out again: a duplicate, which readers ignore.
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	s.sent.Add(int64(len(events)))
	return len(events), nil
}

// post succeeds only with a 200 that confirms every event.
func (s *sender) post(ctx context.Context, events []event) error {
	type keyed struct {
		Key   string `json:"key"`
		Value event  `json:"value"`
	}
	var body struct {
		Events []keyed `json:"events"`
	}
	for _, e := range events {
		body.Events = append(body.Events, keyed{e.Account, e}) // the key keeps an account's events in one partition
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "POST", s.url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+s.password)
	resp, err := s.client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var answer struct {
		Events []struct{} `json:"events"`
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the broker answered %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || len(answer.Events) != len(events) {
		return fmt.Errorf("the broker confirmed %d events of %d: %v", len(answer.Events), len(events), err)
	}
	return nil
}

// ANCHOR_END: sender

// ANCHOR: resend
// resend puts the entries of customers' accounts since the given time back into the outbox. It takes the senders' lock,
// so that no sender holds rows from before, which would reach the broker ahead of the older ones added here.
func resend(ctx context.Context, pool *pgxpool.Pool, since time.Time) (added int64, err error) {
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, outboxLockSQL); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `insert into outbox (entry_id) select e.id from entries e join accounts a on a.id = e.account_id
			where a.user_id is not null and e.created_at >= $1 on conflict do nothing`, since)
		added = tag.RowsAffected()
		return err
	})
	return added, err
}

// ANCHOR_END: resend
