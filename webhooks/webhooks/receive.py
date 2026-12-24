"""An example of the other side: a receiver that counts every event once, whatever comes twice, late or in the wrong order."""

import json
import sqlite3
import time

from aiohttp import web

from webhooks import sign
from webhooks.config import Config

# ANCHOR: tables
SCHEMA = """
create table if not exists seen (id text primary key);
create table if not exists accounts (account text primary key, events int not null, entry int not null, balance int not null);
"""
# ANCHOR_END: tables


# ANCHOR: receiver
# ANCHOR: init
class Receiver:
    def __init__(self, secret: str, file: str = ":memory:"):
        self.secret = secret
        self.db = sqlite3.connect(file)
        self.db.executescript(SCHEMA)
# ANCHOR_END: init

    # ANCHOR: post
    async def post(self, request: web.Request) -> web.Response:
        body = await request.read()  # the exact bytes: JSON that was read and written again has another signature
        try:
            id = sign.verify(request.headers, body, self.secret, int(time.time()))
        except sign.BadSignature as exc:
            return web.Response(status=401, text=f"{exc}\n")
        # shortcut: the work is done before the answer, because it's short. Work that takes seconds belongs into a queue: save the event
        # here, answer, and do it afterwards.
        self.take(id, json.loads(body))
        return web.Response(status=204)
    # ANCHOR_END: post

    # ANCHOR: take
    def take(self, id: str, event: dict) -> None:
        # One transaction: either both are saved, the id and the work, or neither. If we die before the answer, the call comes again.
        with self.db:
            # shortcut: ids are kept forever. A real receiver can delete those that are older than any replay it wants to recognise.
            new = self.db.execute("insert or ignore into seen (id) values (?)", (id,)).rowcount
            if new and event["type"] == "account.entry":
                self.work(event["data"])
            # Everything else is fine too: a ping only asks whether we're there, and a type that we don't know may be new.
    # ANCHOR_END: take

    # ANCHOR: work
    def work(self, entry: dict) -> None:
        # The highest entry has the current balance, even if an older one arrives after it.
        self.db.execute(
            """insert into accounts (account, events, entry, balance) values (:account, 1, :entry, :balance_after)
               on conflict (account) do update set events = events + 1,
                   balance = case when excluded.entry > entry then excluded.balance else balance end,
                   entry = max(entry, excluded.entry)""",
            entry,
        )
    # ANCHOR_END: work

    # ANCHOR: app
    async def show(self, request: web.Request) -> web.Response:
        rows = self.db.execute("select account, events, entry, balance from accounts order by account")
        return web.json_response([dict(zip(("account", "events", "entry", "balance"), row)) for row in rows])

    def app(self) -> web.Application:
        app = web.Application(client_max_size=64 * 1024)  # a longer body gets a 413 before anything is done with it
        app.add_routes([web.post("/", self.post), web.get("/", self.show)])
        return app
    # ANCHOR_END: app
# ANCHOR_END: receiver


def main_receive(cfg: Config, args: list[str]) -> None:
    if len(args) not in (2, 3) or not args[0].isdigit():
        raise SystemExit("usage: python -m webhooks receive <port> <secret> [<file>]")
    try:
        sign.key(args[1])
    except ValueError:
        raise SystemExit("the secret looks like whsec_...; it's shown when an endpoint is created") from None
    web.run_app(Receiver(*args[1:]).app(), host="127.0.0.1", port=int(args[0]))
