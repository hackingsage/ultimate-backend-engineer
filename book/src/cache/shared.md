# Shared Limits

> **Source:** `gateway/limit.go`, `gateway/cache.go`, `gateway/shared_limit_test.go` · **You'll learn:** why "read, decide, write" fails over a
> network too, using a cache without needing it, and why a wrong answer is worse than none.

In [Not So Fast](../gateway/limits.md) we left something open: with three gateways, everybody gets three times the limit, because each counts by itself. Now we have a memory that all of them can reach.

## The last token, twice

> [!IMPORTANT]
> **Pause and predict**
>
> The cache can `GET` and `SET`. So a gateway reads the bucket, checks whether there's a token, and writes back the bucket with one less. What goes wrong with two gateways?

You could sing it by now. Both read "one token left". Both take it. Both write "none left". It's the [lost update](../api/transactions.md) again, and this time it travels over the network.

In Postgres we had locks. A cache has something simpler: each command is done **as a whole**, with nobody in between. So the reading, deciding and writing have to be *one command*. That's why our cache has `TAKE`:

```go
{{#include ../../../gateway/limit.go:shared_limit}}
```

The rule behind it is worth remembering: **bring the decision to the data, and not the data to the decision.** It's why databases have `update … set balance = balance - 30`, and Redis has `INCR`.

## Using it without needing it

Look at `allow` again. If the cache gives an error, the gateway simply counts by itself, as it did before.

> [!IMPORTANT]
> **Pause and predict**
>
> The cache is gone. There are three possibilities: refuse everything, let everything through, or count alone. What does each one mean for a customer, and for somebody who guesses passwords?

Refusing everything turns a broken *helper* into a broken *service*. Letting everything through is an invitation: break the cache, and then guess as many passwords as you like. Counting alone is in between. For a few seconds the limits are three times as generous, and nobody notices.

Whenever you add something that's "only for speed", ask what happens without it, and *test* that. Many large outages began with a cache that had become indispensable without anybody deciding so.

## Slow is worse than gone

A dead cache is easy: the connection is refused at once. A *frozen* one is the dangerous kind, as we saw with the ledgers. The gateway would wait for it on every single request.

So there are two limits. One question may take 50 milliseconds, connecting included. And after a failure, nobody even *tries* for one second. Then a single request finds out whether the cache is back, while all the others still go without it. It's the [circuit breaker](../gateway/breaker.md), in its smallest form.

Without the second rule, a frozen cache would cost *every* request 50 ms. With it, it's one request per second.

The nodes help too. If you ask one node, and the leader of your key is frozen, it doesn't let you wait. It answers after 10 milliseconds: "nobody is in charge right now".

## The late answer

> [!IMPORTANT]
> **Pause and predict**
>
> We ask "is there a token for Ada?" and give up after 50 ms. The connection is fine, so we keep it for the next question: "is there a token for Bob?" Then an answer comes. Whose is it?

It's **Ada's**. The cache was only slow. Its answer to the first question arrives now, and we take it for the answer to the second one. From here on, every answer on this connection is off by one. Bob gets Ada's result, and Carol gets Bob's.

With rate limits, that's unpleasant. With "whose token is this?", it's a disaster: *you'd be logged in as somebody else.* It has happened, to large and famous services.

```go
{{#include ../../../gateway/cache.go:trip}}
```

The cure is a strict rule: after *any* error or timeout, the connection is closed and never used again. A new one costs a fraction of a millisecond.

## What it costs

| Reads per second through the gateway | Each counts alone | Shared |
|---|---|---|
| 1 client | 1,329 (1,184 to 1,833) | 1,019 (978 to 1,211) |
| 32 clients | 7,810 (7,691 to 8,124) | 5,568 (4,768 to 5,596) |

These are medians of three rounds, with the slowest and fastest, on the usual laptop. So the shared limits cost **a quarter to a third** of the throughput. Each request now makes one or two extra trips to the cache.

Is that worth it? With one gateway, certainly not: there's nothing to share. With three, it depends on what the limit is *for*. If "a bit too much" is good enough, let each gateway count to a third of the limit, and you need no cache at all. For password guessing, exactness is worth a millisecond.

> [!WARNING]
> **Common mistake: secrets as keys**
>
> The obvious name for a token's bucket is the token itself. Then every token that's in use would lie in the cache in readable form, for anybody who can look. We store a hash of it, just as the ledger does in Postgres.

> [!NOTE]
> **What could be different**
>
> **Borrowing in bulk.** A gateway takes 20 tokens at once, and hands them out by itself. Only one request in 20 asks the cache. In return, the limit gets a little less exact, and a gateway that dies takes its unused tokens with it.

> [!TIP]
> **Try it**
>
> Start the three nodes, each in a terminal of its own, in the `cache` folder:
>
> ```powershell
> go run . serve dev.json a
> ```
> ```powershell
> go run . serve dev.json b
> ```
> ```powershell
> go run . serve dev.json c
> ```
>
> With the ledgers from [One Door](../gateway/one-door.md) running, go to the `gateway` folder and start *two* gateways that share the cache:
>
> ```powershell
> $cache = '"cache": { "addresses": ["127.0.0.1:7001", "127.0.0.1:7002", "127.0.0.1:7003"] }, '
> (Get-Content dev.json -Raw).Replace('"listen"', $cache + '"listen"') | Set-Content shared1.json
> (Get-Content shared1.json -Raw).Replace(':8000', ':8010').Replace(':8001', ':8011') | Set-Content shared2.json
> go build -o gateway.exe .
> foreach ($n in 1, 2) { Start-Process .\gateway.exe "serve shared$n.json" -WindowStyle Hidden }
> Start-Sleep 2
> 1..12 | ForEach-Object {
>     $port = 8000, 8010 | Get-Random
>     try { Invoke-RestMethod "http://127.0.0.1:$port/v1/sessions" -Method Post -ContentType "application/json" -Body '{"email":"nobody2@example.com","password":"wrong horse"}' }
>     catch { "$port says $([int]$_.Exception.Response.StatusCode)" }
> }
> ```
>
> After ten attempts, *both* refuse, whichever you ask. When you're done: `Stop-Process -Name gateway`.

## Exercises

1. The gateway asks the cache once per limit, and not for all limits in one trip. Why? Think of a request that the first limit refuses.
2. Stop all three cache nodes while the two gateways run, and repeat the twelve attempts with a new email. What do you see now?
3. Both gateways fail to reach the cache for a second, and then it's back. What happened to the tokens that they counted alone?

<details>
<summary><b>Solution hints</b></summary>

1. All commands of one trip are carried out. A request that the address limit refuses would then also use up a token of the customer's allowance, although it never got through.
2. Each gateway counts by itself again, so you get more attempts in total. But the *ledger* also counts attempts per email, in Postgres, and refuses the eleventh. Two different protections, and one of them is still standing.
3. They're forgotten. The bucket in the cache doesn't know about them. For a moment, the limit was more generous, and that's the deal.

</details>
