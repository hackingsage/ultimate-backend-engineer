"""What every database test needs: a schema of its own, which disappears afterwards."""

import os
import secrets
import unittest

import psycopg

from webhooks import db


def test_url(case: unittest.TestCase) -> str:
    """Creates an empty schema and returns a URL that uses it. Fails, never skips, without TEST_DATABASE_URL."""
    base = os.environ.get("TEST_DATABASE_URL")
    if not base:
        case.fail("TEST_DATABASE_URL is not set; see the README's quick start")
    schema = "test_" + secrets.token_hex(8)
    with psycopg.connect(base, autocommit=True) as conn:
        conn.execute(f"create schema {schema}")

    def drop():
        with psycopg.connect(base, autocommit=True) as conn:
            conn.execute(f"drop schema {schema} cascade")

    case.addCleanup(drop)
    sep = "&" if "?" in base else "?"
    return f"{base}{sep}options=-csearch_path%3D{schema}"


async def migrated_pool(case: unittest.IsolatedAsyncioTestCase, max_size: int = 10):
    pool = await db.connect(test_url(case), max_size=max_size)
    case.addAsyncCleanup(pool.close)
    await db.migrate(pool)
    return pool


class SelectorLoopTestCase(unittest.IsolatedAsyncioTestCase):
    """IsolatedAsyncioTestCase with the event loop psycopg needs on Windows."""

    loop_factory = None

    def _setupAsyncioRunner(self):
        import asyncio
        import sys

        if sys.platform == "win32":
            self.loop_factory = asyncio.SelectorEventLoop
        super()._setupAsyncioRunner()
