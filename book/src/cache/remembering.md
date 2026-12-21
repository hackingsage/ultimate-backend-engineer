# Remembering on Purpose

> **Source:** `cache/node.go`, `cache/main.go`, `cache/one.json` · **You'll learn:** what a cache is for, what must never be in one, and why
> every cache is a promise to be wrong sometimes.

On every single request, our ledger asks Postgres: whose token is this? A busy program with one token asks the same question a thousand times per second, and gets the same answer a thousand times.

It could write the answer down.

That's all a **cache** is: an answer that you keep, because you expect the same question again. You've used caches all your life. The phone number that you know by heart is one. It's quicker than looking it up. And one day it's wrong, because your friend has a new number and nobody told your memory.

## The price

> [!IMPORTANT]
> **Pause and predict**
>
> The original answer lives in Postgres. The cache has a copy. Name the one thing that can go wrong with *every* cache, however well it's written.

The original changes, and the copy doesn't. From then on, the cache gives a wrong answer, quickly and with great confidence.

You can make that rarer and shorter. You can't make it go away, unless you ask the original each time, and then you don't need the cache. So the first question isn't "how do I make it fast?". It's: **how wrong may this be, and for how long?**

| | How wrong may it be? | In a cache? |
|---|---|---|
| The logo of the home page | for a day | yes |
| How many people liked a photo | for a minute | yes |
| Whose token is this? | a few seconds, *if* logging out still works | with care, in [a chapter of its own](tokens.md) |
| How much money is in the account? | not at all, when you spend it | **never** |

Look at the last line. Our ledger could answer "how much do I have?" from a cache, and be a second out of date. But the same number, used to decide whether a payment is allowed, would let people spend money twice. The code that reads a cached number often can't see what it'll be used for. So we keep balances out of it altogether.

## Why a program of its own?

The ledger could keep a map in its memory. That's the fastest cache there is, and often the right one.

> [!IMPORTANT]
> **Pause and predict**
>
> We run three ledgers behind a gateway. Each has a map of its own. Ada logs out, and the gateway sends that request to ledger one. What do the other two know?

Nothing. They go on believing in the token. And the rate limits of the gateways have the same trouble: three gateways with a map each let through three times as much.

So we want *one* memory that all of them can reach. It's slower than a map, because every question takes a trip over the network. It's shared, and that's the point.

And once it's shared by everybody, it must not be on one machine that can fail. That's what makes this project hard, and most of this part is about it.

## A first conversation

Here's what our cache can do:

| Command | Does |
|---|---|
| `GET key`, `SET key value`, `DEL key` | read, write, delete |
| `SET key value EX 10` | write, and forget it after 10 seconds |
| `SET key value NX` | write only if there's nothing yet |
| `EXPIRE key 10`, `TTL key` | set or ask for the remaining time |
| `INCR key` | add one to a number |
| `TAKE key 60 5` | take a token from a bucket: 60 per minute, and room for 5 |

> [!TIP]
> **Try it**
>
> In the `cache` folder, start a single node:
>
> ```powershell
> go run . serve one.json one
> ```
>
> Wait about three seconds. In [Voting](voting.md) you'll learn why even a lonely node needs a moment before it dares to answer. Then, in a second terminal:
>
> ```powershell
> go run . cli 127.0.0.1:7000 SET greeting hello
> go run . cli 127.0.0.1:7000 GET greeting
> go run . cli 127.0.0.1:7000 SET short-lived hello EX 3
> go run . cli 127.0.0.1:7000 TTL short-lived
> Start-Sleep 3
> go run . cli 127.0.0.1:7000 GET short-lived
> go run . cli 127.0.0.1:7000 INCR visits
> go run . cli 127.0.0.1:7000 INCR visits
> ```

> [!WARNING]
> **Common mistake: a cache to hide a slow query**
>
> A page takes three seconds, somebody puts a cache in front, and now it takes three seconds only sometimes: whenever the cache is empty, for example right after a restart, when everybody comes back at once. Fix the query first. An index has no wrong answers. You learned how in [Indexes and Query Plans](../api/indexes.md).

> [!NOTE]
> **What could be different**
>
> - **Redis or Valkey.** For real work, use one of them. They speak the language that we'll implement, they're faster, and they've been tested by half the internet. After this part you'll know what their settings mean, and what they *don't* promise.
> - **HTTP caching.** For pages and images, a header such as `Cache-Control: max-age=3600` lets the browser remember the answer. It's the only cache that costs you nothing at all.

## Exercises

1. Think of an app that you use. Which three answers would you cache, for how long, and what would a user notice when they're wrong?
2. `GET visits` returns text. Why does `INCR` work on it anyway? Try `INCR greeting`.
3. Stop the node with Ctrl+C, start it again, and ask for `greeting`. Is that a bug?

<details>
<summary><b>Solution hints</b></summary>

1. If you can't say what a user would notice, find out before you cache it.
2. A value is just bytes. `INCR` reads them as a number, and says "value is not an integer" if they aren't one.
3. It's gone, and it isn't a bug. The cache keeps nothing on the disk except its votes. Everybody who uses it must be able to live with an empty one.

</details>
