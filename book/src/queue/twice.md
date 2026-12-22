# It Will Run Twice

> **Source:** `queue/ledger.go`, `queue/ledger_test.go`, `api/cleanup.go` · **You'll learn:** why "exactly once" can't be promised, what
> to promise instead, and how two sensible rules can add up to a disaster.

## The unlucky moment

A worker does its job in two steps: make the transfer, then tell the queue. They happen in two different systems, so there's always a moment in between.

```mermaid
sequenceDiagram
    participant Q as Queue
    participant W as Worker
    participant L as Ledger
    Q->>W: here's job 7
    W->>L: transfer 30
    L->>W: 201, done
    Note over W: power cut
    Note over Q: ...silence. The lease runs out.
    Q->>W: here's job 7 (another worker)
    W->>L: transfer 30
```

> [!IMPORTANT]
> **Pause and predict**
>
> What if the worker told the queue *first*, and made the transfer after that?

Then a crash in between means that the queue says "done" and nobody was paid. You can choose which mistake you get:

- **At least once**: do it, then report. It may happen twice.
- **At most once**: report, then do it. It may not happen at all.

There's no third order. "Exactly once" would need both steps to happen in one instant, and they're on different machines. When a product promises exactly-once, read the
small print. It nearly always means *at least once, plus a way to make repeats harmless*.

That's what we do too. Losing a payment silently is worse than trying twice, so the queue promises **at least once**. And the job has to be safe to repeat.

## Making it safe

Part I built the tool for this. The ledger remembers **idempotency keys**. All we need is a key that's the same for every attempt of one job, and different for
every job.

> [!IMPORTANT]
> **Pause and predict**
>
> We've had one all along. What is it?

The job's id.

```go
{{#include ../../../queue/ledger.go:transfer}}
```

One line. If the first attempt got through, the ledger finds the key and repeats its answer. The worker can't even tell the difference, and doesn't need to.

```go
{{#include ../../../queue/ledger_test.go:pays_once}}
```

And here's the same thing with a new key for each attempt. This test *passes when the bug happens*:

```go
{{#include ../../../queue/ledger_test.go:pays_twice}}
```

This is the moment when the two projects click together. Neither of them can prevent a double payment alone. The queue guarantees that it *will* be tried again, and the
ledger guarantees that trying again is harmless.

## Two good rules that make a bad one

The ledger's keys fill up its disk, so they have to go at some point. Part I left that open. Now we have a queue, and a daily job, `ledger.cleanup`, can do it:

```go
{{#include ../../../api/cleanup.go:cleanup}}
```

`deleteOld` runs one of these deletes in batches until nothing is left or its time is up. The second query, for the `outbox`, came later,
with the message broker: when the keys are done, the same cleanup drops outbox rows that waited more than 7 days for a broker. [The
Outbox](../broker/outbox.md) explains why that loses nothing.

Meanwhile, the queue lets you run a dead job again.

> [!IMPORTANT]
> **Pause and predict**
>
> Put the two together. Describe a Tuesday on which somebody gets paid twice, although both programs work exactly as designed.

A job's transfer gets through, but all its reports are lost, and it ends up `dead`. Five weeks later somebody tidies up, sees a dead payment, and presses "run again". By then
the ledger has forgotten the key. To the ledger, it's a brand-new transfer.

Neither program has a bug. The bug is *between* them. So there's a rule, and it's about both: **the ledger must remember for longer than a job can be tried.** It keeps keys for at least 30
days. The queue refuses to rerun a job whose first attempt was more than 14 days ago.

> [!IMPORTANT]
> **Pause and predict**
>
> I thought that was enough, and wrote a test that added up the longest possible waits between retries. Find the hole. A hint: what if *nothing happens* for a month?

Suppose a job is tried once, pays, and its worker dies. Then somebody goes on holiday and switches everything off. 31 days later the worker starts again. The job is `ready`, as it has been all along, and so is the
overdue cleanup. The cleanup forgets the key, and then the job pays again. No rerun, no long retries. A reviewer did exactly this, and the balance went from 100 to 200.

My test had silently assumed that there's always a worker. So now the queue looks at the *age* and not at the number of retries. `claim` doesn't hand out a job 20 days after its first attempt, and a background task
tells you about it:

```go
{{#include ../../../queue/upkeep.go:retire}}
```

```go
{{#include ../../../queue/age_test.go:too_old}}
```

Another test keeps the numbers of both programs in the right order:

```go
{{#include ../../../queue/ledger_test.go:key_outlives_job}}
```

It reads the ledger's source code, which is crude. But if anybody changes either number, something turns red. The alternative is a comment that says "don't forget to…", and people
forget.

> [!WARNING]
> **Common mistake: counting from when the job was created**
>
> My first design said "within 14 days of being created". But a job can be created in January to run in June. The ledger first sees its key in June, so that's when the clock has to
> start. We store `first_attempt_at` for exactly this, and it must never be set a second time. `TestFirstAttemptIsKept` watches over that, because nothing else would notice.

## When the other side has no keys

Not every service is as helpful as our ledger. Some tricks, from best to worst:

1. **Make the job describe a result and not a step.** "Set the address to X" can run a hundred times. "Append X" can't.
2. **Look first.** Ask whether it has already happened. It leaves a small gap between looking and doing, but a small gap beats a large one.
3. **Write down that you did it**, in the same transaction as the work. It only helps if the work happens in your own database.
4. **Accept it.** Two identical emails are annoying. It isn't worth building a cathedral to prevent.

> [!NOTE]
> **What could be different**
>
> Suppose the queue and the ledger shared one database. Then "move the money" and "mark the job as done" could be *one transaction*, and exactly-once would be easy. It's a real
> advantage of keeping things together, and people who split a system into services are often surprised to lose it.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_test"
> go test -run "PaysOnce|PaysTwice" -v .
> ```
>
> Both start a real ledger. Then change `j.ID` to `rand.Text()` in `ledger.go` (import `crypto/rand`), and run the first one again.

## Exercises

1. A job sends a welcome email through a service without idempotency keys. Which of the four tricks would you use?
2. The payload is stored as `jsonb`, which changes the spaces and the order of the fields. The ledger's fingerprint covers the raw bytes of the request. Why doesn't every retry get
   `idempotency_key_reused`?
3. The job `ledger.cleanup` can run twice as well. Is that a problem?

<details>
<summary><b>Solution hints</b></summary>

1. Number 4, most likely. If the mail service lets you search for sent messages, number 2.
2. The rewriting happens once, when the job is stored. Every attempt then gets the same stored text, so it sends the same bytes.
3. No. "Delete everything older than 30 days" describes a result. The second run finds nothing to do.

</details>
