"""Asking the ledger whose account it is. We know no customers ourselves, and remember nothing about them."""

import asyncio
import itertools
import uuid
from collections.abc import Sequence

import aiohttp

CHECKS = 20  # at once, for all customers together. More would only wait in the ledger instead of here
CHECKS_EACH = 5  # at once for one request, so that nobody with 100 accounts takes all places


class Unauthorized(Exception):
    """The ledger doesn't know this token, or not any more."""


class LedgerAway(Exception):
    """The ledger didn't say yes or no."""


class Ledger:
    """Use it as `async with Ledger(url) as ledger`."""

    def __init__(self, url: str, timeout: float = 3.0):
        self.url, self.timeout = url.rstrip("/"), timeout
        self.places = asyncio.Semaphore(CHECKS)

    async def __aenter__(self) -> "Ledger":
        # One session serves all customers, so it must not keep cookies: the next customer would send them too.
        self.http = aiohttp.ClientSession(cookie_jar=aiohttp.DummyCookieJar())
        return self

    async def __aexit__(self, *_) -> None:
        await self.http.close()

    # ANCHOR: owns
    async def owns(self, token: str, account: str) -> bool:
        return await self.get(token, account) is not None

    async def latest(self, token: str, account: str) -> int:
        """The account's newest entry, 0 if it has none."""
        page = await self.get(token, account, "/entries?limit=1")
        if page is None:
            raise LedgerAway("the account was there a moment ago")
        try:
            return page["entries"][0]["id"] if page["entries"] else 0
        except (KeyError, TypeError, IndexError):
            raise LedgerAway("not an answer we understand") from None

    async def get(self, token: str, account: str, more: str = "") -> dict | None:
        """What the ledger says about an account. None: it doesn't exist, or isn't theirs."""
        account = str(uuid.UUID(account))  # raises ValueError: nothing but an id may go into the path
        try:
            # Waiting for a place counts too. If the ledger is slow, we say so soon instead of letting the line grow.
            async with asyncio.timeout(self.timeout), self.places:
                async with self.http.get(
                    f"{self.url}/v1/accounts/{account}{more}",
                    headers={"Authorization": f"Bearer {token}"},
                    allow_redirects=False,  # the token is for the ledger, not for wherever it points
                ) as resp:
                    status = resp.status
                    if status == 200:
                        return await resp.json()
        except (aiohttp.ClientError, OSError, ValueError):  # TimeoutError is an OSError
            raise LedgerAway("no answer") from None
        if status in (401, 403):
            raise Unauthorized
        if status != 404:  # 429, 5xx, and anything we don't expect
            raise LedgerAway(f"status {status}")
        return None
    # ANCHOR_END: owns

    # ANCHOR: owns_all
    async def owns_all(self, token: str, accounts: Sequence[str]) -> bool:
        return all((await self.each(self.owns, token, accounts)).values())

    async def each(self, ask, token: str, accounts: Sequence[str]) -> dict:
        """Asks about some accounts at a time. Stops after the first ones with a no."""
        out = {}
        for some in itertools.batched(accounts, CHECKS_EACH):
            # return_exceptions: gather then waits for all of them, and none goes on asking after we have answered.
            answers = await asyncio.gather(*(ask(token, a) for a in some), return_exceptions=True)
            for answer in answers:
                if isinstance(answer, BaseException):
                    raise answer
            out |= zip(some, answers)
            if False in answers:
                break
        return out
    # ANCHOR_END: owns_all
