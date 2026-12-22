# Both at Once

> **Source:** `rag/rag/search.py`, `rag/tests/test_search.py` · **You'll learn:** how to combine two lists of results whose scores can't be
> compared, a formula you can compute by hand, and when the combination is worse than one of its halves.

You have two ways of searching, and each finds things that the other can't. By words, `40P01` is easy, and "stop a car" is hopeless. By
meaning, it's the other way round. Why choose? Ask both, and make one list out of two.

The question is how.

## Why not add the scores?

Each hit has a score. A passage that's in both lists could get the sum of both.

> [!IMPORTANT]
> **Pause and predict**
>
> For the 52 questions of the test set, the best score by words was between 0.3 and 4.1. The best score by meaning was between 0.32 and
> 0.75. If you add them, which search decides?

The one by words, nearly always. Its scores differ by whole points, and a cosine can't make up for that. I tried it: in 37 of the 52
questions, the winner of the sum was simply the winner by words. The sums put the right passage among the first five for 32 questions, no
more than the search by meaning did alone.

You could shrink one of the two until they look alike. But by how much? The scores by words have no upper end, and they grow with the length
of the question and of the passage. A factor that suits one question is wrong for the next.

## Ranks instead of scores

What *can* be compared is the place in the list. First is first, in any list. **Reciprocal rank fusion** uses only that. In each list, a
passage gets

```text
1 / (60 + rank)
```

points, where the rank is 1 for the first, 2 for the second, and so on. *Reciprocal* just means "one divided by". A passage in both lists
gets both. The highest sum wins.

Let's do one by hand. Two lists, best first:

| Rank | By words | By meaning | Points |
|---|---|---|---|
| 1 | A | E | 1/61 = 0.01639 |
| 2 | B | B | 1/62 = 0.01613 |
| 3 | C | F | 1/63 = 0.01587 |
| 4 | D | A | 1/64 = 0.01562 |

> [!IMPORTANT]
> **Pause and predict**
>
> Who wins: A, first in one list and last in the other, or B, second in both?

- A: 1/61 + 1/64 = 0.03202
- B: 1/62 + 1/62 = **0.03226**
- E: 0.01639
- C and F: 0.01587 each
- D: 0.01562

B wins, by very little. And everybody who's in both lists is far ahead of everybody who's in only one. That's the character of this formula:
**two opinions that agree beat one that's enthusiastic.**

Here it is as code, and the small loop does just what you did:

```python
{{#include ../../../rag/rag/search.py:fuse}}
```

Why 60? It decides how much the first places count. With 0 instead of 60, first place gets 1 point and second place half a point, and A
would beat B with 1.25 to 1. With 60, the first few places are worth nearly the same, and being in both lists matters most. The number comes
from the paper that introduced the method, and most people keep it. So did we. We didn't try others, because we'd have picked the one that
suits our 52 questions.

## Ties

C and F have exactly the same sum. That isn't rare: whenever two passages have the same rank, each in one list, they tie. So who comes
first?

If the code doesn't say, the order depends on accidents, such as which list was looked at first. Then the same question can get different
passages after a harmless change, and you'd hunt for a bug that isn't there. `fuse` says it: with equal sums, the lower id wins. There's no
deeper reason for the lower one. It only has to be the same every time.

## Look further down

```python
{{#include ../../../rag/rag/search.py:both}}
```

We want 5 passages in the end, but each search is asked for 20, the **candidates**. Here's why, with a question from the test set: *"When
several copies of a consumer share the work, how does each one figure out which slices of the stream are its own, without anybody sending a
list?"*

The right passage, *Dealing the cards* in the chapter on reader groups, was 9th by words, and 9th by meaning. Neither search alone shows it
among the first five. Together:

```text
1/69 + 1/69 = 0.0290        the right passage
1/61        = 0.0164        a passage that's first in one list, and not in the other
```

It came second. If each search had only handed over its best five, the fusion would never have heard of it.

`asyncio.gather` runs both searches at the same time. While Postgres looks for words, the model can compute its numbers.

## Did it help?

The numbers, on my laptop (Intel Core Ultra 9 185H, Windows 11). The next chapter explains how they were measured; for now, "found" means
that the right passage was among the first five:

| | Found, of 52 |
|---|---|
| By words | 23 |
| By meaning | 32 |
| **Both** | **36** |

Look at the questions one by one, and it's more interesting:

- **Nothing that the words found was lost.** Every one of those 23 is still there, and 13 more.
- **Against meaning alone, 8 were gained and 4 lost.** One of the lost ones asks: *"Why isn't it safe to check for an idempotency key, move
  the money, and then save the key afterwards?"* By meaning, the right passage was 5th. By words, it was only 18th. Five passages with
  better support from both lists went ahead, and it came 6th.
- **Twelve were found by nobody.** For four of them, neither search had the right passage even among its 20 candidates, and then no
  combination can help. For the other eight, it was there, but too far down: at best, it came 7th.

So it's better in total, and it isn't better for everything. Against meaning alone, most of the gain is in questions that use other words
than the book: 9 of 18 instead of 6. For the 15 questions about **exact names**, though, meaning alone and both found 10 each, and meaning
alone ranked them slightly higher (0.49 against 0.45, on the scale of the next chapter). Is that a surprise? Shouldn't names be the strong
point of a search by words?

For a bare `40P01`, they are. But people ask *"What Postgres error code does the ledger see when Postgres breaks a deadlock between two
transfers?"*. They don't know the name; it's the *answer*. The question is an ordinary sentence, full of ordinary words.

## A bad list pulls a good one down

The fusion trusts both lists equally. That's its strength, since there's nothing to tune, and its weakness.

At one point, we cut the book into passages of 150 words instead of 300. Then:

| Passages of 150 words | Found, of 52 |
|---|---|
| By words | 14 |
| By meaning | 32 |
| Both | 26 |

The search by meaning did as well as before. The search by words got much worse, and it pulled the combination down with it, to six
questions *below* meaning alone.

> [!WARNING]
> **Common mistake: "more signals are always better"**
>
> It's easy to add a third list to a fusion, and a fourth. Each one votes, the poor ones too. Measure every list alone, and the combination
> against the best of them. If the combination doesn't win, leave it out.

> [!NOTE]
> **What could be different**
>
> - **Weights.** The better list could count twice. That's another number to choose, and you need enough questions to choose it honestly.
> - **A reranker.** A second, slower model reads the question together with each of the candidates, and sorts them again. It often helps a
>   lot, and costs time for every question. It can only sort what the first search has found.
> - **Asking only one.** If a question looks like a name (`40P01`, `max_bytes`), use words, otherwise meaning. Our API lets the caller
>   choose with `mode`, but nobody guesses for them.

> [!TIP]
> **Try it**
>
> Check the example with the real code. In the `rag` folder, start `.venv\Scripts\python`:
>
> ```python
> from rag.search import Hit, fuse
> def h(name): return Hit(name, "", "", "", "", 0.0)
>
> words = [h(n) for n in "ABCD"]
> meaning = [h(n) for n in "EBFA"]
> [(x.passage_id, round(x.score, 5)) for x in fuse([words, meaning], 6)]
> ```
>
> Then add `c=0` to the call, and watch A overtake B.

## Exercises

1. Passage X is 1st by words, and 15th by meaning. Passage Y is 8th in both. Which one wins? Compute it by hand first.
2. In a copy of the `rag` folder, make `fuse` add scores instead of ranks: replace `1 / (c + rank)` with `hit.score`. Which test fails, and
   how is it built to notice?
3. Suppose `CANDIDATES` were 5. Which questions could the combination still find, and which not?

<details>
<summary><b>Solution hints</b></summary>

1. X: 1/61 + 1/75 = 0.02973. Y: 1/68 + 1/68 = 0.02941. X wins, narrowly. A first place is still worth something.
2. `test_ranks_not_scores`: *Lists differ: [1, 2, 3] != [2, 1, 3]*. Passage 1 has a huge score in one list, and passage 2 is second in both.
   Ranks prefer 2, and scores prefer 1. (It's in `tests.test_search`, which needs `TEST_DATABASE_URL` for its other tests.)
3. At most those whose right passage is among the first five of at least one list. The question about consumers, 9th and 9th, would be lost
   for certain.

</details>
