# Whose Token Is This?

> **Source:** `api/tokencache.go`, `api/tokencache_test.go`, `api/races_test.go` · **You'll learn:** why deleting isn't enough, answers with a seal, a
> thousand identical questions, and the hardest promise of a cache: that something is over.

Every request to the ledger begins with a question to Postgres: whose token is this? The answer hardly ever changes. It's a perfect thing to remember, for 5 seconds, say.

And Part I made a promise: *logging out really logs you out.* Not "in up to 5 seconds". At once.

## Just delete it

When Ada logs out, we delete her session in Postgres, and the remembered answer in the cache. The next request finds nothing in the cache, asks Postgres, and gets "unknown". Done?

> [!IMPORTANT]
> **Pause and predict**
>
> Find a way in which Ada's token still works after that. You need one other request, and it has to be slow.

```go
{{#include ../../../api/races_test.go:deleting_is_not_enough}}
```

A slow request had already asked Postgres, *before* the logout, and got "it's Ada". Then it stood still for a moment. Meanwhile Ada logged out, and everything was deleted. Now the slow request goes on, and does what it always does: it stores its answer in the cache. The dead token is alive again.

The trouble with deleting is that it leaves **nothing** behind. And "nothing" can't tell the slow request that it's too late.

## Leave a note

So we don't delete. We write: *this one is over.*

```go
{{#include ../../../api/tokencache.go:over}}
```

And an answer may only be stored where there's *nothing yet*, with `SET … NX`. The slow request comes along, finds the note, and can't store anything.

> [!IMPORTANT]
> **Pause and predict**
>
> The note disappears by itself after 10 seconds. Why is that long enough? And what would be wrong with 3?

An answer lives for 5 seconds at most, counted from when Postgres was *asked*. When the note is gone, every answer from before the logout is older than that, and nobody believes it any more. With 3 seconds, a slow request could wait until the note has disappeared and then store an answer that's still good for 2 seconds.

It's called a **tombstone**, and you'll meet it in every system that has copies. "It's gone" is a piece of information. It has to be written down like any other.

## The same question, a thousand times

Ada's program sends 500 requests at once. The remembered answer has just expired. What do all 500 do? They ask Postgres, at the same moment, all the same thing. It's called a **stampede**, and it's how many caches have brought down the database that they were protecting.

One should ask, and the others should wait for its answer. That's easy, isn't it?

> [!IMPORTANT]
> **Pause and predict**
>
> Request 1 asks Postgres, and the answer is on its way. Now Ada logs out, and *waits until that's confirmed*. Then she sends request 2. It sees that request 1 is already asking the same thing, and waits for its answer. What does it get?

"It's Ada." Request 1 had asked *before* the logout. Request 2 was sent *after* it, and lives off an old answer. Our own optimisation has broken our promise.

The solution is to think of flights. You may join one that's still at the gate. You can't board one that's **in the air**. Whoever comes later waits for the next flight, together with everybody else who comes meanwhile:

```go
{{#include ../../../api/tokencache.go:flights}}
```

When 500 requests came at once, Postgres was asked **once**, and the cache four or five times.

## Can you trust your own notes?

Look at what we're storing: *who somebody is, and whether they're an admin.*

> [!IMPORTANT]
> **Pause and predict**
>
> Somebody gets hold of the cache's password. They can't read any passwords or money there. What's the worst that they can do?

They write: "token X belongs to Ada, who is an admin". The ledger reads it and believes it. A cache "with nothing important in it" has turned into the master key to everything.

So each answer gets a **seal**: a signature that can only be made with a key that only the ledgers know.

```go
{{#include ../../../api/tokencache.go:seal}}
```

Notice what goes into the signature. Not only the answer, but also the **token** that it belongs to. Otherwise I could take the genuine, properly signed answer for the admin's token, and copy it to the place of mine. And the **time**, or I could keep an old answer, and put it back after the logout.

A signature says that something is genuine. It doesn't say that it's *yours*, or that it's *still true*. You have to put that in yourself.

## Was it worth it?

All this work saves one question to Postgres for each request. Here's what it brings, on our laptop, in five rounds:

| Reads per second | Without the cache | With the cache |
|---|---|---|
| 1 client | 2,082 (1,726 to 2,785) | 2,103 (1,302 to 2,791) |
| 32 clients | 11,404 (10,325 to 15,461) | 11,362 (9,634 to 13,209) |

**Nothing.** The two columns are the same, within the noise.

> [!IMPORTANT]
> **Pause and predict**
>
> How can that be? We've taken away half of the questions to Postgres.

And added a question to the cache. Here, Postgres is on the same machine, has the row in its memory, and finds it with an index. It answers just as quickly as our cache does. We've replaced one quick question by another.

So when does a cache help? When the original is **far away**, **slow to work out**, or **too busy**. The last one is the most common reason in practice: a dozen ledgers and one Postgres that can't keep up. There, the cache makes nobody faster. It lets the database breathe.

We didn't switch it on by default. It's extra code, extra machines, and a promise that has become a little weaker, and in our situation it brings nothing. Knowing how to build something and deciding *not* to use it is a perfectly good result.

> [!WARNING]
> **Common mistake: caching "no"**
>
> Somebody comes with an unknown token, and we remember "unknown". Now a token is *created*, and for 5 seconds it doesn't work, because we remember that it doesn't exist. And anybody can fill the cache with made-up tokens. We store only what's there.

> [!NOTE]
> **What's left**
>
> If the note itself gets lost, the token can live for up to 5 seconds more. That can happen if a cache node dies at that very moment, if the cache can't be reached, or if the ledger revokes a key and loses its connection to Postgres before it hears that it worked. The ledger keeps trying for 5 seconds, and writes a warning to its log. If even that is too much for you, don't cache tokens. Not every problem should be solved with more cleverness.

> [!TIP]
> **Try it**
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -run "DeletingIsNotEnough|MarkerStops|RushCauses|Forged" -v .
> ```
>
> (In the `api` folder.) To switch it on in the ledger, set `CACHE_ADDRS`, and a `CACHE_KEY` of at least 32 characters, the same one for all ledgers.

## Exercises

1. In `over`, add `"NX"` to the command, and run `go test -run Marker .` What happens to Ada's token?
2. In `sign`, remove the line `mac.Write(hash)`, and run `go test -run Forged .` Describe the attack in one sentence.
3. We remember for 5 seconds. With 60, nearly every question would be answered by the cache. What would get worse?

<details>
<summary><b>Solution hints</b></summary>

1. If there's an answer in the cache, the note isn't written, because there *is* something already. The token goes on working until the answer expires.
2. Somebody who can write to the cache copies the admin's answer to the place of their own token, and is the admin.
3. Every way in which something can go wrong lasts twelve times as long: a lost note, a change made directly in the database, a stolen token. And the note would have to live for longer, too.

</details>
