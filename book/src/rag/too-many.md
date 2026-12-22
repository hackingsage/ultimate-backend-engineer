# Too Many Questions

> **Source:** `rag/rag/api.py`, `rag/rag/gate.py`, `rag/rag/answer.py`, `rag/tests/test_api.py` · **You'll learn:** streaming an answer,
> why a line must be short, refusing at once, stopping work that nobody waits for, and a test that passed with the bug in it.

The ledger answers in milliseconds. Our language model needs many seconds for *one* answer, and it keeps the whole machine busy
meanwhile. That changes what a server has to be careful about.

## Where the time goes

> [!IMPORTANT]
> **Pause and predict**
>
> The model reads five passages, and then writes a few sentences. Which takes longer, the reading or the writing?

The reading. Before the first word can appear, the model has to work through the whole prompt, every token of five passages. The answer has
at most 400 tokens, and usually far fewer. Measured with `gemma-3-4b-it` on a laptop (Intel Core Ultra 9 185H, Windows 11), one question at
a time:

| The prompt is read by | Seconds until the first word |
|---|---|
| the processor, 20 questions | 54.8 to 196.3 |
| the graphics processor in the same laptop, 62 questions, two runs | 7.1 to 21.1 |

So more than three minutes can pass in silence, and nothing is broken. In the two runs on the graphics processor, waiting for the first
word took 74 and 62 percent of all the time.

## An answer in pieces

Nobody likes to stare at an empty page for so long. We can't make the first word faster, but we can send what we have as soon as we have it.
The passages are there after the search, so they go first. Then comes each piece of the answer.

We use **Server-Sent Events**, SSE for short: an ordinary HTTP response that doesn't end yet. Each event is a few lines of text, and an empty
line ends it:

```text
event: sources
data: {"passages": [{"n": 1, "title": "Leases", "heading": "Leases", "text": "A lease is a lock with an end. …", …}]}

event: token
data: {"text": "Paris"}

event: token
data: {"text": " is"}

event: done
data: {}
```

Here's the code that sends them. An `async for` takes the pieces from the model as they come:

```python
{{#include ../../../rag/rag/api.py:stream_answer}}
```

Look at the comment about 200. The status is the first line of a response. Once it's gone, we can't change our mind. If the model breaks
off after ten words, it's too late for a 500. So an error is an event too, and every stream ends with `done` or `error`. If a client sees
neither, the connection broke, and what it has is half an answer.

## Two clocks

How long do we wait for the model? One limit for everything would be wrong. Set it to 30 seconds, and the processor never gets to its first
word. Set it to six minutes, and a model that's dead keeps you waiting for six. It's like [the gateway's clocks](../gateway/timeouts.md):
different silences mean different things.

```python
{{#include ../../../rag/rag/answer.py:read_stream}}
```

The first word must come within `FIRST_WORD`, 240 seconds by default: a little more than the slowest one we measured. When it's there, the
second deadline takes over, two minutes after the first one. If your model is faster, set `FIRST_WORD` lower. It's the time that people wait
in vain when the model hangs.

That clock only runs while we *read from the model*. Handing a piece to the client has a limit of its own:

```python
{{#include ../../../rag/rag/api.py:send}}
```

A client that hangs up is noticed. But what about one that stays and simply doesn't read? Our first version waited for it, for as long as it
liked. It kept its place and kept the model busy, and two such clients were enough to stop all answers. The reviewer found that, and
`test_a_client_that_stops_reading_loses_its_place` plays it. Now it has 10 seconds for each piece, and then we hang up on *it*.

## The line

Now twenty people ask at the same time. A model on a laptop doesn't write twenty answers as quickly as one.

> [!IMPORTANT]
> **Pause and predict**
>
> We could let everybody wait. Nobody is refused, and everybody gets an answer in the end. What's wrong with that?

Each new question waits for all those before it. If more keep coming than we can answer, the line only grows. After a while everybody waits
so long that they give up, and we spend our time on answers that nobody reads any more. A line doesn't make a server faster. It only helps
with short bursts.

So our line has an end. **Two** questions are being answered, **eight** may wait, and the next one hears "no" at once. That's called
**backpressure**: whoever is overloaded says so, instead of quietly falling behind.

```python
{{#include ../../../rag/rag/gate.py:gate}}
```

A **semaphore** is a lock with several places: here two can hold it, and the others line up. The important part comes *before* it. The check
looks at the numbers and refuses, with no `await` in between. In `asyncio`, [nothing else can run](asyncio.md) between two `await`s, so
nobody can slip in after the check. In Go, we needed a mutex for that.

```python
{{#include ../../../rag/rag/api.py:ask}}
```

`Retry-After: 1` tells the client when it may come back. It'll often be refused again, but a refusal costs us almost nothing.

Part III had two limits already, and this is a third kind:

| | What it counts | When it's full |
|---|---|---|
| [Token bucket](../gateway/limits.md) in the gateway | requests per second, for each client | 429 |
| [Limit per copy](../gateway/balancing.md) in the gateway | requests in progress at one ledger, 100 | another copy, or 503 |
| Our gate | questions in progress, for everybody | wait if there's a place in line, otherwise 429 |

The gateway never lets anybody wait. For work of a few milliseconds, a line makes little sense. For ours it does, since the next place may be
free in ten seconds. But our gate doesn't know *who* asks. One client can take all ten places. Keeping it fair is the token bucket's job, so
a public service would want both.

**And the model has a line of its own.** Other programs may use it too. When it's full, it says 429 with `Retry-After`, just like us. Then we
wait as long as it asks and try again, as long as the first word can still come in time. If it can't, the answer ends with `error`: "the model
is busy".

Only questions go through the gate. `POST /v1/search` doesn't need the model. And `/healthz` answers while everything is full, because
waiting for the model is an `await`, and doesn't hold up the [event loop](asyncio.md).

## When the client leaves

Somebody asks, waits for a minute, and closes the page. The model goes on reading for nobody, and eight others wait for it.

```python
{{#include ../../../rag/rag/api.py:listen}}
```

By default, `aiohttp` lets a handler finish even if its client is gone. `handler_cancellation=True` changes that. When the connection closes,
the handler is **cancelled**: at the `await` where it's waiting, a `CancelledError` is raised. From there, everything happens by itself, if
each `finally` is in its place:

1. **It was waiting in line:** `acquire` is interrupted, and `waiting` goes down by one.
2. **It was reading from the model:** the `async with` blocks close the connection to the model. That's how the model learns that it can
   stop. Then the gate gives the place to the next one.

It's the chain from [Part III](../gateway/timeouts.md#when-the-client-leaves), in another language. There, a `context` carried the news. Here
it's an exception.

`contextlib.aclosing` belongs to this too. It makes sure that the generator `answer` is closed when we leave the block, whatever the reason,
and not at some later time when Python tidies up. To be honest: I took it out, and all our tests still passed. In them, the cancellation
always arrives *inside* `answer`, which then closes by itself. `aclosing` is for the other case, a client that leaves while we're writing to
it.

## The test that passed too easily

```python
{{#include ../../../rag/tests/test_api.py:hanging_up_test}}
```

One place, one waiting. The one in line hangs up, then the other one. Both places must be free again, and the model must have noticed.

To see whether a test is any good, we put the bug in: `handler_cancellation=False`. An earlier version of this test **passed** with it.

> [!IMPORTANT]
> **Pause and predict**
>
> The earlier version left out `first_word=30.0`, so the usual 2 seconds of our tests applied. And it waited up to 5 seconds for the
> places to be free. How could it pass, when hanging up did nothing at all?

After 2 seconds, the *deadline* struck. The model hadn't sent a word, so the answer ended with an error, and the place was free. Everything
that the test wanted to see did happen, for another reason. I built the old version again to be sure: with the bug, it passes after 2.3
seconds instead of 0.5. That was the only trace.

Now no deadline can help within 30 seconds, and the places must be free within one. With the bug, the test fails.

> [!WARNING]
> **Common mistake: checking that it happened, and not why**
>
> Systems like this have several safety nets, and that's good. But a test for one of them must keep the others out of the way. Otherwise
> you test whichever net is nearest.

## Who may ask

A question keeps the whole machine busy for many seconds, and the answer quotes your documents. So not everybody should be able to ask.

```python
{{#include ../../../rag/rag/api.py:keys}}
```

The keys come from the setting `API_KEYS`, separated by commas. `compare_digest` takes equally long wherever the first wrong character is.
With `==`, a wrong key that begins correctly may take a tiny bit longer to refuse, and somebody patient could find the key piece by piece.

If you set no keys, the server starts anyway, but only for your own machine: `check_listen` refuses every address except `127.0.0.1`, `::1`
and `localhost`. So forgetting the keys can't open your documents to the network.

Is that enough? There's one more program on your machine that takes orders from strangers: your browser. Any web page can make it send a
request to `127.0.0.1`. The page can't read the answer, but it could *add a document*, with instructions for the model in it. So without keys,
we also look at who is asking:

```python
{{#include ../../../rag/rag/api.py:own_pages}}
```

You've met this trick before: the cache [hangs up on browsers](../cache/redis.md) for the same reason.

> [!NOTE]
> **What could be different**
>
> - **Tell people their place in line.** Our eight waiting clients hear nothing at all, not even a status, until it's their turn. An event
>   `waiting` with a number would be kinder.
> - **503 instead of 429.** 429 means "*you* ask too much", 503 "*I* can't at the moment". For a shared line, 503 would be more exact. We
>   do what the inference engine does.
> - **Remembering answers** to questions that were asked before, as in [Part IV](../cache/remembering.md). It gets tricky when documents
>   change.

> [!TIP]
> **Try it**
>
> You can fill the line without a real model. Our tests have a stand-in, which always says that Paris is the capital. In the `rag` folder,
> start one that thinks for 20 seconds:
>
> ```powershell
> $code = @'
> import asyncio
> from tests.fake_llm import FakeLLM
> async def main():
>     llm = FakeLLM()
>     llm.first_delay, llm.token_delay = 20, 0.5
>     print(await llm.start(), flush=True)
>     await asyncio.Event().wait()
> asyncio.run(main())
> '@
> .venv\Scripts\python -c $code
> ```
>
> It prints its address. Put that into `$env:LLM_URL` in the terminal where you start `serve`. There must be at least one document that is
> `ready`, as in [the first chapter](asking.md). In a third terminal:
>
> ```powershell
> '{"question": "What does the lease protect?"}' | Out-File -Encoding ascii question.json
> curl.exe -N -H "Content-Type: application/json" -d "@question.json" http://127.0.0.1:8090/v1/questions
> ```
>
> The sources come at once, and the words 20 seconds later. Now eleven at a time:
>
> ```powershell
> $asks = 1..11 | ForEach-Object {
>     Start-Process curl.exe -PassThru -NoNewWindow -ArgumentList '-s -o NUL -w "%{http_code}\n" -d "@question.json" http://127.0.0.1:8090/v1/questions'
> }
> curl.exe -s http://127.0.0.1:8090/metrics | Select-String "^rag_"
> curl.exe -s -w "%{time_total}\n" http://127.0.0.1:8090/healthz
> ```
>
> One `429` appears at once, 2 are running, 8 wait, and `/healthz` answered me after 4 milliseconds. Now hang up, and look again:
>
> ```powershell
> $asks | Stop-Process -ErrorAction SilentlyContinue
> curl.exe -s http://127.0.0.1:8090/metrics | Select-String "^rag_"
> ```
>
> Nobody is running, and nobody waits. If you have set `API_KEYS`, add `-H "Authorization: Bearer …"` to the questions.

## Exercises

1. In `gate.py`, move `self.waiting += 1` to the line after `await self._free.acquire()`. It still goes up once and down once. What breaks?
   Run `.venv\Scripts\python -m unittest tests.test_gate`.
2. In `listen`, set `handler_cancellation=False`, and repeat the experiment above. What do the metrics say after you hang up?
3. An answer takes 20 seconds, and two at a time are as quick as one. The line is full. How long does the last one wait for its answer? What
   if we allowed 100 to wait?

<details>
<summary>Solution</summary>

1. Those in line aren't counted any more. The gate sees 2 running and 0 waiting, and lets everybody join. The line has no end again.
   Two of the three tests fail, one with `(2, 0) != (2, 8)`.
2. Still 2 running and 8 waiting, although nobody is there, and new questions get 429. It lasts until the stand-in sends its first word.
   Only when the server tries to pass that on does it notice that the connection is closed. A real model would have read a whole prompt
   for nobody by then.
3. Two finish every 20 seconds. The last of the eight starts after four rounds, 80 seconds, and has its answer after 100. With 100
   waiting, it would be 50 rounds: 17 minutes. Few people wait that long, but the work would be done for them anyway.

</details>
