"""How long from a transfer until it's in the answer, and how many events per second ingest takes in. Real ledger, real broker.

python -m unittest bench.live       It needs what the main test needs, and nothing else running.
"""

import asyncio
import json
import secrets
import statistics
import sys
import time
import uuid
from datetime import UTC, datetime

from tests import test_chaos

ROUNDS, TRANSFERS, FLOOD = 3, 40, 1_000_000


def setUpModule():
    test_chaos.setUpModule()


def show(*what) -> None:
    print(*what, file=sys.stderr, flush=True)


class Live(test_chaos.ChaosTest):
    test_everything_at_once = None

    async def status(self) -> dict:
        async with self.http.get(self.url + "/v1/status", headers={"Authorization": f"Bearer {test_chaos.READ}"}) as resp:
            return await resp.json() if resp.status == 200 else {"rows": 0}

    async def test_live(self):
        self.said, self.begin, ledger = {}, datetime.now(UTC).replace(second=0, microsecond=0), self.ledgers[0]
        self.ledgers[1].program.kill()

        async def login(email: str) -> str:
            return (await self.send("POST", ledger.url + "/v1/sessions", "", email=email, password=ledger.password))["token"]

        await self.send("POST", ledger.url + "/v1/users", "", email="alice@example.com", password=ledger.password)
        alice, admin = await login("alice@example.com"), await login("admin@example.com")
        a, b = [(await self.send("POST", ledger.url + "/v1/accounts", alice, name="a", currency="INR"))["id"] for _ in range(2)]
        await self.send("POST", ledger.url + "/v1/deposits", admin, secrets.token_hex(8), to_account=a, amount=1_000_000, currency="INR")

        async def there(n: int) -> bool:
            try:
                return (await self.shown())["sizes"][0] == n
            except TimeoutError:
                return False

        count = 0
        for r in range(ROUNDS):
            took = []
            for _ in range(TRANSFERS):
                await asyncio.sleep(secrets.randbelow(1000) / 1000)  # not in step with ingest's seconds
                await self.send("POST", ledger.url + "/v1/transfers", alice, secrets.token_hex(8), from_account=a, to_account=b, amount=1, currency="INR")
                start, count = time.perf_counter(), count + 1
                while not await there(count):
                    await asyncio.sleep(0.01)
                took.append(time.perf_counter() - start)
            took.sort()
            show(f"from the ledger's answer to ours, round {r + 1}: median {statistics.median(took):.2f} s, p95 {took[int(len(took) * 0.95)]:.2f}, max {took[-1]:.2f}")

        # Events of 1,000 accounts wait in the broker, and ingest starts.
        for r in range(ROUNDS):
            self.ingest.kill()
            accounts, last = [str(uuid.uuid4()) for _ in range(1000)], [0] * 1000
            now, batch = datetime.now(UTC).isoformat(), []
            for entry in range(1, FLOOD + 1):
                i = entry % 1000
                batch.append({"key": accounts[i], "value": {
                    "entry": entry, "previous": last[i], "account": accounts[i], "transfer": str(uuid.UUID(int=entry)), "kind": "transfer",
                    "amount": -entry, "currency": "USD", "balance_after": 0, "other_account": accounts[i - 1], "time": now}})
                last[i] = entry
                if len(batch) == 1000:
                    async with self.http.post(self.broker_url + "/topics/ledger.entries/events", data=json.dumps({"events": batch}),
                                              headers={"Authorization": f"Bearer {test_chaos.WRITE}"}) as resp:
                        self.assertLess(resp.status, 300, await resp.text())
                    batch = []
            rows, start = (await self.status())["rows"], time.perf_counter()
            self.ingest.start()
            while (await self.status())["rows"] < rows + FLOOD:
                await asyncio.sleep(0.05)
            show(f"taking in {FLOOD} waiting events, round {r + 1}: {FLOOD / (time.perf_counter() - start):.0f} per second")
