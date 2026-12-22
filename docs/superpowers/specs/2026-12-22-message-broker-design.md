# Project 5, the message broker: design

Status: draft, waiting for Arul's approval.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

A log of events on disk that many programs can read, each at its own pace, and read again later. The queue hands a job to one worker and
forgets it. The broker keeps every event, in order, until it's old.

It teaches what "saved" really means, how to repair a file that a crash cut in half, reading in groups, and the oldest trap of event systems:
the database and the broker disagree about what happened.

It carries the ledger's events. Webhooks (project 7) and analytics (project 8) will read them.

**Decided by Arul:** Go, and an event is confirmed once it's safely on the disk of a single broker. The rest is Claude's proposal.

### Goals

- **A confirmed event survives** a crash of the broker, and a power cut, on a disk that keeps its promises.
- **No event of the ledger is ever missing**, whatever dies when. Duplicates are allowed, and a reader can still count each event once.
- **Events of one account arrive in the order they happened.**
- The ledger goes on making transfers while the broker is down, and catches up afterwards.

### Non-goals

- Copies on other machines. A dead disk loses its events. The ledger can send its events again, which softens that. Project 9 is where several
  machines lose nothing.
- Being Kafka: not its protocol, no transactions, no compaction, no changing the number of partitions of a topic.
- Order across accounts, or across partitions.
- Encryption. The broker belongs on a private network, and the book says so.

### What would make it a failure

- An event that was confirmed and is gone afterwards, without a broken disk.
- A transfer whose events never arrive.
- A reader that was frozen, and on waking up overwrites the progress of the one that took over its work.
- A half-written file that makes the broker refuse to start, or that it reads as an event.

## Approaches

When is an event confirmed?

| | Trade-off | |
|---|---|---|
| A. When it's on the disk of one broker | Survives crashes and power cuts. While the broker is down, everybody waits; a dead disk loses events | **Picked by Arul** |
| B. When two of three brokers have it on disk | Also survives a dead machine. Much larger, and its hard part is leaders and voting, which project 4 taught and project 9 does properly | |
| C. When it's in memory | Simplest and fastest. A power cut loses confirmed events | Built as a demonstration that fails |

## The broker

`broker/`, one program: `broker serve config.json`, plus `broker cli` for producing and reading by hand. Only the standard library.

**Speaks HTTP with JSON** *(Claude's call)*. Python (projects 7 and 8) needs nothing but its standard library to use it, and you can try it with
`curl`. A binary protocol would be faster. The book measures what HTTP costs, and says so.

- `POST /topics/{topic}/events`: a batch of events, each with a key and a value. The answer, with each event's partition and offset, comes only once
  all of them are on disk.
- `GET /topics/{topic}/partitions/{p}?offset=…`: events from that offset on, up to a size limit. If there's nothing new, it waits up to a few
  seconds for something to arrive (long polling).
- Groups: join, leave, heartbeat, commit progress, read progress (below).
- `/healthz` and `/metrics`, as in the earlier projects.

**Topics** are in the configuration file, each with its number of partitions. Changing them means a restart. An event's partition comes from a hash
of its key, so events with the same key always land in the same partition, in the order they were confirmed.

**Access:** two passwords, one for writing and one for reading. Without them, the broker listens only on its own machine.

## On disk

Each partition is a folder of **segment files** of up to 64 MiB. A record is its length, a checksum, its offset, the time, the key and the value.
Each segment has an index from offset to position, so that a reader can start anywhere quickly. The index can always be rebuilt from the segment.

**What "saved" means.** Writing to a file only hands the data to the operating system. It reaches the disk with `fsync` (on Windows,
`FlushFileBuffers`). A new file also needs its folder synced on Linux, or its name can be lost. The book says that some disks confirm before
the data is really safe, and that we can't fix that.

**One wait for many events.** A sync takes milliseconds. So each partition has one writer that collects whatever arrived while it was syncing,
writes it, syncs once, and only then answers all those producers.

**What a crash may do** *(Claude's call)*: whatever was synced is intact. Of what wasn't, any part may be written, missing or garbage, in any
order: disks don't promise to write pages in the order we gave them.

**Waking up after a crash.** The broker checks the last segment of each partition from the start. At the first record whose length or checksum
doesn't fit, it cuts the file, **even if intact records follow**. That's safe: a sync covers everything written before it, so if this record
wasn't synced, nothing after it was, and nothing after it was confirmed. It logs how much it cut. A new segment is only started after the old
one is synced, so damage in any *earlier* segment can't be a crash. The broker refuses that partition and says where, instead of skipping events
silently.

**Append order:** the events of one request that go to the same partition are written together, in the order of the request.

**Forgetting.** Whole segments are deleted when they're older than the topic's age limit (7 days by default) or the partition is larger than its
size limit. A reader that asks for an offset that's gone gets an error with the oldest offset that still exists.

**Limits:** an event up to 1 MiB, a batch up to 4 MiB, a cap on connections, and on how many readers may wait at once. A reader that reads slowly
costs a file position, not memory.

## Reading in groups

Readers that do the same work form a **group**, and share a topic's partitions: each partition belongs to one member at a time.

- A member joins and gets its partitions, and a **generation** number that goes up whenever the members change.
- It sends a heartbeat every few seconds. If it's silent for 10 seconds, it's out, and its partitions go to the others.
- It commits its progress per partition, as the next offset to read. A commit with an old generation, or for a partition it no longer owns, is
  refused. **That's what stops a frozen reader**: when it wakes up, its commit fails, and it has to join again.
- Progress **and the generation** are stored on the broker's disk, synced before they're confirmed. A generation must never repeat, not even
  after a restart: otherwise a reader frozen at generation 5 could commit again once a new count reached 5.

What a group gives is **at least once**: a reader that dies after its work and before its commit does that work again. A reader that wants each
event counted **once** keeps its own progress together with its results, in one transaction, or uses the sequence numbers below. The book shows
both.

## The ledger's events

**The trap.** If the ledger saves a transfer and *then* tells the broker, a crash in between loses the event, and telling the broker first can
announce a transfer that then fails. So the ledger never talks to the broker inside a request.

**The outbox.** `postTransfer` adds a row to a new table, `outbox`, in the same transaction as the transfer: one row per entry of a customer's
account. A background task in the ledger sends what's in the outbox to the broker, and deletes those rows once the broker has confirmed them.

**The bug we build first:** reading entries "after the last id I sent". Postgres can make entry 8 visible after entry 9, and then 8 is never
sent. Part I's book [already announced this](../../../book/src/api/api-design.md). The outbox can't have the bug: it doesn't remember a position, it
sends whatever is still in the table.

**Order per account.** The account's id is the event's key, so its events share a partition. Two transfers on one account can't overlap,
because `postTransfer` locks the account. So an account's entry ids grow in the order they happened. The task sends in id order, and never sends
one account's rows in two requests at the same time.

**Duplicates.** If the ledger dies after the broker confirmed and before it deleted the rows, it sends them again. With several ledgers, two
tasks can send the same rows. Each event carries its entry id, which grows for each account. **A reader ignores an event whose entry id isn't
higher than the last one it applied for that account.** That makes duplicates harmless, even a late one.

The same rule would also silently drop an event that arrives *after* a later one, which must never happen. So each event also carries the
previous entry id of its account. A reader that sees a gap stops and says so, instead of skipping. Missing events then can't go unnoticed.

**An event** is JSON: entry id, account, transfer, kind, signed amount, currency, the balance afterwards, the other account, and the time. The
memo stays out: it's free text that people write, and nobody who reads events needs it.

**Always written, sent optionally** *(Claude's call)*. Every ledger fills the outbox, always, through a new migration. A setting per process
would lose the events of a ledger that lacks it, without anybody noticing. Only the sending task needs `BROKER_URL`. Rows that are older than 7
days are deleted by the ledger's existing cleanup, so a ledger without a broker doesn't grow forever; those events can be sent again (below).
While the broker is away, transfers go on and the outbox grows. A metric shows how far behind it is.

**Sending again.** `api events resend --since …` puts the entries since that time back into the outbox. Entries are never deleted, so
nothing is too old. That's the answer to a lost broker disk, and to a reader that wants to start over. It must never let a newer event of an
account reach the broker before an older one. So it takes the lock that the sending tasks hold while they send, and adds the rows while
nobody sends; afterwards they go out in id order with everything else. For a lost disk, the book gives the order: readers stop, `resend`
runs, the new broker starts, readers start over. A test checks that a reader then has every event.

## Tests

- **Power cuts, simulated.** The storage writes through a small file interface. A test version keeps only what was synced, plus a random
  part of what wasn't, cut anywhere, even in the middle of a record. After every such cut, at every point of a run, the broker must start, must
  have every confirmed event, and must never show half a record.
- **Version C fails that test**: the same storage without syncing loses confirmed events.
- **Damage in the middle** is reported, not skipped.
- **Groups:** a member that freezes and wakes up after its partitions were moved can't commit. Members that come and go share the partitions,
  and every partition has exactly one owner.
- **The outbox:** the "after the last id" version loses events under many parallel transfers; the outbox doesn't.
- **Sending again:** after a lost broker disk, following the book's order, a reader that starts over has every event.
- **The chaos test:** thousands of transfers through several ledgers, while the test kills the broker, the ledgers and the readers again and
  again. At the end, a reader that applies the events by the rule above must hold exactly the ledger's balance for every customer's account. (System accounts have no events.)
- The chaos tests of the earlier projects must still pass, with events switched on.

## Chapters

1. A Log, Not a Queue: what a broker is for, and how it differs from project 2
2. Appending: segments, records, checksums and offsets
3. What "Saved" Means: `fsync`, disks that lie, one sync for many events, and version C
4. Waking Up: repairing the end of a file, and power cuts in a test
5. Keys and Partitions: order where it matters, and only there
6. Reading: offsets, waiting for news, forgetting old segments
7. Reader Groups: sharing partitions, and a reader that wakes up too late
8. The Outbox: two places that must agree, and the bug that loses entry 8
9. At Least Once, Counted Once: duplicates and how to make them harmless
10. Killing Everything: the chaos test, and measured results

## Done when

- Everything above works, and all tests pass with the race detector, with events on and off.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- Measured on this laptop: events per second confirmed with one sync per event and with one per batch, how many a reader gets per second,
  what the outbox costs the ledger's transfers per second, and how long a transfer takes to reach a reader.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

Nothing to install. The ledger's test database gets a new table through a new migration.

## Left to the builder

File layout, record format and checksum, index format, how partitions are assigned within a group, URL and field names, metric names, the
sizes of batches, and chapter wording.
