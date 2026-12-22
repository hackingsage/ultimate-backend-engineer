import asyncio

from rag import db
from tests.helpers import SelectorLoopTestCase, test_url


class TestMigrations(SelectorLoopTestCase):
    async def test_twice_at_once(self):
        url = test_url(self)
        pools = [await db.connect(url) for _ in range(2)]
        try:
            results = await asyncio.gather(*(db.migrate(p) for p in pools))
            self.assertEqual(sorted(len(r) for r in results), [0, 1], "exactly one of them applied 0001")
            async with pools[0].connection() as conn:
                for table in ("documents", "passages"):
                    await conn.execute(f"select count(*) from {table}")
        finally:
            for p in pools:
                await p.close()
