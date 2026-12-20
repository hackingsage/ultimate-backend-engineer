# Trying Again, Safely

> **Source:** `gateway/retry.go`, `gateway/gateway.go`, `gateway/gateway_test.go` · **You'll learn:** which requests may be sent twice, how to
> be honest about the others, and how to keep retries from feeding an outage.

A copy died while it was working on a request. Two healthy ones are waiting. Simply send it again?

## What could it have done?

Everything depends on one question: **can it have arrived?**

> [!IMPORTANT]
> **Pause and predict**
>
> `POST /v1/accounts` goes to copy one, and the connection breaks before an answer comes. We send it to copy two. What's the worst that can happen?

Copy one had opened the account, and was cut off just before it could say so. Copy two opens another. The customer asked once and has two accounts. With a payment, they'd have paid twice.

So there are two kinds of failure, and they couldn't be more different:

- **No connection was made.** Nothing has arrived. Any request can go to another copy.
- **It may have arrived.** Then we may repeat it only if doing it twice does no harm.

```go
{{#include ../../../gateway/retry.go:repeatable}}
```

A request with an `Idempotency-Key` is the client's promise that repeating is fine, and in Part I the ledger learned to keep that promise. Look what we get for it now: a machine can die in the middle of a payment, and the customer sees a normal answer.

`DELETE` is the odd one out. The HTTP standard calls it idempotent, and it's true that the thing is gone either way. But the *answer* differs: the second one says 404. The client would be told that its successful request had failed.

### While the first one is still working

Here's the case I like best. Copy one isn't dead, only slow, perhaps waiting for a lock. After 4 seconds the gateway gives up on it and sends the payment to copy two. Now *both* are working on the same payment, at the same time.

> [!IMPORTANT]
> **Pause and predict**
>
> Why doesn't the customer pay twice? You wrote the line of SQL that prevents it.

`insert into idempotency_keys … on conflict do nothing`. Copy two's insert finds a key that isn't committed yet, so Postgres makes it wait until copy one has finished, or has given up. The two copies have never heard of each other. They meet in the database.

## Every case, written down

Rules like these are easy to get almost right. So the test is a table with one line for every case, and it counts what each copy *received*:

```go
{{#include ../../../gateway/gateway_test.go:retry_table}}
```

## Being honest

Sometimes we can't repeat, and can't know. Then the only thing left is to say so. Compare "502 Bad Gateway" with what our gateway says:

```text
the connection to the service broke; it may have worked; check before you send it again
```

There are three messages, for three different situations: it was never sent, it's safe to send it again, or it may have worked. The client's next step depends on which one it is, and nobody but the gateway can know.

Be careful whom you ask. Our first version looked at the *last* try only. Copy one received a payment and broke off, then copy two refused the connection, and so the client was told "the request was not sent". That's true for copy two, and a lie about the whole. A client who believes it may start again with a new key, and pay twice. What counts is whether **any** copy has seen it.

## The retry storm

In [Part II](../queue/retries.md) we met the **retry storm**: a service struggles, clients try again, and so it gets even more to do. A gateway is the perfect place to start one, since it can triple *everybody's* traffic at once.

> [!IMPORTANT]
> **Pause and predict**
>
> "At most 2 retries per request" sounds careful. All three copies are overloaded, and 1,000 requests per second come in. How many do the copies get?

Up to 3,000, exactly when they can handle the least. The limit per request is fine when *few* requests fail. It's a disaster when *all* of them do. So we need a limit on all retries together:

```go
{{#include ../../../gateway/retry.go:budget}}
```

Think of it as a savings account. Each request pays in a tenth of a coin, and a retry costs a whole one. On a normal day a few requests fail, and there's always enough. In an outage the savings are gone in a moment, and from then on only one request in ten is sent again. The copies get 10% more instead of 200% more.

```go
{{#include ../../../gateway/gateway_test.go:budget_test}}
```

> [!WARNING]
> **Common mistake: retries that you didn't know about**
>
> Go's HTTP client sends some requests again *by itself*: if a connection that was used before breaks, and the request is a `GET` or carries an `Idempotency-Key`. It's usually helpful. For us, it would be a retry that skips the budget and goes to the same sick copy. `try.go` switches it off. Whatever library you use, find out
> what it does behind your back.

> [!NOTE]
> **What could be different**
>
> - **Let the client do it.** It knows best whether it still wants the answer. But each client would need this whole chapter, and can't see the other clients' failures.
> - **Hedging**: if the first copy hasn't answered after a short while, ask a second one *without* giving up on the first, and take whichever is quicker. It makes the slowest requests much faster, for a little extra load. Only for requests that are safe to repeat, of course.

> [!TIP]
> **Try it**
>
> With the gateway and three copies running, and `$token` from Part I, send a steady stream of requests, and stop a copy in the middle of it:
>
> ```powershell
> $api = "http://127.0.0.1:8000/v1"; $failed = 0
> 1..300 | ForEach-Object {
>     if ($_ -eq 100) { Stop-Process -Id (Get-NetTCPConnection -LocalPort 8084 -State Listen).OwningProcess }
>     Start-Sleep -Milliseconds 25 # or our own limit, 50 per second for each token, would say 429
>     try { Invoke-RestMethod "$api/accounts" -Headers @{ Authorization = "Bearer $token" } | Out-Null } catch { $failed++ }
> }
> "failed: $failed"
> (Invoke-RestMethod "http://127.0.0.1:8001/metrics") -split "`n" | Select-String "gateway_retries|outcome=""bad"""
> ```

## Exercises

1. Make `repeatable` return `true` for everything, and run `go test -run "RetryRules|Chaos" .` What does each test tell you?
2. Set `maxRetries` to 0 and run the chaos test. Which failures come back?
3. A client sends an `Idempotency-Key` with `POST /v1/accounts`. The ledger ignores it there. What does our gateway do, and who is to blame?

<details>
<summary><b>Solution hints</b></summary>

1. The table shows exactly which rules are broken: the ones "without a key", and `DELETE`. The chaos test reports accounts that were opened twice.
2. Requests that were in progress at a copy when it died or froze, a few dozen in our run. The breaker and the health checks only protect the *next* ones.
3. It believes the client and may repeat the request, so the account can be opened twice. The header is a promise about the *service*, and the client made it without asking. Accepting the key on every `POST` would be the cure, and it belongs in the ledger.

</details>
