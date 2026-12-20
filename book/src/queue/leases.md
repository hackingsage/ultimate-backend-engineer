# Leases: When a Worker Vanishes

> **Source:** `queue/leases.go`, `queue/upkeep.go`, `queue/leases_test.go` · **You'll learn:** why a lock isn't enough, leases,
> tokens that go stale, and how to tell "slow" from "dead" (you can't).

A worker takes a job, and then its machine loses power. The job says `leased`. Who puts it back?

## Why not hold the lock?

In the last chapter we locked a row for a moment. Why not keep it locked for as long as the job runs? If the worker dies, its connection breaks, and
Postgres lets go of the lock by itself. Many small queues work that way, and for jobs that take milliseconds it's fine.

> [!IMPORTANT]
> **Pause and predict**
>
> Now the job takes ten minutes, and you have 200 workers. What does that cost?

200 open transactions, each holding a database connection for ten minutes. Postgres can't clean up old row versions while such long transactions
are around, so the whole database gets slower. And our workers speak HTTP. They have no connection to Postgres that could break.

## A lock with an end

So we use a **lease**: "this job is yours for 30 seconds". Then one of three things happens:

- The worker finishes, and says so.
- It needs longer, and **renews**. Ours asks every ten seconds.
- We hear nothing. The lease runs out, and the job goes back.

```go
{{#include ../../../queue/upkeep.go:expire}}
```

This runs once a second, in every copy of the service. `skip locked` again: two copies never fight over the same job.

It counts as a failed attempt, and that matters. Imagine a job that makes the worker run out of memory. It kills a worker, comes back, kills the
next one, and so on. It's called a **poison** job. Because every silence costs an attempt, it ends up `dead` after ten.

## The worker that wasn't dead

> [!IMPORTANT]
> **Pause and predict**
>
> We heard nothing for 30 seconds, and gave the job to somebody else. What if the first worker was only *slow*? Its laptop lid was closed, or the
> network hiccuped. Now it wakes up and reports: "Done!"

This is the deepest fact of this part: **from the outside, a slow worker and a dead one look exactly the same.** No length of timeout fixes
it. A longer one only makes real failures take longer to repair.

So there can be two workers on one job, and we can't prevent it. What we *can* prevent is confusion about whose word counts. Each attempt gets a new random
**token**, and all reports look for the token:

```go
{{#include ../../../queue/leases.go:finish}}
```

The late worker's token isn't in the table any more. Its update finds nothing, and it hears `lease_lost`.

```go
{{#include ../../../queue/leases_test.go:stale}}
```

Be careful what you conclude from this. The *queue* stays correct. But the late worker may have already sent the email, or moved the money. The token
protects our table, not the world outside. The world is the topic of [It Will Run Twice](twice.md).

## Small print

**`complete` works twice.** If our answer gets lost, the worker asks again. Its job is done, and the token is still there, so we repeat "yes". If we said
`lease_lost`, the worker would believe that somebody else had taken over.

**All times come from Postgres.** `now()` in the queries is the database's clock. Two copies of our service may disagree by a few seconds about the time, and
then one would take away leases that the other had just given. With one clock, there's nothing to disagree about.

> [!WARNING]
> **Common mistake: a lease as long as the longest job**
>
> If some jobs take an hour, it's tempting to make the lease an hour. Then every crash means an hour of waiting. Keep the lease short and renew it. Its
> length should say *how quickly you want to notice a death*, not how long the work takes.

> [!NOTE]
> **What could be different**
>
> - **A shorter lease** notices failures sooner, and takes jobs away from healthy workers after a short hiccup. 30 seconds is a compromise, and you can
>   change it with `LEASE`.
> - **Heartbeats per worker** instead of renewals per job: fewer requests, if a worker runs many jobs at once. But then a worker can be alive and one
>   of its jobs stuck, and you won't notice.

> [!TIP]
> **Try it**
>
> Be a worker that vanishes. Add a job to a queue that no real worker looks at, take it, and then do nothing:
>
> ```powershell
> $ghost = Queue POST "/jobs" @{ queue = "ghost"; kind = "nothing"; payload = 1 }
> Invoke-RestMethod "http://127.0.0.1:8082/v1/leases" -Method Post -ContentType "application/json" `
>     -Headers @{ Authorization = "Bearer dev-worker-token-1" } -Body '{"queue":"ghost","worker":"me","max":1}' | Out-Null
> Queue GET "/jobs/$($ghost.id)"
> Start-Sleep 32
> Queue GET "/jobs/$($ghost.id)"
> ```
>
> First it's `leased`. Then it's `ready` again, with one attempt gone and a `last_error`.

## Exercises

1. Change `state in ('leased', 'done')` to `state = 'leased'` in `completeLease`, and run `go test -run Complete .` What would a real worker do with that
   answer?
2. A lease has just run out, but the loop hasn't come around yet, and the worker sends `complete`. What happens? Should it?
3. Why does `renewLease` never return the job's `attempts` or state? What could a worker do wrong with them?

<details>
<summary><b>Solution hints</b></summary>

1. The second call gets 409 `lease_lost`, as if the worker had been too slow. It would log an error for a job that went perfectly.
2. It's accepted: the token is still the current one, and nobody else has the job. Refusing would throw away finished work for no gain.
3. A worker needs to know one thing: is it still mine? Anything more invites it to decide things that only the queue can know.

</details>
