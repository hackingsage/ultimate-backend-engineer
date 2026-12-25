# Snapshots, and Followers That Are Far Behind

> **Source:** `registry/list.go`, `registry/node.go`, `registry/raft.go`, `registry/disk.go` · **You'll learn:** how a log becomes a list on
> three nodes without a difference, what must never be in that code, what a version is for, how to throw the log away safely, and what to
> do for a follower that needs a part you've thrown away.

Our log holds every change that was ever made. A ledger comes, a ledger goes, one falls silent and comes back. After a year, that's a very
long story about a very short list. Every node reads all of it at each start. And nobody will ever ask what happened in March.

What we need is the list, and the changes since. But before we can throw anything away, we must be sure that all nodes have made the same list out of
the same story.

## From the log to the list

This is all that a node remembers about who is where:

```go
{{#include ../../../registry/list.go:list}}
```

Each service has its copies, and a copy has an id, a URL and a state. `apply` makes one confirmed change:

```go
{{#include ../../../registry/list.go:apply}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> It would be nice to see since when a copy has been on the list. A colleague adds one line to `apply`: `now.Since = time.Now()`. All tests on
> one node pass. What goes wrong on three?

Each node applies the entry at a different moment. A follower that was off for a day applies it a day later. So the three lists differ, and
which answer you get depends on whom you ask. Nobody sees an error.

Raft makes sure that all nodes have the same *log*. That they have the same *list* is up to `apply`. The rule is easy to say: **the same
changes, in the same order, must give the same result, whenever and wherever they're applied.** This is called a **deterministic state machine**. So `apply`
may not use

- **the clock**, for the reason above,
- **chance**: a random id must be made up *before* the change goes into the log. `run` does that for a copy, and the leader for the cluster's id,
- **the order of a map**: Go deliberately mixes it up each time. `oldestEmpty`, which you'll meet in a moment, sorts the names first,
- **anything outside**: files, settings, or the answer of another program.

If you do want the time in the list, the leader reads its clock *once* and puts the time into the entry. Then it's a part of the change, like the
URL.

## The version of Go is outside, too

There's a sneaky one on that last list. A registration needs a URL that makes sense, and Go has a function that takes URLs apart, `url.Parse`. We didn't use it:

```go
{{#include ../../../registry/list.go:check_url}}
```

That looks like a beginner's mistake. Everybody tells you not to parse URLs with a regular expression. But think of an update. You stop node a,
start it with a new version of our program, built with a new version of Go, then node b, then node c. That's how you want to do it, because the
registry works all the time. For a while, two versions of Go apply the same log.

And they don't always agree. Since Go 1.26, `url.Parse` [refuses](https://go.dev/doc/godebug) an address like `http://localhost:1:2`, with one colon too many. Go 1.25
took it. That's a good change, and in most programs you'd never notice. Here, one node would put the copy on its list, and the other would
return an error and leave it out. From then on, their lists are different, and nothing ever brings them together again.

Our own rule is stricter than either of them, and it only changes when *we* change it. If we ever do, we have to think about the nodes
that still have the old one.

`apply` checks everything again, although the leader has checked it before. Between the two, other entries may have changed the list. And if a
change makes no sense, all nodes get the same error and leave the list as it is. An error is a result like any other: it has to be equal everywhere.

The test for all this lets two lists go through the same 400 random changes, 20 times, with nonsense among them. After each change, both must be the same to the
last byte.

## A number for each change

After a real change, the service gets a new **version**, and it's the number of the log entry. We don't need a counter of our own. The log
already numbers everything, all nodes agree about it, and it only goes up. That's what [the gateway waits with](reading.md#waiting-for-news): "anything after
17?"

If nothing has changed, the version stays. A copy that registers twice isn't news, and nobody should be woken up for it.

What about a service whose last copy signs off? If we deleted its name, its version would fall back to 0. A gateway that waits for something newer than 17 would
never hear that the copies are gone. So the name stays, with its version and an empty list.

Then somebody who registers `test-1`, `test-2`, `test-3` and so on would fill the memory with names that nobody uses. So there may be 1,000 names. If
a new one needs room, the one that has been empty the longest goes:

```go
{{#include ../../../registry/list.go:room}}
```

`Forgotten` is one number for all names that were dropped. Whoever asks for a name that isn't there gets this number as its version. So
somebody who still waits for a dropped name hears about it. It's a little too careful: a name that never existed may get a version as well, and
the one who waits looks once for nothing. That's cheap.

## Throwing the log away

Now all nodes have equal lists, and each can do this alone, without asking anybody. Every 10,000 entries, a node writes down its list, and drops the entries that led to it:

```go
{{#include ../../../registry/node.go:compact}}
```

The file is called a **snapshot**: a picture of one moment. It says up to which entry it goes, and which term that entry had. The number and the term
are needed because the next entry has to be [matched](log.md) to the one before it, and that one is gone now.

`dump` turns the list into JSON:

```go
{{#include ../../../registry/list.go:dump}}
```

On the disk, two files change, `snapshot.json` and `log`. The power can fail between them.

```go
{{#include ../../../registry/disk.go:exchange}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> What does a node find after a power cut between the two steps? And what would it find if the new log was written first?

With our order, it finds the new snapshot and the old, long log. That's too much, and too much is harmless: the entries up to the snapshot's end
are dropped at the start, and the exchange is finished. (`join` in `disk.go` does that. It also looks whether the rest really belongs to the
snapshot, by the term.)

The other way round, it finds a log that begins at entry 8, and no snapshot. Entries 1 to 7 are nowhere. I tried it in a copy, and the
[power-cut test](disk.md) found it in its first story:

```text
seed 0, cut 24: data\a\log: damaged: it begins at entry 8, but the snapshot ends at 0
```

It's the rule for every move: **first make the new place safe, then clear the old one.**

How big is it? I filled a list to its limit, 10,000 copies of 100 services. The list was 807,232 bytes of JSON, and `snapshot.json` had 1,076,355. The file is a
third bigger because the list is packed as text once more, in Base64. For comparison: 2,002 single registrations made a log of 419,738 bytes, about 210 for each. So
between two snapshots, the log grows to about 2 MB.

While a node writes its snapshot, its main goroutine does nothing else. In one try on my laptop, with other programs running, that took 76 ms for the full list. A bigger system would do it on the side. For a list of
at most 10,000 copies, we chose the simple way.

## A follower that's far behind

Node c was off for a week. The leader wants to send it what it lacks, from entry 1,205 on. But the leader's log begins at 60,001.

It has something better than those entries: what they add up to. So it sends its snapshot. That's the first thing that `sendLog` looks at, before it picks the entries for a follower:

```go
{{#include ../../../registry/raft.go:send_snapshot}}
```

```mermaid
sequenceDiagram
    participant L as the leader (snapshot to 60,000)
    participant C as node c (has up to 1,204)
    L->>C: entries after 63,000. Do you have that one?
    C->>L: no, mine ends at 1,204
    Note over L: 1,205 is gone from my log
    L->>C: snapshot, up to 60,000
    Note over C: saves it, exchanges its list
    C->>L: I have everything up to 60,000
    L->>C: entries 60,001 to 63,000
    C->>L: got them
```

After that, it's an ordinary follower. On its side:

```go
{{#include ../../../registry/raft.go:take_snapshot}}
```

The condition in the middle deserves a closer look. A snapshot replaces the *whole* log. But messages can be late, or arrive twice. Suppose node c
got the snapshot up to 60,000, then the entries up to 63,000, and told the leader that it has them. Now the same snapshot arrives a second
time. If c took it, the last 3,000 entries would be gone. The leader has counted on them, and perhaps told somebody "done".

So c takes a snapshot only if it goes beyond what c knows to be confirmed, and if c's log doesn't have the snapshot's last entry. If it has that entry, then
everything before it is equal as well, and there's nothing to gain.

When it does take one, its whole list is exchanged. So a program that waits for news at this node hears of the last state, and not of each step
on the way there. For a list of addresses, that's right. For a bank statement it would be a disaster, and that's a good question to ask before you
build something like this: **does anybody need the steps?** The [ledger](../api/schema.md) and the [broker](../broker/log.md) keep them. The registry doesn't.

> [!WARNING]
> **Common mistake: a snapshot that's never loaded**
>
> Writing snapshots works on the first day. Whether they can be *read* is found out by the first node that restarts after entry 10,000,
> which may be months later, on a bad day. `TestSnapshots` makes that many changes at three real nodes, one of which is off. Then the third
> comes back, all three are stopped and started, and everybody must still have the same list. If something happens rarely, a test must make it happen.

> [!NOTE]
> **What could be different**
>
> - **By size, and not by number.** "Once the log is bigger than the snapshot" fits lists of every size. Ours has a fixed limit, so a fixed number will do.
> - **In pieces.** Our snapshot travels in one message, which may have 16 MB. The Raft paper sends it in parts. With gigabytes, you must.
> - **etcd**, the store behind Kubernetes, keeps old versions for a while, so that somebody who waits can ask for the steps since version 17. When they've been
>   thrown away, it says so, and the client has to read everything again.

> [!TIP]
> **Try it**
>
> 10,000 changes take a while by hand, so make it 20. Stop your three nodes, and work in a copy:
>
> ```powershell
> cd ..
> Copy-Item -Recurse registry registry-copy
> cd registry-copy
> Remove-Item -Recurse data
> ```
>
> In `node.go`, set `snapshotEvery = 20`. Run `go build -o registry.exe .`, and start the three nodes from this folder. Once they've found a leader, stop node c,
> wait 4 seconds, and add 50 copies:
>
> ```powershell
> $shop = "http://127.0.0.1:8501/v1/services/shop"
> 1..50 | ForEach-Object {
>     $body = @{ url = "http://127.0.0.1:$(9000 + $_)" } | ConvertTo-Json
>     Invoke-RestMethod -Method Put "$shop/copies/c$_" -ContentType application/json -Body $body
> }
> $snapshot = Get-Content data\a\snapshot.json -TotalCount 1 | ConvertFrom-Json
> $snapshot.index
> [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($snapshot.data))
> ```
>
> Mine said 40, and then the list with the first copies. `data\c` has no `snapshot.json`. Start node c again, and look a few seconds later:
>
> ```powershell
> (Get-Content data\c\snapshot.json -TotalCount 1 | ConvertFrom-Json).index
> (Invoke-RestMethod "http://127.0.0.1:8503/v1/services/shop").copies.Count
> ```
>
> 40 and 50: it got the snapshot, and the rest as entries. Stop the nodes before you go back to the folder `registry`.

## Exercises

1. In the copy, let a follower take every snapshot that goes beyond what it knows to be confirmed: in `takeSnapshot`, remove `&& !r.has(s.Index, s.Term)`. Run
   `go test -run "TestSnapshot$" .` What does the test say, and how could that lose a confirmed change?
2. Why don't the nodes agree in the log about *when* to take a snapshot?
3. We want a limit of 50 copies per service, instead of only one for all together. Where does the check belong, in the API, in `apply`, or in both? What
   happens during an update, when one node already has the new rule?

<details>
<summary><b>Solutions</b></summary>

1. "a snapshot removes nothing behind it that fits". A follower may have an entry on its disk, and have told the leader so, without knowing yet
   that it's confirmed. The leader counted it, and confirmed a change with it. Then a late snapshot from before that entry arrives, and the follower throws it
   away. Now the change is on fewer disks than we think, and if the leader dies, a node without it can be elected.
2. They don't have to. A snapshot changes nothing that anybody can see: a list, or an older list and the entries since, are the same thing in two forms.
   Agreeing would only make all of them stop for it at the same moment.
3. In `apply`, because only there is it certain which copies are on the list. In the API as well, if you like, for a quick answer. During the update,
   the node with the new rule refuses the 51st copy, and the others take it, so their lists differ for good. You'd need two steps: first
   update all nodes to a version that knows the new rule but doesn't use it yet. Then switch it on with an entry in the log, so that it begins for all of them at the
   same entry.

</details>

So the nodes agree about a list, whatever happens to them. But is what's on it still *true*? A program that has crashed doesn't sign off. The
next chapter asks what it means when [somebody says nothing](silence.md).
