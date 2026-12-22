"""The broker's groups (project 5): join one, read the partitions we're given, and save how far we got."""

import os
import secrets
from typing import Any

import aiohttp

TOPIC = "ledger.entries"
GROUP = "webhooks"


class BrokerError(Exception):
    """The broker said no, or couldn't be reached (status 0)."""

    def __init__(self, status: int, code: str, detail: str):
        super().__init__(f"broker: {status} {code}: {detail}")
        self.status, self.code = status, code


class Rejoin(BrokerError):
    """The group has changed. Our partitions may belong to somebody else now: join again."""


class Gone(BrokerError):
    """Nothing is kept at that offset. Go on from oldest."""

    oldest = 0


class Broker:
    """One member of the group. Use it as `async with Broker(...) as broker:`."""

    def __init__(self, url: str, password: str):
        self.url, self.headers = url.rstrip("/"), {"Authorization": f"Bearer {password}"}
        # A new name for each process: with the name of one that died, we'd inherit its partitions while it may still be at work.
        self.member = f"{os.getpid()}-{secrets.token_hex(8)}"
        self.session: aiohttp.ClientSession | None = None

    async def __aenter__(self) -> "Broker":
        # No limit on connections: every partition has one that waits for news, and a heartbeat mustn't queue behind them.
        self.session = aiohttp.ClientSession(headers=self.headers, connector=aiohttp.TCPConnector(limit=0))
        return self

    async def __aexit__(self, *_) -> None:
        try:
            await self.leave()
        except BrokerError:
            pass  # it will miss us in ten seconds
        finally:
            await self.session.close()

    # ANCHOR: group
    async def join(self) -> tuple[int, list[int]]:
        """Returns the group's generation, and our partitions."""
        a = await self._call("POST", f"/groups/{GROUP}/join", {"member": self.member, "topics": [TOPIC]})
        return a["generation"], a["partitions"].get(TOPIC, [])  # none, if there are more members than partitions

    async def progress(self) -> dict[int, int]:
        """The next offset to read of each partition. One that nobody has read yet is missing."""
        p = await self._call("GET", f"/groups/{GROUP}/progress")
        return {int(partition): offset for partition, offset in p["progress"].get(TOPIC, {}).items()}

    async def heartbeat(self, generation: int) -> None:
        await self._call("POST", f"/groups/{GROUP}/heartbeat", {"member": self.member, "generation": generation}, timeout=3)

    async def commit(self, generation: int, partition: int, offset: int) -> None:
        body = {"member": self.member, "generation": generation, "progress": {TOPIC: {str(partition): offset}}}
        await self._call("POST", f"/groups/{GROUP}/commit", body)

    async def leave(self) -> None:
        """Our partitions go to the others now, and not only when they've missed us for ten seconds."""
        await self._call("POST", f"/groups/{GROUP}/leave", {"member": self.member}, timeout=3)
    # ANCHOR_END: group

    async def fetch(self, partition: int, offset: int, wait_ms: int = 5000) -> tuple[list[Any], int]:
        """Returns the events from an offset on, and the next offset. Without any, it waits for up to wait_ms."""
        path = f"/topics/{TOPIC}/partitions/{partition}/events?offset={offset}&wait_ms={wait_ms}"
        f = await self._call("GET", path, timeout=wait_ms / 1000 + 10)
        return [e["value"] for e in f["events"]], f["next"]

    # ANCHOR: call
    async def _call(self, method: str, path: str, body: dict | None = None, timeout: float = 10) -> dict:
        try:
            async with self.session.request(
                method, self.url + path, json=body, timeout=aiohttp.ClientTimeout(total=timeout), allow_redirects=False
            ) as resp:
                answer = await resp.json(content_type=None)
                if resp.status == 200:
                    return answer
                code, detail = answer.get("code", ""), answer.get("detail", "")
        except (aiohttp.ClientError, TimeoutError, ValueError, AttributeError) as e:  # the last two: it wasn't the broker who answered
            raise BrokerError(0, "unreachable", repr(e)) from e
        if resp.status == 409:
            raise Rejoin(resp.status, code, detail)
        if resp.status == 410 or code == "beyond_end":
            # Beyond the end: the broker came back with an older disk. Reading it all again is safe, because repeats are dropped.
            gone = Gone(resp.status, code, detail)
            gone.oldest = answer.get("oldest", 0)
            raise gone
        raise BrokerError(resp.status, code, detail)
    # ANCHOR_END: call
