import asyncio
import contextlib
import unittest
import uuid

from aiohttp import web

from tests.helpers import SelectorLoopTestCase
from webhooks import ledger
from webhooks.ledger import Ledger, LedgerAway, Unauthorized

ALICE, BOB = "ses_alice-token", "key_bob-token"


class FakeLedger:
    """Answers GET /v1/accounts/{id} as the real one does, or as a broken one."""

    def __init__(self):
        self.owners: dict[str, str] = {}  # account -> token
        self.tokens = {ALICE, BOB}
        self.entries: dict[str, int] = {}  # account -> its latest entry
        self.status: int | None = None  # answer this instead
        self.hold: asyncio.Event | None = None  # answer only once it's set
        self.asked: list[tuple[str, str]] = []  # (path, Authorization)
        self.cookies: list[str] = []
        self.active = self.most = 0

    def account(self, token: str) -> str:
        id = str(uuid.uuid4())
        self.owners[id] = token
        return id

    async def handle(self, request: web.Request) -> web.Response:
        self.asked.append((request.path, request.headers.get("Authorization", "")))
        self.cookies.append(request.headers.get("Cookie", ""))
        self.active += 1
        self.most = max(self.most, self.active)
        try:
            if self.hold:
                await self.hold.wait()
            await asyncio.sleep(0.005)  # long enough for others to come in meanwhile
            token = request.headers.get("Authorization", "").removeprefix("Bearer ")
            headers = {"Set-Cookie": f"who={token}; Path=/", "Location": "/elsewhere"}
            if self.status:
                return web.Response(status=self.status, headers=headers)
            if token not in self.tokens:
                return web.Response(status=401)
            mine = self.owners.get(request.match_info.get("id")) == token
            if mine and request.path.endswith("/entries"):
                latest = self.entries.get(request.match_info["id"])
                return web.json_response({"entries": [{"id": latest}] if latest else []}, headers=headers)
            return web.json_response({"id": "..."}, status=200 if mine else 404, headers=headers)
        finally:
            self.active -= 1

    async def elsewhere(self, request: web.Request) -> web.Response:
        return web.Response(text="ok")

    async def start(self, case: unittest.IsolatedAsyncioTestCase) -> str:
        app = web.Application()
        app.router.add_get("/v1/accounts/{id}", self.handle)
        app.router.add_get("/v1/accounts/{id}/entries", self.handle)
        app.router.add_get("/elsewhere", self.elsewhere)
        self.runner = web.AppRunner(app, handler_cancellation=True)
        await self.runner.setup()
        await web.TCPSite(self.runner, "127.0.0.1", 0).start()
        case.addAsyncCleanup(self.runner.cleanup)
        return "http://127.0.0.1:%d" % self.runner.addresses[0][1]


class LedgerTest(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.fake = FakeLedger()
        self.url = await self.fake.start(self)
        self.ledger = await self.enterAsyncContext(Ledger(self.url, timeout=10))

    async def test_yes_and_no(self):
        mine = self.fake.account(ALICE)
        self.assertIs(await self.ledger.owns(ALICE, mine), True)
        self.assertIs(await self.ledger.owns(BOB, mine), False)
        self.assertIs(await self.ledger.owns(ALICE, str(uuid.uuid4())), False)
        self.assertEqual(self.fake.asked[0], (f"/v1/accounts/{mine}", f"Bearer {ALICE}"))

    async def test_nothing_is_remembered(self):
        mine = self.fake.account(ALICE)
        self.assertTrue(await self.ledger.owns(ALICE, mine))
        self.fake.owners[mine] = BOB
        self.assertFalse(await self.ledger.owns(ALICE, mine))
        self.fake.tokens.remove(BOB)
        with self.assertRaises(Unauthorized):
            await self.ledger.owns(BOB, mine)
        self.assertEqual(set(self.fake.cookies), {""}, "a customer's cookie must not go out with the next one's request")

    async def test_other_answers(self):
        mine = self.fake.account(ALICE)
        for status, error in [(401, Unauthorized), (403, Unauthorized), (429, LedgerAway), (500, LedgerAway), (503, LedgerAway),
                              (302, LedgerAway), (204, LedgerAway), (400, LedgerAway)]:  # fmt: skip
            self.fake.status = status
            with self.subTest(status), self.assertRaises(error):
                await self.ledger.owns(ALICE, mine)

    async def test_no_answer(self):
        self.ledger.timeout = 0.5
        self.fake.hold = asyncio.Event()
        with self.assertRaises(LedgerAway):
            await self.ledger.owns(ALICE, self.fake.account(ALICE))
        await self.fake.runner.cleanup()
        with self.assertRaises(LedgerAway):
            await self.ledger.owns(ALICE, self.fake.account(ALICE))

    async def test_only_ids_go_into_the_path(self):
        for bad in ("../transfers", "", "x?y", "1/entries"):
            with self.assertRaises(ValueError):
                await self.ledger.owns(ALICE, bad)
        self.assertEqual(self.fake.asked, [])

    async def test_a_limit_for_all_and_one_for_each(self):
        accounts = [self.fake.account(ALICE) for _ in range(12)]
        self.assertTrue(await self.ledger.owns_all(ALICE, accounts))
        self.assertEqual(self.fake.most, ledger.CHECKS_EACH)
        self.assertEqual(len(self.fake.asked), 12)
        self.fake.hold = asyncio.Event()
        many = [asyncio.create_task(self.ledger.owns_all(ALICE, accounts)) for _ in range(8)]
        while self.fake.active < ledger.CHECKS:
            await asyncio.sleep(0.01)
        await asyncio.sleep(0.1)  # more would come in now, if they were let
        self.assertEqual(self.fake.active, ledger.CHECKS)
        self.fake.hold.set()
        self.assertEqual(await asyncio.gather(*many), [True] * 8)

    async def test_waiting_for_a_place_has_an_end(self):
        mine = self.fake.account(ALICE)
        for _ in range(ledger.CHECKS):
            await self.ledger.places.acquire()
        self.ledger.timeout = 0.2
        with self.assertRaises(LedgerAway):
            await asyncio.wait_for(self.ledger.owns(ALICE, mine), 5)
        self.assertEqual(self.fake.asked, [])

    async def test_one_strange_account_is_enough_for_a_no(self):
        accounts = [self.fake.account(ALICE) for _ in range(12)]
        for at in (0, 6, 11):
            self.assertFalse(await self.ledger.owns_all(ALICE, accounts[:at] + [self.fake.account(BOB)] + accounts[at:]))
        self.fake.asked.clear()
        await self.ledger.owns_all(BOB, accounts)
        self.assertLessEqual(len(self.fake.asked), ledger.CHECKS_EACH, "after a no, it doesn't go on asking")

    async def test_cancelled_while_asking_gives_the_place_back(self):
        self.fake.hold = asyncio.Event()
        accounts = [self.fake.account(ALICE) for _ in range(ledger.CHECKS_EACH)]
        for _ in range(5):  # one more than the places would last for
            task = asyncio.create_task(self.ledger.owns_all(ALICE, accounts))
            await asyncio.sleep(0.05)
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task
        self.fake.hold = None
        self.assertTrue(await self.ledger.owns_all(ALICE, accounts))
