# RAG Platform (project 6) Implementation Plan

**Goal:** A Python service that reads in documents through the job queue, finds passages by words, by meaning and both, answers questions
with cited sources from the inference engine, refuses honestly when overloaded, and measures its retrieval with a test set about this book.

**Spec:** `docs/superpowers/specs/2026-12-22-rag-platform-design.md`. It has the numbers and rules; this plan has files, interfaces and tests.

**Global constraints:** Python 3.13. Dependencies only those in the spec (`aiohttp`, `psycopg[binary]`, `psycopg_pool`, `numpy`,
`onnxruntime`, `tokenizers`); tests with `unittest`. On Windows, every `asyncio.run` uses `loop_factory=asyncio.SelectorEventLoop`. Book,
commit and measuring rules as before. The test questions are committed before any search is run on them. Nothing is pushed without
Arul's OK.

## Review focus

1. A worker killed between saving passages and saving their numbers, or between finishing and telling the queue: no passage twice, none
   missing, no numbers computed twice.
2. A document deleted while its job runs.
3. A client that hangs up while waiting in line, or while the answer streams: its place is freed, and the model request is cancelled.
4. A question or document full of Postgres full-text syntax (`!`, `:`, `&`, quotes): no error, no injection.
5. The engine answering `429`, slowly, garbled, or not at all.

## Files in `rag/`

| File | Responsibility |
|---|---|
| `pyproject.toml`, `dev-db.sql`, `README` part in the root README | As in the other projects |
| `rag/__main__.py` | Commands: `serve`, `work`, `migrate`, `eval`, `ask`, `model download` |
| `rag/config.py` | Settings from the environment |
| `rag/db.py`, `rag/migrations/*.sql` | Pool, numbered migrations under a lock |
| `rag/expand.py` | The book's Markdown with `{{#include}}` replaced |
| `rag/chunk.py` | Text to passages |
| `rag/embed.py` | The embedding model, its download with checksum, and a deterministic stand-in for tests |
| `rag/queue.py` | The job queue's HTTP API: add, lease, renew, complete, fail |
| `rag/ingest.py` | The worker, and the check that re-adds lost jobs |
| `rag/search.py` | Words, meaning, both |
| `rag/answer.py` | Prompt, streaming from the engine, retries on `429`, deadlines |
| `rag/gate.py` | 2 running, 8 waiting, the rest refused |
| `rag/api.py` | The HTTP API |
| `rag/evals.py`, `evals/questions.json` | The test set and its measurements |

## Interfaces

```python
# db: tables documents(id uuid, title, text, state 'waiting'|'ready'|'failed', attempt int, error, created_at)
#     passages(id bigint, document_id, position int, heading text, text, words tsvector, embedding real[] null,
#              unique (document_id, position))
async def connect(url: str) -> AsyncConnectionPool

# chunk
@dataclass class Passage: position: int; heading: str; text: str
def split(markdown: str, max_words: int = 300, overlap_words: int = 40) -> list[Passage]

# expand
def expand(chapter_path: Path, repo_root: Path) -> str

# embed
class Embedder(Protocol):
    dims: int
    def embed(self, texts: list[str]) -> np.ndarray          # (len(texts), dims), rows of length 1
class OnnxEmbedder: ...                                      # all-MiniLM-L6-v2, mean pooling
class FakeEmbedder: ...                                      # deterministic from the words, for tests

# search
@dataclass class Hit: passage_id: int; document_id: str; title: str; heading: str; text: str; score: float
async def by_words(pool, question: str, k: int) -> list[Hit]
async def by_meaning(pool, index: "VectorIndex", embedder, question: str, k: int) -> list[Hit]
def fuse(lists: list[list[Hit]], k: int, c: int = 60) -> list[Hit]
class VectorIndex: async def refresh(self, pool) -> None; def nearest(self, vector, k) -> list[tuple[int, float]]

# queue
class QueueClient:
    async def add(self, name: str, payload: dict, unique_key: str) -> dict      # the job, new or the one already there
    async def lease(self, names: list[str], wait_seconds: int) -> list[dict]
    async def renew(self, token: str) -> None
    async def complete(self, token: str) -> None
    async def fail(self, token: str, error: str, for_good: bool = False) -> None

# gate
class Gate:  # async with gate.place(): ...   raises Busy at once when running + waiting is full

# answer
async def answer(llm_url: str, question: str, hits: list[Hit], first_word: float, total: float) -> AsyncIterator[str]
```

## Work packages

1. **Reading in:** `db.py`, migrations, `chunk.py`, `expand.py`, `queue.py`, `ingest.py`, `config.py`, `__main__.py` (`migrate`, `work`),
   `dev-db.sql`, `pyproject.toml`, with the crash test and the lost-job test against the real queue.
2. **Finding:** `embed.py` (download with checksum, ONNX, the stand-in), `search.py`, `evals.py` (retrieval measures, per kind of
   question).
3. **Answering:** `gate.py`, `answer.py`, `api.py` with a stand-in engine; backpressure, cancelling, timeouts, untrusted passages.
4. **The test set:** `evals/questions.json`, about 60 questions with quotes, written from the book alone by somebody who hasn't seen the
   search code or any results. Committed before package 2 runs it.
5. **Together:** the real model downloaded, the book read in, retrieval measured for all three modes (three rounds where timing matters),
   answers measured with gemma-3-4b-it, the first-word limit set from a measurement.
6. **Chapters, README, CI, clean clone, independent review.** Then ask Arul about pushing.

Packages 1 to 4 can be built at the same time. 5 needs all four.
