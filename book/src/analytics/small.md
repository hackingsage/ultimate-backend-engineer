# Small Numbers

> **Source:** `analytics/ingest/format.go`, `analytics/tests/writer.py`, `book/data/analytics-bench.txt` · **You'll learn:** how to store
> a number in fewer bytes than it seems to need, what each column of an event costs, why the ids of accounts cost the most, and how to
> compare with Parquet without fooling yourself.

In [the last chapter](columns.md), an amount took two bytes, and a currency none at all. In Go, the same event has four numbers of 8
bytes, two ids of 16 bytes and two words. That's 64 bytes, and the words. In our files, an event takes **27.3 bytes** on average, measured
with 10 million of them.

Why bother? Disks are cheap. But a question has to *read* the bytes, check them and calculate with them. Half the bytes are half the work.

## How far from the smallest?

Here are the times of three transfers, in microseconds since 1970:

```text
1798189200000000   1798189200250000   1798189200251000
```

Each needs 8 bytes. Yet they're nearly the same number. It's as if three neighbours gave you their full address, with country, city and
street, when all that differs is the house number. So write down the common part once, and for each only the **distance** to it:

```text
base 1798189200000000, then: 0   250000   251000
```

The base goes into the footer. The distances are small, and small numbers need fewer bytes:

| Largest number in the block | Bytes for each |
|---|---|
| 0 | 0 |
| up to 255 | 1 |
| up to 65,535 | 2 |
| up to 4,294,967,295 | 4 |
| larger | 8 |

All numbers of one piece take the same number of bytes, its **width**. So the largest one decides for all. That wastes a little, but it
has a great advantage: the thousandth number is always at 1,000 times the width. Nobody has to walk through the first 999.

The first row of the table isn't a joke. If all 65,536 events of a block are in the same currency, then all distances are 0. The
base says everything, and the piece is empty.

## How far from the one before?

The rows are sorted by time, so there's an even better way. In a block that covers an hour, the *last* event is an hour away from the
first. But each one is close to the one *before* it. So for the times, we store the **step** from one to the next:

```text
base 1798189200000000, then: 0   250000   1000
```

This is all of the code, for both ways:

```go
{{#include ../../../analytics/ingest/format.go:encode}}
```

`from` is the number that we measure from. For distances, it stays at the base. For steps, it moves along.

> [!IMPORTANT]
> **Pause and predict**
>
> The smallest amount that fits into 64 bits is −9,223,372,036,854,775,808, and the largest is 9,223,372,036,854,775,807. Suppose that
> a block has both. What's the distance between them, and does it fit into 8 bytes?

It's 18,446,744,073,709,551,615. That's too large for an `int64`, which needs one bit for the sign. But it's exactly the largest `uint64`, a number without
a sign. That's why the code converts both sides first: `uint64(v) - uint64(from)`. If something overflows on the way, it wraps around, like a clock
that goes from 12 to 1. The reader adds the base again, wraps around in the other direction, and gets the right number. A sample file with
these extreme numbers is read by the tests of both languages.

> [!TIP]
> **Try it**
>
> The small Python writer of the tests has the same function. In the `analytics` folder:
>
> ```powershell
> .\.venv\Scripts\python -c "from tests.writer import encode; print(encode([50000, -2500, 2500], 'distance'))"
> ```
>
> ```text
> (b'\x14\xcd\x00\x00\x88\x13', {'how': 'distance', 'width': 2, 'base': -2500})
> ```
>
> Those are the six bytes that you saw in the last chapter. Try three equal numbers, and then make one of them a little larger.

## Lists for what repeats

An account's id has 16 random bytes. There's no smallest one that's "close" to the others, so distances are useless. But the same accounts
come again and again. So each id is stored **once per file**, in a sorted list, and the rows only hold its position in the list. This is called a **dictionary**.
Kinds and currencies work in the same way, with their lists in the footer.

The positions are small numbers, and `encode` makes them as small as it can. If a file has up to 65,536 accounts, a position takes two
bytes.

## What each column costs

I made up 10 million events: 30 days, 100,000 accounts, a few of them much busier than the rest, 9 of 10 transfers in INR and the others in USD.
Then I counted the bytes:

| Column | Bytes per event | Why |
|---|---|---|
| list of accounts | 8.30 | see below |
| time | 4.00 | about half a second between two transfers, and that's more than 65,535 µs |
| amount | 4.00 | the largest ones are several thousand rupees away from the smallest |
| previous | 3.99 | an account's last entry can be far back |
| entry | 2.00 | a block has 65,536 entries in a row, so the distances just fit |
| account | 2.00 | a position in the list |
| other account | 2.00 | the same |
| currency | 1.00 | two of them, so 0 or 1 |
| footer | 0.02 | |
| kind | 0.00 | all are transfers |
| **all** | **27.3** | |

The biggest part isn't a column of the events at all. It's the dictionary, which was supposed to save space.

Look at the numbers behind it. The files of this test have at most 100,000 events, and on average 83,333. In such a file, there are about 43,000
*different* accounts, and each brings its 16 bytes. An account that occurs only twice in a file costs 8 bytes for each time, plus the
position. That's less than 16, but no miracle. A dictionary pays off when things repeat *often*. "INR" is there 90,000 times. Most accounts
don't.

> [!IMPORTANT]
> **Pause and predict**
>
> Each day has 4 files here, and many accounts are in all four. If we made one file of each day, the dictionary would be shared by
> 333,000 events. In one such day there are 88,199 different accounts. How many bytes per event would we save in all?

The list shrinks from 8.3 to 4.2 bytes per event. It looks like a clear win. But 88,199 is more than 65,536. Now a position doesn't fit
into two bytes any more, and takes four. There are two such columns, so we lose 4 bytes and gain 4. I wrote one day both ways:
27.27 bytes in four files, 27.25 in one.

That's typical of work like this. Every trick has an edge, and a small change of the data can push you over it. So measure with data that
looks like yours. With 60,000 accounts, the same change would have been worth it.

## What Parquet does

**Parquet** is the format that most analytics tools can read. For [the comparison](everything.md), I let DuckDB write the same 10 million
events as Parquet. The file had 489 MB. Ours have 273 MB.

So our 380 lines of Go beat a format that experts have worked on for years?

When you win against experts, look for your mistake first. DuckDB can show what's inside a Parquet file:

```sql
select path_in_schema, sum(total_compressed_size) / 1e7, any_value(encodings)
    from parquet_metadata('events.parquet') group by 1 order by 2 desc
```

| Column | Parquet, as it came | How |
|---|---|---|
| account | 16.0 | `PLAIN` |
| other account | 16.0 | `PLAIN` |
| amount | 4.7 | `PLAIN` |
| previous | 4.6 | `PLAIN` |
| entry | 4.0 | `PLAIN` |
| time | 3.5 | `PLAIN` |
| currency and kind | 0.1 | `PLAIN_DICTIONARY` |

`PLAIN` means: written as they are, and then only squeezed by a fast general program called Snappy. The accounts have no dictionary. All
16 bytes stand in every row, twice, and random bytes can't be squeezed. Those two columns take 32 of 49 bytes. The rest takes 17 bytes, and ours,
without accounts and their list, takes 15. So nearly the whole difference is the accounts.

Parquet *can* use a dictionary. DuckDB decides whether it's worth it, for each group of rows. By default, a group has 122,880 rows, and
[its documentation says](https://duckdb.org/2025/03/07/parquet-bloom-filters-in-duckdb.html) that a dictionary may have a tenth as many
entries. We have several tens of thousands of accounts in so many rows. So it gave up on the dictionary. That's our data's fault as much as DuckDB's.

It has settings for that. I tried some, on the same events:

| | MB |
|---|---|
| Parquet, as DuckDB writes it by default | 489 |
| compressed with zstd instead of Snappy | 283 |
| **our format** | **273** |
| groups of a million rows | 247 |
| groups of a million rows, a limit for dictionaries that lets the accounts in, and Parquet's newer encodings | **132** |

With larger groups alone, the accounts get their dictionary, and Parquet is smaller than we are. With three settings (`row_group_size 1000000,
dictionary_size_limit 110000, parquet_version v2`), it's **half our size**. The true sentence is: "for data like ours, DuckDB's *defaults* are a bad fit, and with the right settings Parquet beats us
clearly".

> [!WARNING]
> **Common mistake: "our format is almost half the size of Parquet"**
>
> That sentence would have been true, for one file, and misleading. If you compare with a tool that you don't know well, the
> surprising result is usually about its settings. Look inside before you tell anybody.

## What we leave on the table

Where does Parquet find so much space? Part of it are the **newer encodings**. One is called `DELTA_BINARY_PACKED`, and it combines two
ideas. Delta is our "step". The other one is **bit-packing**: why use whole bytes?

The largest amount in our blocks needs 19 to 21 bits. We give it 32. A position in a list of two currencies needs *one* bit, and we give it 8. I
calculated what our files would need if every number took only as many bits as the largest one in its block. The amount would go from 4 bytes to 2.6, the
time from 4 to 2.4, the currency from 1 to 0.13.

And there are general programs such as zlib or **zstd**, which find repetitions of any kind. With zlib on each piece, our files would go from 27.3 to
20.0 bytes per event.

But be careful with one number there. The times would shrink to almost nothing, 0.03 bytes. My made-up transfers come at an even pace, one every 518
milliseconds, like a clock. Real people don't pay like that. The same goes for the 132 MB above: Parquet's times and entries take next to
nothing there, and at least the times wouldn't with real ones. The accounts, amounts and previous entries are more honest, because
they're random.

So why don't we do any of it? If a number has 19 bits, it begins in the middle of a byte. Someone has to shift and mask to get it out,
for every number. In C, that's fast. In Python, there's no quick way without a further library. With whole bytes, NumPy can take
a piece as it is, and [the next chapter](numpy.md) lives from that. We pay with space to get the simplest possible reader. This was a
choice, and for a system with a hundred times more data it would be the wrong one.

> [!NOTE]
> **What could be different**
>
> **Numbers for accounts from the start:** if the ledger used a counting number instead of 16 random bytes, the whole list would be
> needless. But then everybody could see from an id how many customers there are. **A dictionary for each day**, in a file of its own,
> would be shared by all files of the day. But then no file could be read alone, and there'd be one more thing to keep in step.
> **Leaving out `previous`** would save 4 bytes, and no question reads it. But `ingest` [finds repeats and holes](holes.md) with it
> when it starts.

## Exercises

1. The entries of a block are nearly sorted too. Why don't we store them as steps, like the times? Work out the width for the entries 10, 11,
   12, and then for 10, 12, 11.
2. Most prices are whole rupees, but we count in paise. So the amounts of a block are often all multiples of 100. How could the format use
   that? What would have to change, in the footer and in the readers?
3. The width is decided by the largest number of a block. What does a single transfer of 100 million rupees do to its block? Think of
   a remedy.

<details>
<summary>Solutions</summary>

1. As steps, 10, 11, 12 become 0, 1, 1, and take one byte each. As distances, they'd be 0, 1, 2, and take one byte too, but over 65,536 rows the distances grow to
   two bytes, and the steps don't. With 10, 12, 11, the last step is −1. Without a sign, that wraps around to
   18,446,744,073,709,551,615, and *every* number of the block takes 8 bytes. The rows are sorted by time, and a transfer that began first can get
   its entry second. One such pair in 65,536 rows is enough. The times can't do that, because we sort by them. (There's a known remedy, called zigzag: 0, −1,
   1, −2 become 0, 1, 2, 3, so that small negative steps are small too.)
2. Divide all amounts by the largest number that divides every one of them, and note it in the footer, for example as `"unit": 100`. A reader multiplies
   again. Try it:

   ```powershell
   .\.venv\Scripts\python -c "from tests.writer import encode; a = [250000, -20000, 450000]; print(encode(a, 'distance')[1], encode([n // 100 for n in a], 'distance')[1])"
   ```

   The width goes from 4 to 2. But an old reader doesn't know `unit`. Ours would refuse the file, because it refuses unknown fields, and that's
   what saves us from amounts that are a hundred times too small. Still, the format has changed, so its name should too: `UBECOL02`. And
   a single amount with some paise brings the whole block back to 4 bytes.
3. 100 million rupees are 10,000,000,000 paise. That's more than 4 bytes can hold, so all 65,536 amounts of the block take 8 bytes: 262,144 bytes more
   because of one customer. One remedy is to store the few exceptions in a list of their own. Another is to use smaller blocks, so that fewer
   neighbours suffer.

</details>

The files are small and safe. Now somebody has to read them, and that somebody is Python, which isn't known for being fast.
[Let's see](numpy.md).
