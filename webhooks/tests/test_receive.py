"""The example receiver: counts every event once, whatever comes twice, late, in the wrong order or from somebody else."""

import json
import os
import random
import socket
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.request
from pathlib import Path
from unittest import mock

from aiohttp.test_utils import TestClient, TestServer

from tests.helpers import SelectorLoopTestCase
from webhooks import sign
from webhooks.receive import Receiver

SECRET = sign.secret(b"m" * 32, "e", 2)
OLD_SECRET = sign.secret(b"m" * 32, "e", 1)
COMMAND = "import sys; from webhooks.receive import main_receive; main_receive(None, sys.argv[1:])"


def news(entry: int, balance: int, account: str = "a", **changes) -> bytes:
    data = {"entry": entry, "previous": entry - 1, "account": account, "amount": 1, "balance_after": balance}
    return json.dumps({"type": "account.entry", "timestamp": "2026-12-22T10:00:00Z", "data": data} | changes).encode()


def signed(id: str, body: bytes, secrets=(SECRET,), age: int = 0) -> dict[str, str]:
    return sign.headers(id, int(time.time()) - age, body, list(secrets))


class ReceiveTest(SelectorLoopTestCase):
    async def start(self, file: str = ":memory:") -> Receiver:
        receiver = Receiver(SECRET, file)
        self.addCleanup(receiver.db.close)
        self.client = TestClient(TestServer(receiver.app()))
        await self.client.start_server()
        self.addAsyncCleanup(self.client.close)
        return receiver

    async def post(self, headers: dict, body: bytes) -> int:
        async with self.client.post("/", data=body, headers=headers) as response:
            return response.status

    async def send(self, id: str, body: bytes, **options) -> int:
        return await self.post(signed(id, body, **options), body)

    async def shown(self) -> list[tuple]:
        async with self.client.get("/") as response:
            return [tuple(row.values()) for row in await response.json()]

    async def test_repeats_and_wrong_order(self):
        await self.start()
        for entry, balance in ((1, 10), (3, 30), (2, 99), (3, 30), (1, 10)):
            self.assertEqual(await self.send(f"entry_{entry}", news(entry, balance)), 204)
        self.assertEqual(await self.send("entry_4", news(4, 7, "b")), 204)
        self.assertEqual(await self.shown(), [("a", 3, 3, 30), ("b", 1, 4, 7)])

    async def test_calls_that_are_not_from_us(self):
        await self.start()
        body = news(1, 10)
        good = signed("entry_1", body)
        for name, status in {
            "old": await self.send("entry_1", body, age=400),
            "from the future": await self.send("entry_1", body, age=-400),
            "changed": await self.post(good, news(1, 1_000_000)),
            "a secret of somebody else": await self.send("entry_1", body, secrets=[sign.secret(b"m" * 32, "x", 2)]),
            "unsigned": await self.post({}, body),
        }.items():
            self.assertEqual(status, 401, name)
        self.assertEqual(await self.shown(), [])
        self.assertEqual(await self.post(good, body), 204)  # none of them made us remember the id

    async def test_two_signatures_during_a_rotation(self):
        await self.start()
        self.assertEqual(await self.send("entry_1", news(1, 10), secrets=[OLD_SECRET, SECRET]), 204)
        self.assertEqual(await self.send("entry_2", news(2, 20), secrets=[SECRET, OLD_SECRET]), 204)
        self.assertEqual(await self.send("entry_3", news(3, 30), secrets=[OLD_SECRET]), 401)
        self.assertEqual(await self.shown(), [("a", 2, 2, 20)])

    async def test_pings_and_unknown_types(self):
        await self.start()
        self.assertEqual(await self.send("ping_1", b'{"type": "webhook.ping", "timestamp": "2026-12-22T10:00:00Z", "data": {}}'), 204)
        self.assertEqual(await self.send("other_1", b'{"type": "account.renamed", "timestamp": "2026-12-22T10:00:00Z", "data": {"x": 1}}'), 204)
        self.assertEqual(await self.shown(), [])

    async def test_too_long(self):
        await self.start()
        self.assertEqual(await self.send("entry_1", news(1, 10, padding="x" * 100_000)), 413)

    async def test_failing_in_the_middle_of_the_work(self):
        receiver = await self.start()
        real = receiver.work

        def fails(entry):
            real(entry)
            raise RuntimeError("the power went out")

        with mock.patch.object(receiver, "work", fails), self.assertLogs("aiohttp.server", "ERROR"):
            self.assertEqual(await self.send("entry_1", news(1, 10)), 500)
        self.assertEqual(await self.shown(), [])
        self.assertEqual(await self.send("entry_1", news(1, 10)), 204)  # the repeat isn't taken for something it has done
        self.assertEqual(await self.shown(), [("a", 1, 1, 10)])

    async def test_dying_between_the_work_and_the_answer(self):
        with tempfile.TemporaryDirectory() as folder:
            file = str(Path(folder) / "received.db")
            first = Receiver(SECRET, file)
            first.take("entry_1", json.loads(news(1, 10)))
            first.db.close()  # no answer was sent, so the call comes again, to the program that was started after it
            second = await self.start(file)
            self.assertEqual(await self.send("entry_1", news(1, 10)), 204)
            self.assertEqual(await self.shown(), [("a", 1, 1, 10)])
            second.db.close()


def free_port() -> int:
    # Below 32768: above it, the system gives ports to connections, and could take ours between two starts.
    while True:
        port = random.randrange(20000, 32000)
        with socket.socket() as s:
            try:
                s.bind(("127.0.0.1", port))
                return port
            except OSError:
                continue


class KilledTest(unittest.TestCase):
    def test_killed_at_random_moments(self):
        """The real program, killed again and again. We send each event until it's accepted, as deliver does."""
        with tempfile.TemporaryDirectory() as folder:
            port, file = free_port(), str(Path(folder) / "received.db")
            process = None
            # On Windows, a venv's python.exe only starts the real one and waits. We'd kill the one that waits, and the real one would
            # live a little longer. So we start the real one, in the way that multiprocessing does it.
            python, env = sys.executable, dict(os.environ)
            if sys.platform == "win32":
                python, env["__PYVENV_LAUNCHER__"] = sys._base_executable, sys.executable

            def start():
                nonlocal process
                process = subprocess.Popen(
                    [python, "-c", COMMAND, str(port), SECRET, file], env=env,
                    cwd=Path(__file__).parents[1], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                )

            def stop():
                process.kill()
                process.wait()

            def send(entry: int) -> bool:
                body = news(entry, entry * 10)
                request = urllib.request.Request(f"http://127.0.0.1:{port}/", body, signed(f"entry_{entry}", body))
                try:
                    with urllib.request.urlopen(request, timeout=5) as response:
                        return response.status == 204
                except OSError:
                    return False

            start()
            try:
                deadline = time.monotonic() + 90
                kill_at, kills = time.monotonic() + 1.5, 0
                entry, up = 1, False
                while entry <= 300 or kills < 6 or not up:  # up: it's running again after the last kill
                    self.assertLess(time.monotonic(), deadline)
                    if kills < 6 and time.monotonic() > kill_at:
                        stop()
                        start()
                        kills += 1
                        kill_at = time.monotonic() + random.uniform(1, 2)
                    if up := send(entry):
                        entry += 1
                with urllib.request.urlopen(f"http://127.0.0.1:{port}/", timeout=5) as response:
                    shown = json.load(response)
            finally:
                stop()
            last = entry - 1
            self.assertEqual(shown, [{"account": "a", "events": last, "entry": last, "balance": last * 10}])
