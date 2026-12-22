"""python -m rag <command>. Each command is a function below, and one line in COMMANDS."""

import asyncio
import io
import logging
import os
import secrets
import socket
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

from rag import db, ingest
from rag.config import Config
from rag.queue import QueueClient


ANSWER_TIME = 120.0  # seconds for the rest of an answer, after the longest wait for its first word


def migrate(cfg: Config, args: list[str]) -> None:
    cfg.require("database_url")

    async def main():
        pool = await db.connect(cfg.database_url, max_size=1)
        try:
            for name in await db.migrate(pool):
                print("applied", name)
        finally:
            await pool.close()

    db.run(main())


def embedder(cfg: Config):
    from rag import embed  # loads onnxruntime: only for the commands that need it

    return embed.FakeEmbedder() if cfg.embedder == "fake" else embed.OnnxEmbedder(cfg.model_dir)


# ANCHOR: work
def work(cfg: Config, args: list[str]) -> None:
    """Reads documents in, and every minute re-adds the jobs of documents that waited too long."""
    cfg.require("database_url", "queue_url", "queue_producer_token", "queue_worker_token")
    model = embedder(cfg)

    async def main():
        pool = await db.connect(cfg.database_url, max_size=2)
        name = f"{socket.gethostname()[:80]}-{os.getpid()}"
        try:
            async with QueueClient(cfg.queue_url, cfg.queue_producer_token, cfg.queue_worker_token, worker=name) as queue:
                logging.info("working as %s", name)
                await asyncio.gather(ingest.Worker(pool, queue, model).run(), ingest.check_every_minute(pool, queue))
        finally:
            await pool.close()

    db.run(main())
# ANCHOR_END: work


def model_download(cfg: Config, args: list[str]) -> None:
    """Downloads the embedding model once, and checks it. About 90 MB."""
    from rag import embed

    embed.download(cfg.model_dir)
    print("the model is in", cfg.model_dir)


def serve(cfg: Config, args: list[str]) -> None:
    cfg.require("database_url", "queue_url", "queue_producer_token")
    from aiohttp import web

    from rag import api, search

    model = embedder(cfg)
    host, port = cfg.addr.rsplit(":", 1)

    async def main():
        pool = await db.connect(cfg.database_url, max_size=10)
        index = search.VectorIndex(model.dims)
        try:
            async with QueueClient(cfg.queue_url, cfg.queue_producer_token, "") as queue:
                app = api.make_app(
                    pool,
                    search=lambda mode, question, k: search.search(pool, index, model, mode, question, k),
                    add_job=lambda document_id, attempt: ingest.add_job(queue, document_id, attempt),
                    llm_url=cfg.llm_url, api_keys=cfg.api_keys, first_word=cfg.first_word,
                    total=cfg.first_word + ANSWER_TIME,
                )
                runner = await api.listen(app, host, int(port))
                logging.info("listening on %s", cfg.addr)
                try:
                    await asyncio.Event().wait()  # until Ctrl+C
                finally:
                    await runner.cleanup()
        finally:
            await pool.close()

    db.run(main())


BOOK_PARTS = ("start", "api", "queue", "gateway", "cache", "broker")  # the parts the questions are about


def book_at(commit: str, repo: Path) -> list[tuple[str, str]]:
    """Every chapter of the book as it was at a commit, with its code filled in: what the test questions were written against."""
    from rag.expand import expand

    archive = subprocess.run(["git", "-C", str(repo), "archive", "--format=tar", commit], capture_output=True, check=True).stdout
    with tempfile.TemporaryDirectory() as tmp:
        with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
            tar.extractall(tmp, filter="data")
        src = Path(tmp) / "book" / "src"
        return [(f.relative_to(src).as_posix(), expand(f, Path(tmp)))
                for part in BOOK_PARTS for f in sorted((src / part).glob("*.md"))]


def eval_(cfg: Config, args: list[str]) -> None:
    """Measures finding: reads the book in at the questions' commit, into a schema of its own, and asks every question in every mode."""
    cfg.require("database_url")
    import json

    from rag import evals

    questions = R / "evals" / "questions.json"
    commit = json.loads(questions.read_text(encoding="utf-8"))["book_commit"]
    documents = book_at(commit, R.parent)
    model = embedder(cfg)
    schema = "eval_" + secrets.token_hex(6)

    async def main():
        import psycopg

        async with await psycopg.AsyncConnection.connect(cfg.database_url, autocommit=True) as conn:
            await conn.execute(f"create schema {schema}")
        sep = "&" if "?" in cfg.database_url else "?"
        pool = await db.connect(f"{cfg.database_url}{sep}options=-csearch_path%3D{schema}", max_size=2)
        try:
            await db.migrate(pool)
            await evals.run(pool, model, questions, documents, out=R / "evals" / "results.json")
        finally:
            await pool.close()
            async with await psycopg.AsyncConnection.connect(cfg.database_url, autocommit=True) as conn:
                await conn.execute(f"drop schema {schema} cascade")

    db.run(main())


def eval_answers(cfg: Config, args: list[str]) -> None:
    """Measures answers with the real model at LLM_URL: every question, one after the other. Slow: minutes, not seconds."""
    cfg.require("database_url")
    import json

    from rag import evals

    # "eval answers practice" is for trying out prompts. The test set is asked once, when the prompt is chosen.
    name = "practice" if args == ["practice"] else "questions"
    questions_path = R / "evals" / f"{name}.json"
    questions = json.loads(questions_path.read_text(encoding="utf-8"))
    documents = book_at(questions["book_commit"], R.parent)
    model = embedder(cfg)
    schema = "eval_" + secrets.token_hex(6)

    async def main():
        import psycopg

        async with await psycopg.AsyncConnection.connect(cfg.database_url, autocommit=True) as conn:
            await conn.execute(f"create schema {schema}")
        sep = "&" if "?" in cfg.database_url else "?"
        pool = await db.connect(f"{cfg.database_url}{sep}options=-csearch_path%3D{schema}", max_size=2)
        try:
            await db.migrate(pool)
            await evals.read_in(pool, model, documents)
            results = await evals.measure_answers(pool, model, questions, cfg.llm_url, progress=R / "evals" / f"answers-{name}-progress.jsonl")
            evals.write(results, R / "evals" / f"answers-{name}.json")
            print(evals.answer_table(results))
        finally:
            await pool.close()
            async with await psycopg.AsyncConnection.connect(cfg.database_url, autocommit=True) as conn:
                await conn.execute(f"drop schema {schema} cascade")

    db.run(main())


def ask(cfg: Config, args: list[str]) -> None:
    """python -m rag ask "your question": the sources, then the answer as the model writes it."""
    cfg.require("database_url")
    if not args:
        raise SystemExit('usage: python -m rag ask "your question"')
    from rag import answer, search

    model = embedder(cfg)

    async def main():
        pool = await db.connect(cfg.database_url, max_size=2)
        try:
            hits = await search.search(pool, search.VectorIndex(model.dims), model, "both", " ".join(args), 5)
            for n, hit in enumerate(hits, 1):
                print(f"[{n}] {hit.title} > {hit.heading}")
            print()
            async for token in answer.answer(cfg.llm_url, " ".join(args), hits, cfg.first_word, cfg.first_word + ANSWER_TIME):
                print(token, end="", flush=True)
            print()
        finally:
            await pool.close()

    db.run(main())


R = Path(__file__).resolve().parent.parent  # the rag folder


# "model download" is two words: the longest match wins.
COMMANDS = {
    "migrate": migrate,
    "work": work,
    "serve": serve,
    "eval": eval_,
    "eval answers": eval_answers,
    "ask": ask,
    "model download": model_download,
}


def main(argv: list[str]) -> int:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    for n in (2, 1):
        if command := COMMANDS.get(" ".join(argv[:n])):
            command(Config.from_env(), argv[n:])
            return 0
    print("usage: python -m rag " + " | ".join(COMMANDS), file=sys.stderr)
    return 2


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except KeyboardInterrupt:
        sys.exit(130)  # a job in progress comes back when its lease runs out, and finds its work saved
