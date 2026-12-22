# Finding by Words

> **Source:** `rag/rag/search.py`, `rag/rag/migrations/` · **You'll learn:** how Postgres searches text, what stems and stop words are, why
> our search wants *any* word of a question and not *every* word, and what a search by words can never find.

The documents are in, cut into passages, as [Reading In](reading-in.md) showed. Now somebody asks a question. Which five passages do we give
to the language model?

The oldest answer is to look for passages that contain the words of the question. Postgres can do that by itself. It's called **full-text
search**.

## Words, made comparable

You could compare text letter by letter. But then a search for `account` misses `Accounts`, and a search for `the` finds everything. So
Postgres first turns a text into something easier to compare, a **tsvector**:

```text
select to_tsvector('english', 'It locks both accounts in the order of their ids.');

 'account':4 'id':10 'lock':2 'order':7
```

Three things happened:

- **Small words are gone.** *It*, *both*, *in*, *the*, *of* and *their* are in nearly every English text, so they say nothing about this
  one. They're called **stop words**.
- **Endings are gone.** *locks* became `lock`, and *accounts* became `account`. What's left is a **stem**. The rules know the usual English
  endings, but not the language: `running` and `runs` become `run`, but `ran` stays `ran`, and *university* and *universe* both become
  `univers`.
- **Each stem has its positions.** `'lock':2` says that it was the second word. That's how Postgres can later tell whether two words stand
  next to each other.

The question goes through the same rules, and becomes a **tsquery**: stems, and how to combine them. `&` means *and*, `|` means *or*, `!`
means *not*, and `<->` means *directly followed by*. The operator `@@` asks whether a text matches a query:

```text
select websearch_to_tsquery('english', 'How are the accounts locked?');

 'account' & 'lock'

select to_tsvector('english', 'It locks both accounts') @@ websearch_to_tsquery('english', 'lock an account');

 t
```

`websearch_to_tsquery` reads a question the way people type it into a search engine: quotes make a phrase, and a minus leaves a word out. It
never complains about strange input, which is just what we want for text that strangers type.

## Always up to date, and quick to search

Here's the table of passages again. Look at `words`, and at the last line:

```sql
{{#include ../../../rag/rag/migrations/0001_init.sql:passages}}
```

`words` is a **generated column**. Nobody ever writes to it. Postgres computes it from the heading and the text whenever a row is saved, so
it can't be out of date.

The index is of a new kind. The [indexes of Part I](../api/indexes.md) keep whole values in order. A **GIN index** is like the index at the
back of a book: for each stem, it lists the rows that contain it. To answer `'account' & 'lock'`, Postgres takes two lists and keeps the
rows that are in both.

For our book, by the way, Postgres doesn't use it. I asked with `explain`, and it reads all 553 passages one after the other, because so few
are quicker to read than to look up. When I forbade that (`set enable_seqscan = off`), it used the index. It's there for the day when you
have many more documents.

## Every word, or any word?

> [!IMPORTANT]
> **Pause and predict**
>
> `websearch_to_tsquery` puts `&` between the words: a passage must have *all* of them. Our test set has 52 questions that the book answers,
> in normal sentences. For how many does this rule put the right passage among the first five?

One. One of 52.

Take this question from the test set: *"How big does a segment file get before the broker starts a new one?"* It becomes

```text
'big' & 'segment' & 'file' & 'get' & 'broker' & 'start' & 'new' & 'one'
```

The right passage says "once it's 64 MiB, it starts another". It has no reason to say *big* or *get*. Not a single passage in the book has
all eight, so the answer is an empty list. The rule was made for people who type two or three well-chosen words. A question in a sentence
carries many words that the answer has no reason to repeat.

So our search counts **any** word, and the passages with more matches come first. We decided that before we had seen any result, simply
because of how questions look. Here's how it builds the query:

```python
{{#include ../../../rag/rag/search.py:query}}
```

It cuts the question into parts: phrases in quotes, words with a minus, and all other words. Each part counts once, and only the first 32
(`MAX_TERMS`). Each wanted part becomes a small query, and
`||` joins them with *or*. Each unwanted part is added with `&& !!`: *and not*. So `"skip locked" -workers` still means what you'd expect.
Quotes keep two words together, and the minus still throws out every passage about workers.

Why a limit? Every word costs time for each passage that contains it. A question may have 2,000 characters, and in our first version the worst
one we could think of kept Postgres busy for 6.5 seconds, with this small book. A few people who ask such questions together would use up all
connections, and then nobody can even upload a document. With the limit, it takes 0.6 seconds. And whatever takes longer than 5 seconds
is given up (`SLOW`).

With this rule, the right passage was among the first five for 23 of the 52 questions. Postgres's own rule is still there as the mode
`every-word`, so that you can compare.

## Values, never SQL

There's an `f"…"` with SQL in it, and what goes into it comes from a stranger's question. That should make you nervous.

Look at what is put in. `query` returns two things: a piece of SQL, and a list of values. The SQL is made only of our own fixed text,
repeated once per word, with a `%s` in each place. The words travel separately, as values, like the `$1` in the ledger's queries. Here's
what comes back for a rude question:

```text
>>> query("'); drop table passages; --", False)
("(websearch_to_tsquery('english', %s) || websearch_to_tsquery('english', %s) || …) && !!websearch_to_tsquery('english', %s)",
 ["');", 'drop', 'table', 'passages;', ''])
```

The number of words changes the SQL. The words themselves never do. A test sends this question and ten others like it, and then checks that
the passages are still there.

> [!WARNING]
> **Common mistake: building the tsquery yourself**
>
> It's tempting to join the words with `" | "` and give that to `to_tsquery`. As a value, that's safe from SQL injection. But `to_tsquery`
> has its own grammar, and a question with a lone `&` or `(` in it is a syntax error: your user gets a 500 for a typing mistake. Let
> `websearch_to_tsquery` read everything that people type.

## Which one first?

```python
{{#include ../../../rag/rag/search.py:words_sql}}
```

`ts_rank_cd` gives each passage a score. The *cd* stands for *cover density*: it looks at how close together the words are. You can see it
with two sentences. *It locks both accounts in the order of their ids* scores 0.05 for `'lock' & 'account'`. *A locked door keeps the
accounts department warm, and the office is quiet* has both words too, but further apart, and scores 0.025.

That's with `&`. With `|`, as we use it, a single word is already a match, and I found that the score comes out simpler: each match adds
0.1, wherever it stands. *It locks both accounts* scores 0.2. And *A lock is a lock is a lock* scores 0.3, without any account in it.

So our word search counts matches, repetitions included. Two consequences are worth knowing:

- **Long passages win easily.** More words, more matches.
- **It doesn't know that a rare word is worth more.** One test question is *"Why can't the cache's ring use Go's hash/maphash?"* Of 553
  passages, 292 contain *go*, 61 contain *cache*, and only 2 contain *hash/maphash*. You'd look at those 2. The score doesn't, and the right
  one came 17th.

## What words can't find

The bigger problem is another one. Ask *"how do I stop a car"*, when the passage says *"To brake a vehicle safely, press the pedal gently"*.
They mean the same, and they don't share a single stem. For a search by words, the passage doesn't exist, and no better score will change
that.

People who ask don't know the words of the answer. That's often why they ask. Of the 18 test questions that use other words than the book,
the search by words found 4.

But for an exact name, it's hard to beat. Search for `40P01`, the error code of a deadlock, and it finds two passages, both of them about
deadlocks. The next chapter's search puts the same two on places 20 and 69. It has other strengths.

> [!NOTE]
> **What could be different**
>
> - **BM25** is the ranking that search engines such as Elasticsearch use. It gives rare words more weight, and doesn't let long texts or
>   endless repetition win. That's exactly what we're missing. Postgres doesn't have it built in; there are extensions for it.
> - **A synonym list.** Postgres can be taught that *car* and *vehicle* are the same. Somebody has to write the list, for every subject.
> - **Other languages.** Ours says `'english'` everywhere. German text needs `'german'`: other stop words, other endings.

> [!TIP]
> **Try it**
>
> Open the database, and type any of the `select` lines of this chapter, with your own sentences:
>
> ```powershell
> & "C:\Program Files\PostgreSQL\18\bin\psql.exe" "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_dev"
> ```
>
> They need no tables. Try `select websearch_to_tsquery('english', '"skip locked" -workers');` and find the phrase and the *not*.

## Exercises

1. What will `to_tsvector('english', 'The ledger locks both accounts, and a locked account is locked until the commit.')` give? Write it
   down first, then ask Postgres.
2. Why does the query say `d.state = 'ready'`? Which passages would you find without it?
3. In the `rag` folder, start `.venv\Scripts\python` and look at a query yourself: `from rag.search import query`,
   then `query('accounts "skip locked" -workers', False)`. Then give it `'-workers'` alone. Why does it answer with an empty query, and not with "everything that
   isn't about workers"?

<details>
<summary><b>Solution hints</b></summary>

1. `'account':5,9 'commit':14 'ledger':2 'lock':3,8,11`. *locks* and *locked* have the same stem, so it's there once, with three positions.
   The positions count the stop words too, although they aren't kept.
2. Passages of documents that are still being read in, or whose reading failed. An answer from half a document could leave out the sentence
   that matters.
3. Two wanted parts joined with `||`, and one `&& !!`; the values are `['accounts', '"skip locked"', 'workers']`. With only `-workers`, you
   get `''::tsquery`, which matches nothing. Nearly every passage isn't about workers, and nothing says which ones are better: all would
   have the same score. An honest empty list is better than five random passages.

</details>
