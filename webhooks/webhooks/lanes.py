"""Lanes: one account at one endpoint. Every change of what is sent when happens here."""

from collections.abc import Sequence

from psycopg import AsyncConnection


# ANCHOR: add
async def add(conn: AsyncConnection, endpoint_id: str, account: str, entries: Sequence[int], replay: bool = False) -> None:
    """Puts events at the end of a lane, in this order. In the caller's transaction.

    The lane's row is locked first, and stays locked until the commit. So a deliverer that reports the lane's last delivery at the same
    moment comes either before us or after us, and next_at is right both times. Take several lanes in the order of (account, endpoint).
    """
    if not entries:
        return
    await conn.execute(
        """insert into lanes (endpoint_id, account, next_at) values (%s, %s, now())
           on conflict (endpoint_id, account) do update set next_at = coalesce(lanes.next_at, now())""",
        (endpoint_id, account),
    )
    async with conn.cursor() as cur:
        await cur.executemany(
            "insert into deliveries (endpoint_id, account, entry, replay) values (%s, %s, %s, %s)",
            [(endpoint_id, account, entry, replay) for entry in entries],
        )


# ANCHOR_END: add
