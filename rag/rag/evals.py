"""The test set: how often each way of searching finds the passage that answers a question, and how high it ranks it."""

import json
import time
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


# ANCHOR: contains
def collapse(text: str) -> str:
    return re.sub(r"\s+", " ", text).strip()


def contains(hit: Hit, quote: str) -> bool:
    """Spaces and line breaks aside: how a passage is cut or wrapped mustn't decide whether it answers."""
    quote = collapse(quote)
    return quote in collapse(hit.heading + " " + hit.text) or quote in collapse(hit.text)
# ANCHOR_END: contains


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
    lines = [f"{'mode':10} {'kind':13} {'n':>3} {f'recall@{k}':>9} {'MRR':>6}"]
    for mode, numbers in results["modes"].items():
        for kind in (*KINDS, "all"):
            n = numbers[kind]
            lines.append(f"{mode:10} {kind:13} {n['questions']:3} {n['recall']:9.2f} {n['mrr']:6.2f}")
        scores = [s for s in numbers[UNANSWERABLE]["best"].values() if s is not None]
        found = f"best score: mean {sum(scores) / len(scores):.4f}, max {max(scores):.4f}" if scores else "nothing found"
        lines.append(f"{mode:10} {UNANSWERABLE:13} {numbers[UNANSWERABLE]['questions']:3}  {found}")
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


# ANCHOR: answers
# ANCHOR: judge_answer
def refuses(text: str) -> bool:
    """Did the model say that the passages don't contain the answer? Only at the start: small models like to answer and then add it."""
    return plain(text).startswith(("i don't know", "i do not know"))


def takes_back(text: str) -> bool:
    """An answer, and "I don't know" after it: the reader can't tell which to believe."""
    return "i don't know" in plain(text) and not refuses(text)


def plain(text: str) -> str:
    return text.strip().replace("\u2019", "'").lower()


def says_something(text: str) -> bool:
    """False for an answer that is only citations. All of those can be valid, and the reader still learns nothing."""
    return re.search(r"[^\W\d_]", re.sub(r"\[[^\]]*\]|\b(and|passages?)\b", "", text)) is not None
# ANCHOR_END: judge_answer


async def measure_answers(
    pool: AsyncConnectionPool, embedder: Embedder, questions: dict, llm_url: str, k: int = 5, limit: float = 600.0,
    progress: Path | None = None,
) -> dict:
    """Asks the real model every question, one after the other, with the passages that "both" finds.

    It records what can be checked by a program: how long the first word and the whole answer took, whether every citation points to a
    passage the model was given, and whether it says "I don't know". Whether an answer is *right* needs a person: the answers are saved
    for reading.
    """
    from rag.answer import AnswerError, answer, citations

    index = search.VectorIndex(embedder.dims)
    # On a laptop's processor this takes hours. Each answer is saved as soon as it's there, one JSON line each, and a run that starts
    # again skips what's saved: switching the computer off loses at most the answer in progress.
    records = []
    if progress is not None and progress.exists():
        records = [json.loads(line) for line in progress.read_text(encoding="utf-8").splitlines() if line.strip()]
    done = {r["id"] for r in records}
    for q in questions["questions"]:
        if q["id"] in done:
            continue
        hits = await search.search(pool, index, embedder, "both", q["question"], k)
        found = q["kind"] != UNANSWERABLE and any(contains(h, q["quote"]) for h in hits)
        start, first, text, error = time.monotonic(), None, "", None
        try:
            async for token in answer(llm_url, q["question"], hits, limit, limit):
                first = first if first is not None else time.monotonic() - start
                text += token
        except AnswerError as e:
            error = str(e)
        cited, wrong = citations(text, len(hits))
        records.append({"id": q["id"], "kind": q["kind"], "found": found, "first_word": first, "seconds": time.monotonic() - start,
                        "cited": cited, "wrong_citations": wrong, "refused": refuses(text), "error": error, "answer": text})
        if progress is not None:
            with progress.open("a", encoding="utf-8") as f:
                f.write(json.dumps(records[-1]) + "\n")
        print(f"{q['id']} {q['kind']:13} found={found!s:5} first={first or 0:6.1f}s total={records[-1]['seconds']:6.1f}s "
              f"cited={cited} wrong={wrong} refused={records[-1]['refused']}", flush=True)
    return {"book_commit": questions["book_commit"], "llm_url": llm_url, "answers": records}


def answer_table(results: dict) -> str:
    rows = results["answers"]
    done = [r for r in rows if r["error"] is None]
    firsts = sorted(r["first_word"] for r in done if r["first_word"] is not None)
    totals = sorted(r["seconds"] for r in done)

    def share(of: list, test) -> str:
        return f"{sum(1 for r in of if test(r))} of {len(of)}"

    answerable = [r for r in done if r["kind"] != UNANSWERABLE]
    unanswerable = [r for r in done if r["kind"] == UNANSWERABLE]
    lines = [
        f"answers: {len(done)} of {len(rows)} without an error",
        f"first word: median {firsts[len(firsts) // 2]:.1f} s, from {firsts[0]:.1f} to {firsts[-1]:.1f} s" if firsts else "first word: none",
        f"whole answer: median {totals[len(totals) // 2]:.1f} s, from {totals[0]:.1f} to {totals[-1]:.1f} s" if totals else "",
        f"nothing but citations: {share(done, lambda r: not says_something(r['answer']))}",
        f"answered, and then added I don't know: {share(done, lambda r: takes_back(r['answer']))}",
        f"citations outside the passages given: {share(done, lambda r: r['wrong_citations'])}",
        f"unanswerable, said I don't know: {share(unanswerable, lambda r: r['refused'])}",
        f"answerable, right passage among the five, said I don't know: {share([r for r in answerable if r['found']], lambda r: r['refused'])}",
        f"answerable, right passage missing, said I don't know: {share([r for r in answerable if not r['found']], lambda r: r['refused'])}",
        f"answerable, cited nothing at all: {share([r for r in answerable if not r['refused']], lambda r: not r['cited'])}",
    ]
    return "\n".join(lines)
# ANCHOR_END: answers
