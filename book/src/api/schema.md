# Tables, Constraints and Migrations

> **Source:** `api/migrations/0001_init.sql`, `api/migrate.go`, `api/helpers_test.go` · **You'll learn:** double-entry
> bookkeeping, letting the database refuse bad data, ids, migrations, and testing against a real database.

Code gets rewritten every few years. Data stays. So let's design the tables before the handlers.

## Double entry, in five minutes

Accountants solved our problem more than 500 years ago. Their rule: **money never appears or disappears, it only
moves.** So every movement is written down twice, once where it leaves and once where it arrives:

| Account | Amount | Balance after |
|---|---|---|
| Alice | −30 | 70 |
| Bob | +30 | 30 |

The two amounts add up to zero. So do the amounts of *every* transfer, and so does the whole ledger. One addition tells
you whether a million transfers were recorded correctly.

> [!IMPORTANT]
> **Pause and predict**
>
> If money can only move, how does the first rupee get in?

From a special account that's allowed to go below zero. We call it the **system account**, one per currency. A deposit
of 100 moves 100 from the system account to Alice, which leaves it at −100. That number is useful: it's exactly how
much money has come in.

## The tables

```sql
{{#include ../../../api/migrations/0001_init.sql:accounts}}
```

```sql
{{#include ../../../api/migrations/0001_init.sql:transfers}}
```

**`bigint`, not a float.** In floating point, `0.1 + 0.2` is `0.30000000000000004`. Counting paise as whole numbers
makes the problem disappear, and a `bigint` can hold about nine quintillion of them.

**The balance is stored twice**, in a way. You could always compute it by adding up an account's entries. We also keep
it in `accounts.balance`, because adding up ten million rows to answer "how much do I have?" is slow. Two copies can
disagree, so [a later chapter](operations.md) adds a command, `reconcile`, that checks them against each other.

## Let the database say no

Look at this line again:

```sql
constraint user_balance_not_negative check (user_id is null or balance >= 0)
```

Our Go code checks that Alice has enough money before it moves any. So why check again?

Because the Go code is *today's* Go code. Next year somebody writes a second program, or a quick repair script, or a
bug. The constraint doesn't care who is asking. I think of it like this: code checks give **good error messages**, and
constraints give **guarantees**.

The same thinking protects history:

```sql
{{#include ../../../api/migrations/0001_init.sql:immutable}}
```

An entry is a statement about the past, so it can't be edited. If a transfer was a mistake, you add another one in the
opposite direction. The books then show the mistake *and* the correction, which is what an auditor wants to see.

> [!WARNING]
> **Common mistake: thinking a trigger is a security wall**
>
> Our program owns these tables, so it could drop the trigger and then do as it liked. The trigger stops accidents, not
> attackers. For a real wall, let one database login create the tables and give the program another that may only read
> and insert.

## Ids that nobody can guess

With ids like 1, 2, 3, anybody can see how many users you have and try the next number. A UUID is 128 bits, and nobody
guesses one.

Plain random UUIDs have a cost, though. They land all over the index, so a big table keeps touching cold pages on every
insert. **Version 7** starts with the time, so new rows land next to each other. Postgres 18 has `uuidv7()` built in,
and that's the reason we need 18.

The time has a price of its own: anybody who sees an id can read from it, to the millisecond, when the row was made. Give someone your
account's id, and they learn when you opened it. For us that's fine. Where it isn't, use a random UUID and pay for the slower inserts.

> [!IMPORTANT]
> **Pause and predict**
>
> `entries` uses a simple counter for its id, not a UUID. Why is that fine here, and what do we gain?

Nobody can fetch an entry by its id, so there's nothing to probe. And a counter gives the entries of one account a
strict order, which we'll use to [turn pages](api-design.md). (It does leak a little: the gap between two of your
entries tells you how busy the whole ledger is. For us, that's acceptable.)

## Migrations

The tables will change, and every copy of the database has to change the same way. So the changes are numbered files,
and the database remembers which ones it has seen:

```go
{{#include ../../../api/migrate.go:migrate}}
```

`//go:embed` puts the SQL files inside the program, so there's nothing to forget when you deploy it.

Now imagine you start three copies of the server at once, and each runs `migrate` first. Without protection, all three
would try to create the same table. `pg_advisory_xact_lock` is a lock on a *number*, with a meaning only we know. The
first copy gets it, the others wait, and then they find nothing left to do.

Everything happens in **one transaction**. If the third file has a mistake, the first two are undone as well. In
Postgres that even works for `create table`. In many other databases it doesn't, and a failed migration can leave you
halfway.

> [!NOTE]
> **What could be different**
>
> - **A migration tool** such as goose, golang-migrate or Atlas. They add ways to undo a migration, and some check that
>   old files weren't edited. Ours fits on one screen, and you can read all of it.
> - **An ORM** that writes the SQL for you from your Go types. Pleasant for simple screens. But this project depends on
>   exactly which rows are locked and in which order, and I want to *see* that.

## Testing against a real database

The tests don't use a fake. A fake would let us insert a negative balance, and then our best protection would be
untested.

```go
{{#include ../../../api/helpers_test.go:test_pool}}
```

Each test gets a **schema** of its own, which is a folder of tables inside the database. Postgres looks for tables in
the schema named by `search_path`, so our SQL doesn't change at all. Tests can run side by side without seeing each
other.

> [!TIP]
> **Try it**
>
> Open a SQL prompt:
>
> ```powershell
> & "C:\Program Files\PostgreSQL\18\bin\psql.exe" "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
> ```
>
> Now try to cheat:
>
> ```sql
> insert into accounts (name, currency, balance) values ('x', 'XYZ', 0);
> delete from entries;
> ```
>
> Both are refused, the second one even when the table is empty. Type `\q` to leave.

## Exercises

1. Write a query that returns the sum of all balances for each currency. What must the answer always be?
2. Delete the advisory lock from `migrate` and run `go test -run MigrateConcurrently -count=5 .` What do you see?
3. Add a migration `0003` that gives accounts a `closed_at` column. Should a closed account be allowed a balance? Write
   that rule as a constraint.
4. The rule "the two entries of a transfer add up to zero" isn't a constraint. Why can't a `check` express it? How could
   the database enforce it anyway?

<details>
<summary><b>Solution hints</b></summary>

1. `select currency, sum(balance) from accounts group by currency`. Always zero, because the system accounts are
   included.
2. Errors about something that already exists. Two copies both saw "no table yet", and both tried to create it.
3. `check (closed_at is null or balance = 0)`.
4. A `check` sees one row at a time, and this rule is about two. A *deferred constraint trigger* can look at the whole
   transfer when the transaction commits. Or put both sides in one row: a table with `from`, `to` and `amount` can't be
   unbalanced, but then every history query has to look in two columns.

</details>
