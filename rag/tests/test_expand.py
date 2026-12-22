import tempfile
import unittest
from pathlib import Path

from rag.expand import expand

REPO = Path(__file__).resolve().parents[2]


class RealChapterTest(unittest.TestCase):
    def test_transactions(self):
        text = expand(REPO / "book/src/api/transactions.md", REPO)
        self.assertNotIn("{{#include", text)
        self.assertIn("func postTransfer(", text)
        self.assertIn("insert into outbox", text, "the anchor inside post_transfer is part of it")
        self.assertNotIn("ANCHOR", text, "anchor lines are left out, the nested ones too")

    def test_every_chapter(self):
        chapters = sorted((REPO / "book/src").rglob("*.md"))
        self.assertGreater(len(chapters), 30)
        for chapter in chapters:
            with self.subTest(chapter=chapter.name):
                self.assertNotIn("{{#include", expand(chapter, REPO))


class IncludeTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(lambda: __import__("shutil").rmtree(self.root))
        (self.root / "code").mkdir()
        (self.root / "book").mkdir()
        (self.root / "code/a.py").write_text(
            "x = 1\n# ANCHOR: outer\ndef f():\n    # ANCHOR: inner\n    return 2\n    # ANCHOR_END: inner\n# ANCHOR_END: outer\n",
            encoding="utf-8",
        )
        (self.root / "code/b.sql").write_bytes(b"-- ANCHOR: t\r\ncreate table t ();\r\n-- ANCHOR_END: t\r\n")

    def chapter(self, text: str) -> Path:
        path = self.root / "book/ch.md"
        path.write_text(text, encoding="utf-8")
        return path

    def test_anchors_in_any_comment_style(self):
        out = expand(self.chapter("```\n{{#include ../code/a.py:outer}}\n```\n{{#include ../code/b.sql:t}}"), self.root)
        self.assertEqual(out, "```\ndef f():\n    return 2\n```\ncreate table t ();")
        self.assertEqual(expand(self.chapter("{{#include ../code/a.py:inner}}"), self.root), "    return 2")

    def test_whole_file(self):
        self.assertEqual(expand(self.chapter("{{#include ../code/a.py}}"), self.root), (self.root / "code/a.py").read_text())

    def test_missing_anchor_and_files_outside_the_repo(self):
        with self.assertRaisesRegex(ValueError, "nope"):
            expand(self.chapter("{{#include ../code/a.py:nope}}"), self.root)
        with self.assertRaisesRegex(ValueError, "outside"):
            expand(self.chapter("{{#include ../../etc/passwd}}"), self.root)


if __name__ == "__main__":
    unittest.main()
