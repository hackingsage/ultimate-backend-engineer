# Asking Your Documents

> **Source:** `rag/rag/__main__.py`, `rag/rag/config.py`, `rag/dev-db.sql`, `book/data/rag-bench.txt` · **You'll learn:** what RAG is and
> why it exists, the path of a document and the path of a question, the one big choice of this project, and how to get your first passage
> back.

You've written a lot by now. The notes, the decisions, the chapters of a book. And one day somebody asks: "Why do we lock accounts in the
order of their ids again?" The answer is in there. Nobody remembers where.

A **language model** is a program that has read a huge amount of text and can continue a text one piece at a time. Ask it a question, and it
writes something that sounds like an answer. Can't it answer this one?

## A model that hasn't read your notes

There are two problems.

**It doesn't know your documents.** It learned from what it was trained on. Your notes weren't in there, and neither was anything you wrote
this morning.

**It doesn't tell you so.** A model's job is to write text that fits. If it has no answer, a text that *looks* like an answer still fits. It
will name a table that doesn't exist, in the same calm voice in which it tells you the truth.

> [!IMPORTANT]
> **Pause and predict**
>
> You could paste all your documents in front of every question. Why isn't that the end of the story?

A model can read only so much at once, and it needs time for every word. In our measurements, just five passages kept a small model on a
laptop's processor busy for 54.8 to 196.3 seconds before it wrote its first word. A whole book would be out of the question.

So we do what you'd do with a colleague who is clever but new: we find the right page first, and put it on their desk. That's
**RAG**, *retrieval-augmented generation*. Retrieval is finding. Generation is writing. "Augmented" means that the writer gets help from the
finder.

It helps, and it doesn't cure. We asked our own system how to add Elasticsearch to the ledger, which the documents don't say. With an earlier
version of the prompt, the model answered this (shortened):

> you could utilize the `entries` table, which stores the transfer details, and index the `memo` field within Elasticsearch … [3, 5]

It sounds right, and it even cites its sources. But `entries` has no `memo`. That column is in the table
[`transfers`](../api/schema.md). You'll see in [Writing the Answer](answering.md) what we did about answers like this, and what we couldn't
do.

## Two paths

The platform does two things, at different times. It reads documents in, slowly, ahead of time. And it answers questions, now.

```mermaid
flowchart TB
    subgraph D["the path of a document"]
        direction LR
        U["upload"] --> S["saved,<br/>state waiting"] --> J["a job in<br/>the queue"] --> W["worker: cut into<br/>passages, compute<br/>their numbers"] --> R["state ready"]
    end
    P[("Postgres:<br/>documents and<br/>passages")]
    subgraph Q["the path of a question"]
        direction LR
        A["question"] --> F["find the best<br/>five passages"] --> M["language model<br/>writes, and cites"] --> O["answer,<br/>word by word"]
    end
    D --> P --> Q
```

A **passage** is a piece of a document, at most about 300 words long, with the headings above it. We search passages rather than whole
documents, because the model needs the right paragraph, not the right book.

The two paths meet only in the database. A document that's still being read in slows no question down, except by using the same computer.
And the job queue in the first path is the one that you built in [Part II](../queue/first-job.md). It doesn't know what a document is, and
it doesn't have to.

## The one big choice

Everything depends on one step: *find the best five passages*. If the right one isn't among them, the best model in the world can't
save the answer. So how do we find them?

| | Finds | Misses |
|---|---|---|
| A. By words | passages that contain the words of the question | everything that's said in other words |
| B. By meaning | passages that say something similar, in any words | sometimes a passage with the very words that you typed; it also costs a model and computing time |
| C. Both, combined | what either of them finds | it can push a good passage of one list down |

"By meaning" sounds like magic. It's a second, much smaller model, which turns a text into 384 numbers. Texts that mean similar things get
similar numbers. Such a list of numbers is called an **embedding**, and [Finding by Meaning](meaning.md) takes it apart.

Arul chose **C**. But C contains A and B, and you can switch between them for every question. That's on purpose: it means we can *measure*
them against each other, instead of believing that two are better than one. We wrote 52 questions that Parts I to V of this book answer, and counted how often the
right passage was among the first five:

| words | meaning | both |
|---|---|---|
| 23 of 52 | 32 of 52 | 36 of 52 |

So both together did best here. Notice also what's left: in 16 of 52 cases, even the best way didn't have the right passage in its first
five. [How Do You Know?](measuring.md) shows where these numbers come from, and how far you can trust them.

## What it doesn't do

- **No PDFs, Word files or pictures.** Text and Markdown go in. Getting clean text out of a PDF is a project of its own.
- **No conversation, and no permissions per document.** One question, one answer, and whoever may ask, may ask about everything.
- **No editing.** A changed document is a new document: delete the old one, and upload the new one.
- **No model for writing.** You bring that one: any server that speaks the OpenAI style of HTTP, `POST /v1/chat/completions`, at the address
  in `LLM_URL`. We measured with `gemma-3-4b-it` on the inference engine from our other book. You need it only from
  [Writing the Answer](answering.md) on. Reading in and searching work without it.

## Setting up

This project is written in Python. You need version 3.13 or newer (`python --version` tells you, and `winget install Python.Python.3.13`
installs it), plus the Go and Postgres that you already have. In the `rag` folder:

```powershell
python -m venv .venv
.venv\Scripts\python -m pip install -e .
& "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
```

The first line makes a **virtual environment**: a folder with a Python of its own, so that the packages of this project don't get mixed up
with those of others. The second installs our package and what it needs. `-e` means that your changes to the code count at once. The third
asks for the `postgres` password, and creates a login and two databases, as in every part.

```powershell
$env:DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_dev"
.venv\Scripts\python -m rag model download
.venv\Scripts\python -m rag migrate
```

`model download` fetches the small embedding model from Hugging Face into `rag/models`, about 90 MB, and checks that every byte is
what we expect. It does so once: run it again, and it finds the files and stops. `migrate` creates the tables, and prints
`applied 0001_init.sql`.

Now three programs, each in a terminal of its own. First the queue, in the `queue` folder. (If you skipped Part II, its
[first chapter](../queue/first-job.md) creates its databases.)

```powershell
$env:DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_dev"
$env:PRODUCER_TOKEN = "dev-producer-token"
$env:WORKER_TOKEN = "dev-worker-token-1"
go run . migrate
go run . serve
```

Then the worker, in the `rag` folder:

```powershell
$env:DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_dev"
$env:QUEUE_PRODUCER_TOKEN = "dev-producer-token"
$env:QUEUE_WORKER_TOKEN = "dev-worker-token-1"
.venv\Scripts\python -m rag work
```

And the API, in the `rag` folder too. Set the same `DATABASE_URL` and `QUEUE_PRODUCER_TOKEN` there, and run:

```powershell
.venv\Scripts\python -m rag serve
```

It listens on `http://127.0.0.1:8090`. We gave it no API keys, so it refuses to listen anywhere but on your own machine.

> [!WARNING]
> **Common mistake: a variable in the wrong terminal**
>
> `$env:…` counts only in the terminal where you typed it. If a command says `set QUEUE_PRODUCER_TOKEN, QUEUE_WORKER_TOKEN` and stops,
> it's running in a terminal that has never heard of them. It checks before it starts, so that you hear about it now, and not at the first
> job.

## A first question

In a fourth terminal, give it something to read:

```powershell
$api = "http://127.0.0.1:8090/v1"
$json = "Content-Type: application/json"
curl.exe -s "$api/documents" -H $json -d '{\"title\": \"House rules\", \"text\": \"# Kitchen\n\nThe cat is fed at seven, before anybody has coffee.\n\n# Garden\n\nWater the tomatoes every evening, but never at noon.\"}'
```

(The backslashes before the quotes are for Windows PowerShell, as in [Part V](../broker/log.md).) The answer has an id, and
`"state": "waiting"`. A moment later the worker has done its job, and you can search:

```powershell
curl.exe -s "$api/search" -H $json -d '{\"question\": \"When does the pet get its breakfast?\", \"mode\": \"words\"}'
curl.exe -s "$api/search" -H $json -d '{\"question\": \"When does the pet get its breakfast?\", \"mode\": \"meaning\"}'
```

> [!IMPORTANT]
> **Pause and predict**
>
> The document says "The cat is fed at seven". Which of the two finds it?

By words, you get `{"hits": []}`. Pet, breakfast: neither is in the document. By meaning, you get both passages, the kitchen first, with a
score of 0.446 against 0.304 for the garden. Nobody told the program that a cat is a pet, or that being fed at seven is breakfast.

That's retrieval, the R in RAG. The language model comes later.

> [!NOTE]
> **What could be different**
>
> - **A bigger model that reads everything.** Some models can read hundreds of pages at once. For a handful of documents, that's simpler than
>   RAG. You pay for all the reading with every question, though, and you still can't fit a whole company's files.
> - **Training the model on your documents**, called fine-tuning. It's good for teaching a style. For facts it's awkward: a changed document
>   means training again, and the model can't tell you which page it got something from.
> - **A search engine, and no model.** Show the five passages, and let people read. It's cheap, and it never makes anything up. `/v1/search`
>   is exactly that.

## What's ahead

1. **Asking Your Documents**: this chapter.
2. [Python, Asynchronously](asyncio.md): one thread, many waits, and the call that stops them all.
3. [Reading In](reading-in.md): cutting documents into passages, with a job that can run twice.
4. [Finding by Words](words.md): full-text search in Postgres.
5. [Finding by Meaning](meaning.md): what the 384 numbers are, and how to compare them.
6. [Both at Once](both.md): making one list out of two.
7. [How Do You Know?](measuring.md): a test set, and what it says.
8. [Writing the Answer](answering.md): prompts, citations, and "I don't know".
9. [Too Many Questions](too-many.md): streaming, a short line, and clients that hang up.
10. [Breaking It](breaking.md): killing workers, and a model that's slow.

## Exercises

1. Ask your one document "What is the capital of France?", with the mode `meaning`. What do you get, and what does that say about scores?
2. Stop the worker with Ctrl+C, and upload another small document. Which state does it stay in? Does a search find it? Start the worker
   again.
3. Upload a real document, a chapter of this book, and ask about the pet once more, now with the default mode, `both`. (Windows PowerShell's
   `Get-Content` makes trouble with `ConvertTo-Json`, so we read the file with .NET.)

   ```powershell
   $text = [IO.File]::ReadAllText("$PWD\..\book\src\queue\leases.md")
   $body = @{ title = "Leases"; text = $text } | ConvertTo-Json
   Invoke-RestMethod "$api/documents" -Method Post -ContentType "application/json" -Body ([Text.Encoding]::UTF8.GetBytes($body))
   $question = @{ question = "When does the pet get its breakfast?" } | ConvertTo-Json
   (Invoke-RestMethod "$api/search" -Method Post -ContentType "application/json" -Body $question).hits | Format-Table title, heading
   ```

   Where is the cat? Compare with the modes `words` and `meaning`.

<details>
<summary><b>Solution hints</b></summary>

1. Both passages of the house rules. Search by meaning always returns the *nearest* passages, however far away they are. It has no
   notion of "nothing fits". Somebody else has to say "I don't know", and that's the language model's job.
2. It stays `waiting`, and a search doesn't find it: only passages of `ready` documents count. The job waits in the queue until the worker
   comes back and takes it. (If you stopped the worker in the middle of an earlier job, that one comes back when its lease runs out.)
3. The cat is gone! All five passages are from *Leases*. By meaning, the kitchen is still first by far, 0.446 against 0.197 for the best
   passage of *Leases*. But by words, five passages about workers win, only because they contain the word *get*. The
   combination prefers passages that are in *both* lists, and the cat is only in one. On our 52 questions, the combination did best. On this
   one, it's the worst choice. That's why you measure with many questions, and never with one. [Both at Once](both.md) looks at it closely.

</details>
