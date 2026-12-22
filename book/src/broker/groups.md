# Reader Groups

> **Source:** `broker/groups.go`, `broker/groups_test.go`, `broker/server.go` · **You'll learn:** sharing partitions among readers,
> generations, heartbeats, progress that a frozen reader can't overwrite, a number that must never come back, and why it's "at least once".

One reader can keep up with the ledger today. One day it won't, or it will crash, and somebody has to take over its work. So we run three
copies of it. Now they need to agree on two things: who reads which partition, and how far each partition has been read. A **reader group**
is the broker keeping that agreement for them.

## Members, partitions and generations

A group has a name, like `billing`. Every reader that joins it is a **member**, with a name of its own. The group shares out the partitions
of its topics: each partition belongs to exactly one member at a time. Two members reading the same partition would do the same work twice,
and two members committing progress for it would overwrite each other.

Here's what the broker keeps:

```go
{{#include ../../../broker/groups.go:state}}
```

The **generation** is a number that goes up whenever the members change: somebody joins, leaves, or falls silent. Every member learns it
when it joins, and sends it back with everything it does. It's the same idea as the epochs in [Voting](../cache/voting.md) and the tokens in
[Leases](../queue/leases.md): a number that says "I'm talking about *this* version of the world". A member with an old number is talking
about a world that no longer exists.

## Dealing the cards

Who gets which partition? Nobody has to send a list. Every member can work it out from the same facts:

```go
{{#include ../../../broker/groups.go:assign}}
```

The members are sorted by name, and the partitions are dealt out like cards: the first partition to the first member, the second to the
second, and so on, round and round, through all the topics in order. That's **round robin**. Each partition gets exactly one owner, and no
member gets more than one partition more than another.

> [!IMPORTANT]
> **Pause and predict**
>
> The group reads one topic with 4 partitions. Members `one` and `two` are in it. Who gets what? Then `ann` joins.

`one` gets 0 and 2, `two` gets 1 and 3. After `ann` joins, the sorted list is `ann`, `one`, `two`: `ann` gets 0 and 3, `one` gets 1,
`two` gets 2. Notice that `one` lost partition 2 and got 1 instead. Round robin doesn't try to keep partitions where they were. It's simple,
and every change moves a lot.

## Joining

```go
{{#include ../../../broker/groups.go:join}}
```

A member that's new changes the group: `change` raises the generation. A member that's already known only gets its heartbeat noted, and the
same generation as before. That makes joining safe to repeat. A reader that isn't sure whether its join arrived simply joins again.

All members of a group must read the same topics. Otherwise "deal the partitions of the topics" would mean different things to different
members.

```go
{{#include ../../../broker/groups.go:change}}
```

Look at the order in `change`: first the new generation is saved to disk, and only then does anybody get to know it. We'll come back to why.

> [!WARNING]
> **Common mistake: two readers with the same name**
>
> The broker knows members only by their names. Start two copies of a reader that are both called `one`, and the second one's join changes
> nothing: same member, same generation, same partitions. Now two programs read the same partitions and commit over each other, and the
> broker can't tell. Give every copy a name of its own, for example the machine's name and the process id.

## Heartbeats, and 10 seconds of silence

How does the group notice that a member has died? It can't. A dead member and a slow one look the same from outside, as you learned in
[Leases](../queue/leases.md). So it uses the only thing it can see: silence.

Each member sends a **heartbeat** every few seconds: "I'm still here, at generation 7". A third of the timeout is a common choice. A member
that's silent for more than 10 seconds is out, and its partitions go to the others.

```go
{{#include ../../../broker/groups.go:heartbeat}}
```

```go
{{#include ../../../broker/groups.go:expire}}
```

There's no timer that removes silent members. `expire` runs at the start of every join, heartbeat and leave, and looks at the clock *it's
given*. A member's heartbeat that comes back with "rejoin" means: the group changed (maybe because of somebody else), your partitions may
be different now, ask again. The member stops what it's doing, joins, and gets its new partitions.

> [!IMPORTANT]
> **Pause and predict**
>
> `one` joins (generation 1), then `two` (generation 2). Then nobody says anything for 11 seconds. Now `two` sends a heartbeat, and joins
> again. What generation does it get?

**4**, not 3. We tried it. When `two`'s heartbeat arrives, *both* members have been silent for 11 seconds, so both are expired at once. That's
one change, generation 3, and the heartbeat hears "rejoin". `two` joins, which is another change: generation 4, with all four partitions.
Silence counts for everybody, including the member that's asking.

## Committing progress

A member reads events, does its work, and then tells the broker how far it got. That's a **commit**. It's stored as the *next offset to
read*, not the last one read, the same as `next` in [Reading](reading.md). A new owner of the partition starts exactly there.

```go
{{#include ../../../broker/groups.go:commit}}
```

Two checks come before anything is stored:

1. The member is in the group, at the **current** generation.
2. It **owns** every partition that it names.

Then the new progress is saved to disk, and only then is the commit confirmed. That's the oldest rule in this book: answer only after the
commit.

### A reader that freezes

Here's the failure that these checks are for. Member `a` reads partition 1. It's halfway through a batch of events when it freezes, for 30
seconds: a long garbage collection, a virtual machine that was paused, a laptop lid that was closed. After 10 seconds it's expired, and `b`
takes partition 1 over. `b` reads on from the last commit, does the work, and commits 20. Then `a` wakes up. It has no idea that any time
has passed. It finishes its batch and commits 10.

If that commit were accepted, partition 1 would be back at 10, and `b`'s work would be done again. But `a`'s commit carries its old generation, so it's refused with `409 rejoin`. `a` has to join again, and learns the new state of the world.

```go
{{#include ../../../broker/groups_test.go:frozen}}
```

The test uses exactly that story. And it checks the end: `b`'s progress, 20, is still there.

> [!IMPORTANT]
> **Pause and predict**
>
> Isn't the ownership check enough? `a` no longer owns partition 1, so its commit would be refused anyway.

Not always. Ownership can come *back*. `a` owns partition 1, and freezes for 5 seconds, not long enough to be expired. Meanwhile `b`
joins, gets partition 1, commits 20, and leaves again. Now `a` owns partition 1 once more. It wakes up and commits 10, with its old
generation. We tried it with the generation check removed: the commit is accepted, and the progress goes back from 20 to 10. With the check,
it's refused. Only the generation says "you missed something".

## Saved, and never repeated

Progress and the generation are written to a file per group, `groups/group-billing.json`:

```json
{"Generation":2,"Progress":{"ledger.entries":{"2":5}}}
```

```go
{{#include ../../../broker/groups.go:save}}
```

This is the safe way to replace a file, and you'll see it again and again:

1. Write the new content under another name, `….json.tmp`.
2. `Sync` it, so that the data is on the disk.
3. `Rename` it to the real name. A rename replaces the old file in one step: anybody who looks sees the old file or the new one, never half.
4. `SyncDir`, so that the rename itself is on the disk ([What "Saved" Means](saved.md) explains why the folder needs it).

Without step 2, the disk could save the rename before the data. A power cut at the wrong moment would leave an empty file under the real
name, and the old generation would be lost.

Now, why must a generation never repeat? Say a member is frozen at generation 5. The broker restarts and forgets the generation, so it counts
from 0 again. Members come and go, and one day the count reaches 5 again. The frozen member wakes up, commits "at generation 5", and its
number is valid. That's why `change` saves the new generation *before* anybody learns it: a crash can then only lose a number that nobody
has seen.

And at every start, the broker raises every group's generation once more:

```go
{{#include ../../../broker/groups.go:open}}
```

Members aren't saved, so after a restart every reader has to join again anyway. The extra step makes the rule simple to state and to test:
no number handed out before a start is ever valid after it. `TestGroupRestartRaisesGeneration` restarts five times on a real disk, and
`TestGroupCrashes` cuts the power at every single change to the disk in turn, in six different ways, and checks that the next start never
hands out a generation that was handed out before, and keeps every confirmed commit.

A damaged group file stops the broker from starting. Starting at generation 0 instead would be exactly the danger above.

## No clock inside

Look at `groups.go` once more. It never calls `time.Now()`. It has no goroutines and no timers. Every function that needs the time gets it
as an argument, `now time.Time`, and the HTTP handlers pass the real time in. It's the same trick as in `cache/election.go`, which made the
[hundred thousand disasters](../cache/voting.md) possible.

Here it makes the tests exact. `TestGroupExpiry` says "10 seconds later, b's heartbeat is fine; 10 seconds and one millisecond later, a is
gone". No test sleeps for 10 seconds, and none is flaky because the machine was slow. `TestGroupOwners` plays 500 random stories of 100
steps each, members joining, leaving and falling silent, with time jumping forward at random. After every step it checks that each partition
has exactly one owner, and that the generation went up exactly when the members changed.

## At least once

> [!IMPORTANT]
> **Pause and predict**
>
> A member reads events 10 to 19, does the work for all of them, and dies just before it commits 20. What happens?

The new owner starts at the last commit, 10. Events 10 to 19 are done **again**. That's **at least once**: no event is ever skipped, and some
may be handled twice.

Could we commit *before* the work instead? Then a crash after the commit and before the work would skip those events: **at most once**. For
money, a skipped event is a wrong balance for ever. A repeated one can be recognised. So we commit after the work, and make repeating
harmless: [At Least Once, Counted Once](once.md) shows how. You've met this in [It Will Run Twice](../queue/twice.md): "exactly once"
can't be promised by the delivery. It's something the reader builds.

## Over HTTP

```go
{{#include ../../../broker/server.go:group_routes}}
```

The handlers are thin: check the JSON, check that the topics exist and that no offset is beyond the end, then call `groups`. They all need
the read password: a group is part of reading. `GET /groups/{group}/progress` shows what's committed.

> [!TIP]
> **Try it**
>
> With a fresh broker running (`go run . serve dev.json`):
>
> ```powershell
> $b = "http://127.0.0.1:9001"
> curl.exe -s "$b/groups/billing/join" -d '{\"member\":\"one\",\"topics\":[\"ledger.entries\"]}'
> curl.exe -s "$b/groups/billing/join" -d '{\"member\":\"two\",\"topics\":[\"ledger.entries\"]}'
> curl.exe -s "$b/groups/billing/heartbeat" -d '{\"member\":\"one\",\"generation\":1}'
> curl.exe -s "$b/groups/billing/join" -d '{\"member\":\"one\",\"topics\":[\"ledger.entries\"]}'
> curl.exe -s "$b/groups/billing/commit" -d '{\"member\":\"one\",\"generation\":2,\"progress\":{\"ledger.entries\":{\"1\":0}}}'
> curl.exe -s "$b/groups/billing/commit" -d '{\"member\":\"one\",\"generation\":2,\"progress\":{\"ledger.entries\":{\"2\":0}}}'
> curl.exe -s "$b/groups/billing/progress"
> ```
>
> `one` first gets all four partitions at generation 1. Then `two` joins, generation 2, with partitions 1 and 3. `one`'s heartbeat with
> generation 1 is told to `rejoin`. It joins again and gets 0 and 2. Its commit for partition 1 is `refused`, since that's `two`'s now.
> The one for partition 2 is fine. Stop the broker, start it again, and look at `data/groups/group-billing.json`: the generation is 3.

> [!NOTE]
> **What could be different**
>
> - **Sticky assignment.** Keep partitions where they were, and move only as many as needed. Kafka has it. Fewer moves, more code.
> - **The members decide.** In Kafka, one member is chosen to compute the assignment and tells the broker. The broker then doesn't need to
>   know how assignment works, and teams can plug in their own.
> - **Progress kept by the reader.** A reader that writes its results into a database can store its offsets in the same transaction, and
>   never needs the broker's commits. That's exactly-once processing, built by the reader. [At Least Once, Counted Once](once.md) shows it.

## Exercises

1. In the *Try it* above, before you restart the broker, a third member `ann` joins `billing`. What generation and partitions does it get? What must `one` and `two` do?
2. In a copy of `broker/`, remove `|| generation != gr.Generation` from the check in `commit`. Run `go test -run Group -v .` Which tests
   fail, and with what message? Why does one of them fail with "belongs to another member" rather than with "rejoin"?
3. In a copy, delete the lines in `openGroups` that save and raise the generation at start (`g.save(name, gr.Generation+1, …)` and
   `gr.Generation++`). Which test notices?

<details>
<summary>Solution</summary>

1. Generation 3, partitions 0 and 3:

   ```powershell
   curl.exe -s "$b/groups/billing/join" -d '{\"member\":\"ann\",\"topics\":[\"ledger.entries\"]}'
   ```

   Sorted, the members are `ann`, `one`, `two`. `one` and `two` hear `rejoin` at their next heartbeat or commit, join again, and get 1 and 2.

2. `TestGroupFrozenMemberCantCommit` fails with "a's commit after the rebalance: audit/1: that partition belongs to another member" (the partition it names
   changes from run to run: Go visits a map in a random order). Its
   frozen `a` names all partitions, some of which are `b`'s now, so the ownership check still refuses it, with a different error than the test
   expects. `TestGroupOverHTTP` fails with "a commit with an old generation: 200": there, `one` still owns the partition it commits, so
   nothing stops the old commit, and the progress changes. That's the case from "A reader that freezes".

3. `TestGroupRestartRaisesGeneration`: "restart 1: generation 2, want 3 (one for the start, one for the join)". The other tests still pass,
   because members aren't saved: after a restart, everyone must join anyway, and joining raises the generation. The raise at start is the
   belt to those braces, and this test keeps it from being removed by accident.

</details>
