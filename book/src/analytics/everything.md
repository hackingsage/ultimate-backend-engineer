# Everything Fails at Once, Again

> **Source:** `analytics/tests/test_chaos.py`, `analytics/bench/compare.py`, `analytics/bench/live.py`, `book/data/analytics-bench.txt` ·
> **You'll learn:** how to test numbers that change all the time, why the order of two checks decides what a test can see, how our files do
> against PostgreSQL and DuckDB, and what we'd use at work.

[Three Questions](three-questions.md) gave exact answers, as long as the files are right. Each chapter before it had tests for one kind of trouble: a
crash, a hole, a merge, a late event. Now all of them come at once, with real programs.

## The cast

```mermaid
flowchart LR
    P["payers"] --> A["ledger a"] & B["ledger b"]
    A & B --> K["broker"] --> I["ingest"] --> F[("files")] --> S["serve"]
    S --> C["the curious one:<br/>asks all the time"]
    A & B -. "their own tables, by SQL" .-> C
```

Each of the two real ledgers has six accounts and four payers, who move random amounts all the time. Then the trouble begins:

```python
{{#include ../../../analytics/tests/test_chaos.py:trouble}}
```

Twelve times, something is killed without a warning, and started again within a second. Eight of the twelve hit `ingest`, because it has the most to lose. And
from the fourth kill to the tenth, ledger b runs without a broker's address. It's [the phone without a signal](late.md): its customers go on paying, and its events
wait. When it gets its connection back, they all come late.

Why two ledgers? With one, *all* events would come late together. With two, on-time events and old ones arrive mixed, for the same minutes.

## What's true?

The ledgers know. Their own tables answer the same questions, in SQL:

```python
{{#include ../../../analytics/tests/test_chaos.py:truth}}
```

That's another language and other code, on the original data. They're hardly wrong in the same way as we are.

While money still moves, the two *can't* be equal. We're always a second behind, and sometimes much more. So what can be checked during the trouble?

> [!IMPORTANT]
> **Pause and predict**
>
> The curious one asks us and the ledgers, again and again, while events are late and programs die. Our numbers may be too small at any moment. Which statement must
> always be true, and in which order must the two be asked?

**We may have less than the ledgers, and never more.** Not for one minute, and not for one account. For this, *we* have to be asked first, and the ledgers after us. The other way round, a
transfer could happen between the two questions, and we'd seem to know too much.

The curious one checks two more things. The same `version` must always give the same result, and a version never goes back.

When it's over, "less" isn't good enough any more:

```python
{{#include ../../../analytics/tests/test_chaos.py:chaos}}
```

Every minute, every account and all percentiles must be equal to the ledgers', and nothing may be missing. A run takes about a minute, and says something like this:

```text
chaos: seed 2334950999; {'answers': 241, 'broker': 1, 'ingest': 8, 'sender off': 1, 'serve': 1, 'a': 2}; 14168 events, 1120 late, 9 files, version 51
```

Correct code passed in 4 of 4 runs, with 11,434 to 14,168 events, 416 to 1,552 of them late. The test insists that some *are* late. If none were, it would have
proved less than it should.

## First look, then repair

Near the end, everything is sent once more from the beginning, with `api events resend`. None may count twice. The comment there says: "Not before the check: it would repair what we lost."

An earlier version of this test had it the other way round: resend first, and check at the end. That looks tidier.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose `ingest` loses events when it's killed. What does a test see that sends everything again, and only then compares?

Nothing. The lost ones come again, they fill their [holes](holes.md), and in the end all the numbers are right. I tried it: I planted exactly that bug, and took the first check out. The
test passed, two times out of two. With the check in its place, the same bug is caught every time.

`resend` is a repair tool, and a good one. But whoever repairs before looking never learns that something was broken.

> [!WARNING]
> **Common mistake: a test that heals the patient**
>
> A restart, a cache that's cleared, a second try: each can hide the very thing that you're testing. Ask of every step in a test: could this *repair* what I'm
> looking for?

## Four mistakes

[As in](../broker/killing.md) [every part](../webhooks/everything.md), we broke the code on purpose, one mistake at a time in a copy, with three runs each and three runs of
correct code beside them. All twelve were caught:

| The mistake | What the test said |
|---|---|
| The position is saved 0.3 seconds *before* the data | "not in 30 s: our answers are the ledgers' own". Some events never came |
| Repeats aren't recognised | "we say (12669, …, 24, …), the ledgers (6855, …, 12, …)": 24 deposits instead of 12 |
| Counted by arrival, not by event time | "we say (1913, …), the ledgers (599, …)" for one minute |
| Both events of a transfer are counted | "we say (116, '0', …), the ledgers (96, '503329', …)" |

You can read what happened from the numbers. In the second row, *everything* is there about twice, so it was the resend that brought it to light. In the third,
one minute has too much, because the late events of ledger b were all put there. And the fourth is the one from [the last chapter](three-questions.md): more transfers than there were, and 0 paise moved, since each pair
cancels out.

The first row is the quiet one. No minute ever has too much, so only the last comparison notices.

> [!TIP]
> **Try it**
>
> In the `analytics` folder. The test builds the ledger, the broker and `ingest`, so you need Go, and it needs one more Python package, which the first line installs:
>
> ```powershell
> .venv\Scripts\python -m pip install -e ".[test]"
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> .venv\Scripts\python -m unittest tests.test_chaos
> ```
>
> After about a minute, it tells you who was killed how often, and how many events were late.

## How quick is it?

First, the way of one transfer. From the ledger's answer to the customer until `serve` counts it, the median was **0.54, 0.66 and 0.68 seconds** in three rounds of 40, and the
slowest took 1.12. Most of that is `ingest` collecting for up to a second. When a million events were waiting, it took in 222,000 to 254,000 per second, its own start included.

Now the questions. There are 10 million made-up events over 30 days, and three systems: our files, PostgreSQL 18, and **DuckDB**, a database for exactly this kind of
question, which reads Parquet files. The program `compare.py` asks all three, and stops if the answers aren't the same. Milliseconds, medians of five, from the second
of three runs:

| | Ours | PostgreSQL | DuckDB | DuckDB, one core |
|---|---|---|---|---|
| flow, a month by hour | 269 | 5,024 | **55** | 333 |
| flow, a day by minute | 14.5 | 215 | **12.8** | 19.8 |
| flow, an hour by minute | **2.0** | 2.4 | 8.8 | 9.9 |
| sizes, a month | **157** | 7,521 | 323 | 739 |
| sizes, an hour | 4.7 | **2.2** | 15.4 | 19.9 |
| busiest, a month | 1,315 | 2,514 | **108** | 475 |
| busiest, a day | 44 | 194 | **14.6** | 27.3 |
| busiest, an hour | 8.5 | **3.8** | 9.1 | 10.9 |

(All on the laptop from before, an Intel Core Ultra 9 185H with 32 GB and Windows 11. Everything had been read before, so it came mostly from memory. All three runs are in `book/data/analytics-bench.txt`, with the lowest and highest values.)

**Against DuckDB**, we lose four of eight, and most clearly where there's most to do. It uses all cores, and we use one. If it may only use one as well, we're ahead with `flow` and `sizes`, and still far behind
when `busiest` gets a day or a month. I looked at where that one spends its time: 40 percent goes into making *one* list of accounts from the lists of 120 files. That's the price
of [a dictionary in each file](small.md).

**Against PostgreSQL**, we win everything that's large. For one hour, it's as quick or quicker.

### Why the month takes so long

The index has all the columns that the question needs, so PostgreSQL wouldn't even have to look at the
table. I loaded the same events again and asked for [the plan](../api/indexes.md), with `explain (analyze, buffers)`. Here's the heart of it, shortened:

```text
HashAggregate
  ->  Seq Scan on events (rows=4500894)
        Rows Removed by Filter: 5499106
        Buffers: shared hit=15802 read=117558
```

It *doesn't use the index*. It reads the whole table: all 133,360 pages of 8 kB, about a gigabyte. The index would lead it to one month of rupees, and that's 9 of the 10
million rows. An index helps to find a little in a lot. Here, there's nothing to skip.

Is that a wrong decision? I forced it to use the index. That reads a third less, and took 4.9 to 5.3 seconds, against 4.9 and 7.9 without. No real difference. So reading isn't the problem, either. Merely
counting the 10 million rows took 1.0 second, in one process. The rest is the work on each row: check four conditions, cut the time to the hour, find the
group, add. PostgreSQL does it **row by row**, millions of times. NumPy does *one* step for 65,536 numbers, then the next step. That's the same difference as [between a loop in Python and an array](numpy.md).

For `sizes` there's a second reason. PostgreSQL sorts all 4.5 million amounts, and may use 4 MB of memory for that, which is the default. So it sorts with files on the disk. With
`work_mem = '512MB'`, 6.0 seconds became 3.5 to 3.7.

### Is that fair?

Not completely, in either direction.

- **PostgreSQL ran as it was installed.** Somebody who knows it well gets more out of it, as you've just seen. On the other hand, it got an index of 770 MB made for exactly these questions.
- **PostgreSQL can do much more.** Each row can be changed at any time, by many people at once. We don't need that here.
- **DuckDB answers any SQL**, and we answer three questions.
- **Its Parquet file was written with default settings**, 489 MB against our 273. With other settings, [Parquet gets smaller than ours](small.md).
- **Our `busiest` does more.** It also adds up the money sent and received, while the SQL only counts.

## What we'd use at work

Not this. We built our own files to see how they work. But only our two programs can read them, and whoever maintains them must know everything from ten
chapters. I'd go up these steps, and stop at the first one that's enough:

1. **A copy of the ledger's database, with an index.** For questions about the last hour, nothing here beats it, and you know it already.
2. **Totals per minute in PostgreSQL**, if the questions are known. I made such a table from the same events, one row for each minute and currency. The month by hour took 52 to 84 *milliseconds* instead
   of five seconds. But it knows nothing about medians or accounts, and late events must be added to the right row, exactly once.
3. **Parquet files and DuckDB**, when people ask new questions every day. You get a quick column store as a library, and files that many other programs can read.
4. **A column database on its own servers**, such as ClickHouse, when there's too much for one machine, or when many people ask at once.

What stays the same on every step is the hard part: where you remember the position, how you recognise repeats, which minute an event belongs to, and what you say about the
events that are missing. No database decides that for you.

> [!NOTE]
> **What could be different**
>
> **Totals beside the events.** Each file could keep its sums per minute. `flow` for a month would then hardly read anything, and the events would still be there
> for the other questions.

## What it can't do

- **It keeps one copy.** If the disk dies, the ledger has to send everything again.
- **It only knows what it was told.** If the ledger's sender is off, our [promise](late.md) is wrong, and nothing here notices.
- **It never forgets.** The files grow, 27 bytes for each of our made-up events, and `ingest` reads all of them when it starts: 2.3 seconds for 10 million.
- **One `ingest`, one folder, one machine.** While it's down, answers get old. Nothing is lost for 7 days, because the broker keeps the events that long.

## Where we stand

The four questions, for this part:

1. **What if it happens twice?** Each event names the one before it, so a repeat is recognised, even a year later.
2. **What if two happen at once?** Only one program writes, and it holds a lock. Readers take one manifest, and never see half of a change.
3. **What if it stops halfway?** The data and the position are in one manifest. Either it's there, or nothing happened.
4. **How would I know?** Each answer says up to when it's complete, and what's missing. `late` counts how often we were wrong.

One thought goes through all ten chapters: **a number alone isn't an answer.** You also have to say how much it's worth.

Eight of the [nine systems](../start/big-picture.md) stand. All of them have found each other through addresses that you typed into terminals. The next and last part is about how programs find
each other, also when one of them has just died.

## Exercises

1. A test run fails with "we say (180, '0', 12, …), the ledgers (136, '669744', 12, …)". The numbers are transfers, money moved, and deposits. Which of the four mistakes is it? And why are the deposits right?
2. Put a mistake in yourself. Copy the folders `api`, `broker` and `analytics` into an empty folder, without `.venv`. In the copy, in `take` in `holes.go`, let the line after `if i < 0 {` return `true`. Run the
   chaos test there, with the original's Python: `D:\…\analytics\.venv\Scripts\python -m unittest tests.test_chaos`, in the copy's `analytics` folder. During which part of the test does it fail?
3. A colleague says: "The index is useless, PostgreSQL ignores it. Let's drop it." What do you answer, and with which line of the table?

<details>
<summary>Solution</summary>

1. Both events of each transfer are counted. The money cancels out, and there are too many transfers. (Not exactly twice as many: while the events are on their way, we have fewer than the ledgers.) A deposit has only
   one event, so there's nothing to count twice.
2. Usually only near the end, when everything is sent again: a minute has too many transfers and deposits. It could come earlier, if the ledger's sender is killed after the broker saved a batch and
   before the ledger heard of it. Then that batch comes twice.
3. For a month, it's ignored, because a month is almost everything. For an hour, it makes PostgreSQL as quick as our files, or quicker: 2.4, 2.2 and 3.8 milliseconds. Without it, the whole table would be read for these, too.

</details>
