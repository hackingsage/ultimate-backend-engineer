# Agreeing Is Hard

> **Source:** `registry/copy_test.go`, `registry/node.go` · **You'll learn:** three ways to copy a change to other machines that all lose one, why a majority is the
> right number, what "confirmed" promises, and why there's a third answer between yes and no.

[The last chapter](who.md) ended with three nodes that had the same list. How do they do that? The obvious idea takes three lines: one of them is the **leader**. It gets all changes, puts them on its list, and sends
them to the others, the **followers**. If the leader dies, a follower takes its place.

You know this plan. It's how the [cache copies its data](../cache/copies.md), and there we said openly that the last changes before a crash can be lost. For a cache, that's fine, because it can ask Postgres again. Nobody can be asked again
where a ledger is. So let's look closely at what gets lost, and when.

## The smallest cluster in the world

```go
{{#include ../../../registry/copy_test.go:copying}}
```

There's no network and no disk in it. Three lists, and a test that decides which messages arrive. `enough` is the interesting number: how many nodes must have a change before the leader says "confirmed"?

## First try: at once

The leader has it, so it answers, and copies it to the others right afterwards. That's `enough: 1`.

```go
{{#include ../../../registry/copy_test.go:copying_tests}}
```

The first test is the crash that you'd expect. Node 0 says "confirmed", and dies before its message has left. Node 1 takes over, with an empty list. The ledger at port 8083 runs, was told that it's on the list, and
nobody will ever find it.

Clearly, the leader answered too soon.

## Second try: when most have it

So the leader waits until one of the others has the change, too. Then two of three nodes have it, and if one dies, the other still knows.

> [!IMPORTANT]
> **Pause and predict**
>
> Look at the second test, `TestCopyingToMost`. Nodes 0 and 1 have the change, and node 0 dies. One node still has it. How can it be lost?

Node 2 is the first to notice that the leader is gone. It missed the change, because its connection was down for a moment. It doesn't know that it missed something. How could it? It takes over, and the others copy its list. Node 1,
which had the change, throws it away, because it does what its leader says.

So it isn't enough that the change *exists* somewhere. **Whoever leads next must have it.**

And if the leader waited for *all* the others? Then every node has everything, and anybody may take over. But if one single node is down, nothing can be changed any more. We'd have three machines that can fail, and
each of them stops everything. That's worse than having one.

## Two groups that always meet

Between "one" and "all", there's a number with a beautiful property. A **majority** of three is two. Take any two of three nodes, and then again any two. The groups share at least one node, however
you choose:

```mermaid
flowchart LR
    subgraph S["have the change"]
        N0["node 0"]
        N1["node 1"]
    end
    subgraph V["are asked"]
        N1b["node 1 again"]
        N2["node 2"]
    end
    N1 === N1b
```

You've seen this in [the cache's voting](../cache/voting.md#why-a-majority). There, it kept two leaders from being elected at once. Here, we use it a second time, for the data:

- A change is confirmed when a **majority** has it.
- A new leader must ask a **majority** before it leads.

Then at least one of those that it asks has the change. It can't be missed any more, only *overlooked*.

With five nodes, a majority is three, and two may be down. With four, it's also three, and only one may be down. That's why you see clusters of three and five, and hardly ever of four.

## Third try: the longest list wins

Whoever wants to lead asks another node, so the two of them are a majority. Which of the two should lead? The one that knows more, of course.

```go
{{#include ../../../registry/copy_test.go:longest}}
```

The first half works. Node 1 has the change, its list is longer, and it leads.

> [!IMPORTANT]
> **Pause and predict**
>
> Now the second half of the test. Node 0 leads and is cut off. It takes two more changes, x and y, which reach nobody. Meanwhile the others have made node 1 their leader. What does each of the three lists contain in the end, and which
> one is the longest?

| | Has | Confirmed? |
|---|---|---|
| Node 0 | x, y | No. It never reached a second node, and told nobody "confirmed" |
| Node 1 | ledger | Yes, nodes 1 and 2 have it. Then it dies |
| Node 2 | ledger | |

Node 0 comes back, and is asked together with node 2. Two entries against one: node 0 wins, with a list full of things that never counted. The ledger is gone, although a majority had it, and although a majority was asked.

**Long isn't the same as new.** Node 0's list has two entries from a time that was over. What's missing is a way to tell the times apart. When did a leader lead, and who came after it? That's what the
[next chapter](terms.md) adds, and it brings this third version very close to the right one. The last bit follows in [The Log](log.md).

> [!WARNING]
> **Common mistake: adding a timestamp**
>
> "Then we write the time next to each change, and the latest wins." But whose time? Each machine has its own clock, and they differ, by milliseconds on a good day and by minutes on a bad one. A node with a fast clock would win every
> comparison. We need an order that doesn't come from clocks. It has to come from the nodes' agreement itself.

## What "confirmed" means

Now we can say what the registry promises. `204` to a registration means:

1. A **majority** of the nodes has it, not only the one that you asked.
2. They have it **on their disks**, and not just in memory. Three machines behind one power strip can all go dark in the same second.
3. Every future leader will have it. Whoever asks a [confirmed question](reading.md) later will see it, until somebody signs off, is removed, or registers in its place.

It doesn't mean that *all* nodes have it. The third may lag behind a little, and catch up a moment later.

What does this cost? One client that waits for each answer gets 817 to 1,029 changes per second on my laptop (Intel Core Ultra 9 185H, Windows 11), at a median of about 1 millisecond each. The change has to be written to two disks, and "written" means that we
[wait for the disk itself](../broker/saved.md). A hundred clients together get 14,071 to 24,220 per second, since many changes share one trip to the disk. Here, all three nodes share one machine. Between
real machines, each change also waits for the network. That's the price of a promise, and for a list of addresses, it's more than fast enough.

## The third answer

A change can be confirmed, and it can fail. But there's a case in between. The leader has written it down and sent it to the others, and then it hears nothing more. Did a majority get it?

The leader can't know. If it said "failed", that could be a lie, because the next leader may well have the change and confirm it. If it said "done", that could be a lie as well. So the registry has two different refusals:

```go
{{#include ../../../registry/node.go:no_leader}}
```

"Nothing was changed" is only said when that's certain. For all the rest, there's `maybe`. It isn't comfortable, but it's true, and it tells you what to do: try again. That's safe because each copy has an id. Registering the same id
twice [changes nothing](../api/idempotency.md) the second time.

> [!NOTE]
> **What could be different**
>
> - **All must have it, but the group can shrink.** If a follower doesn't answer, the leader strikes it off, and goes on with those that are left. [Kafka](https://kafka.apache.org/documentation/#design) does something like this with its copies. Then two nodes are enough to survive the
>   loss of one. But who decides who is still in the group? For that decision, you need a majority again.
> - **Paxos** is older than Raft and makes the same promise. Raft was designed because many people found Paxos hard to understand.
> - **No leader at all.** Each client writes to a majority itself, and reads from one. It works for single values. For an order of all changes, you need more.

> [!TIP]
> **Try it**
>
> First, watch the three versions fail as planned. In the `registry` folder:
>
> ```powershell
> go test -run Copying -v .
> ```
>
> Then see the real thing refuse. With the three nodes from [the last chapter](who.md#setting-up) running, look at `status`, and stop two nodes with Ctrl+C, but not `a`. Wait four seconds. In the fourth terminal, try to put something on the list:
>
> ```powershell
> function Register($node, $id, $port) {
>     Invoke-RestMethod "http://127.0.0.1:$node/v1/services/toy/copies/$id" -Method Put `
>         -ContentType "application/json" -Body "{`"url`": `"http://127.0.0.1:$port`"}"
> }
> Register 8501 one 9991
> ```
>
> ```text
> … "status":503,"code":"no_leader","detail":"there's no leader now, and nothing was changed. Try another node"}
> ```
>
> `a` is perfectly healthy, and still refuses. It can't know whether the others are dead or have gone on without it. Start one of the two again with its `serve` command. Two of three are a majority, so after a few seconds, the same `Register` works, and answers with silence. Then start the third
> one, and clean up with `.\registry.exe forget toy one`.

## Exercises

1. Set `enough` to 3 in `TestCopyingToMost`, in a copy of the folder. What does the test say now, and why is this version still a bad idea?
2. Five nodes. A change is on nodes 0, 1 and 2, so it's confirmed. Which two nodes can die at the same time without anybody losing it? And can the two that are left over, 3 and 4, elect one of themselves meanwhile, if they're cut off together?
3. In the second half of `TestCopyingLongestList`, x and y are gone if node 2 leads instead. Somebody had asked for them. Is that a broken promise?

<details>
<summary>Solution</summary>

1. "this version should lose a confirmed change". It doesn't lose one, since it was never confirmed: only two nodes had it, and three were needed. Nothing that's confirmed gets lost, but as soon as one node is away, nothing gets confirmed.
2. Any two. Three nodes have it, so one of them is always left. And 3 and 4 can't elect anybody: they're two of five, and a majority is three. To lead, they need at least one of the nodes 0, 1 and 2, and each of these has the change.
3. No. Node 0 never said "confirmed" for them. Their callers got a "maybe", or no answer at all, and try again at another node. A cluster may forget what it never promised.

</details>
