# The Worker

> **Source:** `queue/worker.go`, `queue/worker_test.go` · **You'll learn:** limiting concurrency, keeping a lease alive, contexts as a stop
> signal, surviving panics, and stopping politely.

So far we've been the queue. Now we change sides. A worker sounds simple: take a job, do it, repeat. Most of this chapter is about what can happen during "do it".

## What a job looks like from here

```go
{{#include ../../../queue/worker.go:handler}}
```

A handler gets a job and returns an error, or doesn't. It knows nothing about leases or HTTP. `forGood` is how it says "don't bother trying again".

## Taking only what you can carry

```go
{{#include ../../../queue/worker.go:run}}
```

A **slot** is room for one job, and by default there are eight. The worker asks for as many jobs as it has free slots, and never for more.

> [!IMPORTANT]
> **Pause and predict**
>
> Asking for 100 jobs at once would save a lot of requests. The worker could keep them in a list and start the next one whenever a slot is free. What goes wrong?

Their leases are already running. Job 100 sits in the list while its 30 seconds tick away, and then the queue gives it to somebody else. If you take it, you must be able to start it.

## Keeping the lease

```go
{{#include ../../../queue/worker.go:do}}
```

While the handler works, a second goroutine renews the lease every ten seconds. If a renewal fails because of the network, it keeps trying. If all tries fail, the handler has to stop **before** the
queue gives the job to somebody else. A worker can't *know* when that happens. It can only be careful:

- It counts from when it **sent** the renewal. The queue extends the lease at some moment between our question and its answer. We don't know when, so we take the earliest.
- It stops a sixth of the lease early, as a margin.

> [!IMPORTANT]
> **Pause and predict**
>
> "Count from when you sent it" sounds like hair-splitting. What happens if we count from the *answer*?

We tried. With a slow answer, the test reported: *"the handler was stopped 167 ms after the lease had run out"*. For 167 milliseconds, two workers could have been doing the same job. On a slow network it would be
seconds.

Stopping means that the handler's `ctx` ends. Our ledger handler passes that context to its HTTP request, so the request is cancelled. But Go can't *force* a goroutine to stop. A handler that ignores its context simply carries
on. So even all this care only makes double work rare. It doesn't make it impossible, and that's why [the last chapter](twice.md) came first.

## When a handler explodes

```go
{{#include ../../../queue/worker.go:handle}}
```

A panic in any goroutine ends the **whole program**, and with it seven innocent jobs in the other slots. `recover` turns it into an ordinary failure. (It can't catch a panic in a goroutine that the handler started itself.)

`report` tries again while the lease lasts. It would be a pity to do the work, and then lose the result to a network hiccup.

## Stopping politely

You press Ctrl+C, or a new version is being rolled out. Two things must happen: take no new jobs, and finish the ones in progress.

> [!IMPORTANT]
> **Pause and predict**
>
> Both the loop and the handlers have a context. If we simply pass the loop's context on to the handlers, what does Ctrl+C do?

It cancels everything at once. All the running jobs break off in the middle, and the reports can't be sent either, because they use the same context. In our test, the queue received no reports at all. So `run` uses
`context.WithoutCancel`: the handlers keep the values of the context, but not its ending.

> [!WARNING]
> **Common mistake: forgetting who else is waiting**
>
> Whatever starts your worker will lose patience at some point: a container system typically kills a program some seconds after asking it to stop. If your jobs take minutes, you need a longer grace period there, or jobs that can be interrupted.
> If they're killed anyway, nothing is lost. The lease runs out, and somebody else takes over. Politeness saves time, and the lease saves the job.

> [!NOTE]
> **What could be different**
>
> - **One process per job.** A job that crashes or eats all the memory hurts only itself. It costs more to start. Good for work that you don't trust.
> - **Separate slots per kind.** Our slots are shared, so eight slow jobs can block all the quick ones. Running two workers on two queues solves that without new code.

> [!TIP]
> **Try it**
>
> Start a worker as in [the first chapter](first-job.md), in a terminal of its own. Then stop the *queue* with Ctrl+C in its terminal, wait, and start it again. Watch the worker's log: about one complaint a second, and then it carries on, without a
> restart.

## Exercises

1. Pass `ctx` to `w.do` instead of `context.WithoutCancel(ctx)`, and run `go test -run StopsPolitely .`
2. The worker waits "about" a second before it asks again: `time.Second/2 + rand.N(time.Second)`. Where have you seen that idea?
3. Write a handler, `http.get`, that fetches a URL from its payload. Which status codes are `forGood`? What could a producer with bad intentions do with it?

<details>
<summary><b>Solution hints</b></summary>

1. It fails with `reports []`. The jobs were cancelled along with the loop, and so were the reports about them.
2. Jitter, from [Retries](retries.md). When the queue comes back after an outage, the workers shouldn't all knock in the same instant.
3. `temporary` in `client.go` already decides it. The danger is called **SSRF**: your worker can reach addresses that the producer can't, such as the database's network or a cloud machine's secrets page. Webhook delivery, our seventh project, has to solve that
   properly.

</details>
