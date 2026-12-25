"""Writes what ingest writes, slowly and without NumPy, so that a mistake in files.py can't hide in here too."""

import json
import struct
import zlib
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import NamedTuple

MAGIC = b"UBECOL01"
EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
LETTERS = {1: "B", 2: "H", 4: "I", 8: "Q"}


class Row(NamedTuple):
    time: int
    entry: int
    previous: int
    amount: int
    account: bytes  # 16
    other_account: bytes
    kind: str
    currency: str


def micros(text: str) -> int:
    """micros("2026-12-24T18:30Z")"""
    return (datetime.fromisoformat(text) - EPOCH) // timedelta(microseconds=1)


def day_of(row: Row) -> str:
    return str((EPOCH + timedelta(microseconds=row.time)).date())


def encode(values: list[int], how: str) -> tuple[bytes, dict]:
    base = min(values) if how == "distance" else values[0]
    before = values if how == "step" else [base] * len(values)
    small = [v - base for v in values] if how == "distance" else [0] + [b - a for a, b in zip(before, values[1:])]
    width = next(w for w in (0, 1, 2, 4, 8) if max(small) < 256**w)
    raw = b"".join(struct.pack("<" + LETTERS[width], n) for n in small) if width else b""
    return raw, {"how": how, "width": width, "base": base}


def column_file(rows: Sequence[Row], per_block: int = 65536) -> bytes:
    """The bytes of a file with these rows, which must be of one day."""
    rows = sorted(rows, key=lambda r: (r.time, r.entry))
    lists = {
        "accounts": sorted({r.account for r in rows} | {r.other_account for r in rows}),
        "kinds": sorted({r.kind for r in rows}),
        "currencies": sorted({r.currency for r in rows}),
    }
    positions = {name: {word: i for i, word in enumerate(words)} for name, words in lists.items()}
    in_list = {"account": "accounts", "other_account": "accounts", "kind": "kinds", "currency": "currencies"}
    out = bytearray(MAGIC)

    def add(raw: bytes) -> dict:
        piece = {"at": len(out), "size": len(raw), "crc": zlib.crc32(raw)}
        out.extend(raw)
        return piece

    footer = {"day": day_of(rows[0]) if rows else "", "rows": len(rows), "accounts": add(b"".join(lists["accounts"])),
              "kinds": lists["kinds"], "currencies": lists["currencies"], "blocks": []}
    for first in range(0, len(rows), per_block):
        block = rows[first : first + per_block]
        columns = {}
        for name in Row._fields:
            values = [getattr(r, name) for r in block]
            if name in in_list:
                values = [positions[in_list[name]][v] for v in values]
            raw, column = encode(values, "step" if name == "time" else "distance")
            columns[name] = add(raw) | column
        footer["blocks"].append({"rows": len(block), "min_time": block[0].time, "max_time": block[-1].time,
                                 "columns": dict(sorted(columns.items()))})
    return bytes(out) + ending(footer)


def ending(footer: dict) -> bytes:
    raw = json.dumps(footer, separators=(",", ":")).encode()
    return raw + struct.pack("<II", zlib.crc32(raw), len(raw)) + MAGIC


def checked(content: dict) -> bytes:
    """A line of JSON and its checksum."""
    line = json.dumps(content, separators=(",", ":")).encode()
    return line + b"\n" + b"%08x\n" % zlib.crc32(line)


def write_folder(path: Path, rows: Sequence[Row], *, version: int = 1, per_file: int = 1000, per_block: int = 65536,
                 complete_until: int | None = None, losses: Sequence[dict] = (), holes: Sequence[dict] = (), late: int = 0) -> list[str]:
    """Writes a state with exactly these rows, and returns the names of its files. Rows go into files in the order they're given, so files
    overlap if the rows aren't sorted. A second call with a higher version is a newer state. The older files stay."""
    path.mkdir(parents=True, exist_ok=True)
    number = max((int(p.stem) for p in path.glob("*.col")), default=0)
    days: dict[str, list[Row]] = {}
    for row in rows:
        days.setdefault(day_of(row), []).append(row)
    files = []
    for day, its in days.items():
        for first in range(0, len(its), per_file):
            some = its[first : first + per_file]
            number += 1
            data = column_file(some, per_block)
            (path / f"{number}.col").write_bytes(data)
            files.append({"name": f"{number}.col", "day": day, "rows": len(some), "bytes": len(data),
                          "min_time": min(r.time for r in some), "max_time": max(r.time for r in some), "level": 0})
    manifest = {"version": version, "files": files, "partitions": [], "losses": list(losses), "holes": list(holes), "late": late}
    (path / f"manifest-{version:012}.json").write_bytes(checked(manifest))
    (path / "complete.json").write_bytes(checked({"version": version, "complete_until": complete_until}))
    return [file["name"] for file in files]
