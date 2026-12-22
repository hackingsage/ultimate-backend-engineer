"""Reading in: in one process, then against the real queue, then with workers killed at random points."""

import asyncio
import hashlib
import os
import random
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock
from datetime import timedelta
from pathlib import Path

import numpy as np
import psycopg

from rag import chunk, ingest
from rag.queue import QueueClient
from tests.helpers import SelectorLoopTestCase, migrated_pool
from tests.test_queue import start_queue

RAG = Path(__file__).resolve().parents[1]


class StandIn:
    """Deterministic numbers of length 1, without the model. hook runs before each batch, in the model's thread."""

    dims = 384

    def __init__(self, hook=None):
        self.hook, self.calls = hook, 0

    def embed(self, texts: list[str]) -> np.ndarray:
        self.calls += 1
        if self.hook:
            self.hook()
        rows = [np.random.default_rng(int.from_bytes(hashlib.sha256(t.encode()).digest()[:8])).standard_normal(self.dims) for t in texts]
        vectors = np.array(rows, np.float32).reshape(len(texts), self.dims)
        return vectors / np.linalg.norm(vectors, axis=1, keepdims=True)


def document(seed: int, sections: int = 40) -> str:
    """A document whose passages are all different: one per section."""
    return "\n\n".join(f"## Part {seed}.{s}\n\n" + " ".join(f"w{seed}x{s}x{i}" for i in range(25)) for s in range(sections))


async def add_document(pool, text: str, attempt: int = 1, age: timedelta = timedelta(0)) -> str:
    async with pool.connection() as conn:
        row = await (
            await conn.execute(
                "insert into documents (title, text, attempt, created_at) values ('t', %s, %s, now() - %s) returning id::text",
                (text, attempt, age),
            )
        ).fetchone()
    return row[0]


async def one(pool, sql: str, *args):
    async with pool.connection() as conn:
        return (await (await conn.execute(sql, args)).fetchone())[0]


def deleter(pool, doc: str):
    """A hook that deletes the document from another connection, as the API would while the model works."""

    def delete():
        with psycopg.connect(pool.conninfo) as conn:
            conn.execute("delete from documents where id = %s", (doc,))

    return delete


async def until(condition, seconds: float, what: str):
    deadline = time.monotonic() + seconds
    while not await condition():
        if time.monotonic() > deadline:
            raise AssertionError(f"not within {seconds} s: {what}")
        await asyncio.sleep(0.05)


class ReadInTest(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.pool = await migrated_pool(self, max_size=2)

    async def passages(self, doc: str) -> list[tuple]:
        async with self.pool.connection() as conn:
            return await (
                await conn.execute(
                    "select position, heading, text, cardinality(embedding) from passages where document_id = %s order by position", (doc,)
                )
            ).fetchall()

    def expected(self, text: str, dims: int = 384) -> list[tuple]:
        return [(p.position, p.heading, p.text, dims) for p in chunk.split(text)]

    async def test_read_in(self):
        text = document(1, sections=40)
        doc = await add_document(self.pool, text)
        self.assertEqual(await ingest.read_in(self.pool, StandIn(), doc, 1), 40)
        self.assertEqual(await self.passages(doc), self.expected(text))
        self.assertEqual(await one(self.pool, "select state from documents where id = %s", doc), "ready")

    async def test_again_after_a_crash_does_only_what_is_missing(self):
        text = document(2, sections=40)
        doc = await add_document(self.pool, text)
        await ingest.read_in(self.pool, StandIn(), doc, 1)
        self.assertEqual(await ingest.read_in(self.pool, StandIn(), doc, 1), 0, "ready: nothing to do")
        async with self.pool.connection() as conn:  # as if a worker had died halfway
            await conn.execute("update documents set state = 'waiting' where id = %s", (doc,))
            await conn.execute("delete from passages where document_id = %s and position >= 38", (doc,))
            await conn.execute("update passages set embedding = null where document_id = %s and position in (3, 4)", (doc,))
        self.assertEqual(await ingest.read_in(self.pool, StandIn(), doc, 1), 4)
        self.assertEqual(await self.passages(doc), self.expected(text))
        self.assertEqual(await one(self.pool, "select state from documents where id = %s", doc), "ready")

    async def test_deleted_meanwhile(self):
        doc = await add_document(self.pool, document(3))
        model = StandIn(hook=deleter(self.pool, doc))
        await ingest.read_in(self.pool, model, doc, 1)
        self.assertEqual(model.calls, 1, "the first batch was computed, the second wasn't")
        self.assertEqual(await one(self.pool, "select count(*) from passages"), 0)
        self.assertFalse(await ingest.save_passages(self.pool, doc, chunk.split("Text.")), "its passages can't be saved now")

    async def test_not_waiting_or_another_attempt(self):
        failed = await add_document(self.pool, "Text.")
        await one(self.pool, "update documents set state = 'failed' where id = %s returning 1", failed)
        newer = await add_document(self.pool, "Text.", attempt=2)
        model = StandIn()
        self.assertEqual(await ingest.read_in(self.pool, model, failed, 1), 0)
        self.assertEqual(await ingest.read_in(self.pool, model, newer, 1), 0)
        self.assertEqual((model.calls, await one(self.pool, "select count(*) from passages")), (0, 0))


class QueueCase(SelectorLoopTestCase):
    """A database and a queue of its own, and workers that stop when the test ends."""

    lease = "30s"

    def setUp(self):
        self.url, self.producer, self.worker = start_queue(self, lease=self.lease)

    async def asyncSetUp(self):
        self.pool = await migrated_pool(self, max_size=3)
        self.queue = await QueueClient(self.url, self.producer, self.worker).__aenter__()
        self.addAsyncCleanup(self.queue.__aexit__)

    def start(self, model) -> ingest.Worker:
        worker = ingest.Worker(self.pool, self.queue, model)
        task = asyncio.create_task(worker.run())

        async def stop():
            task.cancel()
            await asyncio.wait([task])

        self.addAsyncCleanup(stop)
        return worker

    async def state(self, doc: str) -> str:
        return await one(self.pool, "select state from documents where id = %s", doc)

    async def is_done(self, doc: str, attempts: int) -> bool:
        job = await ingest.add_job(self.queue, doc, 1)
        return job["state"] == "done" and job["attempts"] == attempts


class StoppingTest(unittest.IsolatedAsyncioTestCase):
    async def test_a_stopped_worker_waits_for_its_work_to_end(self):
        # Cancelling only asks. If the worker left at once, the pool could be closed under a query that is still being rolled back.
        started, ended = asyncio.Event(), False

        async def slow_to_end(*args):
            nonlocal ended
            started.set()
            try:
                await asyncio.sleep(60)
            finally:
                await asyncio.sleep(0.1)
                ended = True

        with mock.patch("rag.ingest.read_in", slow_to_end):
            worker = asyncio.create_task(ingest.Worker(None, None, None).do(
                {"job": {"id": "j", "payload": {"document": "d", "attempt": 1}}, "token": "t", "lease_seconds": 30}))
            await started.wait()
            worker.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await worker
        self.assertTrue(ended)


class WorkerTest(QueueCase):
    async def test_reads_in_and_completes(self):
        doc = await add_document(self.pool, document(4, sections=50))
        await ingest.add_job(self.queue, doc, 1)
        worker = self.start(StandIn())
        await until(lambda: self.is_done(doc, 1), 20, "job done")
        self.assertEqual((await self.state(doc), worker.computed), ("ready", 50))

    async def test_deleted_meanwhile_is_done_quietly(self):
        doc = await add_document(self.pool, document(5))
        await ingest.add_job(self.queue, doc, 1)
        self.start(StandIn(hook=deleter(self.pool, doc)))
        await until(lambda: self.is_done(doc, 1), 20, "job done")

    # ANCHOR: lost_job_test
    async def test_lost_job_is_added_by_the_check(self):
        lost = await add_document(self.pool, document(6), age=timedelta(minutes=2))
        await add_document(self.pool, document(7))  # too young to count as lost
        await ingest.check(self.pool, self.queue, waited=timedelta(minutes=1))
        await ingest.check(self.pool, self.queue, waited=timedelta(minutes=1))  # twice: still one job
        leases = await self.queue.lease(max=10, wait_seconds=0)
        self.assertEqual([l["job"]["payload"] for l in leases], [{"document": lost, "attempt": 1}])
        await self.queue.fail(leases[0]["token"], "give it back")  # comes back after a short wait
        self.start(StandIn())
        await until(lambda: self.is_done(lost, 2), 20, "job done")
        self.assertEqual(await self.state(lost), "ready")
    # ANCHOR_END: lost_job_test

    async def test_dead_job_fails_the_document(self):
        doc = await add_document(self.pool, document(8))
        await ingest.add_job(self.queue, doc, 1)
        [lease] = await self.queue.lease(wait_seconds=0)
        await self.queue.fail(lease["token"], "boom", for_good=True)
        await ingest.check(self.pool, self.queue, waited=timedelta(0))
        self.assertEqual(await one(self.pool, "select (state, error) from documents where id = %s", doc), ("failed", "boom"))


class RenewTest(QueueCase):
    lease = "1s"

    async def test_renews_while_working(self):
        doc = await add_document(self.pool, document(9))
        await ingest.add_job(self.queue, doc, 1)
        self.start(StandIn(hook=lambda: time.sleep(1.5)))  # longer than the lease
        await until(lambda: self.is_done(doc, 1), 20, "job done at the first attempt")


# ANCHOR: crash_test
class CrashTest(SelectorLoopTestCase):
    """Workers killed at random points while they read in many documents; then one that is left alone to finish."""

    # Documents of many batches each, so that most kills land in the middle of one.
    DOCUMENTS, SECTIONS, KILLS = 40, 200, 15

    def setUp(self):
        self.url, self.producer, self.worker = start_queue(self, lease="2s")  # a killed worker's job comes back soon

    async def test_killed_workers(self):
        pool = await migrated_pool(self, max_size=2)
        pool_url = pool.conninfo  # the workers use the test's schema too
        await self.count_writes(pool)
        texts = {await add_document(pool, document(i, self.SECTIONS)): document(i, self.SECTIONS) for i in range(self.DOCUMENTS)}
        async with QueueClient(self.url, self.producer) as queue:
            for doc in texts:
                await ingest.add_job(queue, doc, 1)

        seed = random.randrange(1 << 30)
        rnd = random.Random(seed)
        logs = Path(tempfile.mkdtemp())
        ready_at_kill, saved = [], [0]
        # ANCHOR: crash_kills
        for i in range(self.KILLS):
            worker = self.worker_process(pool_url, logs / f"{i}.log")
            await asyncio.sleep(rnd.uniform(1.0, 2.0))
            worker.kill()
            worker.wait()
            ready_at_kill.append(await one(pool, "select count(*) from documents where state = 'ready'"))
            if ready_at_kill[-1] == self.DOCUMENTS:
                break  # nothing left to interrupt
            saved.append(await one(pool, "select count(*) from embedding_writes"))
        # A worker that had saved something, with work left, was killed while working. The others were still starting.
        at_work = sum(a < b for a, b in zip(saved, saved[1:]))
        self.assertGreaterEqual(at_work, 3, f"too few kills hit a worker at work; ready {ready_at_kill}, saved {saved}")

        final = self.worker_process(pool_url, logs / "final.log")
        # ANCHOR_END: crash_kills
        self.addCleanup(lambda: (final.kill(), final.wait()))

        async def all_ready():
            return await one(pool, "select count(*) from documents where state = 'ready'") == self.DOCUMENTS

        try:
            await until(all_ready, 120, "every document ready")
        except AssertionError:
            raise AssertionError(f"seed {seed}, ready at each kill {ready_at_kill}, logs in {logs}")
        print(f"\ncrash test: seed {seed}, documents ready at each kill: {ready_at_kill}, killed at work: {at_work}", file=sys.stderr)

        # ANCHOR: crash_checks
        async with pool.connection() as conn:
            for doc, text in texts.items():
                got = await (
                    await conn.execute("select position, heading, text from passages where document_id = %s order by position", (doc,))
                ).fetchall()
                self.assertEqual(got, [(p.position, p.heading, p.text) for p in chunk.split(text)], "no passage missing or twice")
            twice = await (await conn.execute("select passage_id, count(*) from embedding_writes group by 1 having count(*) <> 1")).fetchall()
            self.assertEqual(twice, [], "numbers saved more than once for these passages")
            self.assertEqual(await one(pool, "select count(*) from passages where embedding is null"), 0)
            self.assertEqual(await one(pool, "select count(distinct passage_id) from embedding_writes"), self.SECTIONS * self.DOCUMENTS)
        # ANCHOR_END: crash_checks

    # ANCHOR: count_writes
    async def count_writes(self, pool):
        """Counts every save of a passage's numbers, in the test's own schema.

        The worker saves numbers right after computing them, without looking whether the passage has some already. So numbers computed
        again for a passage that had them would show up here as a second save. Only numbers computed and then lost with a killed worker,
        before any save, go uncounted: those passages had none.
        """
        async with pool.connection() as conn:
            await conn.execute("create table embedding_writes (passage_id bigint not null)")
            await conn.execute(
                """create function count_write() returns trigger language plpgsql as $$
                    begin insert into embedding_writes values (new.id); return new; end $$"""
            )
            await conn.execute(
                """create trigger count_write after update of embedding on passages
                    for each row when (new.embedding is not null) execute function count_write()"""
            )
    # ANCHOR_END: count_writes

    def worker_process(self, db_url: str, log: Path) -> subprocess.Popen:
        env = os.environ | {
            "DATABASE_URL": db_url,
            "QUEUE_URL": self.url,
            "QUEUE_PRODUCER_TOKEN": self.producer,
            "QUEUE_WORKER_TOKEN": self.worker,
            "EMBEDDER": "fake",
        }
        with open(log, "wb") as out:
            return subprocess.Popen([sys.executable, "-m", "rag", "work"], cwd=RAG, env=env, stdout=out, stderr=subprocess.STDOUT)


# ANCHOR_END: crash_test
