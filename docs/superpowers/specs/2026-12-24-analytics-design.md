# Project 8, real-time analytics: design

Status: approved by Arul on 2026-12-24.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

The people who run the ledger have questions. How much money moved in the last hour, minute by minute? How large is a typical transfer? Which
accounts are the busiest? The ledger could answer, but each question would read a large part of its tables while customers are paying.

So a second system reads the ledger's events from the broker (project 5), keeps them in a form that's made for adding up, and answers within
seconds of a transfer. It teaches late events, counting exactly once, and why analytics databases store columns instead of rows.

**Decided by Arul:** Go takes the events in, Python answers, and the events live in column files of our own. The rest is Claude's proposal.

### Goals

- **The numbers are right.** Once everything has arrived, every minute matches the ledger's own tables, to the last paisa.
- **Each event counts once**, whatever is repeated or killed.
- **An answer says what it's worth:** up to when it's probably complete, and whether events are known to be missing.
- **Fresh:** a transfer shows up within a few seconds. We measure how many.
- **Fast:** a question reads only the columns and times that it needs.

### Non-goals

- Charts or a web page. The API gives JSON.
- Statistics for customers. Only operators may ask.
- Several machines. One folder on one disk, with one program that writes to it.
- A query language, or SQL. There are three questions, with parameters.
- Deleting old data. The files grow forever, and the design says how much per event once it's measured.
- Other events than the ledger's entries.

### What would make it a failure

- A transfer that's counted twice, or that's missing without the answer saying so. One exception, which nobody can see from here: the ledger
  itself gives up events that it couldn't send for 7 days. If such an account never has news again, only `api events resend` brings them back.
- A damaged file that leads to a wrong number instead of an error.
- An answer made of two states: some files from before a merge and some from after it.
- An event that arrives late and is counted at the time of its arrival, or dropped.

## Approaches

Where do the events live?

| | Trade-off | |
|---|---|---|
| A. Our own column files | Shows why analytics databases are fast. The most work, and only we can read them | **Picked by Arul** |
| B. Parquet files and DuckDB | What people use at work, but the interesting part is inside a library | Compared with ours in the last chapter |
| C. Totals in PostgreSQL | The least code. Answers only the questions that were planned for | Compared for speed |

## The pieces

`analytics/` holds two programs, which share nothing but a folder and a description of the files (`FORMAT.md`):

- **`ingest`**, in Go with the standard library only: reads the broker, writes the files, merges them. `ingest check` reads every file and reports damage.
- **`python -m analytics`**: `serve` answers over HTTP. Dependencies: `aiohttp`, `numpy`, and `tzdata` for time zones on Windows. Tests use `unittest`.

No database. PostgreSQL is needed for the ledger in the tests, and for the comparison.

## From the broker to the files

**The position is saved with the data.** Normally, a reader tells the broker how far it got. Then there are two places, and a crash in between counts
events twice or loses them. So `ingest` isn't a member of a group. It keeps the next offset of each partition itself:

1. It collects events from all partitions, for a second or until there are 100,000.
2. It writes them to new files under temporary names, syncs them, and renames them.
3. It writes a new **manifest**, in the same way: the list of all files that count, and the next offset of each partition. Manifests are numbered, and the one
   with the highest number is the truth.

A file that no manifest names doesn't exist for anybody, and is removed later: never in its first minute, and if Windows refuses because somebody
is reading it, at the next try. A lock on the folder makes sure that only one `ingest` writes.

**Repeats.** The ledger's sender may send a batch again, and `api events resend` sends old events again months later, with new offsets. So offsets
can't recognise them. Each event names its account's previous entry, and that's enough. For each account, `ingest` knows the last entry and its **holes**:

- Newer than the last, and its previous entry is the last: it counts.
- Newer, but its previous entry is unknown to us: it counts too, and what lies between is a hole. (Webhooks lets such an event wait, because its customers
  need the order. Adding up doesn't.)
- Not newer, but inside a hole: it counts. The hole gets smaller, closes, or splits in two.
- Anything else is a repeat, and is dropped.

An account that we've never seen begins at 0. So if `ingest` first starts when the broker has already deleted something, there are holes, and
`api events resend` fills them.

This knowledge isn't stored separately. It follows from the columns `entry` and `previous`, so `ingest` works it out from the files when it starts. That
takes longer the more events there are. We measure it, and a `shortcut:` comment names the limit.

**When does a hole's missing money belong?** Entry order isn't quite time order: a transfer can begin first and get the account's lock second. So a hole reaches
from its neighbours' times 15 seconds outwards on both sides (a request to the ledger may take 10). One that begins at 0 has no beginning, and concerns every
earlier time.

**When the broker has deleted events that we haven't read** (they're 7 days old, or the partition is full), `ingest` goes on from the oldest one it can get. Holes appear by
themselves for accounts that have news later. For the others, nobody would notice. So the manifest also remembers the **loss**: the partition, from an hour before the
broker got the last event that we read, to when it got the first one after the loss. The hour is an allowance for late events *(Claude's call)*. The same is noted at the very
first start if the broker has already deleted something. Then the loss has no beginning.

An operator repairs it with `api events resend`, waits until the ledger's outbox is empty, and runs `ingest repaired`. That only leaves a request for the running `ingest`, which
notes how long each partition is at that moment, and forgets the loss once everything up to there is saved.

**When it's another broker.** Its data may have been lost, and offsets start again from 0. A check for "it has less than we've read" isn't enough, because the new one
may have grown past our position already. So the manifest keeps a fingerprint for each partition: offset, arrival time and entry of the last event we read. `ingest` compares
it at the start and after each lost connection. If it doesn't match, `ingest` stops and says so. After `ingest restart`, it reads that broker from its
oldest event, keeps all files, and notes a loss. Repeats are recognised as always.

## The files

One row per event: `time`, `entry`, `previous`, `account`, `other_account`, `kind`, `currency`, `amount`. Not the transfer's id: it can't be compressed, and
no question needs it. *(Claude's call. To add it later, we'd have to start with an empty folder and resend everything.)*

- A file is divided into **blocks** of up to 65,536 rows, sorted by time. In a block, each column is stored by itself.
- **Numbers** are stored as the distance to the smallest one in the block, in 1, 2, 4 or 8 bytes each. Sorted ones store the step from one to the next. Whole bytes
  waste a little space, and NumPy can read them without a loop.
- **Repeated values** (accounts, kinds, currencies) are stored once per file, and the rows hold their numbers.
- The end of the file lists where each column of each block lies, its smallest and largest time, and a **checksum** for each piece. Every piece is checked when
  it's read, and also the list itself. The first bytes name the format and its version.
- A file belongs to one UTC day. A question about one hour skips the files and blocks that lie outside it.

**Merging.** A file each second makes 86,400 a day. So `ingest` merges small files of a day into larger ones, in steps, so that each event is only
rewritten a few times. The manifest exchanges the old files for the new one at once. Old files are deleted a minute later, because a question may still be reading them.
Taking events in goes on meanwhile.

## Time

**An event belongs to the minute in which it happened**, never to the one in which it arrived. The time is the ledger's, from the start of the transaction.

Late events need no special path. They're written into a small file for their own day, and the next answer includes them. A total that's already
been given can therefore change, and the answer has to say how sure it is:

- `complete_until`: everything before this time has probably arrived. While everything in the broker is saved in our files, that's 15 seconds before
  the last look. When `ingest` is behind, it's 15 seconds before the broker got the first event that isn't saved yet. If `ingest` or the broker is away, it stands still.
- `missing`: the holes and losses that overlap the time asked for.
- `version`: the manifest's number. The same question with the same version gives the same numbers. Only `complete_until` may have moved on. `ingest` publishes it after the
  manifest that it relies on, and `serve` reads it before the manifest, so it never promises too much.

**"Probably" is meant seriously.** If the ledger's sender is down, nothing arrives, and from here that looks like a quiet hour. We'd have to ask the
ledger to know better. We don't *(Claude's call)*: this system should work without it, and the ledger already shows the age of its oldest unsent event
(`outbox_oldest_seconds`). It's the same while a large `resend` runs: new transfers wait behind the old ones. We count how many events come after their minute was
called complete, keep that number in the manifest, and show it.

**Whose day?** In India, a day begins at 18:30 UTC of the day before. Questions name a time zone, such as `Asia/Kolkata`, and hours and days follow it,
also where clocks change. The default is UTC.

## The questions

All answer `GET` with JSON, for one currency and a time range `from` (included) `to` (excluded).

- **`/v1/flow`**: for each minute, hour or day: the number of transfers, the money moved, and the same for deposits. Windows without any are listed with 0.
- **`/v1/sizes`**: of the transfers, without deposits: number, smallest, median, 90th and 99th percentile, largest. Exact, not estimated, and always an amount that
  really occurred, like `percentile_disc` in PostgreSQL.
- **`/v1/busiest`**: the accounts with the most transfers (sent and received), the most money sent, or the most received, deposits included.
- **`/v1/status`**: version, `complete_until`, files, rows, holes, losses, late events. `/healthz` and `/metrics` as in the other projects.

**One transfer, two events.** Payer and receiver each get one. In `flow` and `sizes`, a transfer is counted at the payer's event, and a deposit, which has only one customer, at the
receiver's. `busiest` asks about accounts, so there each account's own events count.

**Sums can't overflow.** Amounts are 64-bit numbers, and so are NumPy's sums, which wrap around silently. We add the upper and lower halves separately, and put them together in
Python, whose integers have no limit. Totals over 2^53 lose digits in many JSON readers, so money is given as a string of digits *(Claude's call)*.

**One question, one state.** It reads the newest manifest once and uses only its files. If one is already gone because the question took too long, it starts again with
the newest manifest, once.

**Limits** *(Claude's call)*: 1,500 windows, 10 seconds, and 4 questions at once. More get `503`. `sizes` has to hold all amounts in memory, so it takes at most 20
million and says so otherwise.

**Who may ask?** Whoever has the operators' password, sent as in the broker. Without one, `serve` only listens on this machine.

## Tests

- **Counting, broken on purpose:** a simple version, which adds up what comes and reports its position to the broker afterwards, counts twice after a crash. One that saves its
  position before the data loses events. (Recognising repeats alone would hide the first mistake, but never the second.) One that counts by arrival puts a late
  payment into the wrong hour. One that adds up all events counts each transfer double.
- **The format:** Go writes and Python reads: empty files, one row, a full block and one more row, the largest and smallest numbers. A flipped bit anywhere leads to an error.
- **Holes:** thousands of random orders with losses, repeats and resends, compared with a simple set of entries. The same after a restart in the middle.
- **Power cuts:** the simulated disk of the broker's tests, copied, with a cut after every step. What a manifest promised must be there, and nothing twice.
- **Merging while questions run**, on Windows too, where an open file can't be deleted.
- **Questions** against a slow, obvious calculation in plain Python, with random data, time zones and clock changes.
- **The chaos test:** two real ledgers, each with a schema of its own in one database, the real broker, thousands of transfers. `ingest`, the broker and one ledger's sender are killed or stopped again and again, so that ledger's events come late while the other's go on, and everything is sent again once with `api events resend`. Questions run all the time: a minute may show too little, but never
  more than the ledger has, never a damaged file, and a version never gives two results. At the end, every minute, every account's totals and the sizes must match what SQL says about the
  ledger's tables. The test must fail with a position saved too early, with repeats not recognised, with counting by arrival, and with
transfers counted double. Another test exchanges the broker for an empty one.

## Chapters

1. A Question the Ledger Shouldn't Answer: rows, columns, and a first measurement
2. Counted Twice: where to remember the position, and the manifest
3. Holes: repeats, gaps, and an old event that's news
4. A File of Columns: the format, written in Go
5. Small Numbers: distances, steps, and how much space they save
6. Read by Python: NumPy, checksums, and skipping what isn't needed
7. Which Minute Does It Belong To? Late events, and how complete an answer is
8. Too Many Files: merging while others read
9. Three Questions: one transfer with two events, exact percentiles, sums that overflow, and whose day it is
10. Everything Fails at Once: the chaos test, and the comparison with PostgreSQL and DuckDB

## Done when

- Everything above works, and all tests pass, on Windows and on Linux.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- Measured on this laptop, with 10 million events: bytes per event (the broker's size limit, 1 GiB for each partition, may have to be raised for it), events taken in per second, the time from a transfer to the answer, the start of `ingest`, and each question
  against PostgreSQL (with a fitting index) and DuckDB, including where they're better.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

Nothing to set up: the ledger's test database exists. The comparison installs the Python package `duckdb`, only into the project's own folder, and fills a few
gigabytes of disk for a while.

## Left to the builder

File layout and names, the exact bytes of the format, sizes and steps for merging, how `ingest` reports its state to `serve`, metric names, the names of
parameters and fields where they aren't given here, and chapter wording. If measurements show that `flow` is too slow, it may keep the totals of files that it has already added up.
