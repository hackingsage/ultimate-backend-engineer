"""The deliverer, with a scripted stand-in for the outside world."""

import asyncio
import json
import random
import subprocess
import sys
import time
from collections import Counter, defaultdict
from pathlib import Path
from unittest import mock

import psycopg

from tests.test_lanes import BAD, OK, LanesCase, account
from webhooks import deliver, lanes
from webhooks.config import Config
from webhooks.model import Result


def sign(endpoint_id: str, versions: list[int], id: str, body: bytes) -> dict[str, str]:
    return {"webhook-id": id, "endpoint": endpoint_id, "versions": str(versions)}


class World:
    """All receivers. answer decides; it can wait, and it gets the endpoint, the message's id, and its content."""

    def __init__(self, answer=None):
        self.answer = answer
        self.calls: list[tuple[str, dict, dict]] = []
        self.first: dict[tuple[str, str], list[int]] = defaultdict(list)  # accepted or not: entries in the order of their first arrival
        self.now, self.most = Counter(), Counter()

    async def __call__(self, url: str, headers: dict, body: bytes) -> Result:
        message, endpoint = json.loads(body), headers["endpoint"]
        self.calls.append((endpoint, headers, message))
        if message["type"] == "account.entry":
            seen = self.first[endpoint, message["data"]["account"]]
            if message["data"]["entry"] not in seen:
                seen.append(message["data"]["entry"])
        for key in (endpoint, "all"):
            self.now[key] += 1
            self.most[key] = max(self.most[key], self.now[key])
        try:
            return (await self.answer(endpoint, headers["webhook-id"], message)) if self.answer else OK
        finally:
            self.now.subtract([endpoint, "all"])


class DeliverCase(LanesCase):
    def start(self, world, **options) -> asyncio.Task:
        """A deliverer that runs until the test ends."""
        self.deliverer = deliver.Deliverer(self.pool, {"quick": world, "slow": world}, sign, **options)
        task = asyncio.create_task(self.deliverer.run(grace=1))

        async def stop():
            task.cancel()
            await asyncio.wait([task], timeout=10)

        self.addAsyncCleanup(stop)
        return task

    async def soon(self, condition) -> None:
        async with asyncio.timeout(20):
            while not condition():
                await asyncio.sleep(0.02)

    async def until(self, sql: str, seconds: float = 20) -> None:
        deadline = time.monotonic() + seconds
        while not await self.one(sql):
            self.assertLess(time.monotonic(), deadline, f"not within {seconds} s: {sql}")
            await asyncio.sleep(0.05)


ALL_DONE = "select not exists (select 1 from deliveries where state = 'pending')"


class MessageTest(DeliverCase):
    async def test_what_is_sent(self):
        e = await self.endpoint()
        (entry,) = await self.news(e, account(1))
        world = World()
        self.start(world)
        await self.until(ALL_DONE)
        async with self.pool.connection() as conn:
            self.assertEqual(await lanes.replay_since(conn, e, await self.one("select now() - interval '1 hour'")), 1)
        await self.until("select count(*) = 2 from deliveries where state = 'delivered'")
        data = {"entry": entry, "time": "2026-12-22T10:00:00Z", "account": account(1)}
        message = {"type": "account.entry", "timestamp": "2026-12-22T10:00:00Z", "data": data}
        headers = {"webhook-id": f"evt_{entry}", "endpoint": e, "versions": "[1]"}
        self.assertEqual(world.calls, [(e, headers, message), (e, {**headers, "webhook-replay": "true"}, message)])

    async def test_pings(self):
        e = await self.endpoint()
        await self.news(e, account(1))
        await self.sql("update endpoints set state = 'paused', next_ping_at = now()")
        answers = [BAD, OK]

        async def answer(endpoint, id, message):
            if message["type"] == "webhook.ping":
                return answers.pop(0)
            return OK

        world = World(answer)
        self.start(world)
        await self.until("select next_ping_at > now() + interval '1 second' and next_ping_at < now() + interval '15 seconds' from endpoints")
        await self.sql("update endpoints set next_ping_at = now()")
        await self.until(ALL_DONE)
        self.assertEqual([m["type"] for _, _, m in world.calls], ["webhook.ping", "webhook.ping", "account.entry"])
        self.assertEqual((world.calls[0][2]["data"], len({h["webhook-id"] for _, h, _ in world.calls})), ({}, 3))
        self.assertTrue(world.calls[0][1]["webhook-id"].startswith("ping_"))


class PlacesTest(DeliverCase):
    async def test_limits_and_metrics(self):
        for _ in range(4):
            e = await self.endpoint()
            for n in range(6):
                await self.news(e, account(n))
        slow = await self.endpoint(slow=True)
        for n in range(6):
            await self.news(slow, account(n))
        go = asyncio.Event()

        async def answer(*_):
            await go.wait()
            return OK

        world = World(answer)
        self.start(world, places={"quick": 10, "slow": 3})
        await self.soon(lambda: world.now["all"] >= 13)
        await asyncio.sleep(0.6)  # time enough to take too many
        self.assertEqual((world.now["all"], world.now[slow]), (13, 3))
        self.assertLessEqual(max(n for e, n in world.now.items() if e != "all"), 4)
        numbers = await self.deliverer.metrics()
        self.assertGreater(numbers.pop("oldest_due"), 0)
        self.assertEqual(numbers, {"in_flight_quick": 10, "in_flight_slow": 3, "pending": 30, "paused": 0, "disabled": 0})
        self.assertEqual(self.pool.get_stats()["pool_size"], self.pool.get_stats()["pool_available"], "no connection is held during calls")
        go.set()
        await self.until(ALL_DONE)
        self.assertEqual((world.most["all"], self.deliverer.busy), (13, Counter()))

    async def test_slow_neighbours(self):
        """Thirty endpoints that were quick once and now hang, with a thousand events, and a quick one. Its news must not wait for a place."""
        quick = await self.endpoint()
        for _ in range(30):
            e = await self.endpoint(quick_calls=0)
            for n in range(34):
                await self.news(e, account(n))
        accepted = set()

        async def answer(endpoint, id, message):
            if endpoint != quick:
                await asyncio.sleep(3600)
            accepted.add(message["data"]["entry"])
            return OK

        world = World(answer)
        self.start(world)
        await self.soon(lambda: world.now["all"] >= 30)
        for n in range(15):
            start = time.monotonic()
            (entry,) = await self.news(quick, account(n))
            while entry not in accepted:
                await asyncio.sleep(0.01)
                # The neighbours never let go of a place. So this is about getting one at all, and the limit only allows for a busy machine.
                self.assertLess(time.monotonic(), start + 10)
        self.assertEqual(world.now["all"], 30, "one call each until they have answered once")

    async def test_slow_ones_leave_the_quick_room(self):
        slow = [await self.endpoint() for _ in range(3)]
        for e in slow:
            for n in range(8):
                await self.news(e, account(n))
        quick = await self.endpoint()

        async def answer(endpoint, id, message):
            return OK if endpoint == quick else Result(True, 200, None, 14_000)

        self.start(World(answer), places={"quick": 4, "slow": 1})
        await self.until("select count(*) = 3 from endpoints where slow")
        await self.news(quick, account(1))
        await self.until(ALL_DONE)
        self.assertEqual(await self.one("select slow from endpoints where id = %s", quick), False)


class TroubleTest(DeliverCase):
    async def test_too_late_to_send(self):
        """The machine slept between taking the lane and calling. The call isn't made: somebody else may be making it."""
        e = await self.endpoint()
        await self.news(e, account(1))
        world = World()
        d = deliver.Deliverer(self.pool, {"quick": world}, sign, places={"quick": 1})
        (c,) = await self.claim()
        with self.assertLogs("webhooks.deliver", "WARNING"):
            await d.make("quick", c, deliver.clock() - 11)
        self.assertEqual(world.calls, [])
        await d.make("quick", c, time.monotonic() - 9)
        self.assertEqual(len(world.calls), 1)

    async def test_time_is_measured_from_before_the_claim(self):
        """The answer of the database can take long. Its lease began before we heard of it."""
        await self.news(await self.endpoint(), account(1))
        world, claim, clock, slept = World(), lanes.claim, deliver.clock, 0

        async def slow_claim(*args):
            nonlocal slept
            claims = await claim(*args)
            slept = 11
            return claims

        d = deliver.Deliverer(self.pool, {"quick": world}, sign, places={"quick": 1})
        with mock.patch.object(lanes, "claim", slow_claim), mock.patch.object(deliver, "clock", lambda: clock() + slept):
            self.assertEqual(await d.fill("quick"), 1)
            await asyncio.gather(*d.running["quick"])
        self.assertEqual(world.calls, [])

    async def test_frozen_during_the_call(self):
        """Another deliverer takes over. The late report changes nothing, and the next event isn't sent before the first one is through."""
        e = await self.endpoint()
        first, second = await self.news(e, account(1), 2)
        frozen = asyncio.Event()
        world = World()

        async def hang(url, headers, body):
            await frozen.wait()
            return BAD

        d = deliver.Deliverer(self.pool, {"quick": hang}, sign, places={"quick": 1})
        await d.fill("quick")
        await asyncio.sleep(0.05)
        await self.later(31)
        self.start(world)
        await self.until(ALL_DONE)
        frozen.set()
        with self.assertLogs("webhooks.deliver", "WARNING"):
            await asyncio.gather(*d.running["quick"])
        self.assertEqual(world.first[e, account(1)], [first, second])
        self.assertEqual(await self.sql("select failures from endpoints"), [(0,)])

    async def test_a_bug_in_a_call_stops_nothing(self):
        broken, fine = await self.endpoint(), await self.endpoint()
        await self.news(broken, account(1))
        await self.news(fine, account(1))

        async def answer(endpoint, *_):
            if endpoint == broken:
                raise RuntimeError("a bug")
            return OK

        with self.assertLogs("webhooks.deliver", "ERROR"):
            self.start(World(answer))
            await self.until("select count(*) = 1 from deliveries where state = 'delivered'")
            await self.news(fine, account(1))
            await self.until("select count(*) = 2 from deliveries where state = 'delivered'")
        self.assertEqual(await self.one("select sum(failures) from endpoints"), 0)

    async def test_database_away(self):
        """Nothing can be read or reported for a while. The answer of a call that ended meanwhile isn't lost, and the call isn't repeated."""
        e = await self.endpoint()
        await self.news(e, account(1), 2)
        away, real, failed = False, self.pool.connection, 0

        def connection(*args, **kwargs):
            nonlocal failed
            if away:
                failed += 1
                raise psycopg.OperationalError("the database is away")
            return real(*args, **kwargs)

        async def answer(*_):
            nonlocal away
            if len(world.calls) == 1:
                away = True
            return OK

        world = World(answer)
        with mock.patch.object(self.pool, "connection", connection), self.assertLogs("webhooks.deliver", "ERROR"):
            self.start(world)
            await self.soon(lambda: failed >= 5)
            away = False
            await self.until(ALL_DONE)
        self.assertEqual(len(world.calls), 2)

    async def test_stops_cleanly(self):
        finishes, hangs = await self.endpoint(), await self.endpoint()
        for e in (finishes, hangs):
            await self.news(e, account(1))
            await self.news(e, account(2))

        async def answer(endpoint, *_):
            await asyncio.sleep(0.5 if endpoint == finishes else 3600)
            return OK

        world = World(answer)
        task = self.start(world)
        await self.soon(lambda: world.now["all"] >= 4)
        start = time.monotonic()
        task.cancel()
        await asyncio.wait([task], timeout=10)
        self.assertTrue(task.cancelled())
        self.assertLess(time.monotonic() - start, 3)
        self.assertEqual(await self.one("select count(*) from deliveries where state = 'delivered'"), 2, "one was given the time to end")
        self.assertEqual({t for t in asyncio.all_tasks() if t is not asyncio.current_task()} - self.pool_tasks(), set())

    def pool_tasks(self) -> set:
        return {t for t in asyncio.all_tasks() if t.get_name().startswith("pool-")}

    async def test_deleted_disabled_and_rotated_meanwhile(self):
        deleted, disabled, rotated = [await self.endpoint() for _ in range(3)]
        for e in (deleted, disabled, rotated):
            await self.news(e, account(1), 2)
        go = asyncio.Event()

        async def answer(*_):
            await go.wait()
            return OK

        world = World(answer)
        self.start(world)
        await self.soon(lambda: world.now["all"] >= 3)
        async with self.pool.connection() as conn:
            await conn.execute("delete from endpoints where id = %s", (deleted,))
            await conn.execute("update endpoints set secret_version = 2, old_secret_until = now() + interval '1 day' where id = %s", (rotated,))
            await lanes.disable(conn, disabled, "by the customer")
        go.set()
        await self.until(f"select count(*) = 2 from deliveries where endpoint_id = '{rotated}' and state = 'delivered'")
        self.assertEqual([h["versions"] for e, h, _ in world.calls if e == rotated], ["[1]", "[2, 1]"])
        self.assertEqual(await self.sql("select state from deliveries where endpoint_id = %s order by id", disabled), [("delivered",), ("pending",)])
        self.assertEqual(len(world.calls), 4)


class ManyTest(DeliverCase):
    async def test_failures_and_kills(self):
        """Four deliverers, killed again and again at any moment, and receivers that fail at random. Pauses and leases are made short."""
        rnd = random.Random(7)
        self.enterContext(mock.patch.multiple(lanes, LEASE=1.0, pause_after=lambda base, asked: rnd.uniform(0, 0.1)))
        self.enterContext(mock.patch.multiple(deliver, CALL=0.3, MARGIN=0.2, POLL=0.02))
        self.enterContext(mock.patch.object(deliver.log, "disabled", True))
        endpoints = [await self.endpoint() for _ in range(6)]
        expected: dict[tuple[str, str], list[int]] = defaultdict(list)

        async def answer(endpoint, id, message):
            await asyncio.sleep(rnd.uniform(0, 0.05))
            return OK if rnd.random() < 0.7 else BAD  # sometimes it did the work and still answers 500: World has seen it

        world, stop = World(answer), asyncio.Event()

        async def one():
            while not stop.is_set():
                d = deliver.Deliverer(self.pool, {"quick": world, "slow": world}, sign, places={"quick": 8, "slow": 4})
                task = asyncio.create_task(d.run(grace=0))  # abandons its calls, as if killed
                try:
                    async with asyncio.timeout(rnd.uniform(0.1, 1.5)):
                        await stop.wait()
                except TimeoutError:
                    pass
                task.cancel()
                await asyncio.gather(task, return_exceptions=True)

        runners = [asyncio.create_task(one()) for _ in range(4)]
        for _ in range(60):
            e, a = rnd.choice(endpoints), account(rnd.randint(1, 5))
            expected[e, a] += await self.news(e, a, rnd.randint(1, 4))
            await asyncio.sleep(0.02)
        await self.until(ALL_DONE, 60)
        stop.set()
        await asyncio.gather(*runners)
        self.assertEqual(dict(world.first), dict(expected))
        self.assertEqual(await self.one("select count(*) from deliveries where state <> 'delivered'"), 0)
        self.assertGreater(len(world.calls), sum(map(len, expected.values())), "some were repeated")


class CommandTest(DeliverCase):
    async def test_the_program(self):
        """python -m webhooks deliver's function, with the real signing and calling. The address isn't allowed, and that's its answer."""
        e = await self.endpoint()
        await self.sql("update endpoints set url = 'https://127.0.0.1/'")
        await self.news(e, account(1))
        code = (
            "import sys; from webhooks.config import Config; from webhooks.deliver import main_deliver; "
            "main_deliver(Config(database_url=sys.argv[1], secret_key='k' * 32), [])"
        )
        program = subprocess.Popen(
            [sys.executable, "-c", code, self.pool.conninfo], cwd=Path(__file__).resolve().parents[1], stderr=subprocess.PIPE
        )
        try:
            await self.until("select count(*) > 0 from attempts")
        finally:
            program.kill()
            program.communicate()
        self.assertIn("isn't allowed", await self.one("select error from attempts limit 1"))

    def test_settings(self):
        with self.assertRaises(SystemExit):
            deliver.main_deliver(Config(database_url="x"), [])
