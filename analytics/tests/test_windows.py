"""Minutes, hours and days in time zones, also where clocks change."""

import random
import unittest
from datetime import UTC, datetime, timedelta
from zoneinfo import ZoneInfo

from analytics.windows import EPOCH, MINUTE, edges
from tests.writer import micros

HOUR = 60 * MINUTE
NEW_YORK, KOLKATA, LORD_HOWE = ZoneInfo("America/New_York"), ZoneInfo("Asia/Kolkata"), ZoneInfo("Australia/Lord_Howe")


def lengths(found: list[int], unit: int) -> list[float]:
    return [(b - a) / unit for a, b in zip(found, found[1:])]


def walk(start: int, end: int, step: str, zone: ZoneInfo) -> list[int]:
    """Looks at a clock every minute, and reads it as text."""
    found, before = [], None
    at = start
    while at < end:
        clock = (EPOCH + timedelta(microseconds=at)).astimezone(zone).isoformat()  # 2026-11-01T01:30:00-04:00
        now = {"minute": clock[:16] + clock[-6:], "hour": clock[:13] + clock[-6:], "day": clock[:10]}[step]
        if now != before:
            found.append(at)
        before = now
        at += MINUTE - at % MINUTE
    return [*found, end]


class EdgesTest(unittest.TestCase):
    def test_cut_off(self):
        start, end = micros("2026-12-24T10:20:30.5Z"), micros("2026-12-24T12:00:01Z")
        self.assertEqual(edges(start, end, "hour", ZoneInfo("UTC")),
                         [start, micros("2026-12-24T11:00Z"), micros("2026-12-24T12:00Z"), end])
        self.assertEqual(edges(start, start + MINUTE, "minute", KOLKATA), [start, micros("2026-12-24T10:21Z"), start + MINUTE])
        self.assertEqual(edges(start, start + 1, "day", KOLKATA), [start, start + 1])
        whole = micros("2026-12-24T10:00Z")
        self.assertEqual(edges(whole, whole + 2 * HOUR, "hour", ZoneInfo("UTC")), [whole, whole + HOUR, whole + 2 * HOUR])

    def test_a_day_in_india(self):
        self.assertEqual(edges(micros("2026-12-23T18:30Z"), micros("2026-12-25T18:30Z"), "day", KOLKATA),
                         [micros("2026-12-23T18:30Z"), micros("2026-12-24T18:30Z"), micros("2026-12-25T18:30Z")])
        self.assertEqual(edges(micros("2026-12-24T18:00Z"), micros("2026-12-24T19:00Z"), "hour", KOLKATA),
                         [micros("2026-12-24T18:00Z"), micros("2026-12-24T18:30Z"), micros("2026-12-24T19:00Z")])

    def test_clock_changes(self):
        def day(date, zone, step):
            first = datetime.fromisoformat(date).replace(tzinfo=zone)
            both = ((t.astimezone(UTC) - EPOCH) // timedelta(microseconds=1) for t in (first, first + timedelta(days=1)))
            return edges(*both, step, zone)

        self.assertEqual(lengths(day("2026-03-08", NEW_YORK, "day"), HOUR), [23])
        self.assertEqual(lengths(day("2026-11-01", NEW_YORK, "day"), HOUR), [25])
        self.assertEqual(lengths(day("2026-03-08", NEW_YORK, "hour"), HOUR), [1] * 23)
        self.assertEqual(lengths(day("2026-11-01", NEW_YORK, "hour"), HOUR), [1] * 25)
        # 30 minutes in Lord Howe. From 2:00 to 2:30: the hour from 2 to 3 is short. From 2:00 back to 1:30: half an hour comes twice.
        self.assertEqual(lengths(day("2026-10-04", LORD_HOWE, "day"), HOUR), [23.5])
        self.assertEqual(lengths(day("2026-04-05", LORD_HOWE, "day"), HOUR), [24.5])
        self.assertEqual(lengths(day("2026-10-04", LORD_HOWE, "hour"), HOUR), [1, 1, 0.5] + [1] * 21)
        self.assertEqual(lengths(day("2026-04-05", LORD_HOWE, "hour"), HOUR), [1, 1, 0.5] + [1] * 22)

    def test_against_a_walk(self):
        rng = random.Random(8)
        # The others begin their days in odd ways: Cairo's clocks change at midnight, Kathmandu is 5:45 ahead.
        for name in "America/New_York", "Asia/Kolkata", "Australia/Lord_Howe", "Africa/Cairo", "Asia/Kathmandu", "UTC":
            for change in "2026-03-08", "2026-04-05", "2026-04-24", "2026-10-04", "2026-10-29", "2026-11-01":
                for step in "minute", "hour", "day":
                    start = micros(change + "T00:00Z") - rng.randrange(36 * HOUR)
                    end = start + rng.randrange(1, 90 * HOUR)
                    with self.subTest(zone=name, start=start, end=end, step=step):
                        self.assertEqual(edges(start, end, step, ZoneInfo(name)), walk(start, end, step, ZoneInfo(name)))

    def test_before_1970(self):
        self.assertEqual(edges(-90 * MINUTE, 30 * MINUTE, "hour", ZoneInfo("UTC")), [-90 * MINUTE, -HOUR, 0, 30 * MINUTE])


if __name__ == "__main__":
    unittest.main()
