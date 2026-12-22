"""The client against the real job queue, built from ../queue. Other tests start it with start_queue too."""

import json
import os
import secrets
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

import psycopg

from rag.queue import LeaseLost, QueueClient, QueueError
from tests.helpers import SelectorLoopTestCase

QUEUE_SOURCE = Path(__file__).resolve().parents[2] / "queue"
_program: Path | None = None


def start_queue(case: unittest.TestCase, lease: str = "30s") -> tuple[str, str, str]:
    """Builds the queue once, starts it over a schema of its own, and returns (url, producer token, worker token)."""
    global _program
    base = os.environ.get("QUEUE_TEST_DATABASE_URL")
    if not base:
        case.fail("QUEUE_TEST_DATABASE_URL is not set; it is the queue's test database, like its own TEST_DATABASE_URL")
    if _program is None:
        program = Path(tempfile.mkdtemp()) / "queue.exe"
        subprocess.run(["go", "build", "-o", str(program), "."], cwd=QUEUE_SOURCE, check=True, capture_output=True)
        _program = program

    schema = "test_" + secrets.token_hex(8)
    with psycopg.connect(base, autocommit=True) as conn:
        conn.execute(f"create schema {schema}")

    def drop():
        with psycopg.connect(base, autocommit=True) as conn:
            conn.execute(f"drop schema {schema} cascade")

    case.addCleanup(drop)
    producer, worker = secrets.token_hex(16), secrets.token_hex(16)
    sep = "&" if "?" in base else "?"
    env = os.environ | {
        "DATABASE_URL": f"{base}{sep}search_path={schema}&pool_max_conns=4",
        "ADDR": "127.0.0.1:0",
        "PRODUCER_TOKEN": producer,
        "WORKER_TOKEN": worker,
        "LEASE": lease,
    }
    subprocess.run([_program, "migrate"], env=env, check=True, capture_output=True)
    server = subprocess.Popen([_program, "serve"], env=env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)

    def stop():
        server.kill()
        server.wait()
        server.stdout.close()

    case.addCleanup(stop)
    first = server.stdout.readline()
    if not first:
        case.fail("the queue didn't start")
    threading.Thread(target=server.stdout.read, daemon=True).start()  # a full pipe would stop it
    return "http://" + json.loads(first)["addr"], producer, worker


class QueueClientTest(SelectorLoopTestCase):
    def setUp(self):
        self.url, self.producer, self.worker = start_queue(self)  # here, not in asyncSetUp: it blocks while the queue starts

    async def asyncSetUp(self):
        self.q = await QueueClient(self.url, self.producer, self.worker, queue="rag", worker="test").__aenter__()
        self.addAsyncCleanup(self.q.__aexit__)

    async def test_add_twice_gives_the_same_job(self):
        first = await self.q.add("rag.ingest", {"document": "d", "attempt": 1}, "d:1")
        again = await self.q.add("rag.ingest", {"document": "d", "attempt": 1}, "d:1")
        self.assertEqual((first["id"], first["state"]), (again["id"], "ready"))
        with self.assertRaises(QueueError) as e:
            await self.q.add("rag.ingest", {"document": "d", "attempt": 2}, "d:1")
        self.assertEqual(e.exception.code, "unique_key_reused")

    async def test_lease_renew_complete(self):
        job = await self.q.add("rag.ingest", {"n": 1}, "k")
        [lease] = await self.q.lease(max=5, wait_seconds=0)
        self.assertEqual((lease["job"]["id"], lease["job"]["payload"], lease["job"]["attempt"]), (job["id"], {"n": 1}, 1))
        self.assertEqual(await self.q.renew(lease["token"]), 30)
        await self.q.complete(lease["token"])
        await self.q.complete(lease["token"])  # safe to repeat
        with self.assertRaises(LeaseLost):
            await self.q.renew(lease["token"])
        self.assertEqual((await self.q.add("rag.ingest", {"n": 1}, "k"))["state"], "done")
        self.assertEqual(await self.q.lease(wait_seconds=0), [])

    async def test_fail_for_good(self):
        await self.q.add("rag.ingest", {"n": 1}, "k")
        [lease] = await self.q.lease(wait_seconds=0)
        await self.q.fail(lease["token"], "boom", for_good=True)
        job = await self.q.add("rag.ingest", {"n": 1}, "k")
        self.assertEqual((job["state"], job["last_error"]), ("dead", "boom"))

    async def test_wrong_token_and_nobody_there(self):
        async with QueueClient(self.url, "wrong-token-1234", "wrong-token-1234") as q:
            with self.assertRaises(QueueError) as e:
                await q.add("rag.ingest", {}, "k")
            self.assertEqual(e.exception.status, 401)
            self.assertNotIn("wrong-token", str(e.exception))
        async with QueueClient("http://127.0.0.1:1") as q:
            with self.assertRaises(QueueError) as e:
                await q.lease(wait_seconds=0)
            self.assertEqual(e.exception.code, "unreachable")


if __name__ == "__main__":
    unittest.main()
