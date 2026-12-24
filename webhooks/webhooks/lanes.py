"""Lanes: one account at one endpoint. Every change of what is sent when happens here.

Whoever waits for several locks takes them in this order: the endpoint, its lanes by account, their deliveries, the events. Deleting an
endpoint does the same, because its row goes first. So nobody waits in a circle. claim and the cleanup of finished deliveries start in the
middle. They may, because they skip what's locked, and never want anything that comes earlier. A replay locks its events before their lane.
It may too: whoever else locks events has nothing to do with lanes.
All times are the database's. now() is the start of the transaction, so a lease can only be shorter than we think, never longer.
"""

import json
import random
from collections.abc import Mapping, Sequence
from datetime import datetime

from psycopg import AsyncConnection
from psycopg.rows import class_row
from psycopg_pool import AsyncConnectionPool

from webhooks.model import Claim, Ping, Result

LEASE = 30  # seconds: a call may take 15, and the rest is for delays before and after it
PER_ENDPOINT = 4  # calls at once to one endpoint, for each deliverer
FIRST_PAUSE, LONGEST_PAUSE = 5, 3 * 3600  # seconds
FAILURES = 5  # in a row, and the endpoint pauses
SLOW = 2000  # milliseconds
QUICK_CALLS = 10  # in a row, and a slow endpoint counts as quick again
REPLAYED_AT_ONCE = 1000  # events in one transaction
COUNTING = "5s"  # what the numbers for the metrics may take


# ANCHOR: add
async def add(conn: AsyncConnection, endpoint_id: str, account: str, entries: Sequence[int], replay: bool = False) -> None:
    """Puts events at the end of a lane, in this order. In the caller's transaction.

    The lane's row is locked first, and stays locked until the commit. So a deliverer that reports the lane's last delivery at the same
    moment comes either before us or after us, and next_at is right both times. Take several lanes in the order of (account, endpoint),
    and lock their endpoints before the first one, at least "for key share": a new lane needs that lock anyway.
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


# ANCHOR: claim
async def claim(pool: AsyncConnectionPool, room: str, limit: int, busy: Mapping[str, int]) -> list[Claim]:
    """Takes up to limit lanes that are due, each with its oldest delivery. busy: this deliverer's calls on their way, by endpoint.

    The endpoints take turns: everybody's first call comes before anybody's second. A new endpoint, or one that was slow, gets one call
    at a time at first, and one more for each quick answer. So a crowd of hanging newcomers can't take the whole quick room at once.

    shortcut: every claim looks at each active endpoint. Remember which ones have something due when there are tens of thousands.
    """
    async with pool.connection() as conn:
        rows = await conn.execute(
            """with open as materialized (
                   select id, busy, greatest(0, case when slow then %(most)s else least(%(most)s, 1 + quick_calls) end - busy) as places
                   from (select *, coalesce((%(busy)s::jsonb ->> id::text)::int, 0) as busy from endpoints) e
                   where state = 'active' and slow = %(slow)s
               ), picked as materialized (
                   select open.id, due.account from open cross join lateral (
                       select account, row_number() over (order by next_at) as turn from lanes
                       where endpoint_id = open.id and next_at <= now() and (leased_until is null or leased_until <= now())
                       order by next_at limit open.places
                   ) due order by open.busy + due.turn, random() limit %(limit)s
               ), locked as materialized (
                   -- Another deliverer may have been quicker since we looked. So the conditions are checked again, on the locked row.
                   select l.endpoint_id, l.account from lanes l join picked on l.endpoint_id = picked.id and l.account = picked.account
                   where l.next_at <= now() and (l.leased_until is null or l.leased_until <= now())
                   for update of l skip locked
               )
               update lanes l set leased_until = now() + make_interval(secs => %(lease)s), token = gen_random_uuid() from locked
               where l.endpoint_id = locked.endpoint_id and l.account = locked.account
               returning l.endpoint_id, l.account""",
            {"busy": json.dumps(dict(busy)), "slow": room == "slow", "most": PER_ENDPOINT, "limit": limit, "lease": LEASE},
        )
        lanes = await rows.fetchall()
        return await _oldest(conn, lanes) if lanes else []
# ANCHOR_END: claim


# ANCHOR: oldest
# During a rotation, calls are signed with two secrets.
VERSIONS = "case when e.old_secret_until > now() then array[e.secret_version, e.secret_version - 1] else array[e.secret_version] end"


async def _oldest(conn: AsyncConnection, lanes: list[tuple]) -> list[Claim]:
    """The oldest delivery of each lane. A statement of its own: only one that starts after the lanes are locked sees what's true now."""
    endpoints, accounts = [endpoint for endpoint, _ in lanes], [account for _, account in lanes]
    async with conn.cursor(row_factory=class_row(Claim)) as cur:
        await cur.execute(
            f"""select d.id as delivery_id, e.id::text as endpoint_id, l.account::text, e.url, {VERSIONS} as versions, d.entry,
                       ev.body::text, ev.body ->> 'time' as time, d.replay, l.token::text, %s::float as left
                from unnest(%s::uuid[], %s::uuid[]) as mine (endpoint_id, account)
                join lanes l using (endpoint_id, account) join endpoints e on e.id = l.endpoint_id
                cross join lateral (
                    select * from deliveries where endpoint_id = l.endpoint_id and account = l.account and state = 'pending'
                    order by id limit 1
                ) d join events ev on ev.entry = d.entry""",
            (LEASE, endpoints, accounts),
        )
        claims = await cur.fetchall()
    if len(claims) < len(lanes):  # the cleanup deleted what an endpoint missed while it was disabled
        await conn.execute(
            """update lanes l set next_at = null, leased_until = null, token = null
               from unnest(%s::uuid[], %s::uuid[]) as mine (endpoint_id, account)
               where l.endpoint_id = mine.endpoint_id and l.account = mine.account and not exists (
                   select 1 from deliveries d where d.endpoint_id = l.endpoint_id and d.account = l.account and d.state = 'pending')""",
            (endpoints, accounts),
        )
    return claims
# ANCHOR_END: oldest


# ANCHOR: pauses
def pause_after(base: float, asked: float | None) -> float:
    """Seconds until the next try: between base and twice as much, so that not all come back together. Later if the server asked for it."""
    own = min(max(base, FIRST_PAUSE), LONGEST_PAUSE / 2) * random.uniform(1, 2)
    return max(own, min(asked or 0, LONGEST_PAUSE))


async def _measure(conn: AsyncConnection, endpoint_id: str, milliseconds: int) -> None:
    """Which room the endpoint's calls wait in. One slow answer puts it into the slow one, ten quick ones in a row get it out.

    But not before some time is over: a minute after the first slip, then two, then four, up to a day. Otherwise somebody could be quick
    ten times, hang in the quick room, and start again. After a good day it's forgotten. A new endpoint needs one quick answer.
    """
    await conn.execute(
        """update endpoints set
               slow = %(slow)s or (slow and (quick_calls + 1 < case when slips = 0 then 1 else %(enough)s end or coalesce(slow_until > now(), false))),
               quick_calls = case when %(slow)s then 0 else least(quick_calls + 1, %(enough)s) end,
               slips = case when not (%(slow)s and not slow) then slips when slow_until < now() - interval '1 day' then 1 else slips + 1 end,
               slow_until = case when not (%(slow)s and not slow) then slow_until
                                 when slow_until < now() - interval '1 day' then now() + interval '1 minute'
                                 else now() + least(interval '1 minute' * 2 ^ least(slips, 11), interval '1 day') end
           where id = %(id)s""",
        {"slow": milliseconds > SLOW, "enough": QUICK_CALLS, "id": endpoint_id},
    )
# ANCHOR_END: pauses


# ANCHOR: report
# ANCHOR: report_accepted
async def report(pool: AsyncConnectionPool, claim: Claim, result: Result) -> bool:
    """Writes down how a call went, and when its lane is due again. False: the lease was lost or the lane deleted, and nothing changed."""
    async with pool.connection() as conn:
        # The endpoint first: calls of several lanes may end together, and each must see the failures that the others counted.
        rows = await conn.execute("select failures + 1, state_since from endpoints where id = %s for no key update", (claim.endpoint_id,))
        endpoint = await rows.fetchone()
        rows = await conn.execute(
            """select leased_until - make_interval(secs => %s) from lanes where endpoint_id = %s and account = %s and token = %s
               for update""",
            (LEASE, claim.endpoint_id, claim.account, claim.token),
        )
        lane = await rows.fetchone()
        if endpoint is None or lane is None:
            return False
        rows = await conn.execute(
            """update deliveries d set attempts = attempts + 1, first_attempt_at = coalesce(first_attempt_at, now()),
                      state = case when %(ok)s then 'delivered' else 'pending' end, finished_at = case when %(ok)s then now() end
               from endpoints e where d.id = %(id)s and d.state = 'pending' and e.id = d.endpoint_id
               returning d.attempts, greatest(d.first_attempt_at, e.recovered_at) <= now() - interval '3 days'""",
            {"ok": result.ok, "id": claim.delivery_id},
        )
        tried = await rows.fetchone()
        if tried is not None:  # None: cleaned up meanwhile
            await conn.execute(
                "insert into attempts (delivery_id, milliseconds, status, error) values (%s, %s, %s, %s)",
                (claim.delivery_id, result.milliseconds, result.status, result.error),
            )
        await _measure(conn, claim.endpoint_id, result.milliseconds)
        if result.ok or tried is None:
            await _go_on(conn, claim.endpoint_id, [claim.account])
            if result.ok:
                await conn.execute("update endpoints set failures = 0, last_accepted_at = now() where id = %s", (claim.endpoint_id,))
            return True
# ANCHOR_END: report_accepted
# ANCHOR: report_failed
        (attempts, overdue), (failures, since), (claimed_at,) = tried, endpoint, lane
        await conn.execute(
            """update lanes set next_at = now() + make_interval(secs => %s), leased_until = null, token = null
               where endpoint_id = %s and account = %s""",
            (pause_after(FIRST_PAUSE * 2 ** (attempts - 1), result.retry_after), claim.endpoint_id, claim.account),
        )
        await conn.execute("update endpoints set failures = %s where id = %s", (failures, claim.endpoint_id))
        if result.status == 410 and since <= claimed_at:  # not if it was enabled again after this call started
            await disable(conn, claim.endpoint_id, "it answered 410 Gone")
        elif failures >= FAILURES:
            await _pause(conn, claim.endpoint_id, f"{failures} calls in a row failed, the last one with: {result.error}")
        elif overdue:
            await _pause(conn, claim.endpoint_id, "an event has failed for three days, so we ask with a ping whether anything is accepted")
        return True
# ANCHOR_END: report_failed
# ANCHOR_END: report


# ANCHOR: go_on
async def _go_on(conn: AsyncConnection, endpoint_id: str, accounts: Sequence[str]) -> None:
    """These lanes, which the caller has locked, are done with their oldest delivery. The next one is due at once, if there is one.

    Whoever adds a delivery locks the lane first. So it's either committed, and we see it here, or it comes after us and sets next_at.
    """
    await conn.execute(
        """update lanes l set leased_until = null, token = null, next_at = case when exists (
               select 1 from deliveries d where d.endpoint_id = l.endpoint_id and d.account = l.account and d.state = 'pending'
           ) then now() end where endpoint_id = %s and account = any(%s::uuid[])""",
        (endpoint_id, list(accounts)),
    )


async def _pause(conn: AsyncConnection, endpoint_id: str, reason: str) -> None:
    await conn.execute(
        "update endpoints set state = 'paused', state_since = now(), reason = %s, next_ping_at = now() where id = %s and state = 'active'",
        (reason, endpoint_id),
    )
# ANCHOR_END: go_on


# ANCHOR: pings
async def due_pings(pool: AsyncConnectionPool, room: str, limit: int) -> list[Ping]:
    """Takes up to limit pings that are due. If nobody reports one, the next is due when its lease ends."""
    async with pool.connection() as conn, conn.cursor(row_factory=class_row(Ping)) as cur:
        # pings is never set back. So each ping has its own number, and a late report can't be taken for the answer to a newer one.
        await cur.execute(
            f"""with due as materialized (
                    select id from endpoints where next_ping_at <= now() and state = 'paused' and slow = %s
                    order by next_ping_at limit %s for update skip locked
                )
                update endpoints e set pings = pings + 1, last_ping_at = now(), next_ping_at = now() + make_interval(secs => %s) from due where e.id = due.id
                returning e.id::text as endpoint_id, e.url, {VERSIONS} as versions, e.pings as number""",
            (room == "slow", limit, LEASE),
        )
        return await cur.fetchall()


async def report_ping(pool: AsyncConnectionPool, ping: Ping, result: Result) -> None:
    """An accepted ping ends the pause. That's also the only moment when an event is given up."""
    async with pool.connection() as conn:
        rows = await conn.execute(
            """select extract(epoch from now() - state_since)::float,
                      greatest(state_since, last_accepted_at) <= now() - interval '3 days'
               from endpoints where id = %s and state = 'paused' and pings = %s and next_ping_at > now() for no key update""",
            (ping.endpoint_id, ping.number),
        )
        row = await rows.fetchone()
        if row is None:
            return  # deleted, disabled or enabled meanwhile, or too late
        paused_for, silent = row
        await _measure(conn, ping.endpoint_id, result.milliseconds)
        if result.ok:
            await _recover(conn, ping.endpoint_id)
        elif result.status == 410:
            await disable(conn, ping.endpoint_id, "it answered 410 Gone")
        elif silent:
            await disable(conn, ping.endpoint_id, f"nothing was accepted for three days, the last ping failed with: {result.error}")
        else:
            await conn.execute(
                "update endpoints set next_ping_at = now() + make_interval(secs => %s) where id = %s",
                (pause_after(paused_for, result.retry_after), ping.endpoint_id),  # as long again as it has lasted, so the pauses double
            )
# ANCHOR_END: pings


# ANCHOR: recover
async def _recover(conn: AsyncConnection, endpoint_id: str) -> None:
    """The endpoint accepts pings: everything goes on, and events that are the problem themselves are given up.

    An event's three days start again after an outage, but only after one that lasted longer than an hour. A bad event causes pauses
    too, one after the other, even with failed pings if it makes the server crash. If those counted, it would never be given up.
    So an event that is given up has failed for three days in which the server was never away for more than an hour, as far as we saw.

    shortcut: if no deliverer ran for most of the three days, few tries are enough. Count tries as well if yours stop for days.
    """
    rows = await conn.execute(
        """update endpoints set state = 'active', state_since = now(), reason = null, next_ping_at = null, failures = 0,
                  last_accepted_at = now(),
                  recovered_at = case when state_since <= now() - interval '1 hour' then now() else recovered_at end
           where id = %s returning recovered_at = now()""",
        (endpoint_id,),
    )
    if (await rows.fetchone())[0]:
        await _all_due(conn, endpoint_id)
    # Its latest failure must have come after the three days. If the last one is older, it gets one more try.
    # A lane whose call is on its way is left alone: that call will be reported, and if it failed, there's another ping.
    rows = await conn.execute(
        """select d.id, d.account from deliveries d join lanes l using (endpoint_id, account) join endpoints e on e.id = d.endpoint_id
           where d.endpoint_id = %s and d.state = 'pending' and d.first_attempt_at <= now() - interval '3 days'
             and exists (select 1 from attempts a where a.delivery_id = d.id
                         and a.at >= greatest(d.first_attempt_at, e.recovered_at) + interval '3 days')
             and (l.leased_until is null or l.leased_until <= now())
           order by d.account for update of l""",
        (endpoint_id,),
    )
    if bad := await rows.fetchall():
        await conn.execute("update deliveries set state = 'given_up', finished_at = now() where id = any(%s)", ([id for id, _ in bad],))
        await _go_on(conn, endpoint_id, [account for _, account in bad])
# ANCHOR_END: recover


# ANCHOR: enable
async def _all_due(conn: AsyncConnection, endpoint_id: str) -> None:
    """After an outage, nobody waits any longer for the end of a pause that belongs to it. It may have three hours left."""
    await conn.execute(
        """with waiting as (
               select account from lanes where endpoint_id = %(id)s and next_at > now() and (leased_until is null or leased_until <= now())
               order by account for update
           ) update lanes l set next_at = now() from waiting where l.endpoint_id = %(id)s and l.account = waiting.account""",
        {"id": endpoint_id},
    )


async def enable(conn: AsyncConnection, endpoint_id: str) -> None:
    """For the customer: a ping is sent at once, and if it's accepted, everything goes on. Does nothing if it's active."""
    # After being disabled it starts afresh: three days for the pings, and three days for every event.
    changed = await conn.execute(
        """update endpoints set state = 'paused', pings = pings + 1,  -- the answer to an older ping doesn't count any more
                  next_ping_at = greatest(now(), last_ping_at + interval '1 minute'),  -- the server may not be theirs
                  reason = case when state = 'disabled' then 'enabled, and waiting for an accepted ping' else reason end,
                  state_since = case when state = 'disabled' then now() else state_since end,
                  recovered_at = case when state = 'disabled' then now() else recovered_at end
           where id = %s and state <> 'active'""",
        (endpoint_id,),
    )
    if changed.rowcount:
        await _all_due(conn, endpoint_id)  # the customer says that it works again


async def remove(conn: AsyncConnection, endpoint_id: str) -> None:
    """For the customer, it's gone at once. A big one has a million rows, and deleting them in one go would hold up the news of everybody
    whose events come in the same batch. So the cleanup does that, in parts."""
    await conn.execute(
        "update endpoints set state = 'disabled', deleted_at = now(), next_ping_at = null, reason = 'deleted' where id = %s", (endpoint_id,)
    )
    await conn.execute("delete from endpoint_accounts where endpoint_id = %s", (endpoint_id,))  # no news any more, and nobody's


async def disable(conn: AsyncConnection, endpoint_id: str, reason: str) -> None:
    """Nothing is sent any more. Its news is kept for 30 days. A call that's on its way is still reported."""
    await conn.execute(
        """update endpoints set state = 'disabled', state_since = now(), reason = %s, next_ping_at = null
           where id = %s and state <> 'disabled'""",
        (reason, endpoint_id),
    )
# ANCHOR_END: enable


# ANCHOR: replay
async def replay_one(conn: AsyncConnection, delivery_id: int) -> bool:
    """Sends a finished delivery's event again. False if there's none, or if the event is still waiting to be sent there."""
    rows = await conn.execute("select endpoint_id::text, account::text, entry from deliveries where id = %s", (delivery_id,))
    row = await rows.fetchone()
    if row is None:
        return False
    endpoint_id, account, entry = row
    part = await _replay(conn, endpoint_id, account, entry, entry, "-infinity")
    return part is not None and part[0] == 1


# ANCHOR: replay_since
async def replay_since(conn: AsyncConnection, endpoint_id: str, since: datetime) -> int:
    """Sends again what the endpoint has got, or what was given up, since that moment. Returns how many events.

    Commits after each part, so nobody who has news for these lanes waits for all of it. If we die in between, the parts so far stay, and
    asking again adds the rest: events that wait already are left out, and those that were sent again meanwhile are only sent once more.
    """
    # The caller's limit for a statement ends with each commit.
    limit = await (await conn.execute("select current_setting('statement_timeout')")).fetchone()
    rows = await conn.execute(
        "select account::text from lanes where endpoint_id in (select id from endpoints where id = %s for no key update) order by account",
        (endpoint_id,),
    )
    total = 0
    for (account,) in await rows.fetchall():
        after = 0
        while part := await _replay(conn, endpoint_id, account, after + 1, 2**63 - 1, since):
            count, after = part
            total += count
            await conn.commit()
            await conn.execute("select set_config('statement_timeout', %s, true)", limit)
    return total

# ANCHOR_END: replay_since
# ANCHOR_END: replay


# ANCHOR: replay_part
async def _replay(
    conn: AsyncConnection, endpoint_id: str, account: str, low: int, high: int, since: datetime | str
) -> tuple[int, int] | None:
    """Adds the first finished entries from low to high to the lane again. Returns how many, and the last one; None if there are none."""
    # Two replays at once come one after the other, and the second finds the events waiting already.
    await conn.execute("select 1 from endpoints where id = %s for no key update", (endpoint_id,))
    rows = await conn.execute(
        """select entry from deliveries where endpoint_id = %s and account = %s and entry between %s and %s
           group by entry having max(finished_at) >= %s and bool_and(state <> 'pending') order by entry limit %s""",
        (endpoint_id, account, low, high, since, REPLAYED_AT_ONCE),
    )
    found = [entry for (entry,) in await rows.fetchall()]
    if not found:
        return None
    # The cleanup may have deleted some of them just now. The lock keeps it away from the others until the new deliveries are there.
    rows = await conn.execute("select entry from events where entry = any(%s) order by entry for key share", (found,))
    entries = [entry for (entry,) in await rows.fetchall()]
    await add(conn, endpoint_id, account, entries, replay=True)
    return len(entries), found[-1]
# ANCHOR_END: replay_part


# ANCHOR: cleanup
OLD = "arrived_at < now() - interval '30 days'"


async def cleanup(pool: AsyncConnectionPool, batch: int = 1000) -> int:
    """Deletes what arrived more than 30 days ago and isn't needed any more. Returns how many deliveries and events.

    Short transactions, and rows that somebody else has locked are left for the next time. The table released is never cleaned: it's how
    we recognise an old event that comes back.
    """
    total = 0
    for step in (_deleted, _finished, _missed, _events):
        while True:
            async with pool.connection() as conn:
                deleted = await step(conn, batch)
            total += deleted
            if deleted == 0:  # not "less than a batch": one may be short because of locked rows
                break
    return total


async def _deleted(conn: AsyncConnection, batch: int) -> int:
    """A part of an endpoint that its customer has deleted, and at last the endpoint itself."""
    row = await (await conn.execute("select id from endpoints where deleted_at is not null limit 1 for update skip locked")).fetchone()
    if row is None:
        return 0
    rows = await conn.execute("delete from deliveries where id in (select id from deliveries where endpoint_id = %s limit %s)", (row[0], batch))
    if rows.rowcount == 0:
        rows = await conn.execute("delete from endpoints where id = %s", row)
    return rows.rowcount


async def _finished(conn: AsyncConnection, batch: int) -> int:
    rows = await conn.execute(
        f"""delete from deliveries where id in (
                select d.id from events e join deliveries d on d.entry = e.entry where e.{OLD} and d.state <> 'pending'
                limit %s for update of d skip locked)""",
        (batch,),
    )
    return rows.rowcount

# ANCHOR_END: cleanup


# ANCHOR: missed
# ANCHOR: missed_news
async def _missed(conn: AsyncConnection, batch: int) -> int:
    """News that waited for an endpoint which has been disabled for 30 days as well. The endpoint remembers that something is gone."""
    rows = await conn.execute(
        f"""select id from endpoints p where state = 'disabled' and state_since < now() - interval '30 days' and exists (
                select 1 from deliveries d join events e on e.entry = d.entry
                where d.endpoint_id = p.id and d.state = 'pending' and e.{OLD})
            limit 1 for no key update skip locked"""
    )
    endpoint = await rows.fetchone()
    if endpoint is None:
        return 0
    rows = await conn.execute(
        f"""with gone as (
                delete from deliveries d using events e where e.entry = d.entry and d.id in (
                    select d.id from deliveries d join events e on e.entry = d.entry
                    where d.endpoint_id = %(id)s and d.state = 'pending' and e.{OLD} order by d.id limit %(batch)s)
                returning e.arrived_at
            )
            update endpoints set deleted_until = greatest(deleted_until, (select max(arrived_at) from gone)) where id = %(id)s
            returning (select count(*) from gone)""",
        {"id": endpoint[0], "batch": batch},
    )
    return (await rows.fetchone())[0]
# ANCHOR_END: missed_news


async def _events(conn: AsyncConnection, batch: int) -> int:
    """Events that no delivery needs. One that still waits for an earlier one isn't released, and stays."""
    unused = "not exists (select 1 from deliveries d where d.entry = e.entry)"
    rows = await conn.execute(
        f"select entry from events e where {OLD} and released_at is not null and {unused} limit %s for update skip locked", (batch,)
    )
    entries = [entry for (entry,) in await rows.fetchall()]
    # Asked again after locking: a replay could have added a delivery just before. From here on it can't.
    rows = await conn.execute(f"delete from events e where entry = any(%s) and {unused}", (entries,))
    return rows.rowcount
# ANCHOR_END: missed


# ANCHOR: numbers
async def numbers(pool: AsyncConnectionPool) -> dict[str, float]:
    """For the metrics. oldest_due is how many seconds the longest waiting lane is late, at endpoints that are active."""
    async with pool.connection() as conn:
        await conn.execute("select set_config('statement_timeout', %s, true)", (COUNTING,))  # it can't hold a connection for long
        rows = await conn.execute(
            """select (select count(*) from deliveries where state = 'pending'), count(*) filter (where state = 'paused'),
                      count(*) filter (where state = 'disabled'),
                      coalesce(extract(epoch from now() - min(l.next_at) filter (where state = 'active' and l.next_at <= now())), 0)::float
               from endpoints e left join lateral (select min(next_at) as next_at from lanes where endpoint_id = e.id) l on true"""
        )
        pending, paused, disabled, oldest = await rows.fetchone()
    return {"pending": pending, "paused": paused, "disabled": disabled, "oldest_due": oldest}
# ANCHOR_END: numbers
