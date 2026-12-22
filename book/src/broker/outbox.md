# The Outbox

> **Source:** `api/migrations/0005_outbox.sql`, `api/transfers.go`, `api/events.go`, `api/races_test.go`, `book/data/broker-bench.txt` ·
> **You'll learn:** why "save, then tell" loses things, a bug that Part I promised, a table that remembers what's still to say, and what
> it costs.

We have a broker. It keeps what it's given, and readers can come and read. Now the ledger has to give it something: one event for every
entry on a customer's account. Webhooks and analytics, two parts from now, will read them.

That sounds like one line of code. Make the transfer, then post the event. It's the hardest part of this whole project.

## Two things that must both happen

A transfer is saved in Postgres. An event is saved in the broker. Two different machines, two different disks. There's no transaction that
covers both.

> [!IMPORTANT]
> **Pause and predict**
>
> The ledger commits the transfer, then posts the event. Find a way to lose the event. Then swap them: post the event first, then
> commit. What goes wrong now?

**Save, then tell.** The transfer is committed. Before the post goes out, the ledger dies, or the broker is down, or the network hiccups.
The money has moved, and nobody will ever hear of it.

**Tell, then save.** The event is out. Now the commit fails: a constraint, a lost connection, a deadlock. Readers have heard of a transfer
that never happened, and a webhook has told a customer about money that isn't there.

Telling inside the transaction, before the commit, is just "tell, then save" again. It also breaks a rule from Part I: [answer only after
the commit](../api/transactions.md). And it holds the account's lock while waiting for another machine.

This is called the **dual-write problem**: writing to two places that can't fail together. The answer is to stop writing to two places.

## The bug that we build first

Here's the idea that everybody has first. The ledger already writes every entry down, with an id that grows. So a background task can read
the entries and send them: "everything after the last id I sent". The request does no extra work, and the task can't lose anything,
because the entries stay in the table. If it dies, it starts again from the last id.

Part I [warned about this](../api/api-design.md). Here's the warning, as a test:

```go
{{#include ../../../api/races_test.go:after_last_id}}
```

Two transfers on four different accounts. The first one is started, but doesn't commit yet. The second one starts after it, and commits.
Then the first one commits too. Step by step:

| | Transfer 1 | Transfer 2 | The task reads "after the last id" |
|---|---|---|---|
| 1 | inserts entries 8 and 9 | | |
| 2 | | inserts entries 10 and 11, commits | |
| 3 | | | sees 10 and 11, remembers 11 |
| 4 | commits | | |
| 5 | | | asks for ids above 11: nothing |

(The numbers are made up; the order is what the test does.) Entries 8 and 9 are never sent.

> [!IMPORTANT]
> **Pause and predict**
>
> Transfer 1 started first, so its entries got the lower ids. Why did the task see them *later*?

Postgres hands out an id when a row is **inserted**. Other connections see the row when its transaction **commits**. Those are two
different moments, and between them anybody else can insert and commit. So a lower id can become visible after a higher one, and a
reader who has already gone past it never looks back. With many transfers at once, it isn't rare. It happens all the time, a little.

The test is deterministic: it doesn't hope for bad timing, it holds a transaction open and makes the bad timing happen. Like the rest of
`races_test.go`, it's **wrong on purpose**. It passes when the bug happens, and fails if somebody "fixes" it.

Part I's paging over one account's entries was safe from this, because `postTransfer` locks the account. Two transfers on the same account
can't overlap. A feed of *all* entries has no such lock.

## A table of things still to say

Instead of remembering a position, we write down what's still to send:

```sql
{{#include ../../../api/migrations/0005_outbox.sql:outbox}}
```

This is the **outbox**: a table, next to the real data, of messages that haven't gone out yet. `postTransfer` fills it in the same
transaction as the transfer:

```go
{{#include ../../../api/transfers.go:outbox_insert}}
```

One statement. `with e as (insert … returning id, account_id)` is a **CTE**, a common table expression: a query with a name that the
rest of the statement can use. Here it inserts the two entries and passes their new ids on to a second insert, into the outbox. The join
with `accounts` keeps only customers' accounts. System accounts, such as the one that deposits come from, have no events: nobody reads
them.

Now there's one write, to one database. The entry and its outbox row are committed together, or neither is. If the transfer fails, no row.
If it succeeds, a row that stays until somebody has sent it.

> [!IMPORTANT]
> **Pause and predict**
>
> Run the same story again. Entries 8 and 9 become visible after 10 and 11. Why can't they be lost now?

The task doesn't remember a position. It sends whatever is still in the table. Rows 8 and 9 stay there, visible or not, until they've
gone out:

```go
{{#include ../../../api/races_test.go:outbox_sends_both}}
```

Same steps, right ending. The bug isn't fixed by being more careful about ids. It disappears because nothing depends on them any more.

## The sender

Something has to empty the outbox. Every ledger runs a small background task for it, the **sender**:

```go
{{#include ../../../api/events.go:sender}}
```

`sendBatch` does five things, inside one transaction:

1. Take a lock (more on it below).
2. Read up to 500 rows, oldest entry first, and build the events from the entries. The event's fields come from the next chapter's
   `event` type.
3. Post them to the broker. `post` only believes a 200 that confirms *every* event.
4. Delete those rows from the outbox.
5. Commit.

> [!IMPORTANT]
> **Pause and predict**
>
> The ledger can die at any line. For each step, say what happens to the events.

| Dies during… | What happens |
|---|---|
| 1 or 2 | Nothing was sent. The transaction is rolled back, the rows are still there, and the next sender sends them. |
| 3, before the broker saved them | The same. |
| 3, after the broker saved them | The broker has them, the rows are still there. They're sent again: a **duplicate**. |
| 4 or 5, before the commit is done | The same: the delete is rolled back, so they go out again. |
| after 5 | Done. Each event went out once. |

Nothing is ever lost, and the price is that some events arrive twice. Readers have to cope with that, and the [next chapter](once.md) shows
how.

`run` calls `sendBatch` in a loop. After a full batch, it goes again at once: there's probably more. After a smaller one, it waits 100
milliseconds. After a failure, a second, and it counts the failure for `/metrics`.

### One lock per schema

There can be several ledgers, all with one database and one outbox. Without the lock, two senders could read the same rows, or worse:
sender A takes account X's entry 8, sender B, a moment later, entry 9. If B's request reaches the broker first, readers see 9 before 8.

So the senders take turns. `pg_advisory_xact_lock` is an **advisory lock**: a lock on a number that means nothing to Postgres, only to us.
Whoever takes it first goes on, the others wait. `xact` means that it's let go at the end of the transaction, by itself, also when the
ledger dies and its connection closes. A lock that a dead program holds forever is the classic trouble with locks, and this kind can't have it.

The lock has two numbers. The first is ours, picked once. The second is a hash of the **schema**, the namespace in Postgres that holds the
tables. Our tests run many ledgers in one database, each in its own schema with its own outbox. With one lock for all, each sender
would wait for the senders of every other ledger. `TestSendersOfOtherLedgersDontWait` holds another ledger's lock, and checks that ours
still sends.

## Always written, sent only when asked

Every ledger fills the outbox, always: it's a migration, not a setting. A setting would be one more thing to forget. A ledger that
lacks it would lose its events, and nobody would notice until a customer asked where their webhook went.

Only the sender is optional. `api serve` starts it when `BROKER_URL` is set. Without a broker, rows pile up. Rows older than 7 days are deleted by the
cleanup that also deletes old idempotency keys (`DELETE /v1/idempotency-keys`, which an admin or a scheduled job calls), so that the table
doesn't grow forever. The entries themselves stay. But if the broker comes back after more than 7 days, readers will see a gap where the deleted
rows were, and stop there, until somebody runs `api events resend` (in the [next chapter](once.md)) for that time. While the broker is away, transfers go on as usual. `outbox_oldest_seconds` in
`/metrics` shows how far behind it is.

## What it costs

Every transfer now writes one or two more rows. How much slower is it? We measured three versions of the ledger: the **old** one, from
before the outbox; the **new** one, with the outbox and no sender; and **send**, with a sender passing everything on to a running broker.
Same laptop as before, an Intel Core Ultra 9 185H with Windows 11, with Postgres, the broker and the load tool all on it. Transfers per
second, 32 clients, 4 seconds per run, in the order they ran:

| Round | Old | New | Send |
|---|---|---|---|
| 1 | 5,769 | 5,111 | 4,416 |
| 2 | 5,517 | 4,907 | **1,684** |
| 3 | 2,470 | 2,024 | 2,220 |
| 4 | 5,725 | 5,318 | 5,344 |
| 5 | 5,082 | 4,152 | 3,757 |
| 6 | 3,750 | 3,913 | 3,865 |

Look across a row, not down a column. The laptop itself changes a lot from round to round: in round 3, *all three* were slow. Within a
round, the outbox cost between 7 and 18 percent in five rounds, and in round 6 it was 4 percent faster, which is noise. Sending on top
of that cost between 1 and 14 percent in three rounds, and was faster in two, by up to 10 percent. And then there's round 2. There, only the sender's run
was slow: a third of the others, with a p99 of 93 ms instead of 13. We don't know why. It didn't come back in three more rounds. It's in
the table because it happened.

With one client, the rounds differed more than the versions (between 303 and 695 transfers per second, for all three), so there's
nothing to read from them. All the lines are in `book/data/broker-bench.txt`.

So: an outbox makes a transfer roughly a tenth slower, on this machine. That's the price of never losing an event, and for a ledger it's
cheap.

## How long does an event take?

A second measurement: a client makes a transfer, and a reader long-polls the broker. How long from the ledger's answer until the reader has
the event? Two hundred transfers, one after the other, three rounds: a median between 100.7 and 101.4 ms, a p95 between 109 and 120 ms,
and the slowest between 160 and 256 ms.

> [!IMPORTANT]
> **Pause and predict**
>
> The broker confirms an event in about half a millisecond (`book/data/broker-bench.txt`, one client, one event per request). Where do the other hundred come from? And why is the median so close to *exactly* 100?

The sender waits 100 ms after a batch that wasn't full. The test's client waits for each event before it makes the next transfer. So the
sender has always *just* sent the last event, and gone to sleep, when the next transfer commits. Every event waits nearly the full 100 ms.
With many clients at once, transfers commit at random moments, so most wait less. Our test is the worst case.

> [!WARNING]
> **Common mistake: one more column instead of a table**
>
> "Add `sent boolean` to `entries`, and set it when it's sent." That works, but it changes the most important table in the ledger, and it
> makes every sender search a huge table for the few rows that aren't sent yet. An outbox stays small: a row lives until it's sent, then
> it's gone. Keep the record of what happened apart from the list of what's still to do.

> [!NOTE]
> **What could be different**
>
> - **Wake the sender instead of polling.** The queue does this in [Waking Up](../queue/waking.md): Postgres's `LISTEN`/`NOTIFY` lets
>   the transaction tell the sender "there's something new", delivered at the commit. The 100 ms wait would go. We'd need
>   the slow path anyway, because a notification can be missed, and 100 ms was good enough for webhooks.
> - **Read Postgres's own log.** Every commit is written to the write-ahead log first. Tools such as Debezium read it and turn each change
>   into an event: **change data capture**. No outbox table, but you're tied to the database's internals, and an event looks like a row,
>   not like something that a reader understands.
> - **A broker with transactions.** Kafka can make "read, process, write" atomic, as long as everything is in Kafka. Our ledger's truth is
>   in Postgres, so that doesn't help us.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -run "AfterLastID|OutboxSendsBoth|SendersOfOtherLedgers" -v .
> ```
>
> (In the `api` folder.) `TestOutboxWithoutBroker` shows the other half: without a sender, every customer's entry waits in the outbox.

## Exercises

1. In `outboxLockSQL`, replace `hashtext(current_schema())` with `0`, and run `go test -run SendersOfOtherLedgers .` What happens, and
   why would a real system with one ledger never notice?
2. In `sendBatch`, move the `delete` before the `post`. Does any test fail? Should one?
3. Why does `postTransfer` add the outbox row in the *same statement* as the entries, and not in its own `insert` afterwards? Would that be
   wrong?

<details>
<summary>Solution</summary>

1. The test fails with "our sender waits for another ledger's": now all ledgers in the database share one lock, and the other one is
   holding it. With one ledger per database, there's only ever one outbox, so it makes no difference. The trouble only shows when many
   ledgers share a database, as in our tests and in the chaos test.
2. No test fails, and none should. Inside the transaction, the order doesn't matter: nobody else sees the delete before the commit, and if
   `post` fails, the rollback brings the rows back. What matters is that the *commit* comes after the broker's answer.
3. It wouldn't be wrong: it's the same transaction either way, so the entries and the outbox rows still commit together. The CTE saves a
   trip to the database, and it hands over the new ids without bringing them to Go and back.

</details>
