package main

import (
	"net/http"
	"sync"
)

const maxRetries = 2

// ANCHOR: repeatable
// repeatable reports whether sending the request twice does no more than sending it once. We can only be sure
// if it changes nothing, or if the client has given it an Idempotency-Key. DELETE isn't on the list: the second
// one finds nothing to delete and says 404, as if the first had failed.
func repeatable(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Header.Get("Idempotency-Key") != ""
}

// ANCHOR_END: repeatable

// ANCHOR: budget
// budget limits retries to a share of the traffic. Every request pays in a tenth, every retry takes out a whole.
// When a few requests fail, there's always enough. When all of them fail, only one in ten is sent again.
type budget struct {
	mu    sync.Mutex
	saved float64
}

const (
	retryShare   = 0.1
	retryReserve = 50 // also what we start with, so that a quiet gateway can retry at all
)

func newBudget() *budget { return &budget{saved: retryReserve} }

func (b *budget) earn() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.saved = min(retryReserve, b.saved+retryShare)
}

func (b *budget) spend() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.saved < 1 {
		return false
	}
	b.saved--
	return true
}

// ANCHOR_END: budget
