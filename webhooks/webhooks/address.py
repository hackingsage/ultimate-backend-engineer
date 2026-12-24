"""Which addresses may be called. Customers choose the URLs, so without this they could make us call our own network."""

import asyncio
import ipaddress
import logging
import re
import socket
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass


log = logging.getLogger(__name__)

# The same words whether a name doesn't exist or leads inside. Otherwise customers could use us to find out which names our network has.
NO_ADDRESS = "no public address found for this name"

class BadAddress(Exception):
    """This URL won't be called. The text is for the customer."""


class LookupFailed(Exception):
    """The name leads nowhere at the moment. The text is for the customer."""


# ANCHOR: networks
# IPv4 addresses that aren't somebody's public server, from IANA's list of special addresses. Python's is_global isn't enough: it says
# yes to multicast addresses, for example.
NOT_PUBLIC = [
    ipaddress.ip_network(n)
    for n in (
        "0.0.0.0/8",  # "this network". On Linux, 0.0.0.0 reaches the machine itself
        "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",  # private
        "100.64.0.0/10",  # shared, between a provider and its customers
        "127.0.0.0/8",  # this machine
        "169.254.0.0/16",  # link-local. 169.254.169.254 is where clouds hand out keys
        "168.63.129.16/32",  # looks public, but inside Azure it's the host's own service
        "192.0.0.0/24", "192.88.99.0/24",  # for protocols; the old 6to4 relays
        "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24",  # for documentation
        "198.18.0.0/15",  # for measuring networks
        "224.0.0.0/4",  # multicast
        "240.0.0.0/4",  # reserved, and broadcast at its end
    )
]

# For IPv6 it's the other way round: all public servers are in here. So IPv4 addresses wrapped as ::ffff:127.0.0.1, 64:ff9b::7f00:1 and
# 64:ff9b:1::7f00:1 are out already, like ::1, private fc00::/7, link-local fe80::/10 and multicast ff00::/8.
PUBLIC_6 = ipaddress.ip_network("2000::/3")
NOT_PUBLIC_6 = [
    ipaddress.ip_network(n)
    for n in (
        "2001::/23",  # for protocols. Teredo, 2001::/32, wraps IPv4 addresses
        "2002::/16",  # 6to4 wraps IPv4 addresses too
        "2001:db8::/32", "3fff::/20",  # for documentation
    )
]
# shortcut: a network can translate other IPv6 addresses to IPv4 with a prefix of its own (NAT64), which nobody can recognise from
# outside. Add yours to NOT_PUBLIC_6 if you have one.
# ANCHOR_END: networks


# ANCHOR: target
# Stricter than the standard: what isn't in here has no second reading. Two programs that read one URL differently are a known way in.
URL = re.compile(r"(https?)://(\[[0-9a-f:.]+\]|[a-z0-9._-]+)(?::([0-9]{1,5}))?(?:[/?][!-~]*)?", re.IGNORECASE)
LABEL = re.compile(r"[a-z0-9_](?:[a-z0-9_-]{0,61}[a-z0-9_])?")


@dataclass(frozen=True)
class Target:
    host: str
    port: int
    ip: str | None  # the host, if it's an address and not a name
    named_only: bool  # plain http or an unusual port: only for networks that the setting names


def parse(url: str) -> Target:
    if len(url) > 2000:
        raise BadAddress("the URL is longer than 2000 characters")
    if "#" in url:
        raise BadAddress("the URL can't have a fragment (#)")
    if "@" in re.split(r"[/?]", url.partition("//")[2])[0]:
        raise BadAddress("the URL can't contain a user name or password")
    match = URL.fullmatch(url)
    if not match:
        raise BadAddress("this isn't a URL like https://example.com/webhooks in plain ASCII")
    scheme, host = match[1].lower(), match[2].lower()
    port = int(match[3] or (443 if scheme == "https" else 80))
    if not 0 < port < 65536:
        raise BadAddress("the port doesn't exist")
    named_only = scheme != "https" or port not in (443, 8443)
    try:
        ip = str(ipaddress.ip_address(host.strip("[]")))
    except ValueError:
        ip = None
    if ip is None:
        labels = host.split(".")
        # 2130706433, 0x7f.1, 127.1 and 0177.0.0.1 are all 127.0.0.1 for the C library. No real name ends in a number.
        if re.fullmatch(r"[0-9]+|0x[0-9a-f]*", labels[-1]):
            raise BadAddress("write an IPv4 address as four plain numbers, like 192.0.2.1")
        if len(host) > 253 or not all(LABEL.fullmatch(label) for label in labels):
            raise BadAddress("the host name isn't valid")
    return Target(host.strip("[]"), port, ip, named_only)
# ANCHOR_END: target


# ANCHOR: allowed
class Allowed:
    """Public addresses, and for development also the networks that are named here, like "127.0.0.1/32,::1/128"."""

    def __init__(self, networks: str = ""):
        self.networks = [ipaddress.ip_network(n.strip()) for n in networks.split(",") if n.strip()]

    def check(self, ip: str, named_only: bool = False) -> bool:
        try:
            address = ipaddress.ip_address(ip)
        except ValueError:
            return False
        if any(address in network for network in self.networks):
            return True
        if named_only:
            return False
        if address.version == 4:
            return not any(address in network for network in NOT_PUBLIC)
        return address in PUBLIC_6 and address.scope_id is None and not any(address in network for network in NOT_PUBLIC_6)

    def check_url(self, url: str) -> None:
        """What can be said without looking the name up, for when an endpoint is registered. Every call checks again, with the lookup."""
        self.target(url)

    def target(self, url: str) -> Target:
        target = parse(url)
        if target.named_only and not self.networks:
            raise BadAddress("the URL must start with https:// and use port 443 or 8443")
        if target.ip is not None and not self.check(target.ip, target.named_only):
            raise BadAddress("this address isn't allowed: it must be a public one")
        if target.ip is None and "." not in target.host and not self.networks:
            raise BadAddress("the host name isn't a public one")
        return target
# ANCHOR_END: allowed


# ANCHOR: lookup
WAIT = 1.0  # seconds that a call waits for a free thread


class Busy(Exception):
    """All threads are taken by other names. That's our problem, and says nothing about this one."""


class Lookup:
    """Looks names up. One for each room, because a name server can be slow on purpose, and each lookup holds a thread until it ends.

    shortcut: a lookup that we gave up on keeps its thread until the operating system gives up too. Enough of them make the others of
    the same room wait for some minutes. Use an asynchronous DNS library if that happens.
    """

    def __init__(self, threads: int = 16, timeout: float = 3):
        self.free = asyncio.Semaphore(threads)
        self.threads = ThreadPoolExecutor(threads, thread_name_prefix="lookup")
        self.timeout = timeout

    async def addresses(self, target: Target, allowed: Allowed) -> list[str]:
        """Every address of the target, and only if all of them are allowed. One bad one spoils the name: nobody has that by accident."""
        if target.ip is not None:
            found = [target.ip]
        else:
            loop = asyncio.get_running_loop()
            try:
                async with asyncio.timeout(WAIT):
                    await self.free.acquire()
            except TimeoutError:
                raise Busy from None
            work = self.threads.submit(socket.getaddrinfo, target.host, target.port, type=socket.SOCK_STREAM)
            # The thread is free again when the lookup ends, not when we give up on it.
            work.add_done_callback(lambda _: loop.is_closed() or loop.call_soon_threadsafe(self.free.release))
            try:
                async with asyncio.timeout(self.timeout):
                    infos = await asyncio.wrap_future(work)
            except TimeoutError:
                raise LookupFailed("looking up the name timed out") from None
            except (OSError, UnicodeError):
                raise LookupFailed(NO_ADDRESS) from None
            found = list(dict.fromkeys(info[4][0] for info in infos))
        if not found:
            raise LookupFailed(NO_ADDRESS)
        if not all(allowed.check(ip, target.named_only) for ip in found):
            log.warning("refused to call %s: it leads to %s", target.host, ", ".join(found))  # for us; the customer doesn't learn it
            raise BadAddress("address not allowed" if target.ip else NO_ADDRESS)
        return found

    def close(self) -> None:
        self.threads.shutdown(wait=False, cancel_futures=True)
# ANCHOR_END: lookup
