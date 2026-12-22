# How Do You Know?

> **Source:** `rag/rag/evals.py`, `rag/evals/questions.json`, `rag/tests/test_evals.py` · **You'll learn:** how to measure a search, what
> recall and MRR are, what 52 questions can tell you and what they can't, and how easily you fool yourself while you improve something.

Try our search with a question of your own. It will probably find something sensible, and you'll think: it works.

Then you change something. Shorter passages, another model. You try three questions, and they look good too. Is it better now? You have no
idea. With a search, nothing crashes when it gets worse. You just get slightly poorer passages, and then slightly poorer answers, and nobody
can say since when.

This chapter is the most important one of this part. The others show how to build a search. This one shows how to find out whether it's any
good.

## A test set

We need questions whose right answer is known *before* we search: a **test set**. The documents are Parts I to V of this book, as they were
at one commit. Here's one of the questions, from `rag/evals/questions.json`:

```json
{"id": "q46", "question": "Why can't I raise an event stream's shard count from 4 to 5 later on?",
 "kind": "other-words", "chapter": "broker/partitions.md",
 "quote": "A reader that's quicker in partition 4 now sees the newest event of `account-1` before the older ones."}
```

There are 62 of them, of four **kinds**:

| Kind | How many | What it tests |
|---|---|---|
| `same-words` | 19 | the question uses the book's own words |
| `other-words` | 18 | it means something in the book, but says it differently: *shard count* for *partitions* |
| `exact-term` | 15 | the answer is a name, a code or an exact term, such as `40P01` |
| `unanswerable` | 10 | the book doesn't say: *"How do I configure CORS …?"* |

Two decisions make this set worth something.

**It was written from the book alone, before any search had run**, and committed first. If you write questions while you try out the search,
you'll drop the ones that look "unfair", without meaning to, and what's left is a set of questions that your search is good at. The history
in Git shows the order: first the questions, then the search. Nobody has changed them since.

**The answer is a quote, not a passage number.** We could have written "the answer is in passage 212". Then we change how documents are cut,
and passage 212 is something else, and all 52 labels must be made again. A quote stays right. A passage counts as found if it contains the
quote:

```python
{{#include ../../../rag/rag/evals.py:contains}}
```

This is strict. Another passage may answer the question just as well in other words, and it counts as a miss. So the numbers below are a bit
lower than what a reader would say. For comparing two versions of the search, that matters little, as long as both are measured in the same
way.

## Two numbers

For each question, we note the **rank** of the first passage with the quote: 1 if it's first, 2 if it's second, and none if it isn't among
the first five. Say that five questions gave: 1, none, 2, 1, 4.

**Recall@5** is the share of questions whose passage was among the first five: 4 of 5, so 0.80. That's what the language model cares about.
It gets five passages, and either the answer is among them or it isn't.

**MRR**, the *mean reciprocal rank*, also asks how high it was. Each question gives 1/rank, or 0 if nothing was found, and we take the mean:

```text
(1/1 + 0 + 1/2 + 1/1 + 1/4) / 5 = 2.75 / 5 = 0.55
```

```python
{{#include ../../../rag/rag/evals.py:recall_and_mrr}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Search A gives the ranks 1, 1, none, none. Search B gives 2, 3, 4, 5. Which has the better recall, and which the better MRR? Which would
> you want?

A has recall 0.50 and MRR 0.50. B has recall 1.00 and MRR 0.32. They disagree, so it depends on what you do with the results. A person who
looks only at the first line wants A. A model that reads all five passages wants B. For us, recall comes first.

## The results

> [!TIP]
> **Try it**
>
> In the `rag` folder, with `DATABASE_URL` set as in [the first chapter](asking.md):
>
> ```powershell
> .venv\Scripts\python -m rag eval
> ```
>
> It reads the book in, into a schema of its own that it deletes afterwards, and asks every question in every mode. Your own documents
> aren't touched. It took 34 seconds here. It fetches the old state of the book from Git, so you need a real clone with its history. In a
> ZIP download, or a clone made with `--depth 1`, the commit is missing, and the command fails.

This is what it printed on my laptop (Intel Core Ultra 9 185H, Windows 11):

```text
mode       kind            n  recall@5    MRR
words      same-words     19      0.63   0.54
words      other-words    18      0.22   0.15
words      exact-term     15      0.47   0.25
words      all            52      0.44   0.32
words      unanswerable   10  best score: mean 1.2000, max 2.6000
meaning    same-words     19      0.84   0.66
meaning    other-words    18      0.33   0.22
meaning    exact-term     15      0.67   0.49
meaning    all            52      0.62   0.46
meaning    unanswerable   10  best score: mean 0.4219, max 0.5579
both       same-words     19      0.89   0.77
both       other-words    18      0.50   0.32
both       exact-term     15      0.67   0.45
both       all            52      0.69   0.52
both       unanswerable   10  best score: mean 0.0294, max 0.0325
every-word same-words     19      0.05   0.05
every-word other-words    18      0.00   0.00
every-word exact-term     15      0.00   0.00
every-word all            52      0.02   0.02
every-word unanswerable   10  nothing found
```

The same as counts, which are easier to feel:

| Found, of | words | meaning | both |
|---|---|---|---|
| same words, 19 | 12 | 16 | **17** |
| other words, 18 | 4 | 6 | **9** |
| exact terms, 15 | 7 | **10** | **10** |
| all, 52 | 23 | 32 | **36** |

There's no randomness in it: run it again, and you get the same numbers. `both` is the best, and still misses 16 of 52. With questions in
other words, it finds only half. If the right passage isn't among the five, even the best language model can't answer from it. That's why
this comes before any prompt.

The unanswerable questions have no right passage, so we only note the best score they got. The idea was to find a line: below it, the book
doesn't say. There is no such line. By meaning, an unanswerable question got up to 0.56, while passages that really had the answer scored as
low as 0.32. Saying "I don't know" is left to the language model, in [Writing the Answer](answering.md).

## Three measurements, and a promise

Now the story behind those numbers. There were three measurements:

| | words | meaning | both |
|---|---|---|---|
| 1. 300 words, the model reads only the first 256 tokens | 23 (0.32) | 30 (0.46) | 33 (0.48) |
| 2. 300 words, long passages read in pieces | 23 (0.32) | 32 (0.46) | **36 (0.52)** |
| 3. 150 words (with an overlap of 20 instead of 40), long passages read in pieces | 14 (0.15) | 32 (0.43) | 26 (0.34) |

*Found of 52, and MRR in brackets.*

The first one came out, and it looked fine. A sensible table, the combination ahead. It hid that [38 percent of the text was never
read](meaning.md). A test set tells you *that* a search finds 30 of 52. It doesn't tell you why it misses the others. For that, you must
look at the data.

There were two ways to repair it: read long passages in pieces, or make passages short enough for the model. With at most 150 words, the
median passage has 178 tokens instead of 303, and only 19 percent are too long, instead of 57. And I had promised to keep 150 words.

There's a good reason for such a promise. If you decide only after you've seen the numbers, you pick the winner of *this test*, and part of
the reason it won is luck.

Then the numbers came: 26 instead of 36. The search by words had collapsed. Later, I looked for the reason, and I think it's this. Blocks of
code stay in one piece, even long ones, and [our word search counts matches](words.md). Next to short passages, a long block of code has
many more words, and so more matches. At 300 words, such an oversized block took first place for 13 of the 52 questions. At 150 words, for
36.

So I took the promise back, and we kept 300 words.

Was that right? I think so: it would be silly to ship the clearly worse one out of principle. But it has a price, and you should know it.
**The length was now chosen by looking at the test set.** So its 36 of 52 isn't quite an independent measurement any more. It may flatter us
a little. The honest way is to say so, and here it is said.

## What 52 questions can tell

> [!IMPORTANT]
> **Pause and predict**
>
> Reading passages to the end brought `both` from 33 to 36. Does that prove that the repair makes the search better?

No. Look at the single questions: 4 were gained, and 1 was lost. Most of the 52 didn't change at all, so only those 5 say anything.

Imagine that the repair did nothing, and each change was a coin toss: better or worse. Five tosses that end 4 to 1, or even more one-sided,
in either direction, happen in 38 of 100 tries. That's what chance looks like.

Do the same with the other comparisons:

| | Gained | Lost | By chance alone, this one-sided or more |
|---|---|---|---|
| `both`: long passages read to the end | 4 | 1 | 38 in 100 |
| `both` instead of `meaning` | 8 | 4 | 39 in 100 |
| `both`: 150 words instead of 300 | 3 | 13 | 2 in 100 |
| `both` instead of `words` | 13 | 0 | 2 in 10,000 |

So 52 questions can tell that the combination is better than words alone, and most likely that 150 words are worse for us. They *can't* tell
whether the combination really beats meaning alone, nor whether the repair helped. A difference of two or three questions is noise.

We kept the repair anyway. Not because of the 3 questions, but because a search that can't see 38 percent of the text is wrong, and [a
test](meaning.md) shows directly that the end now counts. A measurement isn't the only kind of reason.

And all this is about *one* book, with one set of questions. For your documents, you need your own. Writing them is dull, and it's the most
useful thing you can do for such a system.

> [!WARNING]
> **Common mistake: tuning on the test**
>
> Change something, run the test, keep it if the number goes up. Repeat twenty times. The number will rise, even if none of the changes is
> any good, because you keep the lucky ones. After that, the test set measures how well you have adapted to the test set.

The way out is a second set. You try things out on a **practice set**, as often as you like. The **test set** is only asked at the end, when
you've decided. For the search, we had only one set, and you've seen the price. When it came to choosing a *prompt*, we were about to make
the same mistake again, and then wrote 16 other questions first: `rag/evals/practice.json`. [Writing the Answer](answering.md) tells how
that went.

> [!NOTE]
> **What could be different**
>
> - **More questions.** The smaller the difference you want to see, the more you need, and it quickly becomes hundreds. Large projects take
>   them from real users: what they searched for, and what they then opened.
> - **Questions written by a language model**, from random passages. Quick, and there can be thousands. But they tend to repeat the words of
>   the passage, and that flatters the search by words. Read a sample before you trust them.
> - **Several right passages per question.** Then a good passage without our quote wouldn't count as a miss. Somebody has to read and judge
>   them all.
> - **Measuring in CI.** The numbers don't vary between runs, so a check could fail when recall drops. Ours doesn't have one, because it
>   would need the model there.

## Exercises

1. Six questions gave the ranks 1, 3, none, 1, 2, 5. Compute recall@5 and MRR by hand. Then check with `recall_and_mrr` from `rag.evals`.
2. Open `rag/evals/results.json`, and look at `ranks` for `words`, `meaning` and `both`. Find a question that none of the three found, read
   it in `questions.json`, and look for its quote in the book. Why is it hard?
3. A friend says: "I tried 30 settings on the test set, and the best one has 38 of 52, better than your 36." What do you answer?

<details>
<summary><b>Solution hints</b></summary>

1. Recall: 5 of 6, 0.83. MRR: (1 + 1/3 + 0 + 1 + 1/2 + 1/5) / 6 = 3.03 / 6 = 0.51.
2. There are twelve: q07, q09, q14, q15, q17, q18, q21, q29, q30, q44, q48 and q51. Take q14: *"A background task went quiet after picking
   up its work. How can the system tell whether it crashed or is just taking its time?"* The book says "from the outside, a slow worker and
   a dead one look exactly the same". *Worker* is never mentioned, and neither is *lease*.
3. That two more questions are noise, and that the best of 30 tries is lucky almost by definition. Ask for a set of questions that none of
   the 30 settings has seen, and compare both on it.

</details>
