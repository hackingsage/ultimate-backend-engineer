# Pulling Plugs

> **Source:** `gateway/chaos_test.go`, `book/data/gateway-bench.txt` · **You'll learn:** breaking things in ways a crash can't, aiming a
> random test, what a gateway costs, and why three copies weren't faster than one.

Part II ended with a test that killed programs at random. A gateway deserves worse.

## Ways to be broken

Killing a program is almost friendly: its connections break, and everybody knows. So we put a small **relay** between the gateway and each ledger, and it can do two nastier things:

```go
{{#include ../../../gateway/chaos_test.go:relay}}
```

- **Frozen:** nothing gets through, in either direction, and no connection breaks.
- **Mute:** requests get through, and answers don't. The ledger does its work, and nobody hears of it. It's the worst case for anybody who wants to try again, because the work *has been done*.

## The test

```go
{{#include ../../../gateway/chaos_test.go:chaos}}
```

There are three kinds of requests, with three different promises. Reads and payments with a key must **always** work, whatever happens to one or two of the copies. Opening an account, without a key, may fail. But it may never happen twice, and if the gateway isn't sure, it has to say so.

## Aiming, again

I put five different bugs into the gateway, to see whether this test would notice. Two got away. One of them was the worst: *retry everything*, whether it's safe or not.

> [!IMPORTANT]
> **Pause and predict**
>
> With that bug, accounts should be opened twice, and the test opens about a thousand accounts. Why did it never happen?

Opening an account takes about a millisecond. At the moment when a copy went mute, none was ever on its way there. And right afterwards, the waiting requests piled up at the mute copy, so the [balancer](balancing.md) sent new ones elsewhere. The gateway was protecting itself from my test.

So I helped chance along. Right after a copy goes mute, the test now sends 20 of these requests at once. That caught the bug in two runs out of three. In the third, the copy that went mute was still being avoided from the round before. So each round now waits until all three copies are in use. Since then: four out of four.

The last check in the test makes sure that it stays that way. If no unsafe request was ever caught in a failure, the test fails, because then it has proved nothing.

(The other bug that got away was a gateway without health checks. With this much traffic, the circuit breaker does their job. It's a case for a small test of its own.)

## What it costs

Each request now makes an extra stop. The table shows the slowest to the fastest of three rounds, on the same laptop as always, with the ledgers, the gateway, the database and the load generator all running on it. The rate limits were set so high that they never mattered. With the normal ones, the load generator would mostly measure 429s.

| | Straight to one ledger | Through the gateway, 1 copy |
|---|---|---|
| reads/s, 1 client | 2,953 to 3,462 | 1,652 to 1,820 |
| reads/s, 32 clients | 14,414 to 15,655 | 9,802 to 11,197 |
| transfers/s, 32 clients | 5,264 to 5,457 | 4,563 to 4,947 |

> [!IMPORTANT]
> **Pause and predict**
>
> One client does about 3,200 reads per second directly, and 1,800 through the gateway. How much time does the gateway add to one request?

One after the other, 3,200 per second means 0.31 ms each, and 1,800 means 0.56 ms. So the gateway adds about **a quarter of a millisecond**. For a read that does almost nothing, that's nearly double. For a transfer, it's barely noticeable. To a customer across the country, whose request travels for 30 ms, it's nothing.

Don't look for this in the percentiles, by the way. In the raw data, p50 is 0.5 ms *both times*. The clock that Go uses here on Windows seems to move in steps of about half a millisecond, so it can't see a quarter. Counting how many fit into a second can.

## Three copies, three times as fast?

| 32 clients | 1 copy | 2 copies | 3 copies |
|---|---|---|---|
| reads/s | 9,802 to 11,197 | 9,591 to 10,811 | 9,418 to 10,591 |
| transfers/s | 4,563 to 4,947 | not measured | 4,293 to 4,839 |

No. If anything, a little slower.

All three copies run on *one* laptop and ask *one* Postgres. We've added workers, but not machines, and not a second database. Copies help if the copy itself is what's full, for example with password hashing, and each has a machine of its own. "Just add more servers" is only an answer once you know what's holding you up.

So why have three? Here's why:

## Killing one, under load

16 clients, 6 seconds, three copies. After about two seconds, one copy is killed. Three rounds:

| | Transfers | Failed | p50 | p99 | Longest |
|---|---|---|---|---|---|
| Round 1 | 23,546 | **0** | 3.8 ms | 8.3 ms | 21 ms |
| Round 2 | 24,631 | **0** | 3.7 ms | 7.4 ms | 236 ms |
| Round 3 | 25,381 | **0** | 3.4 ms | 7.5 ms | 130 ms |

73,558 transfers, and nobody noticed that a third of the system had died three times. Behind the scenes, 21 tries failed and were sent again. The ledger's books balance.

That's what copies are for. They don't make it faster. They let you lose one.

> [!WARNING]
> **Common mistake: three copies, all nearly full**
>
> Three copies, each at 80%, look comfortable. Then one dies, and its load goes to the other two: 120% each. Now they fail as well. To survive the loss of one copy out of three, each may be at most two thirds full on a normal day.

> [!NOTE]
> **What could be different**
>
> A *frozen* copy costs more than a dead one. The requests caught in it wait for a whole try, 4 seconds, before another copy gets them. Then the breaker opens. A shorter limit helps these few and cuts off honest slow ones. **Hedging**, from [Trying Again, Safely](retries.md), would be the real cure.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -run Chaos -v .
> ```
>
> It takes about 15 seconds. The last line tells you how many accounts were "unsure". Each of them is a customer who got an honest "it may have worked".
>
> If you see many `copy_timeout` errors, look at your disk before you look at the gateway. The test gives each try only one second, and all three ledgers share one Postgres. We ran it 28 times with a stopwatch beside it. Six runs failed, and in all six, saving a few bytes had just taken between half a
> second and 2.6 seconds. Of the 22 good runs, only one had such a pause. The likely reason was our own fault: an unfinished test from [another project](../registry/nobody.md#what-we-measured) was still running and kept the disk busy.
> Three copies don't help against something that all three need.

## What you've built

1. **What if it happens twice?** We repeat only what's safe to repeat, and say so honestly about the rest.
2. **What if two happen at once?** Choosing a copy and counting it are one step. One trial, not a hundred.
3. **What if it stops halfway?** Another copy takes over. If half an answer is already out, we break the connection instead of pretending.
4. **How would I know?** The state of each copy, the number of retries, and the same request id in both logs.

One thing is still missing. Each gateway counts its limits by itself, and each ledger asks Postgres for everything, even for what it asked a millisecond ago. Both need a fast, shared memory. That's the next project: [a cache](../cache/remembering.md). And with copies of *data* instead of copies of *programs*, everything gets harder.

## Exercises

1. Make the bug yourself: in `gateway.go`, set `safe := true`, and run the chaos test. Read its messages.
2. Keep the bug. Take the 20 extra requests out of the test, and the last check, the one that says "proved nothing". Run it a few times. How often is the bug caught?
3. Teach the load generator to log in again and again instead of moving money. It needs many users, because of the limit per email, and a gateway with a high login limit. Would you expect three copies to be faster on one laptop? And on three machines?

<details>
<summary><b>Solution hints</b></summary>

1. It reports how many accounts were opened twice, and that no unsafe request was ever caught in a failure, since none was ever reported as unsure.
2. Sometimes. In our ten runs, it was caught five times, usually with a single account opened twice. The other five runs were green, with a bug that opens accounts twice. Put everything back!
3. I haven't measured it. On one laptop I'd expect nothing, since a single copy may already use every core for hashing. On three machines I'd expect a lot, because here the copy itself is what's full, and not the database. Measure it, and find out whether I'm right.

</details>
