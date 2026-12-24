# Calling Strangers

> **Source:** `webhooks/webhooks/deliver.py`, `webhooks/webhooks/call.py`, `webhooks/tests/test_deliver.py`, `webhooks/tests/test_call.py`,
> `book/data/webhooks-bench.txt` · **You'll learn:** a loop that fills places, two rooms for quick and slow, a lease that's checked before
> sending, servers that drip, stopping cleanly, and a measurement that measured the wrong program.

We know which delivery is next. Now we call a server that we've never seen. It may answer in 10 milliseconds, in 14 seconds, or never. And
while we wait for it, everybody else's news should go out.

## The loop

`deliver` has 100 **places**. Each place holds one call at a time. The program's whole work is to keep them filled:

```python
{{#include ../../../webhooks/webhooks/deliver.py:work}}
```

`fill` counts the free places and claims just as many lanes, never more. A lane that's claimed and then waits in our memory would use up its
lease for nothing. Each call becomes a [task](../rag/asyncio.md) of its own, so 100 of them can wait at the same time in one thread. If
there was nothing to do, `work` sleeps until a place becomes free, but for at most a quarter of a second, because news may have arrived.

`done` runs when a task ends, *however* it ends. Look at its last lines. If our own code fails with an error that nobody expected, that's
not the customer's fault, and it isn't counted against them. The lease runs out, and the call is made again.

## Why a limit isn't enough

One customer's server hangs, and has a thousand lanes. Without a limit, it takes all 100 places. So each deliverer makes at most 4 calls at
once to one endpoint.

> [!IMPORTANT]
> **Pause and predict**
>
> 100 places, at most 4 for each endpoint. A call may take 15 seconds. How many slow endpoints does it take to stop everybody's news?

Twenty-five. Each answers after 14 seconds, so none of them even breaks a rule, and together they hold all 100 places. Everybody else waits
for one of them to become free.

So there are two **rooms**, with walls between them: 75 places for endpoints that answer quickly, and 25 for the slow ones. If the slow room
is full, the slow ones wait for each other. The quick room doesn't notice. (Ships are built like this. If one compartment is flooded, the
others stay dry, and the pattern is called **bulkhead** after their walls.)

How do we know who's slow? We look at how long its calls took:

```python
{{#include ../../../webhooks/webhooks/lanes.py:pauses}}
```

One answer that takes more than 2 seconds, and the endpoint moves to the slow room. It needs ten quick answers in a row to get back. Leaving
is easy and coming back is hard, and that's on purpose: a server that's slow every third time would otherwise walk back and forth, and hold
quick places each time.

What about a new endpoint, of which we know nothing? It starts in the **slow** room, and has to be quick once to get out. The price: if that
room is full of hanging ones, a newcomer's first event waits for a place. In the quick room it
begins with two calls at a time, and gets one more for each quick answer, up to four. You saw that in
[`claim`](lanes.md#the-oldest-of-each-lane), as `1 + quick_calls`.

> [!WARNING]
> **Common mistake: a rule that a patient attacker can satisfy**
>
> Our first version had only the ten quick answers. The reviewer played a customer who answers ten calls quickly, hangs for 14 seconds in the
> quick room, answers ten quickly again, and so on. Every call is accepted, so nothing ever pauses. With 30 such endpoints, an honest
> customer waited 80 seconds in all within a minute and a half, once 46 seconds in one go.

So there's a second condition now: time. After the first slip, an endpoint stays in the slow room for at least a minute. After the second it's
two, then four, up to a day (`slow_until`). A good day later, it's forgotten. With the same attack, the honest customer waited once, for 11
seconds, when all the attackers arrived together. After that, never for more than 0.3 seconds.

## A lease, and a look at the clock

You know [leases](../queue/leases.md) from the job queue: a lock with an end. Whoever claims a lane has it for 30 seconds. If the program
dies, the lease runs out, and another deliverer makes the call. Each claim gets a new random `token`, and `report` only counts if the token
is still the same. So a deliverer that was frozen for a minute can't overwrite what the next one did in the meantime.

But a call isn't like an update in our own database. The token stops a late *report*. It can't stop a late *call*, because the customer's
server doesn't know our tokens. So we look at the clock just before sending:

```python
{{#include ../../../webhooks/webhooks/deliver.py:make}}
```

The call may take 15 seconds, and we allow 5 for the report. So if fewer than 20 of the 30 seconds are left, we don't call at all. `asked`
was read *before* the claim was sent to the database. We may think that the lease ends a little too early, and never too late.

> [!IMPORTANT]
> **Pause and predict**
>
> Does that make it impossible for two deliverers to send the same event at the same time?

No. The laptop's lid can close *between* the check and the call. When it opens an hour later, the program goes on with the next line, and
that line is the call. In the meantime, somebody else has sent this event, and maybe the next one too. The gap is tiny, and no code on our
side can close it. That's why receivers must cope with a late repeat, and [they have to anyway](../broker/once.md#three-promises).

What if the database is away when the call has ended? Then we know something that nobody else knows: the customer has the news. So `make`
tries to report again and again, until the lease is over. Only then is the call made twice.

**No connection to the database is held during a call.** The claim is committed before the call begins, and the report is a transaction of
its own. The pool has 10 connections for 100 calls, and that's plenty. If each call kept one, ten hanging servers would cut us off from our
own database. [The job queue](../queue/leases.md#why-not-hold-the-lock) had the same reason for its leases.

## Servers that do strange things

Here's the call itself. The parts about allowed addresses belong to [No Doors Into Our Network](ssrf.md), so skip those for now:

```python
{{#include ../../../webhooks/webhooks/call.py:call}}
```

Everything that can go wrong ends up in a `Result`, in *our* words. An error is an ordinary answer here, not an accident.

> [!WARNING]
> **Common mistake: a time limit that starts again with every byte**
>
> Many HTTP libraries have a "read timeout": give up if nothing arrives for 5 seconds. Now a server sends one byte every 4 seconds.
> Something always arrives, and the call never ends.

So we have one `deadline` for everything: looking up the name, connecting, the TLS handshake, and the answer's status and headers. It's
computed once, at the start, and doesn't care how busy the other side looks. (Connecting has a shorter limit as well, 3 seconds.) The tests
have a server that drips the status line, one that sends headers without an end, and one that says "100 Continue" forever:

```python
{{#include ../../../webhooks/tests/test_call.py:hanging}}
```

And when the status is there? Then it's decided: `2xx` is a success, everything else isn't. We don't need the rest, but hanging up in the
middle would write an error into the log of many an innocent server. So we listen a little longer:

```python
{{#include ../../../webhooks/webhooks/call.py:hear_out}}
```

At most one second, and about 64 KB. A server that answers with a gigabyte gets rid of a few pieces of it, and we've kept none of them in
memory.

## Stopping

A new version is installed, and somebody stops `deliver`. A hundred calls are on their way.

```python
{{#include ../../../webhooks/webhooks/deliver.py:run}}
```

It takes nothing new, and gives the calls on their way 20 seconds: 15 for the call and 5 for the report. Usually all of them end, and
nothing is sent twice. If one is still running after that, it's cancelled. The other way, being killed, is safe too. It only costs repeats.

Cancelling a task just *asks* it to stop, so we wait once more for the end. Otherwise, `main` would close the pool while a task is in the
middle of a query.

## What does a hanging neighbour cost?

Measured with the real ledger and broker, two readers and two deliverers, everything on one laptop (Intel Core Ultra 9 185H, Windows 11).
The time runs from the ledger's answer to a transfer until the receiver has the news. Three rounds, 40 transfers each:

| | Median, ms | 95 of 100 were faster than, ms |
|---|---|---|
| alone | 155, 141, 154 | 245, 243, 243 |
| beside 30 addresses that answer after 14 seconds | 173, 161, 143 | 349, 226, 231 |

The difference is about as large as the difference between two rounds. The slowest of all 240 took 399 ms, and that was *without* the
neighbours.

And how many calls per second? 4,000 or 5,000 events wait in the table, 100 accounts at each address:

| Addresses | Calls per second |
|---|---|
| 1 | 207, 279, 312 |
| 10 | 1272, 1238, 1288 |
| 50 | 1401, 1382, 1363 |

> [!IMPORTANT]
> **Pause and predict**
>
> One address gets far fewer calls per second than ten together. The receiver is the same quick program in all cases. Why?

At most 4 calls at once go to one address from each deliverer, so 8 from two of them, and 192 places stay empty. That's the price of
fairness. A stranger's server is probably glad about it too. Ten addresses may use 80 places, and from there to fifty there's little more to
gain: something else is the limit now.

One thing that costs time is on purpose: **every call opens a new connection**. On this laptop, without TLS, a call on a new connection took
1.4, 3.9 and 1.6 ms in three rounds, and 0.2 ms on one that's used again. With TLS and a real distance in between, it's more. In return, no
connection can go stale, no cookie survives, and the address is checked each time. The `shortcut:` comment says when to change that.

## Always the same number

Those weren't our first numbers. The first set said:

| Addresses | Calls per second |
|---|---|
| 1 | 92, 91, 87 |
| 10 | 93, 96, 93 |
| 50 | 90, 96, 97 |

That's slow, but not impossible. You could have written it into a book and gone on.

> [!IMPORTANT]
> **Pause and predict**
>
> There's something wrong with this table, and you don't need to know our code to see it. What is it?

The rows are all the same. One address may get 8 calls at once, and fifty may get 150. It *can't* make no difference, unless something else
is so slow that all of that doesn't matter.

It was the receiver. For the measurement, it lived in a test class, and Python's `unittest` runs `asyncio` in its **debug mode**. That mode
watches every single step, which is useful in tests and slow. We had measured how fast our *receiver* was, with debugging on. One line,
`set_debug(False)`, and the numbers were those from above.

Two things to take from this:

- **Before you believe a number, change something that must change it.** Twice the places, half the work. If the number doesn't move, you're
  measuring something else.
- **The slowest part decides**, and the measuring tool is one of the parts. It wasn't [the first
  time](../api/testing.md#my-first-measurement-was-wrong) that this happened to us.

> [!NOTE]
> **What could be different**
>
> - **A place for each endpoint**, or a process for each big customer. Perfect walls, and most places are empty most of the time.
> - **Keeping connections open** for endpoints that get many calls. Then you must notice when the other side has closed one, and check the
>   address again when the name moves.
> - **More at once for those who want it.** Let customers set the limit for their own server, up to a maximum.

> [!TIP]
> **Try it**
>
> Be a slow neighbour yourself. In a new terminal in the `webhooks` folder, start a server that takes 14 seconds for each answer:
>
> ```powershell
> $code = @'
> import asyncio
> from aiohttp import web
> async def slow(request):
>     await asyncio.sleep(14)
>     return web.Response(status=204)
> app = web.Application()
> app.router.add_post('/', slow)
> web.run_app(app, host='127.0.0.1', port=9101)
> '@
> .venv\Scripts\python -c $code
> ```
>
> Where you have `$token`, register it for both accounts, and make three transfers. `receive` should be running too:
>
> ```powershell
> $slow = Send "$hooks/endpoints" @{ url = "http://127.0.0.1:9101/"; accounts = @($shop, $taxes) } $token
> 1..3 | ForEach-Object {
>     Send "$ledger/transfers" @{ from_account = $shop; to_account = $taxes; amount = 10; currency = "INR" } $token "slow-$_"
> }
> $psql = "C:\Program Files\PostgreSQL\18\bin\psql.exe"
> $db = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_dev"
> $sql = "select e.url, e.slow, count(*) filter (where d.state = 'pending') as pending from endpoints e join deliveries d on d.endpoint_id = e.id group by e.id order by e.id"
> & $psql $db -c $sql
> ```
>
> Two seconds after the transfers, the shop had all of its news, and the slow one still waited for all six of its own. Ask again after 15
> seconds more: one is through, and `slow` has changed from `f` to `t`. From now on, it may have two calls at once, one for each account.
> When you're done, delete it:
>
> ```powershell
> Invoke-RestMethod "$hooks/endpoints/$($slow.id)" -Method Delete -Headers @{ Authorization = "Bearer $token" }
> ```

## Exercises

1. In a copy, let endpoints have four calls at once from their first moment in the quick room: in `claim`, replace `least(%(most)s, 1 + quick_calls)` with `%(most)s`. Run
   `tests.test_deliver`. Who waits, and for how long?
2. An endpoint answers after 14 seconds, and a thousand of its lanes have one event each. One deliverer runs, and no other endpoint is slow.
   How long until the last event is delivered? What changes with a second deliverer? And if ten endpoints are like that?
3. Take out the check of the clock in `make` (`if False:`), and run `tests.test_deliver.TroubleTest`. What do the tests that fail pretend?

<details>
<summary>Solution</summary>

1. The quick endpoint's news waits for as long as the neighbours hang. Thirty of them with four calls each want 120 places, and the quick
   room has 75. `test_slow_neighbours` gives up after ten seconds: its neighbours never let go. In real life, a call ends after 15 seconds
   at the latest, and then they move to the slow room.
2. Four at a time, 14 seconds each: 250 rounds, 3,500 seconds, almost an hour. A second deliverer adds four more calls at once, so half of
   that. Ten such endpoints want 40 places, but a deliverer's slow room has only 25. So 10,000 calls take 400 rounds, a bit more than an
   hour and a half. The quick ones don't notice any of it.
3. Both pretend that the machine slept for 11 seconds. In `test_too_late_to_send`, it happens after the claim. In
   `test_time_is_measured_from_before_the_claim`, the database's *answer* takes that long, and that's why `asked` is read before the
   question. In both, 19 seconds of the lease are left, and we need 20.

</details>
