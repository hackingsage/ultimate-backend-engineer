# Too Many Files

> **Source:** `analytics/ingest/merge.go`, `analytics/ingest/store.go`, `analytics/ingest/merge_test.go`,
> `analytics/ingest/store_test.go` · **You'll learn:** why many small files are slow, how to merge them without rewriting everything
> all the time, how to exchange files that somebody is reading, and why a deleted file isn't always gone.

`ingest` writes a new file about once a second, so that a transfer shows up in the answers quickly. And [late events](late.md) get small
files of their own too. That's good for being up to date, and bad for everything else. A day has 86,400 seconds.

## What small files cost

> [!TIP]
> **Try it**
>
> The same 40,000 events, once in 400 files and once in a single one. In the `analytics` folder:
>
> ```powershell
> @'
> import random, time
> from pathlib import Path
> from analytics import questions
> from analytics.files import ask
> from tests.writer import Row, micros, write_folder
> start = micros("2026-12-24T00:00Z")
> ids = [random.randbytes(16) for _ in range(1000)]
> rows = [Row(start + n * 2_000_000, n + 1, 0, -random.randrange(1, 200_000), random.choice(ids), random.choice(ids), "transfer", "INR")
>         for n in range(40_000)]
> for per_file in 100, 40_000:
>     folder = Path(f"many-{per_file}")
>     names = write_folder(folder, rows, per_file=per_file)
>     size = sum(file.stat().st_size for file in folder.glob("*.col"))
>     for attempt in "first", "second":
>         began = time.perf_counter()
>         answer = ask(folder, lambda s: questions.flow(s, "INR", [start, start + 86_400_000_000]), seconds=60)
>         took = (time.perf_counter() - began) * 1000
>         print(f"{len(names)} files, {size:,} bytes, {attempt} time {took:.0f} ms, {answer[0]['transfers']} transfers")
> '@ | .\.venv\Scripts\python -
> Remove-Item -Recurse many-*
> ```

On my laptop:

```text
400 files, 1,964,948 bytes, first time 4204 ms, 40000 transfers
400 files, 1,964,948 bytes, second time 142 ms, 40000 transfers
1 files, 576,940 bytes, first time 25 ms, 40000 transfers
1 files, 576,940 bytes, second time 2 ms, 40000 transfers
```

The same answer, from more than three times the bytes, and many times slower. There are three reasons:

- **Every file has a footer and a list of accounts.** With one event in a file, that event costs 863 bytes. With 100, it's 54 bytes each, and
  with 100,000 only 19 (made-up events of 10,000 accounts).
- **Every file has to be opened.** Look at the first time: about 10 milliseconds for each file that nobody has opened before. That's a lot. I
  suspect the virus scanner of Windows, which looks at new files, but I haven't proved it. In one of my tries, with other programs running, it even took
  more than the 10 seconds that a question may normally take. That's why the script allows 60.
- **NumPy is good at long arrays.** For 100 numbers, looking up what "plus" means costs more than the adding.

And there's a fourth cost, on the other side. The manifest names every file, with about 130 bytes for each. With 86,400 files it would have
11 MB, and `ingest` writes a new one *every second*.

## How often may we rewrite?

So we need larger files. But [a file never changes](twice.md) once it's named, or a question could see half of a change. We can only write a new one
that holds the rows of several old ones. That's called **merging**, or compaction.

The obvious way is one file per day. Each second, read it, add the new events, write it again. In the evening, we'd rewrite the
whole day once a second, for a handful of new events. An event from the morning would be written tens of thousands of times.

> [!IMPORTANT]
> **Pause and predict**
>
> Now another rule. Once there are eight files of the same size, make one of them. How often is an event rewritten if a day has 86,400
> small files? And how many files are left in the evening?

It works like the counter in an old car. When the last wheel has gone round once, the next one moves by one. Eight files of level 0 become one of level 1.
Eight of level 1 become one of level 2, and so on. Each merge lifts an event by one level, and level 5 already stands for 8 × 8 × 8 × 8 × 8 = 32,768 small files. So
an event is rewritten **five times** at most, and in the evening **13 files** are left. (Write 86,400 in the number system with base eight, 250600, and add the digits.)

```mermaid
flowchart LR
    subgraph L0["level 0"]
        a["8 files<br/>of a second"]
    end
    subgraph L1["level 1"]
        b["1 file, 8 seconds"]
        c["7 more"]
    end
    subgraph L2["level 2"]
        d["1 file, about a minute"]
    end
    a --> b
    b --> d
    c --> d
```

This is how the eight are chosen:

```go
{{#include ../../../analytics/ingest/merge.go:pick}}
```

Only files of the same day, because every file belongs to one. And only small ones: a file with more than 500,000 rows stays as it is.
Eight others then make 4 million at most. Without such a limit, the merges at the top would get larger and larger, and we'll see in a moment what a large one
costs. On a busy day, some more files are left for that reason.

And what's left of a day stays as it is, also when the day is over, because there will never be eight again. After a year, that's thousands of files, and
every manifest names them all. At 130 bytes each, that's about 600 kB, once a second. We accept that, and a comment that begins with `shortcut:` says
so. The remedy would be to merge finished days completely.

## While others read and write

A merge of large files takes seconds. Meanwhile, events come in, and questions are being answered. Nobody should have to wait. Here's the merge:

```go
{{#include ../../../analytics/ingest/merge.go:merge}}
```

There are two locks. `merging` is held all the time, so that there's only one merge at once. `mu` protects the current manifest. It's what `add` needs as
well, and the merge only takes it for two short moments: to choose the files, and to write the new manifest in `commit`. In between, `add` can go on as if nothing were
happening. That's only possible because column files never change. Whoever has chosen eight files can read them in peace.

By the time the merge is finished, the manifest may be ten versions further. So `commit` doesn't write the list that we started with. It takes the *current*
one, removes the eight, and adds the new one.

And for the readers, everything happens in one step. Before it, the manifest names the eight. After it, the one. There's no manifest in which both are named, or
neither. Imagine that we did it in two: first add the new file, then remove the old ones. A question that comes in between would count every event twice.

If `ingest` crashes in the middle of a merge, then there's a file that no manifest names. It doesn't exist for anybody. The next start cleans it up. No event is lost, because the eight are
still there, and still named.

## Not gone yet

The eight old files aren't needed any more. May we delete them?

> [!IMPORTANT]
> **Pause and predict**
>
> A question started a second ago. It read the manifest, and is now at the third of the eight files. The merge is finished, and `ingest` deletes all eight. What
> happens to the question on Linux? And what happens to `ingest` on Windows?

On Linux, deleting takes away the *name*. The question can go on reading the third file, which it has open. But the fourth has no name any more, so it can't be
opened. On Windows, it's the third one that's in the way: Windows refuses to delete a file that somebody has open, unless that program allowed it when it opened the file.
Python doesn't. I tried it:

```text
remove …\3.col: The process cannot access the file because it is being used by another process.
```

So both need patience:

```go
{{#include ../../../analytics/ingest/store.go:tidy}}
```

**A file goes when no manifest has named it for a minute.** A question may take 10 seconds, so whoever is reading an old state is finished by then. The other 50 seconds are there
because we'd rather keep a file too long.

**If it can't be removed, we try again next time.** `tidy` runs about once a second. In my experiment, a program held `3.col` open, and I told `tidy` that a minute had passed. The other seven went, `3.col`
stayed, and it went too as soon as the program was done. A file that's in the way costs some space. An `ingest` that stops because of it would cost much more.
(Renaming can be refused for the same reason. There, `ingest` can't put it off, so it tries again for a second.)

The other half of this is in Python, where [a question starts again](numpy.md#the-file-that-vanished) if a file is missing after all.

## A number is used only once

The files are numbered: `1.col`, `2.col`. When `ingest` starts, it looks for the highest number and goes on from there. But the highest of which files? There was
a crash, `8.col` is the last one that the manifest names, and there's a `9.col` that nobody names. It's a leftover, and will be deleted. So the next file could be called `9.col`. Couldn't it?

I tried that in a copy. The start puts the old `9.col` on the list of what `tidy` will remove. Then comes a merge, and writes its result into a new `9.col`. The manifest names
it, and the eight files that it was made of go onto the list too. A minute later, `tidy` does what it's supposed to do, and removes all nine:

```text
1 of 1 files are damaged or missing
```

All events are gone, and every single step did its job. The *name* on the list meant the old file, and now it belonged to another one.

So `load` counts *every* file that it finds, named or not, finished or not. No number is ever used twice in a folder that way, and a name on a list can only
mean one thing. If you must remember something for later, remember it by a name that nobody will reuse.

> [!WARNING]
> **Common mistake: "it's only a leftover"**
>
> Files that nobody needs look harmless. But most bad surprises in this chapter come from them: they're still open, still on a list, still in the way of a new name. Whoever
> writes files needs a plan for getting rid of them, and for a crash at each step of that plan.

## Five thousand power cuts

There are now many moments at which the power can go: before the new file is synced, between its name and the manifest, between two deletions. We can't think of all of them, so a
test tries them. It works on [the simulated disk of the broker's tests](../broker/waking.md#a-disk-that-can-lose-power-on-command), which forgets or damages what wasn't synced:

```go
{{#include ../../../analytics/ingest/store_test.go:test_power_cuts}}
```

`work` adds events, merges, publishes and tidies in a random order. The first round cuts the power at the first change on the disk, the second one at the second, until all the
work gets through. After each cut, the store is opened again, and `checkAll` compares: every event that was promised must be there, and none of them twice. One run makes 5,376 cuts and
kills, in a few seconds.

When I put the reused number into the copy, this test failed at once: `cut 1: open d/9.col: file does not exist`.

Another test, `TestAddWhileMerging`, stops a merge in the middle, twice, and makes sure that adding goes on meanwhile. And `TestAllAtOnce` lets everything run
at the same time on real files, with a reader that does what Python does.

## The price: memory

`mergeOnce` has such a `shortcut:` comment too: all rows of a merge are in memory at once.

How much is that? One event is a `row` of 96 bytes in Go. 4 million of them are 384 MB. But the merge holds more than that: the list grows while files are added to it, `writeFile` makes a
sorted copy, and there's the list of all accounts. I measured the largest merge that's allowed, eight files with 500,000 events each:

| | |
|---|---|
| memory in use at most | 1.61 GiB, twice (1.5 to 1.6 GiB in another test) |
| time | 4.3 and 4.6 seconds |
| bytes before and after | 92.7 MB and 81.5 MB |

1.6 GiB to write a file of 82 MB. On my laptop, that's fine. In a container with 1 GiB, the operating system would end `ingest`. It would start again, begin the same merge, and be
ended again. No event would be lost, but it would never get past that point.

The simple remedy is a smaller `maxMerged`: with half the rows, about half the memory, and some more files. The better one is to merge block by block. All eight files are sorted by time, so you only ever need
the current block of each. It's more code, and we haven't needed it. If you run `ingest` on a small machine, change this first.

> [!NOTE]
> **What could be different**
>
> **Merging at night:** one pass, when nobody asks. Each event is rewritten once, but all day long there are too many files. **Fewer files from the start:** collect for a minute instead of a
> second. That's by far the simplest, and the answers are a minute behind. If nobody minds, do that. **A log-structured merge tree** is what databases such as RocksDB and Cassandra are built on. They
> use levels as we do, but sort by a key, so that they can also find and replace single values.

## Exercises

1. A quiet folder gets 100 small files of the same day. How many files are left after all merges, and how often was the event rewritten that was rewritten the most?
2. In a copy of the project, let the store forget the leftovers: in `load`, change `if column {` to `if column && named[name] {`. Run `go -C ingest test -run "PowerCuts|TidyWaits" .` Which tests notice, and
   what do they say?
3. Merge block by block, as described above. You don't have to write it, but think it through: which part of a file can *not* be written until all blocks have been seen?

<details>
<summary>Solutions</summary>

1. 100 is 144 in base eight. That makes 1 file of level 2, 4 of level 1 and 4 of level 0, so 9 files. The events on level 2 were rewritten twice.
2. Both. `TestPowerCuts` finds that a file named by the manifest is missing, such as `open d/9.col: file does not exist`. And `TestTidyWaits` checks the rule directly: `the first file is 1.col, but 78 was taken`. One test
   for the rule tells you what's wrong, and one for the whole tells you why it matters.
3. The list of accounts. It stands at the beginning of the file, and the positions in every block refer to it. So go through all eight lists first. They're sorted, so it's quick to make one from them, and
   it needs little memory. Then merge the blocks, and translate each old position into a new one. The footer is no problem: it comes at the end, and this is where that pays off.

</details>

The files are in good shape: few, large, and safe. Now we can finally ask them something. [Three questions](three-questions.md), and each of them has a trap.
