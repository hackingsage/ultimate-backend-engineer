"""Events into the table, released in order. Released means: the deliveries that an event needs exist."""

import json

from psycopg import AsyncConnection

from webhooks import lanes


# ANCHOR: store
async def store(conn: AsyncConnection, events: list[dict]) -> None:
    """Saves one batch in the caller's transaction. Repeats are dropped, and events after a gap wait until it's filled.

    Safe to repeat, and safe to run twice at once: whoever locks an account's row second sees what the first one did.
    """
    lowest: dict[str, dict] = {}  # per account
    for e in events:
        if e["account"] not in lowest or e["entry"] < lowest[e["account"]]["entry"]:
            lowest[e["account"]] = e
    last = await lock(conn, sorted(lowest))
    for account, entry in last.items():
        if entry is None:  # nobody has registered it yet, so nobody misses what came before: we begin here
            last[account] = lowest[account]["previous"]

    new = [e for e in events if e["entry"] > last[e["account"]]]
    if not new:
        return
    await conn.execute(
        """insert into events (entry, account, previous, body)
           select * from unnest(%s::bigint[], %s::uuid[], %s::bigint[], %s::jsonb[]) on conflict (entry) do nothing""",
        ([e["entry"] for e in new], [e["account"] for e in new], [e["previous"] for e in new], [json.dumps(e) for e in new]),
    )
    released = await release(conn, last)
    await deliver(conn, released)


async def lock(conn: AsyncConnection, accounts: list[str]) -> dict[str, int | None]:
    """Locks the accounts until the commit, and returns the last released entry of each: None for one we've never seen.

    0 is something else: `begin` wrote that the account had no entries yet when an endpoint was registered.

    A new account has no row to lock, so it gets one. A second reader's insert waits for the first one's commit, and then reads the
    row again. That's why this is one "insert", and not a "select for update". Everybody locks in the same order, or two could
    wait for each other.
    """
    rows = await conn.execute(
        """insert into released (account, last_entry) select account, 0 from unnest(%s::uuid[]) as a (account) order by account
           on conflict (account) do update set last_entry = released.last_entry
           returning account::text, case when xmax <> 0 then last_entry end""",  # xmax is 0 for a row that this statement inserted
        (accounts,),
    )
    return dict(await rows.fetchall())
# ANCHOR_END: store


# ANCHOR: begin
async def begin(conn: AsyncConnection, latest: dict[str, int]) -> None:
    """For accounts that get their first endpoint: their news begins after the ledger's latest entry. An account that we know stays as it is.

    Without this, the first event that arrives would count as the first there is. If the ones before it were lost on the way, nobody
    would ever know.
    """
    await conn.execute(
        """insert into released (account, last_entry) select * from unnest(%s::uuid[], %s::bigint[]) as a (account, entry) order by account
           on conflict do nothing""",
        (list(latest), list(latest.values())),
    )
# ANCHOR_END: begin


# ANCHOR: release
async def release(conn: AsyncConnection, last: dict[str, int]) -> dict[str, list[int]]:
    """Releases, for each account, what follows its last released entry without a gap. Returns the entries, in order."""
    # Each step looks at one event only, the account's lowest one that waits. So a gap costs nothing, however much waits behind it.
    rows = await conn.execute(
        """with recursive chain (account, entry) as (
               select * from unnest(%s::uuid[], %s::bigint[])
               union all
               select chain.account, next.entry from chain cross join lateral (
                   select e.entry, e.previous from events e
                   where e.account = chain.account and e.released_at is null and e.entry > chain.entry
                   order by e.entry limit 1
               ) next where next.previous = chain.entry
           )
           update events set released_at = now() from chain where events.entry = chain.entry and events.account = chain.account
               and events.released_at is null
           returning events.account::text, events.entry""",
        (list(last), list(last.values())),
    )
    released: dict[str, list[int]] = {}
    for account, entry in sorted(await rows.fetchall()):
        released.setdefault(account, []).append(entry)
    await conn.execute(
        """update released set last_entry = new.entry from unnest(%s::uuid[], %s::bigint[]) as new (account, entry)
           where released.account = new.account""",
        (list(released), [entries[-1] for entries in released.values()]),
    )
    return released
# ANCHOR_END: release


# ANCHOR: deliver
async def deliver(conn: AsyncConnection, released: dict[str, list[int]]) -> None:
    """A delivery of every released event for each endpoint that has its account. Paused and disabled ones too: their news is kept."""
    # The lock on the endpoints makes somebody who deletes one wait for our commit. If they were first, we wait, and then it isn't there.
    # An endpoint whose creation isn't committed yet isn't there either: its customer hasn't been told that it exists.
    rows = await conn.execute(
        """select ea.account::text, ea.endpoint_id::text from endpoint_accounts ea join endpoints e on e.id = ea.endpoint_id
           where ea.account = any(%s::uuid[]) order by ea.account, ea.endpoint_id for key share of e""",
        (list(released),),
    )
    to = await rows.fetchall()
    async with conn.pipeline():  # sends the statements of all lanes without waiting for each answer
        for account, endpoint_id in to:  # in the order that everybody locks lanes in
            await lanes.add(conn, endpoint_id, account, released[account])
# ANCHOR_END: deliver
