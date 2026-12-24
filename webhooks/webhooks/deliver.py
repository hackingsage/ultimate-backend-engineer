"""Making the calls: a fixed number of places, two rooms, and leases that are never outlived on purpose.

Any number of deliverers can run at once. All they share is the database, and none of them holds a connection to it during a call.
"""

import asyncio
import json
import logging
import random
import signal
import time
import uuid
from collections import Counter
from collections.abc import Awaitable, Callable, Mapping
from datetime import UTC, datetime

import psycopg
from psycopg_pool import AsyncConnectionPool

from webhooks import db, lanes
from webhooks.address import Busy
from webhooks.config import Config
from webhooks.model import Claim, Ping, Result

log = logging.getLogger("webhooks.deliver")

PLACES = {"quick": 75, "slow": 25}
POLL = 0.25  # seconds between two looks for something due, when there was nothing
CALL = 15  # seconds that a call may take in all
MARGIN = 5  # and what we allow for reporting it

# This machine's own time, also while it sleeps. On Linux, monotonic() stands still then, and a lease would look younger than it is.
clock = (lambda: time.clock_gettime(time.CLOCK_BOOTTIME)) if hasattr(time, "CLOCK_BOOTTIME") else time.monotonic

Call = Callable[[str, dict[str, str], bytes], Awaitable[Result]]  # url, headers, body
Sign = Callable[[str, list[int], str, bytes], dict[str, str]]  # endpoint, versions of its secret, id of the message, body


# ANCHOR: message
def news(claim: Claim) -> tuple[str, bytes]:
    """The id and the body, the same ones for every attempt and replay of an event."""
    # The event is JSON already, and goes in as it is: reading and writing it again could change how a number is written.
    return f"evt_{claim.entry}", f'{{"type": "account.entry", "timestamp": {json.dumps(claim.time)}, "data": {claim.body}}}'.encode()


def ping_message() -> tuple[str, bytes]:
    """A new id each time, or a receiver that remembers ids would accept a second ping without looking at it."""
    now = datetime.now(UTC).isoformat(timespec="seconds")
    return f"ping_{uuid.uuid4().hex}", json.dumps({"type": "webhook.ping", "timestamp": now, "data": {}}).encode()
# ANCHOR_END: message


class Deliverer:
    def __init__(self, pool: AsyncConnectionPool, calls: Mapping[str, Call], sign: Sign, places: Mapping[str, int] = PLACES):
        self.pool, self.calls, self.sign, self.places = pool, calls, sign, places  # calls: one for each room
        self.running: dict[str, set[asyncio.Task]] = {room: set() for room in places}
        self.busy: Counter[str] = Counter()  # calls on their way, by endpoint
        self.freed = {room: asyncio.Event() for room in places}  # a place became free

    # ANCHOR: run
    async def run(self, grace: float = CALL + MARGIN) -> None:
        """Works until cancelled. Then it takes nothing new, and gives the calls on their way some seconds to end."""
        try:
            async with asyncio.TaskGroup() as tasks:
                for room in self.places:
                    tasks.create_task(self.work(room))
                tasks.create_task(self.clean())
        finally:
            # The rooms have ended. One that had just taken lanes hasn't called for them, and they're free again when their leases end.
            calls = set().union(*self.running.values())
            if calls:
                _, late = await asyncio.wait(calls, timeout=grace)
                for call in late:
                    call.cancel()  # its lease ends by itself, and somebody makes the call again
                # Cancelling only asks. Wait for the end, so that nobody closes the database under a query of ours.
                await asyncio.gather(*late, return_exceptions=True)
    # ANCHOR_END: run

    # ANCHOR: work
    async def work(self, room: str) -> None:
        """Fills the places of one room, again and again."""
        while True:
            self.freed[room].clear()
            started = 0
            try:
                started = await self.fill(room)
            except psycopg.Error as e:
                log.error("can't look for work: %s", e)
                await asyncio.sleep(0.5 + random.random())  # not all deliverers back at the same moment
            if not started:
                try:
                    async with asyncio.timeout(POLL):
                        await self.freed[room].wait()
                except TimeoutError:
                    pass

    async def fill(self, room: str) -> int:
        """Starts as many calls as there are free places and due lanes. Pings first: whole endpoints wait for them."""
        started = 0
        for take in (lanes.due_pings, lambda pool, room, free: lanes.claim(pool, room, free, self.busy)):
            free = self.places[room] - len(self.running[room])
            if free <= 0:
                break
            asked = clock()  # before the lease begins, so we think that it ends a little too early, never too late
            for item in await take(self.pool, room, free):
                task = asyncio.create_task(self.make(room, item, asked))
                self.running[room].add(task)
                self.busy[item.endpoint_id] += 1
                task.add_done_callback(lambda task, endpoint=item.endpoint_id: self.done(room, task, endpoint))
                started += 1
        return started

    def done(self, room: str, task: asyncio.Task, endpoint: str) -> None:
        self.running[room].discard(task)
        self.busy[endpoint] -= 1
        if not self.busy[endpoint]:
            del self.busy[endpoint]
        self.freed[room].set()
        if not task.cancelled() and task.exception():
            # A bug of ours. It doesn't count against the endpoint: the lease ends, and the call is made again.
            log.error("a call for %s ended in an error", endpoint, exc_info=task.exception())
    # ANCHOR_END: work

    # ANCHOR: make
    async def make(self, room: str, item: Claim | Ping, asked: float) -> None:
        """One call, and its report."""
        id, body = news(item) if isinstance(item, Claim) else ping_message()
        headers = self.sign(item.endpoint_id, item.versions, id, body)
        if isinstance(item, Claim) and item.replay:
            headers = {**headers, "webhook-replay": "true"}
        ends = asked + (item.left if isinstance(item, Claim) else lanes.LEASE)
        # This machine may have slept, or been busy, since the lease began. Then somebody else may be sending this already, or even the
        # one after it. If we freeze right after this line, a late repeat goes out: receivers must cope with those.
        if clock() > ends - CALL - MARGIN:
            log.warning("too late to call for %s: the lease is nearly over", item.endpoint_id)
            return
        try:
            result = await self.calls[room](item.url, headers, body)
        except Busy:
            # Nothing was sent, and it isn't their fault. When the lease ends, somebody tries again.
            log.warning("no free thread to look up the name for %s", item.endpoint_id)
            return
        while True:
            try:
                if isinstance(item, Ping):
                    await lanes.report_ping(self.pool, item, result)
                elif not await lanes.report(self.pool, item, result):
                    log.warning("the call for %s was reported too late, or its endpoint is gone", item.endpoint_id)
                return
            except psycopg.Error as e:
                # Until the lease ends, nobody else makes this call, so it's worth trying to save the result.
                if clock() > ends:
                    log.error("not reported, so the call will be made again: %s", e)
                    return
            await asyncio.sleep(0.5 + random.random())
    # ANCHOR_END: make

    async def clean(self) -> None:
        while True:
            try:
                if deleted := await lanes.cleanup(self.pool):
                    log.info("cleaned up %d old deliveries and events", deleted)
            except psycopg.Error as e:
                log.error("can't clean up: %s", e)
            await asyncio.sleep(3600 * random.uniform(0.5, 1))

    async def metrics(self) -> dict[str, float]:
        return {**{f"in_flight_{room}": len(tasks) for room, tasks in self.running.items()}, **await lanes.numbers(self.pool)}


# ANCHOR: main_deliver
def main_deliver(cfg: Config, args: list[str]) -> None:
    cfg.require("database_url", "secret_key")
    from webhooks import address, call, sign

    allowed = address.Allowed(cfg.allow_networks)
    if cfg.allow_networks:
        log.warning("ALLOW_NETWORKS is set: customers can make us call %s. Only for development", cfg.allow_networks)
    master = cfg.secret_key.encode()

    def signed(endpoint_id: str, versions: list[int], id: str, body: bytes) -> dict[str, str]:
        return sign.headers(id, int(time.time()), body, [sign.secret(master, endpoint_id, v) for v in versions])

    def caller(lookup) -> Call:
        return lambda url, headers, body: call.call(url, headers, body, allowed, lookup, total=CALL)

    async def main():
        try:
            asyncio.get_running_loop().add_signal_handler(signal.SIGTERM, asyncio.current_task().cancel)  # end as with Ctrl+C
        except NotImplementedError:
            pass  # Windows has nothing like it
        # Threads of its own for each room: a name server that is slow on purpose holds up only the slow ones.
        lookups = {room: address.Lookup(threads=2 * places) for room, places in PLACES.items()}
        pool = await db.connect(cfg.database_url)
        try:
            deliverer = Deliverer(pool, {room: caller(lookup) for room, lookup in lookups.items()}, signed)
            async with asyncio.TaskGroup() as tasks:
                tasks.create_task(deliverer.run())
                tasks.create_task(log_metrics(deliverer))
        finally:
            await pool.close()
            for lookup in lookups.values():
                lookup.close()

    try:
        db.run(main())
    except asyncio.CancelledError:
        log.info("stopped")
# ANCHOR_END: main_deliver


async def log_metrics(deliverer: Deliverer) -> None:
    while True:
        try:
            log.info(" ".join(f"{name}={value:g}" for name, value in (await deliverer.metrics()).items()))
        except psycopg.Error as e:
            log.error("can't count: %s", e)
        await asyncio.sleep(60)
