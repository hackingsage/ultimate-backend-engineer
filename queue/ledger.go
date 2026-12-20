package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"
)

// ledgerHandlers does the jobs that need the ledger API at url. key belongs to the user whose money moves.
// Only the cleanup uses adminKey.
func ledgerHandlers(url, key, adminKey string) map[string]jobHandler {
	return map[string]jobHandler{
		"ledger.transfer": func(ctx context.Context, j leasedJob) error { return ledgerTransfer(ctx, url, key, j) },
		"ledger.cleanup":  func(ctx context.Context, _ leasedJob) error { return ledgerCleanup(ctx, url, adminKey) },
	}
}

// ANCHOR: transfer

// ledgerTransfer makes the transfer in the job's payload. The job's id is the same in every attempt, and so is the
// Idempotency-Key: if an earlier attempt already moved the money, the ledger sends its saved answer again.
func ledgerTransfer(ctx context.Context, url, key string, j leasedJob) error {
	r, err := http.NewRequest("POST", url+"/v1/transfers", bytes.NewReader(j.Payload))
	if err != nil {
		return err
	}
	r.Header.Set("Idempotency-Key", j.ID)
	return callLedger(ctx, r, key, nil)
}

func callLedger(ctx context.Context, r *http.Request, key string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second) // a little more than the ledger allows itself
	defer cancel()
	err := call(r.WithContext(ctx), key, out)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("ledger: %w", err)
	if !temporary(err) {
		return forGood(err)
	}
	return err
}

// ANCHOR_END: transfer

// ledgerCleanup deletes old idempotency keys. The ledger does it in small batches, so that none takes long.
func ledgerCleanup(ctx context.Context, url, adminKey string) error {
	for {
		r, err := http.NewRequest("DELETE", url+"/v1/idempotency-keys?older_than_days=30", nil)
		if err != nil {
			return err
		}
		var out struct{ More bool }
		if err := callLedger(ctx, r, adminKey, &out); err != nil || !out.More {
			return err
		}
	}
}
