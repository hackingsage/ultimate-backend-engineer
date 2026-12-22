# Waking Up

> **Source:** `broker/segment.go`, `broker/partition.go`, `broker/crashfs_test.go`, `broker/partition_test.go` · **You'll learn:** what a
> crash may leave in a file, why the broker cuts at the first bad record even when good ones follow, when damage is an error, and how to test
> thousands of power cuts in a few seconds.

The power comes back. Windows starts, and so does the broker. In its folder are files that were being written when everything stopped. What's in
them?

The last chapter made sure of one thing: whatever was synced is there. This chapter is about everything else.

## What a crash may do

We have to write down what we believe a crash can do to a file. Everything after this depends on it, so it's worth being careful. Our **crash
model**:

1. Whatever was synced is intact.
2. Of what wasn't synced, any part may be written, missing, or garbage.
3. In any order.

The third point surprises people. We write a record of 1,000 bytes with one `Write`. Surely it reaches the disk from start to end? No. A disk writes
in **pages**, pieces of a few hundred or a few thousand bytes, and it may write them in any order it likes. After a power cut, the end of a record
can be there while its start isn't. Or the file can have grown, with zeros or old bytes where the new ones should be.

So after a crash, the last segment may end in a mess. Here's the broker opening a segment, record by record:

```go
{{#include ../../../broker/segment.go:open_segment}}
```

`readRecord` checks each record: is there room for a header, is the length sensible, does the record fit in the file, does the checksum match, is
the offset the one we expect? The first time any answer is no, in the last segment, the broker cuts the file there with `Truncate`, syncs the cut, and
goes on with what's left.

> [!IMPORTANT]
> **Pause and predict**
>
> The broker finds a bad record at byte 4,000 of the last segment. After it, at byte 4,100, there's a record that's whole, with a correct checksum
> and the right offset. The broker cuts at 4,000 and throws the good record away. Isn't that losing an event?

No. Think about why the record at 4,000 is bad. Everything that was synced is intact, so it wasn't synced. A sync covers everything written *before*
it, and the record at 4,100 was written after the one at 4,000. So it wasn't synced either. Records become "saved" only after a sync, so neither was
ever confirmed. Nobody was told that they exist. No reader has seen them, either: readers only see synced records.

Throwing them away is exactly right. The producer didn't get its answer, and will send them again.

Keeping the good one would even be wrong. It would leave a hole at the bad record's offset, and the broker would have to keep track of offsets that
don't exist. Cutting at the first bad record keeps the log what it must be: a list without gaps.

There's a second case, and our first version got it wrong. The *process* dies, but the computer doesn't. Then nothing is torn: the system still
has the last records in its memory, and writes them out later. After a restart, the broker reads them back, whole, with correct checksums. They
were never synced, so nobody was told they're saved. But if the broker served them now, a reader could act on them, and a power cut a moment
later could still take them away. New events would then get the same offsets.

So after checking the last segment, the broker syncs it, always, before anybody can read. What the reader sees after a restart is on the disk.
`TestProcessCrashThenPowerCut` plays exactly that story 200 times. The independent review found this; the thousands of power cuts above
couldn't, because in them the process and the power always died together.

When the broker cuts something, it says so in its log. This is in `newBroker`, which opens every partition at the start:

```go
{{#include ../../../broker/server.go:cut_log}}
```

## Damage in an earlier segment

Now say the broken record is in the *first* of three segments, in the middle of the log. That segment is old. The broker finished it long ago, and
started another.

Here's the rule that decides what that means. It's in `writeAll`, from the last chapter:

> The old segment must be synced before the new one exists. Otherwise, after a power cut, the damage at its end would look like damage in the
> middle.

A new segment is only started once everything in the old one is synced. So an earlier segment holds only synced records. A power cut can't harm
those. If one of them is broken anyway, something else happened: a failing disk, a bug, somebody editing the file. The broker can't repair that. It
refuses to open the partition, and says where:

```go
{{#include ../../../broker/partition.go:open_partition}}
```

Look also at the check after `openSegment`: each segment must start exactly where the one before it ended. A segment whose name says 90 after one
that ended at 85 means events are missing, and that's refused too.

> [!WARNING]
> **Common mistake: skipping what you can't read**
>
> It's tempting to make a program tolerant: skip a bad record, log a warning, carry on. For a log of events, that's the worst choice. The events
> after it get read, the broken one silently doesn't, and a reader that adds up money is now wrong, without anybody knowing why. Our broker
> refuses to start the partition, and a person has to look. That's loud, and annoying, and correct. The ledger can send its events again, as
> you'll see in [The Outbox](outbox.md).

## A disk that can lose power on command

How do you test all this? You could pull the plug of your laptop a thousand times. You'd get tired, and you'd never hit the exact moment between
two particular lines.

Instead, the test replaces the file system. Remember the `fsys` interface from the last chapter: the broker only ever talks to files through it. The
test gives it `crashFS`, a file system that lives in memory and can lose power on command:

```go
{{#include ../../../broker/crashfs_test.go:crashfs}}
```

For each file, `crashFS` keeps two copies: `data`, what the program wrote, and `synced`, what was there at the last `Sync`. Names are kept twice in
the same way: `names`, as programs see them, and `durable`, as of the last `SyncDir`.

`cutAfter(n)` makes the power go off at the nth change. From then on, every call fails. Then `crash` plays the reboot. It follows the crash model
exactly. A name that wasn't synced may survive or not. In each file, every page that wasn't synced becomes the new version, the old one, or garbage,
each with the same chance. And the file's length ends up anywhere between the old and the new. Files that were open before the crash stop working,
like after a real reboot: `era` sees to that.

The model behaves like Linux, the stricter of the two systems: it can lose names. So the test also checks what the broker does on a server, not just
on your laptop.

## Thousands of power cuts

```go
{{#include ../../../broker/partition_test.go:test_power_cuts}}
```

Each of the thousand seeds is one story. In it, three producers append batches of random sizes, while a fourth goroutine forgets old segments. The
segments are only 400 bytes long, so new ones start all the time. After a random number of changes, the power goes off. The broker starts again,
the test checks everything, and it all happens again, five rounds per story. Sometimes the power even goes off while the broker is repairing the
last crash.

After every reboot, `checkAfterCrash` looks at what's there:

```go
{{#include ../../../broker/partition_test.go:check_after_crash}}
```

No gaps. Nothing that nobody sent, so no garbage was taken for a record. Nothing twice. And every confirmed record still there. The broker may
lose records that were never confirmed; that's allowed. One confirmed record missing, and the test fails.

On my laptop, a run makes 4,000 power cuts, and takes 9.1 to 9.5 seconds:

```powershell
go test -count=1 -run "PowerCuts" -v .
```

It prints `4000 power cuts`. The same test without syncing is version C from the last chapter, which loses thousands.

Is it a good test? A test that never fails proves nothing. So I broke the broker on purpose, one rule at a time, and ran the test:

| What I broke | What the test said |
|---|---|
| refuse damage at the end too, instead of cutting it | `damaged: …` in the first stories |
| start a new segment *before* the old one is synced | `… should start at offset …`, in each of four runs |
| no `SyncDir` after creating a segment | `4 confirmed records were lost` |
| no `SyncDir` between two removals in `forget` | `… should start at offset …` |

Each one is caught. You'll do two of them in the exercises.

> [!NOTE]
> **What could be different**
>
> - **A checkpoint.** Kafka remembers, now and then, up to where its files were checked, and at a start checks only what came after. That's
>   faster with lots of data. Ours checks everything, every time, which is simpler and catches damage in old segments too.
> - **Real power cuts.** Some teams test with machines whose power is switched by a computer, or with a virtual machine that's killed. That finds
>   problems below the program too: in the file system, the drivers, or the disk. Our `crashFS` can only test the program against the model.
> - **A model that's stricter still.** Ours lets the folders themselves survive, which the `shortcut:` on `MkdirAll` says. The broker creates each
>   folder once and never removes one, so it doesn't matter yet.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -count=1 -run "CrashFS|Damage|PowerCuts" -v .
> ```
>
> `TestDamageInAnEarlierSegmentIsRefused` prints the error that the broker gives: which file, and at which byte. `TestDamageAtTheEndIsCut` breaks
> the second record of the last segment, and checks that it and everything after it were cut, and that the next event gets the free offset.

## Exercises

1. In `openSegment`, change `errors.Is(err, errBadRecord) && last` to `errors.Is(err, errBadRecord) && false`, so that the broker refuses
   damage at the end too. Which tests fail? What would that do to a real broker after its first power cut?
2. In `writeAll`, create the new segment first, and flush the old one afterwards. Run `go test -run PowerCuts .` a few times. What does it say,
   and why exactly that?
3. `checkAfterCrash` fails if a record appears twice. With the crash model, how could a record possibly appear twice? Why check something that
   the broker never does?

<details>
<summary><b>Solution hints</b></summary>

1. `TestDamageAtTheEndIsCut` and `TestPowerCuts`, with `damaged: p\…log at byte …`. A real broker would refuse to start after any power cut that
   interrupted a write, and stay down until somebody deleted the end of the file by hand.
2. Replace the `flush` and the `newSegment` call with: `ns, err := p.newSegment(next)`, then the `flush` of `s`, then `s = ns`. The test fails with
   `damaged: p\….log should start at offset …`. The new segment existed, with its name synced, before the old one's last records were. A power
   cut ruined that unsynced end. At the next start, the old segment wasn't the last one any more, so its broken end counted as damage in the middle,
   and its records ended before the offset in the new segment's name.
3. It can't, with the broker as it is. That's what makes it a good check: it's cheap, and it would catch a future bug, for example a repair that
   copied records instead of cutting them. A test should check what must be true, not only what you expect to go wrong.

</details>
