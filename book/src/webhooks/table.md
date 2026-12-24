# From the Broker to the Table

> **Source:** `webhooks/webhooks/read.py`, `webhooks/webhooks/release.py`, `webhooks/webhooks/broker.py`,
> `webhooks/webhooks/migrations/0001_init.sql`, `webhooks/tests/test_read.py` · **You'll learn:** reading as a member of a group, which of two
> commits comes first, how to release events in order when one is missing, and what to do with an event that nobody can use.

The broker keeps the news for seven days, and it doesn't know who wants them. We need to know, for months if we have to: which event goes to whom, did it arrive,
and what comes after it. That belongs in a table. `read` is the program that carries the events over.

## A member of the group

`read` is a member of the broker's group `webhooks`, as in [Reader Groups](../broker/groups.md). You can start two of them, and each gets
half of the partitions.

```python
{{#include ../../../webhooks/webhooks/read.py:read}}
```

A **`TaskGroup`** runs several tasks side by side, and has a rule: if one fails, the others are cancelled, and the block ends with the error. That's exactly what we need here.
There's one task for each partition, and one for the heartbeats. Whichever of them hears first that the group has changed raises `Rejoin`. Then all of them
stop, and we join again. (`except*`, with a star, is there because several tasks can fail at once.)

Why do the heartbeats have a task of their own? If the database is slow, `follow` waits. The broker mustn't take that for a dead reader.

## Two commits

```python
{{#include ../../../webhooks/webhooks/read.py:follow}}
```

There are two commits in here. `save` commits a transaction in Postgres. `broker.commit` tells the broker how far we are. They're two different systems, so
no transaction can hold both together. We can die between them.

> [!IMPORTANT]
> **Pause and predict**
>
> What happens if we die between the two? And what if they were the other way round?

This way, the events are in the table, and the broker doesn't know. The next reader gets them again. The other way round, the broker thinks we have them, and we don't. Nobody would
ever ask for them again. So it's the rule from [Part V](../broker/once.md): first the work, then say that you did it. The price is that events come twice, and
we have to recognise them.

## Released in order

Each event carries the id of its entry, and `previous`, the id of the account's entry before it. The rest is a comparison with one number that we remember for each account: the
last entry that we **released**. Releasing an event means writing down its deliveries, one for each endpoint that wants it. From then on, it's on its way.

```sql
{{#include ../../../webhooks/webhooks/migrations/0001_init.sql:events}}
```

There are three cases. Say that the last released entry of the shop's account is 40:

| What comes | | What we do |
|---|---|---|
| entry 38, or 40 | a **repeat**: it isn't newer than 40 | drop it |
| entry 45, previous 40 | the **next** one | save it, release it, and remember 45 |
| entry 52, previous 45 | a **gap**: 45 is missing | save it, and let it **wait** |

When 45 arrives after all, it's released, and so is 52 right after it. An account's entries aren't 1, 2, 3, because all accounts share the counter. Without `previous`, nobody could
know that there's something between 40 and 52.

```python
{{#include ../../../webhooks/webhooks/release.py:store}}
```

`release` then walks along the chain. From the last released entry, it looks at the account's lowest event that waits. Is its `previous` the one where we stand? Then it's released, and
we stand there now. If not, we stop:

```python
{{#include ../../../webhooks/webhooks/release.py:release}}
```

`with recursive` is SQL's way to write a loop: the second half runs again and again, each time on what the last round found, until it finds nothing.

All of this happens in one transaction: the events, their deliveries, and the new number. Either everything is saved, or nothing.

> [!IMPORTANT]
> **Pause and predict**
>
> Finished events are deleted after 30 days. Why do we never delete a row of `released`? It's one row for each account, forever.

Because old events can come back. An operator runs `api events resend --since` with a date three months ago, and the broker gets them all once more. The events are gone from our table, so the table can't tell us
that we've had them. The one number can: they aren't newer than it. Without the row, an account would look new, and the shop would hear about all its
payments of the last three months a second time.

And a really new account? The first event that we ever see of it is released as it is, whatever its `previous` says. It has to start somewhere. The ledger may have been
running for years before there were any webhooks.

## Why we don't stop

In [Part V](../broker/once.md#the-rule), the rule for a gap was: *stop, and say so*. Now we save the event and go on. Did we change our minds?

No. That rule was for a reader that has only one place for its progress: how far it got in the partition. If it skips a gap, it can never come back. But one partition carries
many accounts. If we stopped there, one missing event of one account would hold up everybody else's news. We have a table, so we can do better: write down what waits, and go on with the others.

What didn't change is that nobody applies an event after a gap, and that somebody hears about it. Normally nothing is ever missing. But if `read` was down for longer than the broker keeps its
events, they're gone there. Then `follow` logs `EVENTS LOST`, and this repeats every minute while anything waits:

```python
{{#include ../../../webhooks/webhooks/read.py:waiting}}
```

The ledger never deletes an entry. So `api events resend` can always fill the gap, and everything after it is released, in order. Until then, customers see such events as `waiting` in the list of their
deliveries, with the reason.

> [!WARNING]
> **Common mistake: giving up on the gap after a while**
>
> "If it hasn't come after an hour, release the rest." It's tempting, because then nothing is ever stuck. But the missing event may come after an hour and one minute, and then it's a repeat, and is thrown
> away. The shop never hears of that payment, and neither do we.

## Something that isn't an event

What if the broker has something for us that we can't use at all? No account, or an entry that's text? If we try again, it fails again. And again, forever, and everything behind it in the partition waits.

```python
{{#include ../../../webhooks/webhooks/read.py:save}}
```

`valid` looks at what we need, and skips what hasn't got it, with an error in the log. But some values look fine to Python, and only Postgres refuses them, like text with a zero byte in it. Then the
whole batch fails, and we don't know because of which event. So `save` cuts the batch in halves, and tries each of them. The bad one ends up alone, and is skipped. The others are saved, in order.

Skipping an event is a big decision. If it did belong to an account, the next event of that account has a gap before it, and waits, and the log repeats that every minute. So it isn't lost silently.

## Who locks what first

Two readers may work on the same account at the same moment: the group has just changed, and the old owner of a partition hasn't noticed yet. So `store` begins with `lock`, and only then decides anything. Whoever comes
second waits, and then reads the number that the first one wrote.

How do you lock the row of an account that has no row yet? With an `insert`. If somebody else has inserted the same account and hasn't committed, Postgres lets ours wait. That's why `lock` isn't a `select … for update`: it would find nothing, lock
nothing, and both readers would think they're the first.

Behind that come more locks: the endpoints, so that nobody deletes one while we write a delivery for it, and their lanes, which are [the next chapter](lanes.md). Several programs
take several locks, so everybody takes them in the same order: accounts by id, then endpoints, then lanes. You know what happens [otherwise](../api/transactions.md#the-version-that-gets-stuck).

```python
{{#include ../../../webhooks/webhooks/release.py:deliver}}
```

## Killed at random

Does it work? `test_killed_again_and_again` starts two real readers and the real broker, and a made-up ledger that never stops sending. Sixteen times, after one to three seconds, it kills one of the readers. Two times out of three,
it kills the broker as well. At the end, every event must be in the table exactly once, and the deliveries of each account must be in order, with none missing.

One line in it counts how many of the kills hit a reader that had saved something new since the last one. It must be more than five. Otherwise the readers may have been killed before they had even begun, and the test would prove nothing. That's the lesson [from Part VI](../rag/breaking.md).

> [!NOTE]
> **What could be different**
>
> - **Progress in our own database.** We could store how far we got in the same transaction as the events, and forget the broker's commit. [Part V](../broker/once.md#the-other-way-one-transaction) shows how. The rule with the last entry
>   does the same job for us, and also recognises events that `resend` brings back with a new offset.
> - **Calling directly from the reader**, without a table. Then one customer's slow server holds up a partition, and a call that must be repeated for three days has to be remembered somewhere.
> - **A list of the ids that we've seen**, instead of one number per account. It recognises repeats, but not gaps, and it grows with every event.

> [!TIP]
> **Try it**
>
> TRY

## Exercises

EXERCISES

<details>
<summary>Solution</summary>

SOLUTION

</details>
