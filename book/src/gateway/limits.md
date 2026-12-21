# Not So Fast

> **Source:** `gateway/limit.go`, `gateway/gateway.go`, `api/users.go` · **You'll learn:** token buckets, limits that can't be dodged by
> lying, forgetting millions of keys without searching, and protecting a single account.

Part I ended with a warning: our login lets you guess passwords as fast as the machine allows. Time to keep the promise.

## The bucket

"100 requests per second" sounds clear, until you ask what happens to somebody who sends 100 in the first millisecond and then nothing.

A **token bucket** has an answer that feels fair. Picture a bucket with room for 200 tokens. Each request takes one out. New ones drip in, 100 per second, and whatever doesn't fit is lost. So you may do a lot at once if you've been quiet, and over time you get your 100 per second.

> [!IMPORTANT]
> **Pause and predict**
>
> What do you have to store for each bucket? Most people say: the number of tokens, and the time of the last update. Can you do it with *one* value?

Store **when the bucket will be full again**. The number of tokens follows from that: if it'll be full in half a second, and 100 drip in per second, then 50 are missing. If that moment has passed, it's full.

```go
{{#include ../../../gateway/limit.go:allow}}
```

## Forgetting

Every address and every token gets a bucket. A million visitors are a million buckets, and an attacker can make up as many as they like. We have to forget the old ones.

A bucket that's full again is exactly like a new one, so we lose nothing by throwing it away. But *finding* the full ones means looking at all of them, while requests are waiting for the lock.

The trick is to use two maps. New entries go into `recent`. Every so often, `recent` becomes `older`, and the previous `older` is dropped **as a whole**. Nothing in it has been used for at least as long as it takes to fill a bucket, so everything in it is full. Nobody ever has to search.

Our first test for this kept one busy visitor going for a long time, and it passed. It also passed when we forgot buckets twice too early. A busy visitor's bucket is never dropped, so the test couldn't see it. The bug needs somebody who empties their bucket, goes quiet for a while, and comes back.

## Who is asking?

```go
{{#include ../../../gateway/gateway.go:limit}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> A limit per token is the fairest: each customer gets their share. Why isn't it enough?

Because nobody has checked the token yet. An attacker sends a *different made-up token* with every request, and each gets a fresh bucket. All of these requests reach the ledger, and each costs a database query. So the first limit has to be something that you can't make up.

Your address is such a thing, *if* you look in the right place. Many programs read it from the header `X-Forwarded-For`. But a header is something that the client writes. Put a new address in there each time, and the limit is gone. The only address that can't be invented is the one the connection itself comes from. The gateway uses that one, throws the client's header
away, and writes a new one for the ledger.

```go
{{#include ../../../gateway/limit.go:client_address}}
```

IPv6 needs an extra thought. An ordinary customer often gets not one address but 2⁶⁴ of them. So we count the whole block as one visitor.

## Ten guesses

Login and registration have a limit of their own, 10 per minute for each address. Every attempt costs the ledger 19 MiB and a processor core, so this protects the machine as much as the passwords.

> [!IMPORTANT]
> **Pause and predict**
>
> An attacker rents a thousand computers, and each guesses at *one* victim's password. What does our limit do?

Nothing useful: that's 10,000 guesses a minute, all within the rules. What these guesses have in common is the *account*, and the gateway doesn't know about accounts. The ledger does. So the second half of the protection belongs there:

```go
{{#include ../../../api/users.go:count_login}}
```

Three details carry the weight:

- **It counts first, and checks the password afterwards.** The other way round, a hundred guesses in the same instant would all see "no failures yet". We tested it with 30 at once: exactly 10 passwords are checked.
- **Emails without an account are counted too.** Otherwise the answer "too many attempts" would tell you who is a customer.
- **The counter is in Postgres**, so the three copies share it. One counter in each copy's memory would mean three times as many guesses.

### The price

This limit can be turned against you. Anybody who knows your email can fail ten times on purpose, and then *you* can't log in for 15 minutes. People who are already logged in notice nothing, but it's a real weakness. Counting first has a price, too: if twenty of your own programs log in as the same user in the same instant, with the right password, then some of them are refused, because nobody has been proven right yet. Programs should use API keys.

There's no free way out of the first problem:

- Show a puzzle instead of a refusal. It annoys people and slows machines down.
- Let a device that has logged in before keep its own allowance.
- Use a second factor, or passkeys. Then guessing the password isn't enough, and the limit can be generous.

> [!WARNING]
> **Common mistake: the gateway's gateway**
>
> If *our* gateway stands behind another one, say a cloud provider's, then every connection comes from that one address, and all the world shares a single bucket. Then you do have to read `X-Forwarded-For`, but only the part that *your own* outer gateway has added, and only if the connection really comes from it. Getting that wrong opens the hole again.

> [!NOTE]
> **What could be different**
>
> - **Counting per calendar minute**: one number, set to zero every minute. Simple. But somebody can send a whole minute's worth at 11:59:59 and another at 12:00:00.
> - **A shared count for several gateways.** With two gateways, everybody gets twice the limit, because each counts alone. That's what `g.cache` in `limit` is for. It's empty unless you configure a cache, and [Part IV](../cache/shared.md) builds one: a place where they can count together.

> [!TIP]
> **Try it**
>
> With the gateway running, guess a password twelve times:
>
> ```powershell
> 1..12 | ForEach-Object {
>     try { Invoke-RestMethod "http://127.0.0.1:8000/v1/sessions" -Method Post -ContentType "application/json" -Body '{"email":"nobody@example.com","password":"wrong horse"}' }
>     catch { [int]$_.Exception.Response.StatusCode }
> }
> ```
>
> About ten times 401, and then 429. (A few less, if you've just registered or logged in: those count too.) Who said the 429, the gateway or the ledger? How can
> you find out?

## Exercises

1. In `limit`, use `r.Header.Get("X-Forwarded-For")` for the address, and run `go test -run TestLimits .` What does it say?
2. Move `countLogin` in `api/users.go` behind the password check, so that it counts only failures. Run `go test -run ManyGuesses .` in the `api` folder.
3. Without a shared cache, the limits are per gateway, and you run three gateways behind a DNS name. What limit does an attacker get? And an ordinary customer?

<details>
<summary><b>Solution hints</b></summary>

1. The line "address, with a new forged address and a new token each time" fails: the fourth request gets 200.
2. All 30 passwords are checked instead of 10.
3. The attacker uses all three on purpose, and gets three times the limit. A customer usually stays with one, and gets the normal one. Limits that aren't shared favour those who try to get around them.

</details>
