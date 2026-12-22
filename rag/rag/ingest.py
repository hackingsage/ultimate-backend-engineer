"""Reading in: the worker that turns a waiting document into passages with numbers, and the check that re-adds lost jobs.

A job can run twice, or stop anywhere because its worker was killed. Every step here can be repeated: passages that are there already
are left alone, and only passages without numbers get them.
"""

import asyncio
import logging
import random
from datetime import timedelta
from typing import TYPE_CHECKING
from uuid import UUID

import psycopg
from psycopg_pool import AsyncConnectionPool

from rag import chunk
from rag.queue import LeaseLost, QueueClient, QueueError

if TYPE_CHECKING:  # rag.embed loads onnxruntime, which the API needn't wait for when it only adds jobs
    from rag.embed import Embedder

log = logging.getLogger("rag.ingest")

KIND = "rag.ingest"
BATCH = 32  # passages per call to the model


# ANCHOR: add_job
async def add_job(queue: QueueClient, document_id: UUID | str, attempt: int) -> dict:
    """Asks the queue to read a document in. Safe to repeat: the same key and payload give back the job already there.

    Call it after the document is committed: a job for a document that isn't there yet would find nothing, and be done.
    """
    return await queue.add(KIND, {"document": str(document_id), "attempt": attempt}, f"{document_id}:{attempt}")
# ANCHOR_END: add_job


# ANCHOR: read_in
async def read_in(pool: AsyncConnectionPool, embedder: "Embedder", document_id: str, attempt: int) -> int:
    """Reads one document in, or finishes reading it in. Returns for how many passages it computed numbers."""
    async with pool.connection() as conn:
        row = await (await conn.execute("select text, state, attempt from documents where id = %s", (document_id,))).fetchone()
    if row is None:
        return 0  # deleted
    text, state, current = row
    if state != "waiting" or current != attempt:
        return 0  # already done, or failed, or this job is for an older attempt
    # The same text always gives the same passages, so a second run saves nothing new.
    # shortcut: a new version of split between two runs would mix passages; delete a document's passages when you change split
    if not await save_passages(pool, document_id, chunk.split(text)):
        return 0

    computed = 0
    while True:
        async with pool.connection() as conn:
            rows = await (
                await conn.execute(
                    "select id, heading, text from passages where document_id = %s and embedding is null order by position limit %s",
                    (document_id, BATCH),
                )
            ).fetchall()
        if not rows:
            break
        # The model takes a while and needs no database: run it beside the event loop, which renews the lease meanwhile.
        vectors = await asyncio.to_thread(embedder.embed, [f"{heading}\n\n{text}" for _, heading, text in rows])
        async with pool.connection() as conn, conn.cursor() as cur:
            await cur.executemany(
                "update passages set embedding = %s where id = %s", [(v.tolist(), id) for (id, _, _), v in zip(rows, vectors)]
            )
        computed += len(rows)

    async with pool.connection() as conn:
        # Only now do its passages appear in answers. A deleted document, or one with a newer attempt, stays as it is.
        await conn.execute(
            """update documents set state = 'ready' where id = %s and state = 'waiting' and attempt = %s
                and not exists (select 1 from passages where document_id = %s and embedding is null)""",
            (document_id, attempt, document_id),
        )
    return computed


# ANCHOR_END: read_in


# ANCHOR: save_passages
async def save_passages(pool: AsyncConnectionPool, document_id: str, passages: list[chunk.Passage]) -> bool:
    """Saves the passages, all or none. Those saved by an earlier run stay. False if the document was deleted meanwhile."""
    try:
        async with pool.connection() as conn, conn.cursor() as cur:
            await cur.executemany(
                """insert into passages (document_id, position, heading, text) values (%s, %s, %s, %s)
                    on conflict (document_id, position) do nothing""",
                [(document_id, p.position, p.heading, p.text) for p in passages],
            )
    except psycopg.errors.ForeignKeyViolation:
        return False
    return True


# ANCHOR_END: save_passages


class Worker:
    """Takes rag.ingest jobs one at a time. computed counts the passages it gave numbers to, so tests can see none was done twice."""

    def __init__(self, pool: AsyncConnectionPool, queue: QueueClient, embedder: "Embedder"):
        self.pool, self.queue, self.embedder = pool, queue, embedder
        self.computed = 0

    # ANCHOR: work
    async def run(self) -> None:
        """Works until cancelled."""
        while True:
            try:
                leases = await self.queue.lease(max=1, wait_seconds=20)
            except QueueError as e:
                log.error("can't get jobs: %s", e)
                await asyncio.sleep(0.5 + random.random())  # not all workers back at the same moment
                continue
            for lease in leases:
                await self.do(lease)

    async def do(self, lease: dict) -> None:
        job, token = lease["job"], lease["token"]
        payload = job["payload"]
        if not isinstance(payload, dict) or not isinstance(payload.get("document"), str) or not isinstance(payload.get("attempt"), int):
            await self.report(self.queue.fail(token, f"not a rag.ingest payload: {payload!r}", for_good=True))
            return
        work = asyncio.create_task(read_in(self.pool, self.embedder, payload["document"], payload["attempt"]))
        keeper = asyncio.create_task(keep_lease(self.queue, token, lease["lease_seconds"]))
        try:
            await asyncio.wait([work, keeper], return_when=asyncio.FIRST_COMPLETED)
        finally:
            keeper.cancel()
            lost = not work.done()
            work.cancel()  # nothing happens if it has finished
            # Cancelling only asks. Wait until both have ended, so that nobody closes the database under a query of ours.
            await asyncio.gather(work, keeper, return_exceptions=True)
        if lost:  # the lease is gone: somebody else may have the job now
            log.warning("job %s: lost the lease, stopped", job["id"])
            return
        try:
            self.computed += work.result()
        except Exception as e:  # the database or the model failed; the queue tries again later
            log.exception("job %s failed", job["id"])
            await self.report(self.queue.fail(token, f"{type(e).__name__}: {e}"))
            return
        # Only after the work is saved: a job reported done before that could be lost with the work.
        await self.report(self.queue.complete(token))

    # ANCHOR_END: work

    async def report(self, call) -> None:
        try:
            await call
        except QueueError as e:  # the job comes back when its lease runs out, and finds the work done
            log.error("not reported, so the job may run again: %s", e)


# ANCHOR: keep_lease
async def keep_lease(queue: QueueClient, token: str, seconds: float) -> None:
    """Renews the lease every third of its length. Returns when it is lost, or about to run out without a renewal."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + seconds * 5 / 6  # the last sixth is a margin for delays we can't see
    wait = seconds / 3
    while True:
        await asyncio.sleep(min(wait, deadline - loop.time()))
        if loop.time() >= deadline:
            return
        sent = loop.time()  # the queue counts from some moment after this
        try:
            async with asyncio.timeout(seconds / 3):
                seconds = await queue.renew(token)
            deadline, wait = sent + seconds * 5 / 6, seconds / 3
        except LeaseLost:
            return
        except (QueueError, TimeoutError) as e:
            log.warning("can't renew yet: %s", e)
            wait = seconds / 20


# ANCHOR_END: keep_lease


# ANCHOR: check
async def check(pool: AsyncConnectionPool, queue: QueueClient, waited: timedelta = timedelta(minutes=1)) -> None:
    """Adds the job again for documents that have waited too long, with the same key and payload.

    The queue answers with the job it has, or adds it if it never arrived. A dead job makes its document failed.
    """
    async with pool.connection() as conn:
        rows = await (
            await conn.execute("select id, attempt from documents where state = 'waiting' and created_at < now() - %s", (waited,))
        ).fetchall()
    for document_id, attempt in rows:
        try:
            job = await add_job(queue, document_id, attempt)
        except QueueError as e:
            log.error("document %s: can't add its job: %s", document_id, e)
            continue
        if job["state"] == "dead":
            async with pool.connection() as conn:
                await conn.execute(
                    "update documents set state = 'failed', error = %s where id = %s and state = 'waiting' and attempt = %s",
                    (job.get("last_error") or "the job died", document_id, attempt),
                )


# ANCHOR_END: check


async def check_every_minute(pool: AsyncConnectionPool, queue: QueueClient) -> None:
    while True:
        try:
            await check(pool, queue)
        except psycopg.Error as e:
            log.error("check failed: %s", e)
        await asyncio.sleep(60)
