# Appending

> **Source:** `broker/segment.go`, `broker/partition.go`, `broker/segment_test.go` · **You'll learn:** how an event is laid out in a file,
> checksums, offsets, finding an event again without reading everything, and forgetting old events a whole file at a time.

A log only grows at the end. That makes storing it simple: we open a file, and write each new event after the last one. No event ever moves. No
event is ever changed. This chapter is about the details that make "write it after the last one" work.

## Segments

One file per partition would grow forever. And events don't stay forever: after 7 days, by default, they may go. Deleting the start of a file isn't
something that files can do.

So a partition is a folder of **segment files**. The broker writes to the newest one, and once it's 64 MiB, it starts another. Forgetting old events
then means deleting whole old files, which is cheap.

```text
data/topics/ledger.entries/3/
    00000000000000000000.log    offsets 0 to 81733
    00000000000000081734.log    offsets 81734 to 163120
    00000000000000163121.log    the newest; new events go here
```

(The numbers in that picture are made up.) Each file is named after the offset of its first event, its **base offset**. With 20 digits, the names
sort in the same order as the offsets, so the broker can tell the order of its segments from their names alone.

## A record

An event in a file is a **record**. Here's how it's laid out, and the two functions that write and read one:

```go
{{#include ../../../broker/segment.go:record_format}}
```

Let's look at real bytes. After the *Try it* of the last chapter, stop the broker with Ctrl+C, and look at partition 3. (While the broker runs,
Windows won't let another program open the file.)

```powershell
Format-Hex data\topics\ledger.entries\3\00000000000000000000.log
```

On my laptop, the first record looked like this. Your time and checksum will be different:

```text
00000000   00 00 00 24 41 40 C1 B1 00 00 00 00 00 00 00 00  ...$A@Á±........
00000010   18 F3 76 AD D9 37 96 00 00 00 00 03 61 64 61 7B  .óv­Ù7.....ada{
00000020   22 61 6D 6F 75 6E 74 22 3A 32 35 7D 00 00 00 25  "amount":25}...%
```

- `00 00 00 24` is the **length**: 36 bytes follow after the checksum. That's 20 bytes of offset, time and key size, plus 3 of key and 13 of value.
- `41 40 C1 B1` is the **checksum**.
- `00 00 00 00 00 00 00 00` is the **offset**, 0.
- `18 F3 76 AD D9 37 96 00` is the **time**, in nanoseconds since 1970.
- `00 00 00 03` is the **key size**, then come the key `ada` and the value `{"amount":25}`.
- And at byte `0x2C`, `00 00 00 25` is already the length of the next record.

All numbers are **big-endian**: the most important byte comes first, the way you write numbers on paper. The bytes are shown in hexadecimal, so `24` is 2 × 16 + 4 = 36.

The value is stored without the space that you typed. The `cli` packs the value into a JSON request, and Go's JSON encoder writes it compactly.
The broker itself stores whatever bytes the request had.

### The length comes first

A file is just bytes. Nothing in it says where one record ends and the next begins. So each record starts with its length. To get to the next record,
you read four bytes and jump that far. A reader never has to guess.

### The checksum

A **checksum** is a small number computed from data. Change any byte of the data, and the number comes out different, almost always. We store it next
to the data. When we read the record back, we compute it again. If the two don't match, the record isn't what we wrote.

When would it not be? A program that crashed in the middle of writing, a power cut, a disk that's failing. Two chapters from now, the checksum is how
the broker tells a whole record from a broken one.

Ours is **CRC-32C**, a 32-bit checksum. The C stands for Castagnoli, who found the polynomial it uses. Modern processors have an instruction for it,
so it costs almost nothing. It's good at catching accidents, such as changed or missing bytes. It isn't protection against somebody who changes your
file on purpose: they can simply compute a new checksum.

`TestRecordDamageIsNoticed` changes every byte of a record, one at a time, and cuts it after every byte, and checks that each is noticed:

```powershell
go test -run Record -v .
```

> [!IMPORTANT]
> **Pause and predict**
>
> The offset of a record is in the file, but the broker knows it anyway: the first record of `00000000000000000000.log` is 0, the next is 1, and so
> on. `readRecord` is told which offset to expect, and refuses a record with a different one. Why store it and check it, if we could count?

Because a record can be perfect and still be in the wrong place. A disk that loses some writes may leave behind older bytes in that spot, and those
older bytes may be a whole, correct record, with a correct checksum, of something else. Its offset gives it away. And it costs us 8 bytes, which is
cheap for one more question that a broken file has to answer correctly.

## Offsets, and the next one

A partition never needs to store "how many records do I have". It's the base offset of the newest segment, plus the records in it. The `segment`
keeps that as `next`, the offset that the next record will get:

```go
{{#include ../../../broker/segment.go:segment}}
```

`size` and `next` count only what's **synced**, which means safely on the disk. We'll see in the next chapter what that means and why readers must
not look further.

## Finding a record

A reader asks for offset 50,000. The broker knows which segment that's in, from the names. But where in the file does record 50,000 start? Records
have different sizes, so it can't compute it.

It could read from the start of the file, and jump from length to length. In a 64 MiB file, that's a lot of reading for one question.

So each segment has an **index**: a list of positions, "record 49,980 starts at byte 3,120,512". It's **sparse**, which means that it doesn't list
every record, only one every 4 KiB or so (`indexEvery`). That keeps it small. Look again at `add` above: a record goes into the index when the last
entry is at least `indexEvery` bytes behind.

To read, the broker looks up the last index entry at or before the offset it wants, and reads forwards from there:

```go
{{#include ../../../broker/segment.go:segment_read}}
```

`sort.Search` finds the first entry that's *beyond* the offset, in a few steps, however long the list is. One step back is the entry we want. From
there, the loop reads records and skips those before the offset. That's at most about 4 KiB that we read in vain.

There's also a rule of politeness in it: a reader asks for up to `maxBytes`, but always gets at least one record, if there is one. Otherwise a
record larger than `maxBytes` could never be read by anybody.

### The index lives in memory

Real brokers keep the index in a file of its own, next to the segment. Ours doesn't. The comment on `openSegment`, which you'll read
in [Waking Up](waking.md), says so with a `shortcut:`: "the index lives in memory and is rebuilt at every start, by reading every segment".

At every start, the broker reads every segment from the start, checks every record, and builds the index again. That's slower to start, but it
means the index can never disagree with the segment, and every record is checked once at every start. In [Waking Up](waking.md), you'll see why we
want that check. The `shortcut:` says when to change it: when starting takes too long.

## Forgetting

Old events go a whole segment at a time:

```go
{{#include ../../../broker/partition.go:forget}}
```

A segment goes when its *newest* record is older than the limit, so no event is deleted before its time. Or it goes when the partition is larger than
its limit, oldest first. A reader that then asks for an offset that's gone gets an error that says which offset is now the oldest. You'll meet that
error from the reader's side in [Reading](reading.md).

> [!IMPORTANT]
> **Pause and predict**
>
> `forget` never deletes the last segment, even when all its records are older than the limit. What would go wrong if it did?

The last segment is where `next` lives. Delete it, and the partition has no segments at all. At the next start, `openPartition` finds an empty
folder, and starts a new log at offset 0. Offsets that readers already saw would be given to new events. A reader that remembered "next: 812" would
skip 812 new events, or read events that it thinks it already has.

The comment about `Remove` and `SyncDir` will make more sense after the next chapter.

> [!WARNING]
> **Common mistake: names that don't sort**
>
> Call the files `0.log`, `81734.log` and `163121.log`, and sort them by name, as most programs do: `0.log`, `163121.log`, `81734.log`. The
> middle segment is now the newest. The broker parses the numbers anyway, but a person looking at the folder, or a script, gets it wrong. Padding
> to 20 digits costs nothing, and covers every offset an `int64` can hold.

> [!NOTE]
> **What could be different**
>
> - **An index file**, as Kafka keeps one: start in moments, even with terabytes on disk. Then the index must be written carefully too, and the
>   broker must be able to tell when it's out of date. Ours can't be.
> - **A different checksum.** CRC-32 without the C, xxHash, or a cryptographic hash such as SHA-256 if you need to notice changes made on purpose.
>   For accidents, CRC-32C is the usual choice.
> - **Keys that replace older ones.** Kafka can keep only the newest event of each key, and forget the rest ("compaction"). Then a log can stand for
>   the current state of something. We left it out.

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run "Record|AppendAndRead|Forget" -v .
> ```
>
> `TestAppendAndRead` uses segments of only 300 bytes, so that 52 records make several files. It reads from every offset, closes the partition,
> opens it again, and reads everything once more, from an index that was built again from the files.

## Exercises

1. After the *Try it* of the last chapter, partition 3 holds two events, and its file is 89 bytes long. Explain the 89.
2. Change `indexEvery` to `1 << 40`, so that each segment's index has only one entry. Run `go test -run "AppendAndRead|Forget|PowerCuts" .`
   Does anything fail? What did you change, then?
3. In `readRecord`, delete the check `|| int64(binary.BigEndian.Uint64(body)) != offset`. Which test notices?

<details>
<summary><b>Solution hints</b></summary>

1. Each record is 28 bytes of header, plus key and value. The first: 28 + 3 (`ada`) + 13 (`{"amount":25}`) = 44. The second: 28 + 3 + 14
   (`{"amount":-10}`) = 45. Together, 89. You can see the length of each with `(Get-Item data\topics\ledger.entries\3\00000000000000000000.log).Length`.
2. Nothing fails. Every read now starts at the beginning of its segment and skips forwards, which is correct, just slower. The index is only a short
   cut. That's why it's safe to build it again at every start.
3. `TestRecordRoundTrip`: "a record with an offset we didn't expect was taken". The power-cut test of [Waking Up](waking.md) still passes. So this one line is
   guarded by the small test alone.

</details>
