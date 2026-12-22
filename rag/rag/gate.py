"""How many questions are answered at once, how many may wait, and refusing the rest at once."""

import asyncio
import contextlib
from collections.abc import AsyncIterator


class Busy(Exception):
    """Every running and waiting place is taken."""


# ANCHOR: gate
class Gate:
    def __init__(self, running: int = 2, waiting: int = 8):
        self.places = running + waiting
        self._free = asyncio.Semaphore(running)  # first come, first served
        self.running = 0
        self.waiting = 0
        self.refused = 0

    @contextlib.asynccontextmanager
    async def place(self) -> AsyncIterator[None]:
        # Checked before any await: a refusal never waits. Past this length, waiting longer only makes everybody later.
        if self.running + self.waiting >= self.places:
            self.refused += 1
            raise Busy
        self.waiting += 1
        try:
            # A client that hangs up cancels us here: the semaphore then gives the place to the next one.
            await self._free.acquire()
        finally:
            self.waiting -= 1
        self.running += 1
        try:
            yield
        finally:
            self.running -= 1
            self._free.release()


# ANCHOR_END: gate
