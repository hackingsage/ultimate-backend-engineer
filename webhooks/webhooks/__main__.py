"""python -m webhooks <command>. Each command is a function below, and one line in COMMANDS."""

import logging
import sys

from webhooks import db
from webhooks.config import Config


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


COMMANDS = {"migrate": migrate}


def main(argv: list[str]) -> int:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    if argv and argv[0] in COMMANDS:
        COMMANDS[argv[0]](Config.from_env(), argv[1:])
        return 0
    print("usage: python -m webhooks " + " | ".join(COMMANDS), file=sys.stderr)
    return 2


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except KeyboardInterrupt:
        sys.exit(130)
