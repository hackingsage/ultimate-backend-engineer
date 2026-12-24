"""One call: to servers that misbehave, and to names and URLs that try to lead us inside. Everything stays on this machine.

127.0.0.2 plays a public address, and 127.0.0.1 an internal one that no call may ever reach.
"""

import asyncio
import contextlib
import email.utils
import logging
import socket
import ssl
import time
import unittest
from pathlib import Path
from unittest import mock

import aiohttp

from tests.helpers import SelectorLoopTestCase
from tests.test_address import answers
from webhooks.address import Allowed, Lookup
from webhooks.call import _retry_after, call

OUTSIDE, INSIDE = "127.0.0.2", "127.0.0.1"
ALLOWED = Allowed(OUTSIDE + "/32")
CERTIFICATE = Path(__file__).with_name("localhost.cert")
OK = b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"


# The same words whether a name doesn't exist or leads inside: otherwise customers could use us to find out which names exist in our network.
NO_ADDRESS = "no public address found for this name"

class Server:
    """Counts connections, keeps the requests, and lets a function answer."""

    def __init__(self, answer):
        self.answer, self.connections, self.requests = answer, 0, []

    async def __call__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
        self.connections += 1
        with contextlib.suppress(OSError, asyncio.IncompleteReadError):
            head = (await reader.readuntil(b"\r\n\r\n")).decode()
            length = next((int(line.split(":")[1]) for line in head.lower().split("\r\n") if line.startswith("content-length:")), 0)
            self.requests.append((head, await reader.readexactly(length)))
            await self.answer(writer)
        writer.close()


def says(data: bytes):
    async def answer(writer):
        writer.write(data)
        await writer.drain()

    return answer


async def hangs(writer):
    await asyncio.sleep(60)


def drips(first: bytes, then: bytes = b"x"):
    async def answer(writer):
        writer.write(first)
        while True:
            writer.write(then)
            await writer.drain()
            await asyncio.sleep(0.1)

    return answer


class CallTestCase(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.lookup = Lookup(threads=2, timeout=1)
        self.addCleanup(self.lookup.close)

    async def serve(self, handler, ip: str = OUTSIDE, port: int = 0, **options) -> int:
        server = await asyncio.start_server(handler, ip, port, **options)

        async def stop():
            server.close()
            server.close_clients()

        self.addAsyncCleanup(stop)
        return server.sockets[0].getsockname()[1]

    async def both(self, outside, inside=says(OK)) -> tuple[Server, Server, int]:
        """A server outside and one inside, on the same port."""
        out, inn = Server(outside), Server(inside)
        for _ in range(20):
            port = await self.serve(out)
            try:
                await self.serve(inn, INSIDE, port)
                return out, inn, port
            except OSError:  # taken there
                continue
        self.fail("no port is free on both addresses")

    async def call(self, url: str, body: bytes = b"{}", headers={}, allowed=ALLOWED, **options):
        return await call(url, headers, body, allowed, self.lookup, **options)


class InsideTest(CallTestCase):
    """The internal server must never see a connection, whatever the customer registers."""

    async def test_a_name_that_changes_its_mind(self):
        out, inn, port = await self.both(says(OK))
        # Every way to look a name up in Python ends here, so a second lookup by aiohttp would get the internal address.
        turns = iter([OUTSIDE] + [INSIDE] * 9)

        def look_up(host, port, *args, **kwargs):  # with the port that was asked for, or nobody could ever get in through it
            return [(*info[:4], (info[4][0], port, *info[4][2:])) for info in answers(next(turns))]

        with mock.patch("socket.getaddrinfo", side_effect=look_up) as asked:
            first = await self.call(f"http://hook.test:{port}/")
            self.assertEqual((first.ok, first.status, asked.call_count), (True, 200, 1))
            second = await self.call(f"http://hook.test:{port}/")
        self.assertEqual((second.ok, second.status, second.error), (False, None, NO_ADDRESS))
        self.assertEqual((out.connections, inn.connections), (1, 0))
        self.assertIn(f"Host: hook.test:{port}\r\n", out.requests[0][0])

    async def test_one_internal_address_among_others(self):
        out, inn, port = await self.both(says(OK))
        for ips in ((OUTSIDE, INSIDE), (INSIDE, OUTSIDE), (OUTSIDE, "::1")):
            with self.subTest(ips), mock.patch("socket.getaddrinfo", return_value=answers(*ips)):
                self.assertEqual((await self.call(f"http://hook.test:{port}/")).error, NO_ADDRESS)
        self.assertEqual((out.connections, inn.connections), (0, 0))

    async def test_unusual_ways_to_write_the_address(self):
        _, inn, port = await self.both(says(OK))
        six = Server(says(OK))
        with contextlib.suppress(OSError):  # a machine without IPv6
            await self.serve(six, "::1", port)
        hosts = """127.0.0.1 2130706433 017700000001 0x7f000001 127.1 127.0.1 0177.0.0.1 0x7f.0.0.1 127.0.0.0x1 127.0.0.1. 127.0.0.1.. localhost
            localhost. LOCALHOST 0 0.0.0.0 [::1] [0:0:0:0:0:0:0:1] [::] [::ffff:127.0.0.1] [::ffff:7f00:1] [::127.0.0.1] [64:ff9b::7f00:1]
            [2002:7f00:1::] [::1%25lo] 127.0.0%2e1 %31%32%37.0.0.1 127。0。0。1 １２７.0.0.1 ①②⑦.0.0.1 ⓛocalhost loc\u00adalhost
            x@127.0.0.1 127.0.0.2@127.0.0.1 127.0.0.1\\@127.0.0.2 127.0.0.1#@127.0.0.2 127.0.0.1%00.example.com""".split()
        for host in hosts:
            for url in (f"http://{host}:{port}/", f"https://{host}:{port}/"):
                with self.subTest(url):
                    result = await self.call(url)
                    self.assertEqual((result.ok, result.status), (False, None))
        self.assertEqual((inn.connections, six.connections), (0, 0))

    async def test_an_allowed_ipv6_address(self):
        port = await self.serve(Server(says(OK)), "::1")
        for host in ("[::1]", "[0:0:0:0:0:0:0:1]"):  # two ways to write the same one
            self.assertTrue((await self.call(f"http://{host}:{port}/", allowed=Allowed("::1/128"))).ok, host)

    async def test_redirects_are_not_followed(self):
        for status in (301, 302, 303, 307, 308):
            location = b""
            out, inn, port = await self.both(lambda writer: says(location)(writer))
            location = f"HTTP/1.1 {status} Go\r\nLocation: http://{INSIDE}:{port}/\r\nContent-Length: 0\r\n\r\n".encode()
            result = await self.call(f"http://{OUTSIDE}:{port}/")
            self.assertEqual((result.ok, result.status, result.error), (False, status, f"answered {status}, and we don't follow redirects"))
            self.assertEqual((out.connections, inn.connections), (1, 0))

    async def test_no_proxy_from_the_environment(self):
        out, inn, port = await self.both(says(OK))
        proxy = f"http://{INSIDE}:{port}"
        with mock.patch.dict("os.environ", {n: proxy for n in ("http_proxy", "HTTP_PROXY", "all_proxy", "ALL_PROXY")} | {"no_proxy": ""}):
            self.assertTrue((await self.call(f"http://{OUTSIDE}:{port}/")).ok)
        self.assertEqual((out.connections, inn.connections), (1, 0))

    async def test_the_last_door(self):
        """If aiohttp ever connected to something else than what we told it, no socket would be made."""
        out, inn, port = await self.both(says(OK))
        elsewhere = [{"hostname": "x", "host": INSIDE, "port": port, "family": socket.AF_INET, "proto": 0, "flags": 0}]
        with mock.patch.object(aiohttp.TCPConnector, "_resolve_host", return_value=elsewhere):
            result = await self.call(f"http://{OUTSIDE}:{port}/")
        self.assertEqual((result.ok, result.error), (False, "address not allowed"))
        self.assertEqual((out.connections, inn.connections), (0, 0))

    async def test_without_the_setting_nothing_here_is_reachable(self):
        out, inn, port = await self.both(says(OK))
        for url in (f"http://{OUTSIDE}:{port}/", f"https://{OUTSIDE}/", "https://localhost/", "https://hook.test/"):
            with self.subTest(url), mock.patch("socket.getaddrinfo", return_value=answers(OUTSIDE)):
                self.assertIsNone((await self.call(url, allowed=Allowed())).status)
        self.assertEqual((out.connections, inn.connections), (0, 0))


class StrangeServersTest(CallTestCase):
    async def answer(self, answer, total: float = 1, **options):
        """Calls a server that answers like this. Every call must end in time: total, and a little for a busy machine."""
        self.server = Server(answer)
        port = await self.serve(self.server)
        start = time.monotonic()
        result = await self.call(f"http://{OUTSIDE}:{port}/hook?a=1", total=total, **options)
        self.took = time.monotonic() - start
        self.assertLess(self.took, total + 0.8)
        self.assertAlmostEqual(result.milliseconds / 1000, self.took, delta=0.1)
        return result

    async def test_what_is_sent(self):
        result = await self.answer(says(OK), body=b'{"a": 1}', headers={"webhook-id": "x"})
        self.assertEqual((result.ok, result.status, result.error, result.retry_after), (True, 200, None, None))
        head, body = self.server.requests[0]
        self.assertTrue(head.startswith("POST /hook?a=1 HTTP/1.1\r\n"))
        self.assertEqual(body, b'{"a": 1}')
        for line in ("webhook-id: x", "Content-Type: application/json", "Accept-Encoding: identity", "User-Agent: webhooks"):
            self.assertIn(line + "\r\n", head)

    async def test_statuses(self):
        for status, ok in ((200, True), (201, True), (204, True), (299, True), (400, False), (410, False), (500, False), (503, False)):
            result = await self.answer(says(f"HTTP/1.1 {status} X\r\nContent-Length: 0\r\n\r\n".encode()))
            self.assertEqual((result.ok, result.status, result.error), (ok, status, None if ok else f"answered {status}"))

    async def test_no_cookies(self):
        port = await self.serve(server := Server(says(b"HTTP/1.1 200 OK\r\nSet-Cookie: a=b\r\nContent-Length: 0\r\n\r\n")))
        for _ in range(2):
            with mock.patch("socket.getaddrinfo", return_value=answers(OUTSIDE)):
                self.assertTrue((await self.call(f"http://hook.test:{port}/")).ok)
        self.assertNotIn("cookie", server.requests[1][0].lower())

    async def test_retry_after(self):
        result = await self.answer(says(b"HTTP/1.1 503 Busy\r\nRetry-After: 120\r\nContent-Length: 0\r\n\r\n"))
        self.assertEqual((result.ok, result.retry_after), (False, 120))

    # ANCHOR: hanging
    async def test_servers_that_hang(self):
        for name, answer in {
            "after the request": hangs,
            "a drop at a time in the status": drips(b"HTTP/1.1 200 O", b"K"),
            "a drop at a time in a header": drips(b"HTTP/1.1 200 OK\r\nX: "),
            "headers without an end": drips(b"HTTP/1.1 200 OK\r\n", b"X: y\r\n"),
            "only promises": drips(b"", b"HTTP/1.1 100 Continue\r\n\r\n"),
        }.items():
            with self.subTest(name):
                result = await self.answer(answer)
                self.assertEqual((result.ok, result.status, result.error), (False, None, "timed out"))
    # ANCHOR_END: hanging

    async def test_a_server_that_never_accepts(self):
        with socket.create_server((OUTSIDE, 0)) as sleeping:  # the operating system connects, and nobody reads
            for body in (b"{}", b"x" * 1_000_000):  # the big one can't even be sent
                start = time.monotonic()
                result = await self.call(f"http://{OUTSIDE}:{sleeping.getsockname()[1]}/", body=body, total=0.5)
                self.assertEqual((result.ok, result.error), (False, "timed out"))
                self.assertLess(time.monotonic() - start, 1.5)

    async def test_a_slow_answer_after_the_status_changes_nothing(self):
        for first in (b"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n", b"HTTP/1.1 200 OK\r\n\r\n"):
            result = await self.answer(drips(first), total=10)
            self.assertEqual((result.ok, result.status), (True, 200))
            self.assertLess(self.took, 2)
        result = await self.answer(drips(b"HTTP/1.1 500 No\r\nContent-Length: 1000\r\n\r\n"), total=0.5)
        self.assertEqual((result.ok, result.status), (False, 500))
        self.assertLess(self.took, 0.9)

    async def test_a_gigabyte(self):
        sent = 0

        async def floods(writer):
            nonlocal sent
            writer.write(b"HTTP/1.1 200 OK\r\nContent-Length: 1000000000\r\n\r\n")
            while sent < 1_000_000_000:
                writer.write(bytes(100_000))
                await writer.drain()
                sent += 100_000

        self.assertTrue((await self.answer(floods, total=10)).ok)
        self.assertLess(self.took, 1)
        await asyncio.sleep(0.1)
        self.assertLess(sent, 20_000_000)

    async def test_servers_that_break_off(self):
        self.assertEqual((await self.answer(says(b""))).error, "closed the connection without an answer")
        self.assertEqual((await self.answer(says(b"HTTP/1.1 200 OK\r\nContent-"))).error, "closed the connection without an answer")
        result = await self.answer(says(b"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nhalf"))
        self.assertEqual((result.ok, result.status), (True, 200))

    async def test_garbage(self):
        for garbage in (
            b"\x00\xff\xfe garbage\r\n\r\n",
            b"SSH-2.0-OpenSSH_9.6\r\n\r\n",
            b"HTTP/1.1 9999 X\r\n\r\n",
            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n",
            b"HTTP/1.1 200 OK\r\nX: " + b"y" * 1_000_000 + b"\r\n\r\n",
            b"HTTP/1.1 200 OK\r\n" + b"X: y\r\n" * 100_000 + b"\r\n",
        ):
            with self.subTest(garbage[:30]):
                result = await self.answer(says(garbage))
                self.assertEqual((result.ok, result.status, result.error), (False, None, "its answer wasn't HTTP"))

    async def test_nobody_there(self):
        with socket.socket() as taken:
            taken.bind((OUTSIDE, 0))  # bound but not listening: nobody else can start there meanwhile
            result = await self.call(f"http://{OUTSIDE}:{taken.getsockname()[1]}/", connect=5)
        self.assertEqual((result.ok, result.status, result.error), (False, None, "refused the connection"))
        with mock.patch("socket.getaddrinfo", side_effect=socket.gaierror(11001, "secret.internal")):
            self.assertEqual((await self.call("https://hook.test/")).error, NO_ADDRESS)

    async def test_the_lookup_counts_too(self):
        with mock.patch("socket.getaddrinfo", side_effect=lambda *a, **k: time.sleep(0.8)):
            result = await self.call("https://hook.test/", total=0.3)
        self.assertEqual(result.error, "timed out")
        self.assertLess(result.milliseconds, 700)

    async def test_unexpected_errors_are_results_too(self):
        with mock.patch("socket.getaddrinfo", side_effect=RuntimeError("secret")), self.assertLogs("webhooks.call", "ERROR"):
            self.assertEqual((await self.call("https://hook.test/")).error, "the call failed")

    async def test_cancelling(self):
        port = await self.serve(server := Server(hangs))
        task = asyncio.create_task(self.call(f"http://{OUTSIDE}:{port}/"))
        while not server.requests:
            await asyncio.sleep(0.01)
        task.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await task


class TLSTest(CallTestCase):
    async def asyncSetUp(self):
        await super().asyncSetUp()
        # Clients that hang up in the middle of a handshake are the point here, so asyncio needn't report them.
        logging.disable(logging.ERROR)
        self.addCleanup(logging.disable, logging.NOTSET)
        self.trust = ssl.create_default_context(cafile=CERTIFICATE)  # only the test's own certificate
        self.names = []
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(CERTIFICATE)
        context.sni_callback = lambda sock, name, ctx: self.names.append(name)
        self.server = Server(says(OK))
        self.port = await self.serve(self.server, ssl=context)

    async def tls_call(self, host: str, **options):
        with mock.patch("socket.getaddrinfo", return_value=answers(OUTSIDE)):
            return await self.call(f"https://{host}:{self.port}/", **options)

    async def test_the_certificate_must_be_for_the_name(self):
        right = await self.tls_call("localhost", tls=self.trust)
        self.assertEqual((right.ok, right.error), (True, None))
        self.assertEqual(self.names, ["localhost"])  # the name, although we connected to an address of our choice
        for host in ("hook.test", OUTSIDE):
            with self.subTest(host):
                self.assertEqual((await self.tls_call(host, tls=self.trust)).error, "its certificate isn't valid")
        self.assertEqual(len(self.server.requests), 1)  # the others never got to see the news

    async def test_nobody_vouches_for_the_certificate(self):
        self.assertEqual((await self.tls_call("localhost")).error, "its certificate isn't valid")
        self.assertEqual(self.server.requests, [])

    async def test_not_tls_at_all(self):
        async def plain(reader, writer):
            await reader.read(1000)
            writer.write(b"HTTP/1.1 200 OK\r\n\r\n")
            writer.close()

        port = await self.serve(plain)
        self.assertEqual((await self.call(f"https://{OUTSIDE}:{port}/")).error, "no secure connection was possible")

    async def test_a_handshake_that_never_ends(self):
        async def silent(reader, writer):
            await asyncio.sleep(60)

        port = await self.serve(silent)
        result = await self.call(f"https://{OUTSIDE}:{port}/", total=10, connect=0.5)
        self.assertEqual(result.error, "timed out")
        self.assertLess(result.milliseconds, 2000)


class RetryAfterTest(unittest.TestCase):
    def test_values(self):
        for value, seconds in {
            "0": 0, "7": 7, "999999": 10800, "9" * 5000: 10800, "": None, "-5": None, "1.5": None, "soon": None, "٣": None, "²": None,
            "\udcff": None, "Wed, 21 Oct 2015 07:28:00 GMT": 0, "Fri, 31 Dec 9999 23:59:59 GMT": 10800, "Fri, 99 Dec 2026 00:00:00 GMT": None,
            "Mon, 01 Jan 0001 00:00:00 +2359": 0,
        }.items():
            with self.subTest(value[:40]):
                self.assertEqual(_retry_after(value), seconds)
        for date in (email.utils.formatdate(time.time() + 100, usegmt=True), email.utils.formatdate(time.time() + 100)):
            self.assertAlmostEqual(_retry_after(date), 100, delta=3)
