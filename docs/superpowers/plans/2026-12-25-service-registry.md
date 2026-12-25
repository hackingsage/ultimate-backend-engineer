# Service registry (project 9) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan package by
> package. In each package: write the named tests, watch them fail, make them pass, commit.

**Goal:** Programs put themselves on a list that three nodes keep, and the gateway follows that list, so that nobody edits addresses in a file any more.

**Architecture:** A Raft core without clock, network or disk decides. `node.go` gives it all three. The confirmed entries feed a plain list in memory. `registry run` keeps a program on the
list, and the gateway waits for news with long requests.

**Spec:** `docs/superpowers/specs/2026-12-25-service-registry-design.md`. It has the rules, times and limits; this plan has files, interfaces and tests.

**Global constraints:** Go as in `broker/go.mod`, standard library only; the chaos test may use the ledger's Postgres driver as `gateway/` does. No code shared with other projects: `fs.go`, `rename_*.go` and `crashfs_test.go` are
copied from `broker/`, `relay` from `gateway/chaos_test.go`. Windows and Linux. Test ports below 32768. Book, commit and measuring rules as before. Nothing is pushed without Arul's OK.

## Review focus

1. A node that's killed between saving, sending and applying, and a wiped node that's killed while it recovers.
2. A follower whose log ends differently, whose snapshot is older than the leader's first entry, or that gets an old message long after a newer one.
3. A confirmed read on a leader that was just elected, or that lost its majority a moment ago.
4. The gateway while requests run: a copy taken out, brought back under the same URL, or replaced, and `pool.done` for each pick.
5. A registry that answers slowly, with nonsense, or with a list from another cluster.

## Files in `registry/`

| File | Responsibility |
|---|---|
| `raft.go` | The core: terms, votes, asking first, log, confirming, reads, stepping down |
| `recover.go` | The core's part for an empty node: member, new, recovering |
| `disk.go`, `fs.go`, `rename_*.go` | `vote.json`, `log`, `snapshot.json`; power cuts and damage |
| `list.go` | The list: applying changes, versions, limits, snapshot of the list |
| `silence.go` | Who is unsure, back or removed. Told the time by the caller |
| `node.go` | One goroutine that owns the core: messages, ticks, saving, applying, waiting callers |
| `peers.go` | Messages between nodes, on the peer port, with the peer password |
| `api.go`, `openapi.yaml`, `metrics.go` | The client port |
| `client.go` | Tries the nodes in turn. Used by the commands |
| `run.go`, `run_windows.go`, `run_other.go` | `registry run` |
| `main.go`, `config.go`, `dev.json` | Commands and settings |
| `cmd/bench/main.go` | Measurements |

In `gateway/`: `registry.go` (follows a service), changes in `balance.go`, `config.go`, `main.go`; `gateway/dev-registry.json`.

## Interfaces

```go
// raft.go. Nodes are numbered 0 to Nodes-1. Not safe for concurrent use.
type entry struct { Index, Term uint64; Data []byte }              // Data nil: a new leader's empty entry
type vote struct { Term uint64; For int; State string }            // State: "new", "member" or "recovering"; For nobody = -1
type snapshot struct { Index, Term uint64; Data []byte }
type message struct { Kind string; From, To int; Term uint64; /* log position, entries, confirmed, round, snapshot, answer: the builder's */ }
type raftConfig struct { Self, Nodes int; Greet, PatienceMin, PatienceMax time.Duration; Random func() float64 }

func newRaft(c raftConfig, v vote, s snapshot, log []entry, now time.Time) *raft
func (r *raft) tick(now time.Time)
func (r *raft) receive(m message, now time.Time)
func (r *raft) propose(data [][]byte, now time.Time) (first, term uint64, ok bool)  // false if this node doesn't lead
func (r *raft) read(now time.Time) (id uint64, ok bool)                              // a confirmed read begins
func (r *raft) compact(s snapshot)                                                   // the caller has saved it
func (r *raft) work() work                                                           // what has come up since the last call
func (r *raft) saved(w work)                                                         // w is on the disk. Only now our own copy counts, and w.After may be sent
func (r *raft) leader() (node int, term uint64, inTouch bool)

type work struct {
    Vote     *vote      // save these three first, in this order
    Snapshot *snapshot  // from the leader. It replaces everything
    Entries  []entry    // they replace the log from Entries[0].Index on
    Now      []message  // may be sent at once: they promise nothing
    After    []message  // only after saving
    Confirmed []entry   // apply them, in this order
    Reads    []readDone // {ID, Index uint64; OK bool}: answer once the list has reached Index
}
```

```go
// disk.go. The first error is final, as in the broker.
func openDisk(fs fsys, dir string) (d *disk, v vote, s snapshot, log []entry, err error) // an empty folder: a vote with State ""
func (d *disk) save(w work) error                   // one record and one sync for all entries
func (d *disk) compact(s snapshot, rest []entry) error

// list.go
type copyOf struct { ID, URL, State string }        // State: "ok" or "unsure"
type change struct { Kind, Service, ID, URL string } // register, off, unsure, back, removed, cluster
func (l *list) apply(index uint64, c change)
func (l *list) service(name string) (copies []copyOf, version uint64)
func (l *list) dump() []byte ; func loadList(data []byte) (*list, error)

// silence.go
func (s *silence) heard(service, id string, now time.Time)
func (s *silence) begin(now time.Time)               // a new leader, or one that was asleep
func (s *silence) look(l *list, now time.Time) []change

// node.go
func (n *node) change(ctx context.Context, c change) (index uint64, err error)       // nil only once it's confirmed and applied here
func (n *node) alive(ctx context.Context, service, id string) error                  // errNotListed, errNoLeader
func (n *node) confirmedRead(ctx context.Context) error                              // then the list is new enough
func (n *node) wait(ctx context.Context, service string, after uint64) (answer, error)
```

- **On a follower**, `change` and `alive` go to the leader over the peer port, once. The leader answers after confirming. If the way breaks after sending, the error is `errMaybe`.
- **`log`** on disk: `len uint32, crc32 uint32, JSON {"from": index, "entries": [...]}`. `from` may lie before the end: then it replaces what follows. So nothing is ever cut off except a damaged last record. That one is cut off and synced when the disk is opened, before anything is written behind it. `compact` writes `snapshot.json`, syncs,
  and then writes a new `log` with the rest. Entries at or before the snapshot are ignored when reading.
- **Between nodes:** HTTP `POST /raft` with one JSON list of messages, at most 16 MB, one connection and one short queue for each other node. If the queue is full, messages are dropped: Raft sends again. `POST /change`, `POST /alive` for what's passed on.
- **Order in `node.go`:** `work`, save, `saved`, send `After`, apply `Confirmed`, answer callers. `Now` may go out before saving.
- **List answer:** `{"service", "cluster", "version", "in_touch", "copies": [{"id", "url", "state"}]}`. Problems as in the other projects (`application/problem+json`): `not_leader_known` 503, `maybe` 503, `not_listed` 404, `full` 409, `bad_request` 400, `unauthorized` 401.

**In the gateway:**

```go
func (p *pool) set(urls []*url.URL)                                    // keeps the state of those that stay
func (p *pool) add(urls []*url.URL)
func (f *follower) follow(ctx context.Context)                         // one per route with a service
```

`pool.watch` starts and ends a check per copy when `set` or `add` changes the list. `/readyz` and the metrics read the pool as today. A copy that was taken out keeps its `*backend` until its last `done`.

## Tests

| Package | Tests that must exist |
|---|---|
| 1 | `TestSimulation` (3 and 5 nodes; loss, repeats, delay, disorder, cuts, freezes, kills between any two steps of `node.go`'s order, one wiped at a time), with `-args -raft.seeds=N`; `TestLinearizable` on its histories; `TestOldTermEntry` (the case from the Raft paper, figure 8); `TestReturningNodeDoesNotDisturb`; `TestFrozenLeaderRead`; `TestWiped...`: the five sequences that the design check found, step by step |
| 2 | `TestPowerCuts` at every write; `TestEveryFlippedBit` (last record: dropped; others: refused); `TestReplacedTail`; `TestCompactCut` |
| 3 | `TestList...`: same id, same URL, limits, versions, dump and load; `TestSilence...`: each rule in the design, staggered silence, healing, `TestRuleAEmptiesTheList` (rule A lives in the test file) |
| 4 | Three real nodes in one process: change through any node; leader killed; no majority: lists yes, changes no; waiting; passwords; routes against `openapi.yaml`; a frozen disk doesn't make a leader lie |
| 5 | `run` with a small test program: exit code, sign-off, ready later, port in use, registry away and set up anew, `run` killed; `find`, `forget`, `status` |
| 6 | `TestPoolSet` with requests in progress; empty list; older version; other cluster only adds for 15 s; no registry at the start; nonsense from the registry; the old tests unchanged |
| 7 | `TestChaos` as in the design; planted mistakes caught three times of three |

## Work packages

0. **Groundwork, first and by me:** `go.mod`, `dev.json`, `fs.go` and friends, the types above in `raft.go`, `list.go`, and an empty `disk`, so that everybody compiles against the same names.
1. **The core** (`raft.go`, `recover.go`) and its simulation. The hardest one.
2. **The disk** (`disk.go`).
3. **List and silence** (`list.go`, `silence.go`).
4. **Gateway** (package 6 in the tests), against a small fake registry that speaks the API above.
5. **Node, peers, API**, after 1 to 3. By me.
6. **`run` and the other commands**, against the API. Can begin with 5's fake.
7. **Chaos test, planted mistakes, measurements.** Raw results in `book/data/registry-bench.txt`.
8. **Ten chapters, README, CI job, clean clone, independent review.** Then ask Arul about pushing, and set the profile to "9 of 9 done". Then remind him about PostgreSQL, with the exact list of what goes.

1, 2, 3 and 4 are built at the same time by four agents, each in a worktree of its own. 5 joins them; 6 follows with one agent; the chapters are written by three.
