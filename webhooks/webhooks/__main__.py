"""python -m webhooks <command>. Each command is a function below, and one line in COMMANDS."""

import logging
import sys

from webhooks import db
from webhooks.api import main_serve
from webhooks.config import Config
from webhooks.deliver import main_deliver
from webhooks.read import main_read
from webhooks.receive import main_receive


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


COMMANDS = {"migrate": migrate, "serve": main_serve, "read": main_read, "deliver": main_deliver, "receive": main_receive}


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
