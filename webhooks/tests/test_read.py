"""The reader against the real broker, which needs Go to build it."""

import asyncio
import contextlib
import json
import logging
import os
import random
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest.mock
from pathlib import Path

import aiohttp

from tests import helpers
from tests.test_release import add_endpoint, event, query
from webhooks import db, read
from webhooks.broker import GROUP, TOPIC, Broker, BrokerError, Rejoin

ROOT = Path(__file__).resolve().parents[2]
WRITE, READ = "write-test", "read-test"
PARTITIONS = 4


def setUpModule():
    global program
    folder = tempfile.TemporaryDirectory()
    unittest.addModuleCleanup(folder.cleanup)
    program = str(Path(folder.name) / "broker.exe")
    subprocess.run(["go", "build", "-o", program, "."], cwd=ROOT / "broker", check=True)
    logger = logging.getLogger("webhooks.read")
    logger.addHandler(logging.NullHandler())  # quiet, except in assertLogs
    logger.propagate = False


def free_port() -> int:
    """Below 32768, where the system takes no ports for outgoing connections: a program must be able to come back to it."""
    while True:
        port = random.randrange(20000, 32000)
        with socket.socket() as s, contextlib.suppress(OSError):
            s.bind(("127.0.0.1", port))
            return port


class BrokerProcess:
    """The real broker, which can be killed and started again."""

    def __init__(self, folder: Path):
        self.data, self.config, port = folder / "data", folder / "broker.json", free_port()
        self.url, self.process = f"http://127.0.0.1:{port}", None
        self.config.write_text(json.dumps({
            "addr": f"127.0.0.1:{port}", "data_dir": str(self.data), "write_password": WRITE, "read_password": READ,
            "topics": [{"name": TOPIC, "partitions": PARTITIONS}]}))

    def start(self) -> None:
        for _ in range(100):
            p = subprocess.Popen([program, "serve", str(self.config)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            said = ""
            for line in p.stdout:
                said += line
                if "listening" in line:
                    self.process = p
                    threading.Thread(target=self.drain, args=(p.stdout,), daemon=True).start()
                    return
            p.wait()
            p.stdout.close()
            time.sleep(0.05)  # right after a kill, Windows may still hold on to the port
        raise AssertionError(f"the broker did not start: {said}")

    @staticmethod
    def drain(out) -> None:
        with out:  # a full pipe would stop the broker
            out.read()

    def kill(self) -> None:
        if self.process:
            self.process.kill()
            self.process.wait()
            self.process = None


class Ledger:
    """Makes up events, and sends them as the ledger does: in order, and again until the broker has confirmed them."""

    def __init__(self, url: str, accounts: int, seed: int):
        self.url, self.rng, self.events = url, random.Random(seed), []
        self.last = {f"01900000-0000-7000-8000-{i:012x}": 0 for i in range(accounts)}

    def make(self, n: int, account: str | None = None) -> list[dict]:
        made = []
        for _ in range(n):
            a, entry = account or self.rng.choice(list(self.last)), len(self.events) + 1
            made.append(event(a, entry, self.last[a]))
            self.events.append(made[-1])
            self.last[a] = entry
        return made

    async def send(self, events: list, key: str | None = None) -> list[dict]:
        body = {"events": [{"key": key or e["account"], "value": e} for e in events]}
        async with aiohttp.ClientSession(headers={"Authorization": f"Bearer {WRITE}"}) as session:
            while True:
                with contextlib.suppress(aiohttp.ClientError):
                    async with session.post(f"{self.url}/topics/{TOPIC}/events", json=body) as resp:
                        if resp.status == 200:
                            return (await resp.json())["events"]
                        if resp.status < 500:
                            raise AssertionError(await resp.text())
                await asyncio.sleep(0.05)


class Watched(Broker):
    """Remembers what it was given."""

    def __init__(self, url: str):
        super().__init__(url, READ)
        self.joined, self.beats = [], 0

    async def join(self):
        self.joined.append(await super().join())
        return self.joined[-1]

    async def heartbeat(self, generation):
        await super().heartbeat(generation)
        self.beats += 1


class ReadTest(helpers.SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.database = helpers.test_url(self)
        self.pool = await db.connect(self.database, max_size=5)
        self.addAsyncCleanup(self.pool.close)
        await db.migrate(self.pool)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.broker = BrokerProcess(Path(folder.name))
        self.broker.start()
        self.addCleanup(self.broker.kill)

    async def query(self, sql: str, *args) -> list[tuple]:
        async with self.pool.connection() as conn:
            return await query(conn, sql, *args)

    async def endpoint(self, *accounts: str) -> str:
        async with self.pool.connection() as conn:
            return await add_endpoint(conn, *accounts)

    async def until(self, what, seconds: float = 30) -> None:
        async with asyncio.timeout(seconds):
            while not await what():
                await asyncio.sleep(0.02)

    @contextlib.asynccontextmanager
    async def reading(self, client: Broker | None = None):
        async with client or Watched(self.broker.url) as client:
            task = asyncio.create_task(read.read(self.pool, client))
            try:
                yield client
            finally:
                self.assertFalse(task.done(), "the reader stopped by itself")
                task.cancel()
                with contextlib.suppress(asyncio.CancelledError):
                    await task

    async def progress(self) -> dict[int, int]:
        client = Broker(self.broker.url, READ)
        client.session = aiohttp.ClientSession(headers=client.headers)
        async with client.session:
            return await client.progress()

    async def check(self, ledger: Ledger, endpoint: str) -> None:
        """Everything that was sent is in the table once, released, and each lane has it once, in order."""

        async def all_there():
            return (await self.query("select count(*) from events where released_at is not null"))[0][0] >= len(ledger.events)

        await self.until(all_there, 60)
        self.assertEqual([body for (body,) in await self.query("select body from events order by entry")], ledger.events)
        lanes: dict[str, list[int]] = {}
        for account, entry in await self.query(
            "select account::text, entry from deliveries where endpoint_id = %s order by id", endpoint):
            lanes.setdefault(account, []).append(entry)
        self.assertEqual(lanes, {a: [e["entry"] for e in ledger.events if e["account"] == a] for a in lanes})
        self.assertEqual(sum(map(len, lanes.values())), len(ledger.events))

    async def test_everything_arrives_once(self):
        ledger = Ledger(self.broker.url, 20, seed=1)
        to = await self.endpoint(*ledger.last)
        await ledger.send(ledger.make(1000))
        async with self.reading():
            for _ in range(20):
                await ledger.send(ledger.make(50))
            await self.check(ledger, to)

        async def saved():
            return sum((await self.progress()).values()) == 2000
        await self.until(saved)

    async def test_stopped_between_the_two_commits(self):
        ledger = Ledger(self.broker.url, 5, seed=2)
        to = await self.endpoint(*ledger.last)
        await ledger.send(ledger.make(200))
        test = self

        class DiesBeforeCommit(Watched):
            async def commit(self, generation, partition, offset):
                await asyncio.sleep(3600)

        async with self.reading(DiesBeforeCommit(self.broker.url)):
            async def all_there():
                return (await test.query("select count(*) from events"))[0][0] == 200
            await self.until(all_there)
        self.assertEqual(await self.progress(), {})
        ledger.make(10)
        async with self.reading():
            await ledger.send(ledger.events[200:])
            await self.check(ledger, to)

    async def test_a_partition_that_waits_for_the_database(self):
        """It commits nothing meanwhile, and stops neither the heartbeats nor the other partitions."""
        ledger = Ledger(self.broker.url, 20, seed=3)
        to = await self.endpoint(*ledger.last)
        where = {e["account"]: p["partition"] for e, p in zip(ledger.make(200), await ledger.send(ledger.events))}
        stuck = next(iter(where))
        with unittest.mock.patch.object(read, "HEARTBEAT", 0.1):
            async with self.reading() as client:
                async with self.pool.connection() as conn:
                    await conn.execute("insert into released values (%s, 0)", (stuck,))

                    async def others():
                        return set(await self.progress()) == set(where.values()) - {where[stuck]}
                    await self.until(others)
                    beats = client.beats

                    async def beating():
                        return client.beats > beats + 20
                    await self.until(beating)
                    self.assertNotIn(where[stuck], await self.progress())
                    self.assertEqual(len(client.joined), 1)
                    await conn.rollback()
                await self.check(ledger, to)

    async def test_the_database_fails_for_a_while(self):
        ledger = Ledger(self.broker.url, 5, seed=4)
        to = await self.endpoint(*ledger.last)
        async with self.pool.connection() as conn:
            await conn.execute("alter table released rename to away")
        with self.assertLogs("webhooks.read", "WARNING") as logs:
            async with self.reading():
                await ledger.send(ledger.make(50))

                async def complained():
                    return any("trying again" in line for line in logs.output)
                await self.until(complained)
                self.assertEqual(await self.progress(), {})
                async with self.pool.connection() as conn:
                    await conn.execute("alter table away rename to released")
                await self.check(ledger, to)

    async def test_the_broker_restarts(self):
        ledger = Ledger(self.broker.url, 5, seed=10)
        to = await self.endpoint(*ledger.last)

        async def saved():
            return sum((await self.progress()).values()) == len(ledger.events)

        # Without heartbeats, only the refused commit can say that we must join again.
        with unittest.mock.patch.object(read, "HEARTBEAT", 3600), self.assertLogs("webhooks.read", "WARNING") as logs:
            async with self.reading() as client:
                await ledger.send(ledger.make(50))
                await self.until(saved)
                self.broker.kill()

                async def complained():
                    return any("trying again" in line for line in logs.output)
                await self.until(complained)
                self.broker.start()
                await ledger.send(ledger.make(50))
                await self.until(saved)
                await self.check(ledger, to)
                self.assertGreater(len(client.joined), 1)

    async def test_two_readers_share_the_partitions(self):
        ledger = Ledger(self.broker.url, 40, seed=5)
        to = await self.endpoint(*ledger.last)
        with unittest.mock.patch.object(read, "HEARTBEAT", 0.1):
            async with self.reading() as first:
                await ledger.send(ledger.make(500))
                async with self.reading() as second:
                    async def shared():
                        return bool(second.joined) and first.joined[-1][0] == second.joined[-1][0]
                    await self.until(shared)
                    await ledger.send(ledger.make(500))
                    await self.check(ledger, to)
                    self.assertEqual(sorted(first.joined[-1][1] + second.joined[-1][1]), list(range(PARTITIONS)))
                    self.assertEqual(len(first.joined[-1][1]), 2)

                async def alone():  # the second one has said goodbye, so this takes no ten seconds
                    return len(first.joined[-1][1]) == PARTITIONS
                await self.until(alone, 5)
                await ledger.send(ledger.make(100))
                await self.check(ledger, to)

    async def test_more_readers_than_partitions(self):
        async with contextlib.AsyncExitStack() as stack:
            with unittest.mock.patch.object(read, "HEARTBEAT", 0.1):
                clients = [await stack.enter_async_context(self.reading()) for _ in range(PARTITIONS + 1)]

                async def settled():
                    return all(c.joined for c in clients) and len({c.joined[-1][0] for c in clients}) == 1
                await self.until(settled)
                self.assertEqual(sorted(len(c.joined[-1][1]) for c in clients), [0] + [1] * PARTITIONS)

    async def test_deleted_before_we_read_it(self):
        """410: goes on from the oldest event kept, loudly. The accounts wait for what's missing, until it's sent again."""
        ledger = Ledger(self.broker.url, 1, seed=6)
        (account,) = ledger.last
        to = await self.endpoint(account)
        async with self.reading():
            (at,) = await ledger.send(ledger.make(1))
            await self.check(ledger, to)
            await self.until(self.progress)
        await ledger.send(ledger.make(5))
        # The broker forgets: only an empty segment that starts at offset 6 is left.
        self.broker.kill()
        (segment,) = (self.broker.data / "topics" / TOPIC / str(at["partition"])).glob("*.log")
        segment.with_name(f"{6:020d}.log").touch()
        segment.unlink()
        self.broker.start()
        with self.assertLogs("webhooks.read", "ERROR") as logs:
            async with self.reading():
                await ledger.send(ledger.make(3))

                async def they_wait():
                    async with self.pool.connection() as conn:
                        count, since = await read.waiting(conn)
                    return count == 3 and since is not None
                await self.until(they_wait)
                self.assertIn("nothing at offset 1 any more, going on from 6", "".join(logs.output))
                self.assertEqual(await self.query("select entry from deliveries"), [(1,)])
                await ledger.send(ledger.events)  # api events resend
                await self.check(ledger, to)
        async with self.pool.connection() as conn:
            self.assertEqual(await read.waiting(conn), (0, None))

    async def test_the_broker_comes_back_with_an_older_disk(self):
        ledger = Ledger(self.broker.url, 5, seed=7)
        to = await self.endpoint(*ledger.last)
        with self.assertLogs("webhooks.read", "ERROR") as logs:
            async with self.reading():
                await ledger.send(ledger.make(100))
                await self.check(ledger, to)
                self.broker.kill()
                shutil.rmtree(self.broker.data / "topics")
                self.broker.start()
                await ledger.send(ledger.make(10))
                await self.check(ledger, to)
        self.assertIn("EVENTS LOST", "".join(logs.output))

    async def test_malformed_events_are_skipped(self):
        ledger = Ledger(self.broker.url, 1, seed=8)
        (account,) = ledger.last
        to = await self.endpoint(account)
        good, unknown = ledger.make(1)[0], "01900000-0000-7000-8000-00000000ffff"
        without = [{k: v for k, v in good.items() if k != left_out} for left_out in ("entry", "previous", "account", "time")]
        wrong = [{"entry": "1"}, {"entry": True}, {"previous": 1}, {"previous": -1}, {"account": "x"}, {"account": 5},
                 {"account": account.replace("-", "")}, {"time": 5}, {"time": "now"}, {"time": "2026-12-22T10:00:00"}]
        bad = [None, 1, "x", [], {}, *without, *({**good, **w} for w in wrong)]
        # These look right, and only the database finds out.
        unstorable = [{**event(unknown, 5, 0), "kind": "\0"}, event(unknown, 2**63, 5), {**event(unknown, 6, 0), "kind": "\ud800"}]
        with self.assertLogs("webhooks.read", "ERROR") as logs:
            async with self.reading():
                await ledger.send([*bad, good, *unstorable, *ledger.make(3)], key=account)  # one batch
                await self.check(ledger, to)
        self.assertEqual(sum("malformed" in line for line in logs.output), len(bad))
        self.assertEqual(sum("can't be stored" in line for line in logs.output), len(unstorable))

    async def test_times_as_go_writes_them(self):
        for t in ("2026-12-22T10:00:00Z", "2026-12-22T10:00:00.1Z", "2026-12-22T10:00:00.123456789Z", "2026-12-22T15:30:00.123456+05:30"):
            self.assertTrue(read.valid({**event("01900000-0000-7000-8000-000000000001", 1, 0), "time": t}), t)

    async def test_from_when_to_send_again(self):
        # What's missing came after the last event that did arrive, and long before the one that waits was seen.
        a, b = "01900000-0000-7000-8000-000000000001", "01900000-0000-7000-8000-000000000002"
        async with self.pool.connection() as conn:
            self.assertIsNone(await read.missing_since(conn))
            for account, entry, time in ((a, 10, "2026-12-01T10:00:00Z"), (b, 20, "2026-12-03T10:00:00Z")):
                await conn.execute("insert into events (entry, account, previous, body, released_at) values (%s, %s, 0, %s, now())", (entry, account, json.dumps({"time": time})))
                await conn.execute("insert into released values (%s, %s)", (account, entry))
            wait = "insert into events (entry, account, previous, body) values (%s, %s, %s, '{}')"
            await conn.execute(wait, (23, b, 22))
            self.assertEqual(await read.missing_since(conn), "2026-12-03T09:59:00Z")
            await conn.execute(wait, (13, a, 12))
            self.assertEqual(await read.missing_since(conn), "2026-12-01T09:59:00Z")
            await conn.execute("delete from events where entry = 10")  # cleaned up: then we don't know, and only everything is safe
            self.assertEqual(await read.missing_since(conn), "2000-01-01T00:00:00Z")

    async def test_a_warning_while_events_wait(self):
        await self.query("insert into events (entry, account, previous, body) values (3, gen_random_uuid(), 2, '{}') returning 1")
        with unittest.mock.patch.object(read, "WARN", 0.01), self.assertLogs("webhooks.read", "WARNING") as logs:
            task = asyncio.create_task(read.warn(self.pool))

            async def twice():
                return len(logs.output) >= 2
            await self.until(twice)
            await self.query("delete from events returning 1")
            await asyncio.sleep(0.1)
            before = len(logs.output)
            await asyncio.sleep(0.1)
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)  # or its query would still hold the table when the schema is dropped
        self.assertIn("1 events wait", logs.output[0])
        self.assertIn("api events resend --since 2000-01-01T00:00:00Z", logs.output[0])
        self.assertEqual(len(logs.output), before)

    async def test_what_the_client_says(self):
        async with Broker(self.broker.url, READ) as client:
            generation, _ = await client.join()
            with self.assertRaises(Rejoin):
                await client.heartbeat(generation + 1)
            with self.assertRaises(Rejoin):
                await client.commit(generation + 1, 0, 0)
        async with Broker(self.broker.url, "wrong") as client:
            with self.assertRaises(BrokerError) as e:
                await client.join()
            self.assertEqual(e.exception.status, 401)
        self.broker.kill()
        async with Broker(self.broker.url, READ) as client:
            with self.assertRaises(BrokerError) as e:
                await client.join()
            self.assertEqual(e.exception.status, 0)

    async def test_killed_again_and_again(self):
        """Two real processes of the command, killed at random moments, and the broker too, while events keep coming."""
        rng = random.Random()
        ledger = Ledger(self.broker.url, 30, seed=9)
        to = await self.endpoint(*ledger.last)
        env = {**os.environ, "DATABASE_URL": self.database, "BROKER_URL": self.broker.url, "BROKER_PASSWORD": READ}
        code = "from webhooks.config import Config; from webhooks.read import main_read; main_read(Config.from_env(), [])"

        def start() -> subprocess.Popen:
            return subprocess.Popen([sys.executable, "-c", code], env=env, stderr=subprocess.DEVNULL)

        def stop(p: subprocess.Popen) -> None:
            p.kill()
            p.wait()

        readers = [start(), start()]
        self.addCleanup(lambda: [stop(p) for p in readers])
        over = asyncio.Event()

        async def customers():
            while not over.is_set():
                await ledger.send(ledger.make(rng.randint(1, 200)))
                await asyncio.sleep(0.01)

        busy = asyncio.create_task(customers())
        useful, saved = 0, 0  # kills after something new was saved
        for i in range(16):
            await asyncio.sleep(rng.uniform(1.0, 3.0))
            ((now,),) = await self.query("select count(*) from events")
            useful += now > saved
            saved = now
            self.assertEqual([p.poll() for p in readers], [None, None], "a reader stopped by itself")
            await asyncio.to_thread(stop, readers[i % 2])
            if i % 3:  # a restarted broker has forgotten its members. Otherwise, the dead one's partitions are free only after ten seconds
                self.broker.kill()
                await asyncio.to_thread(self.broker.start)
            readers[i % 2] = start()
        over.set()
        await busy
        await self.check(ledger, to)
        self.assertGreater(useful, 5, "the readers had hardly begun when they were killed")
