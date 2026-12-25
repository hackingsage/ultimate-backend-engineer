"""Everything at once: two real ledgers, the real broker, and our own programs, killed again and again while money moves and questions are asked.

At the end, every minute must match what the ledgers' own tables say. It needs Go, for the ledger, the broker and ingest.
"""

import asyncio
import contextlib
import json
import os
import random
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from collections import Counter
from datetime import UTC, datetime, timedelta
from pathlib import Path

import aiohttp
import psycopg

ROOT = Path(__file__).parents[2]
READ, WRITE = secrets.token_hex(16), secrets.token_hex(16)
TROUBLES = 12
MONEY = 1_000_000_000


def setUpModule():
    global bin
    folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
    unittest.addModuleCleanup(folder.cleanup)
    bin = Path(folder.name)
    for name, source in (("api", "api"), ("broker", "broker"), ("ingest", "analytics/ingest")):
        subprocess.run(["go", "build", "-o", str(bin / f"{name}.exe"), "."], cwd=ROOT / source, check=True)


def free_port() -> int:
    """Below 32768, where the system takes no ports for outgoing connections: a program must be able to come back to it."""
    while True:
        port = random.randrange(20000, 32000)
        with socket.socket() as s, contextlib.suppress(OSError):
            s.bind(("127.0.0.1", port))
            return port


class Program:
    """One that can be killed and started again."""

    def __init__(self, args: list, env: dict[str, str], log: Path):
        self.args, self.env, self.log, self.process = [str(a) for a in args], os.environ | env, log, None

    def start(self, **env: str) -> None:
        with self.log.open("ab") as out:
            self.process = subprocess.Popen(self.args, env=self.env | env, cwd=ROOT / "analytics", stdout=out, stderr=out)

    def kill(self) -> None:
        if self.process:
            self.process.kill()
            self.process.wait()
            self.process = None


class Ledger:
    """One of two, each with a schema of its own. They share the database and the broker, but not an outbox."""

    def __init__(self, case: "ChaosTest", name: str, broker: str):
        base = os.environ.get("TEST_DATABASE_URL") or case.fail("TEST_DATABASE_URL is not set; see the README's quick start")
        self.schema, port = "test_" + secrets.token_hex(8), free_port()
        case.db.execute(f"create schema {self.schema}")
        case.addCleanup(case.db.execute, f"drop schema {self.schema} cascade")
        self.url, self.broker, self.password = f"http://127.0.0.1:{port}", broker, secrets.token_hex(16)
        env = {"DATABASE_URL": f"{base}{'&' if '?' in base else '?'}search_path={self.schema}&pool_max_conns=10", "ADDR": f"127.0.0.1:{port}",
               "BROKER_URL": broker, "BROKER_PASSWORD": WRITE, "CACHE_ADDRS": ""}
        self.program = Program([bin / "api.exe", "serve"], env, case.logs / f"{name}.log")
        self.run("migrate")
        self.run("create-admin", "admin@example.com", input=self.password.encode())

    def run(self, *args: str, input: bytes = b"") -> None:
        subprocess.run([self.program.args[0], *args], env=self.program.env, input=input, check=True, capture_output=True)


class ChaosTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(folder.cleanup)
        self.logs, self.data = Path(folder.name), Path(folder.name) / "columns"
        self.rng = random.Random(seed := secrets.randbits(32))
        self.story, self.did = f"seed {seed}", Counter()
        self.db = psycopg.connect(os.environ.get("TEST_DATABASE_URL") or self.fail("TEST_DATABASE_URL is not set"), autocommit=True)
        self.addCleanup(self.db.close)

        port = free_port()
        self.broker_url = f"http://127.0.0.1:{port}"
        (self.logs / "broker.json").write_text(json.dumps({
            "addr": f"127.0.0.1:{port}", "data_dir": str(self.logs / "broker"), "write_password": WRITE, "read_password": READ,
            "topics": [{"name": "ledger.entries", "partitions": 4}]}))
        self.broker = self.started(Program([bin / "broker.exe", "serve", self.logs / "broker.json"], {}, self.logs / "broker.log"))
        self.ledgers = [Ledger(self, name, self.broker_url) for name in ("a", "b")]
        for ledger in self.ledgers:
            self.started(ledger.program)
        self.ingest = self.started(Program([bin / "ingest.exe"], {
            "ANALYTICS_DIR": str(self.data), "BROKER_URL": self.broker_url, "BROKER_PASSWORD": READ}, self.logs / "ingest.log"))
        # On Windows, a venv's python.exe only starts the real one. We must kill the real one.
        python, env = sys.executable, {}
        if sys.platform == "win32":
            python, env = sys._base_executable, {"__PYVENV_LAUNCHER__": sys.executable}
        self.url = f"http://127.0.0.1:{(port := free_port())}"
        self.serve = self.started(Program([python, "-m", "analytics", "serve"], env | {
            "ANALYTICS_DIR": str(self.data), "LISTEN": f"127.0.0.1:{port}", "ANALYTICS_PASSWORD": READ}, self.logs / "serve.log"))

    def started(self, program: Program) -> Program:
        program.start()
        self.addCleanup(program.kill)
        return program

    async def asyncSetUp(self):
        asyncio.get_running_loop().set_debug(False)
        self.http = aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(20))
        self.addAsyncCleanup(self.http.close)

    def broken(self, what: str) -> str:
        logs = "\n".join(f"--- {f.name}\n{f.read_text(errors='replace')[-1500:]}" for f in self.logs.glob("*.log"))
        return f"{what}\n{self.story}; {dict(self.did)}\n{logs}"

    async def until(self, check, seconds: float, what: str) -> None:
        end = time.monotonic() + seconds
        while not await check():
            if time.monotonic() > end:
                self.fail(self.broken(f"not in {seconds} s: {what}"))
            await asyncio.sleep(0.2)

    async def send(self, method: str, url: str, token: str, key: str = "", **body) -> dict:
        """Asks until it's answered: whoever we ask is being killed now and then. The key makes that safe."""
        headers = ({"Authorization": f"Bearer {token}"} if token else {}) | ({"Idempotency-Key": key} if key else {})
        end = time.monotonic() + 60
        while True:
            with contextlib.suppress(aiohttp.ClientError, TimeoutError):
                async with self.http.request(method, url, headers=headers, json=body or None) as resp:
                    if resp.status < 300:
                        return await resp.json()
                    if resp.status not in (409, 503):  # 409: the same request is still running
                        self.fail(self.broken(f"{method} {url}: {resp.status} {await resp.text()}"))
            if time.monotonic() > end:
                self.fail(self.broken(f"no answer for a minute: {method} {url}"))
            await asyncio.sleep(0.1)

    # ANCHOR: truth
    def truth(self) -> dict:
        """The same questions, answered by the ledgers' own tables."""
        transfers = " union all ".join(f"select kind, amount, created_at from {l.schema}.transfers" for l in self.ledgers)
        entries = " union all ".join(
            f"select e.account_id, e.amount, t.kind from {l.schema}.entries e join {l.schema}.transfers t on t.id = e.transfer_id "
            f"join {l.schema}.accounts a on a.id = e.account_id where a.user_id is not null" for l in self.ledgers)
        flow = self.db.execute(f"""select date_trunc('minute', created_at),
            count(*) filter (where kind = 'transfer'), coalesce(sum(amount) filter (where kind = 'transfer'), 0)::text,
            count(*) filter (where kind = 'deposit'), coalesce(sum(amount) filter (where kind = 'deposit'), 0)::text
            from ({transfers}) t group by 1""").fetchall()
        sizes = self.db.execute(f"""select count(*), min(amount)::text, percentile_disc(0.5) within group (order by amount)::text,
            percentile_disc(0.9) within group (order by amount)::text, percentile_disc(0.99) within group (order by amount)::text, max(amount)::text
            from ({transfers}) t where kind = 'transfer'""").fetchone()
        accounts = self.db.execute(f"""select account_id::text, count(*) filter (where kind = 'transfer'),
            coalesce(-sum(amount) filter (where amount < 0), 0)::text, coalesce(sum(amount) filter (where amount > 0), 0)::text
            from ({entries}) e group by 1""").fetchall()
        return {"flow": {minute.astimezone(UTC): tuple(row) for minute, *row in flow}, "sizes": sizes, "accounts": {a: tuple(row) for a, *row in accounts},
                "rows": self.db.execute(f"select count(*) from ({entries}) e").fetchone()[0]}
    # ANCHOR_END: truth

    async def shown(self) -> dict:
        """What we answer. The range never changes, so that answers of the same version can be compared."""
        range = {"currency": "INR", "from": self.begin.isoformat(), "to": (self.begin + timedelta(hours=1)).isoformat()}
        out, versions = {}, []
        for name, more in (("flow", {"step": "minute"}), ("sizes", {}), ("busiest", {"by": "transfers", "limit": "100"})):
            async with self.http.get(f"{self.url}/v1/{name}", params=range | more, headers={"Authorization": f"Bearer {READ}"}) as resp:
                answer = await resp.json()
                if resp.status == 503:
                    raise TimeoutError  # nothing taken in yet, or busy
                self.assertEqual(resp.status, 200, answer)
            version, result = answer["version"], (answer["result"], answer["missing"])
            self.assertEqual(self.said.setdefault((name, version), result), result, f"two answers from version {version}")
            versions.append(version)
            out[name], out["missing"] = answer["result"], answer["missing"]
        self.assertEqual(versions, sorted(versions), "an older version came back")
        flow = {datetime.fromisoformat(w["start"]): (w["transfers"], w["moved"], w["deposits"], w["deposited"]) for w in out["flow"]}
        return {"flow": {start: row for start, row in flow.items() if row != (0, "0", 0, "0")}, "sizes": tuple(out["sizes"][k] for k in (
            "count", "min", "median", "p90", "p99", "max")), "accounts": {a["account"]: (a["transfers"], a["sent"], a["received"]) for a in out["busiest"]},
            "missing": out["missing"]}

    async def curious(self) -> None:
        """Asks all the time. An answer may lack what's still on its way. It must never have more than the ledgers."""
        while True:
            with contextlib.suppress(aiohttp.ClientError, TimeoutError):
                said = await self.shown()
                true = await asyncio.to_thread(self.truth)
                self.did["answers"] += 1
                for start, row in said["flow"].items():
                    most = true["flow"].get(start, (0, "0", 0, "0"))
                    self.assertTrue(all(int(a) <= int(b) for a, b in zip(row, most)), f"{start}: we say {row}, the ledgers {most}")
                for account, row in said["accounts"].items():
                    self.assertTrue(all(int(a) <= int(b) for a, b in zip(row, true["accounts"][account])), account)
            await asyncio.sleep(0.2)

    # ANCHOR: trouble
    async def trouble(self) -> None:
        quiet = self.ledgers[1].program
        for n in range(TROUBLES):
            await asyncio.sleep(self.rng.uniform(2, 5))
            if n == 3:  # this one goes on, but nobody hears from it for a while: its events will be late
                quiet.kill()
                quiet.start(BROKER_URL="")
                self.did["sender off"] += 1
            if n == 9:
                quiet.kill()
                quiet.start()
            name = "ingest" if n % 3 else self.rng.choice(["broker", "a", "serve"])
            program = {"ingest": self.ingest, "broker": self.broker, "a": self.ledgers[0].program, "serve": self.serve}[name]
            program.kill()
            await asyncio.sleep(self.rng.uniform(0, 1))
            program.start()
            self.did[name] += 1
    # ANCHOR_END: trouble

    # ANCHOR: chaos
    async def test_everything_at_once(self):
        self.said: dict = {}
        self.begin = datetime.now(UTC).replace(second=0, microsecond=0)
        payers = []
        for ledger in self.ledgers:
            async def login(email: str) -> str:
                return (await self.send("POST", ledger.url + "/v1/sessions", "", email=email, password=ledger.password))["token"]

            await self.send("POST", ledger.url + "/v1/users", "", email="alice@example.com", password=ledger.password)
            alice, admin = await login("alice@example.com"), await login("admin@example.com")
            accounts = [(await self.send("POST", ledger.url + "/v1/accounts", alice, name="a", currency="INR"))["id"] for _ in range(6)]
            for a in accounts:
                await self.send("POST", ledger.url + "/v1/deposits", admin, secrets.token_hex(8), to_account=a, amount=MONEY, currency="INR")
            payers += [(ledger.url, alice, accounts)] * 4

        over = False

        async def pay(url: str, token: str, accounts: list[str]) -> None:
            while not over:
                source, target = self.rng.sample(accounts, 2)
                await self.send("POST", url + "/v1/transfers", token, secrets.token_hex(8), from_account=source, to_account=target,
                                amount=self.rng.randint(1, 10_000), currency="INR")
                await asyncio.sleep(self.rng.uniform(0, 0.1))

        async with asyncio.TaskGroup() as group:
            asking = group.create_task(self.curious())
            paying = [group.create_task(pay(*p)) for p in payers]
            await self.trouble()
            over = True
            await asyncio.gather(*paying)
            true = await asyncio.to_thread(self.truth)

            async def sent() -> bool:
                return all(self.db.execute(f"select count(*) from {l.schema}.outbox").fetchone()[0] == 0 for l in self.ledgers)

            async def right() -> bool:
                with contextlib.suppress(aiohttp.ClientError, TimeoutError):
                    said = await self.shown()
                    return not said["missing"] and all(said[k] == true[k] for k in ("flow", "sizes", "accounts"))
                return False

            await self.until(sent, 60, "the ledgers have sent everything")
            await self.until(right, 30, "our answers are the ledgers' own")
            # And once more, everything from the beginning. Not before the check: it would repair what we lost.
            for ledger in self.ledgers:
                await asyncio.to_thread(ledger.run, "events", "resend", "--since", "2000-01-01T00:00:00Z")
            await self.until(sent, 60, "the ledgers have sent everything again")
            await asyncio.sleep(3)  # the last repeats are on their way
            self.assertTrue(await right(), "and they stay so")
            asking.cancel()

        async with self.http.get(self.url + "/v1/status", headers={"Authorization": f"Bearer {READ}"}) as resp:
            status = await resp.json()
        self.assertEqual((status["rows"], status["holes"], status["losses"]), (true["rows"], 0, 0))
        self.assertGreater(status["late"], 0, "nothing came late, so this test has proved less than it should")
        self.assertGreater(self.did["answers"], 20)
        self.ingest.kill()
        subprocess.run([bin / "ingest.exe", "check"], env=self.ingest.env, check=True, capture_output=True)
        print(f"\nchaos: {self.story}; {dict(self.did)}; {true['rows']} events, {status['late']} late, {status['files']} files, "
              f"version {status['version']}", file=sys.stderr)
    # ANCHOR_END: chaos


if __name__ == "__main__":
    unittest.main()
