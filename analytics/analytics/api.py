"""The HTTP API: operators ask about the ledger's money."""

import asyncio
import hmac
import logging
import re
import zoneinfo
from collections.abc import Callable
from datetime import UTC, datetime, timedelta, tzinfo
from http import HTTPStatus
from pathlib import Path

from aiohttp import web
from aiohttp.http_exceptions import HttpProcessingError

from analytics import files, questions, windows
from analytics.config import Config

log = logging.getLogger(__name__)

MAX_WINDOWS = 1500
MAX_QUESTIONS = 4  # at once
MAX_SECONDS = 10  # for one question
STEPS = {"minute": 60, "hour": 3600, "day": 86400}  # seconds
ZONES = zoneinfo.available_timezones()
OPEN = ("/healthz", "/metrics")  # need no password: they say nothing about anybody's money
RETRY_AFTER = {"Retry-After": "1"}
EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
MONEY = {"moved", "deposited", "min", "median", "p90", "p99", "max", "sent", "received"}


class Problem(Exception):
    """An error the client is meant to see, as RFC 9457 problem details, like the other projects' problem."""

    def __init__(self, status: int, code: str, detail: str, headers: dict | None = None):
        super().__init__(detail)
        self.status, self.code, self.detail, self.headers = status, code, detail, headers

    def response(self) -> web.Response:
        body = {"type": "about:blank", "title": HTTPStatus(self.status).phrase, "status": self.status, "code": self.code}
        body["detail"] = self.detail
        return web.json_response(body, status=self.status, headers=self.headers, content_type="application/problem+json")


# ANCHOR: problems
@web.middleware
async def problems(request: web.Request, handler) -> web.StreamResponse:
    try:
        return await handler(request)
    except Problem as p:
        return p.response()
    except web.HTTPException as e:  # aiohttp's own: no such route
        allow = {"Allow": e.headers["Allow"]} if "Allow" in e.headers else None
        return Problem(e.status, HTTPStatus(e.status).name.lower(), e.reason, allow).response()
    except ConnectionResetError:  # nobody is there to be told
        raise
    except files.TooSlow:
        return Problem(503, "too_slow", f"this took longer than {MAX_SECONDS} seconds; ask for a shorter time").response()
    except questions.TooMuch:
        return Problem(422, "too_much", "there are too many transfers in this time to sort them; ask for a shorter one").response()
    except (files.Damaged, FileNotFoundError) as e:  # a file that the manifest names must be there
        log.error("%s %r: damaged: %s", request.method, request.path_qs, e)
        return Problem(500, "damaged", "a file is damaged, so there's no answer that could be trusted; the log says which one").response()
    except PermissionError as e:  # on Windows, while a file is being replaced or deleted. files.py has tried again already
        log.warning("%s %r: refused: %s", request.method, request.path_qs, e)
        return Problem(503, "unavailable", "try again shortly", RETRY_AFTER).response()
    except Exception:
        log.exception("%s %r", request.method, request.path_qs)  # the details go to the log only; %r: it can contain a line break
        return Problem(500, "internal", "something went wrong on our side").response()
# ANCHOR_END: problems


# ANCHOR: need_password
def need_password(password: str):
    """Every route needs the password, so that a new one can't forget it. Without a password, we only listen on this machine."""
    want = b"Bearer " + password.encode("utf-8", "surrogateescape")

    @web.middleware
    async def check(request: web.Request, handler) -> web.StreamResponse:
        # aiohttp made text of the header's bytes in this way, so this gives back exactly what was sent.
        got = request.headers.get("Authorization", "").encode("utf-8", "surrogateescape")
        if password and request.path not in OPEN and not hmac.compare_digest(got, want):
            raise Problem(401, "unauthorized", "send the password as Authorization: Bearer <password>", {"WWW-Authenticate": "Bearer"})
        return await handler(request)

    return check
# ANCHOR_END: need_password


def quiet(record: logging.LogRecord) -> bool:
    """aiohttp logs a request that it can't parse together with the line it didn't like, and that can be the one with the password."""
    if record.exc_info and isinstance(record.exc_info[1], HttpProcessingError):
        record.exc_info = None
    return True


async def listen(app: web.Application, host: str, port: int) -> web.AppRunner:
    """Starts serving. Port 0 picks a free one: see runner.addresses."""
    logging.getLogger("aiohttp.server").addFilter(quiet)
    # No handler_cancellation: when a client hangs up, its question's thread goes on, so its handler must too. It holds the place.
    runner = web.AppRunner(app)
    await runner.setup()
    await web.TCPSite(runner, host, port).start()
    return runner


# ANCHOR: parameters
def read_query(request: web.Request, required: set[str], optional: dict[str, str] | None = None) -> dict[str, str]:
    """The parameters, with defaults for the optional ones. A misspelled or repeated one must not pass for an answer to something else."""
    optional = optional or {}
    names, given = required | optional.keys(), set(request.query)
    if not given <= names:
        raise Problem(400, "unknown_parameter", "this route knows only the parameters: " + (", ".join(sorted(names)) or "none"))
    if len(request.query) > len(given):
        raise Problem(400, "repeated_parameter", "give each parameter only once")
    if missing := required - given:
        raise Problem(400, "missing_parameter", "these parameters are missing: " + ", ".join(sorted(missing)))
    return optional | dict(request.query)


def read_time(name: str, text: str) -> int:
    """Microseconds since 1970. Python alone would also take weeks, and minutes above 59, and silently cut off a seventh digit."""
    try:
        if re.fullmatch(r"[0-9-]{10}T[0-9:]{8}(\.[0-9]{1,6})?(Z|[+-][0-9]{2}:[0-5][0-9])", text):
            time = datetime.fromisoformat(text).astimezone(UTC)
            if 2 <= time.year <= 9998:  # leaves room for every zone, and for the end of the last day
                return (time - EPOCH) // timedelta(microseconds=1)
    except (ValueError, OverflowError):
        pass
    hint = "; write a + in an address as %2B" if " " in text else ""
    raise Problem(400, "invalid_" + name, f"{name} must be a time with its zone, like 2026-01-31T09:00:00Z, in the years 2 to 9998{hint}")


def read_range(query: dict[str, str]) -> tuple[str, int, int]:
    if not re.fullmatch("[A-Z]{3}", query["currency"]):
        raise Problem(400, "invalid_currency", "currency must be three capital letters, like INR")
    start, end = read_time("from", query["from"]), read_time("to", query["to"])
    if start >= end:
        raise Problem(400, "invalid_range", "from must be before to")
    return query["currency"], start, end


def read_zone(name: str) -> zoneinfo.ZoneInfo:
    # ZoneInfo opens a file with the name that it's given. So only names that we know get there.
    if name not in ZONES:
        raise Problem(400, "invalid_tz", "tz must be the name of a time zone, like Asia/Kolkata")
    return zoneinfo.ZoneInfo(name)


def read_edges(start: int, end: int, step: str, zone: zoneinfo.ZoneInfo) -> list[int]:
    # Where clocks change, only the list knows how many windows there are. But first, a rough look keeps it from getting huge.
    if end - start <= 2 * MAX_WINDOWS * STEPS[step] * 1_000_000:
        edges = windows.edges(start, end, step, zone)
        if len(edges) - 1 <= MAX_WINDOWS:
            return edges
    raise Problem(400, "too_many_windows", f"that's more than {MAX_WINDOWS} windows; ask for a shorter time or a longer step")
# ANCHOR_END: parameters


def show_time(microseconds: int | None, zone: tzinfo = UTC) -> str | None:
    if microseconds is None:
        return None
    time = (EPOCH + timedelta(microseconds=microseconds)).astimezone(zone)
    if time.utcoffset() % timedelta(minutes=1):  # before standard time, zones had seconds, which RFC 3339 can't write
        time = time.astimezone(UTC)
    return time.isoformat()


def show_money(row: dict) -> dict:
    """Money as text: many JSON readers lose digits above 2^53."""
    return {name: str(value) if name in MONEY and value is not None else value for name, value in row.items()}


def summary(s: files.Snapshot) -> dict:
    m = s.manifest
    days = sorted({f["day"] for f in m["files"]})
    return {
        "version": s.version,
        "complete_until": s.complete_until,
        "files": len(m["files"]),
        "rows": sum(f["rows"] for f in m["files"]),
        "bytes": sum(f["bytes"] for f in m["files"]),
        "holes": sum(h["count"] for h in m["holes"]),
        "losses": len(m["losses"]),
        "late": s.late,
        "days": {"count": len(days), "first": days[0] if days else None, "last": days[-1] if days else None},
    }


def make_app(folder: Path, password: str) -> web.Application:
    app = web.Application(middlewares=[problems, need_password(password)])
    places = asyncio.Semaphore(MAX_QUESTIONS)
    # Anybody may ask for the metrics. So reading the manifest for them and for the status takes one thread between them. With the
    # questions, that's five, and to_thread has at least five.
    one_look = asyncio.Lock()

    def must_have_begun() -> None:
        if not any(folder.glob("manifest-*.json")):
            raise Problem(503, "nothing_yet", "nothing has been taken in yet", RETRY_AFTER)

    # ANCHOR: ask
    async def ask(question: Callable[[files.Snapshot], object], start: int, end: int) -> dict:
        """Runs a question in a thread. All parts of the answer come from the same snapshot."""

        def everything(s: files.Snapshot) -> dict:
            missing = [m | {"from": show_time(m["from"]), "to": show_time(m["to"])} for m in s.missing(start, end)]
            return {"result": question(s), "version": s.version, "complete_until": show_time(s.complete_until), "missing": missing}

        def work() -> dict:
            must_have_begun()
            return files.ask(folder, everything, seconds=MAX_SECONDS)

        if places.locked():  # waiting would only make a queue of clients that have given up
            raise Problem(503, "busy", f"{MAX_QUESTIONS} questions are being answered already; try again shortly", RETRY_AFTER)
        async with places:
            return await asyncio.to_thread(work)
    # ANCHOR_END: ask

    async def look() -> dict:
        def work() -> dict:
            must_have_begun()
            return summary(files.load(folder))

        async with one_look:
            return await asyncio.to_thread(work)

    # ANCHOR: routes
    async def flow(request: web.Request) -> web.Response:
        query = read_query(request, {"currency", "from", "to", "step"}, {"tz": "UTC"})
        currency, start, end = read_range(query)
        step, zone = query["step"], read_zone(query["tz"])
        if step not in STEPS:
            raise Problem(400, "invalid_step", "step must be minute, hour or day")
        # The edges are found in the question's thread too: for 1,500 days, that would keep all others waiting.
        answer = await ask(lambda s: questions.flow(s, currency, read_edges(start, end, step, zone)), start, end)
        answer["result"] = [show_money(row) | {"start": show_time(row["start"], zone)} for row in answer["result"]]
        return web.json_response(answer)

    async def sizes(request: web.Request) -> web.Response:
        currency, start, end = read_range(read_query(request, {"currency", "from", "to"}))
        answer = await ask(lambda s: questions.sizes(s, currency, start, end), start, end)
        return web.json_response(answer | {"result": show_money(answer["result"])})

    async def busiest(request: web.Request) -> web.Response:
        query = read_query(request, {"currency", "from", "to", "by"}, {"limit": "10"})
        currency, start, end = read_range(query)
        by, limit = query["by"], query["limit"]
        if by not in ("transfers", "sent", "received"):
            raise Problem(400, "invalid_by", "by must be transfers, sent or received")
        if not re.fullmatch("[0-9]{1,3}", limit) or not 1 <= int(limit) <= 100:
            raise Problem(400, "invalid_limit", "limit must be a whole number from 1 to 100")
        answer = await ask(lambda s: questions.busiest(s, currency, start, end, by, int(limit)), start, end)
        return web.json_response(answer | {"result": [show_money(row) for row in answer["result"]]})
    # ANCHOR_END: routes

    async def status(request: web.Request) -> web.Response:
        read_query(request, set())
        now = await look()
        return web.json_response(now | {"complete_until": show_time(now["complete_until"])})

    async def healthz(request: web.Request) -> web.Response:
        return web.Response(text="ok\n")

    async def metrics(request: web.Request) -> web.Response:
        values = await look()
        del values["days"]
        if (until := values.pop("complete_until")) is not None:
            values["complete_until_seconds"] = until / 1e6
        lines = [f"# TYPE analytics_{name} gauge\nanalytics_{name} {value}\n" for name, value in values.items()]
        return web.Response(text="".join(lines))

    app.router.add_get("/v1/flow", flow)
    app.router.add_get("/v1/sizes", sizes)
    app.router.add_get("/v1/busiest", busiest)
    app.router.add_get("/v1/status", status)
    app.router.add_get("/healthz", healthz)
    app.router.add_get("/metrics", metrics)
    return app


def main_serve(cfg: Config) -> None:
    host, port = cfg.address()

    async def main():
        runner = await listen(make_app(Path(cfg.analytics_dir), cfg.analytics_password), host, port)
        log.info("listening on %s", cfg.listen)
        try:
            await asyncio.Event().wait()  # until Ctrl+C
        finally:
            await runner.cleanup()

    asyncio.run(main())
