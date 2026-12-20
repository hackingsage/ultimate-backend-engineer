# Indexes and Query Plans

> **Source:** `api/migrations/0002_entries_index.sql`, `api/entries_test.go`, `book/data/ledger-plans.txt` · **You'll
> learn:** what an index is, how to read a query plan, why column order matters, and what an index costs.

A query can be correct, pass every test, and still take your site down on the day the table gets big. This chapter is about
seeing that day coming.

## What an index is

Think of the index at the back of a textbook. To find "deadlock" you don't read the book. You look in a short, sorted list, and
it tells you the page.

A database index is the same: a copy of some columns, **kept in order**, where each entry points to its row. Because it's
ordered, you can find a place quickly and then read on from there. Both halves of that sentence matter.

## Asking Postgres what it will do

Here's our history query again:

```sql
select id, transfer_id, amount, balance_after, created_at from entries
where account_id = $1 and id < $2 order by id desc limit $3
```

Put `explain (analyze, buffers)` in front, and Postgres runs the query and tells you how. I filled a table with 400,000 entries
from 2,000 accounts. At this point its only index is the primary key, on `id`:

```text
Limit  (actual time=0.426..27.397 rows=51.00 loops=1)
  Buffers: shared hit=1441
  ->  Index Scan Backward using entries_pkey on entries  (actual time=0.425..27.379 rows=51.00 loops=1)
        Index Cond: (id < '9223372036854775807'::bigint)
        Filter: (account_id = '00000000-0000-7000-8000-000000000042'::uuid)
        Rows Removed by Filter: 101908
Execution Time: 27.448 ms
```

(I shortened the lines. The full output is in `book/data/ledger-plans.txt`.)

> [!IMPORTANT]
> **Pause and predict**
>
> It says "Index Scan", and an index scan is supposed to be good. Yet something in there is terrible. Which line?

**`Rows Removed by Filter: 101908`.** Postgres walked backwards through the whole ledger, newest first, looked at every entry of
*every* customer, and threw away more than a hundred thousand to find 51. The index gave it the order, but not the account.

And it gets worse in the worst way: the *quieter* your account is, the longer it has to search. New customers get the slowest page.

## The right index

```sql
{{#include ../../../api/migrations/0002_entries_index.sql}}
```

Now each account's entries are next to each other, already sorted by id:

```text
Limit  (actual time=0.016..0.059 rows=51.00 loops=1)
  Buffers: shared hit=54
  ->  Index Scan using entries_account_id_id_idx on entries  (actual time=0.015..0.052 rows=51.00 loops=1)
        Index Cond: ((account_id = '00000000-0000-7000-8000-000000000042'::uuid) AND (id < '9223372036854775807'::bigint))
Execution Time: 0.075 ms
```

From 27.4 ms to 0.075 ms: about **365 times** faster. The more honest number is the one about buffers, the 8 KB pages it touched:
1441 before, 54 now. Time depends on the day. Work doesn't.

Two lines to look for in any plan:

- **`Index Cond`** is what the index answered. That's cheap.
- **`Filter`** is what had to be checked row by row afterwards. With a large "Rows Removed", it's your problem.

## Column order

The index is on `(account_id, id desc)`. Would `(id, account_id)` do?

> [!IMPORTANT]
> **Pause and predict**
>
> A phone book is sorted by last name, then first name. How do you find everybody called *Maria*?

You read the whole book. An index on `(id, account_id)` has the same problem: it's sorted by id first, so one account's entries
are spread all over it. The rule of thumb: **columns you compare with `=` come first, then the one you sort by or compare with
`<`.**

## The day my test was wrong

I wanted a test that fails if anybody drops this index. I added 50,000 entries, ran `explain`, and looked for the index's name. The
test failed, although the index was there:

```text
Limit  (cost=0.29..2.46 rows=51 width=48)
  ->  Index Scan Backward using entries_pkey on entries  (cost=0.29..2128.33 rows=50000 width=48)
```

I had given all 50,000 entries to *one* account. If nearly every row belongs to you, then walking backwards through all of them finds
51 of yours immediately. Postgres was right, and my test data was silly.

That's the real lesson of this chapter. The **planner** chooses using statistics about your data: how many rows, how many different
accounts, how they're spread. A plan seen on a toy table tells you about the toy table. The test now has 500 accounts with 100
entries each, and passes.

> [!WARNING]
> **Common mistake: an index on everything**
>
> Each index has to be updated by every insert, and takes space. In my experiment the table was 36 MB, and this one index 16 MB. Add an
> index when a query needs it, and not because a column looks important.

Our second index is there for `reconcile`, which looks up entries by transfer. Postgres makes an index for a primary key, and for a
`unique`, but **not** for a foreign key. People are often surprised by that.

> [!NOTE]
> **What could be different**
>
> - **`include (amount, balance_after, …)`** puts more columns into the index, so that Postgres doesn't need the table at all. Faster
>   reads, a bigger index. With 51 rows per page, we don't need it.
> - **Partitioning**: splitting `entries` into one table per month. It helps when you want to remove old data in one stroke. Ours
>   is never removed.

> [!TIP]
> **Try it**
>
> Ask for the plan of a query on your own tables:
>
> ```powershell
> & "C:\Program Files\PostgreSQL\18\bin\psql.exe" "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev" -c "explain (analyze, buffers) select * from entries order by created_at desc limit 5"
> ```
>
> With an almost empty database it's quick, whatever it does. Which word tells you that it wouldn't stay that way?

## Exercises

1. Predict the plan for `select * from entries where amount > 900`, then check it. Is an index on `amount` worth having?
2. Find the query behind `identify` in `auth.go`. Which index does it use, and who created it?
3. Login uses `where lower(email) = lower($1)`. Remove the `lower` around `email` in the query. Does the index still help? Do the tests
   notice?
4. On a busy table, `create index` blocks every insert until it's done. Find out how to avoid that, and why our `migrate` can't do it as
   it is.

<details>
<summary><b>Solution hints</b></summary>

1. If many rows match, Postgres reads the whole table, index or not: jumping back and forth costs more than reading straight through.
   An index pays off when it leaves *few* rows.
2. The primary key of `sessions`, `token_hash`. For API keys it's the one that `unique` made.
3. The index is on the *expression* `lower(email)`, so it can't help with a plain `email`. `TestDuplicateEmail` still passes, since the
   index enforces uniqueness either way. No test notices a user who registered as `Ada@…` and can't log in. Write it.
4. `create index concurrently`. It can't run inside a transaction, and our runner puts everything into one. Real migration tools let you mark
   a file as "no transaction".

</details>
