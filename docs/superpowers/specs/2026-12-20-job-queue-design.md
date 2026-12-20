# Project 2, the job queue: design

Status: approved by Arul on 2026-12-20.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

A service that accepts work to do later, and hands it to worker processes that may crash, hang or lose their connection. It teaches
concurrency, leases, retries and reliability.

**Decided by Arul:** Go, stored in Postgres, and workers that talk to the queue over HTTP. The rest is Claude's proposal.

### Goals

- No accepted job is ever lost, whatever is killed.
- A worker can be written in any language.
- A scheduled transfer pays once, even when its job runs twice.

### Non-goals

- Exactly-once execution. It can't be promised, and the book shows why.
- Workflows (jobs that wait for other jobs), priorities, and a web page to look at jobs.
- Large payloads. The limit is 64 KiB; put big things elsewhere and send a reference.
- Event streams with many readers. That's the broker, project 5.

### What would make it a failure

- Claiming "reliable" without a test that kills things at random.
- Hiding that a job can run twice.

## Approaches

| | Trade-off | |
|---|---|---|
| A. Go library over Postgres | Less code, fewer network trips, but only Go programs can be workers | |
| B. HTTP service over Postgres | Any language, and the hard case of a worker that loses contact but still runs; one more program | **Picked by Arul** |
| C. Own storage on disk | Teaches storage, which the broker does properly in project 5 | Ruled out |

## Two programs in `queue/`

- `queue serve`: the HTTP service. Several copies can run at once over one database.
- `queue work`: a worker with the two job kinds this project needs. It uses only the HTTP API.

Also `queue migrate`, as in the ledger API.

## The life of a job

```
            lease               complete
  ready ------------> leased ------------> done
    ^                   |
    |  wait, then retry |  fail, or the lease runs out
    +-------------------+
                        |  no attempts left, or "don't retry"
                        v
                      dead ---- run again ----> ready
```

A job can be cancelled until its first attempt. After that it may have been done, even if nobody heard of it.

## The API

Port 8082. Errors, limits and ids work as in the ledger API.

| Endpoint | For | Does |
|---|---|---|
| `POST /v1/jobs` | producers | Add a job: `queue`, `kind`, `payload`, optional `run_at`, `max_attempts`, `unique_key` |
| `GET /v1/jobs/{id}`, `GET /v1/jobs?queue=&state=&cursor=` | producers | Look at one, or list |
| `DELETE /v1/jobs/{id}` | producers | Cancel a job that nobody has tried yet |
| `POST /v1/jobs/{id}/retry` | producers | Run a dead job again |
| `POST`, `GET /v1/schedules`, `DELETE /v1/schedules/{id}` | producers | Repeating jobs |
| `POST /v1/leases` | workers | Get up to `max` jobs from a queue; waits up to 20 s if there are none |
| `POST /v1/leases/{token}/renew` | workers | Keep the lease for longer |
| `POST /v1/leases/{token}/complete` | workers | Done |
| `POST /v1/leases/{token}/fail` | workers | Failed: an error text, and whether a retry makes sense |
| `GET /healthz`, `/readyz`, `/metrics` | operations | |

**Access** is two tokens from the environment, `PRODUCER_TOKEN` and `WORKER_TOKEN`. This service is for our own programs, not for customers, so
it has no users.

## Rules

- **Claiming** uses `select ... for update skip locked`, so many workers can claim at once without waiting for each other. The oldest `run_at` goes
  first. Order is best effort, never a promise.
- **Leases** last 30 seconds. A worker renews every 10. Each claim makes a new random token, and only the current token can renew, complete or fail the
  job. A worker that was gone too long gets 409 `lease_lost` and must stop.
- **A lease that runs out counts as a failed attempt.** Otherwise a job that crashes its worker would go around forever.
- **Retries** wait a random time between zero and a limit. The limit starts at 2 seconds, doubles each time, and stops at 1 hour. The default is 10
  attempts and the most is 25.
- **Adding a job twice:** with the same `unique_key` in the same queue, the second request returns the first job. If the kind, payload or time
  differ, it gets 422, as in the ledger.
- **Schedules** are five-field cron expressions in UTC, with our own small parser. A unique index on schedule and time makes sure that several copies
  of the service create each job only once. After an outage, only the latest missed time runs, not all of them.
- **Waiting workers** are woken through Postgres `LISTEN/NOTIFY`. They also look once a second, because a notification can be lost.
- **Cleaning up:** done and cancelled jobs are deleted after 7 days, and dead ones after 30.

## Working with the ledger

**`ledger.transfer`**: the worker calls `POST /v1/transfers` with the **job's id as the idempotency key**. If the worker dies after the money moved but
before it reported back, the next attempt gets the saved answer.

| The ledger says | The worker does |
|---|---|
| 201 | completes the job |
| 503, 500, a timeout, no connection | fails it, to be retried |
| 400, 401, 403, 404, 422 | fails it for good, so it goes to dead for a person to look at |

The worker gets its ledger API keys from its environment, never from a payload. There are two: a user's key for transfers, and an admin's key that only the cleanup
below uses. So all scheduled transfers come from one user. Acting for many users needs a way to delegate access, and that is out of scope.

**`ledger.cleanup`**: the ledger gets one new admin-only route, `DELETE /v1/idempotency-keys?older_than_days=30`, which deletes in small batches and
refuses less than 30 days. A daily schedule calls it.

**These two can hurt each other.** If the ledger forgets a key while a job with that key can still run, the job pays twice. So a dead job can be run again
only within 14 days of its **first attempt**, and automatic retries end much sooner (25 attempts take about a day at most). Counting from creation would be wrong, because a
job may be created months before it runs. The ledger keeps keys for 30 days. A test pins both numbers.

That isn't enough if no worker runs for weeks (found in review). So no job is handed out later than 20 days after its first attempt. It goes to `dead` instead.

## Tests

They use a real Postgres through `TEST_DATABASE_URL`, and fail without it. The ones that matter most:

- **Chaos:** real server and worker processes, with thousands of transfer jobs against a real ledger, while workers and the queue server are killed at random. At the end every job
  is done, each made exactly one transfer, and `api reconcile` finds nothing.
- 50 workers claim from one queue at once: no job goes to two of them.
- A worker pauses past its lease. Another takes over, and the first gets `lease_lost`.
- Two copies of the service run the same schedule: one job per time.
- Cron: a table of expressions, including month ends, leap days and impossible dates.
- The demonstrations that fail on purpose: two workers taking one job without `skip locked`, and a job that pays twice without the idempotency key.

## Chapters

1. Work That Can Wait: why queues, and a first job
2. Claiming Without Colliding: `skip locked`
3. Leases: when a worker vanishes
4. Retries That Don't Make It Worse: backoff, jitter, dead jobs
5. It Will Run Twice: why exactly-once is impossible, and what to do instead
6. The Worker: goroutines, limits, renewing, stopping politely
7. Every Day at Nine: cron and several schedulers
8. Waking Up: `LISTEN/NOTIFY` and long polling
9. Chaos: killing things at random, and measured results

## Done when

- Everything above works, and all tests pass with the race detector.
- The chapters are written, the book builds, and the README's quick start works from a clean clone.
- Throughput and waiting time are measured on this laptop, with 1, 8 and 32 workers.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

One more short script, run once as the `postgres` user, creates the login `queue_dev` and the databases `queue_dev` and `queue_test`. The queue gets its own
database, because in real life it would be a different team's service.

## Left to the builder

File layout, column names, metric names, batch sizes and chapter wording.
