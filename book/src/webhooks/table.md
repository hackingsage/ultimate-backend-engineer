# From the Broker to the Table

> **Source:** `webhooks/webhooks/read.py`, `webhooks/webhooks/release.py`, `webhooks/webhooks/broker.py`,
> `webhooks/webhooks/migrations/0001_init.sql`, `webhooks/tests/test_read.py` · **You'll learn:** reading as a member of a group, which of
> two commits comes first, how to release events in order when one is missing, and what to do with an event that nobody can use.

The broker keeps the news for seven days, and it doesn't know who wants them. We need to know, for months if we have to: which event goes
to whom, did it arrive, and what comes after it. That belongs in a table. `read` is the program that carries the events over.

## A member of the group

`read` is a member of the broker's group `webhooks`, as in [Reader Groups](../broker/groups.md). You can start two of them, and each gets
half of the partitions.

```python
{{#include ../../../webhooks/webhooks/read.py:read}}
```

A **`TaskGroup`** runs several tasks side by side, and has a rule: if one fails, the others are cancelled, and the block ends with the
error. That's exactly what we need here. There's one task for each partition, and one for the heartbeats. Whichever of them hears first
that the group has changed raises `Rejoin`. Then all of them stop, and we join again. (`except*`, with a star, is there because several
tasks can fail at once.)

Why do the heartbeats have a task of their own? If the database is slow, `follow` waits. The broker mustn't take that for a dead reader.

## Two commits

```python
{{#include ../../../webhooks/webhooks/read.py:follow}}
```

There are two commits in here. `save` commits a transaction in Postgres. `broker.commit` tells the broker how far we are. They're two
different systems, so no transaction can hold both together. We can die between them.

> [!IMPORTANT]
> **Pause and predict**
>
> What happens if we die between the two? And what if they were the other way round?

This way, the events are in the table, and the broker doesn't know. The next reader gets them again. The other way round, the broker
thinks we have them, and we don't. Nobody would ever ask for them again. So it's the rule from [Part V](../broker/once.md): first the
work, then say that you did it. The price is that events come twice, and we have to recognise them. `test_stopped_between_the_two_commits`
stops a reader at exactly this point.

## Released in order

Each event carries the id of its entry, and `previous`, the id of the account's entry before it. The rest is a comparison with one number
that we remember for each account: the last entry that we **released**. Releasing an event means writing down its deliveries, one for each
endpoint that wants it. From then on, it's on its way.

```sql
{{#include ../../../webhooks/webhooks/migrations/0001_init.sql:events}}
```

There are three cases. Say that the last released entry of the shop's account is 40:

| What comes | | What we do |
|---|---|---|
| entry 38, or 40 | a **repeat**: it isn't newer than 40 | drop it |
| entry 45, previous 40 | the **next** one | save it, release it, and remember 45 |
| entry 52, previous 45 | a **gap**: 45 is missing | save it, and let it **wait** |

When 45 arrives after all, it's released, and so is 52 right after it. An account's entries aren't 1, 2, 3, because all accounts share the
counter. Without `previous`, nobody could know that there's something between 40 and 52.

```python
{{#include ../../../webhooks/webhooks/release.py:store}}
```

`release` then walks along the chain. From the last released entry, it looks at the account's lowest event that waits. Is its `previous`
the one where we stand? Then it's released, and we stand there now. If not, we stop:

```python
{{#include ../../../webhooks/webhooks/release.py:release}}
```

`with recursive` is SQL's way to write a loop: the second half runs again and again, each time on what the last round found, until it
finds nothing.

All of this happens in one transaction: the events, their deliveries, and the new number. Either everything is saved, or nothing.

> [!IMPORTANT]
> **Pause and predict**
>
> Finished events are deleted after 30 days. Why do we never delete a row of `released`? It's one row for each account, forever.

Because old events can come back. An operator runs `api events resend --since` with a date three months ago, and the broker gets them all
once more. The events are gone from our table, so the table can't tell us that we've had them. The one number can: they aren't newer than
it. Without the row, an account would look new, and the shop would hear about all its payments of the last three months a second time.

And a really new account? It has to start somewhere. The ledger may have been running for years before there were any webhooks. If nobody has
registered the account, the first event that we see is where we begin, and nobody misses the ones before.

But if somebody *has* registered it, a missing first event is a lost event. Our first version took the first one that arrived for the first one
there is, and the reviewer showed what follows: entries 1 to 3 get lost, 4 arrives, and nobody ever hears about the others, not even after a
`resend`. So when an endpoint is created, we ask the ledger for the account's latest entry, and write that down as the beginning:

```python
{{#include ../../../webhooks/webhooks/release.py:begin}}
```

That's why `lock` tells 0 and `None` apart. 0 means "registered, and it had no entries yet". `None` means "never heard of it".

## Why we don't stop

In [Part V](../broker/once.md#the-rule), the rule for a gap was: *stop, and say so*. Now we save the event and go on. Did we change our
minds?

No. That rule was for a reader that has only one place for its progress: how far it got in the partition. If it skips a gap, it can never
come back. But one partition carries many accounts. If we stopped there, one missing event of one account would hold up everybody else's
news. We have a table, so we can do better: write down what waits, and go on with the others.

What didn't change is that nobody applies an event after a gap, and that somebody hears about it. Normally nothing is ever missing. But if
`read` was down for longer than the broker keeps its events, they're gone there. Then `follow` logs `EVENTS LOST`. And as long as anything
waits, `warn` says so once a minute:

```python
{{#include ../../../webhooks/webhooks/read.py:waiting}}
```

From when must the ledger send again? Our first version said "before the time at which the oldest one began to wait". That's wrong: what's
missing is *older* than what waits. So `missing_since` looks at the account's last event that did arrive. Everything missing came after that.

The ledger never deletes an entry. So `api events resend` can always fill the gap, and everything after it is released, in order. Until
then, customers see such events as `waiting` in the list of their deliveries, with the reason. But a gap only shows when something comes
*after* it. If the account's newest event is the one that was lost, nothing waits, and the line with `EVENTS LOST` is the only sign. So
when you see it, don't wait for the other one: run `resend`.

> [!WARNING]
> **Common mistake: giving up on the gap after a while**
>
> "If it hasn't come after an hour, release the rest." It's tempting, because then nothing is ever stuck. But the missing event may come
> after an hour and one minute, and then it's a repeat, and is thrown away. The shop never hears of that payment, and neither do we.

## Something that isn't an event

What if the broker has something for us that we can't use at all? No account, or an entry that's text? If we try again, it fails again.
And again, forever, and everything behind it in the partition waits.

```python
{{#include ../../../webhooks/webhooks/read.py:save}}
```

`valid` looks at what we need, and skips what hasn't got it, with an error in the log. But some values look fine to Python, and only
Postgres refuses them, like text with a zero byte in it. Then the whole batch fails, and we don't know because of which event. So `save`
cuts the batch in halves, and tries each of them. The bad one ends up alone, and is skipped. The others are saved, in order.

Skipping an event is a big decision. If it did belong to an account, the next event of that account has a gap before it, and waits, and
the log repeats that every minute, until somebody looks into it. So it isn't lost silently.

## Who locks what first

Two readers may work on the same account at the same moment: the group has just changed, and the old owner of a partition hasn't noticed
yet. So `store` begins with `lock`, and only then decides anything. Whoever comes second waits, and then reads the number that the first
one wrote.

How do you lock the row of an account that has no row yet? With an `insert`. If somebody else has inserted the same account and hasn't
committed, Postgres lets ours wait. That's why `lock` isn't a `select … for update`: it would find nothing, lock nothing, and both readers
would think they're the first.

Behind that come more locks: the endpoints, so that nobody deletes one while we write a delivery for it, and their lanes, which are [the
next chapter](lanes.md). Several programs take several locks, so everybody takes them in the same order: accounts by id, then endpoints,
then lanes. You know what happens [otherwise](../api/transactions.md#the-version-that-gets-stuck).

```python
{{#include ../../../webhooks/webhooks/release.py:deliver}}
```

## Killed at random

Does it work? `test_killed_again_and_again` starts two real readers and the real broker, and a made-up ledger that never stops sending.
Sixteen times, after one to three seconds, it kills one of the readers. Two times out of three, it kills the broker as well. At the end,
every event must be in the table exactly once, and the deliveries of each account must be in order, with none missing.

The test also counts the kills before which something new had been saved. There must be more than five.
Otherwise the readers may have been killed before they had even begun, and the test would prove nothing. That's the lesson [from Part
VI](../rag/breaking.md).

> [!NOTE]
> **What could be different**
>
> - **Progress in our own database.** We could store how far we got in the same transaction as the events, and forget the broker's commit.
>   [Part V](../broker/once.md#the-other-way-one-transaction) shows how. The rule with the last entry does the same job for us, and also
>   recognises events that `resend` brings back with a new offset.
> - **Calling directly from the reader**, without a table. Then one customer's slow server holds up a partition, and a call that must be
>   repeated for three days has to be remembered somewhere.
> - **A list of the ids that we've seen**, instead of one number per account. It recognises repeats, but not gaps, and it grows with every
>   event.

> [!TIP]
> **Try it**
>
> Let's lose an event on purpose, with the programs and variables from [the first chapter](first-call.md). Stop the broker with Ctrl+C.
> Now two transfers pile up in the outbox, and we delete the first one's row for the shop:
>
> ```powershell
> Send "$ledger/transfers" @{ from_account = $shop; to_account = $taxes; amount = 100; currency = "INR" } $token "gap-1"
> Send "$ledger/transfers" @{ from_account = $shop; to_account = $taxes; amount = 100; currency = "INR" } $token "gap-2"
> $psql = "C:\Program Files\PostgreSQL\18\bin\psql.exe"
> & $psql "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev" -c "delete from outbox where entry_id = (select min(entry_id) from outbox)"
> ```
>
> Start the broker again, wait ten seconds, and ask what became of the second one:
>
> ```powershell
> $me = @{ Authorization = "Bearer $token" }
> (Invoke-RestMethod "$hooks/endpoints/$($endpoint.id)/deliveries" -Headers $me).waiting
> ```
>
> It's `waiting`, "an earlier event of this account has not reached us yet", and `receive` hasn't heard of it. Within a minute, `read`
> complains: "1 events wait because an earlier one of their account is missing". Now be the operator, in the `api` folder, with the
> ledger's `DATABASE_URL`:
>
> ```powershell
> $since = (Get-Date).ToUniversalTime().AddHours(-1).ToString("yyyy-MM-ddTHH:mm:ssZ")
> go run . events resend --since $since
> ```
>
> Both events arrive at the shop, in order. Everything else from the last hour came once more too, and nobody noticed.

## Exercises

1. Send the broker something that isn't an event. In the `broker` folder: `go run . cli produce http://127.0.0.1:9001 ledger.entries junk
   '{\"hello\": 1}'`. What does `read` say? Does the next transfer still arrive?
2. In `follow`, move the line with `broker.commit` above the one with `save`. Run `.venv\Scripts\python -m unittest tests.test_read -k
   database_fails`, and then the same with `-k again_and_again`, which takes about two minutes. What do they say? (`TEST_DATABASE_URL` is the
   same as in [the last chapter](whose.md#exercises).)
3. Put that back. In `release`, replace `where next.previous = chain.entry` by `where true`. Which tests of `tests.test_release` fail, and
   what would a customer notice?

<details>
<summary>Solution</summary>

1. `skipped a malformed event: {'hello': 1}`, as an error. The next transfer arrives as always.
2. The first test fails at once. The table wasn't there, nothing was saved, and the broker was told that everything is done: `{0: 18, 1:
   6, 2: 15, 3: 11} != {}`. The second one waits a minute for events that never come, and ends with a `TimeoutError`. It did so both times
   that I tried.
3. Three of them. In the one about the gap, the lane gets the entries `[1, 3, 5]` instead of `[1]`. The customer hears about 3 and 5, and
   when 2 comes at last, it isn't newer than 5, so it's dropped as a repeat. That payment is never reported, and nothing in our log says
   so.

</details>
