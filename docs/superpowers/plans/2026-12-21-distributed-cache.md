# Distributed Cache (project 4) Implementation Plan

**Goal:** Three nodes that speak Redis's protocol, never have two leaders for a key, and make the ledger and the gateway faster or fairer without ever
being needed by them.

**Spec:** `docs/superpowers/specs/2026-12-21-distributed-cache-design.md`. It has the numbers and rules; this plan has files, interfaces and tests.

**Global constraints:** standard library only (a Redis client library in tests). Flat `package main` in `cache/`. No code shared with `api/` or
`gateway/`: they get a small client file each. Book, commit and measuring rules as before. Nothing is pushed without Arul's OK.

## Review focus

1. A node that was cut off comes back with old data, and is elected. It must not serve that data (see `previous` below).
2. A leader is frozen for longer than its lease, wakes up in the middle of a command, and answers.
3. A client that sends half a command, a huge length, or never reads its answers.
4. A copy that is much slower than its leader: the leader's memory for unsent changes is bounded.
5. The cache answers slowly, wrongly or not at all: neither ledger nor gateway fails or slows down noticeably.

## Files in `cache/`

| File | Responsibility |
|---|---|
| `types.go` | `change`, `message`: what the parts tell each other |
| `resp.go` | The protocol, both directions |
| `store.go` | One shard's data: expiry, eviction, counting bytes, `take` |
| `ring.go` | Which shard has a key |
| `election.go` | Who leads one shard. No network, no goroutines, no clock of its own |
| `config.go`, `main.go`, `cli.go` | As their names say |
| `node.go` | Commands, passing on, connections of clients |
| `peers.go` | Connections between nodes: elections, and changes to the copy |

## Interfaces

```go
// store.go
func newStore(maxBytes int64, now func() time.Time) *store
func (s *store) onChange(f func(change))   // called with the lock held, in order, for every change, evictions and expiries included
func (s *store) get(key string) ([]byte, bool)
func (s *store) set(key string, value []byte, ttl time.Duration, only string) bool // ttl 0: forever; only: "", "NX" or "XX"
func (s *store) del(key string) bool
func (s *store) expire(key string, ttl time.Duration) bool
func (s *store) ttl(key string) (left time.Duration, exists bool) // left 0: forever
func (s *store) incr(key string, by int64) (int64, error)
func (s *store) take(key string, perMinute float64, burst int) (ok bool, wait time.Duration)
func (s *store) apply(c change)            // on the copy; doesn't call onChange, and never evicts
func (s *store) snapshot(f func(change))   // everything, with the lock held only for short moments
func (s *store) clear()
func (s *store) sweep(max int) int         // removes up to max expired keys
func (s *store) stats() (keys int, bytes int64)

// resp.go
func readCommand(r *bufio.Reader) ([][]byte, error)       // server side; refuses what's over the limits
func writeReply(w *bufio.Writer, v any) error             // nil, string (simple), respError, int64, []byte, []any
func readReply(r *bufio.Reader) (any, error)              // client side; respError comes back as a value
func writeCommand(w *bufio.Writer, args ...[]byte) error

// ring.go
func newRing(shards, points int) *ring
func (r *ring) shard(key string) int

// election.go: one per shard and node
func newElection(c electionConfig, saved ballot, now time.Time) *election
func (e *election) tick(now time.Time) []message
func (e *election) receive(m message, now time.Time) []message
func (e *election) leading(now time.Time) (epoch, previous uint64, ok bool) // ok only while the lease lasts
func (e *election) leader() (node int, epoch uint64, known bool)
```

`previous` is the newest leader's epoch that any voter has seen. A new leader whose own data is older than that throws it away.

## Work packages

1. **Protocol and store:** `resp.go`, `store.go` and their tests.
2. **Spreading and voting:** `ring.go`, `election.go`, and a simulation with thousands of random cuts, restarts, delays and drifting clocks.
3. **Users of the cache:** in `api/` and `gateway/`, against a fake server that speaks RESP.
4. **The node:** everything else, the demonstration with two leaders, the chaos tests.
5. **Measurements, book, README, CI, clean clone, independent review.** Then ask Arul about pushing.
