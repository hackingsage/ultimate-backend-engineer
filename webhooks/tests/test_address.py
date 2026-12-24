"""Which addresses and URLs are allowed, and looking names up."""

import asyncio
import socket
import threading
import time
import unittest
from unittest import mock

from tests.helpers import SelectorLoopTestCase
from webhooks import address
from webhooks.address import Allowed, BadAddress, Lookup, LookupFailed, parse

REFUSED = """
0.0.0.0 0.1.2.3 10.0.0.1 10.255.255.255 100.64.0.1 100.100.100.200 100.127.255.255 127.0.0.1 127.255.255.254 169.254.169.254 172.16.0.1
172.31.255.255 192.0.0.1 192.0.0.192 192.0.2.1 192.88.99.1 192.168.0.1 198.18.0.1 198.19.255.255 198.51.100.1 203.0.113.1 224.0.0.1
224.0.1.1 239.255.255.255 240.0.0.1 255.255.255.255 168.63.129.16
:: ::1 ::7f00:1 ::ffff:127.0.0.1 ::ffff:8.8.8.8 ::ffff:0:127.0.0.1 64:ff9b::7f00:1 64:ff9b::8.8.8.8 64:ff9b:1::1 64:ff9b:1::10.0.0.1 100::1
2001::1 2001:0:7f00:1::1 2001:2::1 2001:10::1 2001:20::1 2001:db8::1 2002:7f00:1::1 2002:808:808::1 3fff::1 4000::1 5f00::1
fc00::1 fd00:ec2::254 fe80::1 fe80::1%eth0 fec0::1 ff02::1 ff0e::1 2606:4700::1%1
2130706433 127.1 0177.0.0.1 0x7f.0.0.1 127.0.0.1. localhost 1.2.3 1.2.3.4/32
""".split() + ["", " 8.8.8.8"]
PUBLIC = """1.1.1.1 8.8.8.8 9.255.255.255 11.0.0.0 100.63.255.255 100.128.0.0 172.15.255.255 172.32.0.0 192.167.255.255 192.169.0.0
198.17.255.255 198.20.0.0 223.255.255.255 2001:200::1 2001:4860:4860::8888 2606:4700:4700::1111 2a00:1450::1""".split()


class AllowedTest(unittest.TestCase):
    def test_addresses(self):
        for ip in REFUSED:
            with self.subTest(ip):
                self.assertFalse(Allowed().check(ip))
        for ip in PUBLIC:
            with self.subTest(ip):
                self.assertTrue(Allowed().check(ip))

    def test_named_networks(self):
        allowed = Allowed("127.0.0.1/32, ::1/128")
        self.assertTrue(allowed.check("127.0.0.1"))
        self.assertTrue(allowed.check("::1", named_only=True))
        self.assertTrue(allowed.check("8.8.8.8"))
        self.assertFalse(allowed.check("8.8.8.8", named_only=True))
        for ip in ("127.0.0.2", "10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::7f00:1"):
            self.assertFalse(allowed.check(ip))
        with self.assertRaises(ValueError):  # a typing error in the setting must stop the program
            Allowed("127.0.0.1/33")

    def test_good_urls(self):
        for url in (
            "https://example.com",
            "https://example.com/hook?a=1&b=%20",
            "HTTPS://Example.COM:8443/",
            "https://example.com:443?x=user@home",
            "https://xn--bcher-kva.example/",
            "https://a_b.example.com/",
            "https://8.8.8.8/",
            "https://[2606:4700:4700::1111]:8443/x",
        ):
            with self.subTest(url):
                Allowed().check_url(url)

    def test_bad_urls(self):
        for url, reason in {
            "": "isn't a URL",
            "example.com": "isn't a URL",
            "ftp://example.com/": "isn't a URL",
            "https:///x": "isn't a URL",
            "https:example.com": "isn't a URL",
            "http://example.com/": "must start with https",
            "https://example.com:80/": "443 or 8443",
            "https://example.com:22/": "443 or 8443",
            "https://example.com:/": "isn't a URL",
            "https://example.com:0/": "port",
            "https://example.com:99999/": "port",
            "https://example.com:-1/": "isn't a URL",
            "https://user@example.com/": "user name",
            "https://user:pw@example.com/": "user name",
            "https://@example.com/": "user name",
            "https://example.com/#x": "fragment",
            "https://example.com#@127.0.0.1/": "fragment",
            "https://example.com\\@127.0.0.1/": "user name",
            "https://example.com\\.evil.test/": "isn't a URL",
            "https://exa mple.com/": "isn't a URL",
            " https://example.com/": "isn't a URL",
            "https://example.com/\n": "isn't a URL",
            "https://example.com/a\r\nHost: x": "isn't a URL",
            "https://exa\tmple.com/": "isn't a URL",
            "https://b\u00fccher.example/": "ASCII",
            "https://\uff11\uff12\uff17.0.0.1/": "ASCII",  # full-width digits
            "https://\u24d4xample.com/": "ASCII",
            "https://127.0.0%2e1/": "isn't a URL",
            "https://%6cocalhost/": "isn't a URL",
            "https://localhost/": "isn't a public one",
            "https://intranet/": "isn't a public one",
            "https://example.com./": "host name",
            "https://127.0.0.1./": "host name",
            "https://a..example.com/": "host name",
            "https://-a.example.com/": "host name",
            "https://" + "a" * 64 + ".example.com/": "host name",
            "https://" + "a." * 130 + "com/": "host name",
            "https://example.com/" + "a" * 2000: "longer",
            "https://127.0.0.1/": "isn't allowed",
            "https://169.254.169.254/latest/meta-data/": "isn't allowed",
            "https://[::1]/": "isn't allowed",
            "https://[::ffff:127.0.0.1]/": "isn't allowed",
            "https://[0:0:0:0:0:ffff:7f00:1]/": "isn't allowed",
            "https://[64:ff9b::7f00:1]/": "isn't allowed",
            "https://[fe80::1%25eth0]/": "isn't a URL",
            "https://[v1.x]/": "isn't a URL",
            "https://2130706433/": "plain numbers",
            "https://127.1/": "plain numbers",
            "https://0177.0.0.1/": "plain numbers",
            "https://0x7f000001/": "plain numbers",
            "https://0x7f.0.0.0x1/": "plain numbers",
            "https://0X7F.1/": "plain numbers",
            "https://127.0.0.256/": "plain numbers",
            "https://1.2.3.4.5/": "plain numbers",
            "https://example.0x/": "plain numbers",
        }.items():
            with self.subTest(url), self.assertRaisesRegex(BadAddress, reason):
                Allowed().check_url(url)

    def test_plain_http_only_for_named_networks(self):
        allowed = Allowed("127.0.0.1/32")
        for url in ("http://127.0.0.1:9000/", "http://localhost:9000/", "https://localhost:9000/"):
            allowed.check_url(url)
        for url in ("http://8.8.8.8/", "https://8.8.8.8:22/", "http://127.0.0.2:9000/"):
            with self.subTest(url), self.assertRaisesRegex(BadAddress, "isn't allowed"):
                allowed.check_url(url)


class BusyTest(SelectorLoopTestCase):
    async def test_no_free_thread_is_our_problem(self):
        """Names whose lookups take ages hold all threads. The next call must not look like a failure of its server."""
        lookup, go = Lookup(threads=2, timeout=0.1), threading.Event()
        self.addCleanup(lookup.close)
        self.addCleanup(go.set)
        allowed = Allowed("")

        def ages(host, port, *args, **kwargs):
            go.wait(20)
            return answers("93.184.216.34")

        with mock.patch("socket.getaddrinfo", ages), mock.patch.object(address, "WAIT", 0.2):
            for _ in range(2):
                with self.assertRaises(LookupFailed):
                    await lookup.addresses(allowed.target("https://slow.example/"), allowed)
            with self.assertRaises(address.Busy):
                await lookup.addresses(allowed.target("https://good.example/"), allowed)
            go.set()
            await asyncio.sleep(0.2)
            self.assertEqual(await lookup.addresses(allowed.target("https://good.example/"), allowed), ["93.184.216.34"])


def answers(*ips: str):
    """What socket.getaddrinfo returns for a name with these addresses."""
    return [
        (socket.AF_INET6 if ":" in ip else socket.AF_INET, socket.SOCK_STREAM, 6, "", (ip, 443, 0, 0) if ":" in ip else (ip, 443)) for ip in ips
    ]


class LookupTest(SelectorLoopTestCase):
    async def look(self, *ips: str, allowed=Allowed(), url="https://example.com/"):
        lookup = Lookup(threads=1)
        self.addCleanup(lookup.close)
        with mock.patch("socket.getaddrinfo", return_value=answers(*ips)):
            return await lookup.addresses(parse(url), allowed)

    async def test_all_addresses_must_be_allowed(self):
        self.assertEqual(await self.look("8.8.8.8", "2606:4700::1", "8.8.8.8"), ["8.8.8.8", "2606:4700::1"])
        for ips in (("8.8.8.8", "10.0.0.1"), ("10.0.0.1", "8.8.8.8"), ("8.8.8.8", "::1"), ("::ffff:8.8.8.8",), ("fe80::1%3",)):
            with self.subTest(ips), self.assertRaises(BadAddress) as caught:
                await self.look(*ips)
            self.assertFalse(any(ip in str(caught.exception) for ip in ips))
        with self.assertRaises(LookupFailed):
            await self.look()

    async def test_plain_http_to_a_name_needs_a_named_network(self):
        allowed = Allowed("127.0.0.1/32")
        self.assertEqual(await self.look("127.0.0.1", allowed=allowed, url="http://example.com:9000/"), ["127.0.0.1"])
        for url in ("http://example.com/", "https://example.com:22/"):
            with self.subTest(url), self.assertRaises(BadAddress):
                await self.look("8.8.8.8", allowed=allowed, url=url)

    async def test_failures(self):
        lookup = Lookup(threads=1)
        self.addCleanup(lookup.close)
        for exc in (socket.gaierror(11001, "no"), UnicodeError("label too long")):
            with mock.patch("socket.getaddrinfo", side_effect=exc), self.assertRaisesRegex(LookupFailed, "no public address"):
                await lookup.addresses(parse("https://example.com/"), Allowed())

    async def test_a_hanging_name_server_costs_its_own_room_only(self):
        hang = threading.Event()
        self.addCleanup(hang.set)

        def getaddrinfo(host, *args, **kwargs):
            if host == "slow.test":
                hang.wait(30)
            return answers("8.8.8.8")

        slow, quick = Lookup(threads=1, timeout=0.2), Lookup(threads=1, timeout=5)
        self.addCleanup(slow.close)
        self.addCleanup(quick.close)
        with mock.patch("socket.getaddrinfo", getaddrinfo):
            start = time.monotonic()
            with self.assertRaisesRegex(LookupFailed, "timed out"):
                await slow.addresses(parse("https://slow.test/"), Allowed())
            with self.assertRaises(address.Busy):  # its only thread is still at it
                await slow.addresses(parse("https://example.com/"), Allowed())
            self.assertEqual(await quick.addresses(parse("https://example.com/"), Allowed()), ["8.8.8.8"])
            self.assertLess(time.monotonic() - start, 3)
