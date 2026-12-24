"""Every change of a lane or an endpoint. Time doesn't pass here: the rows are moved into the past."""

import asyncio
import json
import random
import time
from unittest import mock

import psycopg

from tests.helpers import SelectorLoopTestCase, test_url
from webhooks import db, lanes
from webhooks.model import Result

HOUR, DAY = 3600, 24 * 3600
OK, BAD, GONE = Result(True, 200, None, 20), Result(False, 500, "answered 500", 20), Result(False, 410, "answered 410", 20)


def account(n: int) -> str:
    return f"01900000-0000-7000-8000-{n:012d}"


class LanesCase(SelectorLoopTestCase):
    async def asyncSetUp(self):
        asyncio.get_running_loop().set_debug(False)  # unittest turns it on, and it's slow
        # Not waiting for the disk makes these thousands of small transactions several times faster. What's committed is seen all the same.
        self.pool = await db.connect(test_url(self) + "%20-csynchronous_commit%3Doff", max_size=5)
        self.addAsyncCleanup(self.pool.close)
        await db.migrate(self.pool)
        self.entry = 0

    async def sql(self, sql: str, *args) -> list[tuple]:
        async with self.pool.connection() as conn:
            cur = await conn.execute(sql, args)
            return await cur.fetchall() if cur.description else []

    async def one(self, sql: str, *args):
        return (await self.sql(sql, *args))[0][0]

    async def endpoint(self, quick_calls: int = 10, slow: bool = False) -> str:
        return await self.one(
            "insert into endpoints (url, quick_calls, slow) values ('https://a.example/', %s, %s) returning id::text", quick_calls, slow
        )

    async def news(self, endpoint: str, account: str, n: int = 1) -> list[int]:
        """n new events at the end of a lane."""
        entries = list(range(self.entry + 1, self.entry + n + 1))
        self.entry += n
        async with self.pool.connection() as conn, conn.cursor() as cur:
            await cur.executemany(
                "insert into events (entry, account, previous, body, released_at) values (%s, %s, %s, %s, now())",
                [(e, account, e - 1, json.dumps({"entry": e, "account": account, "time": "2026-12-22T10:00:00Z"})) for e in entries],
            )
            await lanes.add(conn, endpoint, account, entries)
        return entries

    # ANCHOR: later
    async def later(self, seconds: float) -> None:
        """Moves everything into the past, which is the same as time passing."""
        async with self.pool.connection() as conn:
            for table, columns in {
                "endpoints": "old_secret_until next_ping_at last_accepted_at recovered_at state_since created_at deleted_until last_ping_at slow_until replayed_at",
                "lanes": "next_at leased_until",
                "deliveries": "first_attempt_at finished_at created_at",
                "attempts": "at",
                "events": "arrived_at released_at",
            }.items():
                moved = ", ".join(f"{c} = {c} - make_interval(secs => %(s)s)" for c in columns.split())
                await conn.execute(f"update {table} set {moved}", {"s": seconds})
    # ANCHOR_END: later

    async def claim(self, limit: int = 100, busy: dict | None = None, room: str = "quick"):
        return await lanes.claim(self.pool, room, limit, busy or {})

    async def state(self, endpoint: str) -> str:
        return await self.one("select state from endpoints where id = %s", endpoint)

    async def ping(self, result: Result, room: str = "quick") -> bool:
        """Sends the ping that is due. False if none is."""
        pings = await lanes.due_pings(self.pool, room, 10)
        for ping in pings:
            await lanes.report_ping(self.pool, ping, result)
        return bool(pings)

    async def run_for(self, seconds: float, news: Result, ping: Result, bad: Result | None = None, bad_entry: int = 0) -> list[int]:
        """Does what deliverers do, for a while. Returns the accepted entries. bad is the answer for bad_entry only."""
        accepted, until = [], seconds
        while True:
            for c in await self.claim():
                result = bad if bad and c.entry == bad_entry else news
                await lanes.report(self.pool, c, result)
                if result.ok:
                    accepted.append(c.entry)
            await self.ping(ping)
            if until <= 0:
                return accepted
            wait = await self.one(
                """select extract(epoch from min(at) - now())::float from (
                       select next_at from lanes l join endpoints e on e.id = l.endpoint_id where e.state = 'active'
                       union all select next_ping_at from endpoints) t (at)"""
            )
            if wait is None:
                return accepted
            wait = min(until, max(wait, 0) + 0.01)
            until -= wait
            await self.later(wait)


class ClaimTest(LanesCase):
    async def test_oldest_of_each_lane_only(self):
        e = await self.endpoint()
        a, b = await self.news(e, account(1), 3), await self.news(e, account(2), 2)
        claims = await self.claim()
        self.assertEqual({c.account: c.entry for c in claims}, {account(1): a[0], account(2): b[0]})
        c = claims[0]
        self.assertEqual((c.endpoint_id, c.url, c.versions, c.time, c.replay, c.left), (e, "https://a.example/", [1], "2026-12-22T10:00:00Z", False, 30))
        self.assertEqual(json.loads(c.body)["entry"], c.entry)
        self.assertEqual(await self.claim(), [], "leased")
        await self.later(31)
        self.assertEqual({c.entry for c in await self.claim()}, {a[0], b[0]}, "the leases ended")

    async def test_only_active_and_due(self):
        for state, due in (("paused", "0"), ("disabled", "0"), ("active", "1 minute")):
            e = await self.endpoint()
            await self.news(e, account(1))
            await self.sql("update endpoints set state = %s where id = %s", state, e)
            await self.sql("update lanes set next_at = now() + %s::interval where endpoint_id = %s", due, e)
        self.assertEqual(await self.claim(), [])

    async def test_places(self):
        quick, slow, new = await self.endpoint(), await self.endpoint(slow=True, quick_calls=0), await self.endpoint(quick_calls=0)
        for e in (quick, slow, new):
            for n in range(6):
                await self.news(e, account(n))
        got = [c.endpoint_id for c in await self.claim()]
        self.assertEqual((got.count(quick), got.count(new), len(got)), (4, 1, 5))
        self.assertEqual([c.endpoint_id for c in await self.claim(room="slow")], [slow] * 4)
        await self.later(31)
        got = [c.endpoint_id for c in await self.claim(busy={quick: 3, new: 1})]
        self.assertEqual(got, [quick], "calls on their way count")

    async def test_both_secrets_during_a_rotation(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        await self.sql("update endpoints set secret_version = 3, old_secret_until = now() + interval '1 day'")
        self.assertEqual((await self.claim())[0].versions, [3, 2])
        await self.later(DAY + 1)
        self.assertEqual((await self.claim())[0].versions, [3])

    async def crowd(self, lanes_: int, endpoints: int = 0) -> str:
        """An endpoint with many lanes that have been due for long, and others with nothing."""
        big = await self.endpoint()
        async with self.pool.connection() as conn:
            for sql, args in (
                ("insert into events (entry, account, previous, body, released_at) select n, lpad(n::text, 32, '0')::uuid, 0, '{}', now() from generate_series(1000, 999 + %s) n", (lanes_,)),
                ("insert into lanes (endpoint_id, account, next_at) select %s, account, now() - interval '1 hour' from events", (big,)),
                ("insert into deliveries (endpoint_id, account, entry) select %s, account, entry from events", (big,)),
                ("insert into endpoints (url, quick_calls) select 'https://b.example/', 10 from generate_series(1, %s)", (endpoints,)),
            ):
                await conn.execute(sql, args)
        return big

    async def test_a_crowd_hides_nobody(self):
        big = await self.crowd(300)
        small = await self.endpoint()
        await self.news(small, account(1))
        self.assertEqual([c.endpoint_id for c in await self.claim(limit=1, busy={big: 1})], [small], "the first call comes before the second")
        got = await self.claim(limit=5, busy={small: 1})
        self.assertEqual({c.endpoint_id for c in got}, {big})
        self.assertEqual(len(got), 4)

    async def test_quick_with_100_000_due_lanes(self):
        big = await self.crowd(100_000, endpoints=1000)
        async with self.pool.connection() as conn:
            await conn.set_autocommit(True)
            await conn.execute("analyze lanes, deliveries, endpoints, events")
            await conn.set_autocommit(False)
        times = []
        for _ in range(20):
            start = time.perf_counter()
            self.assertEqual({c.endpoint_id for c in await self.claim()}, {big})
            times.append(time.perf_counter() - start)
        # Looking at every due lane takes many times longer. The limit is wide, because other tests may be running.
        self.assertLess(sorted(times)[10], 0.1)
        print(f"\nclaim with 100,000 due lanes and 1,001 endpoints: median {sorted(times)[10] * 1000:.1f} ms")

    async def test_locked_lanes_are_skipped(self):
        e = await self.endpoint()
        first, second = await self.news(e, account(1), 2)
        async with self.pool.connection() as other:
            await other.execute("select 1 from lanes for update")
            self.assertEqual(await asyncio.wait_for(self.claim(), 5), [], "skipped, not waited for")
            await other.execute("update deliveries set state = 'delivered' where entry = %s", (first,))
        self.assertEqual([c.entry for c in await self.claim()], [second])

    async def test_claims_at_once_never_share_a_lane(self):
        for _ in range(5):
            e = await self.endpoint()
            for n in range(4):
                await self.news(e, account(n))
        for _ in range(30):  # they must overlap in just the wrong way
            got = [c for some in await asyncio.gather(*(self.claim() for _ in range(5))) for c in some]
            got += await self.claim()
            self.assertEqual((len(got), len({(c.endpoint_id, c.account) for c in got})), (20, 20))
            await self.later(31)

    async def test_another_deliverer_gets_the_other_lanes(self):
        """The lanes that somebody is at work on don't use up the places of those behind them."""
        e = await self.endpoint()
        for n in range(6):
            await self.news(e, account(n))
        self.assertEqual([len(await self.claim()) for _ in range(3)], [4, 2, 0])

    async def test_a_due_lane_with_nothing_in_it(self):
        await self.news(await self.endpoint(), account(1))
        await self.sql("delete from deliveries")
        self.assertEqual(await self.claim(), [])
        self.assertEqual(await self.sql("select next_at, leased_until from lanes"), [(None, None)])


class ReportTest(LanesCase):
    async def test_accepted(self):
        e = await self.endpoint()
        first, second = await self.news(e, account(1), 2)
        await self.sql("update endpoints set failures = 3, last_accepted_at = now() - interval '1 day'")
        (c,) = await self.claim()
        self.assertTrue(await lanes.report(self.pool, c, OK))
        self.assertFalse(await lanes.report(self.pool, c, BAD), "only once")
        self.assertEqual(await self.sql("select failures, last_accepted_at > now() - interval '1 minute' from endpoints"), [(0, True)])
        self.assertEqual(await self.sql("select status, error, milliseconds from attempts"), [(200, None, 20)])
        (c,) = await self.claim()
        self.assertEqual(c.entry, second, "the next one is due at once")
        await lanes.report(self.pool, c, OK)
        self.assertEqual(await self.sql("select next_at, leased_until, token from lanes"), [(None, None, None)])
        self.assertEqual(await self.sql("select state, attempts, finished_at is not null from deliveries"), [("delivered", 1, True)] * 2)

    async def test_failed(self):
        e = await self.endpoint()
        first, _ = await self.news(e, account(1), 2)
        for n in range(1, 4):
            (c,) = await self.claim()
            self.assertEqual(c.entry, first, "the next one waits")
            await lanes.report(self.pool, c, BAD)
            wait = await self.one("select extract(epoch from next_at - now())::float from lanes")
            self.assertTrue(5 * 2 ** (n - 1) - 1 < wait <= 10 * 2 ** (n - 1), wait)
            self.assertEqual(await self.claim(), [])
            await self.later(wait)
        self.assertEqual(await self.sql("select attempts, state, first_attempt_at < now() - interval '10 seconds' from deliveries order by id limit 1"), [(3, "pending", True)])
        self.assertEqual(await self.one("select count(*) from attempts where status = 500 and error = 'answered 500'"), 3)
        self.assertEqual(await self.one("select failures from endpoints"), 3)

    async def test_pauses(self):
        for base, low, high in ((5, 5, 10), (40, 40, 80), (5 * 2**5000, 1.5 * HOUR, 3 * HOUR)):
            got = [lanes.pause_after(base, None) for _ in range(300)]
            self.assertTrue(low <= min(got) < max(got) <= high)
            self.assertGreater(max(got) - min(got), (high - low) / 2, "spread out")
        self.assertEqual(lanes.pause_after(5, 600), 600, "Retry-After")
        self.assertEqual(lanes.pause_after(5, 1e9), 3 * HOUR)
        self.assertGreaterEqual(lanes.pause_after(5, 1), 5, "coming sooner than we would isn't ours to give")

    async def test_retry_after_is_used(self):
        await self.news(await self.endpoint(), account(1))
        (c,) = await self.claim()
        await lanes.report(self.pool, c, Result(False, 503, "answered 503", 20, retry_after=600))
        self.assertAlmostEqual(await self.one("select extract(epoch from next_at - now())::float from lanes"), 600, delta=5)

    async def test_a_lost_lease_changes_nothing(self):
        e = await self.endpoint()
        await self.news(e, account(1), 2)
        (frozen,) = await self.claim()
        await self.later(31)
        (c,) = await self.claim()
        before = [await self.sql(f"select * from {t}") for t in ("endpoints", "lanes", "deliveries", "attempts")]
        for result in (OK, BAD, GONE):
            self.assertFalse(await lanes.report(self.pool, frozen, result))
        self.assertEqual(before, [await self.sql(f"select * from {t}") for t in ("endpoints", "lanes", "deliveries", "attempts")])
        self.assertTrue(await lanes.report(self.pool, c, OK))

    async def test_deleted_during_a_call(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        (c,) = await self.claim()
        await self.sql("delete from endpoints")
        self.assertFalse(await lanes.report(self.pool, c, OK))

    async def test_delivery_cleaned_up_during_a_call(self):
        await self.news(await self.endpoint(), account(1), 2)
        for result in (OK, BAD):
            (c,) = await self.claim()
            await self.sql("delete from deliveries where id = %s", c.delivery_id)
            self.assertTrue(await lanes.report(self.pool, c, result))
        self.assertEqual(await self.one("select next_at from lanes"), None)

    async def test_disabled_and_enabled_during_a_call(self):
        e = await self.endpoint()
        await self.news(e, account(1), 2)
        await self.news(e, account(2))
        one, two = await self.claim()
        await self.later(5)
        async with self.pool.connection() as conn:
            await lanes.disable(conn, e, "by the customer")
        await lanes.report(self.pool, one, OK)
        self.assertEqual(await self.sql("select state, reason from endpoints"), [("disabled", "by the customer")])
        self.assertEqual(await self.one("select count(*) from deliveries where state = 'delivered'"), 1, "it did arrive")
        self.assertEqual(await self.claim(), [])
        async with self.pool.connection() as conn:
            await lanes.enable(conn, e)
        await lanes.report(self.pool, two, GONE)
        self.assertEqual(await self.state(e), "paused", "the 410 is from before it was enabled")

    async def test_410(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        (c,) = await self.claim()
        await lanes.report(self.pool, c, GONE)
        self.assertEqual(await self.sql("select state, next_ping_at from endpoints"), [("disabled", None)])
        self.assertEqual(await self.one("select state from deliveries"), "pending", "nothing is given up")

    async def test_a_new_endpoint_has_to_show_that_its_quick(self):
        e = await self.one("insert into endpoints (url) values ('https://a.example/') returning id::text")
        for n in range(3):
            await self.news(e, account(n))
        self.assertEqual(await self.claim(), [])
        (c, *_) = await self.claim(room="slow", limit=1)
        await lanes.report(self.pool, c, Result(True, 200, None, 10))
        self.assertEqual(len(await self.claim()), 2)

    async def test_each_time_it_gets_harder_to_come_back(self):
        """Ten quick answers, then hanging in the quick room, then ten quick ones again: every answer accepted, and a place taken each time."""
        e = await self.endpoint()
        for n in range(90):
            await self.news(e, account(n))

        async def answers(room: str, n: int, milliseconds: int):
            for _ in range(n):
                c = (await self.claim(limit=1, room=room))[0]
                await lanes.report(self.pool, c, Result(True, 200, None, milliseconds))

        for minutes in (1, 2, 4, 8):
            await answers("quick", 1, 14_000)
            await answers("slow", 12, 10)
            self.assertEqual(await self.claim(), [], "ten quick answers aren't enough")
            left = await self.one("select extract(epoch from slow_until - now())::float / 60 from endpoints")
            self.assertAlmostEqual(left, minutes, delta=0.2)
            await self.sql("update endpoints set slow_until = now() - interval '1 second' returning 1")
            await answers("slow", 1, 10)
        await self.sql("update endpoints set slow_until = now() - interval '2 days' returning 1")  # a good day, and it's forgotten
        await answers("quick", 1, 14_000)
        self.assertLess(await self.one("select extract(epoch from slow_until - now())::float / 60 from endpoints"), 1.1)

    async def test_enabling_sends_one_ping_a_minute(self):
        e = await self.endpoint()
        async with self.pool.connection() as conn:
            await lanes.disable(conn, e, "x")
            await lanes.enable(conn, e)
        self.assertTrue(await self.ping(GONE))
        async with self.pool.connection() as conn:
            await lanes.enable(conn, e)
        self.assertFalse(await self.ping(GONE))
        await self.sql("update endpoints set next_ping_at = next_ping_at - interval '1 minute' returning 1")
        self.assertTrue(await self.ping(GONE))

    async def test_rooms(self):
        e = await self.endpoint(quick_calls=0)
        for n in range(30):
            await self.news(e, account(n))

        async def call(room: str, milliseconds: int):
            c = (await self.claim(limit=1, room=room))[0]
            await lanes.report(self.pool, c, Result(True, 200, None, milliseconds))

        await call("quick", 2000)
        await call("quick", 2001)
        self.assertEqual(await self.claim(), [], "one slow answer is enough")
        await self.sql("update endpoints set slow_until = now() - interval '1 second' returning 1")
        for _ in range(9):
            await call("slow", 10)
        await call("slow", 3000)
        for _ in range(10):
            await call("slow", 10)
        self.assertEqual(await self.claim(room="slow"), [])
        self.assertEqual(len(await self.claim()), 4)


class SameMomentTest(LanesCase):
    """An event arrives at the very moment when its lane's last delivery is reported."""

    async def blocked(self) -> None:
        for _ in range(200):
            if await self.one("select count(*) from pg_stat_activity where wait_event_type = 'Lock' and pid in (select pid from pg_locks where not granted) and query like '%%lanes%%'"):
                return
            await asyncio.sleep(0.02)
        self.fail("nobody waited")

    # ANCHOR: added_first
    async def test_added_first(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        (c,) = await self.claim()
        await self.sql("insert into events (entry, account, previous, body) values (100, %s, 1, '{}')", account(1))
        async with self.pool.connection() as conn:
            await lanes.add(conn, e, account(1), [100])
            reporting = asyncio.create_task(lanes.report(self.pool, c, OK))
            await self.blocked()  # the report has started, and doesn't know the new delivery yet
        self.assertTrue(await reporting)
        self.assertEqual([c.entry for c in await self.claim()], [100])
    # ANCHOR_END: added_first

    async def test_reported_first(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        (c,) = await self.claim()
        await self.sql("insert into events (entry, account, previous, body) values (100, %s, 1, '{}')", account(1))
        go_on, reported, go = lanes._go_on, asyncio.Event(), asyncio.Event()

        async def slowly(*args):
            await go_on(*args)
            reported.set()
            await go.wait()  # before the commit

        async def add():
            async with self.pool.connection() as conn:
                await lanes.add(conn, e, account(1), [100])

        with mock.patch.object(lanes, "_go_on", slowly):
            reporting = asyncio.create_task(lanes.report(self.pool, c, OK))
            await reported.wait()
            adding = asyncio.create_task(add())
            await self.blocked()
            go.set()
            await asyncio.gather(reporting, adding)
        self.assertEqual([c.entry for c in await self.claim()], [100])

    async def test_many_times(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        for _ in range(100):
            (c,) = await self.claim()
            _, ok = await asyncio.gather(self.news(e, account(1)), lanes.report(self.pool, c, OK))
            self.assertTrue(ok)

    async def test_failures_counted_together(self):
        e = await self.endpoint()
        for n in range(4):
            await self.news(e, account(n))
        for _ in range(20):
            await self.sql("update endpoints set failures = 1, state = 'active'")
            await self.sql("update lanes set next_at = now()")
            await asyncio.gather(*(lanes.report(self.pool, c, BAD) for c in await self.claim()))
            self.assertEqual(await self.sql("select failures, state from endpoints"), [(5, "paused")])


class PingTest(LanesCase):
    async def paused(self) -> str:
        """An endpoint with one event that has just failed five times."""
        e = await self.endpoint()
        await self.news(e, account(1), 2)
        while await self.state(e) == "active":
            for c in await self.claim():
                await lanes.report(self.pool, c, BAD)
            await self.later(200)
        self.assertEqual(await self.sql("select failures, reason from endpoints"), [(5, "5 calls in a row failed, the last one with: answered 500")])
        self.assertEqual(await self.claim(), [])
        return e

    async def test_accepted_ping_ends_the_pause(self):
        e = await self.paused()
        pings = await asyncio.gather(*(lanes.due_pings(self.pool, "quick", 5) for _ in range(5)))
        (ping,) = [p for some in pings for p in some]  # only one of the five got it
        self.assertEqual((ping.endpoint_id, ping.versions), (e, [1]))
        await self.sql("update endpoints set next_ping_at = now()")
        async with self.pool.connection() as conn:  # as if another deliverer were just taking it
            await conn.execute("select 1 from endpoints for no key update")
            self.assertEqual(await asyncio.wait_for(lanes.due_pings(self.pool, "quick", 5), 5), [])
        await self.sql("update endpoints set next_ping_at = now() + interval '30 seconds'")
        await lanes.report_ping(self.pool, ping, OK)
        self.assertEqual(await self.sql("select state, reason, failures, next_ping_at from endpoints"), [("active", None, 0, None)])
        self.assertEqual(len(await self.claim()), 1)

    async def test_growing_pauses(self):
        await self.paused()
        with mock.patch.object(random, "uniform", lambda low, high: low):
            waits = []
            for _ in range(15):
                self.assertTrue(await self.ping(BAD))
                self.assertFalse(await self.ping(BAD), "not due yet")
                waits.append(round(await self.one("select extract(epoch from next_ping_at - now())::float from endpoints")))
                await self.later(waits[-1] + 1)
        self.assertEqual(waits, sorted(waits))
        self.assertAlmostEqual(waits[-1], 1.5 * HOUR, delta=2)

    async def test_late_and_old_reports(self):
        e = await self.paused()
        (old,) = await lanes.due_pings(self.pool, "quick", 5)
        await self.later(31)  # its deliverer died, or is frozen
        await lanes.report_ping(self.pool, old, OK)
        self.assertEqual(await self.state(e), "paused", "too late")
        (new,) = await lanes.due_pings(self.pool, "quick", 5)
        await lanes.report_ping(self.pool, old, OK)
        self.assertEqual(await self.state(e), "paused", "somebody else has sent another one")
        async with self.pool.connection() as conn:
            await lanes.disable(conn, e, "by the customer")
        await lanes.report_ping(self.pool, new, OK)
        self.assertEqual(await self.state(e), "disabled")
        async with self.pool.connection() as conn:
            await lanes.enable(conn, e)
        await lanes.report_ping(self.pool, new, OK)
        self.assertEqual(await self.state(e), "paused", "enabling asks again")
        await self.later(60)
        self.assertTrue(await self.ping(OK))
        self.assertEqual(await self.state(e), "active")

    async def test_410_to_a_ping(self):
        e = await self.paused()
        await self.ping(GONE)
        self.assertEqual(await self.state(e), "disabled")

    async def test_slow_room(self):
        e = await self.paused()
        await self.sql("update endpoints set slow = true")
        self.assertFalse(await self.ping(OK))
        self.assertTrue(await self.ping(OK, room="slow"))
        self.assertEqual(await self.state(e), "active")


class ThreeDaysTest(LanesCase):
    async def test_dead_server(self):
        """Disabled after three days, nothing given up, and everything is sent in order when it's back."""
        e = await self.endpoint()
        entries = await self.news(e, account(1), 3)
        self.assertEqual(await self.run_for(2.9 * DAY, BAD, BAD), [])
        self.assertEqual(await self.state(e), "paused")
        await self.run_for(0.3 * DAY, BAD, BAD)
        self.assertEqual(await self.state(e), "disabled")
        self.assertEqual(await self.one("select reason from endpoints"), "nothing was accepted for three days, the last ping failed with: answered 500")
        await self.later(10 * DAY)
        async with self.pool.connection() as conn:
            await lanes.enable(conn, e)
        await self.ping(BAD)
        self.assertEqual(await self.state(e), "paused", "enabling gives it another three days")
        self.assertEqual(await self.run_for(HOUR, OK, OK), entries)
        self.assertEqual(await self.one("select count(*) from deliveries where state = 'given_up'"), 0)

    async def test_nothing_to_send_for_long_isnt_an_outage(self):
        e = await self.endpoint()
        await self.later(20 * DAY)
        await self.news(e, account(1))
        await self.run_for(HOUR, BAD, BAD)
        self.assertEqual(await self.state(e), "paused")

    async def test_after_an_outage_everything_is_due_at_once(self):
        for minutes, due in ((90, 1), (30, 0)):  # a short pause can come from the event itself: then it goes on waiting
            e = await self.endpoint()
            await self.news(e, account(1))
            await self.sql("update deliveries set attempts = 12, first_attempt_at = now() where endpoint_id = %s returning 1", e)
            await self.sql("update lanes set next_at = now() + interval '3 hours' where endpoint_id = %s returning 1", e)
            await self.sql("""update endpoints set state = 'paused', state_since = now() - make_interval(mins => %s), next_ping_at = now()
                              where id = %s returning 1""", minutes, e)
            self.assertTrue(await self.ping(OK))
            self.assertEqual(len(await self.claim()), due, f"after {minutes} minutes")

    async def test_enabled_again_everything_is_due_at_once(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        await self.sql("update lanes set next_at = now() + interval '3 hours' returning 1")
        async with self.pool.connection() as conn:
            await lanes.disable(conn, e, "by the customer")
            await lanes.enable(conn, e)
        self.assertTrue(await self.ping(OK))
        self.assertEqual(len(await self.claim()), 1)

    async def test_outage_of_2_9_days(self):
        """The event may still fail for a while after the outage. Its three days start again."""
        e = await self.endpoint()
        entries = await self.news(e, account(1), 2)
        await self.run_for(2.9 * DAY, BAD, BAD)
        await self.run_for(1 * DAY, BAD, OK)
        self.assertEqual(await self.one("select count(*) from deliveries where state = 'given_up'"), 0)
        self.assertEqual(await self.run_for(4 * HOUR, OK, OK), entries)

    async def one_bad_event(self, ping_fails_first: bool, others: bool):
        e = await self.endpoint()
        bad, after = await self.news(e, account(1), 2)
        if others:
            await self.news(e, account(2))
        passed, given_up = 0, None
        while passed < 5 * DAY and given_up is None:
            for c in await self.claim():
                await lanes.report(self.pool, c, BAD if c.entry == bad else OK)
            if ping_fails_first and await self.ping(BAD):  # the event makes the server crash, and it takes a minute to start again
                await self.later(60)
                passed += 60
            await self.ping(OK)
            if others and passed % (2 * HOUR) < 1800:
                await self.news(e, account(2))  # successes in between, so there are never five failures in a row
            given_up = await self.one("select max(entry) from deliveries where state = 'given_up'")
            await self.later(1800)
            passed += 1800
        self.assertEqual(given_up, bad)
        self.assertTrue(3 * DAY <= passed < 3.3 * DAY, passed / DAY)
        self.assertEqual([c.entry for c in await self.claim() if c.account == account(1)], [after], "its lane goes on")
        self.assertEqual(await self.one("select count(*) from deliveries where state = 'given_up'"), 1)

    async def test_bad_event_alone(self):
        await self.one_bad_event(ping_fails_first=False, others=False)

    async def test_bad_event_that_crashes_the_server(self):
        await self.one_bad_event(ping_fails_first=True, others=False)

    async def test_bad_event_among_others(self):
        await self.one_bad_event(ping_fails_first=False, others=True)

    async def test_overdue_but_the_server_is_dead(self):
        """The three days end while the server is away: a ping decides, not the clock."""
        e = await self.endpoint()
        await self.news(e, account(1))
        await self.run_for(3.1 * DAY - 6 * HOUR, BAD, OK)
        self.assertEqual(await self.run_for(20 * HOUR, BAD, BAD), [])
        self.assertEqual(await self.one("select state from deliveries"), "pending")
        self.assertEqual(await self.state(e), "paused")
        self.assertEqual(len(await self.run_for(4 * HOUR, OK, OK)), 1, "and after such an outage it's tried again")

    async def test_no_try_after_the_three_days(self):
        """No deliverer ran for four days. The event gets another try, although another lane brings an accepted ping."""
        e = await self.endpoint()
        await self.news(e, account(1))
        (c,) = await self.claim()
        await lanes.report(self.pool, c, BAD)
        await self.later(4 * DAY)
        await self.sql("update endpoints set state = 'paused', state_since = now(), next_ping_at = now()")
        await self.ping(OK)
        self.assertEqual(await self.one("select state from deliveries"), "pending")
        self.assertEqual(await self.run_for(0, OK, OK), [c.entry])

    async def test_not_given_up_during_its_call(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        await self.run_for(3.0 * DAY - HOUR, BAD, OK)
        await self.sql("update endpoints set state = 'active', next_ping_at = null")
        await self.sql("update lanes set next_at = now()")
        await self.later(2 * HOUR)
        (c,) = await self.claim()
        await self.sql("insert into attempts (delivery_id, milliseconds) values (%s, 1)", c.delivery_id)
        await self.sql("update endpoints set state = 'paused', state_since = now(), next_ping_at = now()")
        await self.ping(OK)
        self.assertTrue(await lanes.report(self.pool, c, OK))
        self.assertEqual(await self.one("select state from deliveries"), "delivered")


class ReplayTest(LanesCase):
    async def deliver_all(self) -> list[tuple[int, bool]]:
        got = []
        while claims := await self.claim():
            for c in claims:
                await lanes.report(self.pool, c, OK)
                got.append((c.entry, c.replay))
        return got

    async def test_one(self):
        e = await self.endpoint()
        first, second = await self.news(e, account(1), 2)
        id = await self.one("select min(id) from deliveries")
        async with self.pool.connection() as conn:
            self.assertFalse(await lanes.replay_one(conn, id), "still waiting")
            self.assertFalse(await lanes.replay_one(conn, 999))
        await self.deliver_all()
        (third,) = await self.news(e, account(1))
        async with self.pool.connection() as conn:
            self.assertTrue(await lanes.replay_one(conn, id))
            self.assertFalse(await lanes.replay_one(conn, id), "it's waiting already")
        self.assertEqual(await self.deliver_all(), [(third, False), (first, True)], "at the end of the lane")

    async def test_given_up(self):
        await self.news(await self.endpoint(), account(1))
        await self.sql("update deliveries set state = 'given_up', finished_at = now()")
        async with self.pool.connection() as conn:
            self.assertTrue(await lanes.replay_one(conn, await self.one("select id from deliveries")))

    async def test_since(self):
        e, other = await self.endpoint(), await self.endpoint()
        before = await self.news(e, account(1), 2)
        await self.deliver_all()
        await self.later(HOUR)
        since = await self.one("select now() - interval '30 minutes'")
        a, b = await self.news(e, account(1), 3), await self.news(e, account(2), 2)
        await self.news(other, account(1))
        await self.deliver_all()
        async with self.pool.connection() as conn:
            self.assertTrue(await lanes.replay_one(conn, await self.one("select id from deliveries where entry = %s", a[2])))
        await self.deliver_all()  # a[2] has two finished deliveries now, and the older entries have lower ids than it
        (new,) = await self.news(e, account(1))

        async def replay():
            async with self.pool.connection() as conn:
                return await lanes.replay_since(conn, e, since)

        self.assertEqual(sum(await asyncio.gather(replay(), replay())), 5, "two at once don't double it")
        got = await self.deliver_all()
        self.assertEqual([entry for entry, _ in got if entry in a + before + [new]], [new, *a])
        self.assertEqual([entry for entry, _ in got if entry in b], b)
        self.assertTrue(all(replayed for entry, replayed in got if entry != new))


    async def test_since_in_parts(self):
        """Each part is a short transaction, so nobody waits long for a lane. After a crash the first ones stay, and asking again is safe."""
        e = await self.endpoint()
        a, b = await self.news(e, account(1), 5), await self.news(e, account(2), 3)
        await self.sql("update deliveries set state = 'delivered', finished_at = now()")
        await self.sql("update lanes set next_at = null")
        long_ago = await self.one("select now() - interval '1 hour'")

        async def replay():
            async with self.pool.connection() as conn:
                return await lanes.replay_since(conn, e, long_ago)

        waiting = "select entry from deliveries where state = 'pending' and account = %s order by id"
        with mock.patch.object(lanes, "REPLAYED_AT_ONCE", 2):
            async with self.pool.connection() as other:
                await other.execute("select 1 from lanes where account = %s for update", (account(2),))
                task = asyncio.create_task(replay())
                try:
                    async with asyncio.timeout(5):
                        while len(await self.sql(waiting, account(1))) < 5:
                            await asyncio.sleep(0.02)
                    (new,) = await asyncio.wait_for(self.news(e, account(1)), 5)  # that lane isn't locked any more
                finally:
                    task.cancel()
                    await asyncio.gather(task, return_exceptions=True)
            self.assertEqual(await replay(), 3)
            self.assertEqual(await replay(), 0)
        self.assertEqual([entry for (entry,) in await self.sql(waiting, account(1))], [*a, new])
        self.assertEqual([entry for (entry,) in await self.sql(waiting, account(2))], b)

    async def test_since_with_many(self):
        big = await ClaimTest.crowd(self, 1)
        await self.sql("insert into events (entry, account, previous, body, released_at) select n, %s, 0, '{}', now() from generate_series(10000, 109999) n", account(1))
        await self.sql("insert into lanes (endpoint_id, account) values (%s, %s)", big, account(1))
        await self.sql("insert into deliveries (endpoint_id, account, entry, state, finished_at) select %s, account, entry, 'delivered', now() from events where entry >= 10000", big)
        since, longest, start = await self.one("select now() - interval '1 hour'"), 0.0, time.monotonic()

        async def replay():
            async with self.pool.connection() as conn:
                return await lanes.replay_since(conn, big, since)

        task = asyncio.create_task(replay())
        while not task.done():
            before = time.monotonic()
            await self.sql("select 1 from lanes where account = %s for update", account(1))
            longest = max(longest, time.monotonic() - before)
            await asyncio.sleep(0.005)
        self.assertEqual(await task, 100_000)
        self.assertLess(longest, 10)  # seconds, on a busy machine; alone it's a fraction of one
        print(f"\nreplay of 100,000 events: {time.monotonic() - start:.1f} s, the lane was locked for at most {longest * 1000:.0f} ms")


class CleanupTest(LanesCase):
    async def test_an_endpoint_deleted_during_the_cleanup(self):
        """Whoever deletes an endpoint has it first, and then wants its deliveries. The cleanup mustn't hold those and want the endpoint."""
        e = await self.endpoint()
        await self.news(e, account(1), 3)
        async with self.pool.connection() as conn:
            await lanes.disable(conn, e, "x")
        await self.later(31 * DAY)
        async with self.pool.connection() as conn:
            await conn.execute("select 1 from endpoints for update")
            cleaning = asyncio.create_task(lanes.cleanup(self.pool))
            await asyncio.sleep(0.5)
            await conn.execute("delete from endpoints")
        await cleaning
        await lanes.cleanup(self.pool)
        self.assertEqual(await self.left(), [])

    async def test_numbers_give_up(self):
        async with self.pool.connection() as conn:
            await conn.execute("lock table deliveries")
            with mock.patch.object(lanes, "COUNTING", "100ms"), self.assertRaises(psycopg.errors.QueryCanceled):
                await asyncio.wait_for(lanes.numbers(self.pool), 5)

    async def left(self) -> list[int]:
        return [entry for (entry,) in await self.sql("select entry from events order by entry")]

    async def test_what_goes_and_what_stays(self):
        good, dead, since = await self.endpoint(), await self.endpoint(), await self.endpoint()
        done, stuck = await self.news(good, account(1), 2)
        missed, late = await self.news(dead, account(2), 1), await self.news(since, account(3), 1)
        await self.sql("insert into events (entry, account, previous, body) values (100, %s, 99, '{}')", account(4))  # waits for 99
        await self.sql("insert into events (entry, account, previous, body, released_at) values (101, %s, 0, '{}', now())", account(5))
        await self.sql("insert into released values (%s, 101)", account(5))
        c = next(c for c in await self.claim() if c.entry == done)
        await lanes.report(self.pool, c, OK)
        async with self.pool.connection() as conn:
            await lanes.disable(conn, dead, "x")
        await self.later(29 * DAY)
        async with self.pool.connection() as conn:
            await lanes.disable(conn, since, "x")
        self.assertEqual(await lanes.cleanup(self.pool), 0)
        await self.later(1.1 * DAY)
        (new,) = await self.news(good, account(1))
        await lanes.cleanup(self.pool, batch=1)
        self.assertEqual(await self.left(), [stuck, *late, new, 100])
        self.assertEqual(await self.one("select count(*) from attempts"), 0)
        self.assertEqual(await self.one("select count(*) from released"), 1)
        gone = await self.sql("select id::text, extract(epoch from now() - deleted_until)::float / 86400 from endpoints where deleted_until is not null")
        self.assertEqual([(id, round(days)) for id, days in gone], [(dead, 30)])
        async with self.pool.connection() as conn:
            await lanes.enable(conn, dead)
        await self.ping(OK)
        self.assertNotIn(dead, [c.endpoint_id for c in await self.claim()])

    async def test_a_replay_at_the_same_moment(self):
        """The event is locked by a replay, or gets one between looking and deleting. It stays."""
        e = await self.endpoint()
        await self.news(e, account(1))
        for c in await self.claim():
            await lanes.report(self.pool, c, OK)
        await self.later(31 * DAY)
        id = await self.one("select id from deliveries")
        async with self.pool.connection() as conn:
            self.assertTrue(await lanes.replay_one(conn, id))
            await asyncio.wait_for(lanes.cleanup(self.pool), 5)  # doesn't wait for us
        self.assertEqual(await self.sql("select state, replay from deliveries"), [("pending", True)])
        for c in await self.claim():
            await lanes.report(self.pool, c, OK)
        await lanes.cleanup(self.pool)
        self.assertEqual(await self.left(), [])

    async def test_a_delivery_added_after_looking(self):
        """Committed after the cleanup's statement began, and before it locked the event: only asking again can see it."""
        e = await self.endpoint()
        await self.sql("insert into events (entry, account, previous, body, arrived_at, released_at) values (1, %s, 0, '{}', now() - interval '31 days', now())", account(1))
        add = self.pool

        class Conn:  # adds the delivery between the two statements, with the lock released, as if it had come just before the lock
            def __init__(self, conn):
                self.conn, self.n = conn, 0

            async def execute(self, *args):
                self.n += 1
                if self.n == 2:
                    await self.conn.rollback()
                    async with add.connection() as other:
                        await lanes.add(other, e, account(1), [1])
                return await self.conn.execute(*args)

        async with self.pool.connection() as conn:
            self.assertEqual(await lanes._events(Conn(conn), 10), 0)
        self.assertEqual(await self.left(), [1])

    async def test_numbers(self):
        a, b = await self.endpoint(), await self.endpoint()
        await self.news(a, account(1), 2)
        await self.news(b, account(1))
        await self.sql("update endpoints set state = 'paused' where id = %s", b)
        await self.later(50)
        n = await lanes.numbers(self.pool)
        self.assertAlmostEqual(n.pop("oldest_due"), 50, delta=5)
        self.assertEqual(n, {"pending": 3, "paused": 1, "disabled": 0})
