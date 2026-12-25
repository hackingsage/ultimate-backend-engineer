# A Question the Ledger Shouldn't Answer

> **Source:** `analytics/bench/compare.py`, `analytics/ingest/main.go`, `analytics/analytics/__main__.py`, `book/data/analytics-bench.txt` ·
> **You'll learn:** why a database that's good at transfers is slow at adding them up, what a column store is, the two programs of this
> part, and how to get your first answer.

[Part VII](../webhooks/first-call.md) told each customer about *their* money. Now the people who run the ledger have a question of their
own: **how much money moved in each minute today?** They'd see at once if transfers suddenly stop, or if there are ten times more than
usual.

The ledger knows the answer. Every transfer is a row in one of its tables, with the amount and the time. So let's ask it:

```sql
select date_trunc('minute', created_at) as minute, count(*), sum(amount)
    from transfers where kind = 'transfer' and created_at >= current_date group by 1 order by 1
```

`date_trunc` cuts the seconds off, so that all transfers of one minute land in one group. It's one statement, and the answer is right. Why
do we need a whole part of a book for this?

## Everything, to find a little

Put `explain` in front of a query, and PostgreSQL tells you what it would do instead of doing it. This is the bottom of its plan:

```text
->  Seq Scan on transfers
      Filter: ((kind = 'transfer'::text) AND (created_at >= CURRENT_DATE))
```

A **sequential scan** reads the whole table, from the first transfer ever made to the last, and throws away what isn't from today. The
ledger has no index on the time, because no customer's request needs one. If somebody asks this every few seconds, the same disk, memory
and processors are busy with last year's transfers while a customer waits to pay.

We could add an index. But each index is one more thing that *every transfer* has to update, and the next question will need another one:
the largest transfers, the busiest accounts, by currency. The ledger would pay for all of them, all the time. And there's a deeper
reason, one that an index only softens.

## Rows and columns

Here are three events of the ledger, with only some of their fields:

| time | account | kind | currency | amount |
|---|---|---|---|---|
| 10:25:01 | ada | transfer | INR | −1000 |
| 10:25:04 | bob | transfer | INR | −2000 |
| 10:26:30 | ada | transfer | INR | −3000 |

A file is one long line of bytes, so a table has to be laid out in *some* order. There are two natural ones:

```text
by rows:     10:25:01 ada transfer INR -1000 | 10:25:04 bob transfer INR -2000 | 10:26:30 ada transfer INR -3000
by columns:  10:25:01 10:25:04 10:26:30 | ada bob ada | transfer transfer transfer | INR INR INR | -1000 -2000 -3000
```

PostgreSQL stores **rows**. That's exactly right for a transfer: "give me *everything* about this *one* account, and change it". It all
lies in one place.

Our question is the other way round. It wants *a little* about *very many*. By rows, the bytes that we need are scattered between bytes
that we don't, and all of them have to come through memory. By **columns**, each one lies together. We read the times, the kinds, the
currencies and the amounts, and never touch the rest. There's a second gain. Things that lie next to each other are now alike, and what's
alike [can be stored in very little space](small.md). `transfer transfer transfer` doesn't have to be written three times.

> [!IMPORTANT]
> **Pause and predict**
>
> In the format that we'll build, an event has eight columns and takes 27.3 bytes on average: time 4, entry 2, previous 4, amount 4,
> account 2, other account 2, currency 1, kind less than 0.01, and the list of accounts 8.3. How many bytes per event must our question
> read? In PostgreSQL, a row of the same table takes 109 bytes.

Time 4, amount 4, currency 1 and almost nothing for the kind: **9 bytes**, a third of an already small file. PostgreSQL
has to go through all 109, or through 77 in an index that holds copies of just the columns that our questions need.

The price is on the other side. To collect *one whole event*, we'd have to look in eight places. To *change* one, we'd have to rewrite
eight pieces. So a column store is a bad home for account balances. But our events have already happened, and they never change.

## A first measurement

Does it matter? I put 10 million made-up events of 30 days into our files and into PostgreSQL 18, and asked both the same questions. To be
fair, PostgreSQL got an index that begins with currency and time and holds *every* column that the questions need, so it could answer
without the table. That's an index that the real ledger doesn't have. Medians of five, in milliseconds, from two separate runs (Intel Core
Ultra 9 185H, 32 GB RAM, Windows 11, everything read before, so mostly from memory):

| How much money moved … | our column files | PostgreSQL, with that index |
|---|---|---|
| in a month, hour by hour | 243 and 269 | 4,242 and 5,024 |
| in a day, minute by minute | 14.2 and 14.5 | 95 and 215 |
| in one hour, minute by minute | 2.0 and 2.0 | 2.3 and 2.4 |

And the space: 273 MB for our files, 1,093 MB for the table, and 770 MB more for the index.

Read the last row of the table too. For *one hour*, PostgreSQL is as quick as we are. The index leads it straight to about 14,000 events,
and adding those up is nothing for either of us. For another question, the busiest accounts of one hour, it's even faster than we are: 3.7
and 3.8 milliseconds against our 9.4 and 8.5. **Columns win when a question reads a lot.** If your questions are always about the last
hour, an index on a copy of the table may be all you need.

> [!WARNING]
> **Common mistake: measuring against an opponent with tied hands**
>
> Without the index, we'd have looked far better, and the comparison would have been worthless. When you compare your own work with
> something else, first make the *other* side as good as you can. In [the last chapter](everything.md) we also meet DuckDB, a real column
> store, and there we lose more than once.

## Where should the events live?

So the events need a second home, outside the ledger. There were three candidates:

| | What's good | What's bad |
|---|---|---|
| **A.** Column files of our own | You see why such databases are fast | The most work, and only our programs can read them |
| **B.** Parquet files, read by DuckDB | What many people use at work | The interesting part is hidden in a library |
| **C.** Totals in PostgreSQL, such as one row per minute | The least code | Answers only the questions that somebody planned for |

The author of this project, Arul, decided: **A**. For a book about how things work, that's the right choice. At work it usually isn't, and
B would be the first thing to try.

## Two programs and a folder

```mermaid
flowchart LR
    L[("ledger")] -->|"outbox"| B["broker"]
    B -->|"events"| I["ingest<br/>(Go)"]
    I -->|"writes"| F[("a folder:<br/>column files,<br/>a manifest")]
    F -->|"reads"| S["serve<br/>(Python)"] -->|"JSON"| O["operators"]
```

The left side exists already: the ledger writes each event into its [outbox](../broker/outbox.md), and its sender passes it on to the
[broker](../broker/log.md). New are two programs:

- **`ingest`**, in Go, takes the events in. About once a second, it writes what has come into a new file. It's the only one that writes.
- **`serve`**, in Python, answers questions over HTTP. It only reads.

All they share is a folder, and a page that describes the files in it, `analytics/FORMAT.md`. If `ingest` crashes, `serve` goes on
answering with what's there. If `serve` crashes, events still come in. There's no database, and the ledger doesn't know that either of
them exists. Go is good at reading a stream while merging files at the same time, and Python's NumPy is made for calculating with millions
of numbers.

## Setting up

You need the ledger from [Part I](../api/first-request.md), the broker from [Part V](../broker/log.md), and Python 3.13. If they're already
running as in [Part VII](../webhooks/first-call.md#setting-up), with `BROKER_URL` set for the ledger, leave them alone and go on with
the new part.

Otherwise, start them, each in a terminal of its own. **The broker**, in the `broker` folder:

```powershell
go run . serve dev.json
```

**The ledger**, in the `api` folder. (Its database comes from [Setting Up Your Machine](../start/setup.md).)

```powershell
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
$env:BROKER_URL = "http://127.0.0.1:9001"
go run . migrate
go run . serve
```

Now the new part, in the `analytics` folder. Once, make a [virtual environment](../rag/asking.md#setting-up) and install our package in it:

```powershell
python -m venv .venv
.venv\Scripts\python -m pip install -e .
```

**`ingest`**, in the same terminal. It needs to know where the files go, and where the broker is:

```powershell
$env:ANALYTICS_DIR = "$PWD\data"
$env:BROKER_URL = "http://127.0.0.1:9001"
go -C ingest run .
```

`$PWD` is the folder that you're in. `go -C ingest` goes into the folder `ingest` before it does anything else, because the Go code lives
there. So the path has to be a complete one. The first thing you see is:

```text
{"time":"2026-12-25T10:25:18.4399896+05:30","level":"INFO","msg":"read all files","accounts":0,"seconds":0}
```

**`serve`**, in another terminal, in the `analytics` folder too:

```powershell
$env:ANALYTICS_DIR = "$PWD\data"
.venv\Scripts\python -m analytics serve
```

```text
2026-12-25 10:25:17,325 INFO analytics.api listening on 127.0.0.1:8090
```

There are no passwords here, because the broker in `dev.json` has none, and `serve` only listens on your own machine. If your broker asks
for a password, give `ingest` the one for reading, in `BROKER_PASSWORD`. If `serve` should listen for others too, it refuses to start
until you set `ANALYTICS_PASSWORD`.

## The first answer

One more terminal, for you. First the addresses, and the function `Send` that you may know from Part VII:

```powershell
$ledger = "http://127.0.0.1:8081/v1"
$analytics = "http://127.0.0.1:8090/v1"
function Send($url, $body, $token, $key) {
    $headers = @{}
    if ($token) { $headers["Authorization"] = "Bearer $token" }
    if ($key) { $headers["Idempotency-Key"] = $key }
    Invoke-RestMethod $url -Method Post -Headers $headers -ContentType "application/json" `
        -Body ([Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json)))
}
```

Kabir has two accounts, a wallet and one for the rent:

```powershell
$kabir = @{ email = "kabir@example.com"; password = "one rupee at a time" }
Send "$ledger/users" $kabir
$token = (Send "$ledger/sessions" $kabir).token
$wallet = (Send "$ledger/accounts" @{ name = "wallet"; currency = "INR" } $token).id
$rent = (Send "$ledger/accounts" @{ name = "rent"; currency = "INR" } $token).id
```

Money comes from an admin. If you don't have one, make one in the `api` folder, with `DATABASE_URL` set as above: `go run . create-admin
boss@example.com`. Then a deposit of ₹1,000.00, and three transfers of ₹10.00, ₹20.00 and ₹30.00. The ledger counts in paise:

```powershell
$admin = (Send "$ledger/sessions" @{ email = "boss@example.com"; password = "the password you typed" }).token
Send "$ledger/deposits" @{ to_account = $wallet; amount = 100000; currency = "INR" } $admin "kabir-0"
1..3 | ForEach-Object {
    Send "$ledger/transfers" @{ from_account = $wallet; to_account = $rent; amount = 1000 * $_; currency = "INR" } $token "kabir-$_"
}
```

And now the question. `serve` wants to know which currency, from when, until when, and how long each step is. Your day begins at *your*
midnight, so we take that and write it in UTC:

```powershell
$from = (Get-Date).Date.ToUniversalTime().ToString("s") + "Z"
$to = (Get-Date).Date.AddDays(1).ToUniversalTime().ToString("s") + "Z"
$today = "currency=INR&from=$from&to=$to"
$answer = Invoke-RestMethod "$analytics/flow?$today&step=minute"
$answer.result | Where-Object { $_.transfers -or $_.deposits } | Format-Table
```

```text
start                     transfers moved deposits deposited
-----                     --------- ----- -------- ---------
2026-12-25T04:55:00+00:00         3 6000         1 100000
```

(If the last transfer is missing, you were faster than the news. Ask again.) The list has 1,440 entries, one for each minute of the day,
also for those in which nothing happened. `Where-Object` only shows the others. My clock said 10:25 in India, and that's 04:55 in UTC.

An answer has more than a result:

```powershell
$answer | Select-Object version, complete_until, missing
```

```text
version complete_until                   missing
------- --------------                   -------
      2 2026-12-25T04:55:11.472715+00:00 {}
```

`version` says which state of the files was used. [Counted Twice](twice.md) shows where it comes from. `missing` lists times in which we
*know* that events are missing. That's [Holes](holes.md). And `complete_until` is a promise with a "probably" in it: until then,
everything should have arrived. [Which Minute Does It Belong To?](late.md) is about that one.

> [!NOTE]
> **If your broker or your ledger is older than this chapter**
>
> `ingest` reads everything that the broker still has, so your first answers may contain payments from earlier parts. And if a few events
> of an old account never came to this broker, or were deleted there after 7 days, `missing` isn't empty. That's no error. The answer is
> being honest, and [Holes](holes.md#sent-again) shows how to repair it.

How fresh are the answers? With everything on one laptop, I measured from the ledger's answer to a transfer until `serve` counted it. In
three rounds of 40 transfers, the median was 0.54, 0.66 and 0.68 seconds, and the slowest of all took 1.12. Most of that is on purpose:
`ingest` collects for a second before it writes a file.

> [!TIP]
> **Try it**
>
> Stop `ingest` with Ctrl+C. Make another transfer, with the key `"kabir-4"`. Then ask twice, a few seconds apart:
>
> ```powershell
> $answer = Invoke-RestMethod "$analytics/flow?$today&step=minute"
> ($answer.result | Measure-Object transfers -Sum).Sum
> $answer.complete_until
> ```
>
> The number of transfers is too small, and `serve` can't know that. But `complete_until` stands still, so you can see that the answer
> doesn't cover your last transfer. Start `ingest` again with `go -C ingest run .`, wait three seconds, and ask once more.

> [!NOTE]
> **What could be different**
>
> - **A copy of the ledger's database.** PostgreSQL can keep a second server up to date, and you ask that one. Then no question slows down
>   a customer, and it's little work. It still stores rows.
> - **A nightly export** into a column store. That's simple and robust, if yesterday's numbers are enough.
> - **A finished column store**, such as ClickHouse or BigQuery. They do what we do here, on many machines, with SQL on top.

## What's ahead

1. **A Question the Ledger Shouldn't Answer**: this chapter.
2. [Counted Twice](twice.md): where to remember how far we've read.
3. [Holes](holes.md): repeats, gaps, and an old event that's news.
4. [A File of Columns](columns.md): the format, written in Go.
5. [Small Numbers](small.md): why an event needs so few bytes.
6. [Read by Python](numpy.md): NumPy, checksums, and skipping what isn't needed.
7. [Which Minute Does It Belong To?](late.md) Late events, and how complete an answer is.
8. [Too Many Files](merging.md): merging while others read.
9. [Three Questions](three-questions.md): amounts, medians, and whose day it is.
10. [Everything Fails at Once, Again](everything.md): the chaos test, and the comparison.

There's one thing that we've skipped. `ingest` writes a file every second, and it can be killed at any moment. When it starts again, how does
it know which events are already in its files? Get that wrong, and Kabir's rent is counted twice. That's the next chapter.

## Exercises

1. Another question asks how large a typical transfer is. It needs the kind, the currency and the amount, and the time only at the edges of
   its range. With the numbers from *Pause and predict*, how many bytes per event does it read? And how many does a program need that wants
   to print each whole event?
2. Ask the ledger too, and compare. Does it have the same minutes, numbers and sums as our answer? Then put `explain ` in front of the
   `select`, and find the sequential scan.

   ```powershell
   $psql = "C:\Program Files\PostgreSQL\18\bin\psql.exe"
   $db = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
   $sql = "select date_trunc('minute', created_at) as minute, count(*), sum(amount)
       from transfers where kind = 'transfer' and created_at >= current_date group by 1 order by 1"
   & $psql $db -c $sql
   ```
3. A colleague suggests option C: a table with one row per minute, holding the number of transfers and their sum. Which of these can it
   answer? The money moved per hour. The largest transfer of the day. The average transfer. The median. The busiest account.

<details>
<summary>Solution</summary>

1. A little over 5 bytes: 4 for the amount, 1 for the currency, almost nothing for the kind. Whole events need all 27.3. For that, columns
   have no advantage, except that they're small.
2. They're the same, only written in your own time zone: my 10:25 there is 04:55 here. If you also have accounts in
   other currencies, the ledger's query needs one more condition for that.
3. The money per hour, and the average, because both can be made from counts and sums. Not the largest, the median or the busiest account.
   You could add a column for the largest one. For the median, you'd need the amounts themselves, and for the busiest account, a row per
   account and minute.

</details>
