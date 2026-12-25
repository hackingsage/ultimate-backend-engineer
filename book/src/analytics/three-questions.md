# Three Questions

> **Source:** `analytics/analytics/questions.py`, `analytics/analytics/windows.py`, `analytics/analytics/api.py` · **You'll learn:** why adding
> up all events gives twice the truth, why a percentile can't be put together from smaller ones, a sum that turns negative without a
> word, when a day begins, and how strict an API should be about its parameters.

The events are [in](twice.md), they're [small](small.md), there are [few files](merging.md), and we know [how far to trust them](late.md).
Now we may finally ask something. There are three questions, each one a route:

| Route | Question |
|---|---|
| `/v1/flow` | How much money moved in each minute, hour or day? |
| `/v1/sizes` | How large are transfers: smallest, median, 90th and 99th percentile, largest? |
| `/v1/busiest` | Which accounts have the most transfers, or sent or received the most money? |

Each is about 15 to 40 lines of NumPy, and in each one hides something that gives a wrong number without an error.

## One transfer, two events

Kabir pays 1,000 paise for his rent. How many events is that? Two: −1000 for his wallet, and +1000 for the rent account. And a deposit? One. Its
other side is an account of the bank itself, and the ledger sends events only for customers' accounts.

> [!IMPORTANT]
> **Pause and predict**
>
> Somebody writes the obvious thing: take all events of the kind `transfer`, count them, and add up the amounts. What do they get for Kabir's one
> transfer?

2 transfers, and 0 paise: −1000 and +1000 cancel out. At least the 0 looks suspicious. Whoever "repairs" it by taking the
amounts without their signs gets 2,000, and *that* looks like a real number.

So each transfer must be counted at one of its two events. We take the **payer's**, the one with the negative amount. A deposit has only the
receiver's, so there we take the positive one:

```python
{{#include ../../../analytics/analytics/questions.py:flow}}
```

`mine & side & having(…)` makes one array of yes and no, with an answer for each row. `amount[rows]` keeps those with a yes. Then
`searchsorted` finds where each window begins. That's quick, because the rows are sorted by time: every window is one stretch of
the array.

With `busiest` it's the other way round. It asks about *accounts*. A transfer between Kabir and Meera belongs in his list *and* in hers. So
there each account's own events count, both signs. Which events to count depends on the question, and no format can decide that for you.

## A sum that turns negative

In `flow`, there's a call to `total`. Why not `amounts.sum()`, which NumPy already has? Try this in the `analytics` folder:

```powershell
.venv\Scripts\python -c "import numpy as np; print(np.array([2**62, 2**62]).sum())"
```

```text
-9223372036854775808
```

Two positive numbers, and a negative sum. NumPy's integers have 64 bits. The largest is 2^63 − 1, and whoever goes one further lands at the
other end, like a car's old mileage counter that jumps from 999,999 to 0. Python's own integers don't do that. They grow as needed. But one
Python step for each event would be [slow](numpy.md).

So we let NumPy add, but only numbers that can't get too large:

```python
{{#include ../../../analytics/analytics/questions.py:total}}
```

Each amount is cut into an upper and a lower half of 32 bits, like splitting 1,234 into 12 hundreds and 34. The sums of the halves have plenty of room.
At the end, Python puts the two together: 12 hundreds and 34.

Honestly, will this ever happen with real money? 2^63 paise are about 92 quadrillion rupees, so hardly. But a limit that's crossed *silently* is the worst
kind, and here safety costs one line. Without that line, two of the five tests in `test_questions.py` fail.

The same worry has a second half, at the reader's end. JSON knows only "a number", and many programs read it as a floating-point
number, which is exact only up to 2^53. In JavaScript, `JSON.parse("9007199254740993")` gives 9007199254740992. One paisa is gone, and nobody was told. That's
why money leaves our API as text: `"moved": "6000"`.

## The one in the middle

"How large is a typical transfer?" The average is a bad answer. Nine transfers of ₹10 and one of ₹10,000 have an average of ₹1,009, and
nobody ever sent that. The **median** is the one in the middle, if you sort them all: ₹10. The **90th percentile** is the smallest amount that at least 90 percent
don't exceed.

> [!IMPORTANT]
> **Pause and predict**
>
> For the median of a whole day, could we keep the median of each hour, and take the median of those?

No. Take one hour with the amounts 1, 2 and 900, and another with 3, 4, 5, 6 and 7. The medians are 2 and 5. The median of all eight is 4, and you
can't get to it from 2 and 5. Sums can be put together from smaller sums. Percentiles can't. You need all the amounts, and that's one more
reason to keep events instead of totals.

```python
{{#include ../../../analytics/analytics/questions.py:sizes}}
```

Three details are worth a look:

- **`partition` instead of `sort`.** We need five places of the sorted list, not the whole list. `partition` puts the right numbers into these places, and
  doesn't care about the order in between. That's less work.
- **`-(-count * percent // 100)`** rounds up, with whole numbers only. `//` rounds down, so we go through the negative numbers and back. Why not `ceil(count * 0.9)`? Because 0.9 isn't
  exactly 0.9 in a computer. For our three percentages, I tried all counts up to 3 million, and it would have worked. For the 7th percentile, it goes wrong at 100
  amounts: `100 * 0.07` is 7.000000000000001, and rounded up, that's 8. Somebody will add a fourth percentage one day.
- **Always an amount that occurred.** For 1, 2, 3, 4, some define the median as 2.5. We say 2, like PostgreSQL's `percentile_disc`.

Holding all amounts in memory has a price, 8 bytes for each. So `sizes` refuses more than 20 million transfers with `422`, and asks for a shorter time.

## Whose day?

"How much moved today?" sounds harmless. In India, the clocks are 5:30 ahead of UTC. So 25 December begins there at 18:30 UTC on the 24th.

> [!TIP]
> **Try it**
>
> With `$today` from [the first chapter](question.md), which reaches from your own midnight to the next, ask for days, once without and once with a time zone (take
> your own):
>
> ```powershell
> (Invoke-RestMethod "$analytics/flow?$today&step=day").result | Format-Table
> (Invoke-RestMethod "$analytics/flow?$today&step=day&tz=Asia/Kolkata").result | Format-Table
> ```
>
> Mine said:
>
> ```text
> start                     transfers moved deposits deposited
> -----                     --------- ----- -------- ---------
> 2026-12-24T18:30:00+00:00         0 0            0 0
> 2026-12-25T00:00:00+00:00        17 1150         1 100000
>
> start                     transfers moved deposits deposited
> -----                     --------- ----- -------- ---------
> 2026-12-25T00:00:00+05:30        17 1150         1 100000
> ```
>
> For UTC, my day is two pieces of two days. For India, it's one. (If you live in a zone that's at UTC now, both look the same.)

And days don't all have 24 hours. In New York, clocks go back in autumn, and that day has 25. The hour from 1 to 2 comes twice. So we can't calculate "start plus
24 hours". We have to look at the clock on the wall:

```python
{{#include ../../../analytics/analytics/windows.py:edges}}
```

`window` says what somebody in that zone would read: the date, or the hour *together with the difference to UTC*, which tells the two hours from 1 to 2
apart. Then we walk along in steps of 15 minutes, and each time the answer changes, a new window begins.

Isn't that wasteful? A formula would be quicker, and it would have to know that Kathmandu is 5:45 ahead, that Lord Howe Island moves its clocks by
only half an hour, and that Cairo changes at midnight, so that a day there can begin at 1. The walk knows none of that, and gets all of them right. The test
compares it with an even simpler walk, minute by minute.

History has a surprise too. Until 1972, Liberia's clocks were 44 minutes *and 30 seconds* behind UTC. Python knows that. But times on the internet
are written with hours and minutes only, so `-00:44:30` would be something that other programs can't read. For such times, `show_time` falls back to UTC. No
ledger of ours was there in 1971. But somebody can *ask* about 1971, and should get an answer that can be read.

## Strict about what comes in

What should happen with `?setp=day`? Many APIs ignore what they don't know. Then the answer has steps of another length, or an odd
error, and somebody looks for the mistake in their chart. We say what's wrong:

```python
{{#include ../../../analytics/analytics/api.py:parameters}}
```

Look at `read_time` and `read_zone`. Python has a function that reads times, and one that opens time zones. Why don't we just use them, and
catch the errors? Because they don't always complain. All of these I tried with Python 3.13 on Windows:

| We give Python | and get |
|---|---|
| the time `2026-12-25T10:00:00+05:99` | `+06:39`: 99 minutes are one hour and 39, so that's what it takes |
| the time `2026-12-25T10:00:00.1234567Z` | `.123456`: the seventh digit is cut off |
| the time `2026-W52-5T10:00:00Z` | 25 December: the Friday of week 52. Correct, but did you mean it? |
| the zone `"Asia/Kolkata "`, with a space at the end | India's time, under a name that doesn't exist |

The last one isn't Python's idea. `ZoneInfo` opens a file with the name that it's given, and Windows ignores spaces and dots at the end of a file's name. On Linux,
you'd expect an error for the same request. An API should mean the same on every machine. And it's a good habit not to let a stranger's text become a file name. So `read_zone` only
accepts names from the list of all zones, and only then opens one.

A `+` in an address needs care as well. There, it means a space. So `from=2026-12-25T00:00:00+05:30` arrives as `…00:00 05:30`. We can't
repair that safely, but the error can say it: "write a + in an address as %2B".

> [!WARNING]
> **Common mistake: "the library checks that"**
>
> A library is made to accept as much as it can. Your API has to decide what it *promises* to accept. Everything that you let through today, somebody relies
> on tomorrow. It's easy to allow more later, and hard to allow less.

## Four at once

A question about a month keeps one processor core busy, and `sizes` holds a lot of memory. What if fifty people ask at once?

```python
{{#include ../../../analytics/analytics/api.py:ask}}
```

There are four **places**. The fifth question isn't put into a line. It gets `503` at once, with "try again shortly". In a line, it would wait while its sender
gives up and asks again, and then we'd calculate answers for nobody.

The work itself runs in a thread, by `to_thread`, because a calculation in the [event loop](../rag/asyncio.md) would stop
everybody else, even the health check.

> [!IMPORTANT]
> **Pause and predict**
>
> Somebody asks for a month, and closes the browser after a second. Our web framework, aiohttp, has an option, `handler_cancellation`, that stops the work on a
> request when its client hangs up. That sounds good. Should we switch it on?

No. It stops the *waiting*, not the *thread*. Python can't stop a thread from outside. So the `async with places` block would end, and the place would be free, while
the thread goes on calculating. An impatient person who presses "reload" twenty times would get twenty threads' worth of work out of four places. That's exactly
what the places should prevent. So the option stays off, and this test holds on to it:

```python
{{#include ../../../analytics/tests/test_api.py:four_places}}
```

I switched the option on in a copy. The test failed: the question after four hang-ups got its answer, `200`, instead of `503`, although all four threads were
still at work.

The price is that a place stays taken for somebody who's gone. But never for long, since each question has its [10 seconds](numpy.md).

> [!NOTE]
> **What could be different**
>
> - **Estimated percentiles.** Clever summaries, such as the *t-digest*, are small and *can* be put together. They're a little wrong, and for the speed of web pages nobody minds.
>   For money, we prefer the exact number and a limit.
> - **SQL.** With a query language, people could ask what we didn't think of. With our three questions, we know what each one costs, and nobody can write one that
>   takes an hour.
> - **Remembering answers.** The same `version` always gives the same numbers, so an answer could be kept and reused. We haven't needed it.

## Exercises

1. Copy the folder `analytics` to `analytics-copy`, next to it, without `.venv`. In the copy, let `total` return `int(amounts.sum())`. In that folder, run
   `..\analytics\.venv\Scripts\python -m unittest tests.test_questions`. Is an error raised anywhere, or are there just other numbers?
2. Ask for 1 November 2026 in New York, once with `step=day` and once with `step=hour`, and count the windows. What do the starts of the first four hours look like?

   ```powershell
   $ny = "currency=INR&from=2026-11-01T04:00:00Z&to=2026-11-02T05:00:00Z&tz=America/New_York"
   foreach ($step in "day", "hour") { (Invoke-RestMethod "$analytics/flow?$ny&step=$step").result.Count }
   (Invoke-RestMethod "$analytics/flow?$ny&step=hour").result[0..3].start
   ```
3. Your boss wants the 95th percentile for each day of the last year, on one page. `sizes` gives one answer for one range. How would you do it, and which shortcut would be
   wrong?

<details>
<summary>Solution</summary>

1. No error anywhere. `test_sums_beyond_64_bits` says `9223372036854775803 != 46116860184273879035`, and the comparison with plain Python fails for those random rows that have very
   large amounts. If the tests only used everyday amounts, they'd pass.
2. 1 and 25. The starts are `00:00:00-04:00`, `01:00:00-04:00`, `01:00:00-05:00` and `02:00:00-05:00`. One o'clock comes twice, and only the difference to UTC tells them
   apart.
3. Ask once for each day, one after the other, and keep the results somewhere, since old days hardly change. (`sizes` would also have to learn the 95th
   percentile.) The wrong shortcut: calculate it per hour, and average those. The number would look fine, and mean nothing.

</details>

Each piece has now been tested by itself. But in real life, things break together. So in [the last chapter](everything.md) of this part, we
break them together.
