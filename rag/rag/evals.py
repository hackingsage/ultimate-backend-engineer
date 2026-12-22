"""The test set: how often each way of searching finds the passage that answers a question, and how high it ranks it."""

import json
import re
from pathlib import Path

from psycopg_pool import AsyncConnectionPool

from rag import chunk, search
from rag.embed import Embedder
from rag.search import Hit

KINDS = ("same-words", "other-words", "exact-term")  # questions the book answers
UNANSWERABLE = "unanswerable"


def load_questions(path: Path) -> dict:
    """Reads questions.json, and refuses one that's wrong rather than measuring something else."""
    data = json.loads(path.read_text(encoding="utf-8"))
    ids = set()
    for q in data["questions"]:
        if q["id"] in ids:
            raise ValueError(f"{q['id']}: twice")
        ids.add(q["id"])
        if q["kind"] not in (*KINDS, UNANSWERABLE):
            raise ValueError(f"{q['id']}: unknown kind {q['kind']!r}")
        if (q["kind"] == UNANSWERABLE) != (q["quote"] is None):
            raise ValueError(f"{q['id']}: a quote is needed exactly when the book answers the question")
    return data


def collapse(text: str) -> str:
    return re.sub(r"\s+", " ", text).strip()


def contains(hit: Hit, quote: str) -> bool:
    """Spaces and line breaks aside: how a passage is cut or wrapped mustn't decide whether it answers."""
    quote = collapse(quote)
    return quote in collapse(hit.heading + " " + hit.text) or quote in collapse(hit.text)


# ANCHOR: recall_and_mrr
def recall_and_mrr(ranks: list[int | None], k: int) -> tuple[float, float]:
    """ranks: for each question, where the first passage with its quote was (1 is first), or None if nowhere.

    Recall@k: how many of the questions had it among the first k. MRR: the mean of 1/rank, 0 when it wasn't found,
    so that second place counts half of first.
    """
    if not ranks:
        return 0.0, 0.0
    found = [r for r in ranks if r is not None and r <= k]
    return len(found) / len(ranks), sum(1 / r for r in found) / len(ranks)
# ANCHOR_END: recall_and_mrr


async def read_in(pool: AsyncConnectionPool, embedder: Embedder, documents: list[tuple[str, str]]) -> None:
    """Saves each (chapter, markdown) as a ready document, cut and embedded as the worker would, without the queue."""
    for title, markdown in documents:
        passages = chunk.split(markdown)
        vectors = embedder.embed([f"{p.heading}\n\n{p.text}" for p in passages])  # as ingest.py does
        async with pool.connection() as conn, conn.transaction():
            (doc_id,) = await (await conn.execute(
                "insert into documents (title, text, state) values (%s, %s, 'ready') returning id", (title, markdown)
            )).fetchone()
            async with conn.cursor() as cur:
                await cur.executemany(
                    "insert into passages (document_id, position, heading, text, embedding) values (%s, %s, %s, %s, %s)",
                    [(doc_id, p.position, p.heading, p.text, v.tolist()) for p, v in zip(passages, vectors)],
                )


async def measure(pool: AsyncConnectionPool, embedder: Embedder, questions: dict, k: int = 5) -> dict:
    index = search.VectorIndex(embedder.dims)
    results = {"book_commit": questions["book_commit"], "k": k, "modes": {}}
    for mode in search.MODES:
        ranks: dict[str, int | None] = {}
        best: dict[str, float | None] = {}
        for q in questions["questions"]:
            hits = await search.search(pool, index, embedder, mode, q["question"], k)
            if q["kind"] == UNANSWERABLE:
                # Kept to choose a line later: below it, "the book doesn't say".
                best[q["id"]] = hits[0].score if hits else None
            else:
                ranks[q["id"]] = next((i for i, h in enumerate(hits, start=1) if contains(h, q["quote"])), None)
        kinds = {q["id"]: q["kind"] for q in questions["questions"]}
        numbers = {}
        for kind in (*KINDS, "all"):
            of_kind = [r for qid, r in ranks.items() if kind in ("all", kinds[qid])]
            recall, mrr = recall_and_mrr(of_kind, k)
            numbers[kind] = {"questions": len(of_kind), "recall": recall, "mrr": mrr}
        numbers[UNANSWERABLE] = {"questions": len(best), "best": best}
        numbers["ranks"] = ranks
        results["modes"][mode] = numbers
    return results


def table(results: dict) -> str:
    k = results["k"]
    lines = [f"{'mode':8} {'kind':13} {'n':>3} {f'recall@{k}':>9} {'MRR':>6}"]
    for mode, numbers in results["modes"].items():
        for kind in (*KINDS, "all"):
            n = numbers[kind]
            lines.append(f"{mode:8} {kind:13} {n['questions']:3} {n['recall']:9.2f} {n['mrr']:6.2f}")
        scores = [s for s in numbers[UNANSWERABLE]["best"].values() if s is not None]
        found = f"best score: mean {sum(scores) / len(scores):.4f}, max {max(scores):.4f}" if scores else "nothing found"
        lines.append(f"{mode:8} {UNANSWERABLE:13} {numbers[UNANSWERABLE]['questions']:3}  {found}")
    return "\n".join(lines)


def write(results: dict, path: Path) -> None:
    path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")


async def run(
    pool: AsyncConnectionPool, embedder: Embedder, questions_path: Path, documents: list[tuple[str, str]],
    out: Path | None = None, k: int = 5,
) -> dict:
    """The whole eval, on an empty database: read the documents in, search for every question in every mode, print, save."""
    questions = load_questions(questions_path)
    await read_in(pool, embedder, documents)
    results = await measure(pool, embedder, questions, k)
    print(table(results))
    if out is not None:
        write(results, out)
    return results
