# A Copy That Lags Behind

> **Source:** `cache/shard.go`, `cache/peers.go`, `cache/types.go` · **You'll learn:** replication, why we send results and not commands, what
> "without waiting" costs, and when a copy must not trust its own data.

A node dies, and a third of the cache is gone. The database gets all of those questions at once. So every shard has a **leader**, which answers, and a **copy** on another node, which can take its place.

## To wait or not to wait

A client changes a value. The leader has it. When should the client hear "OK"?

> [!IMPORTANT]
> **Pause and predict**
>
> Option one: at once. Option two: when the copy has it as well. What does each one cost?

If you wait for the copy, every change takes a trip through the network. And if the copy is slow, the leader is slow, and so is everybody who asks it. If you don't wait, and the leader dies in the next millisecond, then the client was told "OK" for something that nobody has any more.

For the ledger, that would be unthinkable. For a cache, it's the right choice: everything in it can be replaced, and it exists to be fast. So we don't wait. But we say it openly, and never put anything into it that would hurt to lose. The ninth project makes the other choice.

## Results, not commands

What do we send to the copy? The obvious answer: the commands. The client says `INCR visits`, so we say `INCR visits` to the copy too.

> [!IMPORTANT]
> **Pause and predict**
>
> Our own command, `TAKE`, takes a token from a bucket that fills up with time. The copy gets the same command 40 milliseconds later. What goes wrong?

In those 40 milliseconds the bucket has filled up a little. Perhaps the leader said "no token left", and the copy finds one and takes it. From then on, the two are different, and every further command makes it worse. The same goes for anything that depends on the time, on chance, or on what was evicted just now.

So the leader does the work *once*, and sends what came out:

```go
{{#include ../../../cache/types.go:change}}
```

Look at the last field. A key that expires in 10 seconds isn't sent as "expires at 14:03:27". Two computers never agree on what time it is. "It still has 10 seconds" means the same everywhere.

## A list with an end

The leader keeps a list of what the copy hasn't got yet:

```go
{{#include ../../../cache/shard.go:feed}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> The copy is slow, or its cable is broken. Changes keep coming. What happens to the list?

It grows, until the *leader* runs out of memory and dies. The healthy node would be killed by the sick one. That's the question from the gateway again: *who can make me hold something, and for how long?* So the list has a limit. If the copy falls too far behind, we throw the list away, and the copy gets everything from the beginning.

## Everything from the beginning

A new copy needs all the data, while changes keep coming in. Take a snapshot first and then send the changes, and you miss what happened in between. Do it the other way round, and an old value from the snapshot can overwrite a newer one.

```go
{{#include ../../../cache/peers.go:feed_copy}}
```

The trick is hidden in `begin`. First we start to listen for changes, and *then* we take the snapshot, **into the same list**. The store adds to the list only while it holds its own lock, for both kinds. So the list has one single order, the one in which things really happened, and the copy only has to apply it from top to bottom.

And there are the empty frames. Every 200 ms, even if nothing has changed, the leader says "that's all there is". Without it, the copy couldn't tell "nothing has happened" from "I'm not hearing anything any more". Silence is never information.

## When not to believe yourself

One day the leader dies, and the copy is elected. It has data. Is it any good?

```go
{{#include ../../../cache/shard.go:lead}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Find a story in which a node wins the election with data that's an hour old.

A node gets cut off from the others. An hour later the cable is mended, and at the same moment the leader dies. The returning node is the shard's copy, so it may stand for election, and it wins. In its memory is the world of an hour ago: deleted keys are back, and old values look new.

A cache is allowed to forget. It must never tell old stories, because nobody could tell them from true ones. So a new leader asks itself three questions. Did I get *everything* from the last leader? Was that the *newest* leader, as far as any of my voters knows? And how long ago did I last hear from it? One bad answer, and it throws all its data away and starts empty.

> [!WARNING]
> **Common mistake: one line for everything**
>
> The nodes also greet each other, to show that they're alive. If these small messages used the same connection as the data, a greeting could get stuck behind a megabyte of changes. The other side would hear nothing, think that the leader is dead, and choose a new one, just because there was a lot to do. So they get a connection of their own.

> [!NOTE]
> **What could be different**
>
> - **Reading from the copy** as well as from the leader would double the speed of reading. But copies lag behind. You could change a value, read it again, and get the old one. Some systems let you choose for each question.
> - **Waiting for one of several copies**: slower than not waiting, and much safer. With three or more copies it's a popular compromise.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "TrustsOnlyGoodData|TooSlow|Takeover" -v .
> ```

## Exercises

1. Why does the leader clear nothing when it loses its lease for a moment and then wins the next election itself?
2. In `leadLocked`, remove the check for `recent`. Which cases of `TestNewLeaderTrustsOnlyGoodData` fail?
3. The copy gets all evictions and expired keys as deletions. What would go wrong if it evicted by itself?

<details>
<summary><b>Solution hints</b></summary>

1. Because it was the last leader. Its data belongs to the newest epoch, and is as recent as possible: `lastWord` is set every time it leads.
2. "greeted, but no data for a long time" and "cut off from everything, long ago". Both have complete data from the right leader. It's only old.
3. It doesn't see any reads, so it doesn't know what's in use, and would throw out the wrong keys. After a takeover the most popular ones would be missing.

</details>
