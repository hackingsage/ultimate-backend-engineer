"""Everything at once: the real ledger, the real broker, and our own programs, killed again and again while customers' servers misbehave.

At the end, every receiver must know what the ledger knows, and must have heard of each account's entries in order.
It needs Go, for the ledger and the broker.
"""

import asyncio
import contextlib
import json
import os
import random
import secrets
import subprocess
import sys
import tempfile
import time
import unittest
from collections import Counter, defaultdict
from pathlib import Path

import aiohttp
from aiohttp import web

from tests import test_read
from tests.helpers import SelectorLoopTestCase, test_url
from tests.test_read import READ, ROOT, WRITE, BrokerProcess, free_port
from webhooks import db, sign

TRANSFERS = 1000
KILLS = 10


def setUpModule():
    global api
    test_read.setUpModule()  # builds the broker
    folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
    unittest.addModuleCleanup(folder.cleanup)
    api = str(Path(folder.name) / "api.exe")
    subprocess.run(["go", "build", "-o", api, "."], cwd=ROOT / "api", check=True)


class Program:
    """One of ours, or the ledger, which can be killed and started again."""

    def __init__(self, args: list[str], env: dict[str, str], log: Path, ready: str = ""):
        self.args, self.env, self.log, self.ready, self.process = args, env, log, ready, None

    @classmethod
    def ours(cls, command: str, env: dict[str, str], log: Path) -> "Program":
        # On Windows, a venv's python.exe only starts the real one. We must kill the real one: see test_receive.py.
        python = sys.executable
        if sys.platform == "win32":
            python, env = sys._base_executable, env | {"__PYVENV_LAUNCHER__": sys.executable}
        return cls([python, "-m", "webhooks", command], env, log)

    def start(self) -> None:
        with self.log.open("ab") as out:
            self.process = subprocess.Popen(self.args, env=self.env, cwd=ROOT / "webhooks", stdout=out, stderr=out)

    def kill(self) -> None:
        if self.process:
            self.process.kill()
            self.process.wait()
            self.process = None


# ANCHOR: shop
class Shop:
    """A customer's server. It follows the published rules, and misbehaves in every other way."""

    def __init__(self, rng: random.Random, trouble: float):
        self.rng, self.trouble, self.secret = rng, trouble, ""
        self.seen: set[str] = set()
        self.entries: dict[str, set[int]] = defaultdict(set)
        self.balance: dict[str, tuple[int, int]] = {}  # account: the highest entry, and the balance after it
        self.heard: dict[str, list[int]] = defaultdict(list)  # account: entries in the order in which we first heard of them
        self.did: Counter[str] = Counter()

    async def post(self, request: web.Request) -> web.Response:
        body = await request.read()
        id = sign.verify(request.headers, body, self.secret, int(time.time()))  # a bad signature fails the test: see did
        message = json.loads(body)
        if message["type"] == "account.entry" and message["data"]["entry"] not in self.heard[message["data"]["account"]]:
            self.heard[message["data"]["account"]].append(message["data"]["entry"])
        mood = self.rng.random()
        if mood < self.trouble * 0.4:
            self.did["refused"] += 1
            return web.Response(status=503)
        if mood < self.trouble * 0.42:
            self.did["hung"] += 1
            await asyncio.sleep(2.5)  # long enough to count as slow
        if message["type"] == "account.entry" and id not in self.seen:
            self.seen.add(id)
            entry = message["data"]
            self.entries[entry["account"]].add(entry["entry"])
            self.balance[entry["account"]] = max(self.balance.get(entry["account"], (0, 0)), (entry["entry"], entry["balance_after"]))
        elif message["type"] == "account.entry":
            self.did["heard twice"] += 1
        if self.trouble * 0.42 <= mood < self.trouble * 0.9:
            self.did["lied"] += 1  # the work is done, and we say that it isn't
            return web.Response(status=500)
        if self.trouble * 0.9 <= mood < self.trouble:
            self.did["hung up"] += 1
            request.transport.abort()
        return web.Response(status=204)
# ANCHOR_END: shop


class ChaosTest(SelectorLoopTestCase):
    async def asyncSetUp(self):
        folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(folder.cleanup)
        self.logs = Path(folder.name)
        self.rng = random.Random(seed := secrets.randbits(32))
        self.story = f"seed {seed}"
        self.http = aiohttp.ClientSession(connector=aiohttp.TCPConnector(limit=0))
        self.addAsyncCleanup(self.http.close)

        self.broker = BrokerProcess(self.logs)
        self.broker.start()
        self.addCleanup(self.broker.kill)

        # The ledger, sending its events to the broker.
        self.at = f"http://127.0.0.1:{(port := free_port())}"
        url = test_url(self).replace("options=-csearch_path%3D", "search_path=") + "&pool_max_conns=10"
        env = os.environ | {"DATABASE_URL": url, "ADDR": f"127.0.0.1:{port}", "BROKER_URL": self.broker.url, "BROKER_PASSWORD": WRITE, "CACHE_ADDRS": ""}
        self.password = secrets.token_hex(16)
        subprocess.run([api, "migrate"], env=env, check=True, capture_output=True)
        subprocess.run([api, "create-admin", "admin@example.com"], env=env, check=True, capture_output=True, input=self.password.encode())
        self.start(Program([api, "serve"], env, self.logs / "ledger.log"))

        # Our own programs.
        url = test_url(self)
        self.pool = await db.connect(url, max_size=3)
        self.addAsyncCleanup(self.pool.close)
        await db.migrate(self.pool)
        self.hooks = f"http://127.0.0.1:{(port := free_port())}"
        env = os.environ | {"DATABASE_URL": url, "BROKER_URL": self.broker.url, "BROKER_PASSWORD": READ, "LEDGER_URL": self.at,
                            "SECRET_KEY": secrets.token_hex(32), "ADDR": f"127.0.0.1:{port}", "ALLOW_NETWORKS": "127.0.0.1/32"}
        self.start(Program.ours("serve", env, self.logs / "serve.log"))
        self.ours = [self.start(Program.ours(command, env, self.logs / f"{command}{n}.log")) for command in ("read", "deliver") for n in (1, 2)]
        await self.until(lambda: self.up(self.at + "/readyz"), 30, "the ledger answers")
        await self.until(lambda: self.up(self.hooks + "/healthz"), 30, "our API answers")

    def start(self, program: Program) -> Program:
        program.start()
        self.addCleanup(program.kill)
        return program

    async def up(self, url: str) -> bool:
        with contextlib.suppress(aiohttp.ClientError):
            async with self.http.get(url) as resp:
                return resp.status == 200
        return False

    async def until(self, check, seconds: float, what: str) -> None:
        end = time.monotonic() + seconds
        while not await check():
            if time.monotonic() > end:
                logs = "\n".join(f"--- {f.name}\n{f.read_text(errors='replace')[-1500:]}" for f in self.logs.glob("*.log"))
                raise AssertionError(f"not in {seconds} s: {what}\n{self.story}\n{logs}")
            await asyncio.sleep(0.1)

    async def ask(self, method: str, url: str, token: str = "", key: str = "", /, **json_body) -> dict:
        headers = {"Authorization": f"Bearer {token}"} if token else {}
        if key:
            headers["Idempotency-Key"] = key
        async with self.http.request(method, url, headers=headers, json=json_body or None) as resp:
            self.assertLess(resp.status, 300, f"{method} {url}: {await resp.text()}")
            return await resp.json() if resp.content_type == "application/json" else {}

    async def customer(self, email: str, accounts: int) -> tuple[str, list[str]]:
        login = {"email": email, "password": self.password}
        if not email.startswith("admin"):
            await self.ask("POST", self.at + "/v1/users", **login)
        token = (await self.ask("POST", self.at + "/v1/sessions", **login))["token"]
        made = [await self.ask("POST", self.at + "/v1/accounts", token, name="a", currency="INR") for _ in range(accounts)]
        return token, [a["id"] for a in made]

    async def shops(self, tokens: dict[str, list[str]]) -> dict[str, tuple[Shop, list[str]]]:
        """Three servers for each customer: a good one, a bad one, and one that only hears of the first account."""
        app, shops = web.Application(), {}
        port = free_port()
        for c, (token, accounts) in enumerate(tokens.items()):
            for name, trouble, which in ((f"good{c}", 0.0, accounts), (f"bad{c}", 0.3, accounts), (f"small{c}", 0.1, accounts[:1])):
                shop = Shop(random.Random(self.rng.random()), trouble)
                app.router.add_post(f"/{name}", shop.post)
                made = await self.ask("POST", self.hooks + "/v1/endpoints", token, url=f"http://127.0.0.1:{port}/{name}", accounts=which)
                shop.secret = made["secret"]
                shops[name] = (shop, which)
        runner = web.AppRunner(app, access_log=None)
        await runner.setup()
        self.addAsyncCleanup(runner.cleanup)
        await web.TCPSite(runner, "127.0.0.1", port).start()
        return shops

    async def hurry(self) -> None:
        """Waiting for minutes and hours is tested elsewhere. Here, time runs faster for every pause, but never for a lease."""
        while True:
            with contextlib.suppress(Exception):
                async with self.pool.connection() as conn:
                    await conn.execute("update lanes set next_at = now() where next_at > now() + interval '0.1 s' and token is null")
                    await conn.execute("update endpoints set next_ping_at = now() where next_ping_at > now() + interval '0.1 s' and state = 'paused'")
            await asyncio.sleep(0.1)

    # ANCHOR: chaos
    async def test_everything_at_once(self):
        customers = dict([await self.customer("alice@example.com", 4), await self.customer("bob@example.com", 4)])
        admin, _ = await self.customer("admin@example.com", 0)
        accounts = [a for of_one in customers.values() for a in of_one]
        shops = await self.shops(customers)
        for account in accounts:
            await self.ask("POST", self.at + "/v1/deposits", admin, secrets.token_hex(8), to_account=account, amount=1_000_000, currency="INR")

        async def pay(n: int) -> None:
            rng = random.Random(self.rng.random() + n)
            for _ in range(TRANSFERS // 10):
                token, own = rng.choice(list(customers.items()))
                source = rng.choice(own)
                target = rng.choice([a for a in accounts if a != source])
                await self.ask("POST", self.at + "/v1/transfers", token, secrets.token_hex(8),
                               from_account=source, to_account=target, amount=rng.randint(1, 100), currency="INR")
                await asyncio.sleep(rng.random() * 0.1)

        # ANCHOR: killing
        hurry = asyncio.create_task(self.hurry())
        paying = [asyncio.create_task(pay(n)) for n in range(10)]
        killed = Counter()
        for _ in range(KILLS):
            await asyncio.sleep(self.rng.uniform(0.5, 1.5))
            victim = self.rng.choice([*self.ours, self.broker])
            victim.kill()
            await asyncio.sleep(self.rng.uniform(0, 0.5))
            victim.start()
            killed["broker" if victim is self.broker else victim.args[-1]] += 1
        await asyncio.gather(*paying)
        # ANCHOR_END: killing
        self.story += f"; killed {dict(killed)}"

        truth = await self.truth(customers)
        self.assertEqual(sum(len(entries) for entries, _ in truth.values()), 2 * (TRANSFERS // 10 * 10) + len(accounts))

        # ANCHOR: checking
        async def all_heard() -> bool:
            return all(shop.entries[a] == set(truth[a][0]) for shop, which in shops.values() for a in which)

        missing = lambda: {f"{name} {a[-4:]}": len(set(truth[a][0]) - shop.entries[a]) for name, (shop, which) in shops.items() for a in which}
        # Not a tight limit: a busy machine may be slow. What counts is that it gets on. (Three of these tests at once took 3 minutes.)
        end = time.monotonic() + 600
        while not await all_heard():
            self.assertLess(time.monotonic(), end, f"it hardly gets on; {self.story}")
            before = missing()
            await asyncio.sleep(1)
            await self.until(lambda: asyncio.sleep(0, missing() != before or not any(missing().values())), 45, f"anything new; still missing {before}")
        hurry.cancel()
        for name, (shop, which) in shops.items():
            for account in which:
                entries, balance = truth[account]
                self.assertEqual(shop.balance[account], (entries[-1], balance), f"{name}: the balance; {self.story}")
                self.assertEqual(shop.heard[account], entries, f"{name}: heard of them for the first time in another order; {self.story}")
            self.assertEqual(set(shop.entries), set(which), f"{name}: news of an account that isn't its own")
        # ANCHOR_END: checking
    # ANCHOR_END: chaos
        async with self.pool.connection() as conn:
            states = await (await conn.execute("select state, count(*) from deliveries group by 1")).fetchall()
            waiting = await (await conn.execute("select count(*) from events where released_at is null")).fetchone()
        self.assertEqual((len(states), states[0][0] in ("delivered", "pending"), waiting), (len(states), True, (0,)))
        self.assertNotIn("given_up", dict(states))
        did = sum((shop.did for shop, _ in shops.values()), Counter())
        print(f"\nchaos: {self.story}; {sum(len(shop.seen) for shop, _ in shops.values())} deliveries; the shops {dict(did)}", file=sys.stderr)

    async def truth(self, customers: dict[str, list[str]]) -> dict[str, tuple[list[int], int]]:
        """What the ledger says: each account's entries in order, and its balance."""
        out = {}
        for token, accounts in customers.items():
            for account in accounts:
                entries, cursor = [], ""
                while True:
                    page = await self.ask("GET", f"{self.at}/v1/accounts/{account}/entries?limit=100{cursor}", token)
                    entries += [e["id"] for e in page["entries"]]
                    if not page.get("next_cursor"):
                        break
                    cursor = f"&cursor={page['next_cursor']}"
                balance = (await self.ask("GET", f"{self.at}/v1/accounts/{account}", token))["balance"]
                out[account] = (sorted(entries), balance)
        return out
