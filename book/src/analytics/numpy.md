# Read by Python

> **Source:** `analytics/analytics/files.py`, `analytics/tests/test_files.py` · **You'll learn:** why a loop over numbers is slow in
> Python and what NumPy does instead, how to read only the bytes that a question needs, what to check before you believe a file, and
> what to do when a file disappears while you read it.

Go has written [small, safe files](small.md). Now somebody asks how much money moved in November, and Python has to add up millions of
numbers. Isn't Python slow?

## Why a loop is slow

A Python integer isn't 8 bytes of memory with a number in it. It's an *object*, with a type, a counter for how often it's used, and then the
number. A small one takes 28 bytes. To add two of them, Python looks at the types of both, finds out what "plus" means for them, calculates, and
makes a new object for the result. The adding itself is the smallest part.

**NumPy** is a library for exactly this problem. A NumPy **array** is what our pieces are: numbers of one kind, side by side in memory, with nothing
between them. If you write `a + 5`, Python looks at the types *once*, for the whole array. Then a loop in compiled C code runs over the
numbers.

> [!IMPORTANT]
> **Pause and predict**
>
> One piece of our file has 65,536 amounts of 4 bytes each. We want the real numbers: each distance plus the base. How much faster is
> NumPy than a loop in Python? Twice? Ten times? A hundred times?

On my laptop, a loop took 13.2 milliseconds, and NumPy 0.39, both the median of several tries. That's more than thirty times. And for the
whole question, I compared two programs that read the same pieces of the same files and check the same checksums:

| How much INR did transfers move in November? | Seconds |
|---|---|
| with NumPy | 0.26 to 0.37 (three runs) |
| with a step in Python for each number | 3.4 (one run) |

Both said 224,973,282,220 paise. 10 million events, and one needs a third of a second. The factor is smaller here, because reading and checking cost both
the same.

> [!TIP]
> **Try it**
>
> In the `analytics` folder. `encode` is the small writer from the tests, and `decode` is the real reader:
>
> ```powershell
> @'
> import random, time
> from analytics.files import decode
> from tests.writer import encode
> raw, column = encode([random.randrange(-200_000, 200_000) for _ in range(65_536)], "distance")
>
> def loop():
>     return [int.from_bytes(raw[at : at + 4], "little") + column["base"] for at in range(0, len(raw), 4)]
>
> def quick():
>     return decode(raw, column, 65_536)
>
> for way in loop, quick, loop, quick:
>     start = time.perf_counter()
>     numbers = way()
>     print(f"{way.__name__}: {(time.perf_counter() - start) * 1000:.2f} ms, the last one is {numbers[-1]}")
> '@ | .\.venv\Scripts\python -
> ```
>
> The first `quick` is usually slower than the second, like most things that are done for the first time.

## Bytes that are already numbers

This is how a piece becomes numbers again:

```python
{{#include ../../../analytics/analytics/files.py:decode}}
```

`np.frombuffer` is the reason why our format has whole bytes and little-endian numbers. It doesn't convert anything, and it doesn't copy
anything. It takes the bytes that came from the disk and says: "from now on, look at this as numbers of 4 bytes". `<u4` means just that:
little-endian, without a sign, 4 bytes. If we had packed the bits, as [we could have](small.md#what-we-leave-on-the-table), this line would be
impossible.

The next step does copy, though: `astype(np.uint64)` makes room for 8 bytes per number. It has to, because the distance plus the base needs
them. So "reading without copying" is true for the first line only, and I won't sell you more than that.

`cumsum` is for the times. It's the running total: steps of 0, 90 and 0 become 0, 90 and 90.

The rest is about signs. The writer [let its numbers wrap around](small.md#how-far-from-the-one-before) at 64 bits, so the reader has to do
the same. With numbers without a sign, NumPy does that. At the end, `.view(np.int64)` looks at the same bits once more, this time as
numbers *with* a sign. A view is only another way to look, so that costs nothing.

> [!WARNING]
> **Common mistake: thinking that NumPy's numbers are Python's**
>
> A Python integer grows as large as it has to. NumPy's have 64 bits, and in arrays they wrap around **without a word**:
>
> ```powershell
> .\.venv\Scripts\python -c "import numpy as np; a = np.array([2**63 - 1], np.int64); print(a + 1)"
> ```
>
> It prints `[-9223372036854775808]`, and no warning. Here in `decode`, that's what we want. When we add up money, it would be a
> disaster. [Three Questions](three-questions.md) shows how we avoid it.

## Only what's needed

A question about a whole month, hour by hour, reads a third of the bytes in our files. An hour needs far less. This is the heart of the reader:

```python
{{#include ../../../analytics/analytics/files.py:scan}}
```

It skips three times, and each time without having read what it skips:

1. **Files.** The manifest knows each file's first and last time. If the file lies outside the question, it isn't even opened.
2. **Blocks.** The footer knows the same about each block.
3. **Columns.** Of the remaining blocks, it only reads the pieces that the question asks for.

```mermaid
flowchart TD
    Q["flow from 10:00 to 11:00"] --> M["manifest: 120 files"]
    M -->|"119 lie outside"| X1["never opened"]
    M -->|"1 file"| F["its footer: 2 blocks"]
    F -->|"blocks that lie outside"| X2["never read"]
    F -->|"the others"| C["time, kind, currency, amount"]
    F --> X3["entry, previous, accounts:<br/>never read"]
```

With the 10 million events, this hour lies in a single block, and needed 591,648 bytes in 7 reads. All files together have 273 million. That's 0.2 percent, and that's why the
answer takes 2 milliseconds.

If a block lies only partly in the hour, the reader needs its times to cut it. They're sorted, so `np.searchsorted` finds the first and the last row by
halving, as you'd look up a name in a phone book. If a block lies *completely* inside, the times aren't read at all, unless the question wants them.

How do you test that something is *not* read? The result is right either way. So `test_only_needed_bytes_are_read` puts its own class in the place of
`open`. It notes every byte that anybody asks for, and compares that with a list made by hand. Without such a test, a careless change
could make every question read everything, and all other tests would stay green.

`scan` is a **generator**: with `yield`, it hands out one block, waits, and goes on when the next one is wanted. So a question about a year needs
memory for one block at a time, and not for a year.

## Believe nothing

Every piece goes through this function:

```python
{{#include ../../../analytics/analytics/files.py:piece}}
```

And as [in Go](columns.md#a-checksum-thats-right-and-a-file-that-lies), the checksum isn't enough. The reader also checks that the pieces follow one
another without a gap, that the times and the accounts are sorted, and that the file is the one that the manifest describes: same size, same day, same
number of rows. The check for the positions stands in `parts`, above. Why there?

A position that's too large would raise an error by itself, `IndexError`. But a position of −1 wouldn't. In Python, −1 means "the last
one". The money would go to the wrong account, and nobody would notice. That's the kind of mistake that a check is for.

Whatever is wrong, the reader raises `Damaged` with the name of the file. The question gets no answer at all. It doesn't skip the bad file and
add up the rest, because then the total would be too small, and it would look like any other total.

Is all of this expensive? The 0.26 to 0.37 seconds above include it, for every piece that was read.

## The file that vanished

While Python reads, `ingest` goes on. About once a second there's a new manifest. And [as you'll see](merging.md), it merges small files into larger ones and
later removes the small ones. What happens to a question that's just reading them?

First, a question chooses its manifest **once**, at the start, and stays with it. A column file never changes once it's named. So the question sees
the state of one moment, however long it takes. This is called a **snapshot**. If it looked at the manifest again halfway, it could read eight small files, and then the
large one that they were merged into. Everything in them would count twice.

> [!IMPORTANT]
> **Pause and predict**
>
> A question has read five of its eight files. The sixth is gone, merged away. The new file, which has all of the eight, is there. Could the
> question go on with that one?

No. It has already counted five of the eight. It would have to subtract them again, and know exactly what to subtract. There's a much simpler way:

```python
{{#include ../../../analytics/analytics/files.py:ask}}
```

Forget everything, and start again with the newest manifest. That's allowed because a question changes nothing. It only reads, so it can be thrown away and
repeated.

The test for it is a bit mean. The question itself exchanges the files while it's in the middle of reading them:

```python
{{#include ../../../analytics/tests/test_files.py:files_merged_away}}
```

It has seen version 1 and read ten entries of it. In the end, all 30 are there, each once, and `asked` shows that it needed both versions.

In real life, a missing column file should almost never happen. `ingest` leaves a file alone for a minute after the last manifest that named it, and
a question may only take 10 seconds. What can happen is a smaller version of it. The reader has just picked the newest manifest, and then gets no
processor time for some seconds. Meanwhile, `ingest` has written ten newer ones and removed that one. The second try picks the newest again, and all is well.
It's also a safety net for the day when somebody changes one of the two numbers and forgets the other.

If a file is missing *twice*, something else is wrong, and then an error is the right answer.

`PermissionError` is there because of Windows. Between "somebody deleted this file" and "it's gone", there can be a moment in which Windows refuses to open
it.

## Ten seconds

Why is there a limit at all? Whoever asks for ten years by mistake would keep a processor busy for minutes, while others wait. So `ask` calculates a
**deadline**, a point in time, and both tries share it. A fresh limit for the second try would allow 20 seconds.

`parts` looks at the clock before each block. That's often enough, since a block takes a few milliseconds at most. But it's only checked there. What a question
does after the last block, such as sorting, isn't limited by it. We accept that, because the amount of data has its own limits there.

> [!NOTE]
> **What could be different**
>
> **`mmap`** makes a file look like memory. The system loads a part when you touch it, and `np.frombuffer` could work on that directly,
> which saves one more copy. We don't use it, because Windows refuses to delete a file that's mapped. I tried it: `PermissionError`, even after the file
> itself was closed. **Several cores** could read several blocks at once. DuckDB does that. We use one, which leaves the others to
> other questions. **A compiled reader** in Go or Rust would beat both, and would also be able to unpack bits. But then there'd be one more
> program to build, and NumPy's code *is* compiled already.

## Exercises

1. A block has events from 10:00 to 10:20. Which of its columns does `scan` read for a question about amounts from 10:00 to 11:00? From 10:10 to 11:00? And
   from 10:05:00.000001 to 10:05:00.000002, if nothing happened in that microsecond?
2. Our ids are arrays of the type `S16`: words of 16 bytes. The comment in the class `Part` warns: "NumPy cuts zeros off the end of a single one." Try it with an id that ends
   with a zero byte. How often would a random id have this problem, and how does our code avoid it?
3. A colleague wants `ask` to try five times instead of twice, "to be safe". What do you say?

<details>
<summary>Solutions</summary>

1. From 10:00 to 11:00, only `amount`: the whole block lies inside. From 10:10, `time` and `amount`, because the block has to be cut. For the one microsecond, only
   `time`: the first and the last row are the same, so there's nothing to take, and `scan` goes on without reading the amounts. The test checks all three cases.
2. Like this:

   ```powershell
   .\.venv\Scripts\python -c "import numpy as np; a = np.array([b'A' * 15 + b'\0'], 'S16'); print(len(a[0]), len(a[0:1].tobytes()))"
   ```

   It prints `15 16`. NumPy uses zeros to fill up shorter words, so it can't tell yours from its own. One random id in 256 ends with a zero byte. Few enough to pass a quick test,
   and enough to happen to real customers. Comparing and sorting whole arrays is fine, as all the ids are equally long. Only taking out a *single* one is wrong. So we
   take a slice of length one, and ask for its bytes: `ids[i : i + 1].tobytes()`.
3. The deadline is shared, so five tries wouldn't take longer than 10 seconds. But files go only a minute after they were replaced, and a question takes 10 seconds at most.
   If that fails twice in a row, the reason isn't bad luck. Either a file is really lost, or the minute isn't kept. More tries would only hide that for a while. Ask your colleague
   which case the third try is for.

</details>

We can now read what's there, quickly and carefully. But is everything there yet? An event can be on its way for a while, and then it belongs to a minute that we've already
reported. That's [the next chapter](late.md).
