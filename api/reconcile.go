package main

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ANCHOR: reconcile
// reconcile recomputes the books from the entries and returns one line per disagreement.
func reconcile(ctx context.Context, pool *pgxpool.Pool) (wrong []string, err error) {
	// Repeatable read: both queries see the same moment, even while transfers keep arriving.
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, pool, opts, func(tx pgx.Tx) error {
		for _, sql := range []string{
			`select format('account %s: balance is %s, entries add up to %s', a.id, a.balance, coalesce(sum(e.amount), 0))
				from accounts a left join entries e on e.account_id = a.id
				group by a.id having a.balance <> coalesce(sum(e.amount), 0) order by a.id`,
			`select format('transfer %s: its entries don''t match it', t.id)
				from transfers t left join entries e on e.transfer_id = t.id
				group by t.id
				having count(e.id) <> 2
					or count(*) filter (where e.account_id = t.from_account and e.amount = -t.amount) <> 1
					or count(*) filter (where e.account_id = t.to_account and e.amount = t.amount) <> 1
				order by t.id`,
		} {
			rows, _ := tx.Query(ctx, sql) // CollectRows returns Query's error
			found, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			wrong = append(wrong, found...)
		}
		return nil
	})
	return wrong, err
}

// ANCHOR_END: reconcile
