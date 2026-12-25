import asyncio
import json
import logging
import os
import re
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import types
import unittest
import unittest.mock
import urllib.error
import urllib.request
from importlib.util import find_spec
from pathlib import Path
from urllib.parse import urlencode

import aiohttp

for name in ("files", "questions", "windows"):  # stand-ins until they're written: then this does nothing, and can go
    if find_spec("analytics." + name) is None:
        sys.modules["analytics." + name] = types.ModuleType("analytics." + name)
        sys.modules["analytics.files"].Snapshot = object

from analytics import api  # noqa: E402
from analytics.config import Config  # noqa: E402

HERE = Path(__file__).parents[1]
PASSWORD = "pässword"
RANGE = {"currency": "INR", "from": "2026-12-24T00:00:00Z", "to": "2026-12-24T03:00:00Z"}
FLOW, BUSIEST = RANGE | {"step": "hour"}, RANGE | {"by": "sent"}
FIRST = 1_798_070_400_000_000  # 2026-12-24T00:00:00Z
HOUR = 3_600_000_000
BIG = 3 * 2**63 + 1


class Damaged(Exception): ...


class TooSlow(Exception): ...


class TooMuch(Exception): ...


class FakeSnapshot:
    version, complete_until, late = 7, FIRST + HOUR, 2
    manifest = {
        "files": [{"day": day, "rows": rows, "bytes": size}
                  for day, rows, size in (("2026-12-23", 3, 400), ("2026-12-24", 2, 300), ("2026-12-24", 1, 200))],
        "losses": [{"partition": 0, "from": None, "to": 9, "clear_at": None}],
        "holes": [{"from": None, "to": 9, "count": 1}, {"from": 20, "to": 30, "count": 4}],
    }

    def missing(self, start: int, end: int) -> list[dict]:
        return [{"why": "lost", "from": None, "to": start + 1}, {"why": "hole", "from": start, "to": end}]


class ApiCase(unittest.IsolatedAsyncioTestCase):
    """The real API over HTTP, with stand-ins for the files and the questions."""

    password = PASSWORD

    async def asyncSetUp(self):
        folder = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        (self.folder / "manifest-000000000007.json").touch()
        self.snapshot, self.calls, self.error = FakeSnapshot(), [], None
        self.go_on = threading.Event()  # questions wait for it
        self.go_on.set()
        self.addCleanup(self.go_on.set)

        def load(folder):
            self.assertEqual(folder, self.folder)
            if self.error:
                raise self.error
            return self.snapshot

        def answer(name, result):
            def question(s, *args):
                self.calls.append((name, *args))
                self.go_on.wait(20)
                return result(*args)

            return question

        def edges(start, end, step, zone):
            size = api.STEPS[step] * 1_000_000
            self.assertLess((end - start) / size, 10_000, "a list this long must never be built")
            self.assertIsNot(threading.current_thread(), threading.main_thread(), "a long list takes a while, and others wait")
            self.zone = zone
            return [*range(start, end, size), end]

        window = {"transfers": 1, "moved": BIG, "deposits": 0, "deposited": 0}
        fakes = {
            "files": types.SimpleNamespace(
                Snapshot=FakeSnapshot, Damaged=Damaged, TooSlow=TooSlow, load=load,
                ask=lambda folder, question, seconds=10: question(load(folder)),
            ),
            "windows": types.SimpleNamespace(edges=edges),
            "questions": types.SimpleNamespace(
                TooMuch=TooMuch,
                flow=answer("flow", lambda _, edges: [window | {"start": start} for start in edges[:-1]]),
                sizes=answer("sizes", lambda *_: {"count": 1, "min": 0, "median": BIG, "p90": BIG, "p99": BIG, "max": None}),
                busiest=answer("busiest", lambda *_: [{"account": "a", "transfers": 5, "sent": BIG, "received": 0}]),
            ),
        }
        patch = unittest.mock.patch.multiple(api, **fakes)
        patch.start()
        self.addCleanup(patch.stop)
        runner = await api.listen(api.make_app(self.folder, self.password), "127.0.0.1", 0)
        self.addAsyncCleanup(runner.cleanup)
        self.port = runner.addresses[0][1]
        self.http = await self.enterAsyncContext(aiohttp.ClientSession(f"http://127.0.0.1:{self.port}"))
        self.addCleanup(self.go_on.set)  # before the runner's cleanup, which waits for questions

    async def ask(self, path: str, query=(), headers: dict | None = None):
        """Returns the status and the answer. Checks that errors are problem documents."""
        headers = {"Authorization": f"Bearer {PASSWORD}"} if headers is None else headers
        async with self.http.get(path + "?" + urlencode(query), headers=headers) as resp:
            self.headers = resp.headers
            text = await resp.text()
            if resp.status >= 400:
                self.assertEqual(resp.content_type, "application/problem+json", text)
                self.assertEqual(json.loads(text)["status"], resp.status)
            return resp.status, json.loads(text) if "json" in resp.content_type else text

    async def refused(self, path: str, query, status: int, code: str) -> str:
        got, problem = await self.ask(path, query)
        self.assertEqual((got, problem.get("code")), (status, code), f"{path} {str(query)[:200]}")
        return problem["detail"]


class AnswerTest(ApiCase):
    async def test_flow(self):
        status, answer = await self.ask("/v1/flow", FLOW | {"tz": "Asia/Kolkata"})
        self.assertEqual(status, 200)
        self.assertEqual(self.calls, [("flow", "INR", [FIRST + n * HOUR for n in range(4)])])
        self.assertEqual(str(self.zone), "Asia/Kolkata")
        self.assertEqual([w["start"] for w in answer["result"]], [f"2026-12-24T0{h}:30:00+05:30" for h in (5, 6, 7)])
        window = {"start": "2026-12-24T05:30:00+05:30", "transfers": 1, "moved": "27670116110564327425", "deposits": 0, "deposited": "0"}
        self.assertEqual(answer["result"][0], window)
        self.assertEqual((answer["version"], answer["complete_until"]), (7, "2026-12-24T01:00:00+00:00"))
        self.assertEqual(answer["missing"], [{"why": "lost", "from": None,
                                              "to": "2026-12-24T00:00:00.000001+00:00"},
                                             {"why": "hole", "from": "2026-12-24T00:00:00+00:00", "to": "2026-12-24T03:00:00+00:00"}])  # fmt: skip
        self.snapshot.complete_until = None
        _, answer = await self.ask("/v1/flow", FLOW)
        self.assertIsNone(answer["complete_until"])
        self.assertEqual(str(self.zone), "UTC")

    async def test_sizes_and_busiest(self):
        _, answer = await self.ask("/v1/sizes", RANGE)
        self.assertEqual(answer["result"], {"count": 1, "min": "0", "median": str(BIG), "p90": str(BIG), "p99": str(BIG), "max": None})
        _, answer = await self.ask("/v1/busiest", BUSIEST)
        self.assertEqual(answer["result"], [{"account": "a", "transfers": 5, "sent": str(BIG), "received": "0"}])
        await self.ask("/v1/busiest", BUSIEST | {"by": "transfers", "limit": "100"})
        self.assertEqual(self.calls, [("sizes", "INR", FIRST, FIRST + 3 * HOUR), ("busiest", "INR", FIRST, FIRST + 3 * HOUR, "sent", 10),
                                      ("busiest", "INR", FIRST, FIRST + 3 * HOUR, "transfers", 100)])  # fmt: skip

    async def test_status_and_metrics(self):
        expected = {"version": 7, "complete_until": "2026-12-24T01:00:00+00:00", "files": 3, "rows": 6, "bytes": 900, "holes": 5, "losses": 1,
                    "late": 2, "days": {"count": 2, "first": "2026-12-23", "last": "2026-12-24"}}  # fmt: skip
        self.assertEqual(await self.ask("/v1/status"), (200, expected))
        self.assertEqual(await self.ask("/healthz", headers={}), (200, "ok\n"))
        status, text = await self.ask("/metrics", headers={})
        self.assertEqual(status, 200)
        self.assertIn("# TYPE analytics_rows gauge\nanalytics_rows 6\n", text)
        self.assertIn(f"analytics_complete_until_seconds {(FIRST + HOUR) / 1e6}\n", text)
        self.snapshot.complete_until = None
        self.snapshot.manifest = {"files": [], "losses": [], "holes": []}
        self.assertEqual((await self.ask("/v1/status"))[1]["days"], {"count": 0, "first": None, "last": None})
        self.assertNotIn("complete", (await self.ask("/metrics"))[1])


class ParameterTest(ApiCase):
    async def test_missing_repeated_unknown(self):
        for path, query, optional in (("/v1/flow", FLOW, "tz"), ("/v1/sizes", RANGE, None), ("/v1/busiest", BUSIEST, "limit")):
            for name in query:
                self.assertIn(name, await self.refused(path, {k: v for k, v in query.items() if k != name}, 400, "missing_parameter"))
                await self.refused(path, [*query.items(), (name, query[name])], 400, "repeated_parameter")
            if optional:
                await self.refused(path, [*query.items(), (optional, "1"), (optional, "1")], 400, "repeated_parameter")
            for unknown in ("x", "From", "", "from\0"):
                await self.refused(path, query | {unknown: "1"}, 400, "unknown_parameter")
        await self.refused("/v1/sizes", RANGE | {"tz": "UTC"}, 400, "unknown_parameter")
        await self.refused("/v1/status", {"tz": "UTC"}, 400, "unknown_parameter")
        self.assertEqual(self.calls, [])

    async def test_wrong_values(self):
        for name, path, query, values in (
            ("currency", "/v1/sizes", RANGE, ("", "inr", "IN", "INRR", "ÄÖÜ", "INR\n", "IN1")),
            ("step", "/v1/flow", FLOW, ("", "week", "Hour", "60")),
            ("by", "/v1/busiest", BUSIEST, ("", "count", "Sent")),
            ("limit", "/v1/busiest", BUSIEST, ("", "0", "101", "-1", "+1", "1.0", "1_0", "\u0661\u0662", " 1", "1\n", "9" * 5000)),
            ("tz", "/v1/flow", FLOW, ("", "../../x", "..\\..\\x", "/etc/passwd", "C:/x", "America", "NUL", "CON", "UTC\0", "UTC ", "x" * 5000,
                                    "\u0661", "Asia/Nowhere")),
        ):
            for value in values:
                await self.refused(path, query | {name: value}, 400, "invalid_" + name)
        self.assertEqual((await self.ask("/v1/sizes", RANGE | {"currency": "XXX"}))[0], 200, "nobody uses it, which is no mistake")
        for limit in ("1", "100"):
            self.assertEqual((await self.ask("/v1/busiest", BUSIEST | {"limit": limit}))[0], 200)

    async def test_times(self):
        for name in ("from", "to"):
            for value in (
                "", "now", "2026-12-24", "2026-12-24T01:00:00", "2026-12-24T01:00Z", "20261224T010000Z", "2026-W52-4T01:00:00Z",
                "2026-02-30T01:00:00Z",
                "2026-12-24T25:00:00Z", "2026-12-24T01:00:60Z", "2026-12-24T01:00:00+05:99", "2026-12-24T01:00:00+24:00",
                "2026-12-24T01:00:00+05:30:15",
                "2026-12-24T01:00:00.1234567Z", "2026-12-24T01:00:00.Z", "2026-12-24T01:00:00Z\n", "\u0662\u0660\u0662\u0666-12-24T01:00:00Z",
                "1798070400",
                "0000-01-01T00:00:00Z", "0001-01-01T00:00:00+14:00", "0001-12-31T23:59:59Z", "9999-01-01T00:00:00Z",
                "9999-12-31T23:59:59-14:00", "10000-01-01T00:00:00Z",
            ):  # fmt: skip
                await self.refused("/v1/sizes", RANGE | {name: value}, 400, "invalid_" + name)
        self.assertIn("%2B", await self.refused("/v1/sizes", RANGE | {"from": "2026-12-24T01:00:00 05:30"}, 400, "invalid_from"))
        for start, end in ((RANGE["from"], RANGE["from"]), (RANGE["to"], RANGE["from"]), ("2026-12-24T05:30:00+05:30", RANGE["from"])):
            await self.refused("/v1/sizes", RANGE | {"from": start, "to": end}, 400, "invalid_range")
        self.assertEqual(self.calls, [])
        for start, end, micros in (("2026-12-24T05:30:00.000001+05:30", "2026-12-24T00:00:00.000002Z", (FIRST + 1, FIRST + 2)),
                                   ("2026-12-23T16:00:00.5-08:00", "2026-12-24T00:00:01Z", (FIRST + 500_000, FIRST + 1_000_000)),
                                   ("0002-01-01T00:00:00Z", "9998-12-31T23:59:59.999999Z",
                                    (-62_104_060_800_000_000, 253_370_764_799_999_999))):  # fmt: skip
            self.assertEqual((await self.ask("/v1/sizes", RANGE | {"from": start, "to": end}))[0], 200)
            self.assertEqual(self.calls.pop(), ("sizes", "INR", *micros))

    async def test_windows(self):
        for step, last, over in (("minute", "2026-12-25T01:00:00Z", "2026-12-25T01:00:00.000001Z"),
                                 ("hour", "2027-02-24T12:00:00Z", "2027-02-24T12:00:01Z"),
                                 ("day", "2031-02-01T00:00:00Z", "2031-02-02T00:00:00Z")):  # fmt: skip
            status, answer = await self.ask("/v1/flow", FLOW | {"step": step, "to": last})
            self.assertEqual((status, len(answer["result"])), (200, 1500), step)
            await self.refused("/v1/flow", FLOW | {"step": step, "to": over}, 400, "too_many_windows")
        for step in ("minute", "hour", "day"):
            began = time.perf_counter()
            query = FLOW | {"step": step, "from": "0002-01-01T00:00:00Z", "to": "9998-12-31T00:00:00Z"}
            await self.refused("/v1/flow", query, 400, "too_many_windows")
            self.assertLess(time.perf_counter() - began, 1)

    async def test_the_oldest_and_latest_years_in_every_direction(self):
        for tz in ("Pacific/Kiritimati", "Etc/GMT+12", "Africa/Monrovia"):
            for start, end in (("0002-01-01T00:00:00Z", "0002-01-01T01:00:00Z"), ("9998-12-31T23:00:00Z", "9998-12-31T23:59:59Z")):
                status, answer = await self.ask("/v1/flow", FLOW | {"tz": tz, "from": start, "to": end})
                self.assertEqual(status, 200)
                self.assertRegex(answer["result"][0]["start"], r"T\d\d:\d\d:\d\d[+-]\d\d:\d\d$", "RFC 3339 knows no seconds in an offset")


class PasswordTest(ApiCase):
    async def raw(self, value: bytes) -> int:
        """The status for a header with exactly these bytes."""
        reader, writer = await asyncio.open_connection("127.0.0.1", self.port)
        writer.write(b"GET /v1/status HTTP/1.1\r\nHost: x\r\nConnection: close\r\nAuthorization: " + value + b"\r\n\r\n")
        line = await reader.readline()
        writer.close()
        return int(line.split()[1])

    async def test_who_may_ask(self):
        right = b"Bearer " + PASSWORD.encode()
        self.assertEqual(await self.raw(right), 200)
        for wrong in (b"", b"Bearer", b"Bearer ", PASSWORD.encode(), b"Basic " + PASSWORD.encode(), right[:-1], right + b"x",
                      right.upper(), right + b" " + right,
                      b"Bearer " + PASSWORD.encode("latin-1"), b"Bearer \xff\xfe\x80", b"Bearer \xed\xa0\x80"):  # fmt: skip
            self.assertEqual(await self.raw(wrong), 401, wrong)
        for path in ("/v1/flow", "/v1/sizes", "/v1/busiest", "/v1/status", "/nothing"):
            self.assertEqual((await self.ask(path, headers={}))[0], 401, path)
            self.assertEqual(self.headers["WWW-Authenticate"], "Bearer")
        self.assertEqual((await self.ask("/nothing"))[0], 404)
        async with self.http.post("/v1/status", headers={"Authorization": f"Bearer {PASSWORD}"}) as resp:
            self.assertEqual((resp.status, resp.headers["Allow"]), (405, "GET,HEAD"))

    async def test_never_in_the_log(self):
        with self.assertLogs(level=logging.DEBUG) as logs:
            self.assertEqual(await self.raw(b"Bearer " + PASSWORD.encode() + b"\x00"), 400)
            self.assertEqual(await self.raw(b"Bearer " + PASSWORD.encode() + b"x"), 401)
        self.assertNotIn("ssword", "\n".join(logs.output))


class NoPasswordTest(ApiCase):
    password = ""

    async def test_everybody_on_this_machine(self):
        self.assertEqual((await self.ask("/v1/status", headers={}))[0], 200)
        self.assertEqual((await self.ask("/v1/status"))[0], 200)


class TroubleTest(ApiCase):
    async def start_four(self) -> list[asyncio.Task]:
        self.go_on.clear()
        tasks = [asyncio.create_task(self.ask("/v1/sizes", RANGE)) for _ in range(4)]
        async with asyncio.timeout(5):
            while len(self.calls) < 4:
                await asyncio.sleep(0.01)
        return tasks

    # ANCHOR: four_places
    async def test_a_fifth_question(self):
        four = await self.start_four()
        for path, query in (("/v1/flow", FLOW), ("/v1/sizes", RANGE), ("/v1/busiest", BUSIEST)):
            await self.refused(path, query, 503, "busy")
            self.assertEqual(self.headers["Retry-After"], "1")
        self.assertEqual((await self.ask("/v1/status"))[0], 200, "an operator can still look")
        self.go_on.set()
        self.assertEqual([status for status, _ in await asyncio.gather(*four)], [200] * 4)
        self.assertEqual((await self.ask("/v1/sizes", RANGE))[0], 200)

    async def test_hanging_up_frees_no_place(self):
        for task in await self.start_four():
            task.cancel()  # this closes the connection
        await asyncio.sleep(0.3)
        await self.refused("/v1/sizes", RANGE, 503, "busy")
        self.assertEqual(len(self.calls), 4)
        self.go_on.set()
        async with asyncio.timeout(5):
            while (await self.ask("/v1/sizes", RANGE))[0] != 200:
                await asyncio.sleep(0.01)
    # ANCHOR_END: four_places

    async def test_failures_free_their_place(self):
        self.error = TooSlow()
        for _ in range(6):
            self.assertIn("shorter time", await self.refused("/v1/flow", FLOW, 503, "too_slow"))
        self.error = TooMuch()
        for _ in range(6):
            await self.refused("/v1/sizes", RANGE, 422, "too_much")

    async def test_damaged(self):
        for error in (Damaged("12.col: wrong checksum"), FileNotFoundError(2, "No such file", "12.col")):
            self.error = error
            for path, query in (("/v1/flow", FLOW), ("/v1/sizes", RANGE), ("/v1/busiest", BUSIEST), ("/v1/status", ()), ("/metrics", ())):
                with self.assertLogs("analytics.api", logging.ERROR) as logs:
                    detail = await self.refused(path, query, 500, "damaged")
                self.assertIn("12.col", logs.output[0])
                self.assertNotRegex(detail, r"\d")

    async def test_a_file_that_windows_refuses(self):
        self.error = PermissionError(13, "Permission denied", "12.col")
        for path, query in (("/v1/sizes", RANGE), ("/v1/status", ())):
            with self.assertLogs("analytics.api", logging.WARNING) as logs:
                self.assertNotIn("12.col", await self.refused(path, query, 503, "unavailable"))
            self.assertIn("12.col", logs.output[0])

    async def test_our_own_mistake(self):
        self.error = ZeroDivisionError("secret")
        with self.assertLogs("analytics.api", logging.ERROR) as logs:
            self.assertNotIn("secret", await self.refused("/v1/sizes", RANGE, 500, "internal"))
        self.assertIn("secret", logs.output[0])

    async def test_nothing_yet(self):
        (self.folder / "manifest-000000000007.json").unlink()
        self.error = FileNotFoundError()
        for remove in (False, True):
            if remove:
                self.folder.rmdir()
            for path, query in (("/v1/flow", FLOW), ("/v1/sizes", RANGE), ("/v1/busiest", BUSIEST), ("/v1/status", ()), ("/metrics", ())):
                self.assertEqual(await self.refused(path, query, 503, "nothing_yet"), "nothing has been taken in yet")
        self.assertEqual((await self.ask("/healthz"))[0], 200)


class ContractTest(ApiCase):
    async def test_openapi_lists_the_same_routes_and_parameters(self):
        """Indentation is enough to find them: two spaces before a path, four before a method."""
        described, path = {}, None
        for line in (HERE / "openapi.yaml").read_text(encoding="utf-8").splitlines():
            if m := re.fullmatch(r"  (/\S*):", line):
                path = m[1]
            elif path and (m := re.fullmatch(r"    (get|post|put|patch|delete):", line)):
                self.assertEqual(m[1], "get")
                described[path] = {}
            elif path and (m := re.match(r"        - \{ (?:\$ref: '#/components/parameters/|name: )(\w+)(.*)", line)):
                described[path][m[1]] = "$ref" in line or "required: true" in line
            elif re.match(r"\S", line):
                path = None
        app = api.make_app(self.folder, "")
        self.assertEqual(sorted(described), sorted(r.resource.canonical for r in app.router.routes() if r.method == "GET"))
        for path, parameters in described.items():
            if path not in api.OPEN:  # the others say themselves what they know
                known = (await self.refused(path, {"?": ""}, 400, "unknown_parameter")).partition(": ")[2]
                self.assertEqual(known, ", ".join(sorted(parameters)) or "none", path)
                if required := sorted(name for name, needed in parameters.items() if needed):
                    self.assertEqual((await self.refused(path, {}, 400, "missing_parameter")).partition(": ")[2], ", ".join(required), path)


class ConfigTest(unittest.TestCase):
    def test_where_to_listen(self):
        def address(listen="", password="", folder="x"):
            return Config.from_env({"ANALYTICS_DIR": folder, "LISTEN": listen, "ANALYTICS_PASSWORD": password}).address()

        self.assertEqual(address(), ("127.0.0.1", 8090))
        self.assertEqual(address("[::1]:1"), ("::1", 1))
        self.assertEqual(address("localhost:65535"), ("localhost", 65535))
        for listen in ("0.0.0.0:8090", ":8090", "[::]:8090", "192.168.1.5:8090", "example.com:8090", "127.0.0.1.example.com:8090"):
            with self.assertRaisesRegex(SystemExit, "ANALYTICS_PASSWORD"):
                address(listen)
            address(listen, "secret")
        for listen in ("127.0.0.1", "8090", "127.0.0.1:", "127.0.0.1:x", "127.0.0.1:-1", "127.0.0.1:65536", "127.0.0.1:\u0661"):
            with self.assertRaisesRegex(SystemExit, "LISTEN"):
                address(listen)
        with self.assertRaisesRegex(SystemExit, "ANALYTICS_DIR"):
            address(folder="")


class ProgramTest(unittest.TestCase):
    def test_starts_answers_and_stops(self):
        # Windows can send Ctrl+C only to everybody at this console, us included.
        # Ctrl+Break can go to one program, so there we turn it into Ctrl+C.
        program = """if True:
            import runpy, signal, sys
            import tests.test_api
            if sys.platform == "win32":
                signal.signal(signal.SIGBREAK, lambda *_: signal.raise_signal(signal.SIGINT))
            sys.argv = ["analytics", "serve"]
            runpy.run_module("analytics", run_name="__main__", alter_sys=True)"""
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        with tempfile.TemporaryDirectory() as folder, tempfile.TemporaryFile("w+") as log:
            settings = {"ANALYTICS_DIR": folder, "LISTEN": f"127.0.0.1:{port}", "ANALYTICS_PASSWORD": "secret"}
            env = os.environ | settings | {"PYTHONPATH": str(HERE)}
            windows = sys.platform == "win32"
            flags = subprocess.CREATE_NEW_PROCESS_GROUP if windows else 0
            process = subprocess.Popen([sys.executable, "-c", program], cwd=HERE, env=env, stdout=log, stderr=log, creationflags=flags)
            self.addCleanup(process.wait)
            self.addCleanup(process.kill)

            def get(path: str, password: str = "") -> int:
                request = urllib.request.Request(f"http://127.0.0.1:{port}{path}", headers={"Authorization": f"Bearer {password}"})
                try:
                    with urllib.request.urlopen(request, timeout=5) as resp:
                        return resp.status
                except urllib.error.HTTPError as e:
                    e.close()
                    return e.code

            until = time.monotonic() + 20
            while process.poll() is None and time.monotonic() < until:
                try:
                    self.assertEqual(get("/healthz"), 200)
                    break
                except OSError:
                    time.sleep(0.05)
            else:
                log.seek(0)
                self.fail("it didn't start: " + log.read())
            self.assertEqual(get("/v1/status"), 401)
            self.assertEqual(get("/v1/status", "secret"), 503, "the folder is empty")
            process.send_signal(signal.CTRL_BREAK_EVENT if windows else signal.SIGINT)
            code = process.wait(10)
            log.seek(0)
            text = log.read()
            self.assertEqual(code, 130, text)
            self.assertNotIn("Traceback", text)
            self.assertNotIn("Task was destroyed", text)
