"""One call to a server that we don't know, and that may want to harm us."""

import asyncio
import email.utils
import logging
import socket
import ssl
import time
from collections.abc import Mapping
from datetime import UTC

import aiohttp
from aiohttp.abc import AbstractResolver, ResolveResult

from webhooks.address import Allowed, BadAddress, Busy, Lookup, LookupFailed
from webhooks.model import Result

log = logging.getLogger("webhooks.call")

LONGEST_PAUSE = 3 * 3600  # what a server may ask for with Retry-After


# ANCHOR: checked
class Checked(AbstractResolver):
    """Gives aiohttp the addresses that we checked. If it looked the name up again, it could get other ones."""

    def __init__(self, addresses: list[str]):
        self.addresses = addresses

    async def resolve(self, host: str, port: int = 0, family: int = socket.AF_UNSPEC) -> list[ResolveResult]:
        return [
            ResolveResult(
                hostname=host, host=ip, port=port, proto=0, flags=0, family=socket.AF_INET6 if ":" in ip else socket.AF_INET
            )
            for ip in self.addresses
        ]

    async def close(self) -> None:
        pass

    def open(self, info: tuple) -> socket.socket:
        """The last door. aiohttp asks no resolver when the URL contains an address, but every connection needs a socket."""
        family, kind, proto, _, address = info
        if address[0] not in self.addresses:
            raise BadAddress("address not allowed")
        return socket.socket(family, kind, proto)
# ANCHOR_END: checked


# ANCHOR: call
async def call(
    url: str,
    headers: Mapping[str, str],
    body: bytes,
    allowed: Allowed,
    lookup: Lookup,
    total: float = 15,
    connect: float = 3,
    tls: ssl.SSLContext | None = None,  # only for tests: whose certificates to trust
) -> Result:
    """Makes one call. Whatever happens is in the result. Only a cancellation is raised, and Busy, if we couldn't even begin."""
    start = time.monotonic()
    status = retry_after = None
    try:
        status, retry_after = await _post(url, headers, body, allowed, lookup, total, connect, tls)
        error = None if 200 <= status < 300 else f"answered {status}"
        if 300 <= status < 400:
            error += ", and we don't follow redirects"
    except Busy:
        raise
    except Exception as exc:
        error = _in_our_words(exc)
    return Result(error is None, status, error, round((time.monotonic() - start) * 1000), retry_after)


async def _post(url, headers, body, allowed, lookup, total, connect, tls) -> tuple[int, float | None]:
    loop = asyncio.get_running_loop()
    deadline = loop.time() + total
    async with asyncio.timeout_at(deadline):
        target = allowed.target(url)
        checked = Checked(await lookup.addresses(target, allowed))
    # shortcut: a new connection for each call. Keep some open when TLS handshakes cost too much.
    # A session of its own for each call also means that no cookie survives. trust_env=False: no proxy from the environment.
    async with aiohttp.ClientSession(
        connector=aiohttp.TCPConnector(resolver=checked, socket_factory=checked.open, use_dns_cache=False, force_close=True),
        timeout=aiohttp.ClientTimeout(total=None, connect=connect),
        headers={"User-Agent": "webhooks", "Content-Type": "application/json", "Accept-Encoding": "identity"},
        auto_decompress=False,
        trust_env=False,
    ) as session:
        async with asyncio.timeout_at(deadline):
            # The certificate is still checked for the name in the URL, although we chose the address.
            answer = await session.post(url, data=body, headers=headers, allow_redirects=False, ssl=tls or True)
        await _hear_out(answer, min(deadline, loop.time() + 1))
        return answer.status, _retry_after(answer.headers.get("Retry-After", ""))
# ANCHOR_END: call


# ANCHOR: hear_out
async def _hear_out(answer: aiohttp.ClientResponse, until: float) -> None:
    """Lets the server finish a short answer, because some log an error when we hang up on them. Nothing of it is kept.

    The status has decided already. So a gigabyte, or a byte per second, ends here without changing anything.
    """
    left = 64 * 1024
    try:
        async with asyncio.timeout_at(until):
            while left > 0 and (part := await answer.content.readany()):
                left -= len(part)
    except (TimeoutError, aiohttp.ClientError, OSError):
        pass
    answer.close()
# ANCHOR_END: hear_out


# ANCHOR: words
def _in_our_words(exc: Exception) -> str:
    """Never the exception's own text: it can contain addresses, or what the server answered."""
    match exc:
        case BadAddress() | LookupFailed():
            return str(exc)
        case aiohttp.ClientConnectorCertificateError():
            return "its certificate isn't valid"
        case aiohttp.ClientSSLError():
            return "no secure connection was possible"
        case TimeoutError():
            return "timed out"
        case aiohttp.ClientConnectorError(os_error=ConnectionRefusedError()):
            return "refused the connection"
        case aiohttp.ClientConnectorError():
            return "couldn't connect"
        case aiohttp.ClientConnectionError() | ConnectionError():
            return "closed the connection without an answer"
        case aiohttp.ClientResponseError():
            return "its answer wasn't HTTP"
    log.error("a call failed in a way we didn't expect", exc_info=exc)
    return "the call failed"


def _retry_after(value: str) -> float | None:
    """Seconds or a date. Anything else counts as nothing."""
    if value.isascii() and value.isdigit():
        seconds = float(value[:10])  # more digits don't matter, it's cut below
    else:
        try:
            date = email.utils.parsedate_to_datetime(value)
            seconds = (date if date.tzinfo else date.replace(tzinfo=UTC)).timestamp() - time.time()
        except (ValueError, TypeError, OverflowError, IndexError):
            return None
    return min(max(seconds, 0.0), LONGEST_PAUSE)
# ANCHOR_END: words
