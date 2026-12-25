"""python -m analytics <command>. Each command is one line in COMMANDS."""

import logging
import sys

from analytics.api import main_serve
from analytics.config import Config

COMMANDS = {"serve": main_serve}


def main(argv: list[str]) -> int:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    if len(argv) == 1 and argv[0] in COMMANDS:
        COMMANDS[argv[0]](Config.from_env())
        return 0
    print("usage: python -m analytics " + " | ".join(COMMANDS), file=sys.stderr)
    return 2


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except KeyboardInterrupt:
        sys.exit(130)
