# On Disk

> **Source:** `registry/disk.go`, `registry/node.go`, `registry/types.go`, `registry/disk_test.go`, `registry/node_test.go` · **You'll
> learn:** which messages are promises, what must be on the disk before each of them, how to tell a power cut from real damage, why eight
> zeros looked like a perfect record, and why a program must sync a file that it has only read.

[The last chapter](log.md) said "an entry is confirmed once a majority has it *on disk*", and went on as if that were nothing. But writing
isn't saving. You know that from the broker, in [What "Saved" Means](../broker/saved.md): the system keeps what a program writes in its own
memory for a while, and a power cut empties that. Only a **sync** makes sure.

For the broker, that was about its own data. Here it's worse. If one node forgets, it can break a promise that the *other two* rely on.

## A node that forgets

Our three nodes again, `a`, `b` and `c`. Here are two short stories. In both, `b` says something, and then the power goes.

**It forgets a vote.** `a` and `c` both want to lead in term 2. `b` votes for `a`, but doesn't save that. The power fails, and `b` starts
again. Now `c` asks, and `b` says yes. `a` has two votes, `c` has two votes, and term 2 has two leaders.

**It forgets an entry.** `a` leads, and sends `4/1` around. `b` says "I have it", but doesn't save it. `c` is slow today, and has nothing
yet. For `a`, that makes two of three: confirmed, and the client hears "done". The power fails at `b`, and `4/1` is gone there. Then `a`'s
machine dies. `b` and `c` choose a leader between them. Neither has ever heard of entry 4.

In both cases, `b` wasn't slow or broken. It *spoke too soon*.

## Which messages are promises?

| Message | What it says | Saved before it goes out |
|---|---|---|
| a vote | "in term 2, I've chosen `a`, and nobody else" | the term and the vote |
| "vote for me" | "I've chosen myself in term 2" | the term and the vote |
| "I have it" | "my log is equal to yours up to 4" | the entries up to 4 |
| a leader's entries or greeting | nothing that isn't safe already | nothing |

> [!IMPORTANT]
> **Pause and predict**
>
> The last line looks like an oversight. The leader sends `4/1` to the others, and hasn't saved it itself yet. The power fails at the
> leader. What's broken now?

Nothing. If the others got the entry, two disks have it. If they didn't, nobody was told that it's confirmed. The leader's own copy is just
one of the three, and it doesn't count until it's saved. And its term was saved long ago, before anybody voted for it.

So the leader's disk and the followers' disks can work at the same time, and a change takes one sync's time instead of two.

The core knows all this, but it can't save anything itself. It hands out a list of wishes:

```go
{{#include ../../../registry/types.go:work}}
```

And `node.go` fulfils them. This short loop is the most delicate piece of code outside the core:

```go
{{#include ../../../registry/node.go:settle}}
```

`Now` goes out at once. Then comes the saving. Then `saved` tells the core, and only there does the node's own vote or its own copy begin
to count. Then `After` goes out, and last, those who are waiting get their answer. If saving fails, the node stops. It doesn't know any
more what's on its disk, and a node that doesn't know what it promised must not go on.

### The mistake that the simulation can't see

Move the line with `w.After` up to the one with `w.Now`, and every promise leaves too early. Does our simulation notice?

No, not in a million stories. It has a disk and a loop of its own, and never runs `node.go`. It proves that the *core* is right if somebody
saves in the right order. It says nothing about whether we do. We noticed that late, and wrote a small test for exactly this loop. It takes
a real node whose disk is stuck: nothing that's synced comes back until `gate` opens.

```go
{{#include ../../../registry/node_test.go:saved_before_sent}}
```

With the line moved, it says `the answer to "ask" went out before the disk had it`.

When you test a part by itself, write down what you've replaced. That's the list of what you haven't tested.

## What's in the folder

A node has three files. `vote.json` holds the term, the vote and what kind of node this is ([the next chapter](lost-disk.md) needs that).
`snapshot.json` comes later, in [Snapshots](snapshots.md). And `log` holds the entries, in **records**. All entries that are saved together
make one record, with one sync:

```go
{{#include ../../../registry/disk.go:log_format}}
```

You've seen that shape in [Appending](../broker/appending.md): first the length, then a checksum, then the content. This is the beginning
of `data\c\log` after I started three nodes for the first time:

```text
00 00 00 0A 7F 79 D7 B1 7B 22 66 72 6F 6D 22 3A  ....y×±{"from":
31 7D                                            1}
```

`0A` is 10, the length of `{"from":1}`. This first record says where the file begins.

`from` has one more use. Remember `a`, which had to throw away its `4/1` for `b`'s `4/2`. We don't cut anything out of the file for that.
We just write another record at the end, with `from` 4. It means: *forget everything from 4 on, and take this.* So the file only ever grows
at its end, and that makes the next question much easier.

## After a power cut

The node starts, reads its log, and finds a record whose checksum is wrong. What should it do?

> [!IMPORTANT]
> **Pause and predict**
>
> Two files. In the first one, the *last* record is damaged. In the second one, it's a record in the middle, with good ones behind it. May
> the node cut off the damaged part and go on, in both cases?

Each record is written only after the one before it was synced. So a power cut can only hurt the **last** one. It was being written at that
moment, so its sync hadn't returned, so nobody has been told "I have it". We can drop it, and break no promise.

If there's a good record behind it, it can't have been a power cut. The damaged one *was* synced. The disk has lost something that we
promised. If the node now went on without it, it would be our forgetful `b` from the beginning. So it refuses to start:

```go
{{#include ../../../registry/disk.go:read_log}}
```

The comment is honest about the gap. If the disk itself spoils the very last record a week later, that looks exactly like a power cut, and
we do forget. A checksum tells you *that* something is wrong, and not why.

### Eight zeros

Look at `cutRecord` above once more, at `size == 0`. That check wasn't always there.

After a power cut, a file can have its new length already, but not its new content. Then there are often zeros in the gap. And what do
eight zero bytes say, if you read them as the head of a record? Length: 0. Checksum: 0. So we compute the checksum of nothing. The CRC-32
of nothing is **0**.

It's a perfect record. It's empty, and correct. When the last record was damaged and had some zeros in it, `goodRecordIn` found "a good
one" among them. And the node refused to start after an ordinary power cut, as if its disk were broken. Take the check out, and the
power-cut test says so in its first story:

```text
seed 0, cut 14: data\a\log: damaged: the record at byte 18, and there's a good one behind it
```

An empty record is never written, so now it's never accepted either. If you design a format, ask what a page full of zeros means in it. The
best answer is "nothing".

## Why sync what you've only read?

The last line of `readLog` syncs the file, even if nothing was cut. That looks like superstition. The file has just been read, and it's
fine.

But let's follow `b` once more:

1. `b` writes `4/1` into its log. Before the sync, the *program* is killed. The machine goes on running.
2. `b` starts again and reads its log. `4/1` is there. Of course it is: the system still has it in its memory, and gives it to whoever
   reads the file.
3. `a` asks, and `b` says "I have it, up to 4". It has nothing new to save, so it doesn't sync anything.
4. The power fails. `4/1` was never on the disk.

Reading a file shows you what the *system* knows, and not what the *disk* has. So a node syncs once at the start, before it relies on
anything that it has read. For the same reason, `openDisk` begins by syncing the folder: a file's new name can also be in memory only.

I took that sync out, and `TestPowerCuts` failed in its first story, with the entries 8, 9 and 10 gone.

## Exchanging a whole file

`vote.json` is so small that we write it anew each time. But we never write *over* it. If the power failed in the middle of that, we'd have
neither the old vote nor the new one.

```go
{{#include ../../../registry/disk.go:replace_file}}
```

Write a new file under another name. Sync it. Then rename it, which happens completely or not at all. Then sync the folder, because the
name is kept there. If you leave out the first sync, the new *name* can survive without the *content*: a `vote.json` full of garbage.

## Nearly five thousand power cuts

`crashfs_test.go` is the simulated disk from the broker. It can lose power, and then every page that wasn't synced is new, old or garbage,
by chance. `TestPowerCuts` lets a node do random things, and cuts the power at its first change to the disk. Then it begins again and cuts
at the second, and so on. After every cut, it opens the folder, and what it finds must be either the state before the step or a state that
the step passes through. That makes 4,953 cuts, in about two seconds.

Every second cut is only a kill: the program is gone, but the system's memory isn't. That matters. I made them all real power cuts and took
out the sync at the start, and the test passed.

And `TestEveryFlippedBit` takes a finished folder and flips every single bit of every file, one at a time. In the last record, that must
look like a power cut. Everywhere else, the node must refuse. There's no bit whose change goes unnoticed.

## The price

All of this is waiting. On this laptop (Intel Core Ultra 9 185H, Windows 11, all three nodes on its one disk), a single client that makes
one change after the other gets 817 to 1,029 changes per second, and waits about 1 ms for each, in the middle. One sync alone takes about
half a millisecond here, and a change needs two disks. But 100 clients at the same time get 14,071 to 24,220 per second. The leader puts everything that's waiting into one record, up to 500 changes, with one sync
for all of them. A list of who is where doesn't change a thousand times per second, so we stopped there.

> [!WARNING]
> **Common mistake: repairing too much**
>
> A program that finds damage and starts anyway looks friendlier than one that refuses. For a cache, that's right. A node that votes is
> different: a dead one costs us nothing, since the other two go on. A forgetful one can lose what was confirmed. In a system
> that survives missing members, it's better to be missing than to be wrong.

> [!NOTE]
> **What could be different**
>
> - **Bytes instead of JSON** in the records would be smaller and faster. We can read ours with our eyes, and that helped more than once.
> - **A database for the log.** SQLite or a key-value store has solved power cuts already. That's a good choice at work. Here, the 450
>   lines are what the chapter is about.
> - **No sync at all.** Some systems rely on it that three machines never lose power at the same time. In one data centre, with one power
>   line, they do.

> [!TIP]
> **Try it**
>
> With three nodes running as in [Setting up](who.md#setting-up), stop node `c` with Ctrl+C. Now pretend that the power failed while it
> wrote, and look at the log first:
>
> ```powershell
> Format-Hex data\c\log
> Add-Content -NoNewline -Encoding ascii data\c\log "half a record"
> ```
>
> Start `c` again. It says `the last record was damaged, as after a power cut, and is gone`, with `bytes=13`, and works. Now stop it again,
> and damage a byte near the *beginning*:
>
> ```powershell
> $log = (Resolve-Path data\c\log).Path
> $bytes = [IO.File]::ReadAllBytes($log)
> $bytes[40] = $bytes[40] -bxor 1
> [IO.File]::WriteAllBytes($log, $bytes)
> ```
>
> This time, `c` refuses to start. Run the last two lines again: they flip the same bit back, and `c` is fine.

## Exercises

Work in a copy of the folder `registry`, as in [the last chapter](log.md#exercises).

1. In `settle`, move the line `n.peers.send(w.After)` up, right behind `n.peers.send(w.Now)`. Run `go test -run
   "SavedBeforeSent|TestSimulation$" .` Which test fails, and why only that one?
2. In `replaceFile`, replace `err = f.Sync()` with `err = nil`. What will be in `vote.json` after a power cut? Run `go test -run PowerCuts
   .`
3. We planted one more mistake in the core: a candidate counts its vote for itself at once, before it's saved. In 15,000 stories with three
   and five nodes, nobody noticed. Is that luck?

<details>
<summary>Solution</summary>

1. `TestSavedBeforeSent`: `the answer to "ask" went out before the disk had it`, and then `no answer to "ask", even with the disk working`.
   The answer had already gone, too early. The simulation passes, because it doesn't use `node.go`.
2. Perhaps the new content, perhaps garbage, under a name that's already the new one. `TestPowerCuts` says `data\a\vote.json: damaged:
   wrong checksum`, in its very first story. The checksum notices it, but the vote is gone, and the node can't start.
3. No. With several nodes, the candidate also needs somebody else's vote. Its questions are in `After`, so they go out only once its own
   vote is saved, and no answer can come before that. Another rule covers for this one. Only a node that's *alone* in its cluster would win
   with an unsaved vote. `TestNodeAloneWaitsForItsDisk` is there for that.

</details>

A node with a damaged log refuses to start. That's right, but what then? Somebody has to put in a new disk, and the node comes back with
nothing at all. That turns out to be more dangerous than it looks: [A Node Without Its Disk](lost-disk.md).
