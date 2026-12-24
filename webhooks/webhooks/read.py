"""The command `read`: the broker's events into the table, and only then our progress at the broker."""

import asyncio
import logging
import random
import uuid
from datetime import datetime
from typing import Any

import psycopg
from psycopg import AsyncConnection
from psycopg_pool import AsyncConnectionPool

from webhooks import db, release
from webhooks.broker import Broker, BrokerError, Gone, Rejoin
from webhooks.config import Config

log = logging.getLogger("webhooks.read")

HEARTBEAT = 2.0  # seconds. The broker gives our partitions away after 10 without one
PAUSE = 0.5  # seconds, and up to twice that, before trying again
WARN = 60.0  # seconds between two warnings about waiting events


# ANCHOR: read
async def read(pool: AsyncConnectionPool, broker: Broker) -> None:
    """Reads until cancelled. Whenever the group changes, everything stops, and starts again with the partitions we have then."""
    while True:
        try:
            generation, partitions = await broker.join()
            progress = await broker.progress()  # after joining: from now on, nobody else can change it for our partitions
        except BrokerError as e:
            log.warning("can't join yet: %s", e)
            await pause()
            continue
        log.info("generation %d: reading partitions %s", generation, partitions)
        try:
            async with asyncio.TaskGroup() as tasks:  # when one of them fails, the others are cancelled
                tasks.create_task(stay(broker, generation))
                for p in partitions:
                    tasks.create_task(follow(pool, broker, generation, p, progress.get(p, 0)))
        except* Rejoin:
            log.info("the group has changed, joining again")


async def stay(broker: Broker, generation: int) -> None:
    """Tells the broker that we're alive. A task of its own, so that a partition that waits for the database can't keep it from it."""
    while True:
        await asyncio.sleep(HEARTBEAT)
        try:
            await broker.heartbeat(generation)
        except Rejoin:
            raise
        except BrokerError as e:
            log.warning("no heartbeat: %s", e)


async def pause() -> None:
    await asyncio.sleep(PAUSE * (1 + random.random()))  # not all readers back at the same moment
# ANCHOR_END: read


# ANCHOR: follow
async def follow(pool: AsyncConnectionPool, broker: Broker, generation: int, partition: int, offset: int) -> None:
    """Reads one partition from an offset on. What fails is tried again from the same offset: the table drops what it has already."""
    while True:
        try:
            values, next_offset = await broker.fetch(partition, offset)
            if next_offset == offset:
                continue  # no news
            await save(pool, [v for v in values if valid(v)])
            # Only now. If we die before this line, the batch comes again. The other way round, it would be lost.
            await broker.commit(generation, partition, next_offset)
            offset = next_offset
        except Rejoin:
            raise
        except Gone as e:
            log.error("EVENTS LOST: partition %d has nothing at offset %d any more, going on from %d. Accounts with missing events will "
                      "wait. `api events resend` brings them back", partition, offset, e.oldest)
            offset = e.oldest
        except (BrokerError, psycopg.Error) as e:
            log.warning("partition %d, offset %d, trying again: %s", partition, offset, e)
            await pause()
# ANCHOR_END: follow


# ANCHOR: save
async def save(pool: AsyncConnectionPool, events: list[dict]) -> None:
    """Saves a batch in one transaction. If the database can't store one of its values, everything else is saved without it."""
    try:
        async with pool.connection() as conn:  # commits at the end
            await release.store(conn, events)
    except psycopg.DataError as e:
        if len(events) == 1:
            log.error("skipped an event that can't be stored: %s: %.500r", e, events[0])
            return
        half = len(events) // 2  # look for it in both halves, in order
        await save(pool, events[:half])
        await save(pool, events[half:])


def valid(event: Any) -> bool:
    """Whether it has what we need. One that hasn't would fail again and again, and hold up its partition forever."""
    try:
        entry, previous, account = event["entry"], event["previous"], event["account"]
        ok = type(entry) is int and type(previous) is int and 0 <= previous < entry and str(uuid.UUID(account)) == account
        ok = ok and datetime.fromisoformat(event["time"]).tzinfo is not None
    except (KeyError, TypeError, ValueError, AttributeError):
        ok = False
    if not ok:
        log.error("skipped a malformed event: %.500r", event)
    return ok
# ANCHOR_END: save


# ANCHOR: waiting
async def waiting(conn: AsyncConnection) -> tuple[int, datetime | None]:
    """How many events wait for a missing one, and since when the oldest does."""
    rows = await conn.execute("select count(*), min(arrived_at) from events where released_at is null")
    return await rows.fetchone()


async def missing_since(conn: AsyncConnection) -> str | None:
    """From when the ledger must send its events again, so that nothing can wait any more. None: nothing waits.

    What's missing came after the last event that did arrive. A minute more, because the ledger's times and ids needn't agree exactly.
    If that event was cleaned up, we don't know when it was. Sending everything again is slow and harmless.
    """
    rows = await conn.execute(
        """select to_char(min(coalesce((e.body ->> 'time')::timestamptz - interval '1 minute', '2000-01-01Z')) at time zone 'UTC',
                          'YYYY-MM-DD"T"HH24:MI:SS"Z"')
           from (select distinct account from events where released_at is null) w
           left join released r using (account) left join events e on e.entry = r.last_entry"""
    )
    return (await rows.fetchone())[0]


async def warn(pool: AsyncConnectionPool) -> None:
    """Says so once a minute while events wait. Only `api events resend` can help them."""
    while True:
        try:
            async with pool.connection() as conn:
                count, since = await waiting(conn)
                again = await missing_since(conn)
            if count and again:
                log.warning("%d events wait because an earlier one of their account is missing, the oldest since %s. "
                            "Run `api events resend --since %s`", count, since.isoformat(), again)
        except psycopg.Error as e:
            log.warning("can't count the waiting events: %s", e)
        await asyncio.sleep(WARN)
# ANCHOR_END: waiting


# ANCHOR: main_read
def main_read(cfg: Config, args: list[str]) -> None:
    cfg.require("database_url", "broker_url")

    async def main():
        # shortcut: five transactions at once, whatever the number of partitions; more when the broker has many and they wait here
        pool = await db.connect(cfg.database_url, max_size=5)
        try:
            async with Broker(cfg.broker_url, cfg.broker_password) as broker:
                log.info("reading as %s", broker.member)
                async with asyncio.TaskGroup() as tasks:
                    tasks.create_task(read(pool, broker))
                    tasks.create_task(warn(pool))
        finally:
            await pool.close()

    db.run(main())
# ANCHOR_END: main_read
