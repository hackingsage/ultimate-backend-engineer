import json

from tests.helpers import SelectorLoopTestCase, migrated_pool
from webhooks import lanes

ACCOUNT = "01900000-0000-7000-8000-000000000001"


class AddTest(SelectorLoopTestCase):
    async def test_in_order_and_due(self):
        pool = await migrated_pool(self)
        async with pool.connection() as conn:
            (endpoint,) = await (await conn.execute("insert into endpoints (url) values ('https://a.example/') returning id::text")).fetchone()
            for entry in (5, 7, 9):
                await conn.execute("insert into events (entry, account, previous, body) values (%s, %s, 0, %s)", (entry, ACCOUNT, json.dumps({})))
            await lanes.add(conn, endpoint, ACCOUNT, [5, 7])
            await conn.commit()  # now() is the start of the transaction: in the same one, a wrong time would look right
            (due,) = await (await conn.execute("select next_at from lanes")).fetchone()
            await conn.commit()
            await lanes.add(conn, endpoint, ACCOUNT, [9])
            got = await (await conn.execute("select entry, state from deliveries order by id")).fetchall()
            self.assertEqual(got, [(5, "pending"), (7, "pending"), (9, "pending")])
            self.assertEqual((await (await conn.execute("select next_at from lanes")).fetchone())[0], due, "a lane that waits goes on waiting")
