import json
import tempfile
import unittest
from pathlib import Path

from rag import evals
from rag.search import Hit
from tests.helpers import SelectorLoopTestCase, migrated_pool
from tests.test_search import Synonyms

# A tiny test set of our own, in the format of evals/questions.json.
SAMPLE = {
    "book_commit": "0" * 40,
    "questions": [
        {"id": "s1", "question": "Which function moves all money?", "kind": "same-words", "chapter": "ledger.md",
         "quote": "All money moves through postTransfer"},
        {"id": "s2", "question": "How do I stop a car?", "kind": "other-words", "chapter": "driving.md",
         "quote": "brake a\n   vehicle safely"},
        {"id": "s3", "question": '"SKIP LOCKED"', "kind": "exact-term", "chapter": "queue.md", "quote": "FOR UPDATE SKIP LOCKED"},
        {"id": "s4", "question": "What is the capital of Peru?", "kind": "unanswerable", "chapter": None, "quote": None},
    ],
}

DOCUMENTS = [
    ("ledger.md", "# Transfers\n\nAll money moves through postTransfer. It locks both accounts in the order of their ids.\n"),
    ("queue.md", "# Leasing\n\nWorkers take jobs with FOR UPDATE SKIP LOCKED, so that two workers never take the same job.\n"),
    ("driving.md", "# Safety\n\nTo brake a vehicle safely, press the pedal gently and early.\n"),
]


def hit(heading: str, text: str) -> Hit:
    return Hit(1, "doc", "title", heading, text, 1.0)


class TestContains(unittest.TestCase):
    def test_spaces_and_line_breaks_aside(self):
        self.assertTrue(evals.contains(hit("", "locks both\n  accounts in order"), "locks both accounts"))
        self.assertTrue(evals.contains(hit("", "locks both accounts"), "locks  both\n\taccounts"))

    def test_heading_and_text(self):
        self.assertTrue(evals.contains(hit("Transactions > Locking", "Both accounts"), "Locking Both accounts"))
        self.assertTrue(evals.contains(hit("Transactions", "Both\naccounts"), "Both accounts"))

    def test_not_there(self):
        self.assertFalse(evals.contains(hit("Locking", "both accounts"), "locks both accounts"))
        self.assertFalse(evals.contains(hit("", "locks both accounts"), "Locks both accounts"), "case counts")


class TestMeasures(unittest.TestCase):
    # ANCHOR: test_measures
    def test_recall_and_mrr(self):
        # Where the right passage was, for four questions: first, third, not in the top 5, second.
        recall, mrr = evals.recall_and_mrr([1, 3, None, 2], k=5)
        self.assertEqual(recall, 3 / 4)
        self.assertAlmostEqual(mrr, (1 + 1 / 3 + 0 + 1 / 2) / 4)
    # ANCHOR_END: test_measures

    def test_beyond_k_doesnt_count(self):
        self.assertEqual(evals.recall_and_mrr([6], k=5), (0.0, 0.0))

    def test_no_questions(self):
        self.assertEqual(evals.recall_and_mrr([], k=5), (0.0, 0.0))


class TestLoad(unittest.TestCase):
    def write(self, data) -> Path:
        path = Path(tempfile.mkdtemp()) / "questions.json"
        path.write_text(json.dumps(data), encoding="utf-8")
        return path

    def test_sample(self):
        self.assertEqual(evals.load_questions(self.write(SAMPLE))["questions"][1]["id"], "s2")

    def test_wrong_ones_are_refused(self):
        for bad in [{"kind": "vibes"}, {"quote": None}, {"kind": "unanswerable", "quote": "x"}]:
            data = {**SAMPLE, "questions": [{**SAMPLE["questions"][0], **bad}]}
            with self.assertRaises(ValueError, msg=bad):
                evals.load_questions(self.write(data))
        twice = {**SAMPLE, "questions": [SAMPLE["questions"][0]] * 2}
        with self.assertRaises(ValueError):
            evals.load_questions(self.write(twice))


class TestEval(SelectorLoopTestCase):
    async def test_the_sample(self):
        pool = await migrated_pool(self, max_size=3)
        embedder = Synonyms()
        await evals.read_in(pool, embedder, DOCUMENTS)
        results = await evals.measure(pool, embedder, SAMPLE, k=5)

        words, meaning = results["modes"]["words"], results["modes"]["meaning"]
        self.assertEqual(words["same-words"], {"questions": 1, "recall": 1.0, "mrr": 1.0}, "some of the words are enough")
        self.assertEqual(results["modes"]["every-word"]["same-words"], {"questions": 1, "recall": 0.0, "mrr": 0.0},
                         "with Postgres's own rule, all the words must be there")
        self.assertEqual(words["exact-term"], {"questions": 1, "recall": 1.0, "mrr": 1.0})
        self.assertEqual(words["other-words"]["recall"], 0.0)
        self.assertEqual(meaning["other-words"], {"questions": 1, "recall": 1.0, "mrr": 1.0})
        self.assertEqual(results["modes"]["both"]["all"]["questions"], 3)
        self.assertEqual(list(words["unanswerable"]["best"]), ["s4"])
        self.assertEqual(words["unanswerable"]["best"]["s4"], None, "words found nothing")
        self.assertIsInstance(meaning["unanswerable"]["best"]["s4"], float)
        self.assertEqual(results["book_commit"], "0" * 40)

        out = Path(tempfile.mkdtemp()) / "results.json"
        evals.write(results, out)
        self.assertEqual(json.loads(out.read_text(encoding="utf-8")), results)
        table = evals.table(results)
        for word in ("words", "meaning", "both", "other-words", "recall@5", "MRR"):
            self.assertIn(word, table)


if __name__ == "__main__":
    unittest.main()
