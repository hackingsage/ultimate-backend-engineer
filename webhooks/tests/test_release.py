import asyncio
import random
import uuid

import psycopg

from tests.helpers import SelectorLoopTestCase, migrated_pool
from webhooks import release

A, B = "01900000-0000-7000-8000-00000000000a", "01900000-0000-7000-8000-00000000000b"


def event(account: str, entry: int, previous: int) -> dict:
    return {"entry": entry, "previous": previous, "account": account, "amount": 1, "balance_after": entry, "time": "2026-12-22T10:00:00Z"}


def history(account: str, *entries: int) -> list[dict]:
    """An account's events: each names the one before it."""
    return [event(account, entry, previous) for previous, entry in zip((0, *entries), entries)]


async def query(conn, sql: str, *args) -> list[tuple]:
    return await (await conn.execute(sql, args)).fetchall()


async def add_endpoint(conn, *accounts: str, state: str = "active") -> str:
    ((endpoint,),) = await query(conn, "insert into endpoints (url, state) values ('https://a.example/', %s) returning id::text", state)
    for account in accounts:
        await conn.execute("insert into endpoint_accounts values (%s, %s)", (endpoint, account))
    return endpoint


class StoreTest(SelectorLoopTestCase):
    async def asyncSetUp(self):
        self.pool = await migrated_pool(self, max_size=5)

    async def store(self, *events: dict) -> None:
        async with self.pool.connection() as conn:
            await release.store(conn, list(events))

    async def query(self, sql: str, *args) -> list[tuple]:
        async with self.pool.connection() as conn:
            return await query(conn, sql, *args)

    async def endpoint(self, *accounts: str, state: str = "active") -> str:
        async with self.pool.connection() as conn:
            return await add_endpoint(conn, *accounts, state=state)

    async def lane(self, endpoint: str, account: str = A) -> list[int]:
        rows = await self.query("select entry from deliveries where endpoint_id = %s and account = %s order by id", endpoint, account)
        return [entry for (entry,) in rows]

    async def last(self, account: str = A) -> int:
        return (await self.query("select last_entry from released where account = %s", account))[0][0]

    async def test_released_in_order_with_deliveries(self):
        both, only_b = await self.endpoint(A, B), await self.endpoint(B)
        a, b = history(A, 1, 4, 5), history(B, 2, 3, 9)
        await self.store(a[0], b[0], b[1], a[1], a[2], b[2])
        self.assertEqual(await self.lane(both, A), [1, 4, 5])
        self.assertEqual(await self.lane(both, B), [2, 3, 9])
        self.assertEqual(await self.lane(only_b, B), [2, 3, 9])
        self.assertEqual(await self.lane(only_b, A), [])
        self.assertEqual((await self.last(A), await self.last(B)), (5, 9))
        self.assertEqual(await self.query("select count(*) from events where released_at is null"), [(0,)])
        self.assertEqual(await self.query("select body from events where entry = 4"), [(a[1],)])
        self.assertEqual(await self.query("select count(*) from lanes where next_at <= now()"), [(3,)])

    async def test_nothing(self):
        await self.store()

    async def test_repeats_are_dropped(self):
        to = await self.endpoint(A)
        events = history(A, 1, 2, 3)
        await self.store(events[0], events[0], events[1])  # also within a batch
        await self.store(*events)
        await self.store(*events)
        self.assertEqual(await self.lane(to), [1, 2, 3])

    async def test_an_old_one_that_comes_back_after_the_cleanup(self):
        to = await self.endpoint(A)
        events = history(A, 1, 2, 3)
        await self.store(*events)
        await self.query("with gone as (delete from events returning 1) select count(*) from gone")
        await self.store(*events)
        self.assertEqual(await self.lane(to), [])
        self.assertEqual(await self.query("select count(*) from events"), [(0,)])
        self.assertEqual(await self.last(), 3)

    async def test_a_gap_holds_back_its_account_only(self):
        to = await self.endpoint(A, B)
        a, b = history(A, 1, 2, 3, 4, 5, 6), history(B, 11, 12)
        await self.store(a[0], a[2], b[0], a[4])
        await self.store(a[2], b[1])  # a repeat of one that waits
        self.assertEqual((await self.lane(to, A), await self.lane(to, B)), ([1], [11, 12]))
        self.assertEqual(await self.query("select entry from events where released_at is null order by entry"), [(3,), (5,)])
        await self.store(a[1])  # fills the first gap, and not the second
        self.assertEqual(await self.lane(to), [1, 2, 3])
        self.assertEqual(await self.last(), 3)
        await self.store(a[5], a[3])  # in the wrong order
        self.assertEqual(await self.lane(to), [1, 2, 3, 4, 5, 6])
        self.assertEqual(await self.query("select count(*) from events where released_at is null"), [(0,)])

    async def test_the_first_one_we_ever_see_is_released_as_it_is(self):
        to = await self.endpoint(A)
        events = history(A, 1, 2, 3, 4, 7)
        await self.store(events[4], events[2])  # 4 is missing
        self.assertEqual(await self.lane(to), [3])
        await self.store(*events)  # what came before it stays out
        self.assertEqual(await self.lane(to), [3, 4, 7])

    async def test_paused_and_disabled_endpoints_get_their_news(self):
        ends = [await self.endpoint(A, state=state) for state in ("paused", "disabled")]
        await self.store(*history(A, 1, 2))
        self.assertEqual([await self.lane(e) for e in ends], [[1, 2], [1, 2]])

    async def test_an_endpoint_gets_what_is_released_after_its_creation(self):
        a = history(A, 1, 2, 3)
        await self.store(a[0], a[2])
        to = await self.endpoint(A)
        await self.store(a[1])
        self.assertEqual(await self.lane(to), [2, 3])

    async def blocked(self, task: asyncio.Task, by: psycopg.AsyncConnection) -> None:
        """Waits until the task waits for a lock that this connection holds."""
        while not (await self.query("select 1 from pg_stat_activity where %s = any(pg_blocking_pids(pid))", by.info.backend_pid)):
            if task.done():
                self.fail(f"it didn't wait: {task}")
            await asyncio.sleep(0.01)

    async def test_two_readers_race_on_a_new_account(self):
        to = await self.endpoint(A)
        events = history(A, 5, 6, 7)
        async with self.pool.connection() as first:
            await release.store(first, events[:2])
            second = asyncio.create_task(self.store(*events))
            await self.blocked(second, by=first)
        await second
        self.assertEqual(await self.lane(to), [5, 6, 7])

    async def test_two_readers_race_on_a_new_account_and_the_first_one_dies(self):
        to = await self.endpoint(A)
        events = history(A, 5, 6)
        async with self.pool.connection() as first:
            await release.store(first, events)
            second = asyncio.create_task(self.store(*events))
            await self.blocked(second, by=first)
            await first.rollback()
        await second
        self.assertEqual(await self.lane(to), [5, 6])

    async def test_the_second_reader_sees_what_the_first_released(self):
        to = await self.endpoint(A)
        events = history(A, 1, 2, 3, 4)
        await self.store(events[0])
        async with self.pool.connection() as first:
            await release.store(first, events[1:3])
            second = asyncio.create_task(self.store(*events[1:]))
            await self.blocked(second, by=first)
        await second
        self.assertEqual(await self.lane(to), [1, 2, 3, 4])

    async def test_the_account_is_locked_before_anything_is_decided(self):
        to = await self.endpoint(A)
        events = history(A, 1, 2, 3)
        await self.store(events[0])
        async with self.pool.connection() as first:
            await release.lock(first, [A])  # it has read the last entry, and changed nothing yet
            second = asyncio.create_task(self.store(*events[1:]))
            await self.blocked(second, by=first)
            await release.store(first, events[:2])
        await second
        self.assertEqual(await self.lane(to), [1, 2, 3])

    async def test_an_endpoint_deleted_first(self):
        gone, stays = await self.endpoint(A), await self.endpoint(A)
        async with self.pool.connection() as deleter:
            await deleter.execute("delete from endpoints where id = %s", (gone,))
            reader = asyncio.create_task(self.store(*history(A, 1)))
            await self.blocked(reader, by=deleter)
        await reader  # and no error
        self.assertEqual(await self.query("select endpoint_id::text, entry from deliveries"), [(stays, 1)])

    async def test_an_endpoint_deleted_second(self):
        gone, stays = await self.endpoint(A), await self.endpoint(A)
        async with self.pool.connection() as reader:
            await release.store(reader, history(A, 1))
            deleter = asyncio.create_task(self.query("delete from endpoints where id = %s returning 1", gone))
            await self.blocked(deleter, by=reader)
        await deleter
        self.assertEqual(await self.query("select endpoint_id::text, entry from deliveries"), [(stays, 1)])
        self.assertEqual(await self.query("select endpoint_id::text from lanes"), [(stays,)])

    async def test_an_endpoint_whose_creation_is_not_committed_yet(self):
        async with self.pool.connection() as creator:
            to = await add_endpoint(creator, A)
            await self.store(*history(A, 1))  # doesn't wait
        await self.store(event(A, 2, 1))
        self.assertEqual(await self.lane(to), [2])

    async def test_lanes_are_locked_in_the_order_of_account_and_endpoint(self):
        low, high = sorted([await self.endpoint(A, B), await self.endpoint(A, B)])
        await self.store(*history(A, 1), *history(B, 2))
        lane = "select 1 from lanes where endpoint_id = %s and account = %s for update"
        async with self.pool.connection() as other:
            await other.execute(lane, (high, A))
            reader = asyncio.create_task(self.store(event(B, 4, 2), event(A, 3, 1)))
            await self.blocked(reader, by=other)
            with self.assertRaises(psycopg.errors.LockNotAvailable):
                await self.query(lane + " nowait", low, A)
            await self.query(lane + " nowait", low, B)
        await reader

    async def test_many_readers_and_a_busy_api(self):
        """Overlapping batches of the same accounts in random pieces, while endpoints come and go: once each, in order, no deadlock."""
        rng = random.Random(7)
        accounts = [str(uuid.UUID(int=rng.getrandbits(128), version=4)) for _ in range(20)]
        first, everything = {a: 0 for a in accounts}, []
        for entry in range(1, 1201):
            account = rng.choice(accounts)
            everything.append(event(account, entry, first[account]))
            first[account] = entry
        stays = [await self.endpoint(*accounts), await self.endpoint(*accounts[:10])]
        done = asyncio.Event()

        async def reader():
            at = 0
            while at < len(everything):
                size = rng.randint(1, 120)
                batch = everything[max(0, at - rng.randint(0, 60)):at + size]
                await self.store(*batch)
                at += size

        async def api():
            while not done.is_set():
                endpoint = await self.endpoint(*accounts)
                await asyncio.sleep(0)
                await self.query("delete from endpoints where id = %s returning 1", endpoint)

        busy = asyncio.create_task(api())
        try:
            await asyncio.gather(reader(), reader(), reader())
        finally:
            done.set()
            await busy
        want = {a: [e["entry"] for e in everything if e["account"] == a] for a in accounts}
        for a in accounts:
            self.assertEqual(await self.lane(stays[0], a), want[a])
        for a in accounts[:10]:
            self.assertEqual(await self.lane(stays[1], a), want[a])

    async def test_it_is_all_or_nothing(self):
        to = await self.endpoint(A)
        with self.assertRaises(psycopg.DataError):
            await self.store(*history(A, 1), {**event(A, 2, 1), "kind": "\0"})
        self.assertEqual(await self.query("select count(*) from released"), [(0,)])
        self.assertEqual(await self.lane(to), [])
