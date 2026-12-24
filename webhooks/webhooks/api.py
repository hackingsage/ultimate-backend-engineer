"""The HTTP API: customers manage their endpoints, and see what was sent to them."""

import asyncio
import contextlib
import json
import logging
import re
import uuid
from collections.abc import Callable, Sequence
from datetime import UTC, datetime
from http import HTTPStatus

import psycopg
from aiohttp import web
from aiohttp.http_exceptions import HttpProcessingError
from psycopg.rows import dict_row
from psycopg_pool import AsyncConnectionPool

from webhooks import address, db, lanes, release, sign
from webhooks.address import BadAddress
from webhooks.config import Config
from webhooks.ledger import Ledger, LedgerAway, Unauthorized
from webhooks.read import waiting as count_waiting

log = logging.getLogger(__name__)

MAX_BODY = 64 << 10
BODY_TIME = 10.0  # seconds a client may take to send its body
MAX_ACCOUNTS = 100  # per endpoint
MAX_ENDPOINTS = 10  # per account
MAX_PAGE = 100
MAX_ATTEMPTS = 100  # shown per delivery, the latest ones
DB_TIME = 5  # seconds for one statement, and for getting a connection
# shortcut: deleting and replaying each happen in one transaction, and news for the same endpoint waits for it. Do them in parts when
# endpoints have hundreds of thousands of deliveries.
LONG_DB_TIME = 60
KEPT = "30 days"  # finished deliveries, from their event's arrival. The same as in the cleanup in lanes.py
OPEN = ("/healthz", "/metrics")  # need no token: they say nothing about customers
RETRY_AFTER = {"Retry-After": "1"}
TOKEN = web.RequestKey("token", str)
NO_STORE = {"Cache-Control": "no-store"}  # for answers with a secret in them


class Problem(Exception):
    """An error the client is meant to see, as RFC 9457 problem details, like the other projects' problem."""

    def __init__(self, status: int, code: str, detail: str, headers: dict | None = None):
        super().__init__(detail)
        self.status, self.code, self.detail, self.headers = status, code, detail, headers

    def response(self) -> web.Response:
        body = {"type": "about:blank", "title": HTTPStatus(self.status).phrase, "status": self.status, "code": self.code}
        body["detail"] = self.detail
        return web.json_response(body, status=self.status, headers=self.headers, content_type="application/problem+json")


@web.middleware
async def problems(request: web.Request, handler) -> web.StreamResponse:
    try:
        return await handler(request)
    except Problem as p:
        return p.response()
    except web.HTTPException as e:  # aiohttp's own: no such route, a body too large
        allow = {"Allow": e.headers["Allow"]} if "Allow" in e.headers else None
        return Problem(e.status, HTTPStatus(e.status).name.lower(), e.reason, allow).response()
    except ConnectionResetError:  # nobody is there to be told
        raise
    except psycopg.OperationalError as e:  # no connection, none free, or a statement that took too long
        log.error("%s %r: database: %s", request.method, request.path, e)
        return Problem(503, "unavailable", "try again shortly", RETRY_AFTER).response()
    except Exception:
        log.exception("%s %r", request.method, request.path)  # the details go to the log only; %r: a path can contain a line break
        return Problem(500, "internal", "something went wrong on our side").response()


# ANCHOR: need_token
@web.middleware
async def need_token(request: web.Request, handler) -> web.StreamResponse:
    """Every route needs a token, so that a new one can't forget it. Whether it's a good one, only the ledger knows."""
    if request.path not in OPEN:
        # Visible ASCII only: it goes into a header of our own.
        m = re.fullmatch(r"Bearer ([!-~]{1,4096})", request.headers.get("Authorization", ""))
        if m is None:
            raise unauthorized()
        request[TOKEN] = m[1]
    return await handler(request)


def unauthorized() -> Problem:
    return Problem(401, "unauthorized", "send a valid ledger token as Authorization: Bearer <token>", {"WWW-Authenticate": "Bearer"})
# ANCHOR_END: need_token


# ANCHOR: quiet
def quiet(record: logging.LogRecord) -> bool:
    """aiohttp logs a request that it can't parse together with the line it didn't like, and that can be the one with the token."""
    if record.exc_info and isinstance(record.exc_info[1], HttpProcessingError):
        record.exc_info = None
    return True
# ANCHOR_END: quiet


async def listen(app: web.Application, host: str, port: int) -> web.AppRunner:
    """Starts serving. Port 0 picks a free one: see runner.addresses."""
    logging.getLogger("aiohttp.server").addFilter(quiet)
    # handler_cancellation: when a client hangs up, we stop asking the ledger for them.
    runner = web.AppRunner(app, handler_cancellation=True)
    await runner.setup()
    await web.TCPSite(runner, host, port).start()
    return runner


async def read_json(request: web.Request, fields: set[str]) -> dict:
    try:
        async with asyncio.timeout(BODY_TIME):
            raw = await request.read()
    except TimeoutError:
        raise Problem(408, "body_too_slow", "the body took too long to arrive", {"Connection": "close"}) from None
    try:
        body = json.loads(raw or b"{}")
    except (ValueError, RecursionError):  # not JSON, not UTF-8, or thousands of brackets
        raise Problem(400, "invalid_json", "the body isn't valid JSON") from None
    if not isinstance(body, dict):
        raise Problem(400, "invalid_json", "the body must be a JSON object")
    if not body.keys() <= fields:  # a misspelled "leaked" must not pass for a no
        raise Problem(400, "unknown_field", "this route knows only the fields: " + (", ".join(sorted(fields)) or "none"))
    # The strings may still hold a NUL or half a character. No field lets them through: a URL is plain ASCII, the rest ids and times.
    return body


def read_uuid(value: object) -> str | None:
    try:
        return str(uuid.UUID(value)) if isinstance(value, str) else None
    except ValueError:
        return None


def read_accounts(value: object) -> list[str]:
    if isinstance(value, list) and 1 <= len(value) <= MAX_ACCOUNTS:
        accounts = {read_uuid(a) for a in value}
        if None not in accounts:
            return sorted(accounts)
    raise Problem(400, "invalid_accounts", f"accounts must be a list of 1 to {MAX_ACCOUNTS} account ids")


def read_since(value: object) -> datetime:
    with contextlib.suppress(ValueError):
        if isinstance(value, str) and (since := datetime.fromisoformat(value)).tzinfo is not None:
            return since
    raise Problem(400, "invalid_since", "since must be a time with its zone, like 2026-01-31T09:00:00Z")


def read_number(request: web.Request, name: str, default: int, largest: int) -> int:
    text = request.query.get(name)
    if text is None:
        return default
    if not re.fullmatch("[0-9]{1,19}", text) or not 1 <= int(text) <= largest:
        raise Problem(400, "invalid_" + name, f"{name} must be a whole number from 1 to {largest}")
    return int(text)


def answer(data: dict, status: int = 200, headers: dict | None = None) -> web.Response:
    def time(value: datetime) -> str:  # the only thing in our answers that JSON doesn't know
        return value.astimezone(UTC).isoformat()

    return web.json_response(data, status=status, headers=headers, dumps=lambda d: json.dumps(d, default=time))


# ANCHOR: describe
async def describe(conn: psycopg.AsyncConnection, ids: Sequence[str]) -> list[dict]:
    """Endpoints as their customer sees them: without the secret."""
    async with conn.cursor(row_factory=dict_row) as cur:
        await cur.execute(
            """select e.id::text, e.url, e.state, e.reason, e.state_since, e.last_accepted_at, e.deleted_until, e.created_at,
                   case when e.old_secret_until > now() then e.old_secret_until end as old_secret_until,
                   array(select account::text from endpoint_accounts where endpoint_id = e.id order by account) as accounts,
                   (select count(*) from deliveries where endpoint_id = e.id and state = 'pending') as pending,
                   (select count(*) from events v join endpoint_accounts a on a.account = v.account
                       where a.endpoint_id = e.id and v.released_at is null) as waiting
               from endpoints e where e.id = any(%s::uuid[]) order by e.id""",
            (list(ids),),
        )
        return await cur.fetchall()


async def describe_one(conn: psycopg.AsyncConnection, id: str) -> dict:
    for endpoint in await describe(conn, [id]):
        return endpoint
    raise Problem(404, "not_found", "no such endpoint")  # deleted since we checked whose it is
# ANCHOR_END: describe


def make_app(
    pool: AsyncConnectionPool,
    ledger: Ledger,
    check_url: Callable[[str], None],  # raises BadAddress with a reason for the customer
    secret: Callable[[str, int], str],  # (endpoint_id, version)
) -> web.Application:
    long_ones = asyncio.Semaphore(2)  # deletes and replays, so that they never hold more than two of the pool's connections
    app = web.Application(middlewares=[problems, need_token], client_max_size=MAX_BODY)

    @contextlib.asynccontextmanager
    async def database(seconds: int = DB_TIME):
        """A connection and a transaction that ends with the block. Never ask the ledger inside: slow answers would use up the pool."""
        async with pool.connection(timeout=DB_TIME) as conn:
            await conn.execute("select set_config('statement_timeout', %s, true)", (f"{seconds}s",))
            yield conn

    # ANCHOR: must_own
    async def must_own(request: web.Request, accounts: Sequence[str], otherwise: Problem) -> None:
        if not await asked(ledger.owns_all(request[TOKEN], accounts)):
            raise otherwise

    async def asked(question):
        """What the ledger answers, or a problem that the customer understands."""
        try:
            return await question
        except Unauthorized:
            raise unauthorized() from None
        except LedgerAway as e:
            log.warning("the ledger is away: %s", e)
            raise Problem(503, "ledger_away", "we can't check whose account this is at the moment", RETRY_AFTER) from None

    async def my_endpoint(request: web.Request) -> str:
        """The id in the path, if the endpoint is the caller's."""
        no_such = Problem(404, "not_found", "no such endpoint")
        if (id := read_uuid(request.match_info["id"])) is None:
            raise no_such
        async with database() as conn:
            cur = await conn.execute("select account::text from endpoint_accounts where endpoint_id = %s limit 1", (id,))
            row = await cur.fetchone()
        # All accounts of an endpoint have one owner, so one is enough. If there's no such endpoint, we ask about an account that nobody
        # has. Otherwise a wrong token, a slow ledger or one that's away would show strangers which endpoints exist.
        await must_own(request, [row[0] if row else str(uuid.uuid4())], no_such)
        return id
    # ANCHOR_END: must_own

    # ANCHOR: create
    async def create(request: web.Request) -> web.Response:
        body = await read_json(request, {"url", "accounts"})
        url, accounts = body.get("url"), read_accounts(body.get("accounts"))
        if not isinstance(url, str):
            raise Problem(400, "invalid_url", "url must be text")
        try:
            check_url(url)
        except BadAddress as e:
            raise Problem(422, "bad_url", str(e)) from None
        # Which account it was isn't said, and neither whether it exists.
        await must_own(request, accounts, Problem(422, "unknown_account", "one of these accounts doesn't exist, or isn't yours"))
        latest = await asked(ledger.each(ledger.latest, request[TOKEN], accounts))
        async with database() as conn:
            # Two requests at once would both count 9 endpoints. So whoever counts an account's endpoints locks it until the commit.
            # The accounts are sorted, so two requests can't wait for each other.
            await conn.execute("select pg_advisory_xact_lock(hashtextextended(a, 0)) from unnest(%s::text[]) a", (accounts,))
            cur = await conn.execute(
                "select 1 from endpoint_accounts where account = any(%s::uuid[]) group by account having count(*) >= %s limit 1",
                (accounts, MAX_ENDPOINTS),
            )
            if await cur.fetchone():
                raise Problem(409, "too_many_endpoints", f"one of these accounts already has {MAX_ENDPOINTS} endpoints")
            cur = await conn.execute("insert into endpoints (url) values (%s) returning id::text, secret_version", (url,))
            id, version = await cur.fetchone()
            await conn.execute("insert into endpoint_accounts select %s::uuid, unnest(%s::uuid[])", (id, accounts))
            await release.begin(conn, latest)
            endpoint = await describe_one(conn, id)
        headers = NO_STORE | {"Location": f"/v1/endpoints/{id}"}
        return answer(endpoint | {"secret": secret(id, version)}, 201, headers)
    # ANCHOR_END: create

    async def list_mine(request: web.Request) -> web.Response:
        if (account := read_uuid(request.query.get("account"))) is None:
            raise Problem(400, "invalid_account", "say whose endpoints you want: ?account=<id>")
        await must_own(request, [account], Problem(404, "not_found", "no such account"))
        async with database() as conn:
            cur = await conn.execute("select endpoint_id::text from endpoint_accounts where account = %s", (account,))
            endpoints = await describe(conn, [id for (id,) in await cur.fetchall()])
        return answer({"endpoints": endpoints})

    async def get(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        async with database() as conn:
            endpoint = await describe_one(conn, id)
        return answer(endpoint)

    async def delete(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        async with database() as conn:
            await lanes.remove(conn, id)
        return web.Response(status=204)

    async def enable(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        async with database() as conn:
            # Someone whose server works again needn't wait for the next ping, which can be hours away. But one ping at a time: the server
            # may not even be theirs.
            cur = await conn.execute(
                "select 1 from endpoints where id = %s and (state = 'disabled' or next_ping_at > now() + interval '1 minute')", (id,)
            )
            if await cur.fetchone():
                await lanes.enable(conn, id)
            endpoint = await describe_one(conn, id)
        return answer(endpoint)

    # ANCHOR: rotate
    async def rotate(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        leaked = (await read_json(request, {"leaked"})).get("leaked", False)
        if not isinstance(leaked, bool):
            raise Problem(400, "invalid_leaked", "leaked must be true or false")
        async with database() as conn:
            # One statement, so of two rotations at once, the second sees what the first did.
            cur = await conn.execute(
                """update endpoints set secret_version = secret_version + 1,
                       old_secret_until = case when not %(leaked)s then now() + interval '24 hours' end
                   where id = %(id)s and (%(leaked)s or old_secret_until is null or old_secret_until <= now())
                   returning secret_version""",
                {"id": id, "leaked": leaked},
            )
            row = await cur.fetchone()
            endpoint = await describe_one(conn, id)
        if row is None:
            until = endpoint["old_secret_until"].astimezone(UTC).isoformat()
            raise Problem(409, "rotated_recently", f"the secret before this one still counts until {until}; if one has leaked, send leaked: true")
        return answer(endpoint | {"secret": secret(id, row[0])}, headers=NO_STORE)
    # ANCHOR_END: rotate

    # ANCHOR: replay
    async def replay(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        since = read_since((await read_json(request, {"since"})).get("since"))
        async with long_ones, database(LONG_DB_TIME) as conn:
            # Each replay is as many calls as there are events, and the server may not be theirs.
            cur = await conn.execute(
                "update endpoints set replayed_at = now() where id = %s and (replayed_at is null or replayed_at < now() - interval '10 minutes')", (id,)
            )
            if cur.rowcount == 0:
                raise Problem(429, "too_soon", "ask for a replay at most every ten minutes", {"Retry-After": "600"})
            await conn.commit()
            count = await lanes.replay_since(conn, id, since)
        return answer({"replayed": count}, 202)

    async def retry(request: web.Request) -> web.Response:
        no_such = Problem(404, "not_found", "no such delivery")
        if not re.fullmatch("[0-9]{1,18}", request.match_info["id"]):
            raise no_such
        id = int(request.match_info["id"])
        async with database() as conn:
            cur = await conn.execute(
                "select account::text from deliveries d join endpoints e on e.id = d.endpoint_id where d.id = %s and deleted_at is null", (id,)
            )
            row = await cur.fetchone()
        await must_own(request, [row[0] if row else str(uuid.uuid4())], no_such)  # asked in any case, as in my_endpoint
        async with database() as conn:
            cur = await conn.execute(
                """select 1 from deliveries d join deliveries r using (endpoint_id, account, entry)
                   where d.id = %s and r.replay and r.state <> 'pending' and r.created_at > now() - interval '10 minutes'""", (id,)
            )
            if await cur.fetchone():
                raise Problem(429, "too_soon", "this event was sent again less than ten minutes ago", {"Retry-After": "600"})
            # An event waits only once at each endpoint. Otherwise a customer could multiply the calls to a server that may not be theirs.
            if not await lanes.replay_one(conn, id):
                if not await (await conn.execute("select 1 from deliveries where id = %s", (id,))).fetchone():
                    raise no_such  # the cleanup was faster
                raise Problem(409, "already_waiting", "this event is already waiting to be sent")
        return answer({"replayed": 1}, 202)
    # ANCHOR_END: replay

    # ANCHOR: deliveries
    async def deliveries(request: web.Request) -> web.Response:
        id = await my_endpoint(request)
        limit = read_number(request, "limit", 50, MAX_PAGE)
        before = read_number(request, "before", 2**63 - 1, 2**63 - 1)
        first_page = "before" not in request.query
        async with database() as conn, conn.cursor(row_factory=dict_row) as cur:
            # Pages go by id, not by position: new deliveries push nothing from one page to the next.
            await cur.execute(
                """select d.id, d.account::text, d.entry, d.state, d.replay, d.created_at, d.first_attempt_at, d.finished_at,
                       d.attempts as attempt_count, v.body as event
                   from deliveries d join events v on v.entry = d.entry
                   where d.endpoint_id = %s and d.id < %s order by d.id desc limit %s""",
                (id, before, limit + 1),
            )
            rows = await cur.fetchall()
            page = {row["id"]: row | {"attempts": []} for row in rows[:limit]}
            await cur.execute(
                """select a.delivery_id, a.at, a.milliseconds, a.status, a.error from unnest(%s::bigint[]) d (id)
                   cross join lateral (select * from attempts where delivery_id = d.id order by id desc limit %s) a order by a.id""",
                (list(page), MAX_ATTEMPTS),
            )
            for attempt in await cur.fetchall():
                page[attempt.pop("delivery_id")]["attempts"].append(attempt)
            waiting = await waiting_events(cur, id) if first_page else []
            await cur.execute(
                "select case when created_at < now() - %s::interval then now() - %s::interval end as kept_since from endpoints where id = %s",
                (KEPT, KEPT, id),
            )
            kept = await cur.fetchone() or {"kept_since": None}
        more = {"next_before": rows[limit - 1]["id"]} if len(rows) > limit else {}
        return answer({"deliveries": list(page.values()), "waiting": waiting} | kept | more)

    async def waiting_events(cur: psycopg.AsyncCursor, endpoint_id: str) -> list[dict]:
        """Events that aren't deliveries yet, because an earlier one of their account is missing. The oldest ones: they say what's stuck."""
        await cur.execute(
            """select v.account::text, v.entry, 'waiting' as state, v.arrived_at,
                   'an earlier event of this account has not reached us yet; this one is sent after it' as reason
               from events v join endpoint_accounts a on a.account = v.account
               where a.endpoint_id = %s and v.released_at is null order by v.entry limit %s""",
            (endpoint_id, MAX_PAGE),
        )
        return await cur.fetchall()
    # ANCHOR_END: deliveries

    async def healthz(request: web.Request) -> web.Response:
        return web.Response(text="ok\n")

    one_scrape = asyncio.Lock()  # anybody may ask for the metrics, so they get one connection between them

    async def metrics(request: web.Request) -> web.Response:
        async with one_scrape:
            values = await lanes.numbers(pool)
            async with database() as conn:
                values["waiting"], _ = await count_waiting(conn)
        lines = [f"# TYPE webhooks_{name} gauge\nwebhooks_{name} {value}\n" for name, value in values.items()]
        return web.Response(text="".join(lines))

    app.router.add_post("/v1/endpoints", create)
    app.router.add_get("/v1/endpoints", list_mine)
    app.router.add_get("/v1/endpoints/{id}", get)
    app.router.add_delete("/v1/endpoints/{id}", delete)
    app.router.add_post("/v1/endpoints/{id}/enable", enable)
    app.router.add_post("/v1/endpoints/{id}/rotate", rotate)
    app.router.add_post("/v1/endpoints/{id}/replay", replay)
    app.router.add_get("/v1/endpoints/{id}/deliveries", deliveries)
    app.router.add_post("/v1/deliveries/{id}/retry", retry)
    app.router.add_get("/healthz", healthz)
    app.router.add_get("/metrics", metrics)
    return app


def main_serve(cfg: Config, args: list[str]) -> None:
    cfg.require("database_url", "ledger_url", "secret_key")
    allowed = address.Allowed(cfg.allow_networks)
    if cfg.allow_networks:
        log.warning("ALLOW_NETWORKS is set: customers may register addresses in %s. Never do this in production", cfg.allow_networks)
    host, port = cfg.addr.rsplit(":", 1)

    async def main():
        pool = await db.connect(cfg.database_url, max_size=10)
        try:
            async with Ledger(cfg.ledger_url) as ledger:
                app = make_app(pool, ledger, allowed.check_url, lambda id, version: sign.secret(cfg.secret_key.encode(), id, version))
                runner = await listen(app, host, int(port))
                log.info("listening on %s", cfg.addr)
                try:
                    await asyncio.Event().wait()  # until Ctrl+C
                finally:
                    await runner.cleanup()
        finally:
            await pool.close()

    db.run(main())
