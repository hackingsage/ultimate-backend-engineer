import asyncio
import json
import logging
import os
import re
import secrets
import socket
import subprocess
import tempfile
import unittest
import unittest.mock
from datetime import datetime, timedelta
from pathlib import Path

import aiohttp

from tests.helpers import SelectorLoopTestCase, migrated_pool, test_url
from tests.test_ledger import ALICE, BOB, FakeLedger
from tests.test_release import event
from webhooks import api, lanes, release, sign
from webhooks.address import Allowed
from webhooks.ledger import Ledger

URL = "https://hooks.example.com/in"
MASTER = b"a master key for tests, 32 bytes"
NOBODY = "00000000-0000-4000-8000-000000000000"
ROOT = Path(__file__).parents[2]


def bearer(token: str | None) -> dict[str, str]:
    return {} if token is None else {"Authorization": f"Bearer {token}"}


class Logs(logging.Handler):
    """Everything that anybody logs, as it would be written."""

    def __init__(self):
        super().__init__(logging.DEBUG)
        self.lines: list[str] = []

    def emit(self, record: logging.LogRecord) -> None:
        self.lines.append(logging.Formatter("%(name)s %(message)s").format(record))


class ApiCase(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.logs = Logs()
        root = logging.getLogger()
        level = root.level
        root.addHandler(self.logs)
        root.setLevel(logging.DEBUG)
        self.addCleanup(root.setLevel, level)
        self.addCleanup(root.removeHandler, self.logs)
        self.pool = await migrated_pool(self, max_size=4)
        self.fake = FakeLedger()
        await self.serve(await self.fake.start(self))
        self.answers: list[str] = []

    async def serve(self, ledger_url: str, timeout: float = 5):
        self.ledger = await self.enterAsyncContext(Ledger(ledger_url, timeout=timeout))
        app = api.make_app(self.pool, self.ledger, Allowed().check_url, lambda id, version: sign.secret(MASTER, id, version))
        runner = await api.listen(app, "127.0.0.1", 0)
        self.addAsyncCleanup(runner.cleanup)
        self.port = runner.addresses[0][1]
        self.app = app
        self.http = await self.enterAsyncContext(aiohttp.ClientSession(f"http://127.0.0.1:{self.port}"))

    async def ask(self, method: str, path: str, token: str | None = ALICE, body=None, **more):
        """Returns the status and the answer."""
        if body is not None:
            more["data"] = body if isinstance(body, bytes) else json.dumps(body)
        async with self.http.request(method, path, headers=bearer(token), **more) as resp:
            text = await resp.text()
            self.answers.append(f"{resp.status} {dict(resp.headers)} {text}")
            if resp.status >= 400 and method != "HEAD":
                self.assertEqual(resp.content_type, "application/problem+json", text)
                self.assertEqual(json.loads(text)["status"], resp.status)
            return resp.status, json.loads(text) if "json" in resp.content_type and text else text

    async def sql(self, query: str, *values) -> list[tuple]:
        async with self.pool.connection() as conn:
            cur = await conn.execute(query, values)
            return await cur.fetchall() if cur.description else []

    async def endpoint(self, token: str = ALICE, accounts: int = 1) -> dict:
        body = {"url": URL, "accounts": [self.fake.account(token) for _ in range(accounts)]}
        status, endpoint = await self.ask("POST", "/v1/endpoints", token, body)
        self.assertEqual(status, 201, endpoint)
        return endpoint

    async def news(self, endpoint: dict, *entries: int, released: bool = True, state: str = "delivered") -> None:
        """Events of the endpoint's first account, with a delivery each if they are released."""
        account = endpoint["accounts"][0]
        for entry in entries:
            await self.sql(
                "insert into events (entry, account, previous, body, released_at) values (%s, %s, 0, %s, case when %s then now() end)",
                entry, account, json.dumps({"entry": entry}), released,
            )  # fmt: skip
        if released:
            async with self.pool.connection() as conn:
                await lanes.add(conn, endpoint["id"], account, entries)
                if state != "pending":
                    await conn.execute("update deliveries set state = %s, finished_at = now() where entry = any(%s)", (state, list(entries)))


class LimitsTest(ApiCase):
    async def test_the_first_event_can_be_missed_too(self):
        # An account that we have never heard of. When the endpoint is registered, the ledger says where its news begins.
        old, new = self.fake.account(ALICE), self.fake.account(ALICE)
        self.fake.entries[old] = 40
        status, _ = await self.ask("POST", "/v1/endpoints", ALICE, {"url": URL, "accounts": [old, new]})
        self.assertEqual(status, 201)
        async with self.pool.connection() as conn:  # 41 to 43 and 50 were lost on the way
            await release.store(conn, [event(old, 44, 43), event(new, 51, 50)])
        self.assertEqual(await self.sql("select count(*) from deliveries"), [(0,)])
        async with self.pool.connection() as conn:  # api events resend
            await release.store(conn, [event(old, 39, 38), event(old, 40, 39), *(event(old, n, n - 1) for n in range(41, 45)), event(new, 50, 0), event(new, 51, 50)])
        self.assertEqual(await self.sql("select entry from deliveries order by account = %s, entry", new), [(n,) for n in (41, 42, 43, 44, 50, 51)])

    async def test_deleted_at_once_and_cleaned_up_later(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}"
        async with self.pool.connection() as conn:
            account = mine["accounts"][0]
            await conn.execute("insert into events (entry, account, previous, body, released_at) select n, %s, n - 1, '{}', now() from generate_series(1, 2500) n", (account,))
            await lanes.add(conn, mine["id"], account, range(1, 2501))
        ((delivery,),) = await self.sql("select min(id) from deliveries")
        self.assertEqual((await self.ask("DELETE", here))[0], 204)
        for method, path in (("GET", here), ("DELETE", here), ("POST", here + "/enable"), ("GET", here + "/deliveries"), ("POST", f"/v1/deliveries/{delivery}/retry")):
            self.assertEqual((await self.ask(method, path))[0], 404, path)
        self.assertEqual((await self.ask("GET", f"/v1/endpoints?account={mine['accounts'][0]}"))[1]["endpoints"], [])
        self.assertEqual(await lanes.claim(self.pool, "slow", 9, {}) + await lanes.claim(self.pool, "quick", 9, {}), [])
        await lanes.cleanup(self.pool)
        self.assertEqual(await self.sql("select (select count(*) from endpoints), (select count(*) from lanes), (select count(*) from deliveries)"), [(0, 0, 0)])

    async def test_nobody_can_make_us_call_again_and_again(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}"
        await self.news(mine, 1, 2)
        since = {"since": "2020-01-01T00:00:00Z"}
        self.assertEqual((await self.ask("POST", here + "/replay", body=since))[0], 202)
        await self.sql("update deliveries set state = 'delivered', finished_at = now() returning 1")
        self.assertEqual((await self.ask("POST", here + "/replay", body=since))[0], 429)
        ((delivery,),) = await self.sql("select min(id) from deliveries")
        self.assertEqual((await self.ask("POST", f"/v1/deliveries/{delivery}/retry"))[0], 429, "it was sent again a moment ago")
        await self.sql("update endpoints set replayed_at = now() - interval '11 minutes' returning 1")
        await self.sql("update deliveries set created_at = now() - interval '11 minutes' returning 1")
        self.assertEqual((await self.ask("POST", f"/v1/deliveries/{delivery}/retry"))[0], 202)
        self.assertEqual((await self.ask("POST", here + "/replay", body=since))[0], 202)


class WhoTest(ApiCase):
    # ANCHOR: access
    async def test_access_matrix(self):
        """Every route as its owner, as another customer, without a token, with a revoked one, and while the ledger is away."""
        mine = await self.endpoint()
        account = mine["accounts"][0]
        await self.news(mine, 1)
        ((delivery,),) = await self.sql("select id from deliveries")
        here = f"/v1/endpoints/{mine['id']}"
        new = {"url": URL, "accounts": [account]}
        # ANCHOR: matrix
        #        route: (path, body, as the owner, as somebody else)
        table = {
            "POST /v1/endpoints": ("/v1/endpoints", new, 201, 422),
            "GET /v1/endpoints": (f"/v1/endpoints?account={account}", None, 200, 404),
            "GET /v1/endpoints/{id}": (here, None, 200, 404),
            "POST /v1/endpoints/{id}/enable": (here + "/enable", None, 200, 404),
            "POST /v1/endpoints/{id}/rotate": (here + "/rotate", {}, 200, 404),
            "POST /v1/endpoints/{id}/replay": (here + "/replay", {"since": "2020-01-01T00:00:00Z"}, 202, 404),
            "GET /v1/endpoints/{id}/deliveries": (here + "/deliveries", None, 200, 404),
            "POST /v1/deliveries/{id}/retry": (f"/v1/deliveries/{delivery}/retry", None, 409, 404),  # the replay is still waiting
            "DELETE /v1/endpoints/{id}": (here, None, 204, 404),  # the last one: afterwards it's gone
        }
        self.assertEqual({*table, "GET /healthz", "GET /metrics"}, set(routes(self.app)), "every route needs a row")
        # ANCHOR_END: matrix
        before = await self.sql("select * from endpoints")
        for route, (path, body, _, other) in table.items():
            method = route.split()[0]
            with self.subTest(route):
                self.assertEqual((await self.ask(method, path, BOB, body))[0], other)
                for token in (None, "", "two words", "\u00e9", "x" * 4097):
                    self.assertEqual((await self.ask(method, path, token, body))[0], 401)
                self.assertEqual((await self.ask(method, path, "ses_revoked", body))[0], 401)
                self.fake.status = 500
                self.assertEqual((await self.ask(method, path, ALICE, body))[0], 503)
                self.assertIn("Retry-After", self.answers[-1])
                self.fake.status = None
        self.assertEqual(await self.sql("select * from endpoints"), before, "none of them changed anything")
        self.assertEqual(await self.sql("select count(*) from deliveries"), [(1,)])
        for route, (path, body, owner, _) in table.items():
            with self.subTest(route):
                self.assertEqual((await self.ask(route.split()[0], path, ALICE, body))[0], owner)
    # ANCHOR_END: access

    async def test_strangers_cant_tell_whether_it_exists(self):
        mine = await self.endpoint()
        await self.news(mine, 1)
        ((delivery,),) = await self.sql("select id from deliveries")
        pairs = [("GET", f"/v1/endpoints/{id}") for id in (mine["id"], NOBODY)], [
            ("POST", f"/v1/deliveries/{id}/retry") for id in (delivery, 999_999)
        ]
        for (method, there), (_, missing) in pairs:
            for token, status in ((BOB, None), ("ses_revoked", None), (BOB, 503)):
                self.fake.status = status
                asked = len(self.fake.asked)
                first = await self.ask(method, there, token)
                self.assertEqual(len(self.fake.asked), asked + 1)
                self.assertEqual(await self.ask(method, missing, token), first)
                self.assertEqual(len(self.fake.asked), asked + 2, "asked in both cases, so that both take as long")

    async def test_open_routes_say_nothing_about_customers(self):
        mine = await self.endpoint()
        await self.news(mine, 5, released=False)
        self.assertEqual(await self.ask("GET", "/healthz", None), (200, "ok\n"))
        status, text = await self.ask("GET", "/metrics", None)
        self.assertEqual(status, 200)
        self.assertIn("\nwebhooks_waiting 1\n", text)
        for line in text.splitlines():
            self.assertRegex(line, r"^(# TYPE webhooks_\w+ gauge|webhooks_\w+ [0-9.e+-]+)$")

    async def test_health_needs_no_database(self):
        await self.pool.close()
        self.assertEqual((await self.ask("GET", "/healthz", None))[0], 200)
        self.assertEqual((await self.ask("GET", "/v1/endpoints/" + NOBODY))[0], 503)

    # ANCHOR: secrets
    async def test_no_token_in_answers_and_logs_and_secrets_only_twice(self):
        mine = await self.endpoint()
        first = mine["secret"]
        self.assertEqual(first, sign.secret(MASTER, mine["id"], 1))
        await self.news(mine, 1)
        here = f"/v1/endpoints/{mine['id']}"
        _, rotated = await self.ask("POST", here + "/rotate", body={})
        self.assertEqual(rotated["secret"], sign.secret(MASTER, mine["id"], 2))
        for answer in self.answers:
            self.assertIn("no-store", answer)
        self.answers.clear()
        for method, path, body in [("GET", here, None), ("GET", f"/v1/endpoints?account={mine['accounts'][0]}", None),
                                   ("GET", here + "/deliveries", None), ("POST", here + "/enable", None), ("POST", here + "/rotate", {}),
                                   ("POST", here + "/replay", {"since": "2020-01-01T00:00:00Z"}), ("GET", "/metrics", None),
                                   ("GET", "/v1/nothing", None), ("PATCH", here, None), ("DELETE", here, None)]:  # fmt: skip
            await self.ask(method, path, ALICE, body)
            self.fake.status = 500
            await self.ask(method, path, ALICE, body)
            self.fake.status = None
        # Something that breaks inside, and requests that aiohttp refuses before we see them.
        self.ledger.owns_all = None
        self.assertEqual((await self.ask("GET", here))[0], 500)
        for header in (f"Authorization : Bearer {ALICE}", f"Authorization: Bearer {ALICE}\0", f"Authorization: Bearer {ALICE}" + "x" * 9000):
            reader, writer = await asyncio.open_connection("127.0.0.1", self.port)
            writer.write(f"GET {here} HTTP/1.1\r\nHost: x\r\n{header}\r\n\r\n".encode())
            self.assertIn(b" 400 ", await reader.readline())
            writer.close()
        everything = "\n".join(self.answers + self.logs.lines)
        self.assertIn("TypeError", everything)
        self.assertIn("Error handling request from", everything)
        for secret in (ALICE, first, rotated["secret"], MASTER.decode()):
            self.assertNotIn(secret, everything)
            self.assertNotIn(secret, "\n".join(self.logs.lines))
    # ANCHOR_END: secrets


class EndpointTest(ApiCase):
    async def test_create_and_look(self):
        accounts = sorted(self.fake.account(ALICE) for _ in range(3))
        status, made = await self.ask("POST", "/v1/endpoints", body={"url": URL, "accounts": [accounts[2].upper(), *accounts]})
        self.assertEqual(status, 201)
        self.assertIn(f"/v1/endpoints/{made['id']}", self.answers[-1])
        secret = made.pop("secret")
        self.assertTrue(secret.startswith("whsec_"))
        self.assertEqual((made["url"], made["accounts"], made["state"], made["pending"], made["waiting"]), (URL, accounts, "active", 0, 0))
        self.assertEqual(await self.ask("GET", f"/v1/endpoints/{made['id']}"), (200, made))
        self.assertEqual(await self.ask("GET", f"/v1/endpoints?account={accounts[1]}"), (200, {"endpoints": [made]}))
        await self.news(made, 1, 2, state="pending")
        await self.news(made, 9, released=False)
        await self.sql("update endpoints set state = 'paused', reason = 'why'")
        _, now = await self.ask("GET", f"/v1/endpoints/{made['id']}")
        self.assertEqual((now["state"], now["reason"], now["pending"], now["waiting"]), ("paused", "why", 2, 1))
        self.assertIsNotNone(datetime.fromisoformat(now["state_since"]).tzinfo)

    async def test_all_accounts_must_be_ours(self):
        mine, lost = self.fake.account(ALICE), self.fake.account(ALICE)
        self.fake.owners[lost] = BOB
        answers = [
            await self.ask("POST", "/v1/endpoints", body={"url": URL, "accounts": [mine, other]}) for other in (lost, NOBODY)
        ]
        self.assertEqual(answers[0][0], 422)
        self.assertEqual(answers[0], answers[1], "whether the account exists isn't said")
        self.assertEqual(await self.sql("select * from endpoints"), [])

    async def test_bad_bodies(self):
        a = self.fake.account(ALICE)
        good = {"url": URL, "accounts": [a]}
        for body, status in [
            (b"", 400), (b"{", 400), (b"[]", 400), (b"\xff", 400), (b"[" * 60_000, 400), (b'{"n": ' + b"1" * 5000 + b"}", 400),
            (good | {"account": a}, 400), ({"url": URL}, 400), ({"accounts": [a]}, 400),
            (good | {"url": 7}, 400), (good | {"url": "https://a.example/\0"}, 422), (good | {"url": "https://a.example/\ud800"}, 422),
            (good | {"url": "http://a.example/"}, 422), (good | {"url": "https://127.0.0.1/"}, 422), (good | {"url": ""}, 422),
            (good | {"accounts": []}, 400), (good | {"accounts": a}, 400), (good | {"accounts": [7]}, 400),
            (good | {"accounts": [None]}, 400), (good | {"accounts": ["../x"]}, 400), (good | {"accounts": [a + "\0"]}, 400),
            (good | {"accounts": [a] * 101}, 400), (b" " * (64 * 1024 + 1), 413),
        ]:  # fmt: skip
            with self.subTest(str(body)[:60]):
                self.assertEqual((await self.ask("POST", "/v1/endpoints", body=body))[0], status)
        self.assertEqual(self.fake.asked, [], "the ledger isn't bothered with nonsense")
        self.assertEqual((await self.ask("GET", "/v1/endpoints"))[0], 400)
        self.assertEqual((await self.ask("GET", "/v1/endpoints/nonsense"))[0], 404)
        self.assertEqual((await self.ask("PUT", "/v1/endpoints"))[0], 405)
        self.assertEqual((await self.ask("GET", "/v1/nothing"))[0], 404)

    async def test_a_body_that_never_ends(self):
        with unittest.mock.patch.object(api, "BODY_TIME", 0.2):
            reader, writer = await asyncio.open_connection("127.0.0.1", self.port)
            writer.write(f"POST /v1/endpoints HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer {ALICE}\r\nContent-Length: 9\r\n\r\n{{".encode())
            self.assertIn(b" 408 ", await asyncio.wait_for(reader.readline(), 5))
            writer.close()

    # ANCHOR: limit_race
    async def test_ten_endpoints_for_an_account_also_at_once(self):
        a, b = self.fake.account(ALICE), self.fake.account(ALICE)
        # Both orders, so that two of them would wait for each other if the locks weren't sorted.
        bodies = [{"url": URL, "accounts": order} for order in ([a, b], [b, a])] * 8
        answers = await asyncio.gather(*(self.ask("POST", "/v1/endpoints", body=body) for body in bodies))
        self.assertEqual(sorted(status for status, _ in answers), [201] * 10 + [409] * 6)
        self.assertEqual(await self.sql("select count(*) from endpoint_accounts where account = %s", a), [(10,)])
        self.assertEqual((await self.ask("POST", "/v1/endpoints", body={"url": URL, "accounts": [self.fake.account(ALICE)]}))[0], 201)
    # ANCHOR_END: limit_race

    async def test_delete_takes_everything_along(self):
        mine, other = await self.endpoint(), await self.endpoint()
        await self.news(mine, 1, state="pending")
        self.assertEqual((await self.ask("DELETE", f"/v1/endpoints/{mine['id']}"))[0], 204)
        self.assertEqual((await self.ask("DELETE", f"/v1/endpoints/{mine['id']}"))[0], 404)
        await lanes.cleanup(self.pool)
        self.assertEqual(await self.sql("select count(*) from deliveries"), [(0,)])
        self.assertEqual(await self.sql("select id::text from endpoints"), [(other["id"],)])

    async def test_enable(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}/enable"
        self.assertEqual((await self.ask("POST", here))[1]["state"], "active")
        async with self.pool.connection() as conn:
            await lanes.disable(conn, mine["id"], "gone")
        self.assertEqual((await self.ask("POST", here))[1]["state"], "paused")
        due = "select next_ping_at <= now() from endpoints"
        self.assertEqual(await self.sql(due), [(True,)])
        # A ping that is on its way or was just sent isn't sent again, however often somebody asks. One that's hours away is.
        await self.sql("update endpoints set next_ping_at = now() + interval '30 seconds'")
        await self.ask("POST", here)
        self.assertEqual(await self.sql(due), [(False,)])
        await self.sql("update endpoints set next_ping_at = now() + interval '3 hours'")
        await self.ask("POST", here)
        self.assertEqual(await self.sql(due), [(True,)])

    async def test_the_ledger_holds_no_connection(self):
        """Ten requests wait for a slow ledger, and with a pool of four, the database still answers others at once."""
        mine = await self.endpoint()
        self.fake.hold = asyncio.Event()
        stuck = [asyncio.create_task(self.ask("GET", f"/v1/endpoints/{mine['id']}")) for _ in range(10)]
        while self.fake.active < 10:
            await asyncio.sleep(0.01)
        self.assertEqual((await asyncio.wait_for(self.ask("GET", "/metrics", None), 2))[0], 200)
        self.fake.hold.set()
        self.assertEqual({status for status, _ in await asyncio.gather(*stuck)}, {200})

    async def test_replays_leave_connections_for_others(self):
        all_mine = [await self.endpoint() for _ in range(6)]
        async with self.pool.connection() as conn:
            await conn.execute("select 1 from endpoints for update")
            body = {"since": "2020-01-01T00:00:00Z"}
            stuck = [asyncio.create_task(self.ask("POST", f"/v1/endpoints/{e['id']}/replay", body=body)) for e in all_mine]
            await asyncio.sleep(0.5)
            self.assertEqual((await asyncio.wait_for(self.ask("GET", "/metrics", None), 2))[0], 200)
            self.assertFalse(any(task.done() for task in stuck))
        self.assertEqual({status for status, _ in await asyncio.gather(*stuck)}, {202})

    async def test_a_locked_row_ends_in_503(self):
        mine = await self.endpoint()
        with unittest.mock.patch.object(api, "DB_TIME", 1):
            async with self.pool.connection() as conn:
                await conn.execute("select 1 from endpoints for update")
                app = api.make_app(self.pool, self.ledger, Allowed().check_url, lambda *_: "")
                runner = await api.listen(app, "127.0.0.1", 0)
                self.addAsyncCleanup(runner.cleanup)
                async with self.http.post(
                    f"http://127.0.0.1:{runner.addresses[0][1]}/v1/endpoints/{mine['id']}/rotate", headers=bearer(ALICE)
                ) as resp:
                    self.assertEqual((resp.status, resp.headers["Retry-After"]), (503, "1"))


class RotateTest(ApiCase):
    # ANCHOR: rotation
    async def test_rotation(self):
        mine = await self.endpoint()
        rotate = f"/v1/endpoints/{mine['id']}/rotate"

        async def versions() -> tuple[int, bool]:
            return (await self.sql("select secret_version, coalesce(old_secret_until > now(), false) from endpoints"))[0]

        status, first = await self.ask("POST", rotate)  # no body is like {}
        self.assertEqual((status, first["secret"]), (200, sign.secret(MASTER, mine["id"], 2)))
        left = datetime.fromisoformat(first["old_secret_until"]) - datetime.fromisoformat(first["created_at"])
        self.assertAlmostEqual(left / timedelta(hours=1), 24, delta=0.1)
        self.assertEqual(await versions(), (2, True))
        for body in ({}, {"leaked": False}):
            self.assertEqual((await self.ask("POST", rotate, body=body))[0], 409)
        for body in ({"leaked": "yes"}, {"leaked": 1}, {"leaked": None}, {"leeked": True}):
            self.assertEqual((await self.ask("POST", rotate, body=body))[0], 400)
        self.assertEqual(await versions(), (2, True))
        status, third = await self.ask("POST", rotate, body={"leaked": True})
        self.assertEqual((status, third["secret"]), (200, sign.secret(MASTER, mine["id"], 3)))
        self.assertIsNone(third["old_secret_until"])
        self.assertEqual(await versions(), (3, False))
        self.assertEqual((await self.ask("POST", rotate))[0], 200)
        self.assertEqual((await self.ask("POST", rotate))[0], 409)
        await self.sql("update endpoints set old_secret_until = old_secret_until - interval '24 hours'")
        self.assertIsNone((await self.ask("GET", f"/v1/endpoints/{mine['id']}"))[1]["old_secret_until"])
        self.assertEqual((await self.ask("POST", rotate))[0], 200)
        self.assertEqual(await versions(), (5, True))
    # ANCHOR_END: rotation

    async def test_two_at_once(self):
        mine = await self.endpoint()
        answers = await asyncio.gather(*(self.ask("POST", f"/v1/endpoints/{mine['id']}/rotate") for _ in range(6)))
        self.assertEqual(sorted(status for status, _ in answers), [200] + [409] * 5)


class DeliveriesTest(ApiCase):
    async def test_what_was_sent(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}/deliveries"
        await self.news(mine, 3, 4)
        await self.news(mine, 9, 8, released=False)
        await self.sql(
            """insert into attempts (delivery_id, milliseconds, status, error)
               select d.id, n, case when n > 1 then 500 end, 'number ' || n from deliveries d, generate_series(1, 102) n where d.entry = 4"""
        )
        status, page = await self.ask("GET", here)
        self.assertEqual(status, 200)
        self.assertEqual([(d["entry"], d["state"], d["event"]) for d in page["deliveries"]], [(4, "delivered", {"entry": 4}), (3, "delivered", {"entry": 3})])
        attempts = page["deliveries"][0]["attempts"]
        self.assertEqual([a["milliseconds"] for a in attempts], list(range(3, 103)), "the latest hundred, in order")
        self.assertEqual({k: attempts[0][k] for k in ("status", "error")}, {"status": 500, "error": "number 3"})
        self.assertEqual(page["deliveries"][1]["attempts"], [])
        self.assertEqual([(w["entry"], w["state"], w["account"]) for w in page["waiting"]], [(n, "waiting", mine["accounts"][0]) for n in (8, 9)])
        self.assertIn("earlier", page["waiting"][0]["reason"])
        self.assertNotIn("next_before", page)
        self.assertIsNone(page["kept_since"])
        await self.sql("update endpoints set created_at = now() - interval '40 days'")
        kept = datetime.fromisoformat((await self.ask("GET", here))[1]["kept_since"])
        ((now,),) = await self.sql("select now()")
        self.assertAlmostEqual((now - kept) / timedelta(days=1), 30, delta=0.01)

    # ANCHOR: paging
    async def test_pages_while_news_arrives(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}/deliveries"
        await self.news(mine, *range(1, 11))
        seen, path = [], here + "?limit=3"
        for new in range(11, 30):
            _, page = await self.ask("GET", path)
            seen += [d["entry"] for d in page["deliveries"]]
            if "next_before" not in page:
                break
            await self.news(mine, new)
            path = f"{here}?limit=3&before={page['next_before']}"
        self.assertEqual(seen, list(range(10, 0, -1)), "each one once, and none that came later")
    # ANCHOR_END: paging

    async def test_an_exact_page_has_no_next(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}/deliveries"
        await self.news(mine, 1, 2, 3)
        self.assertNotIn("next_before", (await self.ask("GET", here + "?limit=3"))[1])
        self.assertIn("next_before", (await self.ask("GET", here + "?limit=2"))[1])
        for bad in ("limit=0", "limit=101", "limit=x", "limit=-1", "limit=\u0663", "limit=1_0", "before=0", "before=", "before=9223372036854775808"):
            self.assertEqual((await self.ask("GET", f"{here}?{bad}"))[0], 400, bad)

    async def test_retry(self):
        mine = await self.endpoint()
        await self.news(mine, 1, state="given_up")
        await self.news(mine, 2, state="pending")
        ids = dict(await self.sql("select entry, id from deliveries"))
        answers = await asyncio.gather(*(self.ask("POST", f"/v1/deliveries/{ids[1]}/retry") for _ in range(4)))
        self.assertEqual(sorted(status for status, _ in answers), [202, 409, 409, 409], "it waits only once")
        self.assertEqual((await self.ask("POST", f"/v1/deliveries/{ids[2]}/retry"))[0], 409)
        self.assertEqual(await self.sql("select entry, replay, state from deliveries order by id"),
                         [(1, False, "given_up"), (2, False, "pending"), (1, True, "pending")])  # fmt: skip
        for nonsense in ("0", "-1", "x", "9" * 18, "9" * 40, "%D9%A3"):
            self.assertEqual((await self.ask("POST", f"/v1/deliveries/{nonsense}/retry"))[0], 404)

    async def test_replay(self):
        mine = await self.endpoint()
        here = f"/v1/endpoints/{mine['id']}/replay"
        await self.news(mine, 1, 2, 3)
        await self.sql("update deliveries set finished_at = '2026-01-02T00:00:00Z' where entry = 1")
        for bad in ({}, {"since": 5}, {"since": "yesterday"}, {"since": "2026-01-03"}, {"since": "2026-01-03T00:00:00"}, {"since": "\ud800"}):
            self.assertEqual((await self.ask("POST", here, body=bad))[0], 400, bad)
        for since, replayed in (("2026-01-02T05:31:00+05:30", 2), ("2026-01-02T05:30:00+05:30", 1),  # 2 and 3 wait already
                                ("0001-01-01T00:00:00+14:00", 0), ("9999-12-31T23:59:59Z", 0)):  # fmt: skip
            self.assertEqual(await self.ask("POST", here, body={"since": since}), (202, {"replayed": replayed}), since)
            await self.sql("update endpoints set replayed_at = null returning 1")  # ten minutes later


def routes(app) -> list[str]:
    return sorted(f"{r.method} {r.resource.canonical}" for r in app.router.routes() if r.method != "HEAD")


class ContractTest(unittest.TestCase):
    def test_openapi_lists_the_same_routes(self):
        """Indentation is enough to find them: two spaces before a path, four before a method."""
        described, path = [], None
        for line in (ROOT / "webhooks/openapi.yaml").read_text(encoding="utf-8").splitlines():
            if m := re.fullmatch(r"  (/\S*):\s*", line):
                path = m[1]
            elif path and (m := re.fullmatch(r"    (get|post|put|patch|delete):\s*", line)):
                described.append(f"{m[1].upper()} {path}")
            elif re.match(r"\S", line):
                path = None
        self.assertEqual(sorted(described), routes(api.make_app(None, None, None, None)))


# ANCHOR: real_ledger
class RealLedgerTest(ApiCase):
    async def asyncSetUp(self):
        await super().asyncSetUp()
        folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(folder.cleanup)
        program = str(Path(folder.name) / "api.exe")
        subprocess.run(["go", "build", "-o", program, "."], cwd=ROOT / "api", check=True)
        with socket.socket() as s:
            port = next(p for p in range(20000 + secrets.randbelow(8000), 32000) if s.connect_ex(("127.0.0.1", p)) != 0)
        # The ledger's driver, pgx, takes other settings as parameters of the URL than psycopg does.
        url = test_url(self).replace("options=-csearch_path%3D", "search_path=")
        env = os.environ | {"DATABASE_URL": url + "&pool_max_conns=3", "ADDR": f"127.0.0.1:{port}", "BROKER_URL": "", "CACHE_ADDRS": ""}
        subprocess.run([program, "migrate"], env=env, check=True, capture_output=True)
        self.password = secrets.token_hex(16)
        subprocess.run([program, "create-admin", "admin@example.com"], env=env, check=True, capture_output=True, input=self.password.encode())
        process = subprocess.Popen([program, "serve"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(process.wait)
        self.addCleanup(process.kill)
        self.at = f"http://127.0.0.1:{port}"
        async with asyncio.timeout(20):
            while True:
                try:
                    async with self.http.get(self.at + "/readyz") as resp:
                        if resp.status == 200:
                            break
                except aiohttp.ClientError:
                    await asyncio.sleep(0.05)
        await self.serve(self.at)

    async def customer(self, email: str) -> tuple[str, str]:
        """Registers somebody. Returns their token and an account of theirs."""
        login = {"email": email, "password": self.password}
        if not email.startswith("admin"):
            async with self.http.post(self.at + "/v1/users", json=login) as resp:
                self.assertEqual(resp.status, 201)
        async with self.http.post(self.at + "/v1/sessions", json=login) as resp:
            token = (await resp.json())["token"]
        async with self.http.post(self.at + "/v1/accounts", json={"name": "a", "currency": "INR"}, headers=bearer(token)) as resp:
            return token, (await resp.json())["id"]

    async def test_only_the_owner(self):
        (alice, a), (bob, b), (admin, _) = [await self.customer(e) for e in ("alice@example.com", "bob@example.com", "admin@example.com")]
        status, made = await self.ask("POST", "/v1/endpoints", alice, {"url": URL, "accounts": [a]})
        self.assertEqual(status, 201)
        for accounts in ([a], [b, a]):
            self.assertEqual((await self.ask("POST", "/v1/endpoints", bob, {"url": URL, "accounts": accounts}))[0], 422)
        here = f"/v1/endpoints/{made['id']}"
        for token, status in ((alice, 200), (bob, 404), (admin, 404), ("ses_wrong", 401)):
            self.assertEqual((await self.ask("GET", here, token))[0], status)
        async with self.http.delete(self.at + "/v1/sessions/current", headers=bearer(alice)) as resp:
            self.assertEqual(resp.status, 204)
        self.assertEqual((await self.ask("DELETE", here, alice))[0], 401, "logging out counts at once")
# ANCHOR_END: real_ledger
