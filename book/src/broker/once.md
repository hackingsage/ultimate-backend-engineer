# At Least Once, Counted Once

> **Source:** `api/events.go`, `api/events_test.go`, `broker/chaos_test.go` · **You'll learn:** at most, at least and exactly once, where
> duplicates come from, a rule that makes them harmless, and how to send everything again after a disaster.

The outbox never loses an event. In exchange, it sometimes sends one twice. This chapter is about living with that, and about the day
when the broker loses everything.

## Three promises

People describe what a messaging system promises with three phrases:

- **At most once.** Every event arrives once or not at all. Easy: send it and forget it. Something is lost now and then.
- **At least once.** Every event arrives, maybe more than once. You keep trying until somebody confirms, and sometimes the confirmation is
  what got lost.
- **Exactly once.** Every event arrives once. That's what everybody wants.

> [!IMPORTANT]
> **Pause and predict**
>
> The sender posts a batch, and gets no answer: the connection broke. Did the broker save it? What should the sender do?

It can't know. Maybe the request never arrived. Maybe the broker saved everything and the answer got lost on the way back. If the sender
tries again, it may send a duplicate. If it doesn't, it may lose the events. There's no third choice, because the only way to learn what
happened is another message, and that one can get lost too.

So no system can *deliver* exactly once over a network that loses things. What we can have is the **effect** of exactly once: events
arrive at least once, and the reader makes sure that a repetition changes nothing. Part II did the same with [payments](../queue/twice.md):
the queue tries again, and the ledger's idempotency key makes trying again harmless.

## Where duplicates come from

In our system, at least these ways:

1. **The sender dies after the broker confirmed**, and before it committed the delete. The rows are still in the outbox, and the next sender
   sends them again. (The comment in `sendBatch` says so.)
2. **The broker's answer comes too late.** The sender gives up after 5 seconds and rolls back. The broker had saved it anyway.
3. **A reader dies after applying events**, before it committed its progress to the group. Whoever takes over its partitions starts
   from the last progress that was committed, and reads those events again (see [Reader Groups](groups.md)).

And with two ledgers, both can send the same rows, one after the other, if the first one's commit failed. These aren't bugs. They're what
"at least once" means.

## The rule

Every event carries two numbers:

```go
{{#include ../../../api/events.go:event}}
```

`entry` is the entry's id. For one account, it only grows. `previous` is the id of the account's entry before this one, or 0 if this is the
first. The sender looks it up when it builds the event.

Here's the reader from the chaos test. It keeps a running balance for each account, and it's what every reader of these events has to do,
in one form or another:

```go
{{#include ../../../broker/chaos_test.go:reader}}
```

For each account, it remembers the last entry that it applied. Then, for each event:

- **Entry not higher than the last one?** It's a duplicate, or an old event that came late. Ignore it.
- **`previous` isn't the last one?** Something is missing in between. Stop, and say so. Don't apply this one, and never move past it.
- **Otherwise**, it's exactly the next one. Apply it, and remember it.

And one more check, because this reader can: after adding the amount, its sum must be the `balance_after` that the ledger wrote down.

> [!IMPORTANT]
> **Pause and predict**
>
> Why do we need `previous` at all? The first rule already throws out duplicates. Find a story in which a reader with only the first rule
> ends up wrong, and doesn't notice.

The reader has applied entry 7. Entry 8 is delayed, and entry 9 arrives first. With only the first rule, 9 is higher than 7, so it's
applied, and the reader remembers 9. Then 8 arrives. It's lower than 9, so it's taken for a duplicate, and thrown away. Entry 8 is lost,
and nobody said a word.

With `previous`, entry 9 says "the one before me is 8". The reader has 7, so it stops. That's loud, and loud is what you want: a missing
event that somebody notices can be sent again. One that nobody notices is a wrong balance forever.

I tried it. With a bug that makes newer events arrive first (in the exercises), the ledger's test reader stops with *"entry 113 says the
one before is 110, the reader has 0"*. Without the `previous` check, it applied 40 events of 146, ignored the rest as duplicates, and
raised no error. Only the test, which knows how many there should be, noticed. A real reader doesn't know that.

## Why it works

The rule assumes something big: **a reader sees one account's events in the order they happened.** Duplicates may come in between, but a
newer event never before an older one, unless something is wrong. Three things together make that true:

1. **The ledger writes them in order.** `postTransfer` locks both accounts until the commit ([Transactions](../api/transactions.md)). Two
   transfers on one account can't overlap, so the second one's entry gets a higher id *and* commits later. The trap from the last chapter,
   a lower id visible after a higher one, can happen between accounts, never within one.
2. **The sender sends them in order.** It reads the outbox in id order, and the senders' lock means that only one request is on its way at
   a time.
3. **The broker keeps them in order.** The account's id is the event's key. Events with the same key always go to the same partition
   ([Keys and Partitions](partitions.md)), and within a partition, the order is the order in which they were saved.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose the sender used the *transfer's* id as the key, which sounds just as reasonable. What would readers see?

One account's entries come from many transfers, so they'd be spread over all partitions. A reader goes round its partitions one by one.
If it reads partition 2's entry 9 before partition 0's entry 8, it stops with a gap. Worse, if 8 and 9 are in partitions owned by two
different readers, neither of them ever sees the whole account. The key decides what stays in order, so pick it by what has to.

Order *across* accounts, or across partitions, is never promised. It isn't needed: one account's balance depends only on its own entries.

## The other way: one transaction

Our reader decides what's new by looking at the event itself. There's a second classic way, for readers that write to a database: store
the **progress in the same transaction as the results**.

Imagine an analytics reader that keeps a table of daily totals in Postgres. For each batch, it opens a transaction, adds the amounts to the
totals, writes how far it got in each partition into a table of its own, and commits. Both happen, or neither does. After a crash, it reads
its offset from its own table, not from the broker, and goes on exactly where its results end.

This is "write down that you did it" from [It Will Run Twice](../queue/twice.md#when-the-other-side-has-no-keys). It works for any event,
even without our entry numbers. But only if the results live in a database that has transactions. A reader that sends webhooks can't undo a
webhook, so it needs the rule from above, or a key that the receiver remembers.

> [!WARNING]
> **Common mistake: committing progress before the work**
>
> A reader that commits its progress to the group *first*, and then applies the events, turns "at least once" into "at most once": if it
> dies in between, the events are skipped by whoever takes over. Do the work, then say that you did it. Never the other way round.

## When the broker loses its disk

Our broker keeps one copy. If its disk dies, every event on it is gone. The outbox doesn't help directly: its rows were deleted once the
broker confirmed them. But the entries themselves are still in the ledger, and an event can always be rebuilt from its entry. So there's a
command:

```text
api events resend --since 2026-12-01T00:00:00Z
```

```go
{{#include ../../../api/events.go:resend}}
```

It puts the entries of customers' accounts since that time back into the outbox. `on conflict do nothing` skips the ones that are still
there. Then the sender does the rest, in id order, as always.

The order of the steps matters. For a lost disk, it's this:

1. **Readers stop.**
2. **`resend` runs**, while there's no broker. The sender fails and waits, so everything piles up in the outbox.
3. **The new broker starts**, with an empty disk. The sender sends everything, old events first.
4. **Readers start over**, from nothing: no last entries, no offsets.

> [!IMPORTANT]
> **Pause and predict**
>
> What goes wrong if the new broker starts *before* `resend` runs, and readers are already reading?

New transfers reach the new broker first. A reader that starts over sees account X's entry 500, which says "the one before me is 499".
The reader has nothing, so it stops. And the readers must stop first because what they remember belongs to the old broker: their offsets
point into a log that no longer exists, and in the new one the same numbers point somewhere else.

### Why resend takes the lock

There's one more trap. When `resend` runs, a sender may be in the middle of a batch: it has read the newest rows from the outbox, and its
request is on the way. If `resend` adds the old rows now and that request arrives at the new broker first, the readers get entry 500
before 1 to 499.

So `resend` takes the same lock that senders hold while they send. It waits until the batch in flight is finished, one way or the other.
After that, all rows, old and new, are in the outbox together, and they go out in id order. `TestResendAfterLostDisk` builds exactly this
situation: a sender frozen with its request on the way, while `resend` runs. Without the lock, it failed five runs out of five.

The broker's chaos test, in the [next chapter](killing.md), does the whole thing with real programs: it deletes the broker's data folder,
follows the four steps, and checks that a reader that starts over knows every balance.

> [!NOTE]
> **What could be different**
>
> - **A broker that removes duplicates.** Kafka can give each producer an id and number its batches, so that it saves a repeated batch only
>   once. It helps with case 2 above, not with a sender that restarts, and not with readers. Readers still need their rule.
> - **Copies on other machines.** Then a lost disk is a non-event. That's [what project 9 does](../start/big-picture.md); our broker
>   keeps one copy, on purpose, and `resend` is what we have instead.
> - **A version per account instead of an entry id.** Counting 1, 2, 3 for each account would make gaps obvious without `previous`. It
>   needs a new column that every transfer updates; the entry ids we already have do the job.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -run "Events|Resend" -v .
> ```
>
> (In the `api` folder.) `TestEventsAtLeastOnceInOrder` sends through two ledgers to a broker that fails at random. Its log line says how
> many events were stored for how many entries: the difference is duplicates.

## Exercises

1. In `resend`, remove the line that takes `outboxLockSQL` (and its error check). Run `go test -count=5 -run ResendAfterLostDisk .` What
   does it say, and which step of the story went wrong?
2. Keep that change. Now, in `checkEvents` in `events_test.go`, remove the `case e.Previous != last[e.Account]:` branch. Run the test
   again. Which check fails now, and why can't a real reader have that check?
3. The chaos test's reader stores its last entries in memory, and commits offsets to the broker. Design the tables for a reader that keeps
   balances in Postgres instead. What goes into one transaction?

<details>
<summary>Solution</summary>

1. It fails every time, with a line like *"entry 113 says the one before is 110, the reader has 0"*. The frozen sender's request, with the
   newest rows, reached the broker before the older rows that `resend` had added. The reader starts from nothing, so the first event it
   sees for that account has a gap before it.
2. Now the test says *"a reader applied 40 events of 146"* (your numbers may differ). The newest events were applied, and everything older
   was thrown away as duplicates, silently. The check that caught it compares with the total number of events that should exist, which
   only the test knows. A real reader can't count what it never received.
3. Two tables: `balances (account primary key, balance, last_entry)`, and nothing else is needed, because `last_entry` per account is the
   progress. For each event, in one transaction: lock the account's row, apply the rule, update `balance` and `last_entry`. Committing
   offsets to the broker then only saves time after a restart; if they're behind, the rule throws out what's already applied.

</details>
