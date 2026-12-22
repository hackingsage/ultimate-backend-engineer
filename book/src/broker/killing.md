# Killing Everything

> **Source:** `broker/chaos_test.go`, `book/data/broker-bench.txt` · **You'll learn:** a chaos test with five real programs, what it can
> check when nothing is predictable, a bug that it first missed, and what this broker still can't do.

Every promise of this part has its own small test: power cuts in the middle of a record, a reader that freezes, a sender frozen during a
`resend`. Each test breaks one thing. Now we break all of them, at once, with real programs.

## The cast

```go
{{#include ../../../broker/chaos_test.go:chaos}}
```

Everything in it is a real, separate program, built from the source at the start of the test: the broker, and two ledgers that both send
their events to it. Three readers in one group, `balances`, run inside the test, with the reader from the [last chapter](once.md). They
all share one `balances`, the way readers in a real group would share one database.

Twelve goroutines make transfers between thirty accounts, as fast as they can. `keep` sends each request to one ledger,
and if there's no answer, to the other one, with the same `Idempotency-Key`. A ledger that dies mid-request is just "try again", as in
[Part I](../api/idempotency.md). A transfer refused for lack of money is fine: it's counted and forgotten.

Meanwhile, every 0.8 to 1.6 seconds, something dies. A kill is `Process.Kill`: no warning, no cleanup, no chance to finish a write.
There are five kinds of rounds, three of each:

- **broker**: killed, and started again a moment later on the same folder. Its storage must come back with every confirmed event
  ([Waking Up](waking.md)).
- **ledger**: one of the two. Its sender may die in the middle of a batch, and its transfers in the middle of a transaction.
- **reader**: one of the three is stopped, and a new member with a new name joins. The group has to move its partitions, and the old one
  never says goodbye.
- **readers away**: all three stop for one and a half seconds, then come back. Meanwhile the events pile up in every partition.
- **all at once**: the broker, a ledger and a reader, together.

> [!IMPORTANT]
> **Pause and predict**
>
> We can't know which transfers succeed, which events arrive twice, or when anything dies. So what can the test check at the end?

The same kind of thing as in [the queue's chaos test](../queue/chaos.md): **invariants**, facts that must hold however we got there. When
the killing is over, the test waits until the outbox is empty and the readers know the last entry of every account (`caughtUp`). Then:

- **No reader saw a gap.** Not one event out of order, not one missing.
- **Every account's balance, as the readers summed it up, is exactly the ledger's balance.** Not roughly. Exactly.
- Along the way, each event's `balance_after` matched the reader's running sum.
- And at the very end, the ledger's own `reconcile` must still find that the books balance.

That second check is the whole part in one line. It can only hold if no event was lost, none was counted twice, and each account's events
arrived in order. It doesn't care how.

## What a run looks like

I ran it three times, one after the other, on the same laptop as before, an Intel Core Ultra 9 185H with Windows 11. Each time, the test
said something like this (run 1):

```text
map[all at once:3 broker:3 ledger:3 reader:3 readers away:3]; 54821 transfers, 1075 refused; readers applied 109672 events and skipped 21118 duplicates
109672 entries added to the outbox
```

| | Slowest to fastest, three runs |
|---|---|
| Transfers made | 30,024 to 54,821 |
| Refused (not enough money) | 331 to 1,075 |
| Events applied | 60,078 to 109,672 |
| Duplicates skipped | 13,475 to 21,118 |
| Duplicates, per event applied | 19 to 29 percent |
| How long the test took | 44.7 to 60.4 seconds |

All three passed. The run with the most transfers was the quickest. The laptop wasn't kept quiet for this: it's a correctness test, not a
load test, so don't read speed into it. The raw lines are in `book/data/broker-bench.txt`.

> [!IMPORTANT]
> **Pause and predict**
>
> In run 1, 54,821 transfers produced 109,672 events. Where does that number come from?

Two entries per transfer, one for each account: 109,642. Plus the thirty deposits at the start, which have one customer's entry each, since
the other side is a system account. 109,642 + 30 = 109,672. Every run adds up the same way.

Look at the duplicates too. Around a fifth or more of all events were read a second time. If the test had none, it wouldn't prove that
the rule works, only that nothing went wrong. Like the queue's chaos test, it has to *see* the dangerous thing happen.

## Losing the disk

After the main part, the test does the worst thing that can happen to this broker:

```go
{{#include ../../../broker/chaos_test.go:lost_disk}}
```

It kills the broker and deletes its data folder. Then it follows the order from the last chapter: the readers have stopped already,
`resend` runs while there's no broker, the broker starts again with an empty disk, and a new reader starts over from nothing. It must end
up with exactly the ledger's balances again.

In each of the three runs, `resend` added as many entries as the readers had applied before: 60,078 to 109,672. Every entry of every
customer, back into the outbox, and through a new broker. And the new reader knew every balance.

## The bug that it missed

A chaos test is only worth something if it fails when the code is wrong. So, as in every part, I put bugs in and ran it.

The most important one: a broker that ignores the key, and puts each event into a random partition. One account's events then end up in
all four partitions, and the promise of order is gone.

An earlier version of this test **passed** with that bug, twice.

> [!IMPORTANT]
> **Pause and predict**
>
> How can a reader get one account's events from four partitions, and still see them in the right order?

By keeping right up. A reader that's always waiting at the end of every partition reads each event a moment after it's saved, in roughly
the order they were saved, whichever partition it went to. The disorder is there, on disk, but nobody reads it in a way that shows it.

It shows when a reader is **behind**. Then it goes round its partitions and reads a whole backlog from each: everything waiting in
partition 0, then everything in partition 1. Entry 9, saved in partition 0, comes before entry 8, saved in partition 1. Gap.

So the test got the **readers away** round: all readers stop for a while, and come back to a backlog in every partition. With it, the bug
fails the test at once, with a page full of lines like:

```text
the readers: account 01a29bdf-…: entry 83 follows 66, but we last saw 18
```

While writing this chapter, I tried it again. With random partitions, the test failed, as it should. Then I also took the readers-away
round out, to see the old miss. The bug was *still* caught, two runs out of two. Probably other parts of the test leave readers behind too now:
the readers start after the deposits, a replacement starts from the last committed progress, and "all at once" stops one. We keep the round anyway. It's the one that aims at the bug, and the others only
hit it by luck. As the queue's chapter said: for what you did think of, don't leave it to chance.

And one more lesson. My first attempt at that sabotage picked the partition from the clock, `time.Now().UnixNano() % 4`. The test
**passed**. Probably the clock moves in steps that are coarse compared to one request, so all events of a batch got the same partition,
and the disorder was too small to hit. With real random numbers, it failed. A sabotage that doesn't break anything proves nothing about the
test. Check that your bug is really a bug.

> [!WARNING]
> **Common mistake: a chaos test that only checks "no errors"**
>
> Our first instinct is to check that every request worked. But the whole point is that requests *fail*, all the time, during the test.
> Check the end state against the truth (here, the ledger's own balances), not the absence of errors along the way.

> [!NOTE]
> **What could be different**
>
> - **Slow readers on purpose.** Instead of stopping readers, make one of them sleep between batches, so that it's always a little behind.
>   It would test the same thing more gently, all the time.
> - **Break the network, not the programs.** As in the queue's chapter: delays and lost answers between ledger and broker would make case 2
>   from the last chapter, the late answer, far more common.
> - **A real power cut.** Killing a process doesn't lose what's in the operating system's cache: the data is still written. The broker's
>   power-cut tests simulate that with a fake file system. On real hardware, only pulling the plug, many times, would tell.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -count=1 -run TestChaos -v .
> ```
>
> (In the `broker` folder.) It takes about a minute. It builds `../api` too. Don't run it next to the ledger's whole test suite: together
> they need more connections than Postgres allows by default.

## Where we stand

What the broker can do: keep what it confirmed through crashes and power cuts, keep one key's events in order, let groups of readers share
the work, and survive a reader that wakes up after its partitions were given away. With the outbox, the ledger's events reach it, even
when the broker is down for a while, and a reader can count each one exactly once.

What it can't do:

- **It keeps one copy.** A dead disk loses everything on it. For the ledger's events, `resend` softens that, but it needs the steps from the
  last chapter, by hand, and readers have to start over. Anything that isn't rebuilt from a database somewhere is simply gone.
- **While it's down, everybody waits.** The ledger goes on, but no events go out, and readers read nothing.
- No order across partitions, no changing the number of partitions, no encryption: it belongs on a private network.

Several machines that lose nothing when one dies is what [project 9](../start/big-picture.md) is about. Before that, two later parts read
from this broker: **webhook delivery** (project 7) turns the ledger's events into calls to customers' servers, and **real-time analytics**
(project 8) sums them up as they arrive. Python does most of that work, and both will use the rule from the last chapter, because both will get
duplicates.

## Exercises

1. In `broker/server.go`, make `produce` ignore the key: replace `partitionOf(e.Key, len(ps))` with `rand.IntN(len(ps))` (import
   `math/rand/v2`). Run the chaos test. What does it say?
2. Why does `caughtUp` return as soon as there's a gap, instead of waiting for the full 60 seconds?
3. The test kills programs, but the readers live inside the test, as goroutines. What kind of failure of a real reader process does
   `readers[n].stop()` *not* cover?

<details>
<summary>Solution</summary>

1. It fails, with many lines like *"the readers: account …: entry 61 follows 60, but we last saw 0"*. One
   account's events are in several partitions, and a reader that's behind reads them in the wrong order. (Do it in a copy, and put
   `partitionOf` back.)
2. Once a reader has seen a gap, it never moves past it for that account, so waiting can't help. Returning early makes a broken run fail
   in seconds, and `check` reports the gaps.
3. `stop` cancels the context, so the reader's requests end cleanly and its connections close at once. A real process can also *freeze*,
   in a long pause or a stuck machine, and come back later still believing it owns its partitions. That case has its own test in
   [Reader Groups](groups.md): a frozen member that wakes up can't commit.

</details>
