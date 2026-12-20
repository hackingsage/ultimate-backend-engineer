# Chaos

> **Source:** `queue/chaos_test.go`, `queue/upkeep.go`, `queue/metrics.go`, `queue/cmd/bench/main.go` · **You'll learn:** testing by
> killing things, what to watch on a queue, how fast ours is, and a delete that read the whole table.

We've made many promises. A job is never lost. Two workers never get the same one. A transfer pays once. Each has its own small test. But the real world doesn't break one thing at a time.

## Killing things at random

```go
{{#include ../../../queue/chaos_test.go:chaos}}
```

Everything in it is real: the ledger from Part I, two copies of the queue, four workers, all as separate programs. For six seconds, while the jobs are being done, one of the queue's six programs is killed every 300 milliseconds or so, and started again. No warning and no cleanup.

> [!IMPORTANT]
> **Pause and predict**
>
> We can't know what will happen in such a run. So what can the test check?

**Invariants**, as in [Transactions](../api/transactions.md). Every job is `done`. The second account holds exactly 3,000. The ledger's own `reconcile` finds nothing. *How* it got there doesn't matter.

There's one more check, and it's my favourite. The test asks the ledger how often it said "201" to a transfer. That number must be *higher* than 3,000: some payments have to be sent a second time after they had already worked. If
that never happened, the test would pass and prove nothing. A typical run says:

```text
16 rounds of killing; of 3000 jobs, 96 needed more than one attempt, and 33 payments were sent again after they had worked
```

### Can it fail?

I gave each attempt a random idempotency key, which is the bug from [It Will Run Twice](twice.md):

```text
3026 arrived, want 3000
```

Twenty-six payments too many, and no error in any log. You'd hear of it from a customer, weeks later.

An earlier version of this test killed one random program at a time, and it only checked that *some* job had needed a second attempt. With the bug in place, it reported 3,006 in one run. And in another, it **passed**. The dangerous moment, after the
payment and before the report, is very short, and no kill had hit it.

So now the test aims. When it kills a queue server, it waits 50 milliseconds and then kills one of that server's workers. In between, the worker goes on paying and can't tell anybody. Since then, the bug was caught in four runs out of four.
Random tests find what you didn't think of. For what you *did* think of, don't leave it to chance.

My first attempt at this sabotage was wrong, by the way. I used the current time as the key, and *fewer* payments arrived: 2,788. Probably several jobs got the same key, because the clock isn't as fine as you'd think, and the ledger then took them for repeats. Use random numbers when you need something unique.

## What to watch

How do you know that a queue is healthy? Not by its length. A thousand jobs may be one minute of work, or a week's.

```go
{{#include ../../../queue/metrics.go:queue_metrics}}
```

The most useful number is **the age of the oldest job that could be running**. If it stays at a few seconds, all is well, whatever the length. If it grows, the workers can't keep up, or there are none. The second number is the count of `dead` jobs: each of them is somebody's work that didn't happen.

## How fast is it?

Jobs that do nothing, so that we measure the queue and not the work. Median of three rounds, with the slowest and fastest, on the same laptop as before:

| Workers | Jobs taken at once | Jobs per second | Slowest to fastest |
|---|---|---|---|
| 1 | 1 | 1,212 | 1,190 to 1,214 |
| 8 | 1 | 5,899 | 5,655 to 5,905 |
| 32 | 1 | 7,588 | 7,121 to 7,597 |
| 8 | 10 | 10,424 | 10,042 to 10,791 |

> [!IMPORTANT]
> **Pause and predict**
>
> Eight workers that take ten jobs at once beat thirty-two that take one. Why?

Each job needs two requests: take it and complete it. Taking ten at once turns ten of those requests into one. It's the lesson from [Load Testing](../api/testing.md) again: count the trips.

Is 7,500 a lot? Our *ledger* manages about 4,000 transfers per second on a good day. The queue isn't what's holding us back. For most jobs, such as sending an email or making a report, it never will be. If you need a hundred times more, you need the next kind of machine: the message broker, our fifth project.

## The delete that read everything

Finished jobs are deleted after a week, in batches of 1,000. My first version was what anybody would write:

```sql
delete from jobs where id in (select id from jobs where finished_at < … limit 1000 for update skip locked)
```

It passed its test. Then I looked at the plan, with 200,000 rows in the table:

```text
->  Hash Semi Join (actual rows=1000.00 loops=1)
      ->  Seq Scan on jobs (actual rows=200000.00 loops=1)
```

For *each* batch of 1,000, Postgres read the whole table. To delete 100,000 rows, it would have read twenty million. The fix uses `ctid`, the place where a row is stored. Normally that's a bad way to find a row, because it changes. But we've just locked these rows, so they can't move:

```go
{{#include ../../../queue/upkeep.go:delete_old}}
```

A correct result isn't the whole story. Look at the plans of your background jobs too. Nobody waits for them, so nobody complains.

> [!WARNING]
> **Common mistake: chaos only once**
>
> A random test that passed once has checked one story out of millions. Ours runs with every `go test`, on every push. If it ever fails, don't run it again and hope. It has found something, and you may not see it again for a month.

> [!NOTE]
> **What could be different**
>
> - **Break the network and not the programs**: delays, lost answers, half-open connections. Tools such as Toxiproxy sit in between and misbehave on command. It finds other bugs than killing does.
> - **A fixed random seed**, to repeat a failed run exactly. Tempting, but with seven programs the timing isn't repeatable anyway.
> - **Chaos in production.** Netflix became famous for switching off its own servers during working hours. You need to be *very* sure of your invariants first.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run Chaos -v .
> ```
>
> It takes about 15 seconds. Run it three times, and compare the last lines.

## What you've built

The four questions again, and this time the answers belong to two programs together:

1. **What if it happens twice?** It will. The job's id is the ledger's idempotency key.
2. **What if two happen at once?** `skip locked` for jobs and schedules, and a token for every attempt.
3. **What if it stops halfway?** The lease runs out, and somebody else takes over.
4. **How would I know?** The age of the oldest job, the number of dead ones, and `last_error`.

Next comes [the gateway](../gateway/one-door.md). So far, everybody has talked to one ledger at one address. Soon there will be three of them, and something has to stand in front.

## Exercises

1. Let the chaos test kill the *ledger* as well. Which parts of the test have to change? Does it still pass?
2. The test uses `LEASE=2s`. Change it to `LEASE=15s`, and watch how long the test takes. Why?
3. Add a metric for how long finished jobs took, from `first_attempt_at` to `finished_at`. Would you count dead jobs in it?

<details>
<summary><b>Solution hints</b></summary>

1. The ledger must come back at the same address, so it needs a fixed port instead of `:0`, like the queue's. It should pass: to the worker, a killed ledger is just "no answer", and the key makes the retry safe.
2. About 27 seconds instead of 15, on my laptop. The jobs of a killed worker wait until their lease runs out, and nobody can know earlier. The result is the same. That's what "correct but slow" looks like.
3. Use a label for the result. If you mix them, a wave of jobs that die after hours of retries makes it look as if your normal jobs had become slow.

</details>
