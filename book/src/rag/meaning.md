# Finding by Meaning

> **Source:** `rag/rag/embed.py`, `rag/rag/search.py`, `rag/tests/test_embed.py` · **You'll learn:** what an embedding is, how to compare
> two texts with numbers, how a model turns text into those numbers, and how 38 percent of our text stayed invisible while every test
> passed.

*"How do I stop a car?"* and *"To brake a vehicle safely, press the pedal gently."* The last chapter's search sees nothing in common. You
see at once that they belong together. This chapter gives the program some of that.

## Numbers for a text

An **embedding** is a list of numbers that stands for a text. The numbers come from a **model**: a program whose behaviour was not written
by hand, but learned from a very large number of texts. It learned to give texts that mean similar things similar numbers.

Think of a map. Two numbers say where a town is, and nearby towns have similar numbers. An embedding is a place on a map too, only that ours
has 384 numbers instead of two. You can't draw that map, but you can still measure on it. And no single number means anything you could
name, such as "is about cars". Only the comparison counts.

## How close are two texts?

Seen from the centre of the map, each text lies in some direction. We compare the directions: the measure is the **cosine** of the angle
between them. It's 1 for the same direction, 0 for directions that have nothing to do with each other, and −1 for opposite ones.

Here's what our model says. I measured these:

| Text 1 | Text 2 | Cosine |
|---|---|---|
| How do I stop a car? | To brake a vehicle safely, press the pedal gently. | 0.53 |
| How do I stop a car? | The bank stores every payment twice. | 0.03 |

No word in common, and still 0.53. That's the thing that a search by words can't do.

> [!IMPORTANT]
> **Pause and predict**
>
> What about *"How do I stop a car?"* and *"How do I start a car?"* Closer than the brakes, or further away?

Closer: 0.62. They mean opposite things, but they're *about* the same thing, and that's mostly what the numbers catch. It gets worse: *"A
transfer locks both accounts."* and *"A transfer doesn't lock both accounts."* give 0.90. A search by meaning finds passages on your
subject. Whether they say yes or no is for the reader of the passage to find out.

The formula for the cosine divides by the lengths of both lists. We do that division once, when we make the numbers:

```python
{{#include ../../../rag/rag/embed.py:normalise}}
```

Now every row has length 1, and what's left of the formula is a **dot product**: multiply the first numbers with each other, then the second
ones, and so on, and add everything up. That's the operation that computers do fastest.

## From text to numbers

Our model is `all-MiniLM-L6-v2`. It's small, free, and runs on a laptop's processor. It comes as an **ONNX** file, a format for models that
many programs can run, and we run it with a library called `onnxruntime`. The steps:

1. **Tokens.** The model doesn't read letters or words. A **tokenizer** cuts the text into pieces that the model knows, called **tokens**,
   and gives each its number. Common words are one token. Rare ones are cut up: `postTransfer` becomes `post`, `##tra`, `##ns`, `##fer`.
   Around every text come two marks, `[CLS]` and `[SEP]`.
2. **The model** gives 384 numbers *for each token*, and they depend on the other tokens around it.
3. **The mean.** We want one row for the whole text. So we add up the rows of all its tokens, and divide by how many there were.
4. **Length 1**, as above.

```python
{{#include ../../../rag/rag/embed.py:embed}}
```

Many texts go in together, as one matrix, because that's quicker: 17.1 to 18.6 ms per passage in batches of 32, against 26.1 to 28.2 ms one
at a time. (Three rounds with 200 passages, cut at 256 tokens; Intel Core Ultra 9 185H laptop, Windows 11; other programs may have been
running.) A matrix has rows of equal length, so shorter texts are filled up with zeros. The `mask` remembers which tokens are real. Forget
it in step 3, and a short text gets different numbers depending on which texts happened to be beside it. A test compares a batch with one at
a time.

What are the `pieces`? They're the repair of a mistake that's worth a section of its own.

## 38 percent, never seen

The model can read only 256 tokens at once. The first version of `embed` knew that, and cut every longer text there. There was even a test
for it, `test_long_text_is_cut`: it gave the model 2,000 words, and checked that a row of 384 numbers came back. It passed.

> [!IMPORTANT]
> **Pause and predict**
>
> Our passages have at most 300 *words*, except for long blocks of code. The model reads at most 256 *tokens*. What happens to a passage
> with 300 words?

A token is often less than a word, so its end was thrown away. How bad was it? When we finally counted, on the 553 passages of the book:

- The median passage had 303 tokens. The longest, a block of code, had 2,016.
- 57 percent were longer than 256 tokens.
- **38 percent of all tokens were never seen by the model.**

An answer in the second half of a passage couldn't be found by meaning. And nothing complained. No error, no warning, and the search worked
well enough: 30 of 52 questions. The first half of a passage often gives its subject away.

Look at that test again. It didn't miss the problem. It had written it down *as what we wanted*. "Doesn't crash" was tested; "loses more
than a third of the text" was not a question that anybody had asked.

> [!WARNING]
> **Common mistake: a limit that cuts quietly**
>
> Many embedding libraries and services cut long texts without a word. Before you trust one, count the tokens of your real texts, and
> compare them with the model's limit. It takes ten lines. And when a test says "too long is cut", ask who told the user.

The repair is in the listing above. A long text becomes several pieces of at most 254 tokens, plus the two marks that each needs. The model
reads them all, and the mean goes over all tokens of the text, whichever piece they were in. The new test asks the right question:

```python
{{#include ../../../rag/tests/test_embed.py:long_text}}
```

The text starts with a lot about balancing load, and the passwords come at the end. With the old code, the question scored 0.152 with the
ending and 0.152 without it. The ending really didn't exist. Now it's 0.479 against 0.153.

It isn't perfect. A mean over a long text is a mix of everything in it, and one good sentence among many others is diluted. On the test set,
the repair brought 30 of 52 questions up to 32. [How Do You Know?](measuring.md) looks at what that's worth.

## The same model, every time

The model isn't in the repository. `python -m rag model download` fetches it. But "the model from that web page" isn't a fixed thing:
somebody can upload a new version tomorrow. Then your new passages would have numbers from another map than your old ones, and the
comparison would mean nothing. So the address names one commit, and we know the **checksum** of each file, a fingerprint of its bytes:

```python
{{#include ../../../rag/rag/embed.py:pinned}}
```

```python
{{#include ../../../rag/rag/embed.py:download}}
```

If one byte is different, the SHA-256 is different, and the file is refused. It's also written under another name first and renamed only
when it's complete, the trick that you know from [What "Saved" Means](../broker/saved.md). A download that breaks halfway never leaves half
a model that looks like a whole one.

## The nearest ones

The question gets its numbers from the same model. Then we compare it with every passage:

```python
{{#include ../../../rag/rag/search.py:nearest}}
```

That's all. `self.vectors @ vector` is one dot product per passage, and `argsort` sorts them. No index, no special database. Isn't that
slow? I measured this comparison on the same laptop, with random numbers in place of real passages, 20 times each (other programs were
running):

| Passages | Median | Fastest to slowest | Memory |
|---|---|---|---|
| 553, as many as in our book | 0.04 ms | 0.04 to 0.16 ms | 0.8 MB |
| 100,000 | 22 ms | 16 to 47 ms | 154 MB |
| 1,000,000 | 178 ms | 166 to 211 ms | 1,536 MB |

For our book it's nothing. For a million passages, it's nearly a fifth of a second *per question*, and over a gigabyte in each process.
That's when you'd want an index such as **HNSW**. It connects each passage with some near ones, like towns by roads, and walks from one to
the next towards the question. It looks at only a small part of the passages. The price: it can miss one that a full comparison would find.

## Keeping up with the documents

The numbers are saved in Postgres, and `serve` holds a copy in memory. That's a cache, and you know the question from [Part
IV](../cache/forgetting.md): how does it notice a change? Before each search by meaning, it asks:

```python
{{#include ../../../rag/rag/search.py:refresh}}
```

A **version** is computed from the ids of all ready documents, in `ready_version`. If it's the same as last time, nothing has changed, and
we're done. That's
enough, because a ready document never changes: a new text is a new document. Only the *set* can change, and that's what the version
describes.

Three details. The version is read *before* the passages, so a document that arrives in between is loaded now or the next time, and never
missed. The **lock** lets one question do the loading while the others wait for it. And the assignments at the end have no `await` between them. No other coroutine can run in the middle, as you know from [Python,
Asynchronously](asyncio.md), so no question sees new ids with old numbers.

> [!WARNING]
> **Common mistake: measuring the clever part only**
>
> The first version of `refresh` loaded *every* passage again after each new document, and every waiting question did so for itself. With
> our small book, nobody noticed. The reviewer tried 20,000 passages: one search took 32 seconds after a change, and eight at once took 212.
> We had measured the comparison, which takes milliseconds, and never the loading.

Now only the passages of new documents are loaded, once. And they come in the form in which Postgres sends them, which `numpy` can read
directly. Turning millions of numbers into Python objects first was the slow part. On my laptop, the first load of 20,000 passages takes
1.1 to 1.3 seconds, and eight searches right after a new document 0.12 to 0.20 seconds together.

> [!NOTE]
> **What could be different**
>
> - **pgvector** is an extension that teaches Postgres to store and compare embeddings, with HNSW built in. Then `serve` needs no copy of
>   its own. But it has to be installed on the database server first.
> - **A larger model** reads more tokens at once and often finds better. It also takes longer for every passage, and changing the model
>   means computing all numbers again.
> - **One row per piece.** We mix the pieces of a passage into one row. You could keep a row for each, and count the best one. Nothing would
>   be diluted, and the index would be larger.

> [!TIP]
> **Try it**
>
> In the `rag` folder, start `.venv\Scripts\python`, and compare your own sentences:
>
> ```python
> from pathlib import Path
> from rag.embed import OnnxEmbedder
> model = OnnxEmbedder(Path("models"))
> v = model.embed(["How do I stop a car?", "To brake a vehicle safely, press the pedal gently.", "The bank stores every payment twice."])
> v @ v.T
> ```
>
> You get each sentence compared with each: ones from corner to corner, give or take the last digit, and the numbers of the table beside
> them.

## Exercises

1. Find two sentences that mean the same to you and get less than 0.4. What do they have in common?
2. In a copy of the whole `rag` folder, bring the old mistake back: in `embed`, replace `range(0, max(len(body), 1), MAX_TOKENS - 2)` with
   `range(0, 1)`. Run `.venv\Scripts\python -m unittest tests.test_embed`. Which test notices?
3. Why isn't the number of ready documents good enough as a version? Think of a case where it stays the same, although the documents
   changed.

<details>
<summary><b>Solution hints</b></summary>

1. One that I found: *"A transfer locks both accounts."* and *"Both rows are held until the payment is finished."* give 0.34. You know that
   an account is a row, and that "held" means locked, because you've read Part I. A small general model has read much, but not that. Our own
   jargon is where it's weak.
2. Only `test_the_end_of_a_long_text_counts`: *0.15226422 not greater than 0.25226423*. All other tests pass, as they did for the first
   version.
3. One document is deleted and another becomes ready: the count is the same, and the index would go on searching the deleted one and never
   find the new one. `test_the_index_sees_a_swap` does exactly that. I tried the count in a copy, and that test failed.

</details>
