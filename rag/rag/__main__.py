"""python -m rag <command>. Each command is a function below, and one line in COMMANDS."""

import asyncio
import logging
import os
import socket
import sys

from rag import db, ingest
from rag.config import Config
from rag.queue import QueueClient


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


# "model download" is two words: the longest match wins.
COMMANDS = {
    "migrate": migrate,
    "work": work,
    # "serve": ..., "eval": ..., "ask": ..., "model download": ...  -- added by the parts that need them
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
