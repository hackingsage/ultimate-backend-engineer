# Message Broker (project 5) Implementation Plan

**Goal:** One broker that confirms an event only once it's on disk, repairs itself after a crash, lets readers share work in groups, and carries
every ledger event, in order per account, through an outbox.

**Spec:** `docs/superpowers/specs/2026-12-22-message-broker-design.md`. It has the numbers and rules; this plan has files, interfaces and tests.

**Global constraints:** standard library only. Flat `package main` in `broker/`. No code shared with `api/`: the ledger gets a small client of
its own. Book, commit and measuring rules as before. Nothing is pushed without Arul's OK.

## Review focus

1. A crash in the middle of starting a new segment, or of writing a group's progress: the broker must start, and lose nothing confirmed.
2. A producer whose connection breaks while its batch waits for the sync: the events may be stored, and that's a duplicate, never a loss.
3. Two ledgers sending at once, one of them frozen for longer than a send takes: no account's events out of order in the log.
4. A reader that asks for an offset beyond the end, before the start, or in the middle of a deleted segment.
5. Long polls that are never answered because the client is gone: they must not pile up.

## Files in `broker/`

| File | Responsibility |
|---|---|
| `fs.go` | The small file interface, the real one, and the test one that simulates power cuts |
| `segment.go` | One segment: records, checksums, index, the check after a crash |
| `partition.go` | Segments of one partition, the writer that syncs once for many, forgetting old segments |
| `groups.go` | Members, generations, partitions per member, progress; all of it saved |
| `server.go` | HTTP: producing, reading with long polls, groups, passwords, limits |
| `config.go`, `main.go` | As their names say; the command line is in `main.go` |

In `api/`: a migration for `outbox`, rows written in `postTransfer`, `events.go` (the sending task, `events resend`), the cleanup extended, and
`races_test.go` gets the version that reads "after the last id" and loses events.

## Interfaces

```go
// fs.go
type file interface { io.ReaderAt; io.Writer; Sync() error; Truncate(int64) error; Close() error }
type fsys interface {
	OpenFile(name string, flag int) (file, error)
	Remove(name string) error
	Rename(from, to string) error
	SyncDir(dir string) error
	ReadDir(dir string) ([]string, error)
}
func newCrashFS(seed int64) *crashFS   // test only
func (c *crashFS) crash()              // keeps what was synced; of the rest, any pages, in any order, written, missing or garbage

// partition.go
type record struct { Offset int64; Time time.Time; Key, Value []byte }
func openPartition(fs fsys, dir string, limits retention) (*partition, error) // repairs the end; refuses damage before it
func (p *partition) append(ctx context.Context, batch []record) (first int64, err error) // returns after the sync
func (p *partition) read(offset int64, maxBytes int) ([]record, error)                   // errGone with the oldest offset
func (p *partition) wait(ctx context.Context, offset int64) bool                         // true once there's something at offset
func (p *partition) forget(now time.Time) int                                            // whole segments only

// groups.go
func openGroups(fs fsys, dir string, timeout time.Duration) (*groups, error)
func (g *groups) join(group, member string, topics map[string]int, now time.Time) (assignment, error) // generation saved first
func (g *groups) heartbeat(group, member string, generation int64, now time.Time) error             // errRejoin when it changed
func (g *groups) commit(group, member string, generation int64, progress map[string]map[int]int64) error
func (g *groups) progress(group string) map[string]map[int]int64
```

The ledger's event, as JSON: `entry`, `previous` (the account's previous entry id, or 0), `account`, `transfer`, `kind`, `amount` (signed),
`currency`, `balance_after`, `other_account`, `time`. Its key is `account`.

## Work packages

1. **Storage:** `fs.go`, `segment.go`, `partition.go`, with the power-cut simulation, version C, and damage in the middle.
2. **Groups:** `groups.go` with frozen members, restarts and many members coming and going.
3. **The server:** `server.go`, `config.go`, `main.go`, limits and long polls; a Go test client.
4. **The ledger's side:** migration, `postTransfer`, sending task, resend, cleanup, the race that loses entry 8, against a fake broker.
5. **Together:** the chaos test with ledgers, broker and readers killed; lost disk and resend; the earlier projects' chaos tests with events on.
6. **Measurements, book, README, CI, clean clone, independent review.** Then ask Arul about pushing.

Packages 1, 2 and 4 don't depend on each other and can be built at the same time. 3 needs 1 and 2. 5 needs all.
