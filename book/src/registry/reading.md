# Reading the Truth

> **Source:** `registry/raft.go`, `registry/node.go`, `registry/raft_test.go`, `registry/node_test.go` · **You'll learn:** why a leader can't
> trust itself when it's asked a question, what one round of greetings proves, when an old answer is good enough, how to wait for news, and
> two bugs that came from looking in the wrong place.

Up to here, we've cared about changes. A confirmed change is on a majority's disks, and [not even a lost disk](lost-disk.md) makes it
disappear. Now somebody asks a simple question: where is the ledger?

The leader has the list in memory. It could look, and answer. What could be wrong with that?

## The leader that was asleep

In the cache, we left a gap open and [promised to close it here](../cache/voting.md#checking-twice). This is the gap:

```mermaid
sequenceDiagram
    participant P as a program
    participant A as node 0, leads term 1
    participant B as node 1
    participant C as node 2
    Note over A: frozen
    B->>C: vote for me in term 2
    C->>B: yes
    P->>B: the ledger moved to :8084
    B->>C: write that down
    B->>P: done
    Note over A: goes on
    P->>A: where is the ledger?
    Note over A: "I'm the leader, and my list says :8081"
```

A virtual machine can be stopped and continued a few seconds later. So can a program, by a busy system. When node 0 goes on, nothing in its
memory has changed. It believes that it leads, and that its list is the newest. Both are wrong, and it can't notice that by looking at itself.

Would a look at the clock help? Often. Our leader [steps down](terms.md) when it hasn't heard from a majority for 2 seconds. But a machine
can be frozen together with its clock, or be frozen again right after the look. A check that's followed by an answer always has a moment
in between.

> [!IMPORTANT]
> **Pause and predict**
>
> Node 0 can't find out alone whether it still leads. Whom does it have to ask, and what must they say? And does it matter *when* they said it?

## One more round

It asks everybody, and it needs answers from a majority, *in its own term*, to a question that it sent *after* the read began. Yesterday's
answers prove nothing about today.

There's no need for a new kind of message. A leader sends greetings anyway, and each one is answered. We only have to tell the answers apart, so
each round of greetings has a number, and the answer repeats it:

```go
{{#include ../../../registry/raft.go:read}}
```

`read` begins a new round and writes down two things: the number of the round, and how far the log was confirmed at that moment. `finishReads`
is called whenever an answer comes in. The read is decided once a majority has answered this round or a later one.

Why is that enough? Suppose that somebody else had become the leader before we asked, and had confirmed a change. For its election it needed
a majority, and for our round we need one too. Two majorities share at least one node. That node has moved on to the new term, so its answer
carries a higher number. Our old leader doesn't count it. It steps down, and the read fails. So if the round succeeds, nobody else can have
confirmed anything before the read began.

And if the leader is frozen *after* the round, just before it sends its answer? Then a newer change may be confirmed before the answer
arrives. That's fine: the two happened at the same time, and either order is right. What we promise is exact: **a confirmed read sees every change that was confirmed before the read began.** The cache checked
whether it *was* still the leader, and a moment later that could be out of date. We only need to know something about the past, and the
past doesn't change any more.

A round costs one trip to the other nodes and back. It needs no entry in the log. And if a hundred reads arrive before the round has gone out, they
all share it: that's what `unsent` is for.

This is the test, with a leader that's frozen, clock and all:

```go
{{#include ../../../registry/raft_test.go:frozen}}
```

I took the round out, in a copy. Then the old leader answers from its old list, and the test says so:

```text
the read failed, and wasn't answered from the old list. Got [{ID:1 Index:1 OK:true}]
```

## A new leader has everything, and doesn't know it

There's a second trap in `read`. Look at `max(r.confirmed, r.ownFirst)`.

A new leader has every confirmed entry in its log, because the [election](terms.md) makes sure of that. But it may not know yet *that* they're
confirmed. The old leader counted the answers, told its client "done", and died before it told the others. The new one has the entry on its disk,
and its list doesn't show it.

`ownFirst` is the empty entry with which the new leader's term began. Once that one is confirmed, everything before it is too, as you've seen
in [The Log](log.md). So a read waits for it. Without that, the simulation needed only four stories to find a read that was too old:

```text
seed 3: after 45.81226604s: a confirmed read at node 1 saw 46 entries, and 60 were confirmed before it began
```

## Asking any node

Programs don't know who leads, and they shouldn't have to. So a follower can give a confirmed answer too. It asks the leader for one number, how
far the log is confirmed, and then waits until its own list is that far:

```go
{{#include ../../../registry/node.go:read_anywhere}}
```

The list itself doesn't travel between the nodes. And a follower that passes a change on to the leader does the same afterwards: it waits
until its own list has the change, before it says "done". So a program that registers and then asks the same node always finds itself. (If that wait
takes too long, the change is still made, and the node says so.)

## Old answers are fine, mostly

A confirmed read needs a majority. When two of three nodes are away, nobody gets one. Should the gateway then know no ledgers at all?

Think about what the list is for. If it's three seconds old, one address may be dead, and the gateway notices that by itself. If there's no
list, nobody pays. So there are two ways to ask, and whoever asks [can choose](../cache/two-kings.md#the-law-behind-it):

| | `GET /v1/services/ledger` | `… ?confirmed=true` |
|---|---|---|
| Who answers | any node, from memory | any node, after asking the leader |
| Without a majority | the last list that it had | `503` |
| Can it be old? | yes | no |
| Who uses it | the gateway, all day | `registry find`, which falls back to the other one and warns you |

An old answer is only fair if you can tell. So each one has a field `in_touch`. It's `false` when the node hasn't heard from a leader for 2
seconds. Then the gateway asks another node, and if none is in touch, it takes the newest list that it was given.

## Waiting for news

The gateway wants to hear quickly about a new ledger. Asking every second would mean a delay of up to a second, and thousands of answers that
say "nothing new". So it asks once, and the node keeps the question open: `?after=17&wait=30s` means "answer as soon as you have
something newer than version 17, or in 30 seconds".

```go
{{#include ../../../registry/node.go:wait}}
```

`news` is a channel that nobody ever sends anything on. It gets *closed* when something changes, and a new one takes its place. Reading from a
closed channel returns at once, for everybody. So one `close` wakes a thousand waiting requests, and we don't have to know who they are.

> [!WARNING]
> **Common mistake: looking first, and listening afterwards**
>
> The list and the channel are taken under the same lock. Suppose we read the list, let go of the lock, and fetched `n.news` a moment
> later. If the change comes in between, we've read the old list and hold the *new* channel. The news that we wanted is already over, and we'd
> sleep for 30 seconds next to it. Whenever you wait for a change, begin to listen before you can miss one.

A node that's behind waits as well. If you've seen version 17 at node b, and ask node c, which is only at 12, it doesn't show you its old list.
So as long as you say what you've seen, you never go back in time.

There's one exception. If the node loses touch with the leader, it answers at once, with `in_touch: false`. News may be there by now, and this node
would be the last to know.

## The node that couldn't notice

Our first version of `in_touch` was the obvious one. The node's main goroutine, the only one that talks to the Raft core, notes when it last heard from a leader. After 2
seconds without a word, it sets `in_touch` to false.

Then we tried a disk that hangs. A real one can do that: a cable, a controller, a network drive. `Sync` is called, and doesn't return.

> [!IMPORTANT]
> **Pause and predict**
>
> The leader's disk hangs, so its main goroutine stands still in `Sync`. The goroutines that answer programs still run. The other two nodes elect
> a new leader. What does the old one say about `in_touch`, after 10 seconds, or after an hour?

`true`, for ever. The goroutine that would notice the silence is the one that's stuck. Nobody else was looking. Programs got an old list,
with a stamp on it that said "fresh":

```text
a node with a stuck disk says {Service:ledger … Version:3 InTouch:true Copies:[{ID:one URL:http://127.0.0.1:8081 State:ok}]}
```

That copy had signed off at the new leader. So now the main goroutine notes the time in each of its rounds, in `turned`, and whoever *reads*
the answer looks at how old that note is:

```go
{{#include ../../../registry/node.go:in_touch}}
```

```go
{{#include ../../../registry/node_test.go:stuck_disk}}
```

The lesson goes far beyond disks. **A part that's broken can't be the one that reports it.** A sign of life has to be something that goes stale by
itself, and somebody else has to check its age. You know that from leases, and [Gone or Just Silent?](silence.md) does the same with whole programs.

## The sign-off that overtook its registration

The second bug was also about looking in the wrong place. A program registers, and is stopped right afterwards. `run` signs it off, and the registry
answers `204`: it's off the list. A moment later, the program is on the list. It has long ended. And nobody will take it off, as you'll see in
the chapter about [silence](silence.md), if the service has only one or two copies.

What happened? To save useless entries, the leader looked at its list before it put a change into the log. Sign off a copy that isn't on the
list? Then there's nothing to do, and that's a success.

But the list only has what's *finished*. The registration was in the log already, and waited for the disks of the others. So "it isn't on
the list" was true, and "there's nothing to do" was wrong.

```go
{{#include ../../../registry/node_test.go:overtakes}}
```

With the old code, this test ends with:

```text
signed off, and still on the list: [{ID:one URL:http://127.0.0.1:8081 State:ok}]
```

The cure is to put the sign-off into the log, always. There it stands behind the registration, and when its turn comes, `apply` decides with
everything before it in place. The shortcut remains only for a registration, where the worst case is harmless: "the list is full", though a sign-off
that's on its way would have made room. Then `run` says so in its log, and tries again.

```go
{{#include ../../../registry/node.go:propose}}
```

It's the same mistake as checking a balance before taking [the lock that protects it](../api/transactions.md). A decision belongs where the
order is fixed. In the ledger, that's behind the lock. Here, it's in the log.

> [!NOTE]
> **What could be different**
>
> - **Reads as entries in the log.** Then they have their place in the order, and nothing has to be proven. It's the simplest way, and each
>   read costs a trip to the disks of a majority.
> - **A lease for the leader**, as in the cache. "Nobody else can be elected within the next second, so I may answer alone." That saves the
>   round. But then a clock that runs wrong gives wrong answers. With our rule, it only makes us slow.
>   The [Raft paper](https://raft.github.io/raft.pdf) describes our way and the lease at the end of section 8.

> [!TIP]
> **Try it**
>
> With the three nodes running as in [the first chapter](who.md#setting-up), put something on the list and ask for it:
>
> ```powershell
> $shop = "http://127.0.0.1:8501/v1/services/shop"
> Invoke-RestMethod -Method Put "$shop/copies/one" -ContentType application/json -Body '{"url":"http://127.0.0.1:9000"}'
> Invoke-RestMethod $shop
> Measure-Command { Invoke-RestMethod "${shop}?after=1000&wait=5s" } | Select-Object TotalSeconds
> ```
>
> There's no version 1000, so the last one takes 5 seconds. Now stop nodes b and c, wait 3 seconds, and ask the one that's left:
>
> ```powershell
> Invoke-RestMethod $shop
> Invoke-RestMethod "${shop}?confirmed=true"
> .\registry.exe find shop
> ```
>
> The first answer has the copy, and `in_touch : False`. The second is an error with the code `no_leader`. And `find` prints the
> address, with a warning that it may be old. Start b and c again, and take the copy off:
>
> ```powershell
> Invoke-RestMethod -Method Delete "$shop/copies/one"
> ```

## Exercises

1. In a copy of the folder, let a leader believe itself: in `finishReads`, change `n := 1 // ourselves` to `n := r.Nodes`. Run
   `go test -run "FrozenLeaderRead|Simulation" .` Who notices? Then give the simulation more stories: `go test -run Simulation . -args
   "-raft.seeds=2000"`.
2. A gateway has seen version 500. Somebody empties all three nodes and starts them again, so versions begin at 1. The gateway asks with
   `after=500&wait=30s`. What does it get, and when? How can it know that version 4 is newer than 500?
3. Would a confirmed read be right if the leader did the round first, and noted `r.confirmed` only after it?

<details>
<summary><b>Solutions</b></summary>

1. `TestFrozenLeaderRead` fails at once. The simulation's usual 1,000 stories all pass. With 2,000, mine found it in story 1055: "a confirmed read
   at node 4 saw 74 entries, and 75 were confirmed before it began". It takes a leader that's cut off, a new one that has just confirmed something, and a
   read in the second or so before the old one steps down. That's why we have both: a simulation finds what nobody thought of, and a small test
   makes sure of what we did think of.
2. The node waits, because 4 isn't more than 500. After 30 seconds, it answers with the list that it has. That answer names another `cluster`, a
   random word that the first leader ever writes into the log. The gateway compares that first, and only then the versions.
3. Yes, it would still see everything from before the read. It might only wait for a little more than it needs to: changes that were confirmed while the round was
   on its way. We note it first, because then the read waits for as little as possible.

</details>

The list that we're reading grew out of a log, entry by entry. That log can't grow for ever. The next chapter is about
[throwing most of it away](snapshots.md).
