# A File of Columns

> **Source:** `analytics/FORMAT.md`, `analytics/ingest/format.go`, `analytics/ingest/format_test.go` · **You'll learn:** how to lay
> columns out in a file, why the table of contents comes last, how a reader notices a single wrong bit, and why a checksum alone isn't
> enough.

Since [the last chapter](holes.md), `ingest` knows which events count, each of them once. Now it has to write them down, and in the first
chapter of this part we decided how: [by columns, not by rows](question.md). So let's design a file.

A file format is a contract between two programs. Ours is written by Go and read by Python, and a file that's written today may still be
read in five years. So before any code, the contract stands in a text of its own, `analytics/FORMAT.md`. When the two programs disagree,
that page says who's wrong.

## Three events, byte by byte

The bank gives Ada 500 rupees. Then Ada pays Bob 25. The ledger counts in paise, so these are the three events, one for each customer's
account that changed:

| time | entry | previous | amount | account | other account | kind | currency |
|---|---|---|---|---|---|---|---|
| 09:00:00.000000 | 101 | 0 | 50000 | Ada | the bank | deposit | INR |
| 09:00:00.000090 | 102 | 101 | −2500 | Ada | Bob | transfer | INR |
| 09:00:00.000090 | 103 | 0 | 2500 | Bob | Ada | transfer | INR |

An account's id has 16 bytes. Real ones look random. To recognise them in the file, let's use sixteen times `A` for Ada, `B` for Bob and `C` for
the bank.

> [!TIP]
> **Try it**
>
> The tests have a small writer in Python that makes exactly the same bytes as Go's. In the `analytics` folder, make the file, and look
> at its beginning:
>
> ```powershell
> @'
> from pathlib import Path
> from tests.writer import Row, micros, write_folder
> ada, bob, bank = b"A" * 16, b"B" * 16, b"C" * 16
> t = micros("2026-12-25T09:00Z")
> write_folder(Path("tiny"), [
>     Row(t, 101, 0, 50000, ada, bank, "deposit", "INR"),
>     Row(t + 90, 102, 101, -2500, ada, bob, "transfer", "INR"),
>     Row(t + 90, 103, 0, 2500, bob, ada, "transfer", "INR"),
> ])
> '@ | .\.venv\Scripts\python -
> Format-Hex tiny\1.col | Select-Object -First 9
> ```

This is what's there:

```text
00000000   55 42 45 43 4F 4C 30 31 41 41 41 41 41 41 41 41  UBECOL01AAAAAAAA
00000010   41 41 41 41 41 41 41 41 42 42 42 42 42 42 42 42  AAAAAAAABBBBBBBB
00000020   42 42 42 42 42 42 42 42 43 43 43 43 43 43 43 43  BBBBBBBBCCCCCCCC
00000030   43 43 43 43 43 43 43 43 00 5A 00 00 01 02 00 65  CCCCCCCC.Z.....e
00000040   00 14 CD 00 00 88 13 00 00 01 02 01 00 00 01 01  ..Í............
00000050   7B 22 64 61 79 22 3A 22 32 30 32 36 2D 31 32 2D  {"day":"2026-12-
```

It begins with eight letters, `UBECOL01`: the name of the format, and its version. Such a first word is often called a **magic number**.
A program that's given the wrong file notices at once.

Then come the **pieces**, one after the other:

| From byte | Bytes | What | Meaning |
|---|---|---|---|
| 8 | `41…` `42…` `43…` | the list of accounts | 0 is Ada, 1 is Bob, 2 is the bank |
| 56 | `00 5A 00` | time | the first one; 90 µs later; at the same time |
| 59 | `00 01 02` | entry | 101 plus 0, 1, 2 |
| 62 | `00 65 00` | previous | 0, 101, 0 |
| 65 | `14 CD` `00 00` `88 13` | amount | −2500 plus 52500, 0, 5000 |
| 71 | `00 00 01` | account | Ada, Ada, Bob |
| 74 | `02 01 00` | other account | the bank, Bob, Ada |
| 77 | `00 01 01` | kind | deposit, transfer, transfer |
| 80 | nothing | currency | all are INR |

Look at the amounts. Each one takes two bytes, the *less* important byte first. That's called **little-endian**. So `14 CD` is hexadecimal
CD14, which is 52,500. Add it to the smallest amount, −2,500, and you have Ada's 50,000. (The broker's log is
[the other way round](../broker/appending.md#a-record). Both are fine, as long as the contract says so. Most processors work with
little-endian numbers, and so Python will be able to use these bytes as they are.)

Why we store distances instead of the numbers, and how a column can take no bytes at all, is the subject of
[the next chapter](small.md). Here we care about where things are.

## The table of contents comes last

From byte 80 on, there's readable text. It's called the **footer**, and it says where each piece begins, how long it is, and how to read
its numbers. In Go, it looks like this:

```go
{{#include ../../../analytics/ingest/format.go:footer}}
```

And this is what our file's footer says about the amounts:

```json
"amount": {"at": 65, "size": 6, "crc": 1340382937, "how": "distance", "width": 2, "base": -2500}
```

After the footer come 16 more bytes: the footer's own checksum (4 bytes), its length (4 bytes), and `UBECOL01` once more.

> [!IMPORTANT]
> **Pause and predict**
>
> A book has its table of contents at the front. Why does this file have it at the end? And how does a reader find it, if it doesn't know
> how long it is?

While we write, we don't know yet how large each piece will be. A table at the front would have to be left empty and filled in later. At the
end, we know everything. (Our writer puts the whole file together in memory first, so it could do either. A writer that has less memory
than data couldn't.)

A reader starts from the back. The last 16 bytes always have the same shape, and they say how long the footer is. So with one jump to the
end, one small read for the length and one for the footer, a program knows where everything is. Then it reads only the pieces that it wants. Parquet, the
format that many analytics tools share, [is built in the same way](https://parquet.apache.org/docs/file-format/).

Our file has 975 bytes, and 879 of them are footer. For three events, that's absurd. For 100,000 it's nothing: with 10 million events, the
footers take 0.02 bytes per event. Keep the tiny file in mind anyway. `ingest` writes one every second, and that's why there's a chapter
called [Too Many Files](merging.md).

## Blocks

A day can have millions of events. If each column were one piece, a question about ten minutes would have to read the whole day. So the rows are
sorted by time and cut into **blocks** of up to 65,536 rows. Every block has its own eight pieces, and the footer knows its first and last
time.

```mermaid
flowchart LR
    M["UBECOL01"] --- A["accounts"] --- B1["block 1:<br/>time, entry, …, currency"] --- B2["block 2:<br/>time, entry, …, currency"] --- F["footer:<br/>where all of it is"] --- T["checksum,<br/>length,<br/>UBECOL01"]
```

Small blocks let a reader skip more. Large ones need fewer entries in the footer, and fewer jumps on the disk. 65,536 is a choice in the
middle. We didn't measure others.

Here's the whole writer:

```go
{{#include ../../../analytics/ingest/format.go:write}}
```

It's long, but it goes from top to bottom like the file:

1. Sort the rows, and refuse rows of two different days. Every file belongs to one day, in UTC, so that a question about Tuesday doesn't
   even open Monday's files.
2. `add` puts a piece at the end, and notes where it is and its checksum.
3. The lists: which accounts, kinds and currencies occur. The rows only hold positions in these lists.
4. Block by block, column by column.
5. The footer, and what's behind it.

The last line hands everything to this little function:

```go
{{#include ../../../analytics/ingest/format.go:write_synced}}
```

A file isn't safe when `Write` returns. It's safe when [`Sync`](../broker/saved.md) returns. And even then only its *content* is. Its
name, and whether anybody should believe in this file at all, is the business of [the manifest](twice.md).

## One wrong bit

Disks aren't perfect. Memory isn't, and copying over a network isn't either. Suppose that one bit of byte 66 changes, and `CD` becomes
`CC`. Then the distance is 52,244, and Ada got 497.44 rupees instead of 500. Nothing about that number looks wrong. It would be added up and
printed in a report.

That's why every piece has a **checksum**: a number calculated from all of its bytes. The writer stores it, the reader calculates it again,
and if the two differ, something has changed. Ours is CRC-32, which [you know from the broker](../broker/appending.md) in a slightly
different version. We took this one because Python has it built in, as `zlib.crc32`.

A checksum can tell *that* something is wrong, not what it was before. So the reader stops with an error. For numbers about money, no
answer is better than a wrong one.

Does it work? For something this small, we can try *everything*:

```go
{{#include ../../../analytics/ingest/format_test.go:test_flipped_bits}}
```

The file in this test has 20 events and 1,918 bytes. That makes 15,344 bits. The test flips each of them, one at a time, and it cuts the file off
at each of its 1,918 lengths. Every single one has to be noticed, and is. It takes a fraction of a second. Python's reader has the same
test.

> [!TIP]
> **Try it**
>
> Damage the tiny file yourself. `ingest check` reads every file that the manifest names:
>
> ```powershell
> $env:ANALYTICS_DIR = "$pwd\tiny"
> go -C ingest run . check
> $bytes = [IO.File]::ReadAllBytes("$pwd\tiny\1.col")
> $bytes[66] = $bytes[66] -bxor 1
> [IO.File]::WriteAllBytes("$pwd\tiny\1.col", $bytes)
> go -C ingest run . check
> ```
>
> The first check says `version 2: 1 files with 3 rows are fine`. The second one names the file, then the place:
> `damaged: block 0, amount: wrong checksum at 65`. Afterwards, clean up:
>
> ```powershell
> Remove-Item -Recurse tiny
> Remove-Item Env:ANALYTICS_DIR
> ```

## A checksum that's right, and a file that lies

So now every bit is guarded, and we're done?

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose that our *writer* has a bug. It writes the footer so that `previous` names the same piece as `entry`: the same place, the same
> size, the same checksum. Which checksum fails?

None. The footer's checksum was calculated from the wrong footer, so it fits. The piece's checksum fits too, because the piece is fine. It's
only the wrong one. The reader would now believe that the entry before 102 is 102, and [everything that we know about
holes](holes.md) would be built on that.

A checksum answers one question: *are these the bytes that were written?* It can't say whether it was right to write them. So the reader
checks more:

```go
{{#include ../../../analytics/ingest/format.go:read}}
```

The central idea is in `take`. The pieces must follow one another, in a fixed order, **without a gap and without an overlap**. The first
begins at byte 8, each further one exactly where the last one ended, and the last one ends where the footer begins. If `previous` names the
piece of `entry`, it doesn't begin where it should:

```text
damaged: block 0, previous: a piece of 3 bytes at 59, but the last one ended at 62
```

The same rule has a second effect. Because there are no gaps, every byte of the file belongs to something that has a checksum. If gaps
were allowed, a byte in one could change, and nobody would ever know.

The other checks are of the same kind. The times must be sorted, and must begin and end where the footer says. All of them must be of the
file's day. A position in a list must exist in that list. And `readFooter`, which isn't shown here, refuses a footer with a
field that we don't know. Somebody added it for a reason, and we can't guess that reason.

> [!WARNING]
> **Common mistake: a test that can't see the mistake**
>
> I took the check for gaps out, in a copy, and ran the test with all the flipped bits again. It still passed. Of course: it only
> damages files *after* they were written, and there the checksums are enough. The lying footer needs a test of its own, which builds a wrong
> footer and gives it a right checksum. Python's reader has two dozen of them, in `test_what_does_not_add_up`. For Go's reader there's
> none for this case yet. You'll write it in exercise 2.

And there are lies that no check can find. If the writer noted a base of −2,400 instead of −2,500, every amount would be a rupee too large,
and everything would fit together perfectly. Against that, only a comparison with the truth helps. That's what
[the big test at the end](everything.md) does: it compares our answers with the ledger's own tables.

> [!NOTE]
> **What could be different**
>
> **JSON for the footer** is easy to read and to extend, but large, as the 879 bytes show. Parquet uses a compact binary format for its
> own. **The whole file in memory** while writing is the simplest way, and limits how large a file can get. And we have **our own
> format** because this is a book. It can be read by exactly two programs in the world. At work, a format that every tool reads is
> worth more than one that you know by heart.

## Exercises

1. Ada gets 1,000 rupees instead of 500, so the first amount is 100000. Work out by hand which bytes the piece `amount` has now, and how
   long it is. Then change the number in the first *Try it* and look.
2. Write a Go test that a footer with one piece for two columns is refused. Then take the check for gaps out of `take`, and see
   whether your test notices. (Afterwards, bring it back.)
3. Somebody suggests: "One checksum for the whole file would be simpler than one for each piece." What would we lose?

<details>
<summary>Solutions</summary>

1. The smallest amount is still −2,500, so the largest distance is 102,500. Two bytes only reach 65,535, so now each amount takes four:
   `64 90 01 00`, `00 00 00 00` and `88 13 00 00`. The piece has 12 bytes instead of 6, although only one number has become larger.
2. Put this into a new file, `ingest/lying_test.go`:

   ```go
   package main

   import (
   	"encoding/binary"
   	"encoding/json"
   	"errors"
   	"hash/crc32"
   	"math/rand"
   	"testing"
   )

   func TestOnePieceForTwoColumns(t *testing.T) {
   	fs := newCrashFS(1)
   	if _, err := writeFile(fs, "d/x.col", randomRows(rand.New(rand.NewSource(1)), 20)); err != nil {
   		t.Fatal(err)
   	}
   	good, err := readAll(fs, "d/x.col")
   	if err != nil {
   		t.Fatal(err)
   	}
   	foot, body, err := readFooter(good)
   	if err != nil {
   		t.Fatal(err)
   	}
   	foot.Blocks[0].Columns["previous"] = foot.Blocks[0].Columns["entry"]
   	end, err := json.Marshal(foot)
   	if err != nil {
   		t.Fatal(err)
   	}
   	bad := append(body, end...)
   	bad = binary.LittleEndian.AppendUint32(bad, crc32.ChecksumIEEE(end))
   	bad = binary.LittleEndian.AppendUint32(bad, uint32(len(end)))
   	bad = append(bad, magic...)
   	if err := writeSynced(fs, "d/y.col", bad); err != nil {
   		t.Fatal(err)
   	}
   	if _, err := readFile(fs, "d/y.col"); !errors.Is(err, errDamaged) {
   		t.Fatalf("one piece for two columns: %v", err)
   	}
   }
   ```

   Run it with `go -C ingest test -run "OnePiece|EveryFlipped" -v .` To take the check out, let `take` read from `p.At` instead of `at`, only check
   that the piece lies inside the file, and drop the comparison of `at` at the end of `readFile`. Now your test fails, and
   `TestEveryFlippedBit` still passes. Why 20 rows and not one? With a single row, all columns have width 0. Then every piece is empty,
   and there's nothing left to mix up.
3. The reason for having columns. To check one checksum of the whole file, a reader has to read the whole file, also if it only wants the
   amounts. With one for each piece, it checks exactly what it uses. The price is that damage in a column that nobody asks for stays
   unnoticed until somebody does, or until `ingest check` reads everything.

</details>

You've seen that a number can take two bytes, or none. [Next](small.md): how that works, what it saves, and which column refuses to get small.
