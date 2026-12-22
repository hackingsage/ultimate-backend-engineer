import asyncio
import unittest
from unittest import mock

import numpy as np

from rag import embed, search
from rag.search import Hit
from tests.helpers import SelectorLoopTestCase, migrated_pool


class Synonyms(embed.FakeEmbedder):
    """The stand-in, taught a few synonyms: what a real model learns from much text, and full-text search can't know."""

    same = {"car": "vehicle", "cars": "vehicle", "stop": "brake", "stops": "brake", "halt": "brake"}

    def embed(self, texts: list[str]) -> np.ndarray:
        return super().embed([" ".join(self.same.get(w, w) for w in t.lower().split()) for t in texts])


async def add_document(pool, embedder, title: str, passages: list[tuple[str, str]], state: str = "ready") -> str:
    """A document with its passages and their numbers, in the given state, as the worker would leave it."""
    vectors = embedder.embed([heading + " " + text for heading, text in passages])
    async with pool.connection() as conn:
        (doc_id,) = await (await conn.execute(
            "insert into documents (title, text, state) values (%s, %s, %s) returning id::text",
            (title, "\n\n".join(t for _, t in passages), state),
        )).fetchone()
        for position, ((heading, text), vector) in enumerate(zip(passages, vectors)):
            await conn.execute(
                "insert into passages (document_id, position, heading, text, embedding) values (%s, %s, %s, %s, %s)",
                (doc_id, position, heading, text, vector.tolist()),
            )
    return doc_id


async def set_state(pool, doc_id: str, state: str) -> None:
    async with pool.connection() as conn:
        await conn.execute("update documents set state = %s where id = %s", (state, doc_id))


async def delete(pool, doc_id: str) -> None:
    async with pool.connection() as conn:
        await conn.execute("delete from documents where id = %s", (doc_id,))


class TestSearch(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.pool = await migrated_pool(self, max_size=3)
        self.embedder = Synonyms()
        self.index = search.VectorIndex(self.embedder.dims)
        await add_document(self.pool, self.embedder, "ledger", [
            ("Transfers", "All money moves through postTransfer. It locks both accounts in the order of their ids."),
            ("Balances", "A balance is never updated anywhere else, so it always matches the sum of its entries."),
        ])
        await add_document(self.pool, self.embedder, "queue", [
            ("Leasing", "Workers take jobs with FOR UPDATE SKIP LOCKED, so that two workers never take the same job."),
            ("Retries", "A job that is locked out waits; we skip it and try again later."),
        ])
        await add_document(self.pool, self.embedder, "driving", [
            ("Safety", "To brake a vehicle safely, press the pedal gently and early."),
        ])

    async def find(self, mode: str, question: str, k: int = 5) -> list[Hit]:
        return await search.search(self.pool, self.index, self.embedder, mode, question, k)

    async def test_exact_names_by_words(self):
        for question, expected in [("postTransfer", "Transfers"), ('"SKIP LOCKED"', "Leasing")]:
            for mode in ("words", "both"):
                hits = await self.find(mode, question)
                self.assertEqual(hits[0].heading, expected, f"{mode}: {question}")
        # In quotes, the words must stand together: Retries has both words, but apart.
        self.assertEqual([h.heading for h in await self.find("words", '"SKIP LOCKED"')], ["Leasing"])

    async def test_other_words_by_meaning(self):
        question = "how do I stop a car"
        self.assertEqual(await self.find("words", question), [], "no word in common")
        self.assertEqual((await self.find("meaning", question))[0].heading, "Safety")
        self.assertEqual((await self.find("both", question))[0].heading, "Safety")

    async def test_any_word_counts(self):
        # A natural question: no passage has all of its words. "words" ranks those that have some; "every-word" finds nothing.
        question = "which function moves the money and locks rows"
        self.assertEqual((await self.find("words", question))[0].heading, "Transfers")
        self.assertEqual(await self.find("every-word", question), [])
        self.assertEqual((await self.find("every-word", "money moves postTransfer"))[0].heading, "Transfers")
        # Quotes still make a phrase, and a minus still excludes.
        self.assertEqual([h.heading for h in await self.find("words", '"SKIP LOCKED" -workers')], [])

    async def test_a_long_question_is_cut_down(self):
        # Each different word costs Postgres time for every passage that has it, and a question may have 2,000 characters.
        _, values = search.query("the money moves " * 100 + " ".join(f"w{i}" for i in range(500)), every=False)
        self.assertEqual(values[:3], ["the", "money", "moves"])
        self.assertEqual(len(values), search.MAX_TERMS)

    async def test_only_new_documents_are_loaded(self):
        await self.find("meaning", "money")
        asked = []

        class Spy:
            def connection(_):
                return self.pool.connection()

        load = search.VectorIndex.load

        async def spy(index, conn, documents):
            asked.append(len(documents))
            return await load(index, conn, documents)

        with mock.patch.object(search.VectorIndex, "load", spy):
            await add_document(self.pool, self.embedder, "zoo", [("Zebras", "zebra quagga okapi")])
            found = await asyncio.gather(*(self.find("meaning", "zebra quagga okapi") for _ in range(6)))
        self.assertEqual(asked, [1], "six questions at once: one load, of the one new document")
        self.assertEqual({hits[0].heading for hits in found}, {"Zebras"})

    async def test_hits_carry_their_document(self):
        hit = (await self.find("words", "postTransfer"))[0]
        self.assertEqual((hit.title, hit.text[:9]), ("ledger", "All money"))
        self.assertGreater(hit.score, 0)

    async def test_k(self):
        for mode in ("words", "meaning", "both"):
            self.assertEqual(len(await self.find(mode, "jobs", k=1)), 1, mode)
            self.assertEqual(len(await self.find(mode, "jobs", k=2)), 2, mode)

    async def test_full_text_syntax_is_only_text(self):
        for question in ["a & b | !c", "money:*", '"unclosed', "'); drop table passages; --", ":", "&&& ||| !!!", "(((",
                         "nul\x00byte", "", "the of and", "<-> <2> !(x)"]:
            for mode in ("words", "meaning", "both"):
                await self.find(mode, question)  # no error is the test
        self.assertEqual(len(await self.find("words", "postTransfer")), 1, "and the passages are still there")

    async def test_only_ready_documents(self):
        for state in ("waiting", "failed"):
            await add_document(self.pool, self.embedder, state, [("Secret", f"zebra quagga {state}")], state=state)
        for state in ("waiting", "failed"):
            for mode in ("words", "meaning", "both"):
                hits = await self.find(mode, f"zebra quagga {state}", k=10)
                self.assertNotIn("Secret", [h.heading for h in hits], f"{mode}, {state}")

    async def test_a_deleted_document_disappears(self):
        doc = await add_document(self.pool, self.embedder, "zoo", [("Zebras", "zebra quagga okapi")])
        for mode in ("words", "meaning", "both"):
            self.assertEqual((await self.find(mode, "zebra quagga okapi"))[0].heading, "Zebras", mode)
        await delete(self.pool, doc)
        for mode in ("words", "meaning", "both"):
            self.assertNotIn("Zebras", [h.heading for h in await self.find(mode, "zebra quagga okapi")], mode)

    async def test_a_document_that_becomes_ready_appears(self):
        doc = await add_document(self.pool, self.embedder, "zoo", [("Zebras", "zebra quagga okapi")], state="waiting")
        self.assertNotIn("Zebras", [h.heading for h in await self.find("meaning", "zebra quagga okapi")])
        await set_state(self.pool, doc, "ready")
        self.assertEqual((await self.find("meaning", "zebra quagga okapi"))[0].heading, "Zebras")

    async def test_the_index_sees_a_swap(self):
        # One ready document goes, another comes, with as many passages and none newer than the newest:
        # a count and the highest id stay the same, and still the index must reload.
        a = await add_document(self.pool, self.embedder, "a", [("A", "alpha aardvark")])
        b = await add_document(self.pool, self.embedder, "b", [("B", "beta bison")], state="waiting")
        await add_document(self.pool, self.embedder, "c", [("C", "gamma camel")])
        self.assertEqual((await self.find("meaning", "alpha aardvark"))[0].heading, "A")
        await delete(self.pool, a)
        await set_state(self.pool, b, "ready")
        self.assertEqual((await self.find("meaning", "beta bison"))[0].heading, "B")

    async def test_no_ready_passages(self):
        async with self.pool.connection() as conn:
            await conn.execute("delete from documents")
        for mode in ("words", "meaning", "both"):
            self.assertEqual(await self.find(mode, "anything"), [], mode)

    async def test_unknown_mode(self):
        with self.assertRaises(ValueError):
            await self.find("vibes", "anything")


def hit(passage_id: int, score: float) -> Hit:
    return Hit(passage_id, "doc", "title", "heading", "text", score)


class TestFuse(unittest.TestCase):
    def test_ranks_not_scores(self):
        # Words scores and cosines aren't on one scale. 1 is first in one list with a big score; 2 is second in both.
        words = [hit(1, 10.0), hit(2, 5.0)]
        meaning = [hit(3, 0.9), hit(2, 0.8)]
        fused = search.fuse([words, meaning], k=3)
        self.assertEqual([h.passage_id for h in fused], [2, 1, 3])
        self.assertAlmostEqual(fused[0].score, 2 / 62)
        self.assertAlmostEqual(fused[1].score, 1 / 61)

    def test_ties_are_broken_the_same_way_every_time(self):
        a, b = [hit(7, 1.0)], [hit(4, 1.0)]
        self.assertEqual([h.passage_id for h in search.fuse([a, b], k=2)], [4, 7])
        self.assertEqual([h.passage_id for h in search.fuse([b, a], k=2)], [4, 7])

    def test_k_and_empty(self):
        self.assertEqual(search.fuse([[hit(1, 1), hit(2, 1)], []], k=1)[0].passage_id, 1)
        self.assertEqual(search.fuse([[], []], k=5), [])


if __name__ == "__main__":
    unittest.main()
