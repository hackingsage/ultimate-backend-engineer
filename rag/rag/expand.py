"""The book's Markdown as the reader sees it: every {{#include}} replaced by what it includes, the way mdBook does it."""

import re
from pathlib import Path

INCLUDE = re.compile(r"\{\{#include\s+([^}\s]+)\s*\}\}")
START = re.compile(r"ANCHOR:\s*([\w-]+)")
END = re.compile(r"ANCHOR_END:\s*([\w-]+)")


def expand(chapter_path: Path, repo_root: Path) -> str:
    """Returns the chapter with {{#include path}} and {{#include path:anchor}} replaced. Paths are relative to the chapter."""
    root = repo_root.resolve()

    def include(m: re.Match) -> str:
        path, _, anchor = m.group(1).partition(":")
        file = (chapter_path.parent / path).resolve()
        if not file.is_relative_to(root):
            raise ValueError(f"{chapter_path}: {path} is outside {root}")
        text = file.read_text(encoding="utf-8")
        return anchored(text, anchor, f"{chapter_path}: {path}") if anchor else text

    # shortcut: no line ranges (path:10:20), no \{{#include}} escapes and no includes inside included files; the book uses none
    return INCLUDE.sub(include, chapter_path.read_text(encoding="utf-8"))


def anchored(text: str, anchor: str, where: str) -> str:
    """The lines between ANCHOR: anchor and ANCHOR_END: anchor, in any comment style, without the lines of other anchors inside."""
    lines, inside = [], False
    for line in text.splitlines():
        if not inside:
            m = START.search(line)
            inside = bool(m) and m.group(1) == anchor
        elif (m := END.search(line)) and m.group(1) == anchor:
            return "\n".join(lines)
        elif not START.search(line) and not END.search(line):
            lines.append(line)
    raise ValueError(f"{where}: no anchor {anchor!r}, or it never ends")
