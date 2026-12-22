"""The HTTP API: documents, searching, and questions answered as a stream."""

from __future__ import annotations

import asyncio
import contextlib
import hmac
import ipaddress
import json
import logging
import uuid
from collections.abc import Awaitable, Callable, Sequence
from dataclasses import asdict
from http import HTTPStatus
from typing import TYPE_CHECKING
from urllib.parse import urlsplit

import psycopg
from aiohttp import web
from psycopg_pool import AsyncConnectionPool

from rag.answer import AnswerError, answer, fit
from rag.gate import Busy, Gate

if TYPE_CHECKING:
    from rag.search import Hit

log = logging.getLogger(__name__)

Search = Callable[[str, str, int], Awaitable[list["Hit"]]]  # (mode, question, k)
AddJob = Callable[[str, int], Awaitable[object]]  # (document_id, attempt)

MAX_TEXT = 1 << 20  # bytes of UTF-8
MAX_BODY = 8 << 20  # JSON escapes can make a 1 MiB text several times longer on the wire
MAX_TITLE = 500  # shortcut: chosen, not measured; raise it if real titles are longer
SEND_TIME = 10.0  # seconds a client may take to accept a piece of the answer
SEARCHES = 5  # at once; half of the pool, so that the other requests always find a connection
QUEUE_WAIT = 2.0  # seconds an upload waits for the job queue at most
MAX_QUESTION = 2000  # shortcut: chosen, not measured; a question is a sentence or two
MAX_K = 20
MODES = ("words", "meaning", "both")
OPEN = ("/healthz", "/metrics")  # need no key: they say nothing about the documents
RETRY_AFTER = "1"  # as the inference engine says: it costs a client little to ask again
API_KEYS = web.AppKey("api_keys", tuple)


class Problem(Exception):
    """An error the client is meant to see, as RFC 9457 problem details, like the Go projects' problem."""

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
        if e.status < 400:
            raise
        allow = {"Allow": e.headers["Allow"]} if "Allow" in e.headers else None
        return Problem(e.status, HTTPStatus(e.status).name.lower(), e.reason, allow).response()
    except ConnectionResetError:  # nobody is there to be told
        raise
    except psycopg.errors.QueryCanceled:
        return Problem(503, "too_slow", "this search takes too long; try fewer words").response()
    except Exception:
        log.exception("%s %r", request.method, request.path)  # the details go to the log only; %r: a path can contain a line break
        return Problem(500, "internal", "something went wrong on our side").response()


# ANCHOR: keys
def check_keys(api_keys: Sequence[str]):
    @web.middleware
    async def keys(request: web.Request, handler) -> web.StreamResponse:
        if api_keys and request.path not in OPEN:
            header = request.headers.get("Authorization", "")
            given = header.removeprefix("Bearer ").encode("utf-8", "surrogateescape") if header.startswith("Bearer ") else b""
            # compare_digest takes as long whatever the first wrong byte is, so timing doesn't reveal how much of a key was right.
            # Every key is compared, for the same reason.
            if not sum(hmac.compare_digest(given, key.encode()) for key in api_keys):
                raise Problem(401, "unauthorized", "send a valid key as Authorization: Bearer <key>", {"WWW-Authenticate": "Bearer"})
        return await handler(request)

    return keys
# ANCHOR_END: keys


def is_local(host: str | None) -> bool:
    try:
        return host == "localhost" or ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


# ANCHOR: own_pages
@web.middleware
async def own_pages(request: web.Request, handler) -> web.StreamResponse:
    """Without keys, "only this machine" isn't enough: any web page can make a browser on this machine send us a request.

    The browser then says where the page is from (Origin). And a page can give its own name our address, but the name stays in Host.
    """
    try:
        origin = request.headers.get("Origin")
        ours = is_local(urlsplit("//" + request.host).hostname) and (origin is None or urlsplit(origin).netloc == request.host)
    except ValueError:
        ours = False
    if not ours:
        raise Problem(403, "foreign_page", "without API keys, only programs and pages on this machine may ask")
    return await handler(request)
# ANCHOR_END: own_pages


# ANCHOR: check_listen
def check_listen(host: str, api_keys: Sequence[str]) -> None:
    """Without keys, anybody who can reach us could read every document. So then only this machine may."""
    if not api_keys and not is_local(host):
        raise ValueError(f"no API keys are configured, so it may listen only on 127.0.0.1, ::1 or localhost, not {host!r}")
# ANCHOR_END: check_listen


# ANCHOR: listen
async def listen(app: web.Application, host: str, port: int) -> web.AppRunner:
    """Starts serving. Port 0 picks a free one: see runner.addresses."""
    check_listen(host, app[API_KEYS])
    # handler_cancellation: when a client hangs up, its handler is cancelled. Without it, a question waiting in line would keep its
    # place, and a streaming one would keep the model busy, until they next tried to write.
    runner = web.AppRunner(app, handler_cancellation=True)
    await runner.setup()
    await web.TCPSite(runner, host, port).start()
    return runner
# ANCHOR_END: listen


async def read_json(request: web.Request) -> dict:
    try:
        body = await request.json()
    except ValueError:  # not JSON, or not UTF-8
        raise Problem(400, "invalid_json", "the body isn't valid JSON") from None
    if not isinstance(body, dict):
        raise Problem(400, "invalid_json", "the body must be a JSON object")
    for value in body.values():
        # JSON can carry a NUL, which Postgres text can't hold, and half a surrogate pair, which isn't a character at all.
        if isinstance(value, str) and ("\0" in value or any("\ud800" <= c <= "\udfff" for c in value)):
            raise Problem(400, "invalid_text", "text may not contain NUL or unpaired surrogates")
    return body


def read_query(body: dict) -> tuple[str, str, int]:
    question, mode, k = body.get("question"), body.get("mode", "both"), body.get("k", 5)
    if not isinstance(question, str) or not question.strip() or len(question) > MAX_QUESTION:
        raise Problem(400, "invalid_question", f"question must be text, 1 to {MAX_QUESTION} characters")
    if mode not in MODES:
        raise Problem(400, "invalid_mode", "mode must be words, meaning or both")
    if type(k) is not int or not 1 <= k <= MAX_K:  # type(): true is an int in Python
        raise Problem(400, "invalid_k", f"k must be a whole number from 1 to {MAX_K}")
    return question, mode, k


def document_id(request: web.Request) -> uuid.UUID:
    try:
        return uuid.UUID(request.match_info["id"])
    except ValueError:
        raise Problem(404, "not_found", "no such document") from None


# ANCHOR: send
async def send(request: web.Request, resp: web.StreamResponse, event: str, data: dict) -> None:
    try:
        async with asyncio.timeout(SEND_TIME):
            await resp.write(f"event: {event}\ndata: {json.dumps(data)}\n\n".encode())
    except TimeoutError:
        # The client is there and doesn't read. Without this, it could keep its place and the model for as long as it likes.
        if request.transport is not None:
            request.transport.abort()
        raise ConnectionResetError("the client stopped reading") from None
# ANCHOR_END: send


def make_app(
    pool: AsyncConnectionPool,
    search: Search,
    add_job: AddJob,
    llm_url: str,
    api_keys: Sequence[str],
    first_word: float,
    total: float,
    gate: Gate | None = None,
) -> web.Application:
    if not all(api_keys):
        raise ValueError("an API key can't be empty")
    gate = gate or Gate()
    counts = {"questions": 0, "answer_errors": 0}
    app = web.Application(middlewares=[problems, check_keys(api_keys) if api_keys else own_pages], client_max_size=MAX_BODY)
    app[API_KEYS] = tuple(api_keys)

    searches = asyncio.Semaphore(SEARCHES)

    async def find(mode: str, question: str, k: int) -> list[Hit]:
        async with searches:
            return await search(mode, question, k)

    async def enqueue(id: str, attempt: int) -> None:
        try:
            async with asyncio.timeout(QUEUE_WAIT):
                await add_job(id, attempt)
        except Exception:
            log.exception("adding the job for document %s; the check will add it later", id)

    # ANCHOR: add_document
    async def add_document(request: web.Request) -> web.Response:
        body = await read_json(request)
        title, text = body.get("title"), body.get("text")
        if not isinstance(title, str) or not title.strip() or len(title) > MAX_TITLE:
            raise Problem(400, "invalid_title", f"title must be text, 1 to {MAX_TITLE} characters")
        if not isinstance(text, str) or not text.strip():
            raise Problem(400, "invalid_text", "text must be text, and not empty")
        if len(text.encode()) > MAX_TEXT:
            raise Problem(413, "text_too_large", "text may be at most 1 MiB")
        async with pool.connection() as conn:  # commits when the block ends
            cur = await conn.execute("insert into documents (title, text) values (%s, %s) returning id, state, attempt", (title, text))
            id, state, attempt = await cur.fetchone()
        # After the commit: a worker that took the job at once must find the document. If adding fails or takes too long, the check
        # that runs every minute adds it, so the document is saved either way and the answer is the same.
        await enqueue(str(id), attempt)
        return web.json_response({"id": str(id), "state": state}, status=201, headers={"Location": f"/v1/documents/{id}"})
    # ANCHOR_END: add_document

    async def get_document(request: web.Request) -> web.Response:
        async with pool.connection() as conn:
            cur = await conn.execute(
                "select id, title, state, attempt, error, created_at from documents where id = %s", (document_id(request),)
            )
            row = await cur.fetchone()
        if row is None:
            raise Problem(404, "not_found", "no such document")
        id, title, state, attempt, error, created_at = row
        return web.json_response(
            {"id": str(id), "title": title, "state": state, "attempt": attempt, "error": error, "created_at": created_at.isoformat()}
        )

    async def delete_document(request: web.Request) -> web.Response:
        async with pool.connection() as conn:  # its passages go with it: on delete cascade
            cur = await conn.execute("delete from documents where id = %s", (document_id(request),))
        if cur.rowcount == 0:
            raise Problem(404, "not_found", "no such document")
        return web.Response(status=204)

    async def retry_document(request: web.Request) -> web.Response:
        id = document_id(request)
        async with pool.connection() as conn:
            # A new attempt number makes a new unique_key, so the queue takes it as a new job rather than the dead one.
            cur = await conn.execute(
                "update documents set state = 'waiting', attempt = attempt + 1, error = null"
                " where id = %s and state = 'failed' returning attempt",
                (id,),
            )
            row = await cur.fetchone()
            if row is None:
                found = await (await conn.execute("select state from documents where id = %s", (id,))).fetchone()
        if row is None:
            if found is None:
                raise Problem(404, "not_found", "no such document")
            raise Problem(409, "not_failed", f"only a failed document can be retried; this one is {found[0]}")
        await enqueue(str(id), row[0])
        return web.json_response({"id": str(id), "state": "waiting", "attempt": row[0]}, status=202)

    async def search_route(request: web.Request) -> web.Response:
        # Not behind the gate: finding passages doesn't wait for the model.
        question, mode, k = read_query(await read_json(request))
        hits = await find(mode, question, k)
        return web.json_response({"hits": [asdict(h) for h in hits]})

    # ANCHOR: questions
    # ANCHOR: ask
    async def ask(request: web.Request) -> web.StreamResponse:
        question, mode, k = read_query(await read_json(request))
        counts["questions"] += 1
        try:
            async with gate.place():
                return await stream_answer(request, question, mode, k)
        except Busy:
            raise Problem(429, "busy", "too many questions are waiting; ask again later", {"Retry-After": RETRY_AFTER}) from None
    # ANCHOR_END: ask

    # ANCHOR: stream_answer
    async def stream_answer(request: web.Request, question: str, mode: str, k: int) -> web.StreamResponse:
        hits = fit(await find(mode, question, k))
        resp = web.StreamResponse(headers={"Content-Type": "text/event-stream", "Cache-Control": "no-cache"})
        await resp.prepare(request)  # from here on the status is 200: errors go in the stream
        await send(request, resp, "sources", {"passages": [{"n": n, **asdict(h)} for n, h in enumerate(hits, 1)]})
        try:
            if not hits:
                await send(request, resp, "token", {"text": "I don't know."})  # nothing to quote: no need to ask the model
            else:
                # aclosing: if the client hangs up, we're cancelled here, and closing the stream closes the request to the model.
                async with contextlib.aclosing(answer(llm_url, question, hits, first_word, total)) as tokens:
                    async for text in tokens:
                        await send(request, resp, "token", {"text": text})
            await send(request, resp, "done", {})
        except AnswerError as e:
            counts["answer_errors"] += 1
            await send(request, resp, "error", {"detail": str(e)})
        return resp
    # ANCHOR_END: stream_answer

    # ANCHOR_END: questions

    async def healthz(request: web.Request) -> web.Response:
        # Answers whatever the model is doing: it's only asked for a question with a place at the gate.
        return web.Response(text="ok\n")

    async def metrics(request: web.Request) -> web.Response:
        lines = []
        for name, kind, help, value in [
            ("rag_questions_total", "counter", "Questions received.", counts["questions"]),
            ("rag_questions_refused_total", "counter", "Questions refused with 429: no place to wait.", gate.refused),
            ("rag_questions_running", "gauge", "Questions being answered now.", gate.running),
            ("rag_questions_waiting", "gauge", "Questions waiting for a place.", gate.waiting),
            ("rag_answer_errors_total", "counter", "Answers that ended with an error event.", counts["answer_errors"]),
        ]:
            lines.append(f"# HELP {name} {help}\n# TYPE {name} {kind}\n{name} {value}\n")
        return web.Response(text="".join(lines), content_type="text/plain")

    app.router.add_post("/v1/documents", add_document)
    app.router.add_get("/v1/documents/{id}", get_document)
    app.router.add_delete("/v1/documents/{id}", delete_document)
    app.router.add_post("/v1/documents/{id}/retry", retry_document)
    app.router.add_post("/v1/search", search_route)
    app.router.add_post("/v1/questions", ask)
    app.router.add_get("/healthz", healthz)
    app.router.add_get("/metrics", metrics)
    return app
