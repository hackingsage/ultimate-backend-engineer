# Work That Can Wait, and a First Job

> **Source:** `queue/jobs.go`, `queue/migrations/0001_init.sql` · **You'll learn:** why queues exist, the life of a job, and
> how to schedule a transfer that the ledger from Part I then makes.

Ada wants to move 25 rupees into her savings *tonight*. The ledger can't help her: it answers requests, and then it forgets about
them. Somebody has to remember, wait, send the request at the right time, and try again if the ledger happens to be down.

That somebody is a **job queue**.

## Why not just start a goroutine?

```go
go func() {
    time.Sleep(8 * time.Hour)
    transfer(ada, savings, 2500)
}()
```

> [!IMPORTANT]
> **Pause and predict**
>
> It's three lines, and it works on your machine. Name two ways in which Ada doesn't get her savings.

The program is restarted in the meantime, for a new version perhaps, and the goroutine is gone without a trace. Or the ledger is down
for a minute at exactly the wrong time, and nobody tries again. The work existed only in the memory of one process.

So rule one of this part: **a job is a row in a database.** Once we've said "accepted", it survives us.

## Two programs, and three roles

```mermaid
flowchart LR
    P["producer<br/>adds jobs"] -- "POST /v1/jobs" --> Q["queue serve"]
    Q --- D[("Postgres")]
    W["queue work"] -- "any jobs for me?" --> Q
    W -- "POST /v1/transfers" --> L["ledger API<br/>(Part I)"]
```

`queue serve` keeps the jobs and hands them out. `queue work` does them. A **producer** is anybody who adds jobs. They only ever speak
HTTP to each other, so a worker could be written in any language. Our first Python project will use that.

Notice who asks whom: the *worker* asks for jobs. Nothing pushes work at it. A worker that's busy simply doesn't ask, so it can't be
buried. You can start ten more workers without telling anybody.

## The life of a job

```mermaid
stateDiagram-v2
    [*] --> ready
    ready --> leased: a worker takes it
    leased --> done: it worked
    leased --> ready: it failed, or the worker went silent
    leased --> dead: no attempts left, or no point in trying
        ready --> cancelled: before the first attempt

    dead --> ready: somebody says "try again"
```

```sql
{{#include ../../../queue/migrations/0001_init.sql:jobs}}
```

Most columns explain themselves. Look at the last constraint: a job has a `lease_until` exactly when it is `leased`. If a bug ever
produced a leased job without an end, that job would be stuck forever, and silently. The database refuses to store such a thing.

## Adding a job

```go
{{#include ../../../queue/jobs.go:add}}
```

You know this shape from [Retries Without Double Payment](../api/idempotency.md). The producer's network is no better than anybody else's,
so it may send the same job twice. With a `unique_key`, the second request gets the first job back. The queue remembers the key for as
long as it has the job, and it deletes finished jobs after a week.

`pg_notify` tells waiting workers that there's something to do. We'll come to it in [Waking Up](waking.md).

## Changing your mind

```go
{{#include ../../../queue/jobs.go:cancel}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> A transfer was tried once. The ledger didn't answer, so the job waits for its second attempt. Why don't we let you cancel it now?

Because it may have *worked*. Perhaps only the answer got lost. If we said "cancelled", you'd believe that the money hadn't moved, and you might pay in some other way. The first version of this project did say it. A reviewer found it
by cancelling such a job and then looking at the account.

> [!WARNING]
> **Common mistake: putting the data into the job**
>
> Tempting: store the whole report, the image, the customer's address in the payload. By the time the job runs, it may be out of date. And
> anybody who can look at jobs can read it. Store *references* instead, like account ids, and look up the rest when the job runs. Never put
> a password or an API key in there. Our worker gets the ledger's key from its environment.

> [!NOTE]
> **What could be different**
>
> - **Redis** is a popular home for queues. It's faster. But you have to think hard about what it has saved at the moment it
>   crashes, and you have one more system to run.
> - **A service in the cloud**, such as Amazon SQS. You give up control and get rid of the night shifts. The ideas are the same ones you're
>   about to learn: leases have another name there, "visibility timeout".
> - **A library instead of a service.** Workers could talk to Postgres directly, and save a trip over the network. Then every worker has to
>   be written in Go, and needs the database's password.

> [!TIP]
> **Try it**
>
> You need the ledger running as in [Part I](../api/first-request.md), with `$token`, `$main` and `$savings` still set. Create the queue's
> databases once (it asks for the `postgres` password), and start the service in a new terminal, from the `queue` folder:
>
> ```powershell
> & "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
> ```
> ```powershell
> $env:DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_dev"
> $env:PRODUCER_TOKEN = "dev-producer-token"
> $env:WORKER_TOKEN = "dev-worker-token-1"
> go run . migrate
> go run . serve
> ```
>
> Back in the terminal where you have `$token`, add a job that waits 20 seconds:
>
> ```powershell
> function Queue($method, $path, $body) {
>     $more = @{}
>     if ($body) { $more.Body = [Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json)) }
>     Invoke-RestMethod "http://127.0.0.1:8082/v1$path" -Method $method -ContentType "application/json" `
>         -Headers @{ Authorization = "Bearer dev-producer-token" } @more
> }
> $pay = @{ from_account = $main; to_account = $savings; amount = 500; currency = "INR"; memo = "tonight" }
> $job = Queue POST "/jobs" @{ queue = "ledger"; kind = "ledger.transfer"; payload = $pay; run_at = (Get-Date).ToUniversalTime().AddSeconds(20).ToString("o") }
> $job.state
> ```
>
> It says `ready`, and it will stay `ready`, because nobody is working yet. The worker needs a ledger key of its own. Make one,
> and start the worker from the `queue` folder in this same terminal:
>
> ```powershell
> $env:LEDGER_KEY = (Send "/api-keys" @{ name = "queue worker"; scope = "write" } $token).key
> $env:WORKER_TOKEN = "dev-worker-token-1"
> go run . work
> ```
>
> Within 20 seconds it prints `job done`. Stop it with Ctrl+C, and look at `(Queue GET "/jobs/$($job.id)").state`.

## Exercises

1. Add a job with `"amount": 99999999`. Which state does it end in, and after how many attempts? Why not ten?
2. Add the same job twice with a `unique_key`. Then change the amount and keep the key. What does the queue say, and what would
   have happened if it had kept quiet?
3. Stop the *ledger*, add a job and start the worker. Watch the job with `Queue GET`. What changes between attempts?
4. `leased_means_until_when` guards one combination. Find another combination of columns that should never exist, and write the
   constraint.

<details>
<summary><b>Solution hints</b></summary>

1. `dead`, after one. The ledger says 422, "not enough money", and the worker passes on that there's no point in trying again.
   [Retries](retries.md) explains how it decides.
2. 422 `unique_key_reused`. Returning the old job would let the producer believe that the new amount had been accepted.
3. `attempts` goes up, `last_error` says what went wrong, and `run_at` moves further away each time, on average.
4. For example: a finished job has a `finished_at`, and only a finished one:
   `check ((state in ('done', 'dead', 'cancelled')) = (finished_at is not null))`.

</details>
