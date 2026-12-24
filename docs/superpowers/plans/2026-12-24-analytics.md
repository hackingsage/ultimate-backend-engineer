# Real-time analytics (project 8) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan package by
> package. In each package: write the named tests, watch them fail, make them pass, commit.

**Goal:** Operators ask how much money moved, how large transfers are and who is busiest, and get exact numbers, seconds after a transfer, without
a single query to the ledger.

**Architecture:** `ingest` (Go) turns the broker's events into immutable column files and a numbered manifest. `python -m analytics serve` reads both and
answers over HTTP. The folder is the only thing they share.

**Spec:** `docs/superpowers/specs/2026-12-24-analytics-design.md`. It has the numbers and rules; this plan has files, formats, interfaces and tests.

**Global constraints:** Go as in `broker/go.mod`, standard library only. Python 3.13 with `aiohttp`, `numpy`, `tzdata`; tests with `unittest`. `duckdb` and `psycopg`
only for the comparison, as the optional group `bench`. No code shared with other projects: `fs.go`, `rename_*.go` and the simulated disk are copied from `broker/`.
Everything must work on Windows, where an open file can't be deleted or replaced. Book, commit and measuring rules as before. Nothing is pushed without Arul's OK.

## Review focus

1. A question that holds an old manifest while its files are merged away and deleted, and one that starts between listing the folder and opening the newest manifest.
2. An event that arrives inside a hole after a restart, and a resend of everything while new transfers go on.
3. A crash between any two steps: file written, renamed, manifest written, renamed, old files deleted, `complete_until` published.
4. A range that begins before the first event or ends in the future, a window in which clocks change, and a currency that nobody has used.
5. Amounts near 2^63, and a block in which the smallest and largest number are 2^64 - 1 apart.

## Files in `analytics/`

| File | Responsibility |
|---|---|
| `FORMAT.md`, `testdata/` | The format in words, and sample files that Go wrote and Python must read |
| `ingest/format.go` | Rows to column files and back, encodings, checksums |
| `ingest/store.go` | Folder lock, manifests, adding and exchanging files, removing what nobody needs |
| `ingest/merge.go` | Which files to merge, and merging them |
| `ingest/holes.go` | Per account: last entry and holes. Counts, or is a repeat |
| `ingest/broker.go`, `ingest/follow.go` | Reading the broker; batches, fingerprints, losses, `complete_until` |
| `ingest/main.go`, `ingest/config.go` | Commands: none (run), `check`, `repaired`, `restart`; settings from the environment |
| `ingest/fs.go`, `ingest/rename_*.go`, `ingest/crashfs_test.go` | From `broker/` |
| `pyproject.toml`, `openapi.yaml` | As in the other projects |
| `analytics/files.py` | Snapshots: manifest, column files, skipping, checksums |
| `analytics/windows.py` | Minutes, hours and days in a time zone |
| `analytics/questions.py` | `flow`, `sizes`, `busiest` |
| `analytics/api.py`, `analytics/config.py`, `analytics/__main__.py` | HTTP: the three questions, `/v1/status`, `/healthz`, `/metrics`; password, limits, settings |
| `tests/`, `bench/` | Python tests with the chaos test; the comparison |

## The folder

**Column file**, `<number>.col`, all numbers little-endian, all checksums CRC-32 (IEEE):

```
"UBECOL01"  pieces, one after the other  footer (JSON)  crc32(footer) uint32  len(footer) uint32  "UBECOL01"
```

```json
{"day": "2026-12-24", "rows": 3, "accounts": {"at": 8, "size": 48, "crc": 1}, "kinds": ["deposit", "transfer"], "currencies": ["INR"],
 "blocks": [{"rows": 3, "min_time": 0, "max_time": 9,
             "columns": {"time": {"at": 56, "size": 3, "crc": 2, "how": "step", "width": 1, "base": 0}}}]}
```

- Columns: `time` (microseconds since 1970, UTC), `entry`, `previous`, `amount`, `account`, `other_account`, `kind`, `currency`. The last four hold positions in the
  file's lists. `accounts` is a list of 16-byte ids, sorted.
- `how: "distance"`: value = base + number. `how: "step"`, for `time`: the first value is base, and each number is the step to the next value; the first number is 0.
- `width` is 1, 2, 4 or 8 bytes, unsigned. **0 means that all values are equal to base**, and the piece is empty. Adding wraps around at 64 bits, so every range fits.
- Rows are sorted by time, then by entry. A block has at most 65,536 rows. A reader refuses anything that it doesn't know or that doesn't add up.

**Manifest**, `manifest-<12 digits>.json`: one line of JSON, and a second line with its checksum in hex.

```json
{"version": 7, "files": [{"name": "12.col", "day": "2026-12-24", "rows": 3, "bytes": 400, "min_time": 0, "max_time": 9, "level": 0}],
 "partitions": [{"next": 5, "last": {"offset": 4, "time": 9, "entry": 12}}],
 "losses": [{"partition": 0, "from": null, "to": 9, "clear_at": null}], "holes": [{"from": null, "to": 9, "count": 1}], "late": 0}
```

`holes` joins overlapping time ranges, so its length doesn't grow with the accounts. The newest ten manifests stay.

**`complete.json`**, in the same two lines: `{"version": 7, "complete_until": 9}`. It's replaced once a second. On Windows that fails while somebody reads it, which is
no error: a second later there's a new one. **`lock`** is held by the running `ingest`. **`repaired`** is an operator's request, and is removed when it was accepted.

## Interfaces

```go
// format.go
type row struct { Time, Entry, Previous, Amount int64; Account, Other [16]byte; Kind, Currency string }
func writeFile(fs fsys, name string, rows []row) (fileInfo, error)      // all of one UTC day; sorts them; synced, not yet renamed
func readFile(fs fsys, name string) ([]row, error)                      // checks everything

// store.go
func openStore(fs fsys, dir string) (*store, error)                     // takes the lock, reads the newest manifest, finds leftovers
func (s *store) add(rows []row, change func(*manifest)) error           // one file for each day, then the manifest. An error is final: the program ends
func (s *store) exchange(old []string, new fileInfo) error
func (s *store) tidy(now time.Time) error                               // removes files that no manifest has named for a minute

// merge.go
func pick(files []fileInfo) []fileInfo                                  // eight of the same day and level, or nil. No file over 4 million rows

// holes.go
type seen struct{ ... }
func (s *seen) load(rows []row)                                         // from the files, in any order; then ready()
func (s *seen) take(r row) bool                                         // false: a repeat
func (s *seen) ranges() []hole                                          // widened by 15 seconds, overlapping ones joined
```

```python
# files.py
class Damaged(Exception): ...
class Snapshot:                                        # one manifest; never changes
    version: int; complete_until: int | None; late: int
    def missing(self, start: int, end: int) -> list[dict]
    def scan(self, start: int, end: int, columns: Sequence[str]) -> Iterator[Part]   # only rows inside [start, end)
class Part: columns: dict[str, np.ndarray]; accounts: np.ndarray; kinds: list[str]; currencies: list[str]
def load(folder: Path) -> Snapshot                     # complete.json first, then the newest manifest
def ask(folder: Path, question: Callable[[Snapshot], T]) -> T                        # once more if a file is gone

# windows.py: microseconds
def edges(start: int, end: int, step: Literal["minute", "hour", "day"], zone: ZoneInfo) -> list[int]

# questions.py
def flow(s: Snapshot, currency: str, edges: list[int]) -> list[dict]                 # start, transfers, moved, deposits, deposited
def sizes(s: Snapshot, currency: str, start: int, end: int) -> dict                  # count, min, median, p90, p99, max. TooMuch over 20 million
def busiest(s: Snapshot, currency: str, start: int, end: int, by: str, limit: int) -> list[dict]
def total(amounts: np.ndarray) -> int                                                # exact, whatever the size
```

A question's thread can't be stopped from outside, so `scan` looks at a deadline between two blocks.

## Work packages

0. **Groundwork:** Go module with the copied files, `FORMAT.md`, `format.go`, sample files, Python package.
   *Tests:* `TestRoundTrip` (0, 1, 65,536 and 65,537 rows; extreme numbers), `TestEveryFlippedBit`, `TestSamplesAreCurrent`.
1. **The store:** `store.go`, `merge.go`, command `check`.
   *Tests:* `TestPowerCuts` (a cut after every step of adding, merging and tidying: what was promised is there, nothing twice), `TestOneWriter`, `TestMergeSteps` (each event is
   rewritten at most once per level), `TestTidyWaits` (a minute; a file that's open on Windows).
2. **Reading the broker:** `holes.go`, `broker.go`, `follow.go`, `config.go`, `main.go`, against the real broker.
   *Tests:* `TestHolesAgainstASet` (random orders, losses, repeats, restarts), `TestPosition` (killed at any moment: nothing lost or counted twice), `TestLoss`, `TestRepaired`,
   `TestOtherBroker` (smaller, and already larger than our position), `TestCompleteUntil` (caught up, behind, broker away, during a resend).
3. **Questions:** `files.py`, `questions.py`, `windows.py`, on sample files and on files that a small writer in the tests makes.
   *Tests:* `test_samples`, `test_flipped_bits`, `test_against_plain_python` (random data for all three questions), `test_sums_beyond_64_bits`, `test_clock_changes`
   (New York, Kolkata, Lord Howe), `test_only_needed_bytes_are_read`, `test_files_merged_away`.
4. **The API:** `api.py`, `config.py`, `openapi.yaml`, command `serve`, with a stand-in for `questions.py` until it's there.
   *Tests:* every parameter wrong, missing and at its limits; password; 503 with four questions running; a damaged file gives 500 and no number; the same routes in `openapi.yaml`.
5. **Together:** the chaos test with two real ledgers in schemas of their own and the real broker; the four planted mistakes, each caught several times; an exchanged broker; then
   the comparison: 10 million events in our files, PostgreSQL with a fitting index, and DuckDB on Parquet.
6. **Chapters, README, CI, clean clone, independent review.** Then ask Arul about pushing.

0 comes first, and I do it myself. 1 to 4 can then be built at the same time by four agents; 2 uses 1's `store` through the interface above and a simple stand-in until it's there.
5 needs all of them. The chapters are written by three agents, as before.
