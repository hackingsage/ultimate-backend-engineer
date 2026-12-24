# What Waits?

> **Source:** `webhooks/webhooks/lanes.py`, `webhooks/webhooks/migrations/`, `webhooks/tests/test_no_order.py`,
> `webhooks/tests/test_lanes.py` · **You'll learn:** what has to wait when a call fails, a version that gets it wrong, a row that is a lock,
> two races at the same moment, a deadlock that we built ourselves, and a fair way to share.

[The last chapter](table.md) ended with a table of deliveries: this event, to that address. Now somebody has to make the calls. As long as
they all succeed, that's easy. But one day a call fails, and we'll try again in a few seconds. What do we do with all the others in the
meantime?

## Three answers

| What waits? | What's good | What's bad |
|---|---|---|
| **A.** Everything for that address | Perfect order | One event that the server can't handle holds up all the others, for days |
| **B.** Nothing | Simple and fast | Events arrive in any order |
| **C.** Only the news about the same account | Order where it matters | We must keep track of each account at each address |

This was a real decision, and the author of this project, Arul, made it: **C**. The ledger keeps one account's entries in order, and the
broker [keeps order per key](../broker/partitions.md#order-per-key-and-only-per-key), with the account as the key. C carries that promise
through the last step. And between two accounts, nobody ever promised an order.

But is B really that bad? Let's build it.

## Version B, wrong on purpose

```python
{{#include ../../../webhooks/tests/test_no_order.py:version_b}}
```

It takes everything that's pending, oldest first. If a call fails, that delivery rests for five seconds. The others don't care.

On the other side there's a simple receiver, like many that you'd find out there:

```python
{{#include ../../../webhooks/tests/test_no_order.py:believer}}
```

It believes the last message it heard. And its very first call finds it busy.

> [!IMPORTANT]
> **Pause and predict**
>
> An account has 40. Then 25 are spent, so it has 15. That makes two events, "the balance is 40" and "the balance is 15". The first call is
> refused, all others are accepted. What does the receiver believe in the end, with version B?

The 40 is refused, and rests. The 15 is accepted. Six seconds later the 40 comes again, and this time it's accepted. The last message says
40, so the receiver believes 40. The account has 15.

```python
{{#include ../../../webhooks/tests/test_no_order.py:no_order_tests}}
```

What makes this nasty is that *every call was accepted in the end*. No log shows an error. If nothing else happens on this account, no other
message will ever correct it, and a shop will sell on credit that isn't there.

You could say that the receiver is to blame. It could look at the entry's number and ignore older ones, and [our own example
does](receiver.md). But we don't write our customers' receivers. The careful ones survive disorder. For all the others, we keep the order.

## Lanes

A **lane** is one account at one endpoint. Think of a supermarket: each lane has its own line, and only the first customer in a line is
served. If something is wrong at one till, that line stands still, and the others move on. The whole rule is one sentence:

**Only the oldest unfinished delivery of a lane may be sent.**

```mermaid
flowchart LR
    subgraph E["one endpoint"]
        subgraph L1["lane: account 1"]
            direction LR
            A1["entry 7<br/>failed, waits 10 s"] ~~~ A2["entry 9<br/>waits for 7"] ~~~ A3["entry 12<br/>waits for 9"]
        end
        subgraph L2["lane: account 2"]
            direction LR
            B1["entry 8<br/>on its way"] ~~~ B2["entry 10<br/>waits for 8"]
        end
    end
```

Each lane has a row of its own:

```sql
{{#include ../../../webhooks/webhooks/migrations/0001_init.sql:lanes}}
```

The deliveries themselves don't say when they're due. The *lane* does, in `next_at`, because only one of its deliveries can ever be next. If
`next_at` is null, there's nothing to send. `leased_until` and `token` are a **lease**, as in [the job
queue](../queue/leases.md#a-lock-with-an-end): somebody is working on this lane, until then. The next chapter is about that.

Adding news to the end of a lane:

```python
{{#include ../../../webhooks/webhooks/lanes.py:add}}
```

`coalesce` returns its first value that isn't null. So an empty lane becomes due now, and a lane that's waiting for its next try goes on
waiting. A new event is no reason to call a broken server sooner.

## The oldest of each lane

A deliverer has some free places and asks for work. This statement is long, but it has only four steps:

```python
{{#include ../../../webhooks/webhooks/lanes.py:claim}}
```

1. `open`: the active endpoints, and how many calls each may still get.
2. `picked`: for each of them, the first lanes that are due.
3. `locked`: lock those rows. [`skip locked`](../queue/claiming.md#skip-whats-taken) is an old friend: whatever another deliverer is just
   taking, we leave alone. Between step 2 and step 3, that other one may have taken a lane *and* committed. So the conditions are checked
   once more, on the locked row.
4. The `update` writes the lease.

Only now do we look for the oldest delivery of each lane that we got:

```python
{{#include ../../../webhooks/webhooks/lanes.py:oldest}}
```

Why not in the same statement? In PostgreSQL's normal mode, a statement sees the database as it was when the *statement* began. While ours
was running, somebody may have finished entry 7. Our picture would still show it as pending, and we'd send it again. A statement that starts
after the lock is ours sees what's true now, and nobody can change it any more.

## At the same moment

When a call was accepted, we write that down, and the lane goes on. This is the first half of `report`. The second half, for failures, comes
in [Trying Again for Three Days](three-days.md):

```python
{{#include ../../../webhooks/webhooks/lanes.py:report_accepted}}
```

And `_go_on` asks: is there another one?

```python
{{#include ../../../webhooks/webhooks/lanes.py:go_on}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> A lane has one delivery, and its call has just been accepted. `report` looks for another one, finds none, and sets `next_at` to null. In
> the same moment, the reader adds a new event to this lane. It finds that `next_at` is set, and leaves it alone. Suppose neither of them
> locks anything. What happens to the new event?

Nothing, and that's the problem. The delivery is in the table, but its lane says "nothing to send". No deliverer looks at it, until some
later event of the same account happens to wake the lane. Nobody gets an error.

That's why **the lane's row is the lock**. Both sides must take it first, and keep it until they commit. So one of them is always first:

- **The reader is first.** `report` waits at its `for update`. When it gets the row, the new delivery is committed, and `_go_on` finds it.
- **The report is first.** The reader waits at its `insert … on conflict`. When it gets the row, `next_at` is null, and it sets it to now.

A test for such a moment can't rely on luck. It has to *build* the moment:

```python
{{#include ../../../webhooks/tests/test_lanes.py:added_first}}
```

The first connection adds the event and doesn't commit yet. Then the report starts, and `blocked` waits until Postgres says that somebody is
standing at a lock. Only then does the `async with` block end, which commits. A second test does it the other way round.

## Waiting in a circle

`report` locks the endpoint first, and then the lane. It needs both: several calls to one endpoint can fail at the same time, and each has
to see the failures that the others have counted.

Whoever takes several locks has to think about the [deadlock](../api/transactions.md#the-version-that-gets-stuck): I hold what you want, you
hold what I want, and we both wait. The cure is the one from Part I. Everybody takes them in the same order. Ours stands at the top of
`lanes.py`:

**the endpoint, its lanes by account, their deliveries, the events.**

We knew that, and built a deadlock anyway. When an endpoint has been disabled for more than 30 days, a cleanup deletes the news it missed,
and writes down in the endpoint that something is gone. Our first version did that in the natural order: delete the deliveries, then update
the endpoint.

```mermaid
sequenceDiagram
    participant C as the cleanup
    participant P as Postgres
    participant D as the customer deletes the endpoint
    D->>P: delete the endpoint: locks its row
    C->>P: delete old deliveries: locks them
    D->>P: … and everything that belongs to it
    Note over D: waits for the deliveries
    C->>P: update the endpoint
    Note over C: waits for the endpoint
```

Look at the right side: who wrote that second step? Nobody. `on delete cascade` in the table did. One `delete from endpoints` takes locks in
three tables, in an order that isn't written in any of our Python files. When you list the locks that your program takes, the database's own
steps belong on the list.

Today, a customer who deletes an endpoint doesn't start that statement any more. It had one more flaw: with 300,000 deliveries it took 6
seconds, and everybody whose news came in the same batch waited too. Now `remove` only marks the endpoint, and takes its accounts away, so that
it's gone for its owner. The cleanup deletes the rows later, a thousand at a time, and keeps to the same order.

This is the repaired version. It locks the endpoint before it touches a delivery:

```python
{{#include ../../../webhooks/webhooks/lanes.py:missed_news}}
```

I put the old order back in, in a copy, and ran the test for it. After a second of waiting, Postgres looks for a circle, finds one, and ends
one of the two with an error:

```text
psycopg.errors.DeadlockDetected: deadlock detected
DETAIL:  Process 20432 waits for ShareLock on transaction 4626832; blocked by process 13716.
Process 13716 waits for ShareLock on transaction 4626833; blocked by process 20432.
```

`claim` starts in the middle, with the lanes, and doesn't lock the endpoint at all. It may, for two reasons. It *skips* what's locked and
never waits there. And it never asks for a lock that comes earlier in the list. Who doesn't wait can't be part of a circle.

> [!WARNING]
> **Common mistake: "the lock order is documented" as a proof**
>
> A comment about the order says what you *meant*. Our test for this holds the endpoint, starts the cleanup, and then deletes the endpoint.
> Write one for each pair of jobs that can meet on the same rows.

## A hundred thousand in line

A big customer comes back after an outage, with 100,000 lanes due. A small customer has one event. Who gets the next free place?

If we take whatever has been due the longest, the big one gets all of them for a long time. So the endpoints **take turns**. Look at `order
by open.busy + due.turn` in `claim`. `turn` numbers the lanes of each endpoint: its first, its second, and so on. `busy` is how many calls
it has on their way already. Everybody's first call comes before anybody's second, and `random()` decides between equals.

And it has to be quick. The index `lanes_endpoint_due_idx` is sorted by endpoint, then by `next_at`. So `cross join lateral`, which runs a
small query for each endpoint, reads at most four rows from the front of each line, and never sees the 99,996 behind them. I ran
`test_quick_with_100_000_due_lanes` on the laptop (Intel Core Ultra 9 185H, Windows 11): with 100,000 due lanes at one endpoint and 1,000
others, the median of 20 claims was 4.9 milliseconds in one run, and 11.4 in another, when the laptop was busy with other things.

The price is in the `shortcut:` comment. Each claim visits every active endpoint, also those with nothing to do. With tens of thousands of
endpoints, you'd want a list of those that have something due.

> [!NOTE]
> **What could be different**
>
> - **Version B with better receivers.** Many webhook services don't promise any order, and tell their customers so. It's cheaper, and
>   honest. Then the documentation has to explain how to sort it out, and the event has to carry a number to sort by.
> - **Send no balance at all.** "Something changed on account 7, please ask" can't be out of date. But then each call makes the customer
>   call us.
> - **A lane for each endpoint** would be version A. For a customer who copies the whole ledger, that might even be right.

> [!TIP]
> **Try it**
>
> With everything running as in [the first chapter](first-call.md#setting-up), stop `receive`. In the terminal where you have `$token`, make
> three transfers:
>
> ```powershell
> 1..3 | ForEach-Object {
>     Send "$ledger/transfers" @{ from_account = $shop; to_account = $taxes; amount = 10; currency = "INR" } $token "lane-$_"
> }
> ```
>
> After a few seconds, look at the lane and its deliveries:
>
> ```powershell
> $psql = "C:\Program Files\PostgreSQL\18\bin\psql.exe"
> $db = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_dev"
> & $psql $db -c "select left(account::text, 8) as account, next_at - now() as due_in, leased_until from lanes"
> & $psql $db -c "select id, entry, state, attempts from deliveries where state = 'pending' order by id"
> ```
>
> Mine said:
>
> ```text
>  account  |     due_in      | leased_until
> ----------+-----------------+--------------
>  01a2a89b | 00:00:02.144986 |
>
>  id | entry |  state  | attempts
> ----+-------+---------+----------
>   2 |     3 | pending |        1
>   3 |     5 | pending |        0
>   4 |     7 | pending |        0
> ```
>
> Only the oldest one has been tried. (Entries 4 and 6 are the other halves of the transfers, on the tax account.) Leave it like this if you
> want to go on with [Trying Again for Three Days](three-days.md), or start `receive` again.

## Exercises

1. Copy the folder `webhooks` to `webhooks-copy`, next to it, and leave out `.venv`. In the copy, change `add` so that it does nothing if
   the lane exists: `on conflict (endpoint_id, account) do nothing`. Which event is never sent? Think first. Then set `TEST_DATABASE_URL` to
   `postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_test`, and run in the copy: `..\webhooks\.venv\Scripts\python -m unittest
   tests.test_lanes`.
2. In `_oldest`, change `order by id` to `order by id desc`. What does the receiver from `test_no_order.py` believe now? Run
   `tests.test_no_order`.
3. Meera's endpoint has two accounts, and she moves money from one to the other. Can the news about the money's *arrival* come before the
   news that it left? Is that a bug?

<details>
<summary>Solution</summary>

1. One that arrives after its lane has run empty. The row exists, with `next_at` null, and nobody sets it any more. An account's very first
   news still goes out, so a quick try by hand looks fine. Five tests fail, among them `test_reported_first` with `[] != [100]`: the event
   is in the table, and nobody ever claims it.
2. That the account has 40. `test_with_lanes_it_is_right` fails with `[15, 40] != [40, 15]`. A lane that hands out its newest delivery first
   is worse than version B: there, it took a failed call to mix up the order. Here, two events that wait at the same time are enough.
3. Yes. They're two accounts, so two lanes, and each goes at its own speed. If the call about the first account fails once, the other one
   overtakes it. It isn't a bug: C promises an order for each account, and nothing between them. If Meera needs both halves together, she
   can match them by `transfer`, which is the same in both events.

</details>
