# Forgetting Well

> **Source:** `cache/store.go`, `cache/store_test.go` · **You'll learn:** expiry without searching, who has to go when it's full, what a key really
> costs, and testing against a slow and simple twin.

Remembering is a map, and you know how to use one. A cache earns its living by *forgetting*: the right things, at the right time, without anybody having to wait for it.

## Three structures, one entry

```go
{{#include ../../../cache/store.go:store}}
```

Each key is in three places at once: in a **map**, to be found; in a **list**, in the order in which keys were used; and in a **heap**, if it expires. None of them alone could do the job.

## Forgetting on time

`SET x 1 EX 10`. Ten seconds later, `x` must be gone.

> [!IMPORTANT]
> **Pause and predict**
>
> The simplest way: a timer for each key. A million keys, a million timers. The other simple way: once a second, look at all the keys. What's wrong with each?

A million timers are a million small things for Go to manage. Looking at a million keys takes a while, and nobody can use the store in the meantime.

So we do two things. Whoever *asks* for a key gets nothing if its time is over, whether or not it's still in memory:

```go
{{#include ../../../cache/store.go:find}}
```

That already makes it *correct*. But a key that nobody ever asks for again would stay for ever. So a background task clears up, and it has to find the expired keys without searching. That's what the heap is for:

```go
{{#include ../../../cache/store.go:expiry_heap}}
```

A heap keeps the smallest element at the front, here the key that expires next. One look tells you whether there's anything to do.

It's the pattern from [Waking Up](../queue/waking.md) again: one mechanism that makes it right, and another that makes it tidy.

## Forgetting to make room

The memory is full, and a new key comes. Who has to go?

> [!IMPORTANT]
> **Pause and predict**
>
> The oldest key? Think of a key that was stored first, and is asked for a hundred times per second.

You'd throw out your most popular answer. What we'd like to throw out is the one that won't be needed any more, and nobody knows that. The best guess we have is the past: what hasn't been used *for the longest time* probably won't be used soon. It's called **LRU**, least recently used.

Whenever a key is used, it moves to one end of the list. Whoever has waited longest is then at the other end:

```go
{{#include ../../../cache/store.go:put}}
```

Moving something in a linked list is a matter of a few pointers, however long the list is.

## What does a key cost?

The limit is 256 MiB. So we have to count. `SET a 1` is two bytes, isn't it?

> [!IMPORTANT]
> **Pause and predict**
>
> How much memory does Go really use for a key of one byte and a value of one byte? Guess, before you read on.

About **160 bytes** more than the two that you see: the entry with its pointers, its place in the map, its place in the heap, and what Go rounds up. If we counted only the visible bytes, a cache "limited to 256 MiB" and full of tiny counters would really take *twenty gigabytes*, and the operating system would end it.

```go
{{#include ../../../cache/store.go:overhead}}
```

We didn't work this number out. We *measured* it: fill the store, ask Go how much memory it uses now, and divide. A test repeats that and complains if the estimate is far off, for example because a new version of Go does things differently.

## The bucket that's only a date

Our own command, `TAKE`, stores a token bucket. In [Not So Fast](../gateway/limits.md) we found that a bucket is a single number: the moment when it's full again.

And when it's full, it's as good as new, so we may forget it. When does that happen? At exactly the same moment. So the bucket *is* the key's expiry, and there's nothing else to store:

```go
{{#include ../../../cache/store.go:take}}
```

It cleans up after itself, and copying it to another node needs no code at all.

## The slow twin

This store has a map, a list, a heap, a byte count, and four ways for a key to disappear. How do you test that they all agree?

You write it a second time: as simply as possible, slow, without a heap, and with a plain list that you search from the beginning. So simple that you can see that it's right. Then both get the same thousands of random commands, and after each one they must give the same answer and hold the same keys:

```go
{{#include ../../../cache/store_test.go:model}}
```

You've seen it with the cron expressions in Part II. It's one of the best tricks there is. We put 63 bugs into the store and the protocol, one after the other, and this one test caught many of those in the store.

> [!WARNING]
> **Common mistake: handing out your own bytes**
>
> `get` returns a slice. If it's the very slice that the store keeps, the caller can change its bytes, and changes the cache without knowing it, without a lock, for everybody. Our store never modifies a value. It only *replaces* it, and it copies what comes in from outside.

> [!NOTE]
> **What could be different**
>
> - **Redis** doesn't keep an exact order. It looks at a few random keys, and throws out the one that has waited longest among them. No list, no pointers, and nearly as good.
> - **How often instead of how recently.** Somebody reads through a million old entries once, and LRU throws out all your popular keys to make room for them. Counting how *often* a key is used protects against that.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "Eviction|MemoryEstimate" -v .
> ```

## Exercises

1. In `put`, change the victim to `s.ring.older`, and run `go test -run "Eviction|AgainstModel" .` What did the cache just become?
2. Set `overhead` to 0 and run `go test -run MemoryEstimate -v .` By how much is the estimate off?
3. Why does a *refused* `TAKE` count as using the key?

<details>
<summary><b>Solution hints</b></summary>

1. It throws out the key that was used *last*, which is the one you've just stored. A cache that can't learn anything new.
2. The test prints it. For small values, the program uses many times more than it believes.
3. Otherwise, somebody who hammers a bucket gets refused all the time, and the bucket looks unused. When memory is short, it's thrown out. The next attempt finds a new, full bucket.

</details>
