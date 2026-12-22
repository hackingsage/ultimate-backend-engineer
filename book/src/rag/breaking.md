# Breaking It

> **Source:** `rag/tests/test_ingest.py`, `rag/tests/test_answer.py`, `book/data/rag-bench.txt` · **You'll learn:** killing workers at
> random, letting the database be the witness, a test that was too small to see a bug, and where this part leaves us.

[Reading In](reading-in.md) made a big promise: a worker can die at any moment, and the next one finishes the job without doing finished
work again. This chapter tries to break that promise. Then it breaks the model.

## Fifteen dead workers

The test has forty documents of 200 passages each, the real job queue, and real workers: separate programs, started with `python -m rag
work`. Only the embedding model is replaced by a stand-in, so that the test needs no download.

```python
{{#include ../../../rag/tests/test_ingest.py:crash_kills}}
```

Each worker lives for one to two seconds, and that includes starting up. Then `kill` ends it: no warning, no `finally`, no goodbye to
the queue. Its [lease](../queue/leases.md) runs out after two seconds, and the next worker gets the job. The sixteenth may live, and finishes
what's left.

At the end, the test prints how far things were at each kill. One run of mine, from an earlier version with twenty documents:

```text
crash test: seed 310599500, documents ready at each kill: [0, 0, 0, 0, 0, 1, 1, 4, 4, 7, 10, 11, 13, 14, 16]
```

That line matters, because it shows how good the test was. Other programs were running at the time. Later, on a quiet laptop, I ran it three
times more, and all twenty documents were ready by the fourth, the seventh and the seventh kill. The kills after that hit workers with
nothing to do. All four runs passed, but the first one had tested more. A test with fixed times gets weaker when the machine gets quicker.
So we changed it. There are forty documents now, and the test stops killing when nothing is left to interrupt. It also counts the kills that
hit a worker *at work*: one that had already saved something. In three runs, that was 7, 8 and 11. With fewer than three, the test **fails**.
A test that can no longer find anything should say so.

## The witness

> [!IMPORTANT]
> **Pause and predict**
>
> At the end, every passage must be there once, with its numbers. That's easy to check. But how can we tell that no numbers were computed
> *twice*? The result looks exactly the same.

We could let each worker count. `Worker.computed` does, but a killed worker takes its count with it. The witness has to be somebody who
survives. So the test asks the database:

```python
{{#include ../../../rag/tests/test_ingest.py:count_writes}}
```

A **trigger** is a piece of code that Postgres itself runs whenever a row changes. This one makes a note each time a passage gets its
numbers, in the same transaction. No worker knows about it, and none can avoid it. Afterwards, each passage must have exactly one note:

```python
{{#include ../../../rag/tests/test_ingest.py:crash_checks}}
```

Be exact about what this proves. The trigger sees numbers being *saved*. A worker that dies between computing a batch and saving it has
worked for nothing, and nobody notes it. That can't be avoided: until something is saved, it hasn't happened. What the test proves is that
no passage that *had* its numbers got them a second time.

## Putting bugs in

A test that has never failed has proved nothing. So I put bugs in, one at a time, in a copy, and ran all tests of `test_ingest.py`:

| The bug | Who noticed |
|---|---|
| A new run throws the numbers away and computes them all again | the crash test, and the test for "only what's missing" |
| Passages are saved without `on conflict do nothing` | the same two: the second run fails at the first passage, every time |
| The worker says "done" *before* the work | the crash test, and two others: documents stay `waiting` forever |
| The lease is never renewed | only the test with a short lease and a slow model |
| A dead job isn't passed on to its document | only the test for dead jobs |
| The check adds the job under a new key each time | the tests for the lost and for the dead job, and one more |

Look at the last three. The crash test **missed** them all. When a job takes less time
than its lease, renewing doesn't matter. No job became dead, because none was killed ten times. And the check only looks at documents that
have waited for a minute, and by then the test is over. Chaos finds what you didn't think of. For what you *did* think of,
write a small test that aims at it. [The queue](../queue/chaos.md) and [the broker](../broker/killing.md) taught us the same.

## The test that was too small

The first bug in the table is the most interesting one, because the first version of the crash test **didn't see it**. Its documents were
too small.

> [!IMPORTANT]
> **Pause and predict**
>
> A worker computes numbers in batches of 32 passages, and saves each batch. Suppose that every document has only 20 passages. When would
> a kill have to happen, so that a run after it can compute something twice?

After the numbers are saved, and before the document is `ready`. With 20 passages there's one batch, and right after it comes `ready`:
a tiny moment. A kill before it finds nothing saved, so nothing can be done twice. A kill after it finds a finished document. The bug is
there, and there's almost no way to see it.

I tried it again for this chapter, with the bug in:

| Passages per document | Runs that caught the bug |
|---|---|
| 20 | 1 of 3 |
| 200 | 3 of 3 |

One of three is nastier than none. It would have looked like a test that "sometimes fails for no reason". With 200 passages, there are seven
batches, and so seven times as many moments that matter. In the three runs, 160, 256 and 544 passages had their numbers saved twice.

> [!WARNING]
> **Common mistake: test data that's too nice**
>
> Small and tidy data makes tests quick, and hides everything that only happens *in between*. Ask for each limit in your code (a batch of
> 32, a page of 100, a buffer of 64 KB) whether any test ever goes beyond it.

## The job that got lost

The [dual write](../broker/outbox.md) has a test of its own. A document is saved, and its job is never added, as if we had died in between:

```python
{{#include ../../../rag/tests/test_ingest.py:lost_job_test}}
```

The check runs *twice*, and there's still only one job. A document that's too young is left alone: its job is probably on its way. The
test beside it lets a job die for good, and wants to see the document `failed`, with the job's error.

## When the model misbehaves

The other dangerous neighbour is the language model. The real one is slow and hard to command, so the tests have
[the stand-in](too-many.md) from the last chapter, which can misbehave on request:

| The model… | We… |
|---|---|
| accepts the question, and never says a word | give up at the first-word limit, and close the connection so that it stops |
| starts, and then writes too slowly | give up at the second limit |
| sends something that isn't JSON | end with "the model's answer is garbled" |
| isn't there at all | say that it can't be reached |
| is busy, and says 429 | wait as long as it asks, and try again |
| is busy for longer than we can wait | give up *at once*, instead of waiting for a "no" that's certain |

Whenever there's no answer in the end, the client gets an event `error`, and its place at the gate is free again. Nothing here makes the model better. It only makes
sure that its trouble doesn't become ours: search, documents and `/healthz` go on.

## What we measured

All on one laptop (Intel Core Ultra 9 185H, Windows 11), with `gemma-3-4b-it` as the language model. The raw data is in `book/data/`, in
`rag-bench.txt` and the `rag-*.json` files.

| | |
|---|---|
| Right passage among the first five, of 52 questions | by words 23, by meaning 32, [both](both.md) 36 |
| Embedding one passage | 26.1 to 28.2 ms alone, 17.1 to 18.6 ms in batches of 32 |
| First word, prompt read by the processor | after 54.8 to 196.3 s |
| First word, prompt read by the graphics processor | after 7.1 to 32.7 s |
| Citations of passages that weren't given | 0, in every run |
| [Final prompt](answering.md), 16 practice questions | 12 right, as judged by reading |

## What it can't do

- **It can be wrong, and sound sure.** With every citation valid. It's a tool that helps you find the place, and then *you* read it.
- **It misses things.** For 16 of our 52 questions, the right passage wasn't among the five. No prompt can repair that.
- **The final prompt was never run on the full test set.** The [command](answering.md#a-practice-set) is waiting for you.
- **A document can try to give the model orders**, and we can't rule out that one succeeds.
- **Two questions at a time**, and one client can take all ten places.
- **Everybody with a key sees every document**, and there are no PDFs, no pictures, and no second question that refers to the first.

> [!NOTE]
> **What could be different**
>
> - **Kill the queue and the database too**, as in [the broker's chaos test](../broker/killing.md). Here only the workers die. The queue has
>   its own chaos test, but nobody has tried all of it together.
> - **A repeatable crash.** The test prints its seed, which fixes when it kills. But the seed doesn't control the programs, so
>   the same seed won't give you the same run. Stopping a worker at one exact line would, and you'd need one test for each line.

> [!TIP]
> **Try it**
>
> In the `rag` folder. The tests build the real queue from `../queue`, so you need Go, and the queue's test database:
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_test"
> $env:QUEUE_TEST_DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_test"
> .venv\Scripts\python -m unittest tests.test_ingest.CrashTest
> ```
>
> It takes about half a minute. Run it three times, and compare how many documents were ready at each kill.

## Where we stand

The four questions once more, for this part:

1. **What if it happens twice?** Each passage has its place in the document, and one that has its numbers is left alone.
2. **What if too many come at once?** Two are answered, eight wait, and the rest hear "no" at once.
3. **What if it stops halfway?** The lease runs out, and the next worker does what's missing. A lost job is added again.
4. **How would I know?** Which document is `failed`, and why, stands in the database. Whether the *answers* are any good, only a test set
   can tell, and somebody who reads them.

The last one is what this part added. Until now, a test could say "right" or "wrong". The ledger's books balance, or they don't.
Here, the best we have is "36 of 52", and a person who reads. You'll meet that again wherever a model is involved.

Six of the [nine systems](../start/big-picture.md) stand. Three are left:

- **Part VII: webhooks**, in Python. The broker announces each transfer, but only to our own programs. Webhooks bring the news to the
  *customers'* servers, which we don't control: slow, broken, or gone.
- **Part VIII: real-time analytics**, in Go and Python. It reads the same events, and adds them up while they arrive, even when some come late.
- **Part IX: the service registry**, in Go. So far, every address stands in a configuration file. The registry knows where everybody is. If it's wrong, nobody
  finds anybody, so it runs on several machines that lose nothing when one of them dies. [Voting](../cache/voting.md) was the first
  half of that.

## Exercises

1. Put the first bug in yourself. In `read_in`, right after `computed = 0`, add these lines, and run the crash test:

   ```python
   async with pool.connection() as conn:
       await conn.execute("update passages set embedding = null where document_id = %s", (document_id,))
   ```

   Then change `SECTIONS` in the test from 200 to 20, and run it a few times.
2. The trigger has the condition `when (new.embedding is not null)`. What would go wrong without it, with the bug from exercise 1? And
   without the bug?
3. The worker reports a job as done only after its work is saved. What if it dies exactly between the two?

<details>
<summary>Solution</summary>

1. With 200 sections it fails with *"numbers saved more than once for these passages"*, and a long list of pairs such as `(1003, 2)`: a
   passage, and how often it was saved. With 20, it passes in some runs. Take the lines out again.
2. With the bug, throwing the numbers away would be noted as a save too. The test would fail all the same, but its counts would be wrong.
   Without the bug, nothing changes: nobody ever sets the numbers to null. The condition keeps the note honest: it says "saved", so it should
   mean that.
3. The queue hears nothing, and gives the job out again when the lease has run out. The next worker finds the document `ready`, does nothing,
   and reports it as done. That's [at least once](../queue/twice.md), with a step that's safe to repeat.

</details>
