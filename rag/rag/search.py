"""Finding passages: by their words, by their meaning, or both."""

import asyncio
import dataclasses
import re
from dataclasses import dataclass

import numpy as np
from psycopg_pool import AsyncConnectionPool

from rag.embed import Embedder

MODES = ("words", "meaning", "both", "every-word")  # every-word: Postgres's own rule, for comparison
CANDIDATES = 20  # how many each list gives to the fusion: a passage just below the top k of both lists can deserve a place


@dataclass
class Hit:
    passage_id: int
    document_id: str
    title: str
    heading: str
    text: str
    score: float


# ANCHOR: by_words
# ANCHOR: query
# A question splits into phrases in quotes, words to leave out (-word), and the other words.
MAX_TERMS = 32  # different words of a question that count. Each costs time for every passage that has it
SLOW = "set local statement_timeout = '5s'"  # a search that takes longer is given up, and its connection is free again
PARTS = re.compile(r'"[^"]*"|\S+')


def query(question: str, every: bool) -> tuple[str, list[str]]:
    """The tsquery for a question, as SQL with placeholders, and the values that go into them.

    Postgres's own websearch_to_tsquery wants *every* word. A question in everyday words rarely has all of them in one passage, so by
    default any word counts. ts_rank_cd ranks by how often the words appear; it doesn't know which of them are rare. Phrases and -words
    keep their meaning.
    """
    question = question.replace("\x00", " ")  # Postgres text can't hold a NUL
    if every:
        return "websearch_to_tsquery('english', %s)", [question]
    wanted, unwanted = [], []
    # Each part once, in the order of the question.
    for part in list(dict.fromkeys(PARTS.findall(question.lower())))[:MAX_TERMS]:
        (unwanted if part.startswith("-") and len(part) > 1 else wanted).append(part.lstrip("-") if part.startswith("-") else part)
    if not wanted:
        return "''::tsquery", []
    # Each part is still read by websearch_to_tsquery, as a value, never as SQL: it knows stop words, stems and phrases.
    sql = "(" + " || ".join(["websearch_to_tsquery('english', %s)"] * len(wanted)) + ")"
    sql += "".join(" && !!websearch_to_tsquery('english', %s)" for _ in unwanted)
    return sql, wanted + unwanted
# ANCHOR_END: query


# ANCHOR: words_sql
async def by_words(pool: AsyncConnectionPool, question: str, k: int, every: bool = False) -> list[Hit]:
    q, values = query(question, every)
    async with pool.connection() as conn:
        await conn.execute(SLOW)
        rows = await (await conn.execute(
            f"""
            select p.id, p.document_id::text, d.title, p.heading, p.text, ts_rank_cd(p.words, t.q) as score
            from passages p
            join documents d on d.id = p.document_id
            cross join (select {q} as q) t
            where d.state = 'ready' and p.words @@ t.q
            order by score desc, p.id
            limit %s
            """,
            (*values, k),
        )).fetchall()
    return [Hit(*row) for row in rows]
# ANCHOR_END: words_sql
# ANCHOR_END: by_words


class VectorIndex:
    """The numbers of every passage of every ready document, in one matrix, in memory.

    shortcut: compares the question with every passage, fine up to some hundred thousand; beyond that, an index such as HNSW.
    """

    def __init__(self, dims: int):
        self.version: str | None = None
        self.lock = asyncio.Lock()
        self.documents: list = []  # for each row, whose passage it is
        self.ids = np.zeros(0, np.int64)
        self.vectors = np.zeros((0, dims), np.float32)

    # ANCHOR: refresh
    async def refresh(self, pool: AsyncConnectionPool) -> None:
        """Brings the index up to date when the set of ready documents has changed. A ready document's passages never change."""
        async with pool.connection() as conn:
            if await self.ready_version(conn) == self.version:
                return
        async with self.lock, pool.connection() as conn:  # many questions at once: one loads, the others wait for it
            # The version is read first: a document that becomes ready meanwhile is loaded now or next time. Never missed.
            version = await self.ready_version(conn)
            if version == self.version:
                return
            ready = {r[0] for r in await (await conn.execute("select id from documents where state = 'ready'")).fetchall()}
            new = await self.load(conn, list(ready - set(self.documents)))
        keep = np.array([d in ready for d in self.documents], bool)
        documents = [d for d in self.documents if d in ready] + new[0]
        ids, vectors = np.concatenate([self.ids[keep], new[1]]), np.concatenate([self.vectors[keep], new[2]])
        # All at once, with no await between: a question never sees ids from one load and numbers from another.
        self.version, self.documents, self.ids, self.vectors = version, documents, ids, vectors
    # ANCHOR_END: refresh

    async def ready_version(self, conn) -> str:
        return (await (await conn.execute(
            "select md5(coalesce(string_agg(id::text, ',' order by id), '')) from documents where state = 'ready'"
        )).fetchone())[0]

    # ANCHOR: load
    async def load(self, conn, documents: list) -> tuple[list, np.ndarray, np.ndarray]:
        """The passages of these documents: whose they are, their ids and their numbers."""
        # array_send gives an array the way Postgres sends it: a header of 20 bytes, then for each number its length and its 4 bytes.
        # numpy reads all of them in one go. Turning millions of numbers into Python objects first is what takes the time.
        rows = await (await conn.execute(
            "select document_id, id, array_send(embedding) from passages where document_id = any(%s) order by id", (documents,), binary=True
        )).fetchall()
        dims = self.vectors.shape[1]
        numbers = np.frombuffer(b"".join(r[2][20:] for r in rows), [("length", ">i4"), ("number", ">f4")])["number"]
        return [r[0] for r in rows], np.array([r[1] for r in rows], np.int64), numbers.astype(np.float32).reshape(len(rows), dims)
    # ANCHOR_END: load

    # ANCHOR: nearest
    def nearest(self, vector: np.ndarray, k: int) -> list[tuple[int, float]]:
        # Rows of length 1: the dot product is the cosine. One matrix product compares the question with every passage.
        scores = self.vectors @ vector
        # Highest first; stable, so equal scores keep the order of the ids.
        best = np.argsort(-scores, kind="stable")[:k]
        return [(int(self.ids[i]), float(scores[i])) for i in best]
    # ANCHOR_END: nearest


async def by_meaning(pool: AsyncConnectionPool, index: VectorIndex, embedder: Embedder, question: str, k: int) -> list[Hit]:
    await index.refresh(pool)
    # The model takes some milliseconds of processor time: off the event loop, so that other requests go on meanwhile.
    vector = (await asyncio.to_thread(embedder.embed, [question]))[0]
    nearest = dict(index.nearest(vector, k))
    async with pool.connection() as conn:
        # A passage deleted since the index was loaded is simply not found here.
        rows = await (await conn.execute(
            """
            select p.id, p.document_id::text, d.title, p.heading, p.text from passages p join documents d on d.id = p.document_id
            where p.id = any(%s)
            """,
            (list(nearest),),
        )).fetchall()
    hits = [Hit(*row, score=nearest[row[0]]) for row in rows]
    return sorted(hits, key=lambda h: (-h.score, h.passage_id))


# ANCHOR: fuse
def fuse(lists: list[list[Hit]], k: int, c: int = 60) -> list[Hit]:
    """Reciprocal rank fusion: a passage scores 1/(c + rank) in each list it's in, and the sums decide.

    Ranks, not scores: a words score and a cosine aren't on one scale, and adding them would let one list decide alone.
    """
    scores: dict[int, float] = {}
    hits: dict[int, Hit] = {}
    for hit_list in lists:
        for rank, hit in enumerate(hit_list, start=1):
            scores[hit.passage_id] = scores.get(hit.passage_id, 0.0) + 1 / (c + rank)
            hits.setdefault(hit.passage_id, hit)
    # Equal sums are common (first in one list each): the lower id wins, so the same question always gives the same order.
    best = sorted(scores, key=lambda pid: (-scores[pid], pid))[:k]
    return [dataclasses.replace(hits[pid], score=scores[pid]) for pid in best]
# ANCHOR_END: fuse


async def search(
    pool: AsyncConnectionPool, index: VectorIndex, embedder: Embedder, mode: str, question: str, k: int
) -> list[Hit]:
    if mode == "words":
        return await by_words(pool, question, k)
    if mode == "every-word":
        return await by_words(pool, question, k, every=True)
    if mode == "meaning":
        return await by_meaning(pool, index, embedder, question, k)
    # ANCHOR: both
    if mode == "both":
        n = max(k, CANDIDATES)
        lists = await asyncio.gather(by_words(pool, question, n), by_meaning(pool, index, embedder, question, n))
        return fuse(list(lists), k)
    # ANCHOR_END: both
    raise ValueError(f"mode must be one of {', '.join(MODES)}, not {mode!r}")
