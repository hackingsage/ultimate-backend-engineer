"""The database: a pool of connections, and migrations that run once, under a lock."""

import asyncio
import importlib.resources
import sys

import psycopg
from psycopg_pool import AsyncConnectionPool

MIGRATE_LOCK = 7_301_001  # any number that no other program uses on this database


# ANCHOR: run
def run(main):
    """asyncio.run, with the event loop that psycopg needs on Windows.

    Python's default loop on Windows (Proactor) can't do what psycopg's asynchronous mode needs. The selector loop can. In return, it
    can't start other programs asynchronously: use subprocess for that.
    """
    if sys.platform == "win32":
        return asyncio.run(main, loop_factory=asyncio.SelectorEventLoop)
    return asyncio.run(main)
# ANCHOR_END: run


# ANCHOR: connect
async def connect(url: str, max_size: int = 10) -> AsyncConnectionPool:
    pool = AsyncConnectionPool(url, min_size=1, max_size=max_size, open=False)
    await pool.open(wait=True, timeout=10)
    return pool
# ANCHOR_END: connect


# ANCHOR: migrate
async def migrate(pool: AsyncConnectionPool) -> list[str]:
    """Applies the migrations that haven't run yet, in the order of their names. Returns their names."""
    files = sorted(
        (f for f in importlib.resources.files("webhooks.migrations").iterdir() if f.name.endswith(".sql")), key=lambda f: f.name
    )
    applied = []
    async with pool.connection() as conn, conn.transaction():
        # Two copies starting at once mustn't both migrate: the second waits here, and then finds nothing left to do.
        await conn.execute("select pg_advisory_xact_lock(%s)", (MIGRATE_LOCK,))
        await conn.execute("create table if not exists schema_migrations (name text primary key, applied_at timestamptz not null default now())")
        done = {row[0] for row in await (await conn.execute("select name from schema_migrations")).fetchall()}
        for f in files:
            if f.name not in done:
                await conn.execute(f.read_text(encoding="utf-8"))
                await conn.execute("insert into schema_migrations (name) values (%s)", (f.name,))
                applied.append(f.name)
    return applied
# ANCHOR_END: migrate
