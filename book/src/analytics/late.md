# Which Minute Does It Belong To?

> **Source:** `analytics/ingest/follow.go`, `analytics/ingest/follow_test.go` · **You'll learn:** two times that every event has, why a
> total can still change after you've seen it, how to say how sure you are, and what happens when that promise is wrong.

We can [read our files quickly and carefully](numpy.md). Now for a question that no checksum can answer: is everything in them yet?

## A photo from the mountains

You take a photo at 10:00, on a mountain without any signal. At 13:00 you're back in the valley, and your phone uploads it. Under which time
should your album show it?

Under 10:00, of course. That's when you took it. But at noon, somebody at home looked at the album and saw nothing for 10:00. They weren't
shown a mistake. They were shown *what had arrived by then*.

So every event has two times:

- The **event time**: when it happened.
- The **arrival time**: when we heard of it.

An event is **late** if it arrives after we thought that we had everything from its time.

Our phone is the ledger. It writes each event into its [outbox](../broker/outbox.md), and a sender passes it on to the broker. If the sender
is switched off for an hour, customers don't notice. They go on paying. An hour later, all those events arrive at once.

> [!IMPORTANT]
> **Pause and predict**
>
> The ledger makes 100 transfers a minute, all day. From 10:00 to 11:00 its sender is off, then it comes back and sends everything within a
> minute. What does a chart of transfers per minute look like if we count by arrival? And if we count by event time?

By arrival, there's an hour of nothing, and then one minute with 6,000 transfers more than usual. Both are wrong. Money did move at 10:30, and there
was no rush at 11:00. Somebody may well be called out of bed for either of them.

By event time, the chart also shows an hour of nothing, but only until 11:01. Then the hour fills up, and from then on it's right for good.

So that's our rule: **an event belongs to the minute in which it happened.** The time in our `time` column is the ledger's, and the broker's
own time isn't in the files' rows at all.

## Late events need no special path

What must `ingest` do when an event from an hour ago arrives? Nothing new. It goes into the next small file, [like any
other](twice.md), or into a file of its own if it belongs to another day. The next question about 10:30 sees that this file has rows from
10:30, and reads it.

That's a gift of keeping *events*. If we kept only totals, we'd have to find the right total and change it, safely, while others
read it.

But there's a price, and it isn't in the code. **An answer that you've already given can change.** At 10:45 we said that 0 transfers
happened at 10:30. At 11:05 we say 100. Both answers were honest. Only the first one should have said how much it's worth.

## Probably complete

That's what `complete_until` in every answer is for. It means: *everything that happened before this time has probably arrived*. Other
systems call this a **watermark**, like the line that shows how high the water stands.

How can `ingest` know? It looks at each of the broker's partitions:

```go
{{#include ../../../analytics/ingest/follow.go:looked}}
```

`looked` means: we have everything that the *broker* got before this time. There are two cases:

- **Nothing new.** Then we have everything up to the moment when we asked, `asked`.
- **Some events came.** Perhaps there are more behind them. The broker keeps them in the order in which it got them, so whatever comes next
  isn't older than the last one here.

(The rest, `lost`, belongs to [the losses](holes.md).) From this, once a batch is saved, comes the promise:

```go
{{#include ../../../analytics/ingest/follow.go:complete}}
```

`slices.Min` takes the slowest partition. If three of them are up to date and the fourth is an hour behind, then a quarter of the accounts
may lack an hour, and the honest answer is "an hour ago".

And there's a `margin`, of 15 seconds.

> [!IMPORTANT]
> **Pause and predict**
>
> The broker got everything before 10:00:00, and we have all of it. Why can't we promise that we have everything that *happened* before
> 10:00:00?

Because an event needs some time from the ledger to the broker. The ledger notes the time at which a transfer's database transaction *begins*.
Then the transfer may have to wait for the [lock on an account](../api/transactions.md). It commits, and the sender picks the event up. A
request to the ledger may take 10 seconds, and then it's ended. So 15 seconds leave room for the slowest one, and for the sender.

I wanted to see that, so I ran two more copies of `ingest` beside the normal one, with margins of 0 and 1 second. I expected that ordinary
transfers would be late for them. None of ten was. In a quiet system, an event reaches us in less time than we take between two looks. Then
I locked the account's row in the database by hand, and made a transfer. It had to wait for about 5 seconds. I did that twice:

| Margin | Late events, 10 ordinary transfers | Late events, 2 transfers that waited |
|---|---|---|
| 0 s | 0 | 4 |
| 1 s | 0 | 4 |
| 15 s | 0 | 0 |

(Four, because each transfer has two events.) That's what a margin is like. You don't need it on ordinary days, and so you won't notice when it's
too small.

A larger one isn't free either. With a margin of an hour, hardly anything would ever be late, and every answer would say that the
last hour can't be trusted yet. **Being sure costs waiting.** Each system has to choose.

## "Probably" is meant seriously

What if the *broker* is away? Then `ingest` can't ask, `looked` doesn't move, and `complete_until` stands still. I killed the broker right after a
transfer, and started it again about 25 seconds later, three times. Each time the promise stood still, and nothing was counted as late
afterwards.

But what if the ledger's *sender* is away? The broker answers happily: nothing new. From where we stand, that looks exactly like a quiet
hour.

```mermaid
sequenceDiagram
    participant L as ledger
    participant B as broker
    participant I as ingest
    Note over L: 10:00:05 a transfer.<br/>Its event waits in the outbox
    I->>B: 10:00:30 anything new?
    B->>I: no
    Note over I: complete until 10:00:15
    L->>B: 10:01:00 the event from 10:00:05
    I->>B: anything new?
    B->>I: this one
    Note over I: it counts at 10:00:05,<br/>and it's late
```

At 10:00:30 we said "complete until 10:00:15", and it wasn't true. We can't tell silence from trouble, because both look the same from
here. That's why the word is *probably*. And we count how often we were wrong. For each new event, `save` does this:

```go
{{#include ../../../analytics/ingest/follow.go:late}}
```

`late` in `/v1/status` is the number of **events that came after we had called their time complete**. Not more, and not less:

- It counts *broken promises*, not slow events. One that needs 14 seconds isn't late.
- It counts events, and a transfer usually has two.
- It covers the whole life of this folder, and never goes down. So look at whether it *grows*.
- It says nothing about what's still on its way. As long as the sender is off, `late` stays where it is.

The last point is the weak one. The answers are wrong right now, and nothing here can say so. The ledger knows: its `/metrics` has
`outbox_oldest_seconds`, the age of its oldest unsent event. We don't ask it, because our system should work without the ledger. So
whoever watches this in real life has to watch both.

> [!WARNING]
> **Common mistake: treating the last minute like all the others**
>
> A program that asks every minute "did fewer transfers happen than usual?" will always find that the current minute is weak, because it has only
> just begun, and its events are still coming in. Compare only windows that end before `complete_until`. The others are shown for the curious.

## By hand

Let's make a late event. A ledger without `BROKER_URL` is our phone without a signal: it fills its outbox, and sends nothing.

> [!TIP]
> **Try it**
>
> Everything runs as in [the first chapter](question.md#setting-up), and you have `$ledger`, `$analytics`, `$token`, `$wallet` and `$rent` in
> your terminal. Stop the ledger with Ctrl+C. In its terminal, start it again without a broker:
>
> ```powershell
> Remove-Item Env:BROKER_URL
> go run . serve
> ```
>
> In your terminal, note how many events were late so far, make a transfer, and wait for half a minute:
>
> ```powershell
> (Invoke-RestMethod "$analytics/status").late
> $from = [DateTime]::UtcNow.ToString("s") + "Z"
> Send "$ledger/transfers" @{ from_account = $wallet; to_account = $rent; amount = 250; currency = "INR" } $token "late-1"
> Start-Sleep 30
> $to = [DateTime]::UtcNow.ToString("s") + "Z"
> $question = "$analytics/flow?currency=INR&step=hour&from=$from&to=$to"
> $answer = Invoke-RestMethod $question
> $answer.result.transfers
> $answer.complete_until
> ```
>
> Mine happened at 04:54:55. The answer said `0`, and complete until `2026-12-25T04:55:07.854455+00:00`. That's a broken promise. Now give
> the ledger its signal back. Stop it, and:
>
> ```powershell
> $env:BROKER_URL = "http://127.0.0.1:9001"
> go run . serve
> ```
>
> After a few seconds, ask the *same* question again:
>
> ```powershell
> (Invoke-RestMethod $question).result.transfers
> (Invoke-RestMethod "$analytics/status").late
> ```
>
> Now there's `1` transfer, in the time where it belongs, and `late` has grown by 2. (If an hour began while you waited, you get two windows,
> and two numbers.)

## Three clocks

One more thing hides in that small subtraction. The time of the event comes from the clock of the ledger's database. The time in `last.Time` comes from
the broker's clock. And `asked` comes from ours. We compare all three, and pretend that they're one.

On your laptop, they are. On three machines, each clock runs a little fast or slow, and a service called **NTP** keeps setting them right. In
a healthy data center they agree far better than our 15 seconds. When NTP breaks on one machine, nobody notices for weeks, and
then this happens:

- **The ledger's clock is a minute slow.** Every event seems to be a minute old when it's made. All of them are late, and all are counted a
  minute too early.
- **The ledger's clock is a minute fast.** Events come from the future. Nothing is late. But whoever asks "until now" misses
  the last minute, although its events have arrived.

I tried both, with made-up events whose time was 60 seconds off. The slow one was counted as late, and the fast one was missing from a question that ended
"now". So a `late` that grows with *every* event is a hint: look at the clocks.

The comment above says `shortcut:` for that reason. We rely on agreeing clocks, and don't check them.

> [!NOTE]
> **What could be different**
>
> - **Wait, then answer once.** Many systems keep a window open until the watermark has passed, publish *one* result, and then drop
>   what comes later, or keep it aside. [Apache Flink's documentation](https://nightlies.apache.org/flink/flink-docs-stable/docs/concepts/time/)
>   explains its watermarks well. That's good if somebody acts on each result, for example by sending an invoice. We answer anew each time, so we
>   never have to drop anything.
> - **Ask the ledger.** With `outbox_oldest_seconds`, we could hold the promise back while the sender is off. The price: our program would then
>   know two others instead of one, and what should it promise when the ledger doesn't answer?
> - **Let the source promise.** The ledger could send a small event every few seconds: "everything before this time is sent". If those stop, we know
>   that something is wrong. That's the cleanest way, and it needs a change in the ledger.

## Exercises

1. A transfer happens at 23:59:50 UTC. Its events reach the broker 40 seconds later, on the next day. Everything else is up to date. Which day's file do they
   go to? Do they count as late?
2. A chart must *never* change after it was drawn, because it goes into a printed report. What would you do with `complete_until`? And what's
   left that can still go wrong?
3. After an accident, an operator runs `api events resend` for a whole year. A new transfer happens meanwhile. What do `complete_until` and `late` do? Remember that the
   ledger's sender sends in the order of the outbox.

<details>
<summary>Solution</summary>

1. Into a new file for the *old* day, because a file belongs to the day of its events. And yes, they're late. When they come, at 00:00:30, we've
   promised everything up to about 00:00:15.
2. Wait until `complete_until` is past the end of the report's time, and `missing` is empty. Better, wait some hours more. What's left is an
   event that comes later still. For a printed report, there's no way around a correction in the next one. That's how real accounting does it, too.
3. The old events are repeats, and [`take` recognises them](holes.md), so they aren't counted as late, except for those that we'd really been
   missing. But the new transfer waits in the outbox behind a year of old events, and the broker gets a steady stream meanwhile. `ingest` keeps up with it, so
   `complete_until` moves on, and passes the new transfer's time before its event is sent. When it comes, it's late. So during a large `resend`, the promise is
   weaker than usual, and nothing in our answer says so.

</details>

Each late event for an old day also leaves a small file behind, and `ingest` writes a new one every second on busy days. Somebody has to tidy up, while others are
reading. That's [the next chapter](merging.md).
