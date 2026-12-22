# What "Saved" Means

> **Source:** `broker/partition.go`, `broker/fs.go`, `broker/partition_test.go`, `book/data/broker-bench.txt` · **You'll learn:** the
> difference between writing and syncing, disks that confirm too early, one sync for many events, why readers wait for the sync, and what a broker
> that doesn't sync loses.

The broker answers "saved" to the ledger. From then on, the ledger may forget the event. So "saved" has to mean: *whatever happens now, it's there.*
A crash of the broker, a crash of Windows, somebody tripping over the power cable.

That's a stronger promise than it sounds.

## Writing isn't saving

When a program calls `Write` on a file, the data doesn't go to the disk. The operating system copies it into its own memory, the **page cache**,
says "done", and writes it to the disk later, when it suits it. That's what makes writing fast.

> [!IMPORTANT]
> **Pause and predict**
>
> The broker writes an event and crashes a moment later. Is the event lost? And if the power goes off instead?

The crash of the *program* loses nothing. The data is in the operating system's memory, not the program's, and the operating system writes it out
later as usual. The power cut is different: the page cache is memory too, and memory forgets everything when the power goes.

So there's a second call: **sync**. It asks the operating system to write the file's data to the disk *now*, and returns only once the disk says it
has it. On Linux, it's called `fsync`. On Windows, `FlushFileBuffers`. In Go, it's `f.Sync()` on both, and our `file` interface has it:

```go
{{#include ../../../broker/fs.go:fsys}}
```

The broker never uses `os.File` directly. It goes through this small interface. In [Waking Up](waking.md), a test replaces it with a file system
that can lose power.

### The name of a file is data too

On Linux, a new file is an entry in its folder, and the folder is a file of its own. Sync the new file, and its *content* is safe. Its *name* may not
be. After a power cut, the data can be on the disk with no name pointing to it. So after creating a file, you sync its folder too:

```go
{{#include ../../../broker/fs.go:syncdir}}
```

Windows doesn't let a program open a folder to sync it, so there `SyncDir` does nothing. The broker calls it anyway, everywhere it matters, so
that it's correct on Linux.

Does Windows need it? For renaming, yes. `os.Rename` returns before the new name is on the disk, and after a power cut the old file can be
back. The reader groups of [Reader Groups](groups.md) rename a file to save their state, so on Windows we rename with a flag that waits until
the move is on the disk (`MOVEFILE_WRITE_THROUGH`, in `rename_windows.go`). For new and deleted segment files, we rely on NTFS's journal. Our
first version assumed Windows needed nothing at all; the independent review caught that. We haven't pulled a plug to see what NTFS really does.

### Disks that confirm too early

A sync returns when the *disk* says the data is safe. Some disks say that as soon as the data is in their own small memory, before it's really
written. If the power goes at that moment, it's lost, although everybody did everything right.

You've met this before. In [Testing and Load Testing](../api/testing.md), we found that Postgres on Windows, with its default setting, can be
told "safe" too early. Our broker uses the same `FlushFileBuffers` that is supposed to wait for the real thing. But whether a disk keeps its promise
is something that no program can check. That's why the goal of this project says: *on a disk that keeps its promises.*

## A sync takes time

Writing to memory takes microseconds. A sync waits for a device. How long? On this laptop, an Intel Core Ultra 9 185H with an NVMe SSD and Windows 11,
I sent events of 100 bytes, one per request, one request at a time, for 4 seconds, three times. Each request waited about **0.5 ms** in the middle
(the median, p50), sync included, and the broker confirmed **1,522 to 1,971 events per second**.

That's not many. In the same measurements, the ledger with 32 clients made 1,684 to 5,769 transfers per second, and a
transfer can mean two events.

## One sync for many events

Here's the trick. A sync writes *everything* that was written to the file before it. It doesn't cost much more for a hundred records than for one.
So if a hundred producers are waiting, they should share one sync.

Each partition has exactly one goroutine that writes: the **writer**. Producers don't write. They hand their batch to the writer, and wait:

```go
{{#include ../../../broker/partition.go:partition}}
```

```go
{{#include ../../../broker/partition.go:append}}
```

A `request` is one producer's batch, plus a channel `done` that the writer closes when it's finished. The producer waits on it. Look at the comment
about `ctx`: a producer that gives up early may still find its events stored. If it sends them again, a reader sees them twice. That's on purpose. A
duplicate can be made harmless, as you'll see in [At Least Once, Counted Once](once.md). A lost event can't.

And here's the writer:

```go
{{#include ../../../broker/partition.go:writer}}
```

Read `write` slowly. It waits for one request. Then it takes *every other request that's already waiting*, without waiting for more: that's the
`select` with a `default`. It writes all of them in one `Write`, syncs once, and answers all of them.

> [!IMPORTANT]
> **Pause and predict**
>
> Nobody tells the writer how long to collect. It never waits on purpose. So how does it end up with large groups when the broker is busy?

The sync itself is the waiting. While the writer is in `p.sync`, which takes half a millisecond, new producers arrive and queue up on the channel. When
the writer comes back for more, they're all there. When the broker is quiet, each event gets its own sync at once, and nobody waits for a group to
fill. When it's busy, the groups grow by themselves. This idea is often called **group commit**, and databases use it for the same reason.

Two more details. `writeAll` puts each request's batch whole into one segment, so the events of one request stay together and in order. And if a
write or a sync fails, the writer fails every request from then on: it no longer knows what's in the file. Starting the broker again repairs it, as
the next chapter shows.

A test checks that the sharing really happens. It makes each sync slow, like a disk, and sends 200 appends at once:

```go
{{#include ../../../broker/partition_test.go:test_group_commit}}
```

## Readers see only what's synced

Look at `flush` again. Records become visible to readers only in the locked part at the end, after `p.sync` returned. Before that, `s.size` and
`s.next` don't include them, and `read` never looks past `s.size`.

> [!IMPORTANT]
> **Pause and predict**
>
> The record is in the file already, after `Write`. Why not let readers have it a little earlier? What could go wrong?

The webhook sender reads the event "Ada paid 25 rupees", and tells the shop. Then the power goes off before the sync. The event is gone. The ledger was
never told "saved", so it sends the event again later, and that's fine. But the broker, after the restart, gives offset 7 to whatever arrives next. The
webhook sender has already seen *an* offset 7, believes it's done with it, and goes on at 8. A reader must only ever see what can't disappear.

```go
{{#include ../../../broker/partition_test.go:test_readers_wait_for_sync}}
```

The test stops the writer in the middle of its sync, and checks that a reader sees nothing, and that a waiting reader isn't woken. Only after the
sync does the record appear.

## What it bought us

The benchmark in `broker/cmd/bench` sends events of 100 bytes to a topic with 4 partitions, in 4-second runs. *Concurrency* is how many requests are
in flight at once, and *batch* how many events each request carries. Every request is answered only after its events are synced. Same laptop as
above, with nothing else running, three rounds; the full results are in `book/data/broker-bench.txt`.

| | 1 request in flight | 64 requests in flight |
|---|---|---|
| batch of 1 | 1,522 to 1,971 events/s, p50 0.5 ms | 25,532 to 34,438 events/s, p50 1.7 to 2.3 ms |
| batch of 100 | 91,300 to 93,125 events/s, p50 1.0 ms | 517,175 to 945,675 events/s, p50 6.4 to 11.3 ms |

Sixty-four producers sending one event each get 15 to 17 times as many events through as one producer, round by round. That's group commit: they share syncs. A
producer that sends 100 events per request does even better on its own, because it does the grouping itself.

What got slower: the wait for each answer. With 64 requests in flight, the median went from 0.5 ms to about 2 ms, and with batches of 100 on top,
to 6.4 to 11.3 ms, with a p99 of up to 29.5 ms. A request waits for the sync that's running, then for its own. And the fastest setting was also the
least steady: one round of it reached barely more than half of another, and I don't know why.

## Version C

Remember choice C from the first chapter: confirm once the event is in memory. It's the same code with one line different. The `sync` field of the
partition is there for exactly this: a test replaces it with a function that does nothing.

```go
{{#include ../../../broker/partition_test.go:test_version_c}}
```

`powerCuts` is the power-cut test of the next chapter: producers send events, and the power goes off at random moments. In version C, the test
counts confirmed events that are missing afterwards. On my laptop, four runs of it lost **3,374 to 3,385** confirmed records in 50 stories each:

```powershell
go test -count=1 -run WithoutSync -v .
```

Every one of those is an event that a producer was told is saved. The real broker, with its syncs, loses none in a thousand stories.

> [!WARNING]
> **Common mistake: "flush" that isn't a sync**
>
> Many libraries have a method called `Flush`. Go's `bufio.Writer.Flush` hands its buffer to the operating system, with a `Write`. That's the
> page cache, not the disk. The word is the same, the promise isn't. When you read "flushed" in somebody's documentation, find out where to.

> [!NOTE]
> **What could be different**
>
> - **Copies instead of syncs.** Kafka, by default, doesn't sync each write at all. It confirms once several machines have the event in memory,
>   and bets that they won't all lose power at once. That's choice B with a different meaning of "safe".
> - **Syncing only the data.** On Linux, `fdatasync` skips the file's metadata, such as the time it was changed, and can be faster.
> - **Waiting a little on purpose.** Some systems wait a millisecond before syncing, to collect a bigger group. Ours never waits on purpose. It
>   would only help if syncs were very cheap compared with the pause.

> [!TIP]
> **Try it**
>
> Start the broker with `go run . serve dev.json`. In a second terminal, in the `broker` folder:
>
> ```powershell
> go run ./cmd/bench produce -topic ledger.entries -concurrency 1 -batch 1 -duration 4s
> go run ./cmd/bench produce -topic ledger.entries -concurrency 64 -batch 1 -duration 4s
> ```
>
> Your numbers will be different. Close everything else first, and run each at least three times. Afterwards, delete the `data` folder: the benchmark
> leaves a lot of events in it.

## Exercises

1. In `write`, make the writer take only one request per round: delete the `case r := <-p.requests:` line in the inner `select`, and the
   `reqs = append(reqs, r)` under it. Run `go test -run OneSync .` What does it say?
2. In `flush`, make the records visible *before* the sync: move the locked part (with `s.add` and `close(p.news)`) above `p.sync`, and unlock with
   `p.mu.Unlock()` instead of `defer`. Which test fails?
3. In `newSegment`, delete the call to `SyncDir`. Run `go test -run PowerCuts .` On Windows, `SyncDir` does nothing anyway. So why does a test
   fail?

<details>
<summary><b>Solution hints</b></summary>

1. "200 appends took 200 syncs". Every append now waits for its own sync, one after the other.
2. `TestReadersSeeOnlySyncedRecords`: "a reader saw 1 records before the sync". If you kept the `defer` instead, the test would hang: the
   writer would hold the lock during the sync, and the reader would wait for it forever.
3. The test doesn't use Windows. It uses the simulated file system of the next chapter, which behaves like Linux: a name that wasn't synced may
   vanish in a power cut. When I tried it, it said "seed 0: 4 confirmed records were lost": a whole new segment disappeared, with confirmed events
   in it. A broker that's only correct on the machine you happen to test on isn't correct.

</details>
