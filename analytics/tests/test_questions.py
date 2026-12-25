"""The three questions, against a slow calculation that anybody can check by reading it."""

import math
import random
import unittest
import uuid
from unittest import mock
from zoneinfo import ZoneInfo

import numpy as np

from analytics import questions
from analytics.files import load
from analytics.questions import TooMuch, busiest, flow, sizes, total
from analytics.windows import MINUTE, edges
from tests.test_files import DAY, FolderTest
from tests.writer import Row, write_folder

HOUR = 60 * MINUTE


def plain_flow(rows: list[Row], currency: str, cuts: list[int]) -> list[dict]:
    windows = []
    for start, end in zip(cuts, cuts[1:]):
        inside = [r for r in rows if start <= r.time < end and r.currency == currency]
        paid = [-r.amount for r in inside if r.kind == "transfer" and r.amount < 0]
        got = [r.amount for r in inside if r.kind == "deposit" and r.amount > 0]
        windows.append({"start": start, "transfers": len(paid), "moved": sum(paid), "deposits": len(got), "deposited": sum(got)})
    return windows


def plain_sizes(rows: list[Row], currency: str, start: int, end: int) -> dict:
    found = sorted(-r.amount for r in rows if start <= r.time < end and r.currency == currency and r.kind == "transfer" and r.amount < 0)

    def percentile(percent: int) -> int | None:
        """The first one at which at least so many percent of all are reached, which is how PostgreSQL defines it."""
        return next((size for n, size in enumerate(found, 1) if 100 * n >= percent * len(found)), None)

    return {"count": len(found), "min": min(found, default=None), "median": percentile(50), "p90": percentile(90), "p99": percentile(99),
            "max": max(found, default=None)}


def plain_busiest(rows: list[Row], currency: str, start: int, end: int, by: str, limit: int) -> list[dict]:
    accounts: dict[str, dict] = {}
    for r in rows:
        if start <= r.time < end and r.currency == currency:
            name = str(uuid.UUID(bytes=r.account))
            a = accounts.setdefault(name, {"account": name, "transfers": 0, "sent": 0, "received": 0})
            a["transfers"] += r.kind == "transfer"
            a["sent"] += max(-r.amount, 0)
            a["received"] += max(r.amount, 0)
    return sorted((a for a in accounts.values() if a[by]), key=lambda a: (-a[by], a["account"]))[:limit]


def random_rows(rng: random.Random) -> list[Row]:
    """Few times, accounts and small amounts, so that much is equal, and sometimes amounts at the limits."""
    apart, largest = rng.choice([1, 20 * MINUTE, HOUR]), rng.choice([3, 1000, 2**32, 2**63 - 1])
    accounts = [rng.choice([rng.randbytes(16), rng.randbytes(8) + bytes(8), bytes(15) + rng.randbytes(1)])
                for _ in range(rng.randint(1, 12))]
    rows = []
    for n in range(rng.randint(1, 150)):
        kind, amount = rng.choice(["transfer", "transfer", "deposit"]), rng.randint(1, largest)
        if kind == "transfer" and rng.random() < 0.5:
            amount = -amount - (amount == 2**63 - 1)
        rows.append(Row(DAY + apart * rng.randrange(60), n + 1, 0, amount, rng.choice(accounts), rng.choice(accounts), kind,
                        rng.choice(["INR", "INR", "USD"])))
    return rows


class QuestionsTest(FolderTest):
    def test_against_plain_python(self):
        for seed in range(120):
            rng = random.Random(seed)
            rows = random_rows(rng)
            folder = self.folder / str(seed)
            write_folder(folder, rows, per_file=rng.choice([7, 40, 1000]), per_block=rng.choice([1, 5, 30, 1000]))
            s = load(folder)
            times = [r.time for r in rows]
            for _ in range(4):
                # Often exactly at a row's time: that's where a wrong < or <= shows.
                start = rng.choice(times) + rng.choice([0, 0, 1, -1, -HOUR])
                end = max(rng.choice(times) + rng.choice([0, 0, 1, -1, HOUR]), start + 1)
                currency = rng.choice(["INR", "USD", "XXX"])
                cuts = edges(start, end, rng.choice(["hour", "day"]), ZoneInfo(rng.choice(["UTC", "Asia/Kolkata"])))
                if end - start < 90:
                    cuts = list(range(start, end + 1))
                by, limit = rng.choice(["transfers", "sent", "received"]), rng.randint(1, 8)
                with self.subTest(seed=seed, start=start, end=end, currency=currency, by=by, limit=limit):
                    self.assertEqual(flow(s, currency, cuts), plain_flow(rows, currency, cuts))
                    self.assertEqual(sizes(s, currency, start, end), plain_sizes(rows, currency, start, end))
                    with mock.patch.object(questions, "MOST_WAITING", rng.choice([0, 5, 1000])):
                        self.assertEqual(busiest(s, currency, start, end, by, limit), plain_busiest(rows, currency, start, end, by, limit))

    def test_sums_beyond_64_bits(self):
        for amounts in ([2**63 - 1] * 5, [-(2**63)] * 5, [-(2**63), 2**63 - 1, -1], [2**32, -(2**32), 2**32 - 1], []):
            self.assertEqual(total(np.array(amounts, np.int64)), sum(amounts))
        a, b = bytes(15) + b"\1", bytes(15) + b"\2"
        rows = [Row(DAY + n, n + 1, 0, amount, account, a, kind, "INR") for n, (amount, account, kind) in enumerate(
            [(-(2**63), a, "transfer")] * 3 + [(2**63 - 1, b, "transfer")] * 3 + [(2**63 - 1, b, "deposit")] * 2)]
        write_folder(self.folder, rows, per_file=3)
        s = load(self.folder)
        self.assertEqual(flow(s, "INR", [DAY, DAY + 100]),
                         [{"start": DAY, "transfers": 3, "moved": 3 * 2**63, "deposits": 2, "deposited": 2 * (2**63 - 1)}])
        self.assertEqual(sizes(s, "INR", DAY, DAY + 100),
                         {"count": 3, "min": 2**63, "median": 2**63, "p90": 2**63, "p99": 2**63, "max": 2**63})
        self.assertEqual(busiest(s, "INR", DAY, DAY + 100, "sent", 9),
                         [{"account": str(uuid.UUID(bytes=a)), "transfers": 3, "sent": 3 * 2**63, "received": 0}])
        self.assertEqual(busiest(s, "INR", DAY, DAY + 100, "received", 9),
                         [{"account": str(uuid.UUID(bytes=b)), "transfers": 3, "sent": 0, "received": 5 * (2**63 - 1)}])

    def test_percentiles(self):
        """The rank is rounded up, whatever the number of transfers."""
        for count in [*range(1, 31), 99, 100, 101, 199, 200, 201]:
            rows = [Row(DAY, n, 0, -n, bytes(16), bytes(16), "transfer", "INR") for n in range(1, count + 1)]
            write_folder(self.folder, rows, version=count)
            self.assertEqual(sizes(load(self.folder), "INR", DAY, DAY + 1),
                             {"count": count, "min": 1, "median": math.ceil(count / 2), "p90": -(-9 * count // 10),
                              "p99": -(-99 * count // 100), "max": count})

    def test_nothing_there(self):
        write_folder(self.folder, [Row(DAY, 1, 0, -5, bytes(16), bytes(16), "transfer", "INR")])
        s = load(self.folder)
        for currency, start in ("XXX", DAY), ("INR", DAY + 1), ("INR", DAY - 100):
            end = start + 100
            self.assertEqual(flow(s, currency, [start, start + 50, end]), [
                {"start": at, "transfers": 0, "moved": 0, "deposits": 0, "deposited": 0} for at in (start, start + 50)])
            self.assertEqual(sizes(s, currency, start, end),
                             {"count": 0, "min": None, "median": None, "p90": None, "p99": None, "max": None})
            self.assertEqual(busiest(s, currency, start, end, "sent", 5), [])

    def test_too_much(self):
        write_folder(self.folder, [Row(DAY, n, 0, -5, bytes(16), bytes(16), "transfer", "INR") for n in range(10)], per_file=4)
        with mock.patch.object(questions, "MOST_SIZES", 10):
            self.assertEqual(sizes(load(self.folder), "INR", DAY, DAY + 1)["count"], 10)
        with mock.patch.object(questions, "MOST_SIZES", 9), self.assertRaises(TooMuch):
            sizes(load(self.folder), "INR", DAY, DAY + 1)


if __name__ == "__main__":
    unittest.main()
