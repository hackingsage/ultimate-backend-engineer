# Reading In

> **Source:** `rag/rag/api.py`, `rag/rag/chunk.py`, `rag/rag/ingest.py`, `rag/rag/migrations/0001_init.sql` · **You'll learn:** answering
> before the work is done, the dual write once more and a check that repairs it, cutting text into passages, and a worker that can die
> anywhere without leaving a mess.

You upload a document. It has to be cut into passages, and the embedding model has to look at every one of them. For the 19 chapters of
Parts I and II as one document, about 140 KB, that took 7.5 to 8.0 seconds in three tries (Intel Core Ultra 9 185H laptop, Windows 11,
other programs running).

Nobody should have to hold a connection open for that. So the API saves the document, says "got it", and somebody else does the work. You built
that somebody in [Part II](../queue/first-job.md).

## "Got it"

```python
{{#include ../../../rag/rag/api.py:add_document}}
```

In the same three tries, this answer came after 15 to 80 ms. It says `201`, with an id and the state `waiting`. With the id, you can ask how
it's going: `GET /v1/documents/{id}`. There are only three states:

```sql
{{#include ../../../rag/rag/migrations/0001_init.sql:documents}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> The document is saved in one database, and the job is added to another system. You've met this shape before. What can go wrong between the
> two?

## The dual write, again

It's the [dual-write problem](../broker/outbox.md) of Part V. We commit the document, and die before we add the job. Or the queue is down.
The document says `waiting`, and nobody will ever come for it.

The other order is no better: a worker could take the job before the document is committed. It would find nothing, and report "done".

In Part V, the answer was an outbox: a table of things still to be said, written in the same transaction. Look at the `documents` table again.
We have one already! A row that has been `waiting` for long *is* the note that says "somebody still has to do this". All we need is somebody who
reads those notes:

```python
{{#include ../../../rag/rag/ingest.py:check}}
```

The worker program runs this once a minute, next to its real work. It can't know whether a job got lost or is only slow. So it doesn't try to
find out. It adds the job **again**, for every document that has waited for more than a minute:

```python
{{#include ../../../rag/rag/ingest.py:add_job}}
```

The last argument is the `unique_key`: the document's id and its attempt, such as `01a29e09…:1`. If the queue has a job with that key,
it answers with that job, and adds nothing. If the job never arrived, it's added now. Asking twice is harmless, so we ask whenever in doubt.

I tried it: I stopped the queue and uploaded a document. The answer was still `201`, and the document stayed `waiting`. Then I started the queue
again. 57 seconds later, the document was `ready`.

One thing wasn't so nice. With the queue stopped, the upload took 2.0 to 2.1 seconds, because on Windows it takes a while to find out that
nobody is listening. "At once" depends on the queue answering at once. And a queue that accepts the request but never answers would hold up every upload. So
`enqueue` in `api.py` waits at most 2 seconds. After that the check takes over, as if the job had been lost.

### When a job dies

The queue tries a job ten times, with [growing waits](../queue/retries.md), and then calls it `dead`. The check hears about that too, because the queue
answers with the job *and its state*. A dead job makes the document `failed`, with the job's last error, so that you can see it.

There it stays, until somebody asks for another try with `POST /v1/documents/{id}/retry`.

> [!IMPORTANT]
> **Pause and predict**
>
> Why does `retry` have to raise the attempt number? What would the queue say to the old key?

"I know that one: it's dead." The queue remembers a dead job for 30 days, and its key with it. A new attempt number makes a new key, and so a
new job. The number has a second use: a job from an older attempt that turns up late sees that it's out of date, and does nothing.

## Cutting a document into passages

Now the worker has a document. It could cut it every 300 words. But then a passage starts in the middle of a sentence and ends in the middle
of a program. `split` cuts where the author did:

```python
{{#include ../../../rag/rag/chunk.py:split}}
```

`_blocks` goes through the Markdown line by line, and hands over one paragraph or code block at a time, with the headings above it. Then `split` packs
them into passages, by five rules:

- **Paragraphs stay together**, as many as fit into 300 words. Only a paragraph that is longer than that by itself gets cut.
- **A code block stays in one piece.** Half a function helps nobody. One that's too long becomes a passage of its own.
- **But nothing is longer than 8,000 characters.** Somebody will upload a log of a megabyte as one code block, or a text in a language
  without spaces, which is one endless "word". Our first version made that one passage. It then turned up among the five best for many
  other questions, and no model could have read the prompt. Now it's cut, at the end of a line if there is one. The longest passage in this
  book has 5,350 characters, so nothing changed for our measurements.
- **A new heading starts a new passage**, and each passage carries its headings, like `Transactions > Locking in order`. A passage that says
  "it locks both rows" means little on its own. With its headings, it can be found and understood.
- **A little overlap.** If a section needs several passages, the next one begins with up to 40 words from the end of the one before. Two paragraphs of 200 words
  become passages of 200 and 240 words. A sentence that belongs to both sides of the border is then whole in at least one of them.

Why 300 words? Small passages say one thing clearly, but lose what's around them. Large ones keep it, but their meaning gets blurred. We
tried 150 too: with both searches combined, 26 of 52 questions found the right passage, against 36 with 300. We looked at these results before we
decided, so the 36 may flatter us a little. [How Do You Know?](measuring.md) explains why that matters.

The last sentence of the docstring looks harmless: *the same text always gives the same passages, in the same positions.* Everything below depends on it.

## A job that can stop anywhere

```sql
{{#include ../../../rag/rag/migrations/0001_init.sql:passages}}
```

Two details matter here. `embedding` may be null: a passage can exist before the model has looked at it. And a document can't have two passages in
the same position. Now the heart of this chapter:

```python
{{#include ../../../rag/rag/ingest.py:read_in}}
```

Three steps. Save the passages. Compute the numbers for those that have none, 32 at a time, and save each batch. When nothing is missing, make
the document `ready`. Searches only look at `ready` documents, so nobody ever finds half of one.

The first step is this:

```python
{{#include ../../../rag/rag/ingest.py:save_passages}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> The queue promises [*at least once*](../queue/twice.md), so this may run twice for one document. Go through the three steps. What does the second run
> do, if the first one died after two batches?

It cuts the text again, and gets exactly the same passages. `on conflict … do nothing` skips every one of them. Then it asks for passages without numbers.
Two batches have theirs, so it starts with the third. Wherever the first run died:

| It died… | What the next run finds | What it does |
|---|---|---|
| before the passages were saved | nothing: they're saved all or none | everything |
| after some batches | passages, some without numbers | only the missing ones |
| while the model was computing | that batch still without numbers | that one batch again |
| after the last batch | nothing missing | makes the document `ready` |
| after `ready`, before telling the queue | state `ready` | nothing, and reports "done" |

We never wrote code for "continue after a crash". There's no saved position, and no cleanup. Each step looks at what's *there*, and adds what's missing. In Part
II, we made a payment safe to repeat with a key. This is the other way: describe the result you want, and work until it's true.

What if two workers have the same document at the same moment? They compute some numbers twice, and write the same values into the same rows. That's wasted
time, not damage.

> [!WARNING]
> **Common mistake: delete everything and start over**
>
> Deleting the old passages at the start of each run also gives the right result, if only one run works at a time. But two at once would delete
> each other's work. And a long document whose worker keeps dying would never get finished, because every try starts from zero.

## Keeping the lease

A long document takes longer than the 30 seconds for which the queue lends us a job. So while one task works, a second one renews the
[lease](../queue/leases.md):

```python
{{#include ../../../rag/rag/ingest.py:work}}
```

`asyncio.wait` returns as soon as *one* of the two is finished. Usually that's the work, and the keeper is cancelled. If it's the keeper, then the
lease is lost, and the work is cancelled: another worker may have the job by now.

Cancelling only *asks* a task to stop. So the worker then waits, with `gather`, until both have really ended. Our first version didn't, and
could close the database under a query that was still being undone.

```python
{{#include ../../../rag/rag/ingest.py:keep_lease}}
```

It's the same careful arithmetic as in [The Worker](../queue/worker.md): count from when the renewal was *sent*, and stop a sixth early. This only
works because `read_in` computes in another thread, with `asyncio.to_thread`. On the event loop, the model would keep the keeper from renewing. Exercise 3 shows it.

And the order at the end is the one from Part II: do it, then report it. If the report gets lost, the job comes back, finds the document `ready`, and is done at once.

Does all of this really hold when workers die at random moments? A test kills 15 of them in the middle of their work. [Breaking It](breaking.md)
tells that story.

> [!NOTE]
> **What could be different**
>
> - **An outbox and a sender**, as in the ledger. The job would go out within moments of a crash, not within a minute or two. For documents, a minute is fine, and
>   the check is much less code.
> - **The job queue in the same database.** Then document and job fit into one transaction, and the dual write is gone. The price is that the two
>   systems can't live apart.
> - **Passages of whole sentences, or cut by topic** with the help of a model. Better borders, more work per document. You'd have to measure whether it finds more.

## Exercises

1. Be the worker that gives up. Stop the real one with Ctrl+C. Then, in the terminal from [chapter 1](asking.md) with `$api` and `$json`:

   ```powershell
   $auth = "Authorization: Bearer dev-worker-token-1"
   $queue = "http://127.0.0.1:8082/v1"
   $doc = curl.exe -s "$api/documents" -H $json -d '{\"title\": \"Doomed\", \"text\": \"This one will not make it.\"}' | ConvertFrom-Json
   $lease = (curl.exe -s "$queue/leases" -H $json -H $auth -d '{\"queue\": \"rag\", \"worker\": \"me\", \"max\": 1}' | ConvertFrom-Json).leases[0]
   curl.exe -s "$queue/leases/$($lease.token)/fail" -H $json -H $auth -d '{\"error\": \"I gave up\", \"for_good\": true}'
   curl.exe -s "$api/documents/$($doc.id)"
   ```

   Which state is the document in? Start the worker again, wait two minutes, and look once more. Then bring it back with
   `curl.exe -s -X POST "$api/documents/$($doc.id)/retry"`.
2. In `save_passages`, delete the line with `on conflict`. Set the two variables for the tests, as below, and run
   `.venv\Scripts\python -m unittest tests.test_ingest.ReadInTest`. Which test fails?

   ```powershell
   $env:TEST_DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_test"
   $env:QUEUE_TEST_DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_test"
   ```

3. In `read_in`, call the model on the event loop: `vectors = embedder.embed([…])`, without `await asyncio.to_thread`. Run
   `.venv\Scripts\python -m unittest tests.test_ingest.RenewTest`. What happened to the lease?
4. Somebody "simplifies" the `unique_key` to just the document's id. The payload stays as it is. What happens to a `retry`?

<details>
<summary><b>Solution hints</b></summary>

1. First it's still `waiting`: the job is dead, but nobody has told the document. The check does, once the document is a minute old: `failed`, with the error
   `I gave up`. The retry answers `"state": "waiting", "attempt": 2`, and a few seconds later the document is `ready`.
2. `test_again_after_a_crash_does_only_what_is_missing`, with a `UniqueViolation`. The database still refuses to store a passage twice, so nothing gets
   mixed up. But the job can never finish after a crash.
3. "not within 20 s: job done at the first attempt". The test's lease lasts one second, and its model takes 1.5. The keeper gets no turn while
   the model computes, so the queue takes the job back and counts a failed attempt.
4. The queue has a job with that key, but its payload says attempt 1, and the new one says 2. It answers 422 `unique_key_reused`, as it should. The document
   stays `waiting`, and the check gets the same answer every minute, until the queue forgets the dead job after 30 days.

</details>
