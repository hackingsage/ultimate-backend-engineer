# Claiming Without Colliding

> **Source:** `queue/leases.go`, `queue/races_test.go`, `queue/leases_test.go` · **You'll learn:** `for update skip locked`, why
> ordinary locks make a queue slow, and partial indexes.

Fifty workers ask for work at the same moment. There are a thousand jobs. Every job must go to exactly one of them, and nobody should have to
wait. This chapter is one SQL statement, and it's the heart of the whole system.

## The version that gives a job away twice

Find a job that's ready, then mark it as taken:

```go
{{#include ../../../queue/races_test.go:naive}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> You've seen this bug before, in other clothes. What was it called in Part I?

It's the **lost update** from [Transactions](../api/transactions.md): look, then act on what you saw, while somebody else does the same. There,
30 rupees disappeared. Here, two workers do one job.

You know the cure as well: `for update`, which locks the row when you read it.

## The version that stands in line

```sql
select id from jobs where queue = $1 and state = 'ready' order by run_at limit 10 for update
```

Correct. And slow, for an odd reason.

> [!IMPORTANT]
> **Pause and predict**
>
> Worker one locks the ten oldest jobs. Worker two runs the same query a moment later. Which jobs does *it* want?

The same ten, since they're the oldest for everybody. So it waits until worker one commits. Worker three waits for both. Fifty workers,
and they claim one after another, although there are 990 other jobs to choose from.

For a bank account, waiting was right, because everybody needed *that* account. Here, nobody cares *which* job they get.

## Skip what's taken

Postgres has two words for exactly this: **`skip locked`**. If a row is locked, pretend it isn't there and take the next.

```go
{{#include ../../../queue/leases.go:claim}}
```

Finding and taking happen in one statement, so there's no gap between them. The inner part locks up to `max` jobs that nobody else has, and the
outer part marks them.

In most programs, `skip locked` would be a terrible idea. It gives you an answer that's *wrong on purpose*: a list with holes. A report
with holes is a lie. For a queue, it's exactly right.

> [!WARNING]
> **Common mistake: promising an order**
>
> We hand out the oldest jobs first. But two workers take job 1 and job 2, and job 2 may well finish first. Or job 1 fails and comes back a
> minute later. If your jobs only work in order, a queue like this is the wrong tool. The message broker, our fifth project, keeps order.

### Why `with`, and not a subquery

You could write it shorter: `update jobs … where id in (select … limit 10 for update skip locked)`. Then Postgres may run the inner query *again for each row*, if it
likes that plan better. Each time, it skips what's locked and finds ten others, so you get more jobs than you asked for. I tried that version and couldn't make it fail. But
"it worked when I tried it" depends on the plan that Postgres chose on that day.

A `with` query that locks rows always runs exactly once. The word `materialized` says so for the reader. Postgres would do the same without it.

## An index for a queue

```sql
{{#include ../../../queue/migrations/0001_init.sql:indexes}}
```

A queue's table has a peculiar shape. A million jobs are done, and perhaps twenty are ready. The only query that matters wants the twenty.

`where state = 'ready'` makes a **partial index**: it contains only the ready jobs. However long the history grows, this index doesn't grow with it.

There's one condition. When a job is taken, its old entry stays behind until Postgres has cleaned up, and Postgres can't clean up what a long-running transaction might
still want to see. One forgotten transaction, open since this morning, can fill a queue's index with dead entries and make every claim slow. It's the best-known problem of queues in
Postgres.

## Proving it

```go
{{#include ../../../queue/leases_test.go:claim_once}}
```

As always, I broke the code to see whether the test would notice. With no lock at all, jobs were claimed two, three and four times. With `for update` but
without `skip locked`, *this* test still passes, and it should: nothing is claimed twice, it's only slow. Another one fails, `TestClaimDoesNotWait`.
Two different promises need two tests.

> [!NOTE]
> **What could be different**
>
> - **Advisory locks**: lock the job's number instead of its row. It was the usual way before `skip locked` arrived, in 2016.
> - **A single dispatcher** that hands out all jobs by itself. Then nothing can collide, and everything stops when it stops.
> - **One table per queue.** Our queues share one, and the index starts with the queue's name. It's simpler, and one very busy queue can slow the
>   others.

> [!TIP]
> **Try it**
>
> Be two workers, in two `psql` windows on the `queue_dev` database. Stop the real worker first, and add three jobs. In both windows:
>
> ```sql
> begin;
> select id from jobs where state = 'ready' order by run_at limit 1 for update skip locked;
> ```
>
> Two different ids. Now `rollback;` in both, and try it without `skip locked`. The second window hangs until you end the first one's
> transaction.

## Exercises

1. Change `for update skip locked` to `for update` in `claimSQL` and run `go test -run Claim .` Which test fails, and what's the error?
2. Remove the locking words completely. Why does the job go out several times, although the claim is a single statement?
3. Somebody wants priorities: urgent jobs first. Change the query and the index. What happens to ordinary jobs if urgent ones never stop coming?

<details>
<summary><b>Solution hints</b></summary>

1. `TestClaimDoesNotWait`, with a timeout: it waits for a row that another transaction holds.
2. Both statements find the same ids first. The second then waits to update the row, and when it may, it doesn't ask again whether the job is still
   `ready`. A single statement isn't a single moment.
3. `order by priority desc, run_at, id`, with the index in the same order. They starve. One way out is to let a job's priority grow with its age.
   Another is separate queues with their own workers, which needs no new code at all.

</details>
