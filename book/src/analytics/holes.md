# Holes

> **Source:** `analytics/ingest/holes.go`, `analytics/ingest/holes_test.go`, `analytics/ingest/follow.go` · **You'll learn:** how to recognise
> an event that you've seen before, how to notice one that you've never seen, why an old event can be news, and what to do when the broker
> has forgotten something.

[Counted Twice](twice.md) made sure that `ingest` saves each event that it *reads* exactly once. But the broker only promises *at least
once*. The ledger's sender may not hear the broker's answer, and send the same events again. An operator may run `api events resend`, and
send events from months ago again. A repeated event gets a **new offset**, so offsets can't tell us that we know it already.

And there's the opposite: an event that never comes, because the broker deleted it before we read it. A sum looks just as good without it.
That's the dangerous thing about a missing event: nothing looks wrong.

## Each event knows the one before

Two fields of each event help us. You know them from [At Least Once, Counted Once](../broker/once.md#the-rule): `entry` is the number of the
ledger's entry, and `previous` is the number of the *same account's* entry before it, or 0 if there's none.

Here's one account. Its entries are 4, 9, 12, 15 and 21. The numbers in between belong to other accounts:

```text
entry      4    9   12   15   21
previous   0    4    9   12   15
```

It's a chain. Whoever has 21 knows that there must be a 15, even without ever having seen it. A simple rule follows: newer than the last one
counts, and everything else is a repeat. That was the rule of the reader in Part V, which stopped at a gap. It can't work here:

> [!IMPORTANT]
> **Pause and predict**
>
> We have entry 4. Then 21 arrives, because the broker has lost the three between them. We count 21 and remember "the last one is 21". Now
> the ledger sends everything again: 4, 9, 12, 15, 21. What does the simple rule do with 9, 12 and 15? What would be right?

It throws them away, because they're older than 21. But we've never counted them! An old event can be **news**. So one number per account isn't
enough. We also have to remember what's missing.

Why don't we wait at the gap, as [Webhooks](../webhooks/table.md#released-in-order) does? Because it has to deliver in order, and we only add
up. 5 + 7 is 7 + 5. The answer may as well include the 21 now, as long as it *says* that something is missing.

## What we remember

A **hole** is a stretch of an account's entries that must exist, and that we don't have:

```go
{{#include ../../../analytics/ingest/holes.go:seen}}
```

`last` has one small record for each account, and `holes` has something only for accounts with a problem. The other way would be a set
of all entry numbers that we've ever seen. That's simpler, and it grows with every event, forever.

Every event goes through `take`, and it says whether the event counts:

```go
{{#include ../../../analytics/ingest/holes.go:take}}
```

There are four cases:

1. **Newer than the last, and its `previous` isn't newer than what we have:** the normal case. It counts.
2. **Newer, but its `previous` is unknown to us:** it counts too, and what lies between is a new hole.
3. **Not newer, but inside a hole:** it's news. It counts, and the hole changes.
4. **Anything else:** a repeat. It doesn't count.

## Step by step

Our account again, with one event every five minutes from 9:00 on. This is what happens if they arrive in a bad order:

| Arrives | Counts? | Last | Holes afterwards |
|---|---|---|---|
| 4, previous 0 | yes | 4 | none |
| 21, previous 15 | yes | 21 | after 4, up to 15 |
| 4 again | no, a repeat | 21 | after 4, up to 15 |
| 12, previous 9 | yes | 21 | after 4, up to 9 · after 12, up to 15 |
| 15, previous 12 | yes | 21 | after 4, up to 9 |
| 9, previous 4 | yes | 21 | none |
| 9 again | no, a repeat | 21 | none |

The interesting row is 12. It lands in the middle of the hole and **splits** it in two. The event itself tells us where: its `previous` is
9, so 9 exists and is still missing, and there's nothing between 9 and 12. And 15 was the hole's upper end, so it still exists too. What's
left is one hole up to 9, and one after 12.

Then 15 comes. Its `previous` is 12, and that's exactly where its hole begins. So nothing is left below it. Nothing is left above it either,
because it's the upper end. The hole closes.

```mermaid
flowchart TD
    A["have 4 and 21<br/>hole: after 4, up to 15"] -->|"12 arrives"| B["hole: after 4, up to 9"]
    A -->|"12 arrives"| C["hole: after 12, up to 15"]
    C -->|"15 arrives"| D["closed"]
    B -->|"9 arrives"| E["closed"]
```

An account that we've never seen has the last entry 0. So if the first thing we ever hear of it is entry 12 with `previous` 9, there's a hole from
the account's beginning up to 9, without any special case in the code.

> [!WARNING]
> **Common mistake: only testing the order that you expect**
>
> I changed one character in `take`: `r.Entry <= g.until` became `<`. Then the upper end of a hole is never accepted, although everything that
> arrives in order still works. `TestHolesAgainstASet` caught it with its first random order. It loses, repeats and shuffles events 3,000
> times, each time differently, and compares every single step with a slow and obvious set of all entries. Clever bookkeeping deserves a
> stupid witness.

## After a restart

Where's all this saved? Nowhere. Each row in our files has `entry` and `previous`, so `ingest` reads all files when it starts, and gives every
row to `take`. The files come in any order, and that's fine, because `take` doesn't care. So there's no second place that could disagree
with the files, and you know from the last chapter what a second place can do.

At the same time, that's a check. If `take` says "repeat" even once here, an entry is in our files twice, and every sum about it is wrong. Then
`ingest` refuses to start.

The price is time. With 10 million events, the start took 2.3 seconds (one run, Intel Core Ultra 9 185H). It takes longer with every event, and so
the code has a `shortcut:` comment that says what to do one day: save this knowledge next to the manifest.

## From entries to times

Somebody who asks about the money between 9:00 and 10:00 has no use for "after 4, up to 15". They want to know whether *their hour* is
affected. The missing entries lie between two that we have, and we know the times of those. So 9, 12 and 15 happened between 9:00 (entry 4)
and 9:20 (entry 21). Roughly:

```go
{{#include ../../../analytics/ingest/holes.go:reach}}
```

`margin` is 15 seconds. Why is it needed?

> [!IMPORTANT]
> **Pause and predict**
>
> An event's time is the moment at which its database transaction *began*. Its entry number is given out later, once the transfer has the lock
> on the account. Two transfers on the same account, A and B, start almost together. How can A have the earlier time and the higher number?

A begins first, but B gets the lock first. A has to wait, and gets its number after B. So numbers and times can disagree by as long as a
transfer can wait. The ledger ends every request after 10 seconds, and with 15 we're on the safe side.

In our example, the hole reaches from 8:59:45 to 9:20:15. After 12 has arrived, there are two holes that touch, and `ranges` joins them into one
range with a count of 2. A hole that starts at an account's beginning has no first time. Its `from` is null, and it concerns every earlier
question.

`save` puts these ranges into each manifest, and `serve` adds to each answer those that overlap the time asked for. That's `missing`.

## When the broker forgets

The broker deletes events after 7 days, or when a partition is full. Suppose `ingest` was switched off for two weeks. It asks for its next offset,
and the broker answers `gone`, with the oldest offset that it still has. `ingest` goes on from there. What does it know about what it missed?

For an account with later news, a hole appears by itself, as above. But think of an account that got its last payment in those two weeks, and has
been quiet since. Nothing ever points back to the lost event. **No hole appears.**

So there's a second, coarser note, the **loss**: "in partition 2, something is missing between this time and that time". It begins one hour before
the broker got the last event that we read, and ends when it got the first one after the gap. The hour is an allowance for events that reached the
broker late. A loss can also turn out to be harmless. It says "maybe", because we can't know.

| | A hole | A loss |
|---|---|---|
| is about | one account | a whole partition |
| is found by | an event that names a `previous` we don't have | the broker says `gone`, or `ingest restart` |
| means | entries are missing for sure | entries may be missing |
| ends | by itself, when they arrive | when a person says so |

Why must a person end it? If everything is sent again, the missing events arrive, and are counted. But `ingest` only sees events. It can't see
that there are no *more* of them. Only whoever has sent everything again knows that.

## Sent again

Let's lose something for real, and repair it. Everything runs as in [Setting up](question.md#setting-up), and you have the terminal in which you
made Kabir's transfers.

**1. A payment that nobody reads.** Stop `ingest` with Ctrl+C. Then:

```powershell
Send "$ledger/transfers" @{ from_account = $wallet; to_account = $rent; amount = 500; currency = "INR" } $token "hole-1"
```

Wait a few seconds, so that the ledger can pass it on to the broker.

**2. The broker's disk dies.** Stop the broker with Ctrl+C. In its folder, put its data aside, and start it again with nothing:

```powershell
Rename-Item data data-lost
go run . serve dev.json
```

**3. Life goes on.** The next payment reaches the new broker:

```powershell
Send "$ledger/transfers" @{ from_account = $wallet; to_account = $rent; amount = 700; currency = "INR" } $token "hole-2"
```

**4. Start `ingest` again**, with `go -C ingest run .`, in its old terminal. It recognises that something is wrong:

```text
ingest: partition 0: this isn't the broker that we've read from, or it has lost data. If that's right, stop ingest and run `ingest restart`: it reads this broker from its oldest event, keeps all files, and notes a loss
```

It is, so:

```powershell
go -C ingest run . restart
go -C ingest run .
```

**5. Ask**, in your own terminal:

```powershell
$answer = Invoke-RestMethod "$analytics/flow?$today&step=minute"
$answer.result | Where-Object { $_.transfers } | Format-Table
$answer.missing | Format-Table
```

```text
start                     transfers moved deposits deposited
-----                     --------- ----- -------- ---------
…
2026-12-25T05:09:00+00:00         1 700          0 0

why  from                             to
---  ----                             --
lost 2026-12-25T04:04:55.441122+00:00 2026-12-25T05:09:03.082676+00:00
lost                                  2026-12-25T05:09:03.082676+00:00
lost                                  2026-12-25T05:09:03.082676+00:00
lost 2026-12-25T04:04:55.441122+00:00 2026-12-25T05:09:03.082676+00:00
hole 2026-12-25T05:04:40.403078+00:00 2026-12-25T05:09:17.389131+00:00
```

The ₹7.00 are there, the ₹5.00 aren't. And the answer says so, twice. There's a loss for each of the four partitions, because the old broker may
have had something in any of them. Two have no beginning: we had never read an event from those. And there's a hole. `$answer.missing` only shows
its times, but `Invoke-RestMethod "$analytics/status"` counts the holes: 2, one for the wallet and one for the rent. They overlap, so they're one
range.

**6. Send everything again.** The ledger never deletes an entry, so it can build each event anew. In the `api` folder, in a new terminal:

```powershell
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
$from = (Get-Date).Date.ToUniversalTime().ToString("s") + "Z"
go run . events resend --since $from
```

(If your losses begin before today, take an earlier time.) After a few seconds, ask again, as in step 5:

```text
…
2026-12-25T05:08:00+00:00         1 500          0 0
2026-12-25T05:09:00+00:00         1 700          0 0

why  from                             to
---  ----                             --
lost 2026-12-25T04:04:55.441122+00:00 2026-12-25T05:09:03.082676+00:00
…
```

All money is there. The hole is gone, and nobody had to close it. The events that we knew already came again too, and were
dropped. The losses are still there, because `ingest` can't know that this was all.

**7. Say so**, in a new terminal in the `analytics` folder:

```powershell
$env:ANALYTICS_DIR = "$PWD\data"
go -C ingest run . repaired
```

```text
asked. The running ingest accepts it within seconds, or the next one that runs
```

Ask once more, and `missing` is empty. (You can delete the broker's `data-lost` now.)

> [!WARNING]
> **Common mistake: saying "repaired" too early**
>
> `resend` only puts the events into the ledger's [outbox](../broker/outbox.md). They still have to travel. When `repaired` is accepted, `ingest`
> asks how long each partition is *at that moment*, and forgets the losses once it has read up to there. What's still in the outbox then isn't
> covered. So first wait until the outbox is empty: then `outbox_oldest_seconds` in the ledger's `/metrics`
> is 0.
>
> And if the broker deletes something *again* before `ingest` has read it, was it part of what you'd just sent? `ingest` can't know. So a new loss
> cancels every repair that's under way, and you have to do it once more. A reviewer found this one: our first version forgot the old loss, and
> two events were gone without a word.

In Part V, a lost disk had to be repaired in [an exact order](../broker/once.md#when-the-broker-loses-its-disk), with all readers stopped. Here, we
sent old events after newer ones, and nothing went wrong. That's what `take` buys us.

> [!NOTE]
> **What could be different**
>
> - **Remember the ids of the last few days.** Many systems drop repeats that way. It needs no `previous`, so it works with any event. But a repeat
>   that's older than the memory counts twice, and a missing event is never noticed.
> - **Compare with the ledger now and then**: "how many entries did you have on Tuesday?" That would also find what we can't. It needs access to the
>   ledger, and we wanted to live without that.

There's one thing left that nobody here would notice. If the ledger couldn't send an event for 7 days, it gives up. If that account then never has
news again, there's no hole, and no loss either. Only the ledger's own warnings tell, and `resend` repairs it.

Now we know *which* events belong in our files. It's time to look inside one: [A File of Columns](columns.md).

## Exercises

1. Do it by hand. Our account again, but now its events arrive in the order 15, 4, 15, 12, 21, 9. Which of them count, and which holes are there after
   each step?
2. In a copy of `analytics/ingest`, change `take` so that it forgets the lower half of a split: replace `if r.Previous > g.after.entry {` with
   `if false {`. What goes wrong in the example with 4, 21 and 12? Would a wrong sum come out? Then run `go test -run TestHoles .`
3. We count an event at once, although there's a hole before it. Name a question about the ledger's money for which that would be wrong.

<details>
<summary>Solution</summary>

1. | Arrives | Counts? | Holes afterwards |
   |---|---|---|
   | 15, previous 12 | yes | after 0, up to 12 |
   | 4, previous 0 | yes | after 4, up to 12 |
   | 15 again | no | the same |
   | 12, previous 9 | yes | after 4, up to 9 |
   | 21, previous 15 | yes | the same |
   | 9, previous 4 | yes | none |

2. After 12, only the hole from 12 to 15 is left, and nobody knows any more that 9 is missing. The answer seems complete and isn't. And if 9 is sent
   again, it's taken for a repeat, so the sum stays too small forever. The test fails with its first random order: `holes are [… Count:3}], and should
   be [… Count:4}]`.
3. Everything that depends on the order, or on the state in between. "What was the lowest balance of this account today?" is one: with a payment
   missing in the middle, every balance after it is wrong if we add up ourselves. The busiest accounts, the sums and the medians don't care in which
   order the events come.

</details>
