# The Log

> **Source:** `registry/raft.go`, `registry/types.go`, `registry/raft_test.go`, `registry/simulation_test.go` · **You'll learn:** how three
> nodes keep the same list by keeping the same history, how a follower finds out what it lacks, when a change is confirmed, why two copies
> of an old change still aren't enough, and how thousands of invented disasters test all that.

[The last chapter](terms.md) gave us a leader, and never two in one term. Now it has to do its job: take changes, and get them to the other
nodes so that no confirmed one is ever lost.

This chapter and the next two are the hardest of the book. So we take one tiny example, and stay with it: three nodes, `a`, `b` and `c`,
and a handful of changes. If you get lost, draw the three logs on paper. That's what I did, more than once.

## The history, not the list

The nodes don't copy the list. They copy its **history**: a log, in which every change is an entry with a number. Whoever goes through
the same entries in the same order ends up with the same list.

```go
{{#include ../../../registry/types.go:entry}}
```

An entry has two numbers. `Index` is its place: 1, 2, 3. `Term` says in whose time it was written. I'll write both as **place/term**: `3/1`
is entry 3, written in term 1.

This is where our example begins. Node `a` leads in term 1, and three entries have got around:

| place/term | what it says |
|---|---|
| `1/1` | nothing. Each leader begins with an empty entry. You'll see why |
| `2/1` | a ledger is at port 8081 |
| `3/1` | a ledger is at port 8082 |

## Does it fit?

Suppose `c` was switched off after `1/1`. Now it's back, and `a` has a new entry for everybody: `4/1`, a ledger at port 8083. If `c` just
took it, its log would have a hole, and `c` wouldn't know.

So the leader never sends entries alone. It always adds the place and term of **the entry before them**:

```mermaid
sequenceDiagram
    participant a as a (leads, has 1/1 2/1 3/1 4/1)
    participant c as c (has 1/1)
    a->>c: after 3/1 comes: 4/1
    c->>a: no. My log ends at 1
    a->>c: after 1/1 comes: 2/1, 3/1, 4/1
    c->>a: yes. We're equal up to 4
```

If the entry before doesn't match, the follower says no, and where to try next. If it does match, *everything* before it matches too. That
sounds too good. Why is it true?

- There's only one leader in a term, and it writes each place only once. So there's only one `3/1` in the world.
- Whoever has `3/1` took it only because the entry before it matched. And that one, only because the one before *it* matched. And so on,
  down to the first.

One comparison, and two logs with a million entries are known to be equal.

## Leftovers

The second case is less friendly. This time `a` writes `4/1` into its own log, and in that moment its cable breaks. Nobody else gets the
entry. The others choose `b`, which begins term 2 with its empty entry, `4/2`.

| | 1 | 2 | 3 | 4 |
|---|---|---|---|---|
| `a`, cut off | `1/1` | `2/1` | `3/1` | **`4/1`** |
| `b`, leads in term 2 | `1/1` | `2/1` | `3/1` | **`4/2`** |
| `c` | `1/1` | `2/1` | `3/1` | **`4/2`** |

> [!IMPORTANT]
> **Pause and predict**
>
> The cable is mended. `b` greets `a`: "after `4/2` comes nothing new". What does `a` answer? And what happens to its `4/1`, the ledger at
> port 8083?

It says no, because its entry 4 is another one. And it doesn't have to search for the place where the logs part. It knows that the first
three are confirmed, and up to there all logs are equal. So it answers "try after 3". `b` sends `4/2`, and `a` throws its `4/1` away.

May it do that? Yes. `a` never told its client "done", because no second node had the entry. It said "it may have happened, or not", and
the client tries again. A log may forget what was never confirmed. That's the whole contract.

```go
{{#include ../../../registry/raft.go:take_entries}}
```

Look at the loop. It removes entries only where one really *differs*. Cutting the log after the last entry that arrived would be simpler, and
wrong. Messages overtake each other. If "after 2 comes 3" arrives late, when we've already told the leader that we have 4, then cutting after
3 breaks our word.

## When is it confirmed?

The leader keeps two numbers for each node. `next` is the entry that it will send next. That's a guess, and a wrong guess only costs an
extra question. `match` is how far the node's **disk** is known to be equal. That's knowledge, and only a "yes" can raise it.

Let's say `match` is 4 for `a` itself, 3 for `b`, and 1 for `c`. How far has a majority got? Sort them: 1, 3, 4. The one in the middle is
3. Two of the three nodes have at least that much. With five nodes, it's the middle one again.

So entry 3 is confirmed: `a` puts it into its list and answers the client. The followers learn it with the next message, in the field
`Confirmed`. Remember that small delay. **A node can have a confirmed entry and not know that it's confirmed.** In [A Node Without Its
Disk](lost-disk.md), that will matter a lot.

And why can't a confirmed entry get lost? Because of the rule for votes from [the last chapter](terms.md). Nobody votes for a candidate
whose log is older than its own. A majority has the entry, and a new leader needs the votes of a majority. The two always share at least
one node, and that node says no to everybody who lacks the entry.

That's nearly right. There's one hole in it.

## Two of three aren't enough

This is the most famous trap in Raft, figure 8 in [the paper](https://raft.github.io/raft.pdf). The paper needs five nodes to draw it.
Three will do.

We begin afresh. All three nodes have `1/1`, and nothing else.

| What happens | `a` | `b` | `c` |
|---|---|---|---|
| 1. `a` leads in term 1, writes `2/1`, and dies before it can send it | `1/1` `2/1` | `1/1` | `1/1` |
| 2. `c` leads in term 2, with `b`'s vote. It writes its empty entry `2/2`, and dies too | `1/1` `2/1` | `1/1` | `1/1` `2/2` |
| 3. `a` is back, and leads in term 3, with `b`'s vote. It adds its own `3/3`, and sends `b` the old `2/1` first | `1/1` `2/1` `3/3` | `1/1` `2/1` | `1/1` `2/2` |

Our leader puts up to about 1 MB of entries into one message, so a long log arrives in pieces. We look at the moment when the first piece
has arrived, and the second hasn't.

> [!IMPORTANT]
> **Pause and predict**
>
> `2/1` is now on the disks of `a` and `b`, two of three nodes. Is it confirmed? Before you say yes, let `a` die once more and `c` come
> back. Who can win the election?

`c` can. Its last entry is `2/2`, and `b`'s last one is `2/1`. Both logs are equally long, but `c`'s entry is from a newer term. So `b`
finds that `c`'s log isn't older than its own, and votes for it.

| What happens | `a` | `b` | `c` |
|---|---|---|---|
| 4. `a` is dead, and `c` leads in term 4. It sends its log | `1/1` `2/1` `3/3` | `1/1` **`2/2`** `3/4` | `1/1` `2/2` `3/4` |

The `2/1` on `b`'s disk is gone, though a majority had it. If `a` had told a client "done" in step 3, that would have been a lie.

The rule that closes the hole is short: **a leader only counts copies of entries from its own term.**

```go
{{#include ../../../registry/raft.go:confirm}}
```

Why does that help? Go back to step 3, and let `3/3` arrive at `b` too. Now `b`'s log ends in term 3. When `c` comes with its `2/2`, `b`
says no. Nobody without `3/3` can win any more. So `3/3` is safe, and `2/1` with it, because it lies *before* `3/3` in every log that has
it. The old entry is confirmed after all, along with the new one.

And now you know what the empty entry is for. After a change of leaders, there may be old entries in the log that the new leader isn't
allowed to count. If no client wanted anything, they would hang there for hours. So a new leader writes something of its own at once, even
if it has nothing to say.

> [!WARNING]
> **Common mistake: "it's on a majority, so it's safe"**
>
> I had read the paper, and the sentence still sounds right to me every time. It's true for entries of the current term, and that's nearly
> all of them. To make it false, you need three leaders within a few moments, each of whom reaches hardly anybody. No test by hand finds
> that.

## A core that touches nothing

You know the trick from [Voting](../cache/voting.md). `election.go` had no clock and no network, so a test could invent both. `raft.go`
goes one step further and doesn't touch the **disk** either.

It gets told what happens: `tick` (this is the time now), `receive` (a message came), `propose` (a client wants a change). And it's asked
for its wishes: `work` returns what should be saved, sent and applied. When the caller has saved it all, it says so with `saved`.

That looks like a detour. But it means that a test can kill a node *between* any two of these steps: after the vote is on the disk and
before the log is, or while it's sending the second of four messages. With a `Save` hidden inside the core, there would be no such place.

## Inventing disasters

`simulation_test.go` runs whole clusters in made-up time. Each **story** has three or five nodes and 40 seconds of trouble. Messages get lost,
come twice, or come five seconds late. Cables break in one direction. Nodes freeze, die and lose their disks. Then the trouble ends, and
everything must work again. All chance comes from one number, the **seed**. The same seed always gives the same story, so you can look at a
mistake again and again.

After every step, the test compares the node with something that no real node can know, namely what really happened:

```go
{{#include ../../../registry/simulation_test.go:check}}
```

`s.truth` holds every entry that was ever confirmed. No leader of a later term may lack one, and no node may ever have another in its
place.

The default is 1,000 stories. When I ran them, they had 4,446 leaders, 114,194 confirmed changes, 37,866 killed nodes and 1,955 lost disks,
and no complaint. On this laptop (Intel Core Ultra 9 185H, Windows 11), that takes a second or two.

## Is the test any good?

A test that never complains may be blind. So we planted mistakes in a copy, one at a time, and let the simulation look for each of them
three times, with other seeds each time. This is the first story that
noticed, in each of the three rounds:

| The mistake | Found in story |
|---|---|
| a vote for anybody, however old their log | 0, 7, 2 |
| "I have it", sent before the disk has it | 14, 4, 69 |
| an old message cuts the log | 5, 6, 3 |
| the *longer* log wins, whatever its last term | 145, 22, 56 |
| old entries counted, as in our table | 578, 2269, 1326 |
| a vote sent before the disk has it | 1790, 1954, 2400 |

The last lines should worry you. **The default run of 1,000 stories can miss a real mistake.** A vote that's sent too early does harm only
if the node dies in the very moment between sending and saving, and somebody else asks for its vote right after. So a green test after a
change to this file means little until you've run many more. The automatic checks on GitHub run 5,000, and after a change to the core we
run 20,000.

More stories don't always help. Our first simulation never found the counted old entry at all. Pure chance hardly ever makes three
short-lived leaders in a row. So we taught it to *aim*: `oldEntry` in the same file brings the nodes near the situation of our table, and
leaves the rest to chance.

### Two finds

**An answer to somebody who's gone.** In story 8762, a confirmed read gave an old list. A leader that wants to be sure that it still leads
greets the others with a number, the **round**, and waits until a majority has answered that round ([Reading the Truth](reading.md) has the
details). One leader had died, restarted, and won again. Its rounds began at another random number, and a lower one. Then an answer came to a
greeting from its *earlier life*, with a huge old round in it. To the leader, that looked like "I've answered every round up to nine
million", so it never waited for this node again. Now, whoever gets a greeting from an old term answers without the round.
`TestAnswerToEarlierLifeIsNoRound` tells the story step by step.

**The node that made everybody wait.** A node lacks an entry, so it can't win. But it's the first to lose its patience, raises the term, and
asks for votes. In an early version, everybody who heard of a higher term began to wait afresh. So those who *could* win never got as far as
trying. Nothing was lost. There just wasn't a leader. Now a higher term is no reason to wait. If we put that mistake back, the simulation
doesn't notice, even in 15,000 stories, but `TestShortLogDoesNotBlockTheOthers` does. So we keep both kinds of test: the simulation finds
what nobody thought of, and the small one makes sure that it stays found.

> [!NOTE]
> **What could be different**
>
> - **Leave holes and fill them later.** Raft's log grows only at its end. Older ways to agree, such as Paxos, decide each place on its
>   own. That can be faster if one entry is slow, and it's harder to understand, which is why Raft was invented.
> - **Use a finished one.** etcd and Consul both have a Raft that many people have tested for years. For real work, take one of those.

> [!TIP]
> **Try it**
>
> In the folder `registry`:
>
> ```powershell
> go test -count=1 -v -run "OldTermEntry|TestSimulation$" .
> go test -count=1 -run "TestSimulation$" . -args "-raft.seeds=20000"
> ```
>
> `TestOldTermEntry` is our table with the paper's five nodes. It runs twice: once the leader's own entry gets stuck, and once it arrives.

## Exercises

Copy the folder `registry` to `registry-copy`, next to it, and change only the copy.

1. In `confirm`, take the rule away: delete `&& r.termAt(index) == r.vote.Term`. Run the first command of the box above. What do the two
   tests say?
2. In `take`, let every message cut the log, whether something differs or not: replace `!r.has(e.Index, e.Term)` with
   `e.Index > r.confirmed`. Run the same command. The simulation complains about a node that lacks entries. Why does the leader never send
   them again?
3. Five nodes, and the leader of term 4 sees these values in `match`: 9, 9, 7, 5, 2. Entries 1 to 6 are from term 3, the others from term
   4. How far is the log confirmed? And if entry 7 were from term 3 too?

<details>
<summary>Solution</summary>

1. `TestOldTermEntry`: "this should be so, and isn't: nothing is confirmed by counting the copies of an old entry". And the simulation
   stops at seed 578: "node 1 leads in term 22 without entry 78, which was confirmed". Of the 1,000 default stories, that's the first one
   that goes wrong. In two of our three rounds, 1,000 wouldn't have been enough.
2. Seed 5 says "node 2 has 23 entries, and 30 were confirmed 5 s ago". The follower had more entries, and had said "I have them". Then an
   old message arrived late and cut them off. But the leader has written the first answer down in `match`, and it never goes back behind
   `match`. Why should it? A node that says "I have it" has to keep it.
3. Up to 7: that's the one in the middle, so three of five have it, and it's from the leader's own term. If 7 were from term 3, nothing new
   would be confirmed yet. The leader has to wait until a third node has entry 8, and then 7 and 8 are confirmed together.

</details>

All of this counts copies "on a disk", as if that were one simple step. The next chapter looks at what it takes: [On Disk](disk.md).
