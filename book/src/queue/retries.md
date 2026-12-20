# Retries That Don't Make It Worse

> **Source:** `queue/retry.go`, `queue/client.go`, `queue/jobs.go` · **You'll learn:** which failures deserve a retry, exponential
> backoff, jitter, and what to do with jobs that won't work.

"If it fails, try again." It sounds harmless. Retries have taken down more systems than the failures that they were meant to repair.

## Should we try again at all?

| The ledger says | What it means | So |
|---|---|---|
| 503, 500, no answer | something is broken right now | try again later |
| 429 | you're too fast | try again later |
| 422 not enough money, 404 no such account | understood, and the answer is no | give up |
| 400, 401, 403 | *we* did something wrong | give up, and tell a person |

You know the first digit's meaning from [Part I](../api/api-design.md): 4xx, fix the request; 5xx, maybe later. Now it pays off. The worker needs only
a few lines to decide, because the ledger was careful with its status codes:

```go
{{#include ../../../queue/client.go:call}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Look at `CheckRedirect`. We refuse to follow redirects. What could be dangerous about following one?

When a server answers a `POST` with certain redirects, Go's client follows them with a **GET**. The GET succeeds, with 200. Our worker would see "200" and report that
the transfer was made, and no money would have moved.

## How long to wait?

Suppose the ledger is struggling under its load. A thousand jobs fail. If they all try again at once, the ledger gets the same thousand requests
*plus* the new ones. It fails harder, and so there are more retries. The system is now keeping itself down. It's called a **retry storm**.

So each failure doubles the wait: up to 2 seconds, then 4, 8, 16, and never more than an hour. That's **exponential backoff**. A short hiccup is over after
the first retry, and a long outage isn't bothered much.

```go
{{#include ../../../queue/retry.go:backoff}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Why multiply by a *random* number? Isn't a predictable wait nicer?

Those thousand jobs failed in the same second. With a fixed wait, they'd all come back in the same second too, two seconds later, and then four seconds after that:
the same crowd, again and again. Chance spreads them out. It's called **jitter**.

We choose anything between zero and the limit. Sometimes that means trying again almost immediately, which looks wrong for a single job. For a thousand it's the
most even way to spread them.

## Enough is enough

```go
{{#include ../../../queue/retry.go:failed}}
```

After ten attempts (or as many as the job asked for) it's `dead`. In other systems you'll hear "dead letter queue".

Dead isn't deleted. The job stays for 30 days with its `last_error`, because somebody has to look at it. A dead job means one of two things: the world is
broken in a way that waiting doesn't cure, or the code is. Often you fix the bug and want to try again, and that's what this is for:

```go
{{#include ../../../queue/jobs.go:rerun}}
```

The limit of 14 days looks arbitrary. It isn't. [The next chapter](twice.md) shows how an innocent retry on day 31 would pay somebody twice.

Read the error message for a job that's too old. It used to end with "add a new job". That was advice to pay twice! A new job has a new id, so the ledger can't know that it has seen this payment
before. Now it says to *check first*. Error messages are part of the design: people do what they say.

> [!WARNING]
> **Common mistake: retries on top of retries**
>
> The client library tries 3 times. The worker calls it 3 times. The queue gives the job out 10 times. That's 90 requests for one job, all at a moment when the other
> side is in trouble. Retry in **one** place. Ours is the queue. (Even so, Go's HTTP client may send a request a second time by itself, if a connection breaks and the request has an `Idempotency-Key`. It takes that header as a promise that repeating is
safe. Here, it is.)

> [!NOTE]
> **What could be different**
>
> - **A retry budget**: "retries may add at most 10% to the traffic". It limits the whole storm and not each job. Our gateway has one, in [Part III](../gateway/retries.md).
> - **A circuit breaker**: after many failures in a row, stop asking for a while. The gateway [has that as well](../gateway/breaker.md).
> - **`Retry-After`**: a server can say when to come back. Ours doesn't send it, so we don't read it.

> [!TIP]
> **Try it**
>
> Print the longest wait before each of the attempts:
>
> ```powershell
> 1..14 | ForEach-Object { "after attempt $_`: up to $([Math]::Min(3600, [Math]::Pow(2, $_))) s" }
> ```
>
> From attempt 12 on, it's an hour. How long could a job with all 25 attempts keep going?

## Exercises

1. `time.Second<<attempt` with attempt 25 is about a year. Where does that get cut off? At which attempt would it overflow an `int64` of nanoseconds, and why
   can't that happen here?
2. An attempt fails because the *worker* is broken, perhaps with a wrong ledger key: 401. All its jobs die at once. Is "give up" right? What would you do?
3. Send a 503 from a fake ledger for a minute, with 100 jobs. Draw when the retries arrive, with and without jitter.

<details>
<summary><b>Solution hints</b></summary>

1. `min` cuts it to an hour. It would overflow at 34: 2³⁴ seconds are more than 2⁶³ nanoseconds. The table's constraint stops at 25 attempts.
2. It's a real weakness. The jobs are fine, and the worker isn't. You could let the worker check its key when it starts, and stop if it's refused. Until then: fix the key,
   and run the dead jobs again.
3. Without jitter you get a few tall spikes. With it, a low, wide hill that gets flatter with every round.

</details>
