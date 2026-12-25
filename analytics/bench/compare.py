"""The same questions to our files, to PostgreSQL and to DuckDB, on the same events. All three must give the same answers.

First: cd ingest && go test -run Fill . -args -fill=<folder>/columns
Then:  python -m bench.compare <folder>       It needs TEST_DATABASE_URL, some gigabytes of disk, and nothing else running.
"""

import os
import statistics
import sys
import time
from datetime import UTC, datetime
from pathlib import Path
from zoneinfo import ZoneInfo

import duckdb
import numpy as np
import psycopg

from analytics import files, questions, windows

ROUNDS = 5
COLUMNS = ["time", "entry", "previous", "amount", "account", "other_account", "kind", "currency"]
TABLE = "time timestamptz, entry bigint, previous bigint, amount bigint, account uuid, other_account uuid, kind text, currency text"


def export(folder: Path) -> None:
    """From our files into Parquet and CSV."""
    s = files.load(folder / "columns")
    db = duckdb.connect(str(folder / "events.duckdb"))
    db.execute(f"create table events ({TABLE.replace('timestamptz', 'timestamp')})")
    for part in s.scan(0, 2**62, COLUMNS):
        c = part.columns
        ids = np.array([part.accounts[i : i + 1].tobytes().hex() for i in range(len(part.accounts))])
        raw = {n: c[n] for n in ("time", "entry", "previous", "amount")} | {
            "account": ids[c["account"]], "other_account": ids[c["other_account"]],
            "kind": np.array(part.kinds)[c["kind"]], "currency": np.array(part.currencies)[c["currency"]]}
        db.execute("insert into events select make_timestamp(time), entry, previous, amount, account::uuid, other_account::uuid, kind, currency from raw")
    db.execute(f"copy events to '{(folder / 'events.parquet').as_posix()}' (format parquet)")
    db.execute(f"copy events to '{(folder / 'events.csv').as_posix()}' (format csv, header false)")
    db.close()
    (folder / "events.duckdb").unlink()


def fill_postgres(conn: psycopg.Connection, folder: Path) -> None:
    conn.execute("drop schema if exists bench_analytics cascade")
    conn.execute("create schema bench_analytics")
    conn.execute("set search_path = bench_analytics")
    conn.execute("set timezone = 'UTC'")
    conn.execute(f"create table events ({TABLE})")
    with conn.cursor().copy("copy events from stdin (format csv)") as copy, (folder / "events.csv").open("rb") as f:
        while data := f.read(1 << 20):
            copy.write(data)
    # Everything that the questions need is in the index, so PostgreSQL could do without the table. For a month, it reads the table anyway.
    conn.execute("create index on events (currency, time) include (kind, amount, account)")
    conn.execute("vacuum analyze events")


# The same SQL for PostgreSQL and DuckDB. {a} and {b} are the ends of the range.
FLOW = """select date_trunc('{step}', time) as w, count(*), sum(-amount)::text from {events}
    where currency = 'INR' and time >= '{a}' and time < '{b}' and kind = 'transfer' and amount < 0 group by w order by w"""
SIZES = """select count(*), min(-amount), percentile_disc(0.5) within group (order by -amount), percentile_disc(0.9) within group (order by -amount),
    percentile_disc(0.99) within group (order by -amount), max(-amount) from {events}
    where currency = 'INR' and time >= '{a}' and time < '{b}' and kind = 'transfer' and amount < 0"""
BUSIEST = """select account::text, count(*) as n from {events}
    where currency = 'INR' and time >= '{a}' and time < '{b}' and kind = 'transfer' group by account order by n desc, account limit 10"""


def micros(day: str) -> int:
    return int(datetime.fromisoformat(day).replace(tzinfo=UTC).timestamp() * 1e6)


def main(folder: Path) -> None:
    parquet = folder / "events.parquet"
    if not parquet.exists():
        export(folder)
    conn = psycopg.connect(os.environ["TEST_DATABASE_URL"], autocommit=True)
    fill_postgres(conn, folder)
    ours = sum(f.stat().st_size for f in (folder / "columns").glob("*.col"))
    table, index = conn.execute("select pg_table_size('events'), pg_indexes_size('events')").fetchone()
    print(f"size in MB: ours {ours / 1e6:.0f}, Parquet {parquet.stat().st_size / 1e6:.0f}, PostgreSQL {table / 1e6:.0f} and its index {index / 1e6:.0f}")
    duck, duck_alone = duckdb.connect(), duckdb.connect(config={"threads": 1})

    month, day, hour = ("2026-11-01", "2026-12-01"), ("2026-11-15", "2026-11-16"), ("2026-11-15 10:00", "2026-11-15 11:00")

    def flow(step):
        return lambda s, a, b: [(w["transfers"], str(w["moved"])) for w in questions.flow(s, "INR", windows.edges(a, b, step, ZoneInfo("UTC")))]

    def sizes(s, a, b):
        return [tuple(questions.sizes(s, "INR", a, b).values())]

    def busiest(s, a, b):
        return [(r["account"], r["transfers"]) for r in questions.busiest(s, "INR", a, b, "transfers", 10)]

    ask = [("flow, a month by hour", FLOW, "hour", month, flow("hour")), ("flow, a day by minute", FLOW, "minute", day, flow("minute")),
           ("flow, an hour by minute", FLOW, "minute", hour, flow("minute")), ("sizes, a month", SIZES, "", month, sizes), ("sizes, an hour", SIZES, "", hour, sizes),
           ("busiest, a month", BUSIEST, "", month, busiest), ("busiest, a day", BUSIEST, "", day, busiest), ("busiest, an hour", BUSIEST, "", hour, busiest)]
    print(f"milliseconds, median of {ROUNDS} after one that doesn't count (lowest to highest)")
    for name, sql, step, (a, b), question in ask:
        sql = sql.replace("{step}", step).replace("{a}", a).replace("{b}", b)
        programs = {
            "ours": lambda: question(files.load(folder / "columns"), micros(a), micros(b)),
            "PostgreSQL": lambda: conn.execute(sql.replace("{events}", "events")).fetchall(),
            "DuckDB": lambda: duck.execute(sql.replace("{events}", f"'{parquet.as_posix()}'")).fetchall(),
            "DuckDB on one core": lambda: duck_alone.execute(sql.replace("{events}", f"'{parquet.as_posix()}'")).fetchall(),
        }
        line, answers = [], {}
        for who, run in programs.items():
            took = []
            for _ in range(ROUNDS + 1):
                start = time.perf_counter()
                rows = run()
                took.append((time.perf_counter() - start) * 1000)
            answers[who] = [tuple(r[1:]) if sql.startswith("select date") and who != "ours" else tuple(r) for r in rows]
            line.append(f"{who} {statistics.median(took[1:]):.1f} ({min(took[1:]):.1f} to {max(took[1:]):.1f})")
        assert answers["ours"] == answers["PostgreSQL"] == answers["DuckDB"] == answers["DuckDB on one core"], (name, {w: r[:3] for w, r in answers.items()})
        print(f"{name}: " + ", ".join(line), flush=True)
    conn.execute("drop schema bench_analytics cascade")


if __name__ == "__main__":
    main(Path(sys.argv[1]))
