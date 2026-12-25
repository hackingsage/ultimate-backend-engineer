"""Reading what ingest wrote: the newest manifest, and from its column files only what a question needs. FORMAT.md has the rules.

A wrong number is worse than none. So whatever is read is checked, and anything that doesn't add up raises Damaged.
"""

import json
import re
import time
import zlib
from collections.abc import Callable, Iterator, Sequence
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import BinaryIO

import numpy as np

MAGIC = b"UBECOL01"
TAIL = 8 + len(MAGIC)  # checksum and length of the footer, and the last word
BLOCK_ROWS = 1 << 16
COLUMNS = ["time", "entry", "previous", "amount", "account", "other_account", "kind", "currency"]  # as they're stored
LISTS = {"account": "accounts", "other_account": "accounts", "kind": "kinds", "currency": "currencies"}  # these hold positions in a list
EPOCH = datetime(1970, 1, 1, tzinfo=UTC)


class Damaged(Exception):
    """A file isn't what ingest wrote. The text begins with its name."""


class TooSlow(Exception):
    """The question took longer than it may."""


@dataclass
class Part:
    """Rows of one block. All parts of one file have the same accounts, as one object."""

    columns: dict[str, np.ndarray]  # each of int64
    # 16 bytes each, as S16. Empty if no column of accounts was asked for. NumPy cuts zeros off the end of a single one.
    accounts: np.ndarray
    kinds: list[str]
    currencies: list[str]


class Snapshot:
    """One manifest. It never changes, so two questions to it get answers that fit together."""

    def __init__(self, folder: Path, manifest: dict, complete_until: int | None, deadline: float):
        self.folder, self.manifest, self.complete_until, self.deadline = folder, manifest, complete_until, deadline
        self.version: int = manifest["version"]
        self.late: int = manifest["late"]

    def missing(self, start: int, end: int) -> list[dict]:
        """The times in which events are missing, as far as they overlap this one. from is None if it has no beginning."""
        return [
            {"why": why, "from": m["from"], "to": m["to"]}
            for why, found in (("lost", self.manifest["losses"]), ("hole", self.manifest["holes"]))
            for m in found
            if (m["from"] is None or m["from"] < end) and m["to"] >= start
        ]

    # ANCHOR: scan
    def scan(self, start: int, end: int, columns: Sequence[str]) -> Iterator[Part]:
        """The rows from start (included) to end (excluded), block by block, and only these columns."""
        for file in self.manifest["files"]:
            if not file["rows"] or file["max_time"] < start or file["min_time"] >= end:
                continue
            # No mmap: Windows can't delete a file while it's mapped, and ingest wants to delete the ones that it merged.
            with open(self.folder / file["name"], "rb", buffering=0) as f:
                try:
                    yield from self.parts(f, file, start, end, columns)
                except ValueError as e:
                    raise Damaged(f"{file['name']}: {e}") from e

    def parts(self, f: BinaryIO, file: dict, start: int, end: int, columns: Sequence[str]) -> Iterator[Part]:
        footer = read_footer(f, file)
        lists = {"accounts": np.empty(0, "S16"), "kinds": footer["kinds"], "currencies": footer["currencies"]}
        if "account" in columns or "other_account" in columns:
            lists["accounts"] = read_accounts(f, footer)

        for block in footer["blocks"]:
            if block["max_time"] < start or block["min_time"] >= end:
                continue
            if time.monotonic() > self.deadline:
                raise TooSlow("the question took too long. Ask for a shorter time")
            found, first, last = {}, 0, block["rows"]
            if "time" in columns or block["min_time"] < start or block["max_time"] >= end:
                found["time"] = read_times(f, block)
                first, last = np.searchsorted(found["time"], [start, end])
                if first == last:
                    continue
            for name in columns:
                if name != "time":
                    found[name] = read_column(f, block, name)
                    if name in LISTS and not (found[name].min() >= 0 and found[name].max() < len(lists[LISTS[name]])):
                        raise ValueError(f"{name}: not in the list")
            yield Part({name: found[name][first:last] for name in columns}, **lists)
    # ANCHOR_END: scan


def load(folder: Path, deadline: float = float("inf")) -> Snapshot:
    """The newest state. FileNotFoundError if ingest has never written one."""
    # In this order: then the manifest is at least as new as the promise, and has everything that the promise relies on.
    try:
        complete = read_checked(folder / "complete.json", {"version", "complete_until"})
    except FileNotFoundError:
        complete = {"version": 0, "complete_until": None}
    newest = max(folder.glob("manifest-" + "[0-9]" * 12 + ".json"), default=None, key=lambda path: path.name)
    if newest is None:
        raise FileNotFoundError(f"no manifest in {folder}. Has ingest been running?")
    manifest = read_checked(newest, {"version", "files", "partitions", "losses", "holes", "late"})
    try:
        check_manifest(manifest, int(newest.stem.removeprefix("manifest-")))
        if not whole(complete["version"], 0, manifest["version"]):
            raise ValueError("older than complete.json")
        if complete["complete_until"] is not None and not whole(complete["complete_until"]):
            raise ValueError("complete.json has no time")
    except (KeyError, TypeError, ValueError) as e:
        raise Damaged(f"{newest.name}: {e}") from e
    return Snapshot(folder, manifest, complete["complete_until"], deadline)


# ANCHOR: ask
def ask[T](folder: Path, question: Callable[[Snapshot], T], seconds: float = 10) -> T:
    """Asks the newest state. If a file has been merged away meanwhile, once more from the start, with the state that's newest then."""
    deadline = time.monotonic() + seconds  # for both together
    try:
        return question(load(folder, deadline))
    except (FileNotFoundError, PermissionError):  # Windows refuses a file that's being deleted
        return question(load(folder, deadline))
# ANCHOR_END: ask


def read_checked(path: Path, fields: set[str]) -> dict:
    """A line of JSON, and a second one with its checksum."""
    for attempt in range(10):
        try:
            data = path.read_bytes()
            break
        except PermissionError:  # on Windows, for a moment, while it's being replaced
            if attempt == 9:
                raise
            time.sleep(0.02)
    line, _, checksum = data.partition(b"\n")
    if checksum.removesuffix(b"\n") != b"%08x" % zlib.crc32(line):
        raise Damaged(f"{path.name}: wrong checksum")
    try:
        found = json.loads(line)
        only(found, fields)
    except ValueError as e:
        raise Damaged(f"{path.name}: {e}") from e
    return found


# The checks. A checksum only says that the bytes are the ones that were written. These find a mistake of the program that wrote them.


def whole(n: object, smallest: int = -(2**63), largest: int = 2**63 - 1) -> bool:
    return type(n) is int and smallest <= n <= largest  # True and 1.0 are no numbers here


def only(found: object, fields: set[str]) -> None:
    if type(found) is not dict or found.keys() != fields:
        raise ValueError(f"expected {', '.join(sorted(fields))}")


def check_manifest(manifest: dict, version: int) -> None:
    if manifest["version"] != version or not whole(manifest["late"], 0):
        raise ValueError("wrong version, or no number of late events")
    for file in manifest["files"]:
        only(file, {"name", "day", "rows", "bytes", "min_time", "max_time", "level"})
        if not re.fullmatch(r"[0-9]+\.col", file["name"]) or not all(whole(file[n]) for n in ("rows", "bytes", "min_time", "max_time")):
            raise ValueError(f"{file['name']} isn't described as a column file")
    if len({file["name"] for file in manifest["files"]}) < len(manifest["files"]):
        raise ValueError("a file is named twice")
    for m in manifest["losses"] + manifest["holes"]:
        if not whole(m["to"]) or m["from"] is not None and not whole(m["from"]):
            raise ValueError("a loss or a hole without a time")


def read(f: BinaryIO, at: int, size: int) -> bytes:
    f.seek(at)
    raw = f.read(size)
    if len(raw) != size:
        raise ValueError(f"no {size} bytes at {at}")
    return raw


# ANCHOR: piece
def read_piece(f: BinaryIO, piece: dict) -> bytes:
    raw = read(f, piece["at"], piece["size"])
    if zlib.crc32(raw) != piece["crc"]:
        raise ValueError(f"wrong checksum at {piece['at']}")
    return raw
# ANCHOR_END: piece


def read_footer(f: BinaryIO, file: dict) -> dict:
    size = f.seek(0, 2)
    if size != file["bytes"] or size < len(MAGIC) + TAIL:
        raise ValueError(f"{size} bytes, but the manifest says {file['bytes']}")
    tail = read(f, size - TAIL, TAIL)
    if read(f, 0, len(MAGIC)) != MAGIC or tail[8:] != MAGIC:
        raise ValueError("not a column file of a version we know")
    checksum, length = int.from_bytes(tail[:4], "little"), int.from_bytes(tail[4:8], "little")
    end = size - TAIL - length  # of the pieces
    if end < len(MAGIC):
        raise ValueError("the footer is longer than the file")
    raw = read(f, end, length)
    if zlib.crc32(raw) != checksum:
        raise ValueError("wrong checksum of the footer")
    footer = json.loads(raw)
    try:
        check_footer(footer, end)
    except (KeyError, TypeError) as e:
        raise ValueError(f"the footer has something else than it should: {e}") from e
    times = [footer["blocks"][0]["min_time"], footer["blocks"][-1]["max_time"]] if footer["blocks"] else [0, 0]
    if [footer["day"], footer["rows"], *times] != [file["day"], file["rows"], file["min_time"], file["max_time"]]:
        raise ValueError("not the file that the manifest describes")
    return footer


def check_footer(footer: dict, end: int) -> None:
    only(footer, {"day", "rows", "accounts", "kinds", "currencies", "blocks"})
    for words in footer["kinds"], footer["currencies"]:
        if not all(type(word) is str for word in words) or words != sorted(set(words)):
            raise ValueError("a list isn't sorted")  # twice the same word, and we'd only find the rows of one
    at = len(MAGIC)

    def follows(piece: dict, size: int) -> None:
        # Without a gap, every byte belongs to something that has a checksum.
        nonlocal at
        if not whole(piece["at"], at, at) or not whole(piece["size"], size, size) or not whole(piece["crc"], 0):
            raise ValueError(f"expected a piece of {size} bytes at {at}")
        at += size

    only(footer["accounts"], {"at", "size", "crc"})
    if not whole(footer["accounts"]["size"], 0) or footer["accounts"]["size"] % 16:
        raise ValueError("the accounts don't have 16 bytes each")
    follows(footer["accounts"], footer["accounts"]["size"])

    rows, earliest, latest = 0, 0, 0
    if footer["blocks"]:
        earliest = (datetime.strptime(footer["day"], "%Y-%m-%d").replace(tzinfo=UTC) - EPOCH) // timedelta(microseconds=1)
        latest = earliest + 86_400_000_000 - 1
    elif footer["day"] != "":
        raise ValueError("a day without rows")
    for block in footer["blocks"]:
        only(block, {"rows", "min_time", "max_time", "columns"})
        only(block["columns"], set(COLUMNS))
        if not whole(block["rows"], 1, BLOCK_ROWS):
            raise ValueError(f"a block of {block['rows']} rows")
        if not whole(block["min_time"], earliest, latest) or not whole(block["max_time"], block["min_time"], latest):
            raise ValueError("the blocks aren't sorted by time, or not of one day")
        for name in COLUMNS:
            column = block["columns"][name]
            only(column, {"at", "size", "crc", "how", "width", "base"})
            if column["how"] != "distance" and (column["how"], name) != ("step", "time"):
                raise ValueError(f"{name} is stored as {column['how']!r}")
            if type(column["width"]) is not int or column["width"] not in (0, 1, 2, 4, 8) or not whole(column["base"]):
                raise ValueError(f"{name}: numbers of {column['width']!r} bytes from {column['base']!r}")
            follows(column, block["rows"] * column["width"])
        rows, earliest = rows + block["rows"], block["max_time"]
    if at != end or not whole(footer["rows"], rows, rows):
        raise ValueError(f"{rows} rows until {at}, but there should be {footer['rows']} until {end}")


def read_accounts(f: BinaryIO, footer: dict) -> np.ndarray:
    accounts = np.frombuffer(read_piece(f, footer["accounts"]), "S16")
    if (accounts[:-1] >= accounts[1:]).any():
        raise ValueError("the accounts aren't sorted")
    return accounts


def read_times(f: BinaryIO, block: dict) -> np.ndarray:
    times = read_column(f, block, "time")
    if times[0] != block["min_time"] or times[-1] != block["max_time"] or (times[:-1] > times[1:]).any():
        raise ValueError("the times aren't what the footer says")
    return times


def read_column(f: BinaryIO, block: dict, name: str) -> np.ndarray:
    column = block["columns"][name]
    return decode(read_piece(f, column), column, block["rows"])


# ANCHOR: decode
def decode(raw: bytes, column: dict, rows: int) -> np.ndarray:
    """The numbers of one piece. Everything is added without a sign, where NumPy wraps around at 64 bits as the writer did."""
    base = np.uint64(column["base"] % 2**64)
    if column["width"] == 0:
        return np.full(rows, base).view(np.int64)
    numbers = np.frombuffer(raw, f"<u{column['width']}").astype(np.uint64)
    if column["how"] == "step":
        numbers = np.cumsum(numbers)
    return (numbers + base).view(np.int64)
# ANCHOR_END: decode
