"""Markdown to passages: pieces small enough to search and to give to a model, each with the headings above it."""

import re
from collections.abc import Iterator
from dataclasses import dataclass

FENCE = re.compile(r" {0,3}(`{3,}|~{3,})")
HEADING = re.compile(r" {0,3}(#{1,6})[ \t]+(.+?)(?:[ \t]+#+)?[ \t]*$")


MAX_CHARS = 8000  # no passage is longer, whatever it's made of. The longest code block in this book has 5,350
MAX_TITLE = 200  # of one heading


@dataclass(frozen=True)
class Passage:
    position: int  # 0, 1, 2, ... in the document
    heading: str  # "Transactions > Locking in order"
    text: str


# ANCHOR: split
def split(markdown: str, max_words: int = 300, overlap_words: int = 40) -> list[Passage]:
    """Cuts a document into passages of at most max_words words.

    Paragraphs stay together, and so do code blocks: one longer than max_words becomes a passage of its own. Only what is longer than
    MAX_CHARS is cut, at a line end if there is one: a log of a megabyte would fill the whole prompt. A passage never spans two headings. When a section needs more than one passage, the next one starts with the last words of the one before, so that a
    sentence at the border can still be found whole. The same text always gives the same passages, in the same positions.
    """
    passages: list[Passage] = []
    heading, parts, count, last_is_code = "", [], 0, False

    def flush():
        nonlocal parts, count
        if parts:
            for piece in _cut("\n\n".join(parts)):
                passages.append(Passage(len(passages), heading, piece))
        parts, count = [], 0

    for block_heading, text, is_code in _blocks(markdown, max_words):
        n = len(text.split())
        if block_heading != heading or (is_code and n > max_words):
            flush()
            heading = block_heading
        elif parts and count + n > max_words:
            keep = min(overlap_words, max_words - n)
            tail = parts[-1].split()[-keep:] if keep > 0 and not last_is_code else []  # a piece of code is no use
            flush()
            if tail:
                parts, count = [" ".join(tail)], len(tail)
        parts.append(text)
        count += n
        last_is_code = is_code
        if is_code and n > max_words:
            flush()
    flush()
    if not passages and markdown.strip():  # nothing but headings: still something to find
        heading, parts = "", [markdown.strip()]
        flush()
    return passages


# ANCHOR_END: split


def _cut(text: str) -> Iterator[str]:
    while len(text) > MAX_CHARS:
        at = text.rfind("\n", 0, MAX_CHARS) + 1 or text.rfind(" ", 0, MAX_CHARS) + 1 or MAX_CHARS
        yield text[:at]
        text = text[at:]
    yield text


def _blocks(markdown: str, max_words: int) -> Iterator[tuple[str, str, bool]]:
    """Yields (headings, text, is_code) for each paragraph and code block. A paragraph longer than max_words comes in pieces."""
    titles: list[tuple[int, str]] = []  # (level, title) of the headings above this line
    paragraph: list[str] = []
    fence, code = "", []

    def heading() -> str:
        return " > ".join(t for _, t in titles)

    def end_paragraph():
        if paragraph:
            ws = " ".join(paragraph).split()
            if len(ws) <= max_words:
                yield heading(), "\n".join(paragraph), False
            else:
                # shortcut: a paragraph over max_words is cut by words, not at sentences; upgrade if real documents have such paragraphs
                for i in range(0, len(ws), max_words):
                    yield heading(), " ".join(ws[i : i + max_words]), False
            paragraph.clear()

    for line in markdown.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        if fence:
            code.append(line)
            close = FENCE.match(line)
            if close and close.group(1)[0] == fence[0] and len(close.group(1)) >= len(fence) and not line[close.end() :].strip():
                yield heading(), "\n".join(code), True
                fence, code = "", []
        elif m := FENCE.match(line):
            yield from end_paragraph()
            fence, code = m.group(1), [line]
        elif m := HEADING.match(line):
            yield from end_paragraph()
            level = len(m.group(1))
            titles = [t for t in titles if t[0] < level] + [(level, m.group(2)[:MAX_TITLE])]
        elif not line.strip():
            yield from end_paragraph()
        else:
            paragraph.append(line)
    yield from end_paragraph()
    if fence:  # never closed: Markdown says it runs to the end
        yield heading(), "\n".join(code), True
