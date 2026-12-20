# Running It

> **Source:** `api/server.go`, `api/metrics.go`, `api/main.go`, `api/reconcile.go`, `api/db.go` · **You'll learn:** logs,
> metrics, two kinds of health check, stopping without dropping anyone, and checking your own books.

The program works. Now it has to work while you're asleep. This chapter is about question 4: *how would I know?*

## Logs: what happened to this one request?

Every request leaves one line:

```json
{"time":"2026-12-20T20:55:58.0908409+05:30","level":"INFO","msg":"request","request_id":"JXZ4KVGPO2DDBCL45QH6HDOG2C","method":"POST","path":"/v1/transfers","status":422,"ms":1}
```

It's JSON, so that a program can search it: all requests over 500 ms, all errors for one path. The `request_id` is the one that the
client got. Equally important is what's *not* there: no tokens, no passwords, no bodies. Logs get copied to many places, and
people who may read logs usually may not read customers' secrets.

## Metrics: how are all requests doing?

You can't read a million lines. Metrics are numbers that add them up:

```go
{{#include ../../../api/metrics.go:metrics}}
```

`GET /metrics` prints them in the text format of Prometheus, the usual tool for collecting them. Here's a piece from a real run:

```text
http_requests_total{route="/v1/transfers",method="POST",status="201"} 6281
http_request_duration_seconds_bucket{route="/v1/transfers",le="0.001"} 1245
http_request_duration_seconds_bucket{route="/v1/transfers",le="0.0025"} 6102
http_request_duration_seconds_bucket{route="/v1/transfers",le="0.005"} 6265
```

Read the buckets as "this many took at most that long": 1,245 finished within 1 ms, and 6,102 within 2.5 ms. (That's a
**histogram**.)

> [!IMPORTANT]
> **Pause and predict**
>
> Why not simply keep the average?

If 99 requests take 1 ms and one takes 10 seconds, the average is 101 ms, which describes nobody. One customer in a hundred is having
a miserable day, and the average hides them. From buckets you can work out "99% finished within…", and you can add up the buckets
of ten servers. You can't do that with averages, or with ready-made percentiles.

> [!WARNING]
> **Common mistake: a label that strangers can choose**
>
> Each new combination of labels is a new number kept in memory. Use the raw path as a label, and every account id makes a new one,
> forever. Use the method as it arrives, and someone sends `AAAA`, `AAAB`, `AAAC`. Ours come from the route table and a short list of
> methods, and everything else is called `other`.

## Alive, or ready?

```go
{{#include ../../../api/server.go:health}}
```

Systems that run your program ask it two different questions.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose there were only one check, which fails when Postgres is down, and a failing server gets restarted. What happens when
> Postgres has a two-minute problem?

All your servers get restarted, again and again, although nothing is wrong with them. And when Postgres comes back, they all come
rushing in at once. So `/healthz` says only "I'm running". `/readyz` says "send me work".

Our test puts a small relay between the program and Postgres and cuts it. `/healthz` stays 200, `/readyz` says 503, so does every
route that needs data, and when the relay returns, everything works again without a restart. The connection pool throws broken
connections away and opens new ones.

## Stopping without dropping anyone

You'll deploy a new version while people are using the old one. Look at `serve` once more:

```go
{{#include ../../../api/main.go:serve}}
```

When the signal to stop arrives, `Shutdown` refuses new connections and lets requests in progress finish, for up to 15 seconds.

There's a trap in there. The obvious call is `srv.Shutdown(ctx)`, but `ctx` has *just ended*, and that's why we're here. It would give up
at once. The grace period needs a context of its own.

## When there's no goodbye

A crash doesn't send a signal first. So let's be rude:

```go
{{#include ../../../api/ops_test.go:kill}}
```

We build the real program, start sixteen clients, and kill it after two seconds, without warning. Then two questions: do the books balance,
and does every transfer that a client was *told* about exist?

Both hold, every time, and we wrote no recovery code at all. Postgres undoes the transactions that hadn't committed, and we only ever answer
after a commit. Clients that got no answer retry with the same key. All the care of the last chapters pays off in this one test.

It isn't a test of a *power cut*, though. Postgres and Windows kept running, and only our program died. Whether a confirmed transfer
survives losing power depends on the disk, and [the next chapter](testing.md) has an unpleasant surprise about that.

## Checking your own books

```go
{{#include ../../../api/reconcile.go:reconcile}}
```

The balances are a copy of what the entries say, so here we work them out again and compare. Run it every night in a real system. It should
never find anything. The day it does, you want to hear it from this program and not from a customer.

**Repeatable read** matters here. Each query normally sees the latest data. If a transfer lands between the two queries, they'd be looking at
different moments. Under repeatable read, the whole transaction sees one frozen picture, while new transfers carry on undisturbed.

> [!NOTE]
> **What could be different**
>
> - **The official Prometheus library.** It's faster and more complete, and in a real project I'd use it. Writing it once by hand shows that
>   there's no magic in it.
> - **A separate port for `/metrics`.** Ours is open to anybody who can reach the API, and it tells them how busy we are. Until the
>   gateway hides it, that's one more reason to keep this service off the internet.
> - **Tracing.** One request across five services needs more than a log line. We'll add it when there are services to trace.

> [!TIP]
> **Try it**
>
> Damage the books, and catch it:
>
> ```powershell
> $db = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
> $psql = "C:\Program Files\PostgreSQL\18\bin\psql.exe"
> & $psql $db -c "update accounts set balance = balance + 1 where name = 'savings'"
> go run . reconcile
> & $psql $db -c "update accounts set balance = balance - 1 where name = 'savings'"
> ```

## Exercises

1. Replace `grace` by `ctx` in `serve`, and run `go test -run GracefulShutdown .` What does `serve` return now? Then think of the real
   program: what does `main` do next, and what does a client with a request in progress see?
2. Write down three things you'd want to be woken up for at night, using only the metrics we have. Then three that can wait until morning.
3. The pool allows 22 connections on my machine, the number of its processor threads. What happens to the 23rd simultaneous request? How
   would you see it in `/metrics`?
4. `reconcile` reads every entry ever written. Design one that checks only what's new since yesterday. What must it trust?

<details>
<summary><b>Solution hints</b></summary>

1. `context canceled`, at once, without waiting. In the test the client still gets its 201, because the test program lives on. In the real one
   `main` exits, and the client sees a broken connection. Was the money moved? It can't know, and that's what the key is for.
2. Wake me: a high share of 5xx, no successful transfers when there normally are some, the slowest 1% taking seconds. Tomorrow: more 422 than
   usual, the pool often full, many more password hashes than logins.
3. It waits for a free one, until its deadline. `in_use` stays at `max`, and durations grow while the database itself isn't slow.
4. It has to trust yesterday's result, so store that: the balance at a certain entry id, checked once. Then add up only the entries after it.
   Accountants call it closing the books.

</details>
