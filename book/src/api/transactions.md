# Transactions: Losing Money on Purpose

> **Source:** `api/races_test.go`, `api/transfers.go`, `api/transfers_test.go` · **You'll learn:** what a transaction
> does and doesn't protect you from, lost updates, row locks, deadlocks, and how to test for races.

This is the most important chapter in Part I. We'll write a transfer that looks correct, and watch 30 rupees vanish.

## What a transaction promises

A transfer changes two balances and adds three rows. If the program dies in the middle, we can't have *some* of that.
A **transaction** makes a group of statements all-or-nothing: `begin`, do things, `commit`. If anything goes wrong
before the commit, it's as if nothing happened.

That answers question 3 from [the big picture](../start/big-picture.md): what if it stops halfway? Many people believe
it also answers question 2: what if two happen at once?

Let's see.

## The version that loses money

Here's a transfer, inside a transaction, the way many people write it first: read the balance, do the arithmetic in Go,
and write the result.

I've written the steps of *two* transfers one after the other, so you can see exactly how they overlap:

```go
{{#include ../../../api/races_test.go:lost_update}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> A and B start with 100 each, and C with 0. Transfer one moves 30 from A to C. Transfer two moves 50 from B to C. Both
> commit, without an error. What does C hold at the end?

It should hold 80. It holds **50**.

```mermaid
sequenceDiagram
    participant One as Transfer one (+30)
    participant C as Account C
    participant Two as Transfer two (+50)
    One->>C: read: 0
    Two->>C: read: 0
    One->>C: write 0 + 30, commit
    Two->>C: write 0 + 50, commit
    Note over C: 50. The 30 is gone.
```

Transfer two did its sum with a number that was no longer true. This is called a **lost update**. Notice what *didn't*
help: both were proper transactions, both succeeded, and no error appeared anywhere. The total went from 200 to 170, and
only the ledger's own arithmetic can tell.

Why does Postgres allow it? Because its default **isolation level**, *read committed*, promises only that you never see
uncommitted data. It doesn't promise that what you read stays true.

## Locking the rows

The cure is to say "I'm going to change this row" at the moment you read it:

```sql
select balance from accounts where id = $1 for update
```

`for update` locks the row until the transaction ends. A second transaction asking for the same row waits, and then
reads the **new** balance. The two transfers now take turns on account C, while transfers between other accounts carry
on undisturbed.

> [!IMPORTANT]
> **Pause and predict**
>
> Every transfer locks two rows. Alice pays Bob while Bob pays Alice. Each transfer locks its *source* first. What
> happens?

## The version that gets stuck

```go
{{#include ../../../api/races_test.go:deadlock}}
```

Transfer one holds A and waits for B. Transfer two holds B and waits for A. Neither can ever continue. This is a
**deadlock**.

Postgres looks for such circles once somebody has waited for a second, and ends one of the transactions with error
`40P01`. So nothing hangs forever, but a customer gets an error and everybody lost a second.

The fix is almost disappointingly simple: **everybody locks in the same order.** If both transfers lock the smaller id
first, one gets it, and the other waits *without holding anything the first one needs*. A circle can't form.

## The real thing

```go
{{#include ../../../api/transfers.go:post_transfer}}
```

Find these in the code:

- `order by id for update` is both fixes in one line.
- Every check that depends on a balance or an owner comes **after** the lock. Before it, the answer could change under
  us.
- `from == to` is refused. Otherwise the two locks would be the same row, and `target` would be missing.
- "Doesn't exist" and "isn't yours" give the same answer for the source account, so nobody can use transfers to find out
  whose accounts exist.
- The limit check is written `target.Balance > math.MaxInt64-amount`. The obvious `target.Balance+amount >
  math.MaxInt64` is never true, because the addition wraps around to a negative number first.

> [!WARNING]
> **Common mistake: doing slow things while holding a lock**
>
> Never send an email or call another service between the lock and the commit. If that call takes five seconds, everybody
> who wants this account waits five seconds too. Keep a transaction down to database work only.

## Proving it

The step-by-step tests show one overlap. Reality has thousands, so this test throws many transfers at few accounts:

```go
{{#include ../../../api/transfers_test.go:concurrent}}
```

It can't know *which* transfers succeed, since that depends on timing. It checks what must be true anyway: the total, no
negative balances, and entries that match. Such a fact is called an **invariant**. Looking for them is a habit worth
building.

A test like this is only worth something if it fails when the code is wrong. So I removed `for update` and ran it. It
failed at once, with requests answering 500.

> [!IMPORTANT]
> **Pause and predict**
>
> Why 500, and not a wrong total?

Because of the `check` constraint from the last chapter. Two transfers read the same stale balance, both decided there was
enough, and the second would have pushed the account below zero. Postgres refused. The lock prevents the problem, and the
constraint catches it if the lock is ever lost. That's why we have both.

> [!NOTE]
> **What could be different**
>
> - **`update accounts set balance = balance - 30 where id = $1 and balance >= 30`.** A single statement reads and writes
>   in one step, so nothing gets lost. For simple cases this is the best answer. We lock first because we check owners and
>   currencies and store `balance_after`. The order of the two updates would still matter for deadlocks.
> - **Serializable isolation.** Postgres can guarantee that the result is the same as running the transactions one by one.
>   It does so by aborting some of them, and your code must be ready to run those again. Excellent when the rules are too
>   complicated for locks.
> - **Optimistic locking.** Give each row a version number, and update only if it hasn't changed. Good when two people
>   rarely touch the same row. A busy account would retry over and over.

> [!TIP]
> **Try it**
>
> Watch the two broken versions. Then delete the words `for update` in `transfers.go` and run the second line:
>
> ```powershell
> go test -run "Naive|Unordered" -v .
> go test -run ConcurrentTransfers .
> git checkout -- transfers.go
> ```

## Exercises

1. Open two `psql` windows and cause the deadlock by hand, with `begin` and `select … for update`. Which window gets the
   error?
2. Change `order by id for update` to `for update` and run the concurrent test a few times. Does it fail? What does that
   tell you about testing for deadlocks?
3. All deposits in one currency lock the same system account. What does that mean for a thousand simultaneous deposits?
   Think of a way to spread them out.
4. Rewrite `postTransfer` with serializable isolation and no `for update`. What do you have to add around it?

<details>
<summary><b>Solution hints</b></summary>

1. Each window looks for a circle after it has waited for a second. The first one to find it ends itself, so usually it's
   the one that closed the circle: when the other window looked, there was no circle yet.
2. It may well pass. Postgres will often visit two rows in the same order anyway, so the bug waits for a different query
   plan. Passing tests don't prove the absence of races. That's why the rule is written into the query.
3. They take turns, one at a time. Use several system accounts per currency and pick one at random. Their *sum* is still
   the number you want.
4. A loop that runs the whole transaction again on error `40001`, with a limit on the number of tries.

</details>
