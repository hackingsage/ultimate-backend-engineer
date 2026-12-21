# Cutting Cables

> **Source:** `cache/takeover_test.go`, `cache/cluster_test.go`, `book/data/cache-bench.txt` · **You'll learn:** testing real nodes, what to check when
> you can't know what's right, a bug that only a measurement found, and what a million commands per second depend on.

The election has survived a hundred thousand simulated disasters. That was the *rule*. Now for the *program*: real connections, real copies, real goroutines, and all the code in between.

## Wires that you can cut

The nodes in our tests are connected by small relays. When one is "cut", nothing gets through any more, and *nobody is told*. The connections stay open, just as they do when somebody pulls a real cable. And when it's mended, whatever was on its way still arrives, late.

```go
{{#include ../../../cache/takeover_test.go:cut_off}}
```

This test is the whole part in one page. The leader is cut off. It changes something alone, because it can't know yet. A second later, it falls silent by itself. The others choose a new leader. The cable is mended, and the old one takes on the new state. And at the very end comes the nastiest question: when the old one leads *again*, has it really forgotten what it did alone?

That last part was added later. We had put a bug in, in which a returning node kept its old data, and all tests stayed green.

## Chaos

```go
{{#include ../../../cache/takeover_test.go:chaos}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Clients count with `INCR` while leaders come and go. We've said openly that the last changes can be lost. So we *can't* check that the count is right. What can we check?

That there was never more than **one** in charge. Each node notes when it answered, for which shard, and in which epoch. In the end we sort all these notes by time. The epoch may only ever go up. If node B answers in epoch 5, and then node A still answers in epoch 4, there were two leaders, and the test fails.

In a typical run, there are 4 or 5 takeovers and several hundred thousand answers. Without the lease, or without votes, it fails every time.

## The bug that only a stopwatch found

All tests were green: the simulation, the cluster, the chaos. Then I measured how long a takeover takes. Five times I killed the leader:

```text
2457 ms   (1485 were refused)
   5 ms   (3095 were refused)
1899 ms   (1709 were refused)
2403 ms   (1579 were refused)
1976 ms   (1208 were refused)
```

> [!IMPORTANT]
> **Pause and predict**
>
> The second line looks wonderful: 5 milliseconds! Look at the other number in that line. What really happened?

*Nobody ever answered again.* My tool measured the pause between two answers, and after the crash there was no second one. The best number in the list was the worst result.

Behind it was a real bug. The connections between the nodes noticed that the other side was dead only when they next *wrote* something. The first message after that disappeared without a trace. For the leader that didn't matter, since it greets five times per second. But the third node, the one that only votes, may have had nothing to say for minutes. The first thing that it ever wrote again was its **vote**. The vote was lost. A new round, another vote, lost again.

The simulation couldn't find it. It has no connections, only messages. The chaos test could have, but it always had enough traffic. I'd like you to take two things from this. A model is only as good as what it leaves out. And look at *all* the numbers, above all when one is too good.

Now a test makes a connection go quiet, lets the other side restart, and checks that the very first message arrives.

## How long is the pause?

With the bug fixed, I killed the leader eight times: **1.93 to 2.45 seconds** without an answer, with a median of 2.12.

That's just what the design says: 2 seconds of patience, and a bit of chance. We could make it shorter, with less patience. Then a short hiccup would cost you a leader. It's the same trade as with the leases of the job queue, and it won't be the last time.

What did the *ledger* notice? With 16 clients, one of the three nodes was killed in the middle, three times. Not one of 275,681 requests failed, and the slowest took 69 ms. It simply asked Postgres.

## Three quarters of a million commands

| Commands per second, 100-byte values | At the leader | At another node |
|---|---|---|
| `GET`, 1 client | 13,673 | 8,783 |
| `GET`, 32 clients | 90,425 | 37,716 |
| `SET`, 32 clients | 62,752 | 34,013 |
| `GET`, 32 clients, 100 commands per trip | **749,183** | 72,370 |
| `SET`, 32 clients, 100 commands per trip | 441,430 | 60,678 |

(Medians of three rounds. The spread is large: the fastest round of one client was nearly twice as fast as the slowest. It's all in the raw data.)

> [!IMPORTANT]
> **Pause and predict**
>
> Same node, same store, same command. Why are there eight times as many with 100 commands per trip?

Because the *work* was never the problem. Finding a value in a map takes well under a microsecond. The rest is the trip: waking up a program, copying a few bytes, waiting for the next message. If 100 questions share a trip, that cost is divided by 100. It's the same lesson as in the ledger and in the queue. Count the trips.

And why is the other node so much slower, especially then? It takes your 100 commands and passes them to the leader **one at a time**. Any node can be asked, and that's comfortable. If you want speed, ask the right one.

> [!WARNING]
> **Common mistake: "750,000 per second" on a slide**
>
> The number is true. It's true for 32 clients, tiny values, one single key, 100 commands per trip, and no network, because everything ran on one laptop. Take any of that away, and it's a different number. When you read one like it, ask for the small print. When you write one, add it.

An earlier version of our cache even managed 1.1 million. Then a reviewer found a tiny gap: a leader could stand still between "am I in charge?" and the change itself, and afterwards write into the *new* leader's data. Now a lock is held across both, and that costs speed. We took the slower number.

> [!NOTE]
> **What could be different**
>
> - **Clients that know the ring** would ask the right node directly. Ours don't, to keep them simple, and pay for it with the right-hand column.
> - **[Jepsen](https://jepsen.io)** is a famous project that does what our chaos test does, to the databases of the world, and publishes what it finds. Its reports are excellent reading, and a good cure for believing advertisements.

> [!TIP]
> **Try it**
>
> With the three nodes from [Shared Limits](shared.md) running, watch a takeover. Which node leads?
>
> ```powershell
> go run . cli 127.0.0.1:7001 SET kept "here"
> foreach ($port in 7001, 7002, 7003) { (go run . cli 127.0.0.1:$port INFO) -match "role=leader" }
> ```
>
> One line says `keys=1`: its `leader=` is the node that has our key. Stop *that* node with Ctrl+C, wait three seconds, and ask one of the
> others. If it was `c`, take 7002 here:
>
> ```powershell
> go run . cli 127.0.0.1:7003 GET kept
> (go run . cli 127.0.0.1:7003 INFO) -match "shard"
> ```
>
> The epoch has gone up, and there's a new leader. Then start the old one again, and see which role it gets.

## What you've built

1. **What if it happens twice?** Epochs. Every leader has a number, and messages from old ones don't count.
2. **What if two happen at once?** A majority. There can't be two of them.
3. **What if it stops halfway?** The copy takes over, and asks itself whether its data is any good.
4. **How would I know?** `INFO` says who leads, in which epoch, and whether the copies are up to date.

And one more, which is new: **what if I can't be sure?** Then say nothing. A leader that can't reach a majority stops, although it's perfectly healthy. It's the hardest thing to teach to a program, and perhaps to people.

We've deliberately allowed one thing: the last changes before a crash can be lost. For a cache, that's fine. The next project is a message broker, and there it isn't.

## Exercises

1. In `peers.go`, remove the case `<-gone`, and run `go test -run FirstMessage -timeout 20s .` Then run the chaos test. Which of them notices?
2. Kill *two* of the three nodes and ask the last one. What does it say, and why is that right?
3. Suppose that the cache had to keep everything that it confirmed, as our ledger does. What would have to change, and what would it cost?

<details>
<summary><b>Solution hints</b></summary>

1. The first one hangs until its time is up. The chaos test stays green, most of the time. Both are needed.
2. That nobody is in charge of the key, or that the node in charge didn't answer. It can't know whether the other two are dead, or have just elected somebody.
3. The leader would have to wait until a majority has the change *on disk*, before it says "OK". Every change would cost at least a trip to another node and a write there. And a copy could only be elected if it has everything. That's Raft, and it's our ninth project.

</details>
