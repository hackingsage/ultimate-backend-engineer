# Two Kings

> **Source:** `cache/election_test.go`, `cache/takeover_test.go` · **You'll learn:** what a network partition is, how two leaders come about, and why
> you can't fix it with a better timeout.

The leader dies, and the copy takes over. How does the copy know that the leader is dead? It hasn't heard from it for two seconds. That seems reasonable.

Let's build exactly that, and see what it costs.

## The version that decides alone

```go
{{#include ../../../cache/election_test.go:demonstration}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Read the test up to "somebody pulls the cable". Who is dead now?

**Nobody.** That's the whole point. Both nodes run perfectly. Only the cable between them is broken. The leader has no reason to stop: it can't tell a broken cable from a quiet afternoon. The copy hears nothing, and does what it was told to do.

Now there are two leaders. Some clients can reach the one, and some the other. Both answer. Both change things. Three clients count, one after the other, and the last two are told the *same* number.

It's called **split brain**, and the situation behind it is a **network partition**. With a counter, it's embarrassing. Think of a rate limit for passwords that suddenly exists twice. Or of a system that hands out seat numbers.

## A longer timeout?

> [!IMPORTANT]
> **Pause and predict**
>
> Two seconds are too impatient. Let's say a minute. Does that solve it?

It only takes longer. The cable can be broken for an hour. You've met this before, in [Leases](../queue/leases.md): *from the outside, slow, dead and cut off look exactly the same.* No waiting time in the world can tell them apart.

And you pay for it: every *real* death now means a minute without a leader.

## Ask the leader to stop?

When the copy takes over, it could tell the old leader: "I'm the leader now, please stop." It can't. The cable is broken. The one message that would solve the problem is the one that can't get through.

So the old leader has to stop **by itself**, without being told. And it has to happen *before* the new one begins. How could it possibly know?

## Afterwards

The cable is mended. Two nodes each have a version of the truth. The counter says 2 here and 2 there, and it should say 3.

There are clever kinds of data that can be merged after such a split. A counter could remember "one was added here, and one there". For most data, nobody can say which of two changes was meant to survive. You have to throw one away, and its client had been told "OK".

This isn't an exotic problem. Networks do break, more often than you'd think, and usually not cleanly: A sees B, B sees C, and A doesn't see C.

## The law behind it

While the network is split, each side has exactly two choices:

- **Go on answering.** Then the two sides drift apart, and clients get answers that contradict each other.
- **Stop answering.** Then some clients get nothing, although the node that they're talking to is perfectly healthy.

There's no third way, and it has been proven that there can't be one. It's known as the **CAP theorem**. People like to argue about its details. The practical question is simple: *when we can't be sure, do we want an old answer, or none?*

For a shopping cart, an old answer is better than none. For the question of who's in charge, only one of the two will do. We choose to stop. The [next chapter](voting.md) shows how a leader can know that it's time.

> [!WARNING]
> **Common mistake: testing only with `kill`**
>
> If you test a takeover by killing the leader, the simple version works every time. It has only one leader, because the other one really is dead. All your tests are green, and the bug waits for the first broken cable. Our cluster tests have wires that can be *cut* while both nodes live on.

> [!NOTE]
> **What could be different**
>
> **Shoot the other node.** Some systems switch off the old leader's power through a separate cable before they take over. It's brutal and it works, and it even has a name: STONITH, "shoot the other node in the head". It needs hardware that can do it.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "TwoLeadersWithoutVotes" -v .
> ```

## Exercises

1. Add a third node to the demonstration that only watches and can reach both. It hears that both claim to lead. Can it help?
2. The cable is broken in one direction only: the leader hears the copy, and the copy doesn't hear the leader. What happens in the simple version?
3. Find two examples from your own life in which "I haven't heard from them" was wrongly taken for "they're gone".

<details>
<summary><b>Solution hints</b></summary>

1. Yes, and that's the idea of the next chapter: it can refuse to support the second one, as long as it hears from the first. But then both must *need* its support.
2. The copy takes over. The leader hears that there's a new one, if the copy says so, and can stop. Half a broken cable can be better than a whole one.
3. Yours.

</details>
