# Waking Up

> **Source:** `queue/wake.go`, `queue/main.go`, `queue/ops_test.go` · **You'll learn:** polling, long polling, Postgres
> notifications, and why you need a slow path behind every fast one.

A worker has nothing to do. How does it find out that there's work?

## Are we there yet?

It can ask. Every second, say: **polling**.

> [!IMPORTANT]
> **Pause and predict**
>
> A worker looks once a second. A new job arrives at a random moment. How long does it wait on average? And what do 100 idle workers cost you?

Half a second, and up to a whole one. And the 100 workers send 100 requests per second to hear "no". Ask more often, and the waiting gets shorter and the cost higher. You can't win both.

Unless the question can wait for the answer.

## Long polling

The worker asks: "Any jobs? I have 20 seconds." If there are none, the server doesn't answer. It keeps the request open until a job arrives, or until the time is up.

```go
{{#include ../../../queue/wake.go:long_poll}}
```

To the worker, it's an ordinary request that happens to be slow. No new protocol, and no connection to look after.

Two details are easy to get wrong:

**First `wait`, then `claim`.** It looks backwards. Why get in line for a wake-up before even looking? Suppose we look first and find nothing. *Now* a job arrives and the bell rings. Then we start listening, and the bell has already rung. This way round, a bell between the two lines still
reaches us.

**The client may be gone.** If a worker hangs up, we must not claim a job for it. Nobody would receive the answer, and the job would be stuck until its lease ran out. Passing `r.Context()` to every query takes care of it, apart from a tiny moment between the claim and the answer. For that moment, we have leases.

## Who rings the bell?

A job arrives at copy A of the service. The worker waits at copy B. They share only the database, so let the database do it:

```go
{{#include ../../../queue/wake.go:listen}}
```

`LISTEN` and `NOTIFY` are a small messaging system inside Postgres. When a job is added, the same transaction calls `pg_notify`, and Postgres delivers the message **when that transaction commits**. If it's rolled back, there's no message. So nobody is ever woken for a job that
doesn't exist.

Inside one copy, many requests may be waiting for the same queue. Go has a neat way to wake them all: **closing a channel**. Everybody who's receiving from it gets through at once.

```go
{{#include ../../../queue/wake.go:waker}}
```

## The slow path

Look at the `select` in the long poll again. There's `time.After(a.pollEvery)`, which looks once a second anyway.

> [!IMPORTANT]
> **Pause and predict**
>
> We have notifications. Why still look every second?

Because nobody stores them. If the listener's connection breaks for a moment, whatever was sent in that moment is gone. And some jobs become ready *without* anybody doing anything: a delayed job's time comes, or a retry's. No transaction commits at that moment, so no bell rings.

It's a pattern worth remembering: **a fast signal for speed, and a slow check for correctness.** If the fast way fails, things get slower and not wrong. The system would work with the slow check alone, and that's how you know the design is sound.

## Is it worth it?

I measured the time from adding a job until a waiting worker had it. Eight workers, 300 jobs, one every 10 ms or so, three rounds each, in turns:

| | p50 | p95 | p99 |
|---|---|---|---|
| with notifications | 1.7, 1.7, 1.7 ms | 2.3, 2.6, 2.5 ms | 2.8, 4.2, 3.2 ms |
| looking once a second | 273, 338, 444 ms | 712, 803, 944 ms | 757, 848, 989 ms |

Looking is slower by a factor of more than a hundred, about as you predicted. (The laptop is the one from Part I. The raw output is in `book/data/queue-bench.txt`.)

> [!WARNING]
> **Common mistake: long polls that hold up the shutdown**
>
> [Running It](../api/operations.md) taught us to let requests in progress finish. Now some requests *want* to take 20 seconds. Without care, every restart of the service takes that long, or runs into the limit for stopping. So `serve` closes a channel, `closing`, and the long polls answer at once
> with an empty list:
>
> ```go
> close(a.closing)
> ```
>
> I removed that case from the `select`. The server gave up waiting after 15 seconds, our limit, and reported an error. The worker's request went on for its full 20 seconds.

> [!NOTE]
> **What could be different**
>
> - **WebSockets or server-sent events**: one connection that stays open, and the server sends jobs through it. Fewer requests. But then the server has to know how busy each worker is, or it'll send more than it can carry.
> - **`NOTIFY` has limits.** When very many transactions per second send notifications, they get in each other's way at the commit. For our numbers it's fine. Large systems notify once for many jobs.

> [!TIP]
> **Try it**
>
> Listen in on Postgres. In `psql`, on the `queue_dev` database:
>
> ```sql
> listen queue_jobs;
> ```
>
> Add a job from another terminal. Then type `select 1;` and look at what comes with the answer. (`psql` shows notifications only after a command.)

## Exercises

1. In `listen`, replace `a.wake.wake(n.Payload)` with `_ = n`, and run `go test -run LongPollWakes .` How long does the worker wait now? Why isn't it one second?
2. Swap the two lines, so that `claim` comes before `wait`. All tests still pass. Explain to a colleague what's wrong anyway.
3. With 1,000 workers waiting on one queue, one new job wakes all of them, and 999 find nothing. What could you do about it?

<details>
<summary><b>Solution hints</b></summary>

1. Nearly ten: the test sets `pollEvery` to a minute, so that only a notification can wake it. The job is found by the last look, when the 10 seconds are over.
2. A job that arrives between the two lines rings no bell for us. We find it a second later, at the next look. Nothing breaks, so no test turns red, and it's just slow sometimes. Such bugs live for years.
3. Wake only as many as there are new jobs, with a channel that you *send* to instead of closing it. Then think about a worker that's woken and hangs up in the same moment: its wake-up is lost, and the slow path has to save you.

</details>
