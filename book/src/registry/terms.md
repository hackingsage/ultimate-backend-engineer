# Terms and Votes

> **Source:** `registry/raft.go`, `registry/raft_test.go` · **You'll learn:** numbers instead of clocks, who deserves a vote, why two leaders at once can be
> harmless, how a node asks before it stands, and when a healthy leader has to go.

In [the last chapter](agreeing.md), a node that had been cut off came back with the longest list and won, although everything on that list was from a time that was over. We need a way to say *when* a change was made, without a clock.

## Counting leaders

Each time a node wants to lead, it takes a number that's one higher than the highest it has heard of. That's a **term**. You know it from the cache, where it was called an [epoch](../cache/voting.md#epochs). Three rules come with it:

- A node gives **one vote per term**. To lead, you need a majority of the votes, so a term has at most one leader.
- Every message carries its sender's term. Whoever hears a higher one moves on to it at once. A leader that hears a higher one isn't a leader any more.
- New here: **every entry carries the term** of the leader that put it there.

Look again at the story from the last chapter, now with terms:

| | Its entries, with their terms |
|---|---|
| Node 0, cut off | x (term 1), y (term 1) |
| Node 2 | ledger (term 2) |

Two entries against one, but now you can see it: node 2's entry is newer. No clock was asked. The order comes from the votes.

## Who deserves a vote?

```go
{{#include ../../../registry/raft.go:give_vote}}
```

`free` is the one vote per term. The new part is `asNewAsOurs`. It compares the *last* entries of two logs. The higher term wins, and only if the terms are equal, the longer log does.

> [!IMPORTANT]
> **Pause and predict**
>
> Node 0 asks node 2 for its vote, for term 3. What does node 2 say? And if node 2 asks node 0?

Node 2 says no: 1 is less than 2, and the length doesn't matter. Node 0 says yes. So only node 2 can win, and the ledger stays on the list.

This is the sentence that carries the whole part, so go through it slowly. A confirmed change is on a majority of the nodes. A new leader needs the votes of a majority. The two majorities share a node, and that node *has the change and votes for nobody
who lacks it*. So **every leader has everything that was ever confirmed.** The leader never has to collect what it missed. If it missed something, it isn't elected.

Is the difference between "longest" and "newest" worth two comparisons? I changed `asNewAsOurs` in a copy, so that only the length counts, and ran the simulation, which [the next chapter](log.md) introduces. It tells made-up disaster stories, and story 145 went wrong: `node 1 leads in term 5 without entry
52, which was confirmed`.

## Two leaders, and nothing happens

The cache works hard to never have two leaders at the same moment. Its leader has a [lease](../cache/voting.md#knowing-when-to-stop) of one second, and the voters keep still for two. That needs clocks that run at about the same speed. And it leaves a tiny gap: a leader that's
frozen between "do I still lead?" and its answer.

Raft gives that up. Two leaders at the same moment are allowed:

```mermaid
sequenceDiagram
    participant A as a, leads in term 1
    participant B as b
    participant C as c
    Note over A: is cut off, and doesn't know it
    B->>C: vote for me in term 2
    C->>B: yes
    Note over B: leads in term 2
    Note over A,B: two leaders!
    A--xB: add x (term 1)
    A--xC: add x (term 1)
    B->>C: add ledger (term 2)
    C->>B: I have it
    Note over B: confirmed
```

> [!IMPORTANT]
> **Pause and predict**
>
> For a second, `a` and `b` both believe that they lead. A client asks `a` to add x. What's the worst that can happen?

The client waits, and gets no confirmation. `a` needs a second node for its change, and it has none. And if the cable is mended in that very moment? Then `a`'s message arrives with term 1, at nodes that have
moved on to term 2. They refuse, tell `a` their term, and `a` steps down.

So the old leader can *want* what it likes. **It can't confirm anything**, because the majority that it would need already follows somebody else. The cache prevents two leaders with clocks. Raft makes the second one powerless with numbers. If a clock runs wrong, we get slower, and nothing else happens.

(Changes are safe. *Reading* from an old leader is another matter: it needs nobody's help to tell you old news. That's [Reading the Truth](reading.md).)

## The life of a node

```mermaid
stateDiagram-v2
    [*] --> follower
    follower --> asking: no leader heard for 1 to 2 s
    asking --> candidate: a majority would vote for me
    candidate --> leading: a majority did
    asking --> follower: a leader greets
    candidate --> follower: a leader greets, or a higher term
    leading --> follower: a higher term, or no majority for 2 s
```

A leader greets everybody five times per second. A follower that hears nothing for a while loses its patience. All of this happens in one small function, which is called every 50 milliseconds and told what time it is:

```go
{{#include ../../../registry/raft.go:tick}}
```

(`mayStand` and `askWho` belong to [a node that has lost its disk](lost-disk.md).)

The patience is between 1 and 2 seconds, at random, and rolled again each time. Why random? If `b` and `c` lost their patience in the same moment, each would vote for itself, and neither would get the second vote. With equal patience, they'd do it again, and again. With random patience, usually one is
earlier, and the other votes for it.

I killed the leader twenty times, and asked another node to change something until it worked: it took **0.95 to 1.79 seconds**. That fits. (It can be a bit less than 1 second, because the patience counts from the last greeting, and not from the kill.) There are two followers left, and the more impatient one decides.

## Asking first

Now for a nuisance. Node `c` is cut off for ten seconds. It hears no leader, so it raises its term and stands. Nobody answers. It raises its term and stands again. When the cable is mended, `c` is in term 10, and the healthy leader is in term 1.

> [!IMPORTANT]
> **Pause and predict**
>
> Whoever hears a higher term moves on to it, and a leader steps down. What does `c` do to the others when it comes back?

It overthrows a leader that everybody was happy with. It doesn't even win, because its log is old. But for a second or two, nobody leads, only because a node with a bad cable shouted a high number.

So a node asks before it raises anything: *would* you vote for me?

```go
{{#include ../../../registry/raft.go:ask_first}}
```

The others answer no if they've heard a leader in the last second, or if the asker's log is too old. And they write nothing down, since the question changes nothing and the answer promises nothing. Only with a majority of "I would" does a node really stand:

```go
{{#include ../../../registry/raft.go:stand}}
```

A node that's cut off never gets that far. Its term stays where it was. This is called **pre-vote**. A test shows both, with a node that's cut off for ten seconds:

```text
asking first true: term 1 before, and 1 after
asking first false: term 1 before, and 10 after
```

The cache had a simpler trick for the same problem: a candidate voted for itself [last](../cache/voting.md#winning). Here we ask in a separate step, because it also keeps out a node that *can* reach a majority but shouldn't disturb it.

Notice the comment at `stand`: our own vote doesn't count yet either. It counts once it's on the disk. A vote is a promise, and [On Disk](disk.md) is about keeping it.

## When a leader has to go

There's one more line in `tick`: a leader that isn't in touch with a majority becomes a follower.

```go
{{#include ../../../registry/raft.go:step_down}}
```

If an old leader can't do any harm, why bother? Because of those who are waiting. Somebody asks `a`, which is cut off, to register a ledger. As long as `a` believes in itself, it says "one moment, please". Once it steps down, it says "I have no leader, ask somebody else", and `registry run` goes on to the next
node.

There's an even worse case: a cable that's broken in *one* direction. `a` can send, but hears nothing. Its greetings arrive, so the others are content and elect nobody. But no confirmation comes back, so no change ever gets through. Everybody looks healthy, and nothing works. After 2 seconds, `a`
notices that nobody has answered, falls silent, and the others can go on without it.

I took that line out, too. The simulation still passed a thousand stories, because nothing *wrong* happens. But a test with real nodes, `TestNoMajority`, hung until its time was up: somebody was waiting for an answer from a leader that would never give up hoping.

That's a useful way to sort the rules of this chapter:

| Without it, something false happens | Without it, nothing happens, for too long |
|---|---|
| One vote per term | Random patience |
| Votes only for a log that's as new as mine | Asking first |
| A majority of all nodes | Stepping down |

People call them **safety** and **liveness**. Clocks appear only on the right side.

> [!WARNING]
> **Common mistake: tuning the patience on a quiet laptop**
>
> With 100 milliseconds of patience, a dead leader is replaced almost at once, and it works beautifully in every demonstration. Then a machine is busy, a disk takes 300 milliseconds, and a healthy leader is replaced. The new one is just as slow. Patience must be much longer than the slowest *normal* answer, and not just longer than the
> usual one.

> [!NOTE]
> **What could be different**
>
> - **The Raft paper's own patience** is 150 to 300 milliseconds. We take 1 to 2 seconds: our nodes share a laptop with everything else, and nobody dies if a registration takes a second longer.
> - **A favourite.** Some systems prefer a certain node as the leader, such as the one in the main building, and hand the office over in good order. We take whoever comes first.
> - **A leader's lease**, as in the cache, would let the leader answer readers without asking anybody. It's faster, and safe only as long as the clocks behave.

> [!TIP]
> **Try it**
>
> With the three nodes running, look who leads with `.\registry.exe status`, and stop that one with Ctrl+C. Count to three, and ask again:
>
> ```text
> NODE            ROLE     TERM  LAST ENTRY
> 127.0.0.1:8501  follows  2     7
> 127.0.0.1:8502  leads    2     7
> 127.0.0.1:8503  connectex: No connection could be made because the target machine actively refused it.
> ```
>
> Then start it again. It comes back as a follower, and the term stays. Try the test about the cut-off node, too:
>
> ```powershell
> go test -run ReturningNode -v .
> ```

## Exercises

1. Give the vote away too easily. In a copy of the `registry` folder, in `giveVote`, let `free` always be true: `free := true`. Which of the rules breaks? Run `go test -run 'TestSimulation$' .` there.
2. Take the original again, and remove only `|| !r.asNewAsOurs(m)` from `giveVote`. Run the same command. Then run it with more stories, and don't forget the quotes:

   ```powershell
   go test -run 'TestSimulation$' . -args "-raft.seeds=50000"
   ```

   Why does it take so long to be found?
3. Three nodes, terms and last entries: `a` has (term 3, entry 7), `b` has (term 2, entry 9), `c` has (term 3, entry 6). Who can be elected, and by whom?

<details>
<summary>Solution</summary>

1. One vote per term. The simulation says, for example, `term 1 had the leader {node:3 life:2}, and now {node:0 life:2}`: two leaders in one term. Now the numbers don't tell the times apart any more, and all the rest falls with it. (My first one was story 209. "life" counts the restarts of a node.)
2. With 1,000 stories, the test is green. The rule is missing, and the simulation doesn't notice! With 50,000, it fails at story 2073: `node 3 leads in term 4 without entry 59, which was confirmed`. Asking first uses the same comparison, so a node with an old log hardly ever gets as far as asking for real votes. It takes
   more bad luck, such as a voter that gets a new entry between the question and the vote. Remove it from `wouldVote` too, and the very first story fails. Two rules that overlap are a comfort, and they hide each other's mistakes from your tests. That's why this rule also has a small test of its own, `TestOldLogGetsNoVote`, which notices at once.
3. `a` can, with the votes of `b` or `c`: term 3 is newer than 2, and at equal terms, 7 is more than 6. `c` can, with the vote of `b`, but not of `a`. `b` gets no vote from anybody but itself, although its log is the longest.

</details>
