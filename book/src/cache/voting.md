# Voting

> **Source:** `cache/election.go`, `cache/election_test.go`, `cache/shard.go` · **You'll learn:** majorities, epochs, leases without synchronised
> clocks, votes that survive a restart, and testing with a hundred thousand made-up disasters.

Two rules turn the mess of the last chapter into order:

1. **Whoever wants to lead needs the votes of a majority.**
2. **Whoever leads must stop when it can't reach a majority any more.**

## Why a majority?

> [!IMPORTANT]
> **Pause and predict**
>
> Three nodes. A partition cuts them into two groups, in any way you like. How many of the groups can have a majority?

At most one. That's all there is to it, and it's beautiful: two different majorities always have at least one node *in common*. That node knows what it has promised, and doesn't promise it twice.

It has to be a majority of **all** nodes, and not of those that happen to answer. A node that's alone would otherwise ask everybody, get one answer, its own, and win with 100% of the votes.

## Epochs

Every leader gets a number that has never been used before: its **epoch**. A message from an old leader carries an old number, and nobody listens to it any more. You know the idea from the job queue, where each attempt had a token of its own. Here the numbers also have an *order*, so everybody can see which one is newer.

A node gives only one vote per epoch. So an epoch can never have two leaders.

## Knowing when to stop

Now the hard part. A new leader has been elected on the other side of a broken cable. The old one can't be told. It has to have stopped already.

The leader greets all nodes five times per second, and they confirm. Each confirmation is also a **promise**: "for 2 seconds I won't vote for anybody else". And the leader has a **lease**: it may lead only while a majority has confirmed a greeting that's less than 1 second old.

```go
{{#include ../../../cache/election.go:leading}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> The cable breaks. When does the old leader stop, and when can the first new one be elected? Do they overlap?

The old one stops at most 1 second after its last confirmed greeting. The new one needs a majority, and at least one of those voters has promised the *old* one to wait for 2 seconds. So there's a gap of about a second in which nobody leads. That gap is the price, and it's worth it.

## Two clocks that never meet

Notice what we *didn't* need: a common time. The leader measures its second on its own clock, and each voter its 2 seconds on its own. Nobody ever compares them.

But when does each second *begin*? The leader counts from when it **sent** the greeting. The voter counts from when it **received** it, which is always later. All the uncertainty lies on the safe side. Count from the confirmation instead, and there's a hole as wide as the network is slow. You've seen the same trick in [The Worker](../queue/worker.md).

One thing is left. The clocks must run at about the same *speed*. If the voter's clock runs twice as fast as the leader's, its 2 seconds are over in 1. That's exactly where our limit is, and a test steps up to it:

```go
{{#include ../../../cache/election_test.go:drift}}
```

At a speed ratio of 2, it's safe. At 2.01, there are two leaders. Real clocks are off by far less than one in a thousand. But it's good to *know* where a design breaks.

A clock must also never jump. When a computer corrects its time by a minute, a lease must not get a minute longer. And it must never stand still. On some systems, even the steady clock stops while the whole machine sleeps. A leader on a laptop whose lid was closed may wake up and believe, for a moment, that its lease has hardly aged. Our rules can't protect against that. They assume that time passes, so nodes belong on machines
that don't sleep:

```go
{{#include ../../../cache/shard.go:clock}}
```

## Giving a vote

```go
{{#include ../../../cache/election.go:vote}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> `Save` writes the vote to the disk *before* it's given. What happens without it?

A node votes for A, crashes, restarts, and has forgotten everything. B asks, and gets a vote for the same epoch. Two leaders. It takes one unlucky restart.

It's the oldest rule in this book: answer only after the commit. A vote is an answer.

And after a restart, a node has also forgotten its *promise*. It can't know whom it supported a moment ago. So it keeps still for 2 seconds. By then, any promise that it might have made is over.

## Winning

```go
{{#include ../../../cache/election.go:count}}
```

A candidate votes for itself **last**, when that completes the majority. It looks like modesty, and it solves a real problem. A node that's cut off asks for votes again and again, without ever getting one. If it raised its epoch each time, it would come back an hour later with a huge number, and everybody would have to leave the healthy leader because of it. This way, it doesn't get ahead.

## A hundred thousand disasters

How do you test something like this? You can't pull cables fast enough. And the worst bugs need three unlucky things in a row.

Look at `election.go` again: it has no network, no goroutines, and it never looks at the clock. It gets told what time it is. That's on purpose. It means that a test can *invent* a world: nodes, messages that take a while, get lost, arrive twice or in the wrong order, cables that break in one direction, clocks that run wrong, nodes that restart, and nodes that freeze for five seconds and then go on as if nothing had happened.

```go
{{#include ../../../cache/election_test.go:check}}
```

After every single step, it looks at all the nodes at the same true moment, which nobody in the real world can do. Ten thousand such stories take about two seconds. We ran 100,000, and there were never two leaders.

Is the test any good, then? We put 30 bugs into the election, one after the other. Here are a few, with the number of the first story that found each one:

| Bug | Found in story |
|---|---|
| votes aren't saved | 0 |
| a majority of those who answered | 1 |
| no lease | 6 |
| voting twice in one epoch | 12 |
| voting right after a restart | 27 |
| the lease counted from the answer | 46 |
| the 2 seconds and the 1 second are equal | 970 |

Two of the 30 were never found. It turned out that they weren't bugs: another rule already covered for each of them. That's a useful thing to learn about your own code.

One bug was found by nobody but the simulation. An early version had two candidates that were too polite. Each refused to vote for the other while it was waiting itself, and so they went on asking in turns, for ever. No shard would have had a leader. It appeared in story number 372.

## Checking twice

Every answer that a node gives goes through this function:

```go
{{#include ../../../cache/node.go:do}}
```

> [!WARNING]
> **Common mistake: checking once, at the beginning**
>
> We check that we're the leader, do the work, and check **again** before the answer goes out. Why? The program can be frozen between any two lines, for as long as the operating system likes. It may wake up seconds later, with somebody else in charge, and not have noticed anything. The second check makes the gap tiny. It isn't zero: we could be frozen between the check and the
> sending. The service registry, our ninth project, closes it completely.
>
> For a while, we *had* the second check, and no test that would have noticed if it were gone. A reviewer removed it, and everything stayed green. Now `TestLeaderFrozenInTheMiddle` freezes a leader at exactly that point.

> [!NOTE]
> **What could be different**
>
> **Raft** is the best known way to do this. It also has votes, epochs (it calls them terms) and majorities. And it goes one step further: no change counts until a majority *has* it, so nothing that was confirmed can ever be lost. That's what our cache leaves out, and what we'll build in the ninth project.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "ElectionSimulation|ClockLimit" -v .
> go test -run "ElectionSimulation" . -args "-election.seeds=20000"
> ```

## Exercises

1. In `majority`, return `max(1, (len(e.votes)+1)/2)`, "most of those who answered". Run `go test -run Election .` How many stories does it survive?
2. Five nodes instead of three: how many may fail? And with four? Why does nobody use four?
3. Two of three nodes are gone, and the last one is healthy. It could go on alone. Why don't we let it?

<details>
<summary><b>Solution hints</b></summary>

1. Hardly any. The test prints the story's number, and you can repeat just that one with `-args "-election.seed=N"`.
2. With five, two: three are still a majority. With four, a majority is three as well, so only one may fail, just as with three nodes. The fourth costs money and gives you nothing.
3. It can't know that the others are gone. Perhaps they're both fine, have elected a new leader, and only *its* cable is broken.

</details>
