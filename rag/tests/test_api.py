import asyncio
import io
import json
import socket
import time
import unittest
from unittest import mock

import aiohttp

from rag.api import check_listen, listen, make_app
from rag.gate import Gate
from rag.search import Hit
from tests.fake_llm import FakeLLM
from tests.helpers import SelectorLoopTestCase, migrated_pool

KEY = "test-key"
AUTH = {"Authorization": f"Bearer {KEY}"}
HITS = [Hit(1, "d1", "Geography", "Capitals", "Paris is the capital of France.", 0.0)]


async def until(check, timeout=5.0):
    async with asyncio.timeout(timeout):
        while not check():
            await asyncio.sleep(0.01)


async def read_events(resp: aiohttp.ClientResponse) -> list[tuple[str, dict]]:
    events, name = [], None
    async for line in resp.content:
        line = line.decode().rstrip("\r\n")
        if line.startswith("event: "):
            name = line[len("event: ") :]
        elif line.startswith("data: "):
            events.append((name, json.loads(line[len("data: ") :])))
    return events


class ApiCase(SelectorLoopTestCase):
    """Starts the app the way serve does, with listen, on a free port, against the stand-in engine."""

    async def start(self, pool=None, gate=None, first_word=2.0, total=10.0, keys=(KEY,), hits=HITS, add_job=None):
        self.llm = FakeLLM()
        await self.llm.start()
        self.addAsyncCleanup(self.llm.close)
        self.searches, self.jobs = [], []

        async def search(mode, question, k):
            self.searches.append((mode, question, k))
            return hits

        async def record_job(document_id, attempt):
            # What a worker taking the job at once would see: is the document already committed?
            async with pool.connection() as conn:
                row = await (await conn.execute("select state, attempt from documents where id = %s", (document_id,))).fetchone()
            self.jobs.append((document_id, attempt, row))

        self.gate = gate or Gate()
        app = make_app(pool, search, add_job or record_job, self.llm.url, keys, first_word=first_word, total=total, gate=self.gate)
        runner = await listen(app, "127.0.0.1", 0)
        self.addAsyncCleanup(runner.cleanup)
        host, port = runner.addresses[0][:2]
        self.address = (host, port)
        self.url = f"http://{host}:{port}"
        self.http = aiohttp.ClientSession(self.url, headers=AUTH)
        self.addAsyncCleanup(self.http.close)

    async def ask(self, question="What is the capital of France?"):
        """One client with a connection of its own, so that cancelling it hangs up."""
        async with aiohttp.ClientSession(self.url, headers=AUTH) as http:
            async with http.post("/v1/questions", json={"question": question}) as r:
                if r.status != 200:
                    return r.status, r.headers.get("Retry-After"), await r.json(content_type=None)
                return r.status, None, await read_events(r)


class QuestionsTest(ApiCase):
    async def test_sources_tokens_done(self):
        await self.start()
        status, _, events = await self.ask()
        self.assertEqual(status, 200)
        self.assertEqual(events[0][0], "sources")
        self.assertEqual(events[0][1]["passages"][0]["n"], 1)
        self.assertEqual(events[0][1]["passages"][0]["text"], HITS[0].text)
        self.assertEqual("".join(d["text"] for e, d in events if e == "token"), "Paris is the capital [1].")
        self.assertEqual(events[-1], ("done", {}))
        self.assertEqual(self.searches, [("both", "What is the capital of France?", 5)])

    async def test_no_passages_no_model(self):
        await self.start(hits=[])
        _, _, events = await self.ask()
        self.assertEqual([e for e, _ in events], ["sources", "token", "done"])
        self.assertEqual(self.llm.requests, [])

    async def test_no_first_word_in_time_ends_with_error(self):
        await self.start(first_word=0.3)
        self.llm.hang = True
        _, _, events = await self.ask()
        self.assertEqual([e for e, _ in events], ["sources", "error"])
        self.assertIn("first word", events[-1][1]["detail"])

    async def test_429_from_the_engine_then_an_answer(self):
        await self.start(first_word=3.0)
        self.llm.busy = 1
        _, _, events = await self.ask()
        self.assertEqual(events[-1][0], "done")
        self.assertEqual(len(self.llm.requests), 2)

    # ANCHOR: backpressure_test
    async def test_backpressure(self):
        await self.start(gate=Gate(running=2, waiting=8), first_word=30.0)  # no deadline may end it early
        async with self.http.get("/healthz"):
            pass  # opens the connection now, so that the timing below is our answer only, not a new connection
        self.llm.hold = asyncio.Event()  # the engine sends nothing until we say so
        tasks = [asyncio.create_task(self.ask()) for _ in range(20)]
        # 2 are being written, 8 wait, and the other 10 already have their answer: 429, while the engine is still held.
        await until(lambda: self.llm.active == 2 and self.gate.waiting == 8 and sum(t.done() for t in tasks) == 10)
        for status, retry_after, body in [t.result() for t in tasks if t.done()]:
            self.assertEqual((status, retry_after, body["code"]), (429, "1", "busy"))

        start = time.perf_counter()
        async with self.http.get("/healthz") as r:
            self.assertEqual(r.status, 200)
        self.assertLess(time.perf_counter() - start, 0.1)

        self.llm.hold.set()
        answered = [r for r in await asyncio.gather(*tasks) if r[0] == 200]
        self.assertEqual(len(answered), 10)  # the 2 running and the 8 that waited
        for _, _, events in answered:
            self.assertEqual(events[-1], ("done", {}))
        self.assertEqual(self.llm.max_active, 2)
        async with self.http.get("/metrics") as r:
            self.assertIn("rag_questions_refused_total 10\n", await r.text())

    # ANCHOR_END: backpressure_test

    # ANCHOR: hanging_up_test
    async def test_hanging_up_frees_the_place_and_cancels_the_model(self):
        await self.start(gate=Gate(running=1, waiting=1), first_word=30.0)  # only hanging up may free anything
        self.llm.hold = asyncio.Event()
        streaming = asyncio.create_task(self.ask())
        await until(lambda: self.llm.active == 1)
        waiting = asyncio.create_task(self.ask())
        await until(lambda: self.gate.waiting == 1)

        waiting.cancel()  # hangs up while waiting in line
        await until(lambda: self.gate.waiting == 0, timeout=1.0)
        self.assertEqual(len(self.llm.requests), 1)

        streaming.cancel()  # hangs up while its answer is being written
        await until(lambda: self.llm.disconnects == 1 and self.gate.running == 0, timeout=1.0)
    # ANCHOR_END: hanging_up_test

    async def test_a_client_that_stops_reading_loses_its_place(self):
        with mock.patch("rag.api.SEND_TIME", 0.5, create=True):
            await self.start(gate=Gate(running=1, waiting=0), first_word=30.0, total=60.0)
            self.llm.tokens = ["x" * 100_000] * 300  # more than all buffers on the way hold
            body = json.dumps({"question": "?"}).encode()
            sock = socket.socket()
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
            self.addCleanup(sock.close)
            sock.connect(self.address)
            sock.sendall(b"POST /v1/questions HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + KEY.encode()
                         + b"\r\nContent-Length: %d\r\n\r\n" % len(body) + body)
            await until(lambda: self.gate.running == 1)
            await until(lambda: self.gate.running == 0, timeout=10)  # it never reads a byte

    async def test_without_keys_other_web_pages_stay_out(self):
        # A page on the internet can make its visitor's browser post to 127.0.0.1. The browser says where the page is from.
        await self.start(keys=())
        for headers, status in [({"Origin": "https://evil.example"}, 403), ({"Host": "evil.example"}, 403), ({"Host": "["}, 403),
                                ({}, 200), ({"Host": "localhost:8090"}, 200), ({"Host": "localhost:1", "Origin": "http://localhost:1"}, 200)]:
            async with self.http.post("/v1/search", data='{"question": "?"}', headers={"Content-Type": "text/plain", **headers}) as r:
                self.assertEqual(r.status, status, headers)

    async def test_a_strange_key_is_only_wrong(self):
        await self.start()
        reader, writer = await asyncio.open_connection(*self.address)
        writer.write(b"GET /v1/documents/x HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer \xff\r\nConnection: close\r\n\r\n")
        self.assertIn(b" 401 ", (await reader.read()).splitlines()[0])
        writer.close()

    async def test_validation(self):
        await self.start()
        for body in [{}, {"question": ""}, {"question": "q", "mode": "vibes"}, {"question": "q", "k": 0},
                     {"question": "q", "k": 21}, {"question": "q", "k": "5"}, {"question": "q", "k": True}, [1]]:
            for path in ("/v1/search", "/v1/questions"):
                async with self.http.post(path, json=body) as r:
                    self.assertEqual(r.status, 400, (path, body))
                    self.assertEqual(r.content_type, "application/problem+json")
        async with self.http.post("/v1/search", data=b"{") as r:
            self.assertEqual((await r.json(content_type=None))["code"], "invalid_json")

    async def test_search(self):
        await self.start()
        async with self.http.post("/v1/search", json={"question": "capital", "mode": "words", "k": 20}) as r:
            self.assertEqual(r.status, 200)
            self.assertEqual((await r.json())["hits"][0]["passage_id"], 1)
        self.assertEqual(self.searches, [("words", "capital", 20)])


class AccessTest(ApiCase):
    async def test_keys(self):
        await self.start()
        async with aiohttp.ClientSession(self.url) as anon:
            for headers in [{}, {"Authorization": "Bearer wrong"}, {"Authorization": KEY}]:
                async with anon.post("/v1/search", json={"question": "q"}, headers=headers) as r:
                    self.assertEqual(r.status, 401, headers)
                    self.assertEqual(r.headers["WWW-Authenticate"], "Bearer")
            async with anon.get("/healthz") as r:
                self.assertEqual(r.status, 200)
        async with self.http.post("/v1/search", json={"question": "q"}) as r:
            self.assertEqual(r.status, 200)

    def test_without_keys_only_this_machine(self):
        for host in ("127.0.0.1", "::1", "localhost"):
            check_listen(host, [])
        for host in ("0.0.0.0", "", "::", "192.168.1.5", "example.com"):
            with self.assertRaises(ValueError, msg=host):
                check_listen(host, [])
        check_listen("0.0.0.0", ["a key"])

    async def test_unknown_route_is_a_problem(self):
        await self.start()
        async with self.http.get("/nope") as r:
            self.assertEqual((r.status, r.content_type), (404, "application/problem+json"))


class DocumentsTest(ApiCase):
    async def asyncSetUp(self):
        self.pool = await migrated_pool(self, max_size=2)
        await self.start(pool=self.pool)

    async def test_add_get_delete(self):
        async with self.http.post("/v1/documents", json={"title": "T", "text": "Some text."}) as r:
            self.assertEqual(r.status, 201)
            doc = await r.json()
        self.assertEqual(doc["state"], "waiting")
        # The job was added after the commit: the document was there to be seen, with attempt 1.
        self.assertEqual(self.jobs, [(doc["id"], 1, ("waiting", 1))])

        async with self.http.get(f"/v1/documents/{doc['id']}") as r:
            got = await r.json()
        self.assertEqual((got["title"], got["state"], got["attempt"], got["error"]), ("T", "waiting", 1, None))

        async with self.pool.connection() as conn:
            await conn.execute("insert into passages (document_id, position, text) values (%s, 0, 'p')", (doc["id"],))
        async with self.http.delete(f"/v1/documents/{doc['id']}") as r:
            self.assertEqual(r.status, 204)
        async with self.pool.connection() as conn:
            self.assertEqual((await (await conn.execute("select count(*) from passages")).fetchone())[0], 0)
        for path in (f"/v1/documents/{doc['id']}", "/v1/documents/not-a-uuid"):
            async with self.http.get(path) as r:
                self.assertEqual(r.status, 404)
        async with self.http.delete(f"/v1/documents/{doc['id']}") as r:
            self.assertEqual(r.status, 404)

    async def test_retry_only_a_failed_one(self):
        async with self.http.post("/v1/documents", json={"title": "T", "text": "x"}) as r:
            id = (await r.json())["id"]
        async with self.http.post(f"/v1/documents/{id}/retry") as r:
            self.assertEqual((r.status, (await r.json())["code"]), (409, "not_failed"))
        async with self.pool.connection() as conn:
            await conn.execute("update documents set state = 'failed', error = 'boom' where id = %s", (id,))
        async with self.http.post(f"/v1/documents/{id}/retry") as r:
            self.assertEqual(r.status, 202)
            self.assertEqual((await r.json())["attempt"], 2)
        self.assertEqual(self.jobs[-1], (id, 2, ("waiting", 2)))
        async with self.http.get(f"/v1/documents/{id}") as r:
            self.assertIsNone((await r.json())["error"])
        async with self.http.post("/v1/documents/0190b5d6-0000-7000-8000-000000000000/retry") as r:
            self.assertEqual(r.status, 404)

    async def test_text_that_cant_be_stored(self):
        # Valid JSON, but Postgres text can't hold a NUL, and half a surrogate pair isn't a character at all.
        for bad in ("a\\u0000b", "a\\ud800b"):
            for field in ("title", "text"):
                body = '{"title": "T", "text": "x"}'.replace('"T"' if field == "title" else '"x"', f'"{bad}"')
                async with self.http.post("/v1/documents", data=body) as r:
                    self.assertEqual((r.status, (await r.json(content_type=None))["code"]), (400, "invalid_text"), body)
            for path in ("/v1/search", "/v1/questions"):
                async with self.http.post(path, data=f'{{"question": "{bad}"}}') as r:
                    self.assertEqual(r.status, 400, path)

    async def test_a_hanging_queue_doesnt_hold_up_the_upload(self):
        async def hang(id, attempt):
            await asyncio.sleep(30)

        with mock.patch("rag.api.QUEUE_WAIT", 0.2, create=True):
            await self.start(pool=self.pool, add_job=hang)
            start = time.monotonic()
            async with self.http.post("/v1/documents", json={"title": "T", "text": "x"}) as r:
                self.assertEqual((r.status, (await r.json())["state"]), (201, "waiting"))
        self.assertLess(time.monotonic() - start, 2)

    async def test_limits_and_validation(self):
        async with self.http.post("/v1/documents", json={"title": "T", "text": "x" * ((1 << 20) + 1)}) as r:
            self.assertEqual((r.status, (await r.json(content_type=None))["code"]), (413, "text_too_large"))
        async with self.http.post("/v1/documents", data=io.BytesIO(b"{\"title\": \"" + b"x" * (9 << 20) + b"\"}")) as r:
            self.assertEqual((r.status, r.content_type), (413, "application/problem+json"))
        for body in [{"text": "x"}, {"title": "", "text": "x"}, {"title": "T"}, {"title": "T", "text": 5}]:
            async with self.http.post("/v1/documents", json=body) as r:
                self.assertEqual(r.status, 400, body)
        async with self.http.post("/v1/documents", json={"title": "T", "text": "x" * (1 << 20)}) as r:
            self.assertEqual(r.status, 201)  # exactly 1 MiB is allowed


if __name__ == "__main__":
    unittest.main()
