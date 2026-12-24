"""Version B, on purpose wrong: when a call fails, nothing waits for it. And the same story with lanes."""

import json

from tests.test_lanes import BAD, OK, LanesCase, account
from webhooks import lanes


# ANCHOR: no_order
# ANCHOR: version_b
async def claim_any(pool) -> list[tuple[int, int, str]]:
    """Version B: every pending delivery that was never tried, or failed more than five seconds ago, whatever its lane. Oldest first."""
    async with pool.connection() as conn:
        rows = await conn.execute(
            """select d.id, d.entry, e.body::text from deliveries d join events e using (entry)
               where d.state = 'pending' and not exists (
                   select 1 from attempts a where a.delivery_id = d.id and a.at > now() - interval '5 seconds')
               order by d.id"""
        )
        return await rows.fetchall()

# ANCHOR_END: version_b

# ANCHOR: believer
class Believer:
    """A simple receiver, like many: the last message it accepted is the truth. Its first call finds it busy."""

    def __init__(self):
        self.busy, self.balance, self.heard = True, 0, []

    def hear(self, body: str) -> bool:
        if self.busy:
            self.busy = False
            return False  # it answers 503
        self.balance = json.loads(body)["balance_after"]
        self.heard.append(self.balance)
        return True

# ANCHOR_END: believer

# ANCHOR: no_order_tests
class NoOrderTest(LanesCase):
    async def asyncSetUp(self):
        await super().asyncSetUp()
        # The account has 40, then 25 are spent.
        await self.news(await self.endpoint(), account(1), 2)
        await self.sql("update events set body = jsonb_build_object('entry', entry, 'balance_after', case entry when 1 then 40 else 15 end)")
        self.receiver = Believer()

    async def test_without_lanes_the_receiver_is_wrong(self):
        for _ in range(2):
            for id, _, body in await claim_any(self.pool):
                accepted = self.receiver.hear(body)
                await self.sql("insert into attempts (delivery_id, milliseconds) values (%s, 1)", id)
                if accepted:
                    await self.sql("update deliveries set state = 'delivered' where id = %s", id)
            await self.later(6)
        self.assertEqual(self.receiver.heard, [15, 40])
        self.assertEqual(self.receiver.balance, 40, "wrong: the account has 15, and no other message will ever correct it")

    async def test_with_lanes_it_is_right(self):
        for _ in range(3):
            for c in await self.claim():
                await lanes.report(self.pool, c, OK if self.receiver.hear(c.body) else BAD)
            await self.later(11)
        self.assertEqual(self.receiver.heard, [40, 15])
        self.assertEqual(self.receiver.balance, 15)
# ANCHOR_END: no_order_tests
# ANCHOR_END: no_order
