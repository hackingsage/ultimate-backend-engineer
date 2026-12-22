# Project 6, the RAG platform: design

Status: approved by Arul on 2026-12-22, with gemma-3-4b-it for the measured answers and the embedding model download.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

A service that reads documents and answers questions about them, citing the passages it used. RAG means retrieval-augmented generation:
find the passages that best answer a question, and give them to a language model, which writes the answer.

It's the first Python project. It teaches asynchronous APIs, backpressure, reading in documents in a way that can resume after a crash,
and the question that decides whether a RAG system is any good: **did it find the right passages, and how do you know?**

**Decided by Arul:** Python, and finding passages both by words and by meaning, combined and measured against each other. The rest is
Claude's proposal.

### Goals

- **Measured retrieval.** A set of questions with known right passages says how often each way of searching finds them. The book's
  claims about words, meaning and both come from it.
- **Reading in can resume.** A worker killed in the middle of a document leaves nothing half-done that stays so, and the next one doesn't
  redo finished work.
- **Answers cite their sources**, and only passages they were given. A question the documents don't answer gets "I don't know".
- **Overload is honest.** When too many questions wait, new ones are refused at once, instead of waiting in an ever-longer line.

### Non-goals

- PDFs, Word files and pictures. Text and Markdown only. (HTML was planned. It's accepted as text, with its tags.)
- Training or fine-tuning models.
- A vector database. Our documents are small; the book says when you'd need one.
- Conversations with memory. One question, one answer.
- Users and permissions per document. Everybody with a key sees every document.

### What would make it a failure

- Numbers about retrieval that weren't measured, or a test set that was written to fit the results.
- An answer that cites a passage it wasn't given, or states things as facts from the documents that aren't in them, without the test set
  noticing.
- A document that stays half indexed forever after a crash, or whose passages appear twice.
- A slow model that makes the whole service stop answering anything, even `/healthz`.

## Approaches

How does it find the right passages?

| | Trade-off | |
|---|---|---|
| A. By words: Postgres full-text search | Nothing to install, fast. Misses other wording | Built, and measured alone |
| B. By meaning: an embedding model in Python | Finds paraphrases. A model download, CPU time per passage | Built, and measured alone |
| C. Both, combined, and measured | The most work, and the most to learn | **Picked by Arul** |

## The pieces

`rag/`, a Python package with its own `pyproject.toml`. One program, `python -m rag`, with commands:

- `serve`: the HTTP API.
- `work`: a worker that takes jobs from the job queue and reads in documents.
- `migrate`, `eval`, and `ask` (a question from the command line).

**Dependencies** *(Claude's call)*, all common and installable with `pip` on Windows and Linux:

- `aiohttp`: the HTTP server, and the client for the queue and the inference engine. One library for both, built on `asyncio`.
- `psycopg` 3 with `psycopg_pool`: Postgres, asynchronously.
- `numpy`, `onnxruntime` and `tokenizers`: the embedding model.

Tests use only `unittest` from the standard library.

**The embedding model:** `all-MiniLM-L6-v2` from Hugging Face, as ONNX (`model.onnx`, about 90 MB, and `tokenizer.json`), 384 numbers
per passage. It's downloaded once, by a command the reader runs, with a checksum that's checked. Arul confirms the download first.

**The language model:** the inference engine's OpenAI-style `POST /v1/chat/completions`, streamed, at an address in the configuration
(`http://127.0.0.1:8080` by default). Any other OpenAI-style server works too.

**Postgres:** a database of its own, `rag_dev` and `rag_test`, made by a `dev-db.sql` that the reader runs once, as for the ledger and the
queue.

## Reading in documents

1. `POST /v1/documents` with a title and the text (up to 1 MiB). The answer comes at once: the document's id, and the state `waiting`.
2. The document is saved, and a job `rag.ingest` is added to the queue, with `unique_key` = the document's id and its attempt number
   (`<id>:1`), and a payload of exactly those two. **The dual write again:** saving and adding are two systems. If the job is lost, a
   check every minute adds it again for documents that have waited too long, with the *same* key and payload: the queue then answers
   with the job it already has, or adds it if it never arrived.
   The queue keeps a key for 7 days after a job finished and 30 after it died, and refuses the same key with a different payload. So
   the check also looks at what comes back: a job that is `dead` makes the document `failed`, with the job's last error. A `failed`
   document is read in again only when somebody asks (`POST /v1/documents/{id}/retry`), which raises the attempt number, and so the key.
3. The worker splits the text into passages. Paragraphs are kept together, code blocks are never cut, and each passage carries the
   headings above it. Roughly 200 to 400 words each, with a little overlap.
4. Each passage is saved with its position in the document, and its numbers from the embedding model, in batches. A passage that already
   has its numbers is skipped. So a job that runs twice, or after a crash, finishes the work without doing any of it twice.
5. When every passage has its numbers, the document's state becomes `ready`. Only then do its passages appear in answers.

States: `waiting`, `ready`, `failed`.

The worker renews its lease while it works, as project 2 requires, and gives up the job if it can't.

**A document that changes** is a new document. Deleting one removes its passages at once.

## Finding passages

- **By words:** a `tsvector` column with a GIN index, searched with `websearch_to_tsquery` and ranked with `ts_rank_cd`.
- **By meaning:** the question gets its numbers from the same model, and is compared with every passage by cosine similarity, in `numpy`.
  The numbers of all ready passages are held in memory and refreshed when documents change.
  *shortcut: comparing with every passage is fine up to some hundred thousand; beyond that, an index such as HNSW.*
- **Both:** the two lists are combined by reciprocal rank fusion: each passage scores `1/(60 + rank)` in each list, and the sums decide.
  No weights to tune.

Each of the three can be chosen per question (`mode`), so that the test set can compare them.

## Answering

`POST /v1/questions` with the question, `mode` and `k` (5 by default). The answer streams as Server-Sent Events:

1. `sources`: the passages found, numbered, with document, heading and text.
2. `token`, again and again: the answer as the model writes it.
3. `done`, or `error`.

The prompt numbers the passages, asks the model to cite them as `[1]`, `[2]`, and to say "I don't know" when they don't contain the
answer. **Passages are untrusted text:** a document can contain instructions to the model. The prompt marks them as quotes, and the book
explains why that helps and doesn't solve it.

**Backpressure** *(Claude's call)*: at most 2 answers are written at once, and at most 8 wait.
The inference engine has a line of its own, and answers `429` with `Retry-After` when it's full. We wait as it asks and try again, as long
as the first-word limit allows; after that the answer ends with `error`. The ninth gets `429` with `Retry-After` at
once. A client that hangs up cancels its request to the model. Searching alone (`POST /v1/search`) doesn't wait for the model, and isn't
limited by it.

**Timeouts:** the model must send its first word within a limit, and finish within 2 minutes after that limit; otherwise the answer ends with `error`.
The first-word limit is measured, not guessed: five passages make a prompt of a few thousand tokens, and a laptop's processor needs a while
to read them. The first measurement sets the default, and if needed, a smaller `k`, shorter passages (at most 300 words) or a cap on the
answer's length (400 tokens). The book shows the numbers.

**Access:** API keys from the configuration, sent as `Authorization: Bearer`. Without keys, it listens on this machine only.

## Measuring: the test set

**The documents** are this book: the Markdown of Parts I to V, with every `{{#include file:anchor}}` replaced by the code it includes,
as the reader sees it. A small expander in `rag/` does that, the same way mdBook does. The test set names the commit it was written
against, and the eval reads the book at that commit, so a later run measures the same documents. The RAG chapters themselves are left
out: they don't exist yet when the questions are written.

**The questions:** about 60, each with the chapter and a short quote from it that answers it. A passage counts as found if it contains
the quote (spaces and line breaks aside). So changing how passages are cut needs no new labels. Written *before* any search is run, and committed in that
state; later changes are separate commits, so the history shows whether questions were bent to fit. They mix:

- questions with the book's own words,
- questions with other words for the same thing,
- names and exact terms (`postTransfer`, `SKIP LOCKED`, `410`),
- questions the book doesn't answer.

**Retrieval** is measured without the model: for each mode, how often the right passage is among the first 5 (recall@5), and how high it
is on average (mean reciprocal rank). Per kind of question, so that the book can show where words win and where meaning wins.

**Answers** are measured with the real model, on this laptop, more slowly: does each answer cite only passages it was given, and does it
say "I don't know" where it should? Whether an answer is *right* is judged by reading a sample, and the book says so; a small model as a
judge would not be trustworthy.

## Tests

- A stand-in for the inference engine (fast, scripted, can be slow or break), and a stand-in for the embedding model (deterministic
  numbers), so the tests need neither the download nor the engine. One test uses the real model if it has been downloaded, and the test
  run says clearly when it was skipped for that reason.
- **Reading in, with crashes:** a worker killed at random points while it reads in many documents. Afterwards every document is `ready`,
  no passage is missing or twice, and no numbers were computed twice for a passage that already had them.
- **The lost job:** a document whose job never reached the queue is read in anyway, by the check.
- **Backpressure:** 20 questions at once against a slow model: 2 are written, 8 wait, 10 get `429` at once; `/healthz` answers
  meanwhile; a client that hangs up frees its place.
- Searching: each mode against a small hand-made set where the right answer is known.
- Against the real job queue (built from `../queue`), as the gateway's tests use the real ledger.
- **Windows:** psycopg's asynchronous mode needs `asyncio`'s selector event loop on Windows, where it isn't the default. The programs and
  tests choose it explicitly, and start other programs with `subprocess` rather than `asyncio`'s, which that loop can't do on Windows.
  The chapter on `asyncio` says why.

## Chapters

1. Asking Your Documents: what RAG is, and what this one does
2. Python, Asynchronously: `asyncio`, and one slow call that mustn't stop the rest
3. Reading In: passages, and a job that can run twice
4. Finding by Words: full-text search in Postgres
5. Finding by Meaning: embeddings, cosine similarity, and what the numbers are
6. Both at Once: reciprocal rank fusion
7. How Do You Know? The test set, and measured results
8. Writing the Answer: prompts, citations, "I don't know", and untrusted passages
9. Too Many Questions: streaming, backpressure, cancelling
10. Breaking It: crashes while reading in, and a slow model

## Done when

- Everything above works, and all tests pass, on Windows and on Linux.
- The test set's results for all three modes are measured on this laptop, and in the book with their spread, including where the
  combination does worse than one of the two alone, if it does.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

- **A yes to download** `all-MiniLM-L6-v2` (`model.onnx`, about 90 MB, and `tokenizer.json`) from Hugging Face.
- To create the databases, running `dev-db.sql` once with the `postgres` password, as before.
- For the answers measured with the real model: the inference engine running with `gemma-3-4b-it` (Q4_K_M), the one in its `models/`
  that is made for following instructions and fits a laptop. Chosen by Arul.

## Left to the builder

File layout, table and column names, the exact passage sizes and overlap, the prompt's wording, metric names, and chapter wording.
