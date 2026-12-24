# Whose News Is It?

> **Source:** `webhooks/webhooks/ledger.py`, `webhooks/webhooks/api.py`, `webhooks/tests/test_api.py`, `webhooks/tests/test_ledger.py` ·
> **You'll learn:** how a service without users can know who's asking, an answer that tells strangers nothing, why the database must not
> wait for the network, a race on a limit, and a token that leaked into a log that wasn't ours.

Meera registers an address and says: "send me the news of account `01a2…`". Every payment, with its amount and the balance after it.
Before we agree, there's one question to answer. Is that *her* account?

## A service that knows nobody

This service has no users, no passwords and no accounts. The ledger has all that. How do we find out what the ledger knows?

We could copy its table of accounts, and then keep the copy up to date forever. We could read its database directly, and break whenever
its tables change. Or we could do what anybody else would: ask. The ledger has a route `GET /v1/accounts/{id}`, and it [answers only the
owner](../api/auth.md#the-check-that-gets-forgotten). Everybody else gets 404. So customers send us their ledger token, and we use it for
this one question:

```python
{{#include ../../../webhooks/webhooks/ledger.py:owns}}
```

Several of these lines are there because of something that could go wrong:

- **`uuid.UUID(account)`** lets nothing but an id into the path. The account comes from a stranger. With `../transfers`, we'd ask a
  different question than we think, with somebody's token.
- **`allow_redirects=False`**: a redirect says "ask over there". The token is meant for the ledger, and not for wherever it points.
- **Only 200 with an answer that we can read is a yes, and only 404 is a no.** 401 and 403 mean that the token is worth nothing. Everything else, also an answer that
  we've never seen before, means "we don't know".

```mermaid
sequenceDiagram
    participant M as Meera
    participant W as serve
    participant L as ledger
    M->>W: POST /v1/endpoints<br/>url, account, her token
    W->>L: GET /v1/accounts/01a2…<br/>with the same token
    alt it's hers
        L-->>W: 200
        W-->>M: 201, and the secret
    else it isn't, or it doesn't exist
        L-->>W: 404
        W-->>M: 422, one of these isn't yours
    else no answer in 3 seconds
        W-->>M: 503, try again
    end
```

`latest` asks one more thing when an endpoint is created: how far the account's news has got. [The next chapter](table.md) needs it to notice when
the very first events are lost.

We don't remember the answer. If Meera logs out, or takes an API key back, it counts here at the next request. The price is a question to
the ledger each time. That's fine for managing endpoints, which people do a few times a year. (The ledger can remember such answers for 5
seconds. [Part IV](../cache/tokens.md) shows how much care that takes, and how little it brought.)

## All of them once, one of them later

An endpoint can have up to 100 accounts. When it's created, every one of them must pass:

```python
{{#include ../../../webhooks/webhooks/ledger.py:owns_all}}
```

`asyncio.gather` asks five at once and waits for all five. Then come the next five. And in `get`, `self.places` lets at most 20 questions
go out at the same time, for all customers together. So somebody with 100 accounts can't take all the places, and our service can't run
over the ledger.

> [!IMPORTANT]
> **Pause and predict**
>
> Later, Meera wants to look at her endpoint. It has 100 accounts. How many of them do we have to ask about?

One. When the endpoint was made, all its accounts belonged to the same person, because one token opened all of them. The ledger never
gives an account to somebody else, and nobody can change the list of an endpoint. So whoever owns one of them, owns them all.

```python
{{#include ../../../webhooks/webhooks/api.py:must_own}}
```

## Nothing for strangers

Bob has the id of Meera's endpoint, from an old email perhaps. He asks for it with his own token, and gets 404, "no such endpoint". For an
id that he made up, he gets the same 404 with the same words. You know that [from the ledger](../api/auth.md): "you may not see this"
would admit that it exists.

But look at `my_endpoint` again. If there's no such endpoint, we don't answer at once. We ask the ledger about an account that we've just
made up. That looks like a waste.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose we left that out, and answered 404 as soon as the database finds nothing. Both answers would still be the same 404. How could
> Bob tell them apart?

In at least three ways. With a token that's no good: 401 if the endpoint exists, because then we ask the ledger, and 404 if it doesn't.
When the ledger is away: 503 or 404. And with a clock: one answer takes a trip to the ledger longer than the other. So we make the trip in
any case, and `test_strangers_cant_tell_whether_it_exists` compares all of it, also the number of questions that the ledger got.

When Meera *creates* an endpoint, a wrong account gets a different answer, `422 unknown_account`: "one of these accounts doesn't exist, or
isn't yours". It doesn't say which one, and not which of the two.

## When the ledger is away

Then we can't tell who's asking, and `must_own` says so: `503`, with `Retry-After`. Letting people in "for the moment" would be a door
that anybody can open by waiting for a bad day.

And the deliveries? They go on. `read` and `deliver` never ask the ledger anything. Who gets which news was decided when the endpoint was
created. So customers can't change anything for a while, and still hear about every payment.

## The database doesn't wait for the ledger

There's one more thing in `my_endpoint`, and it's easy to miss. The `async with database()` block ends *before* `must_own`.

A connection to Postgres is something rare. `serve` has 10. If we held one while we ask the ledger, ten requests to a slow ledger would
hold all ten. The eleventh, which doesn't need the ledger at all, would find none. One slow service would have stopped another one that's
perfectly healthy. So the rule is: **never hold a database connection while you wait for somebody else.** You'll see it again in
`deliver`, where "somebody else" is a stranger who may take 15 seconds.

`test_the_ledger_holds_no_connection` freezes the ledger, lets ten requests wait for it with a pool of only four connections, and then
asks for the metrics. They must come within two seconds.

## Ten, and not eleven

An account may have at most 10 endpoints. (Without a limit, one transfer could be turned into any number of calls.) Checking that sounds
simple: count, and if there are ten, say no.

```python
{{#include ../../../webhooks/webhooks/api.py:create}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> An account has 9 endpoints. Two requests arrive at the same moment, and there's no lock. What does each of them count?

Both count 9, both are allowed, and the account has 11. It's the [lost update](../api/transactions.md#the-version-that-loses-money) from
Part I. There, we locked the row of the account. Here, we have no such row: the accounts live in the ledger's database.

So we lock something that isn't a row. `pg_advisory_xact_lock` takes a number, and Postgres makes sure that only one transaction at a time
holds the lock with that number. It doesn't care what the number means. We make one out of the account's id, with `hashtextextended`. (If
two ids ever give the same number, two strangers wait for each other for a moment. That's all.) At the commit, the lock is gone.

The accounts are sorted, for a reason that you know as well: two requests with the accounts A and B, in different orders, would otherwise
each hold one lock and wait for the other's. That's a [deadlock](../api/transactions.md#the-version-that-gets-stuck).

```python
{{#include ../../../webhooks/tests/test_api.py:limit_race}}
```

Sixteen at once, half of them in the other order: exactly ten get through.

## The token in somebody else's log

We don't store tokens. We don't log them either: no line of our code writes one down. So we were done, until a test sent a few *broken*
requests, and then looked for the token in everything that had been logged.

It was there. Not in a line of ours. `aiohttp`, the library that reads the requests, had written it. When it gets a request that isn't
proper HTTP, it logs the error, and the error quotes the line that it didn't like. A client that sends `Authorization : Bearer ses_…`,
with a space before the colon, has a small bug. And with that small bug, its token went into our log file, where many more people can read
it than should.

```python
{{#include ../../../webhooks/webhooks/api.py:quiet}}
```

A **filter** in Python's `logging` sees each record before it's written, and may change it. Ours keeps the message, "Error handling
request", and drops the exception with its quote. All other errors keep theirs.

> [!WARNING]
> **Common mistake: "we never log tokens"**
>
> You know what *your* code logs. You don't know what your libraries log, least of all when something goes wrong. So don't read the code
> to find out. Send a secret through the system, including broken requests and errors inside, and then search everything that came out.
> That's what `test_no_token_in_answers_and_logs_and_secrets_only_twice` does.

## A table of strangers

Every route needs these checks, and one that has been forgotten looks perfectly fine to its owner. So the test asks as everybody else, for
every route, in one table. It's the idea [from Part I](../api/auth.md), with a new column:

```python
{{#include ../../../webhooks/tests/test_api.py:matrix}}
```

The assertion at the end is the important one. If you add a route and forget the table, the test fails. For each row, the test then asks
as Bob, without a token, with nonsense instead of a token, with a revoked one, and while the ledger is broken. After all that, nothing in
the database may have changed. Only then comes the owner.

> [!NOTE]
> **What could be different**
>
> - **A signed token** that we could check ourselves, a [JWT](../api/auth.md#why-not-jwt). No question to the ledger, but also no way to
>   notice that somebody has logged out. And it would say who somebody is, not which accounts are theirs.
> - **A token just for us.** Meera's token can move money, and she hands it to a service that only wants to know who she is. Big systems
>   let the ledger issue a second, weaker one for such cases. Here, both services belong to the same company.
> - **Ownership that can change.** If accounts could be passed on to somebody else, "one is enough" would be wrong. We'd have to hear
>   about the change, and end the endpoint.

> [!TIP]
> **Try it**
>
> With the programs from [the first chapter](first-call.md) running, be a stranger:
>
> ```powershell
> $bob = @{ email = "bob@example.com"; password = "nothing to hide" }
> Send "$ledger/users" $bob
> $bobs = (Send "$ledger/sessions" $bob).token
> curl.exe -s "$hooks/endpoints/$($endpoint.id)" -H "Authorization: Bearer $bobs"
> curl.exe -s "$hooks/endpoints/$([guid]::NewGuid())" -H "Authorization: Bearer $bobs"
> ```
>
> Then stop the ledger with Ctrl+C, and ask again, as Bob and as Meera. What do you get, and does it tell Bob anything?

## Exercises

1. In `create`, remove the statement with `pg_advisory_xact_lock`. Run
   `.venv\Scripts\python -m unittest tests.test_api -k also_at_once`. (Set `TEST_DATABASE_URL` first, see below.) How many get through?
2. Put the lock back, and in `read_accounts`, replace `sorted(accounts)` by the order in which they came:
   `list(dict.fromkeys(read_uuid(a) for a in value))`. What does the same test say now?
3. In `listen`, remove the line with `addFilter`, and run the tests with `-k no_token`. What does the message show you?

For the tests: `$env:TEST_DATABASE_URL = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_test"`.

<details>
<summary>Solution</summary>

1. Sometimes more than ten. In four runs, I saw 12 and 11 get through, and twice the test passed. A race that you see only now and then is
   the usual kind, so run it several times.
2. It fails every time. Requests wait for each other in a circle, and Postgres ends such a circle by breaking off one of them. Those
   customers get `503` instead of `409`. In four runs, five to seven of the sixteen did, and once only nine endpoints were created.
   Nothing is wrong in the database. But we'd be refusing people for no reason.
3. `'ses_alice-token' unexpectedly found in …`, and then everything that was answered and logged. Search it for `Error handling request`:
   below it is the line with the token.

</details>
