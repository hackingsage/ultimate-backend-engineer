# Reading

> **Source:** `broker/server.go`, `broker/partition.go`, `broker/server_test.go`, `book/data/broker-bench.txt` · **You'll learn:** offsets
> as bookmarks, waiting for news without asking all the time, "not yet" versus "gone", forgetting old segments, and what a slow reader costs.

The queue handed each job to one worker and deleted it when it was done. The broker deletes nothing because somebody read it. Many programs
read the same partition, each at its own pace, and each one keeps its own bookmark.

## The offset is the bookmark

Every event in a partition has an **offset**: 0, 1, 2, and so on, given by the writer, never reused. A reader asks: "give me partition 2,
from offset 0 on". It gets some events, and a field `next`: the offset to ask for next time.

```text
GET /topics/ledger.entries/partitions/2/events?offset=0
{"events":[{"offset":0,...,"value":{"n":1}},{"offset":1,...,"value":{"n":3}}],"next":2}
```

That's the whole protocol. The broker doesn't know who reads, or how far each reader got. The reader remembers `next`, and that's its
bookmark. Reading again from 0 is just as easy, and that's what makes a log different from a queue: a new program, written next year, can
read every event that's still there, from the start.

`max_bytes` says how much one answer may hold: 1 MiB if you leave it out, 4 MiB at most. The answer always has at least one event if
there is one, even if that event alone is larger. Otherwise a reader with `max_bytes=1` would never get past a big event. It also stops at
the end of a segment, and the reader simply asks again with `next`.

## Waiting for news

A reader that's at the end gets an empty answer. What should it do next?

> [!IMPORTANT]
> **Pause and predict**
>
> Asking again at once is called **busy polling**. A hundred readers, each asking again as soon as they get an empty answer. What does the
> broker do all day?

It answers "nothing new" thousands of times a second, and each answer costs a request, a lock and a look at the disk. Waiting a second
between questions is cheaper, but then every event arrives up to a second late.

The other way round, the broker **pushing** events to readers, is worse in a different way. The broker would have to know every reader, keep
a connection to each one, and decide what to do when one is slow: buffer for it (memory), or drop events (loss).

So the reader asks and the broker *waits before answering*. That's **long polling**. You know it from [Waking Up](../queue/waking.md) in the
queue. The reader adds `wait_ms=10000`: if there's nothing at its offset, the broker holds the request for up to 10 seconds, and answers as
soon as something arrives.

```go
{{#include ../../../broker/server.go:fetch_wait}}
```

First, an offset beyond the end is an error (more below). Then the broker reads. Only if there's nothing, and the reader asked to wait, does it
wait, in `p.wait`:

```go
{{#include ../../../broker/partition.go:read}}
```

`p.news` is a channel that nobody ever sends on. The writer **closes** it each time records are confirmed, and puts a new one in its place
(you saw that in `flush`, in [What "Saved" Means](saved.md)). Closing a channel wakes *everybody* who waits on it, at once. So a thousand
waiting readers cost nothing while nothing happens, and all wake up when something does. Each one checks whether there's now something at
*its* offset, and goes back to waiting if not.

The `select` in `wait` has a second case, `ctx.Done()`. The context ends when the time is up, *or* when the reader hangs up. A reader that
gives up doesn't keep its place among the waiting. `TestGoneReadersDontWait` starts 50 readers that hang up after 50 ms, and checks that none
of them is still counted as waiting afterwards.

### A cap on waiting

`b.waiting` is a channel with room for 1000 tokens (`maxWaiting`). A reader that wants to wait has to put a token in. The `select` with a
`default` case means: if there's no room, don't wait for news. The reader gets an empty answer, but only after up to 200 ms. Our first version
answered at once, and the reviewer pointed out what follows: the reader comes back at once, gets turned away at once, and so on, as fast as
the machine can go. That's busy polling again, the very thing waiting was meant to stop.

Why a cap, when waiting costs so little? Each waiting reader still holds a connection and a goroutine. Without a cap, a program with a bug that
opens ten thousand long polls could use up every connection (there's a limit of 2000, `maxConns`), and then producers couldn't get in.

> [!TIP]
> **Try it**
>
> With the broker running, start a long poll in one window. Partition 0 is where `account-3` lands, and it's empty in a fresh broker:
>
> ```powershell
> $b = "http://127.0.0.1:9001"
> curl.exe -s "$b/topics/ledger.entries/partitions/0/events?offset=0&wait_ms=10000"
> ```
>
> It hangs. Within 10 seconds, in a second window:
>
> ```powershell
> $b = "http://127.0.0.1:9001"
> curl.exe -s "$b/topics/ledger.entries/events" -d '{\"events\":[{\"key\":\"account-3\",\"value\":{\"n\":4}}]}'
> ```
>
> The first window answers at that moment. If you wait too long, it answers `{"events":[],"next":0}` after 10 seconds.

## Beyond the end, and gone

Two kinds of wrong offset get two different answers.

**Beyond the end.** A partition holds offsets 0 to 4, so `next` is 5, and somebody asks for 99:

```text
422 {"code":"beyond_end","detail":"...","next":5}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Offset 99 will exist one day, after 95 more events. Why not just wait for it?

Because a reader can't honestly *have* that offset. Offsets come from `next`, and `next` never points further than one past the end. A reader
that holds 99 got its bookmark from somewhere else: an older broker whose disk was lost, or a bug. If we waited, it would one day get events
95 to 99 and skip everything in between without noticing. So we say no at once, and tell it where the end is. Offset 5 itself, exactly the
end, is fine: that's the normal case of a reader that's up to date, and it waits.

**Gone.** The events were there once, and have been deleted. The answer is `410 Gone`, with the oldest offset that still exists:

```text
410 {"code":"gone","detail":"that offset was deleted","oldest":64}
```

The reader now knows something important: it missed events, and how many. It mustn't just jump to `oldest` and carry on as if nothing
happened. What it does depends on what it's for. A reader that counts money stops and calls for a human, or for the ledger to send the events
again ([The Outbox](outbox.md) has `resend` for that).

`GET /topics/{topic}/partitions/{p}`, without `/events`, tells you both ends at any time: `{"next":5,"oldest":0}`.

## Forgetting

A log that keeps everything fills the disk. So each topic has two limits: an age (7 days if the configuration doesn't say) and a size per
partition (1 GiB). Once a minute, `forgetLoop` asks every partition to forget:

```go
{{#include ../../../broker/partition.go:forget}}
```

Only whole segments go, the oldest first, and never the last one, which the writer is still filling. A segment is too old when its
**newest** record is older than the limit. That way, nothing is deleted before it's as old as the limit. Some records live longer than that,
up to a segment's worth, and that's the safe side.

> [!WARNING]
> **Common mistake: thinking `max_bytes` is exact**
>
> We made a topic with a size limit of 1 MiB, and wrote 66 events of 1 MiB into it. After a minute, the first segment (offsets 0 to 63) was
> gone, and `oldest` was 64. But the partition still had 2 MiB: the last segment is never deleted, and segments are 64 MiB. The limit
> says when old segments *go*, not how big the partition may ever get.

## What a slow reader costs

> [!IMPORTANT]
> **Pause and predict**
>
> One reader is fast, and another one is a week behind. How much memory does the broker spend on the slow one?

None, between its requests. The broker keeps nothing per reader: no buffer, no list, not even its name. The bookmark is in the reader.
When the slow reader asks for offset 1000, the broker finds the position of that offset in the segment's index, and reads from the file at
that position. A slow reader costs a file position, for the moment its request lasts.

Compare that with a broker that pushes: it would have to hold a week of events for the slow reader somewhere, or give up on it.

The operating system helps the fast readers too. What was just written is usually still in its memory (the page cache), so a reader that's
up to date often gets it from there, without waiting for the disk.

There's one cost that we chose, and marked in the code. `read` holds the partition's lock while it reads the file, so a reader that reads
4 MiB makes the writer wait to confirm. That's fine for a handful of readers. The `shortcut:` comment says what to do if many read at once.

## How fast?

`bench read` reads every partition of a topic from the start to the end, one after the other, in requests of up to 4 MiB, with one reader.
The events are the ones that the produce benchmark wrote just before, 100 bytes each, in 4 partitions. Measured on an Intel Core Ultra 9
185H laptop with Windows 11 and an NVMe SSD, with nothing else running, three rounds (`book/data/broker-bench.txt`):

| Round | Events read | Events per second |
|---|---|---|
| 1 | 3,801,117 | 173,260 |
| 2 | 6,363,584 | 124,719 |
| 3 | 10,657,121 | 176,470 |

So about **125,000 to 176,000 events per second** for one reader over HTTP. The second round was clearly slower, and so was the fastest
produce run of that round (517,175 events per second, against 831,800 and 945,675 in the others). We don't know why. Something on the laptop
was slower for a while, which is a reason to measure more than once.

One reader is slower than many producers: 64 producers sending batches of 100 got 517,175 to 945,675 events per second confirmed. A single
reader waits for each answer before it asks again. Readers in a group, one per partition, would read in parallel. We didn't measure that.

> [!NOTE]
> **What could be different**
>
> - **Sending files straight to the network.** Kafka copies from the page cache to the socket without passing the bytes through its own
>   memory (`sendfile`). Ours decodes every record into JSON, which costs much more, and is easy to read with `curl`.
> - **A push protocol with credit.** The reader says "I can take 1000 more", and the broker pushes until that's used up. As fast as
>   pushing, and the reader still sets the pace. That's how AMQP brokers like RabbitMQ work.
> - **Forgetting by key** (compaction): keep only the newest event of every key, forever. Good for "the current state of each account", and a
>   non-goal for us.

## Exercises

1. With the broker running, ask partition 2 for offset 99, then for its `next`, then for `next` with `wait_ms=2000`. What does each answer?
2. In a copy of `broker/`, set `maxWaiting` to 0. Run `go test -run "Wait" -v .` Which test fails, and what does it print?
3. With the default limits, a reader is switched off for 8 days. What happens when it starts again, and what should it do?

<details>
<summary>Solution</summary>

1. With a fresh broker and the three events of the last chapter's *Try it* (partition 2 holds 0 and 1):

   ```powershell
   curl.exe -s -w " %{http_code}`n" "$b/topics/ledger.entries/partitions/2/events?offset=99"
   curl.exe -s "$b/topics/ledger.entries/partitions/2"
   curl.exe -s "$b/topics/ledger.entries/partitions/2/events?offset=2&wait_ms=2000"
   ```

   The first is `422` with `beyond_end` and `"next":2`. The second says `{"next":2,"oldest":0}`. The third waits two seconds and says
   `{"events":[],"next":2}`: offset 2 is the end, and a reader may wait there.

2. `TestWaitingForNews` fails. It prints that after about 200 ms it got `{Events:[] Next:0}`: with no room for anybody, nobody waits for
   news. The reader is only held back for 200 ms, so that it doesn't come back at once, and then gets an empty answer, although the event
   arrived meanwhile. `TestTurnedAwayReadersWait` and `TestGoneReadersDontWait` still pass.

3. Its oldest events are more than 7 days old, so their segments may be gone. If its offset was deleted, it gets `410` with `oldest`. It
   has missed events and must not pretend otherwise: for the ledger's events, stop, and have the ledger send them again with `resend`. If
   its offset is still there (because the segment's newest record is younger), it simply carries on.

</details>
