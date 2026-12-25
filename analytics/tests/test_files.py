"""Column files and manifests: what's read is what was written, or it's an error."""

import copy
import io
import json
import shutil
import struct
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import numpy as np

from analytics import files
from analytics.files import COLUMNS, Damaged, Snapshot, TooSlow, ask, load
from tests.writer import Row, checked, column_file, ending, micros, write_folder

SAMPLES = Path(__file__).parent.parent / "testdata"
DAY = micros("2026-12-24T00:00Z")
FOREVER = (-(2**62), 2**62)


def account(n: int) -> bytes:
    return n.to_bytes(16, "big")


def some_rows(count: int, apart: int = 1000) -> list[Row]:
    return [Row(DAY + apart * n, n + 1, n, (-1) ** n * (n + 7), account(n % 5), account(n % 3 + 10), ["transfer", "deposit"][n % 2],
                ["INR", "USD", "EUR"][n % 3]) for n in range(count)]


def rows_of(s: Snapshot, start: int = FOREVER[0], end: int = FOREVER[1]) -> list[Row]:
    found = []
    for part in s.scan(start, end, COLUMNS):
        ids = part.accounts.tobytes()
        lists = {"account": [ids[i : i + 16] for i in range(0, len(ids), 16)], "kind": part.kinds, "currency": part.currencies}
        lists["other_account"] = lists["account"]
        columns = {name: values.tolist() for name, values in part.columns.items()}
        for name, words in lists.items():
            columns[name] = [words[i] for i in columns[name]]
        found += [Row(*values) for values in zip(*(columns[name] for name in Row._fields))]
    return found


def described(data: bytes) -> dict:
    """What a manifest would say about this file."""
    length = struct.unpack("<I", data[-12:-8])[0]
    footer = json.loads(data[-16 - length : -16])
    blocks = footer["blocks"]
    return {"name": "1.col", "day": footer["day"], "rows": footer["rows"], "bytes": len(data), "level": 0,
            "min_time": blocks[0]["min_time"] if blocks else 0, "max_time": blocks[-1]["max_time"] if blocks else 0}


class FolderTest(unittest.TestCase):
    def setUp(self):
        self.folder = Path(tempfile.mkdtemp(prefix="analytics-"))
        self.addCleanup(shutil.rmtree, self.folder)

    def read(self, data: bytes, file: dict) -> list[Row]:
        """Reads a file that only exists in memory. Writing thousands of them to a disk takes minutes."""
        manifest = {"version": 1, "late": 0, "files": [file], "losses": [], "holes": []}
        with mock.patch.object(files, "open", lambda *_, **__: io.BytesIO(data), create=True):
            return rows_of(Snapshot(self.folder, manifest, None, float("inf")))


class ColumnFileTest(FolderTest):
    def test_samples(self):
        for name in "none", "extreme", "thousand":
            with self.subTest(name):
                data = (SAMPLES / f"{name}.col").read_bytes()
                rows = [Row(r["Time"], r["Entry"], r["Previous"], r["Amount"], bytes.fromhex(r["Account"]), bytes.fromhex(r["Other"]),
                            r["Kind"], r["Currency"]) for r in json.loads((SAMPLES / f"{name}.json").read_text())]
                self.assertEqual(self.read(data, described(data)), rows)
                # Our writer makes the same bytes as Go's. So what the other tests do with it holds for real files too.
                self.assertEqual(column_file(rows), data)

    def test_full_blocks(self):
        for count in 1, 65536, 65537:
            with self.subTest(count):
                rows = some_rows(count)
                data = column_file(rows)
                self.assertTrue(self.read(data, described(data)) == rows)  # assertEqual would compare 65,537 rows for minutes to show them

    def test_every_flipped_bit(self):
        data = column_file(some_rows(5), per_block=3)
        file = described(data)
        self.assertEqual(self.read(data, file), some_rows(5))
        for at in range(len(data)):
            for bit in range(8):
                broken = bytearray(data)
                broken[at] ^= 1 << bit
                with self.assertRaises(Damaged, msg=f"byte {at}, bit {bit}") as caught:
                    self.read(bytes(broken), file)
                self.assertIn("1.col", str(caught.exception))

    def test_cut_off(self):
        data = column_file(some_rows(5), per_block=3)
        for length in range(len(data)):
            with self.assertRaises(Damaged):
                self.read(data[:length], described(data))
            with self.assertRaises(Damaged):
                self.read(data[:length], described(data) | {"bytes": length})

    def test_what_does_not_add_up(self):
        """Mistakes of a writer, with checksums that are right."""
        data = column_file(some_rows(5), per_block=3)
        length = struct.unpack("<I", data[-12:-8])[0]
        pieces, footer = data[: -16 - length], json.loads(data[-16 - length : -16])
        self.assertEqual(pieces + ending(footer), data)

        def block(**change): return lambda f: f["blocks"][0].update(change)
        def column(name, **change): return lambda f: f["blocks"][0]["columns"][name].update(change)
        time = footer["blocks"][0]["columns"]["time"]
        for name, change in {
            "unknown field": lambda f: f.update(more=1),
            "missing field": lambda f: f.pop("kinds"),
            "missing column": lambda f: f["blocks"][0]["columns"].pop("previous"),
            "unknown column": lambda f: f["blocks"][0]["columns"].update(memo=time),
            "unknown how": column("entry", how="double"),
            "steps for amounts": column("amount", how="step"),
            "unknown width": column("entry", width=3),
            "width that doesn't fit the size": column("entry", width=2),
            "a gap": column("entry", at=footer["blocks"][0]["columns"]["entry"]["at"] + 1),
            "the same piece for two columns": lambda f: f["blocks"][0]["columns"].update(amount=f["blocks"][0]["columns"]["entry"]),
            "base that's no number": column("amount", base="7"),
            "base beyond 64 bits": column("amount", base=2**63),
            "block without rows": block(rows=0),
            "number of rows": lambda f: f.update(rows=6),
            "smallest time": block(min_time=footer["blocks"][0]["min_time"] + 1),
            "largest time": block(max_time=footer["blocks"][0]["max_time"] + 1),
            "blocks not sorted": lambda f: f["blocks"][1].update(min_time=footer["blocks"][0]["min_time"]),
            "another day": lambda f: f.update(day="2026-12-23"),
            "no day": lambda f: f.update(day=""),
            "word that's missing": lambda f: f["kinds"].pop(),
            "word that's there twice": lambda f: f.update(currencies=["INR", "INR", "USD"]),
            "accounts": lambda f: f["accounts"].update(size=f["accounts"]["size"] - 1),
            "no blocks": lambda f: f.update(blocks=None),
        }.items():
            with self.subTest(name):
                broken = copy.deepcopy(footer)
                change(broken)
                again = pieces + ending(broken)
                with self.assertRaises(Damaged):
                    self.read(again, described(data) | {"bytes": len(again)})
        for change in {"rows": 4}, {"day": "2026-12-25"}, {"min_time": DAY + 1}, {"max_time": DAY + 5000}, {"bytes": 1}:
            with self.subTest(change), self.assertRaises(Damaged):
                self.read(data, described(data) | change)


class SnapshotTest(FolderTest):
    def test_range(self):
        """Every range over a few rows with equal times, in several files and blocks."""
        rows = [row._replace(time=DAY + n // 3) for n, row in enumerate(some_rows(24))]
        write_folder(self.folder, rows[::2] + rows[1::2], per_file=8, per_block=3)
        s = load(self.folder)
        for start in range(DAY - 2, DAY + 11):
            for end in range(DAY - 2, DAY + 11):
                self.assertEqual(sorted(rows_of(s, start, end)), sorted(r for r in rows if start <= r.time < end))

    def test_only_the_asked_columns(self):
        write_folder(self.folder, some_rows(10))
        for part in load(self.folder).scan(DAY + 1, DAY + 9000, ["amount"]):
            self.assertEqual((list(part.columns), part.columns["amount"].dtype, len(part.accounts)), (["amount"], np.int64, 0))

    def read_bytes(self, start: int, end: int, columns: list[str]) -> dict[str, set[int]]:
        """Which bytes of which file a scan asks the system for."""
        read: dict[str, set[int]] = {}

        class Counting(io.FileIO):
            def read(self, size=-1):
                at, raw = self.tell(), super().read(size)
                read.setdefault(Path(self.name).name, set()).update(range(at, at + len(raw)))
                return raw

        def counting(path, mode, buffering):
            self.assertEqual(buffering, 0)  # or Python reads more than it's asked for
            return Counting(path, mode)

        with mock.patch.object(files, "open", counting, create=True):
            for _ in load(self.folder).scan(start, end, columns):
                pass
        return read

    def test_only_needed_bytes_are_read(self):
        first, second = write_folder(self.folder, some_rows(400), per_file=200, per_block=100)
        data = (self.folder / first).read_bytes()
        length = struct.unpack("<I", data[-12:-8])[0]
        frame = set(range(8)) | set(range(len(data) - 16 - length, len(data)))  # the first word, and the footer with what's behind it
        footer = json.loads(data[-16 - length : -16])

        def piece(p): return set(range(p["at"], p["at"] + p["size"]))
        block = [b["columns"] for b in footer["blocks"]]
        # The first block as a whole: its times aren't needed, nor anything of the second block or file.
        self.assertEqual(self.read_bytes(DAY, DAY + 100_000, ["amount"]), {first: frame | piece(block[0]["amount"])})
        # Half of the second block: now the times are needed to cut it.
        self.assertEqual(self.read_bytes(DAY + 150_000, DAY + 200_000, ["amount"]),
                         {first: frame | piece(block[1]["amount"]) | piece(block[1]["time"])})
        self.assertEqual(self.read_bytes(DAY, DAY + 100_000, ["account"]),
                         {first: frame | piece(block[0]["account"]) | piece(footer["accounts"])})
        # Between two rows of a block: once the times are known, nothing else is read.
        self.assertEqual(self.read_bytes(DAY + 1, DAY + 2, ["amount"]), {first: frame | piece(block[0]["time"])})
        self.assertEqual(self.read_bytes(DAY - 9, DAY, ["amount"]), {})
        self.assertEqual(self.read_bytes(DAY + 399_001, DAY + 500_000, ["amount"]), {})
        self.assertEqual(set(self.read_bytes(*FOREVER, ["amount"])), {first, second})

    def test_deadline(self):
        write_folder(self.folder, some_rows(10))
        with self.assertRaises(TooSlow):
            ask(self.folder, rows_of, seconds=-1)

    def test_missing(self):
        write_folder(self.folder, [], complete_until=70, late=3,
                     losses=[{"partition": 0, "from": None, "to": 10, "clear_at": None},
                             {"partition": 1, "from": 50, "to": 60, "clear_at": [7]}],
                     holes=[{"from": 20, "to": 30, "count": 2}])
        s = load(self.folder)
        lost, hole = {"why": "lost", "from": None, "to": 10}, {"why": "hole", "from": 20, "to": 30}
        later = {"why": "lost", "from": 50, "to": 60}
        self.assertEqual((s.version, s.complete_until, s.late), (1, 70, 3))
        self.assertEqual(s.missing(-100, 100), [lost, later, hole])
        self.assertEqual(s.missing(-100, -99), [lost])
        self.assertEqual(s.missing(11, 20), [])  # the end isn't part of the question, but a hole's is part of the hole
        self.assertEqual(s.missing(10, 21), [lost, hole])
        self.assertEqual(s.missing(30, 50), [hole])
        self.assertEqual(s.missing(61, 100), [])


class LoadTest(FolderTest):
    def test_newest(self):
        with self.assertRaises(FileNotFoundError):
            load(self.folder)
        write_folder(self.folder, some_rows(1), version=9)
        write_folder(self.folder, some_rows(3), version=10)
        self.assertEqual((load(self.folder).version, len(rows_of(load(self.folder)))), (10, 3))

    def test_without_a_promise(self):
        write_folder(self.folder, some_rows(1), complete_until=5)
        self.assertEqual(load(self.folder).complete_until, 5)
        (self.folder / "complete.json").unlink()
        self.assertIsNone(load(self.folder).complete_until)

    def test_the_promise_is_read_first(self):
        write_folder(self.folder, some_rows(1))
        real, order = Path.read_bytes, []

        def noting(path):
            order.append(path.name)
            return real(path)

        with mock.patch.object(Path, "read_bytes", noting):
            load(self.folder)
        self.assertEqual(order, ["complete.json", "manifest-000000000001.json"])
        (self.folder / "complete.json").write_bytes(checked({"version": 2, "complete_until": 5}))
        with self.assertRaises(Damaged):  # it relies on a manifest that isn't there
            load(self.folder)

    def test_refused_for_a_moment(self):
        write_folder(self.folder, some_rows(1), complete_until=5)
        real, refused = Path.read_bytes, []

        def refusing(path):
            if path.name == "complete.json" and len(refused) < 3:
                refused.append(path)
                raise PermissionError
            return real(path)

        with mock.patch.object(Path, "read_bytes", refusing):
            self.assertEqual(load(self.folder).complete_until, 5)

    def test_flipped_bits(self):
        write_folder(self.folder, some_rows(1), complete_until=5)
        for name in "complete.json", "manifest-000000000001.json":
            data = (self.folder / name).read_bytes()
            real = Path.read_bytes
            for at in range(len(data)):
                for bit in range(8):
                    broken = bytearray(data)
                    broken[at] ^= 1 << bit
                    with (mock.patch.object(Path, "read_bytes", lambda path: bytes(broken) if path.name == name else real(path)),
                          self.assertRaises(Damaged, msg=f"{name}, byte {at}, bit {bit}")):
                        load(self.folder)

    def test_manifest_that_does_not_add_up(self):
        write_folder(self.folder, some_rows(2), per_file=1)
        path = self.folder / "manifest-000000000001.json"
        manifest = json.loads(path.read_bytes().split(b"\n")[0])
        for change in (
            {"version": 2}, {"more": 1}, {"late": -1}, {"files": None}, {"files": manifest["files"] + manifest["files"][:1]},
            {"files": [manifest["files"][0] | {"name": "../1.col"}]}, {"files": [manifest["files"][0] | {"rows": "1"}]},
            {"holes": [{"from": 1, "count": 1}]}, {"holes": [{"from": None, "to": None, "count": 1}]},
        ):
            with self.subTest(change), self.assertRaises(Damaged):
                path.write_bytes(checked(manifest | change))
                load(self.folder)

    # ANCHOR: files_merged_away
    def test_files_merged_away(self):
        """The files disappear while a question reads them. It must not mix two states."""
        rows = some_rows(30)
        old = write_folder(self.folder, rows, per_file=10)
        asked = []

        def question(s: Snapshot) -> list[Row]:
            asked.append(s.version)
            parts = s.scan(*FOREVER, ["entry"])
            found = next(parts).columns["entry"].tolist()
            if s.version == 1:
                write_folder(self.folder, rows, version=2)
                for name in old[1:]:  # Windows wouldn't delete the first one, which is open
                    (self.folder / name).unlink()
            return found + [n for part in parts for n in part.columns["entry"].tolist()]

        self.assertEqual(ask(self.folder, question), [r.entry for r in rows])
        self.assertEqual(asked, [1, 2])
        (self.folder / old[0]).unlink()  # nobody has it open any more
    # ANCHOR_END: files_merged_away

    def test_a_file_that_is_really_gone(self):
        (self.folder / write_folder(self.folder, some_rows(1))[0]).unlink()
        asked = []
        with self.assertRaises(FileNotFoundError):
            ask(self.folder, lambda s: asked.append(1) or rows_of(s))
        self.assertEqual(len(asked), 2)


if __name__ == "__main__":
    unittest.main()
