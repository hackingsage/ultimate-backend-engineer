# Python, Asynchronously

> **Source:** `rag/rag/db.py`, `rag/rag/__main__.py`, `rag/rag/ingest.py` · **You'll learn:** what waiting costs, the event loop,
> coroutines, `await` and tasks, how one slow call stops everything, cancelling, and a pool of database connections.

Look at what our API does all day. It waits for a client to send its question. It waits for Postgres. It waits for the language model, for
many seconds. The computing in between is tiny. So the skill this program needs most is waiting for many things at once.

In Parts I to V, you wrote `go f()` and didn't think much about it. Python has a different answer, and it has a trap that Go doesn't have.
This chapter is about both.

## One waiter, many tables

Think of a restaurant with one waiter. They take an order, bring it to the kitchen, and don't stand there until the food is ready. They go
to the next table. One waiter can serve a room full of people, because most of the time, everybody is waiting for the kitchen.

In Python, the waiter is called the **event loop**. It's one loop, in one thread: *who can go on? Let them run until they have to wait. Next.*
The library for it is `asyncio`. Save this as `waiting.py` in any folder:

```python
import asyncio
import time


async def wait():
    await asyncio.sleep(1)  # stands for a slow answer from somewhere


async def main():
    start = time.perf_counter()
    for _ in range(3):
        await wait()
    print(f"one after the other: {time.perf_counter() - start:.2f} s")

    start = time.perf_counter()
    await asyncio.gather(wait(), wait(), wait())
    print(f"together: {time.perf_counter() - start:.2f} s")


asyncio.run(main())
```

There are four new words in it:

- A function with `async def` makes a **coroutine**: a function that can pause in the middle and go on later. Calling `wait()` doesn't run
  it. It only hands you the coroutine, like a recipe that nobody has cooked yet.
- **`await`** runs it and waits for the result. While it waits, the event loop is free to run somebody else. An `await` is the *only* place
  where that can happen.
- A **task** is a coroutine that the event loop runs on its own, next to the others. You start one with `asyncio.create_task`. It's
  the closest thing to `go f()`.
- **`gather`** makes tasks out of several coroutines, and waits for all of them.

> [!IMPORTANT]
> **Pause and predict**
>
> `async` and `await` are everywhere in the first half of `main` too. How long does each half take?

On my laptop, an Intel Core Ultra 9 185H with Windows 11, three runs gave 3.03 to 3.04 s one after the other, and 1.01 s together. `async`
alone makes nothing faster. The first half waits for each before it starts the next. Only tasks wait at the same time.

> [!WARNING]
> **Common mistake: forgetting the `await`**
>
> Write `wait()` without `await`, and nothing happens. No error, only a warning when Python throws the recipe away:
> `RuntimeWarning: coroutine 'wait' was never awaited`. If a line of your program seems to have no effect, look for that.

Our worker uses `gather` for two loops that never end: one reads documents in, and the other looks for lost jobs once a minute. Both are in
[Reading In](reading-in.md).

```python
{{#include ../../../rag/rag/__main__.py:work}}
```

`async with` is Python's `defer`: whatever happens inside, the queue's connection is closed at the end.

## One slow call stops them all

The waiter only works if they never stand still. What if one guest wants a long story told, right at the table? Save this as `stopping.py`:

```python
import asyncio
import time

longest = 0.0


async def heartbeat():
    global longest
    while True:
        start = time.perf_counter()
        await asyncio.sleep(0.1)
        longest = max(longest, time.perf_counter() - start)


async def main():
    beat = asyncio.create_task(heartbeat())
    await asyncio.sleep(0.5)
    time.sleep(2)  # the slow call
    await asyncio.sleep(0.5)
    beat.cancel()
    print(f"the longest pause between two heartbeats: {longest:.2f} s")


asyncio.run(main())
```

The heartbeat wants to beat every 0.1 seconds. It stands for everybody else: the other requests, `/healthz`, the renewal of a lease.

> [!IMPORTANT]
> **Pause and predict**
>
> `time.sleep(2)` isn't `asyncio.sleep(2)`. It has no `await`. What does the heartbeat say?

The longest pause was 2.08 to 2.09 s in three runs. For two seconds, *nothing* else ran. There's no `await` in `time.sleep`, so the event loop never
got a chance.

This is the trap. In Go, a goroutine that sleeps or computes bothers nobody: Go's scheduler takes the processor away from it, and other goroutines
run on other cores anyway. Python's event loop can't take anything away. It relies on everybody being polite.

Nobody writes `time.sleep` in a server. But our embedding model does the same thing in disguise: it computes. I put 32 passages through it on the
event loop, with the same heartbeat, and the longest pause was 1.22 to 1.32 s in three rounds (other programs were running). During that
time, the worker couldn't have renewed its lease, and an API couldn't have answered anybody.

The fix is one line. **`asyncio.to_thread`** runs an ordinary function in another thread, and gives you something to `await`. In
`stopping.py`:

```python
    await asyncio.to_thread(time.sleep, 2)
```

Now the longest pause is 0.11 s. With the model and its 32 passages, it was 0.11 to 0.15 s. The work doesn't get
shorter, but it's no longer in the way. You'll see this line in `read_in`, in the next chapter, and around the model in every search by meaning.

It isn't a cure for everything. Python normally lets only one thread run Python code at a time, so ten threads of pure Python computing take turns on
one core. Our model is different: onnxruntime computes in C++, and lets other threads run meanwhile. Go has no such limit.

## Is it worse than Go, then?

It's different, and one difference is even pleasant.

| | Go | Python's asyncio |
|---|---|---|
| who runs | many goroutines, on all cores | one task at a time, in one thread |
| switching | nearly anywhere | only at an `await` |
| a slow call | delays only itself | delays everybody |
| two kinds of functions | no | yes: only an `async` function can `await` |
| shared variables | need a lock or a channel, always | safe between two `await`s |

Look at the last line. In Go, `count++` in two goroutines is a bug. In asyncio, no other task can run between two `await`s, so a check
and the change after it belong together without a lock. The limit in [Too Many Questions](too-many.md) relies on it. But put an `await` between the check and
the change, and you have the same race as in [Part I](../api/transactions.md) again.

For a program that mostly waits, one core is plenty. For one that computes in Python itself, you'd start several processes, or write it in Go.

## Stopping a task

A client hangs up. Whatever we're doing for it should stop. In Go, a `context` ends, and every function has to look at it. In asyncio, you
**cancel** the task: at the `await` where it's waiting, Python raises `CancelledError`, as if the waiting itself had failed. Save this as
`cancelling.py`:

```python
import asyncio
import time


async def patient():
    try:
        await asyncio.sleep(10)
    finally:
        print("giving my place back")


async def main():
    start = time.perf_counter()
    task = asyncio.create_task(patient())
    await asyncio.sleep(0.5)
    task.cancel()
    try:
        await task
    except asyncio.CancelledError:
        print(f"gone after {time.perf_counter() - start:.1f} s")


asyncio.run(main())
```

It prints `giving my place back` and `gone after 0.5 s`. The `finally` runs on the way out, and so does the end of an `async with`: connections go back,
places get free. That makes it easy to be tidy. In chapter 9, [a client that hangs up](too-many.md) stops the language model this way.

`CancelledError` isn't an `Exception` in Python's family tree, so an ordinary `except Exception` lets it through. If you do catch it, raise it
again. A task that swallows it can't be stopped.

## The loop on Windows

All our commands start their event loop in one place:

```python
{{#include ../../../rag/rag/db.py:run}}
```

The loop needs the operating system to tell it when a connection has news, and Windows has two ways to do that. Python's default there, the
**Proactor** loop, uses the newer one. `psycopg`, our Postgres library, needs the older one, the **selector** loop. With the
default, it refuses at once: `Psycopg cannot use the 'ProactorEventLoop' to run in async mode`.

The selector loop has a price: on Windows, it can't start other programs. `asyncio.create_subprocess_exec` raises `NotImplementedError`. So
where we need another program, such as `git` in the measurements or a worker in the tests, we use the ordinary `subprocess`. On Linux, one
loop does both, and `run` changes nothing.

## A pool of connections

One connection to Postgres can do one thing at a time. If forty requests shared one, they'd stand in line. If each opened its own, we'd pay for
opening it every time, and Postgres allows only 100 by default. So we keep a **pool**: a few open connections that tasks borrow and give back.

```python
{{#include ../../../rag/rag/db.py:connect}}
```

`async with pool.connection() as conn:` borrows one. At the end of the block, it commits (or rolls back, if there was an error) and gives the
connection back. If all are taken, the task waits for one, and that's an `await` like any other. I let four tasks run `select pg_sleep(1)` at once, three times:

| connections in the pool | all four done after |
|---|---|
| 1 | 4.0 to 4.1 s |
| 2 | 2.1 to 2.2 s |
| 4 | 1.2 to 1.5 s |

So the pool is also a limit on how much we ask of Postgres at once: 10 for `serve`, 2 for `work`. The rule that goes with it: **give the connection back before you wait for something slow.** A
task that holds one while the model computes makes others wait for nothing.

## Migrations, under a lock

You know this one from [Part I](../api/schema.md), in Go. Here's the same idea in Python:

```python
{{#include ../../../rag/rag/db.py:migrate}}
```

Two copies that start at once must not both create the tables. The first takes the advisory lock, the second waits at that line, and then finds
that there's nothing left to do. The lock ends with the transaction, so a crash can't leave it behind.

> [!NOTE]
> **What could be different**
>
> - **Threads instead of asyncio.** One thread per request, and ordinary functions everywhere. Simple, and good enough for many services.
>   Each thread costs memory, though, and you can't cancel one.
> - **uvloop**, a faster event loop, which doesn't run on Windows. Our loop spends its time waiting, so we'd hardly notice.
> - **FastAPI or another framework** on top. It would check inputs and write the API's description for us. `aiohttp` is enough here, and it's
>   server and client in one.

## Exercises

1. In `waiting.py`, replace `await asyncio.sleep(1)` with `time.sleep(1)`. How long does "together" take now, and why?
2. In `cancelling.py`, replace `await asyncio.sleep(10)` with `await asyncio.to_thread(slow)`, where `slow` sleeps for two seconds with `time.sleep`
   and then prints `the thread finished anyway`. What gets printed, and in which order?
3. In `migrate`, delete the line with `pg_advisory_xact_lock`. In the `rag` folder, set
   `$env:TEST_DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_test"` and run `.venv\Scripts\python -m unittest tests.test_db`.
   But it says `create table if not exists`! So what goes wrong?

<details>
<summary><b>Solution hints</b></summary>

1. Three seconds, as if there were no `gather`. There are three tasks, but none of them ever pauses, so each blocks the loop for a second.
2. `giving my place back`, `gone after 0.5 s`, and a second and a half later, `the thread finished anyway`. The *task* stopped waiting. The *thread*
   can't be stopped; Python has no way to do it. So `to_thread` isn't for work that must stop when you say so. Our worker lives with it: the
   numbers from an abandoned thread are thrown away.
3. `UniqueViolation: duplicate key value violates unique constraint "pg_type_typname_nsp_index"`. Both transactions looked, both saw no table,
   both tried to create it, and one ran into the other inside Postgres's own tables. "If not exists" is a check and then a change, with a gap in between.

</details>
