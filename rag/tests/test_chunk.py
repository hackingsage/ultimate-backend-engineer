import unittest

from rag.chunk import Passage, split


def words(n: int, word: str = "word") -> str:
    return " ".join(f"{word}{i}" for i in range(n))


class SplitTest(unittest.TestCase):
    def test_headings_above_each_passage(self):
        text = "# Transactions\n\nIntro.\n\n## Locking in order\n\nLock by id.\n\n## Deadlocks\n\nThey happen.\n\n# Next\n\nMore."
        self.assertEqual(
            split(text),
            [
                Passage(0, "Transactions", "Intro."),
                Passage(1, "Transactions > Locking in order", "Lock by id."),
                Passage(2, "Transactions > Deadlocks", "They happen."),
                Passage(3, "Next", "More."),
            ],
        )

    def test_paragraphs_kept_together(self):
        paragraphs = [words(70, f"p{i}x") for i in range(10)]
        passages = split("\n\n".join(paragraphs), max_words=300, overlap_words=0)
        self.assertGreater(len(passages), 1)
        for p in passages:
            self.assertLessEqual(len(p.text.split()), 300)
            for part in p.text.split("\n\n"):
                self.assertIn(part, paragraphs, "a paragraph was cut")
        self.assertEqual("\n\n".join(p.text for p in passages), "\n\n".join(paragraphs), "nothing lost, nothing twice")

    def test_overlap(self):
        paragraphs = [words(200, f"p{i}x") for i in range(2)]
        first, second = split("\n\n".join(paragraphs), max_words=300, overlap_words=40)
        self.assertEqual(first.text, paragraphs[0])
        self.assertEqual(second.text, " ".join(paragraphs[0].split()[-40:]) + "\n\n" + paragraphs[1])

    def test_no_overlap_from_code(self):
        code = "```\n" + words(250) + "\n```"
        self.assertEqual([p.text for p in split(f"{code}\n\n{words(100)}")], [code, words(100)], "half a code block is no use")

    def test_a_long_code_block_is_one_passage(self):
        code = "```go\n" + "\n".join(f"x{i} := {i} // # not a heading" for i in range(200)) + "\n```"
        passages = split(f"# Code\n\nBefore.\n\n{code}\n\nAfter.", max_words=300)
        self.assertEqual([p.text for p in passages], ["Before.", code, "After."])
        self.assertEqual({p.heading for p in passages}, {"Code"})

    def test_code_blocks_keep_blank_lines_and_hashes(self):
        code = "~~~\n# a comment\n\nmore\n~~~"
        self.assertEqual(split(f"Text.\n\n{code}"), [Passage(0, "", f"Text.\n\n{code}")])

    def test_a_long_paragraph_is_cut_by_words(self):
        passages = split(words(700), max_words=300, overlap_words=0)
        self.assertEqual([len(p.text.split()) for p in passages], [300, 300, 100])

    def test_no_headings(self):
        self.assertEqual(split("One.\n\nTwo."), [Passage(0, "", "One.\n\nTwo.")])

    def test_only_headings_and_nothing(self):
        # Better a passage that is only headings than a document that is "ready" and can never be found.
        self.assertEqual([p.text for p in split("# A\n\n## B\n\n# C ##\n")], ["# A\n\n## B\n\n# C ##"])
        self.assertEqual(split(""), [])
        self.assertEqual(split("\n \n"), [])

    def test_no_passage_is_huge(self):
        # Whatever somebody uploads: a long log in a code block, text without spaces, one endless heading.
        log = "\n".join(f"line {i} of a long log" for i in range(20_000))
        for text in (f"```\n{log}\n```", "\u6587" * 300_000, "# " + "h" * 300_000 + "\n\ntext"):
            passages = split(text)
            self.assertLessEqual(max(len(p.heading) + len(p.text) for p in passages), 10_000)
        self.assertEqual("".join(p.text for p in split(f"```\n{log}\n```")), f"```\n{log}\n```", "nothing lost")
        self.assertTrue(all(p.text.endswith("\n") for p in split(f"```\n{log}\n```")[:-1]), "cut at line ends")

    def test_crlf_is_the_same_as_lf(self):
        text = "# A\n\nOne line\nand another.\n\n```\ncode\n```\n"
        self.assertEqual(split(text.replace("\n", "\r\n")), split(text))

    def test_deterministic_and_numbered(self):
        text = "\n\n".join(f"## H{i}\n\n{words(i * 37)}" for i in range(30))
        passages = split(text)
        self.assertEqual(passages, split(text))
        self.assertEqual([p.position for p in passages], list(range(len(passages))))


if __name__ == "__main__":
    unittest.main()
