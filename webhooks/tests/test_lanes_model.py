"""Random sequences of everything that can happen, against a small model of the rules in plain Python."""

import random
import time
from dataclasses import dataclass, field
from unittest import mock

from tests.test_lanes import BAD, DAY, GONE, HOUR, OK, LanesCase, account
from webhooks import lanes

NEVER = float("inf")
SEEDS = 25


@dataclass
class Delivery:
    entry: int
    replay: bool = False
    state: str = "pending"
    attempts: int = 0
    first: float = NEVER
    last: float = -NEVER


@dataclass
class Lane:
    deliveries: list[Delivery] = field(default_factory=list)
    next_at: float = NEVER
    leased_until: float = -NEVER
    claim: object = None  # the newest one, if it's not reported

    def oldest(self) -> Delivery | None:
        return next((d for d in self.deliveries if d.state == "pending"), None)

    def added(self, now: float) -> None:
        if self.next_at == NEVER:  # a lane that waits goes on waiting
            self.next_at = now


class Model:
    """One endpoint. Pauses are always twice the base, because the test takes the chance out of them."""

    def __init__(self, now: float):
        self.state, self.since, self.recovered, self.accepted = "active", now, now, now
        self.failures, self.ping_at, self.ping, self.last_ping = 0, NEVER, None, -NEVER
        self.lanes: dict[str, Lane] = {}

    def become(self, state: str, now: float) -> None:
        self.state, self.since = state, now
        self.ping_at = now if state == "paused" else NEVER

    def borders(self) -> list[float]:
        """The moments at which something changes by itself. The test never looks close to one of them."""
        found = [self.ping_at, self.since + HOUR, max(self.since, self.accepted) + 3 * DAY]
        for lane in self.lanes.values():
            found += [lane.next_at, lane.leased_until]
            if d := lane.oldest():
                found.append(max(d.first, self.recovered) + 3 * DAY)
        return found

    def claimable(self, now: float) -> dict[str, int]:
        if self.state != "active":
            return {}
        return {a: l.oldest().entry for a, l in self.lanes.items() if l.next_at <= now and l.leased_until <= now}

    def go_on(self, lane: Lane, now: float) -> None:
        lane.next_at, lane.leased_until, lane.claim = now if lane.oldest() else NEVER, -NEVER, None

    def report(self, lane: Lane, result, now: float) -> None:
        d, claimed = lane.oldest(), lane.leased_until - lanes.LEASE
        d.attempts += 1
        d.first = min(d.first, now)
        if result.ok:
            d.state = "delivered"
            self.failures, self.accepted = 0, now
            return self.go_on(lane, now)
        d.last = now
        lane.next_at, lane.leased_until, lane.claim = now + 2 * min(5 * 2 ** (d.attempts - 1), 1.5 * HOUR), -NEVER, None
        self.failures += 1
        if result is GONE and self.since <= claimed:
            if self.state != "disabled":
                self.become("disabled", now)
        elif self.state == "active" and (self.failures >= 5 or max(d.first, self.recovered) + 3 * DAY <= now):
            self.become("paused", now)

    # ANCHOR: model_ping
    def report_ping(self, result, now: float) -> None:
        if result.ok:
            if self.since <= now - HOUR:
                self.recovered = now
                self.all_due(now)
            self.become("active", now)
            self.failures, self.accepted = 0, now
            for lane in self.lanes.values():
                d = lane.oldest()
                if d and lane.leased_until <= now and d.last >= max(d.first, self.recovered) + 3 * DAY:
                    d.state = "given_up"
                    self.go_on(lane, now)
        elif result is GONE or max(self.since, self.accepted) <= now - 3 * DAY:
            self.become("disabled", now)
        else:
            self.ping_at = now + 2 * min(max(now - self.since, 5), 1.5 * HOUR)
    # ANCHOR_END: model_ping

    def all_due(self, now: float) -> None:
        for lane in self.lanes.values():
            if now < lane.next_at < NEVER and lane.leased_until <= now:
                lane.next_at = now


class ModelTest(LanesCase):
    async def test_random_sequences(self):
        self.enterContext(mock.patch.object(random, "uniform", lambda low, high: high))
        seen = dict.fromkeys(["delivered", "given_up", "paused", "disabled", "late", "replayed"], 0)
        for seed in range(SEEDS):
            await self.sql("truncate endpoints, events cascade")
            with self.subTest(seed=seed):
                await self.sequence(random.Random(seed), seen)
        self.assertGreater(min(seen.values()), 0, f"every kind of thing must have happened: {seen}")

    async def sequence(self, rnd: random.Random, seen: dict[str, int]) -> None:
        moved = 0.0

        def now() -> float:
            return time.monotonic() + moved

        async def later(seconds: float) -> None:
            nonlocal moved
            while any(abs(border - now() - seconds) < 4 for border in m.borders()):
                seconds += 5
            await self.later(seconds)
            moved += seconds

        id = await self.endpoint()
        m, old = Model(now()), []  # old: claims whose lease somebody else got
        m.lanes = {account(n): Lane() for n in range(3)}
        fail = rnd.choice([0.2, 0.6, 0.97])  # how often news fails
        ping_fails = rnd.choice([0, 0.3, 0.97])

        for _ in range(130):
            what = rnd.choices(["news", "claim", "report", "late", "wait", "ping", "enable", "disable", "replay"], [3, 8, 14, 2, 9, 5, 1, 0.15, 1])[0]
            result = GONE if rnd.random() < 0.01 else BAD
            if what == "news":
                a = rnd.choice(list(m.lanes))
                m.lanes[a].deliveries += [Delivery(e) for e in await self.news(id, a, rnd.randint(1, 3))]
                m.lanes[a].added(now())
            elif what == "claim":
                await later(5)  # so that "due since now" is clearly in the past
                claims = await self.claim()
                self.assertEqual({c.account: c.entry for c in claims}, m.claimable(now()))
                for c in claims:
                    lane = m.lanes[c.account]
                    if lane.claim:
                        old.append(lane.claim)
                    self.assertEqual(c.replay, lane.oldest().replay)
                    lane.claim, lane.leased_until = c, now() + lanes.LEASE
            elif what == "report" and (running := [l for l in m.lanes.values() if l.claim]):
                lane = rnd.choice(running)
                result = result if rnd.random() < fail else OK
                self.assertTrue(await lanes.report(self.pool, lane.claim, result))
                m.report(lane, result, now())
            elif what == "late" and old:
                self.assertFalse(await lanes.report(self.pool, old.pop(), rnd.choice([OK, BAD, GONE])))
                seen["late"] += 1
            elif what == "wait":
                await later(rnd.choice([10, 10, 40, 40, 600, 600, 2 * HOUR, 5 * HOUR, DAY, 3 * DAY]))
            elif what == "ping":
                await later(5)
                pings = await lanes.due_pings(self.pool, "quick", 5)
                self.assertEqual(len(pings), 1 if m.ping_at <= now() else 0)
                if pings:
                    m.ping_at, m.last_ping = now() + lanes.LEASE, now()
                    result = result if rnd.random() < ping_fails else OK
                    if rnd.random() < 0.9:  # otherwise its deliverer died
                        await lanes.report_ping(self.pool, pings[0], result)
                        m.report_ping(result, now())
            elif what in ("enable", "disable"):
                async with self.pool.connection() as conn:
                    await (lanes.enable(conn, id) if what == "enable" else lanes.disable(conn, id, "x"))
                if what == "disable" and m.state != "disabled":
                    m.become("disabled", now())
                elif what == "enable" and m.state == "disabled":
                    m.become("paused", now())
                    m.ping_at = max(now(), m.last_ping + 60)
                    m.recovered = now()
                    m.all_due(now())
                elif what == "enable" and m.state == "paused":
                    m.ping_at = max(now(), m.last_ping + 60)
                    m.all_due(now())
            elif what == "replay":
                async with self.pool.connection() as conn:
                    n = await lanes.replay_since(conn, id, await self.one("select now() - interval '100 years'"))
                expected = 0
                for lane in m.lanes.values():
                    waiting = {d.entry for d in lane.deliveries if d.state == "pending"}
                    again = sorted({d.entry for d in lane.deliveries} - waiting)
                    lane.deliveries += [Delivery(e, replay=True) for e in again]
                    expected += len(again)
                    if again:
                        lane.added(now())
                self.assertEqual(n, expected)
                seen["replayed"] += n
            await self.compare(id, m, now())
            seen[m.state] = seen.get(m.state, 0) + 1
        for lane in m.lanes.values():
            for d in lane.deliveries:
                seen[d.state] = seen.get(d.state, 0) + 1

    async def compare(self, id: str, m: Model, now: float) -> None:
        (state, failures, *times), = await self.sql(
            """select state, failures, extract(epoch from now() - state_since)::float, extract(epoch from now() - recovered_at)::float,
                      extract(epoch from now() - last_accepted_at)::float, extract(epoch from now() - next_ping_at)::float from endpoints"""
        )
        self.assertEqual((state, failures), (m.state, m.failures))
        for got, expected in zip(times, (m.since, m.recovered, m.accepted, m.ping_at)):
            self.near(got, now - expected)
        for a, lane in m.lanes.items():
            rows = await self.sql("select entry, replay, state, attempts from deliveries where account = %s order by id", a)
            self.assertEqual(rows, [(d.entry, d.replay, d.state, d.attempts) for d in lane.deliveries])
            due = await self.sql("select extract(epoch from now() - next_at)::float from lanes where account = %s", a)
            self.near(due[0][0] if due else None, now - lane.next_at)

    def near(self, got: float | None, expected: float) -> None:
        if got is None or expected == -NEVER:
            self.assertEqual((got, expected), (None, -NEVER))
        else:
            self.assertAlmostEqual(got, expected, delta=2)
