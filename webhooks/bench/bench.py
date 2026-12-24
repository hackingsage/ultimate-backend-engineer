"""Measures the webhooks with the real ledger and broker, and quick receivers on the same machine.

    TEST_DATABASE_URL=... python -m bench.bench

It borrows the programs and helpers of tests/test_chaos.py, and kills nothing.
"""

import asyncio
import json
import secrets
import statistics
import sys
import time
import unittest

from aiohttp import web

from tests import test_chaos
from tests.test_chaos import free_port

ROUNDS = 3


def setUpModule():
    test_chaos.setUpModule()


class Bench(test_chaos.ChaosTest):
    test_everything_at_once = None

    async def asyncSetUp(self):
        # unittest runs asyncio in its debug mode. The receivers live in this process, and would be what we measure.
        asyncio.get_running_loop().set_debug(False)
        await super().asyncSetUp()
        self.came: dict[str, asyncio.Future] = {}  # transfer: when its news reached the quick receiver
        self.count = 0
        self.hangs = 14.0
        app = web.Application()
        app.router.add_post("/quick", self.quick)
        app.router.add_post("/hanging/{n}", self.hanging)
        runner = web.AppRunner(app, access_log=None)
        await runner.setup()
        self.addAsyncCleanup(runner.cleanup)
        self.port = free_port()
        await web.TCPSite(runner, "127.0.0.1", self.port, backlog=1024).start()

    async def quick(self, request: web.Request) -> web.Response:
        message = await request.json()
        self.count += message["type"] == "account.entry"
        came = self.came.get(message["data"].get("transfer"))
        if came is not None and not came.done():
            came.set_result(time.perf_counter())
        return web.Response(status=204)

    async def hanging(self, request: web.Request) -> web.Response:
        await request.read()
        await asyncio.sleep(self.hangs)
        return web.Response(status=204)

    async def register(self, token: str, path: str, accounts: list[str]) -> str:
        made = await self.ask("POST", self.hooks + "/v1/endpoints", token, url=f"http://127.0.0.1:{self.port}/{path}", accounts=accounts)
        return made["id"]

    async def pay(self, token: str, source: str, target: str) -> tuple[str, float]:
        made = await self.ask("POST", self.at + "/v1/transfers", token, secrets.token_hex(8), from_account=source, to_account=target, amount=1, currency="INR")
        return made["id"], time.perf_counter()

    async def latency(self, token: str, a: str, b: str, n: int = 40) -> list[float]:
        """Milliseconds from the ledger's answer until the receiver has the news, one transfer after the other."""
        out = []
        for _ in range(n):
            await asyncio.sleep(0.05 + secrets.randbelow(100) / 1000)  # not in step with anybody's polling
            headers = {"Authorization": f"Bearer {token}", "Idempotency-Key": secrets.token_hex(8)}
            body = {"from_account": a, "to_account": b, "amount": 1, "currency": "INR"}
            async with self.http.post(self.at + "/v1/transfers", headers=headers, json=body) as resp:
                id, answered = (await resp.json())["id"], time.perf_counter()
            self.came[id] = asyncio.get_running_loop().create_future()
            # It may have come before we asked for it. Then the other entry of the same transfer brings it a moment later.
            out.append(max(0.0, (await asyncio.wait_for(self.came[id], 60) - answered) * 1000))
        return out

    async def test_bench(self):
        token, (a, b, *others) = await self.customer("alice@example.com", 8)
        admin, _ = await self.customer("admin@example.com", 0)
        for account in (a, b, *others):
            await self.ask("POST", self.at + "/v1/deposits", admin, secrets.token_hex(8), to_account=account, amount=1_000_000, currency="INR")
        await self.register(token, "quick", [a, b])

        def show(name: str, values: list[float]) -> None:
            v = sorted(values)
            print(f"{name}: median {statistics.median(v):.0f} ms, p95 {v[int(len(v) * 0.95)]:.0f}, max {v[-1]:.0f} (n={len(v)})", file=sys.stderr, flush=True)

        for r in range(ROUNDS):
            show(f"latency, round {r + 1}", await self.latency(token, a, b))

        # Thirty addresses that answer after 14 seconds, each with a queue of its own.
        for n in range(30):
            await self.register(token, f"hanging/{n}", [others[n % len(others)]])  # five for each: an account may have ten
        for n in range(100):
            await self.pay(token, others[n % len(others)], others[(n + 1) % len(others)])
        await asyncio.sleep(3)
        for r in range(ROUNDS):
            show(f"latency beside 30 addresses that hang for {self.hangs:g} s, round {r + 1}", await self.latency(token, a, b))

        # Throughput: events that wait in the table already, for one address and many lanes, sent by two deliverers.
        for lanes, addresses in ((100, 1), (100, 10), (100, 50)):
            for r in range(ROUNDS):
                rate = await self.throughput(lanes, addresses)
                print(f"throughput, {addresses} addresses with {lanes} accounts each, round {r + 1}: {rate:.0f} calls/s", file=sys.stderr, flush=True)

    async def throughput(self, lanes: int, addresses: int, total: int = 4000) -> float:
        per_lane = max(1, total // (lanes * addresses))
        async with self.pool.connection() as conn:
            await conn.execute("update endpoints set state = 'disabled'")
            await conn.execute(
                """with e as (insert into endpoints (url, state, slow, quick_calls, state_since) select %s, 'disabled', false, 10, now() from generate_series(1, %s) returning id),
                        l as (insert into lanes (endpoint_id, account, next_at) select e.id, gen_random_uuid(), now() from e, generate_series(1, %s) returning endpoint_id, account),
                        n as (select endpoint_id, account, 1000000000 + (random() * 8e18)::bigint as entry from l, generate_series(1, %s)),
                        ev as (insert into events (entry, account, previous, body, released_at) select entry, account, 0, %s, now() from n returning entry)
                   select count(*) from ev""",
                (f"http://127.0.0.1:{self.port}/quick", addresses, lanes, per_lane, json.dumps({"entry": 1, "transfer": "t", "time": "2026-12-22T10:00:00Z"})),
            )
            await conn.execute(
                """insert into deliveries (endpoint_id, account, entry) select l.endpoint_id, l.account, e.entry from lanes l join events e using (account)
                   where e.entry > 1000000000 and not exists (select 1 from deliveries d where d.entry = e.entry)""")
        n, self.count = per_lane * lanes * addresses, 0
        start = time.perf_counter()
        async with self.pool.connection() as conn:
            await conn.execute("update endpoints e set state = 'active' where exists (select 1 from deliveries d where d.endpoint_id = e.id and d.entry > 1000000000 and d.state = 'pending')")
        while self.count < n:
            await asyncio.sleep(0.01)
        return n / (time.perf_counter() - start)


if __name__ == "__main__":
    unittest.main()
