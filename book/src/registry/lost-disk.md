# A Node Without Its Disk

> **Source:** `registry/recover.go`, `registry/raft_test.go` · **You'll learn:** why an empty node is more dangerous than a dead one, how
> it gets back without anybody trusting it too early, how the very first start differs from a lost disk, and where our promise ends.

In [the last chapter](disk.md), a node with a damaged log refused to start. So an operator throws the disk away, puts a new one in, and
starts the node again under its old name, with an empty folder.

It has nothing, and the others have everything. What could go wrong? They'll send it the log, as to any node that was away for a while.

> [!IMPORTANT]
> **Pause and predict**
>
> Three nodes, and `c` leads in term 1. The entries `1/1`, `2/1` and `3/1` are everywhere. `4/1` got to `a` only, because `b`'s cable was
> broken. So `c` and `a` have it: two of three, confirmed, and the client was told. Then `c`'s disk dies. `c` comes back empty, and `a`
> happens to be restarting at that moment. What can happen between `b` and `c`?

`b` asks for votes. `c` compares the logs, as always. `b`'s ends at 3, its own at 0. Of course `b` may lead! Two votes of three, and `b`
leads without `4/1`. When `a` is back, it has to give up its `4/1`, and a confirmed change is gone. No rule was broken. Every node did what
it should.

What broke is the thought behind the rules. *A majority has it, and two majorities always share a node.* Here, the shared node was `c`, and
`c` has forgotten what it knew. A **dead** node doesn't answer, and that's harmless. An **empty** one answers, and what it says is wrong.

## Not yet

So an empty node takes no part at first. It doesn't vote, and when it says "I have it", the leader doesn't count that. The very first thing
it does is to write this down:

```text
{"term":0,"for":-1,"state":"recovering","log":false}
```

Why save that, when it knows nothing yet? Because it could be restarted in the middle. By then its folder wouldn't be empty any more. It
would have a vote and half a log, and look like any healthy node.

A node has one of three states in `vote.json`:

| State | What it means |
|---|---|
| `recovering` | "I may have promised something, and I don't know what" |
| `new` | "I've never voted, and never saved an entry" |
| `member` | "I remember everything" |

But when may a recovering node take part again? "When it has the whole log" sounds right. The hard question is what the *whole* log is.

## Three steps back

**First, it asks everybody**: who are you, and what's your term? It needs an answer from *all* the others, and not only from a majority,
because of what comes next.

**Second, it goes one term further than the highest one it was told.** Suppose they all say 1. Then `c` goes to term 2.

Why? `c` can't know whom it voted for, or whose entries it confirmed. But whoever got its vote, or its "I have it", is one of the others,
and has at least the term in which that happened. Nobody has a higher one than 1. So from term 2 on, `c` has promised nothing to anybody.
Its forgotten promises are all in the past.

This has a side effect that we want. When today's leader hears of term 2, it steps down, although it's healthy. The others have to choose a
new one, without `c`.

**Third, it waits for the first entry of that new leader's own term.** Once that's on its disk, with everything before it, `c` counts
again.

```go
{{#include ../../../registry/recover.go:count_again}}
```

## Why so late?

Our leader tells its followers in every greeting how far the log is confirmed. So why doesn't `c` just get everything up to *there*, and
then count?

Let's play it through, with the same example. `4/1` was on `c` and `a`, and `c` told the client. Then `c`'s disk died, **before `c` could
tell anybody else** that 4 is confirmed. Remember the small delay from [The Log](log.md#when-is-it-confirmed)?

| | its log | knows to be confirmed |
|---|---|---|
| `a` | `1/1` `2/1` `3/1` `4/1` | up to 3 |
| `b` | `1/1` `2/1` `3/1` | up to 3 |
| `c`, empty | | |
| the client | was told "done" for entry 4 | |

Now `a` leads. It has entry 4, as every new leader has every confirmed entry. But it doesn't *know* that 4 is confirmed. It says "3".

> [!IMPORTANT]
> **Pause and predict**
>
> `c` gets the entries 1 to 3, has all that the leader calls confirmed, and counts again. Then `a` dies. What do `b` and `c` do?

Both have three entries. One votes for the other, and entry 4 is lost once more. It's the same accident as before, only more politely.

So `c` has to wait longer. Whoever leads now was elected without `c`. Every confirmed entry was on some *other* node too, and that node, or
one with at least as much, is among the voters. So the new leader has everything that was ever confirmed with `c`'s help. And its very
first own entry stands **behind** all that. When `c` has that entry, it has whatever it may have forgotten, and nobody had to know which
entries those were.

The empty entry from the last-but-one chapter does a second job here. It's a mark in the log: *up to here, it's all there.*

There's a test that tells exactly this story. It calls our `c` `W`, for "wiped":

```go
{{#include ../../../registry/raft_test.go:wiped}}
```

## Watching it

I took three real nodes, registered three programs, stopped `c`, and deleted its folder. Then I started it again. This is what `c` wrote, a
bit shortened:

```text
15:21:16.746 waiting  this node's folder is empty or new. It needs an answer from every other node, and has none from [0]
15:21:16.827 waiting  this node lost its disk. It gets everything from the next leader, and doesn't count until then
15:21:18.268 this node takes part
```

And `a`, which led (node 0 is `a`, because the nodes are counted from 0 as in the configuration):

```text
15:21:16.984 this node doesn't lead any more  term=2
15:21:18.227 this node leads                  term=3
```

You can see every step: `c` goes to term 2, `a` steps down because of it, wins again in term 3, and 41 thousandths of a second later, `c`
has the first entry of term 3 and counts.

It costs something. For 1.2 seconds, nobody led, and nobody could register. We make a healthy leader step down to let one node back in.
That's a fair price for something that happens when a disk dies.

## The very first start

Now we have a new problem. On the first day, *all* folders are empty. All three nodes think that they lost their disks, and wait for a
member who remembers everything. There isn't one.

That's what the state `new` is for. If all the others have answered, and nobody is a member, then nobody has ever voted or saved an entry.
And then we haven't either: if we had given a vote to somebody, that node would be a member. So there's nothing to have forgotten.

```go
{{#include ../../../registry/recover.go:decide}}
```

It means that the first start needs **all** nodes. Later, a majority is enough. If you start only `a`, it says whom it's waiting for.

### Three that began without the others

Our first version had a mistake here, and it needs five nodes to show itself. So here we leave our three for a moment.

All five are started, and all are `recovering`. `a`, `b` and `c` get their answers first. They see that nobody is a member, become `new`,
and three of five are a majority. So they choose a leader, and now they're *members*.

`d` and `e` were a little slower, because a few messages got lost. Now they ask again: who are you? What `d` sees is this: three members,
and one other node, `e`, that's recovering. That's the picture of a cluster in which **two disks have died**. So `d` waits for help. `e`
sees the same thing the other way round. Nobody lost a disk, nobody was even broken, and two of five nodes would have waited for ever.

The answer is in `mayStand`. A new node doesn't try to lead until it has seen that nobody is recovering any more:

```go
{{#include ../../../registry/recover.go:recovery}}
```

And the test loses exactly those answers:

```go
{{#include ../../../registry/raft_test.go:first_start_five}}
```

With three nodes, you'd never see it. If two begin alone, the third sees two members and nobody else in trouble. It takes itself for a node
that lost its disk, recovers, and all is well. Three nodes are good for understanding things. They aren't enough for testing them.

## Two disks

What if `b` *and* `c` come back empty? I tried that too. This is what `status` said, shortened:

```text
a  has no leader
b  this node lost its disk, and so did [2]. If they don't come back with their data, stop all nodes, empty all folders and start again
c  this node lost its disk, and so did [1]. If they don't come back with their data, stop all nodes, empty all folders and start again
```

They won't go on, and they're right. `a` may be the one that was cut off for the last hour. Then the only two copies of the last changes
are gone. No program can bring them back, and none should pretend. That's a decision for a human.

But would it be safe with five nodes, if three still have their data? That's a majority, after all. Not with our steps. The second one
said: whoever got my forgotten vote can tell me its term. If `d` voted for `e`, and *both* have forgotten it, nobody can. So our promise is
**one disk at a time**: the next one may only die once the first node counts again.

Starting again from nothing sounds terrible. For the registry, it isn't. Every `registry run` notices within seconds that its program isn't
on the list, and registers it again. The list fills itself. Until then, `a` still answers questions, and says `in_touch: false`. A registry
can afford that. The ledger couldn't.

> [!WARNING]
> **Common mistake: helping with an old copy**
>
> The disk is dead, but there's a backup from yesterday. Or you copy the folder of `a` to `c`, "so that it goes faster". **Don't.** Then
> the folder says `member`, "I remember everything", and that's a lie. An empty node knows that it has forgotten something. This one
> doesn't.
>
> I tried it in the test's little cluster: `c` confirms `4/1`, and is given its folder from a moment before. It starts
> together with `b`, one of them leads, and entry 4 becomes another one. No check can notice that, because each of the files is perfectly fine. An empty folder is the safest thing
> that you can give a node.

## Did we get it right?

This part has the longest comments of the whole registry, and there's a reason. The Raft paper assumes that
a node's disk survives. What we do when it doesn't is our own idea, so we trust it less. The simulation takes a disk away about twice in every story, one at a time.
When a node counts again, it checks at once whether the node has every entry that was confirmed when its disk died.

These are mistakes that we planted, and the first story that found each, in three rounds with other seeds:

| The mistake | Found in story |
|---|---|
| the empty node votes at once | 0, 0, 0 |
| it counts once it has all that the leader calls confirmed | 0, 2, 2 |
| after a restart, it has forgotten that it was recovering | 1, 0, 0 |
| it doesn't go to a higher term | 62, 21, 29 |
| at the first start, a node doesn't wait for the others | 13, 9, 3 |

They were all found quickly, unlike the early vote of [The Log](log.md#is-the-test-any-good), because the simulation aims at this too:
`wipeHelper` takes the disk of a node that has just helped to confirm something.

> [!NOTE]
> **What could be different**
>
> - **A new name for a new disk.** That's what most systems do. The operator removes `c` from the cluster and adds `d`, as two changes that
>   go through the log like any other. Then nobody has to ask what `c` forgot, because `c` is gone. It's the better way for a big system.
>   It needs clusters that can change their members, which is a hard chapter of its own, and we left it out.
> - **Never coming back alone.** We could make the empty node wait until somebody types a command. That's simpler and safer, and someone
>   has to get up at night.

> [!TIP]
> **Try it**
>
> With three nodes running as in [Setting up](who.md#setting-up), stop `c` with Ctrl+C and take its disk away:
>
> ```powershell
> Remove-Item -Recurse data\c
> ```
>
> Start it again, and read what it says. Then look at `data\c\vote.json`, and compare the term with the one that you saw before.
>
> Do it once more, but stop `b` too before you start `c`. Now `c` can't ask everybody. It waits, its file says `recovering`, and nobody
> leads: `a` alone is no majority. Start `b`, and all three are back in a few seconds.

## Exercises

Work in a copy of the folder `registry`, as in [The Log](log.md#exercises).

1. In `startRecovery`, let an empty node begin as `member` instead of `recovering`. Run `go test -run TestWiped .` One of the tests loses a
   confirmed entry. Which one, and what's its story?
2. In `mayStand`, delete `&& r.allSeen`. Run `go test -run FirstStart .`
3. Five nodes. `d` and `e` lost their disks and wait. How many of the other three may stop, so that programs can still register? And how do
   you get back to five?

<details>
<summary>Solution</summary>

1. `TestWipedAfterPowerCut`. It says that a node applied an entry 2 of term 2, "but" an entry 2 of term 1 "was confirmed". The power fails
   everywhere, and one disk doesn't survive it. The empty node and the one that lacks the entry come up first. They're a majority, and they
   begin without the third, the only one that still has the entry. Three other tests fail as well, because the node counts too early.
2. "this should be so, and isn't: the three wait for them". It's the story of the five nodes.
3. None. Majorities are counted among all five, so it takes three that count, and only three do. `d` and `e` run, and look alive, but they
   don't help. And the program has no way back to five: `d` and `e` each wait for the other. If neither old disk can be saved, you stop all
   five, empty all folders, and start again. `TestTwoWiped` goes through this.

</details>

Three nodes now agree on a log, and neither a power cut nor a dead disk makes them forget. But nobody has *read* anything yet. You'd think
that's the easy part: ask the leader. The trouble is that a leader may be the last to hear that it isn't one any more. That's [Reading the
Truth](reading.md).
