# Which Node?

> **Source:** `cache/ring.go`, `cache/ring_test.go` · **You'll learn:** spreading keys over nodes, why `hash % n` hurts the day you grow, and
> consistent hashing.

One node's memory is full. So we take three, and each keeps a third of the keys. Now somebody asks for `user:42`. Which of the three has it?

We could keep a list. It would be as long as the cache itself. It's better if everybody can *work it out*, and always gets the same result.

## The obvious way

Turn the key into a number, divide by the number of nodes, and take the remainder: `hash(key) % 3`. It's short, it's fair, and it works perfectly, until the day you buy a fourth node.

> [!IMPORTANT]
> **Pause and predict**
>
> The number of nodes goes from 3 to 4. For how many of the keys does the answer change? A quarter would be ideal, because that's what the new node should get.

Nearly three quarters: **74.8%** in our test. Work it out for a few numbers. 5 % 3 is 2, and 5 % 4 is 1. 6 % 3 is 0, and 6 % 4 is 2. Hardly anything stays where it was.

For a cache, that's a small catastrophe. All of these keys are still in memory, but on a node where nobody looks for them. So three out of four questions go to the database, all at once, on the very day when you added a node because there was too much to do.

## The ring

Imagine all possible hash values on a circle, like the minutes on a clock. Each shard gets a place on it. A key belongs to the first shard that comes after it.

Now add a fourth shard. It takes a place somewhere on the circle, and gets the keys between the shard before it and itself. *Nobody else is affected.* It's called **consistent hashing**.

```go
{{#include ../../../cache/ring.go:ring}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Three shards, three points on the circle. How evenly are the keys spread?

Badly, because chance isn't fair. With one point each, one shard got 0.19 of its fair share, and another 1.51, eight times as much. So each shard gets many points, and good and bad luck even out:

| Points per shard | Smallest to largest of 3 shards (1 is a fair share) |
|---|---|
| 1 | 0.19 to 1.51 |
| 10 | 0.82 to 1.13 |
| 100 | 0.90 to 1.08 |
| 200 | 1.00 to 1.01 |

The test counts how many keys move, and checks something stronger as well: a key that moves goes *to the new shard*, and never from one old shard to another.

```go
{{#include ../../../cache/ring_test.go:moved}}
```

The ring moves 26.5%. A quarter is the best that's possible.

> [!WARNING]
> **Common mistake: a hash that isn't the same everywhere**
>
> Go has a fast hash, `hash/maphash`. It would be wrong here, because it gives different results in every program and every run. That's on purpose, to protect hash tables from attackers. But two nodes would then disagree about where a key lives, and each would be sure that it's right. We need a hash that never changes, and a test that nails down a few results, so
> that nobody "improves" it by accident.

> [!NOTE]
> **What could be different**
>
> - **Slots.** Redis's own cluster divides the keys into 16,384 slots, and a table says which node has which slot. You can move single slots, for example away from a busy node. Everybody then needs the table, and has to hear about changes.
> - **Highest score wins** (rendezvous hashing): for each key, compute a score for every shard, and take the highest. No ring and no points, and just as few keys move. It costs one hash per shard for every lookup, so it's good for a handful of nodes.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "FourthShard" -v .
> ```

## Exercises

1. A celebrity's profile is asked for a hundred times as often as everything else. Does the ring help?
2. What happens to the keys of a shard if you *remove* it from the ring? Which shards get them?
3. In `newRing`, a point's name is `shard 2 point 17`. Suppose it contained the number of shards too: `shard 2 of 3 point 17`. What would that change?

<details>
<summary><b>Solution hints</b></summary>

1. No. It spreads *keys*, and one key is in one place. For such a key, keep a copy in the memory of whoever asks, or store it under several names.
2. Each of its points hands its keys to the next point on the circle. As it has 200 of them, scattered everywhere, all the others get some.
3. With four shards, all points would lie elsewhere, and nearly all keys would move. It would be as bad as `hash % n`, with more code.

</details>
