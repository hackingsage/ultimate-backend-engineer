# Keys and Partitions

> **Source:** `broker/server.go`, `broker/config.go`, `broker/server_test.go` · **You'll learn:** topics and partitions, how a key picks its
> partition, order where it matters and only there, why the number of partitions can't change, and what the broker refuses.

One file per kind of event would be simple. Every event goes to its end, and everybody reads from its start. But one file has one writer,
and a reader that wants to share the work with a second reader can't: both would have to read the same file, and agree about who takes which
event. So the broker splits each kind of event into a few files that don't depend on each other.

## Topics and partitions

A **topic** is a name for one kind of event, like `ledger.entries`. A topic is split into **partitions**: separate logs, each with its own
segments, its own writer, and its own offsets that start at 0. The configuration says how many each topic has:

```json
{{#include ../../../broker/dev.json}}
```

On disk, that's four folders, `data/topics/ledger.entries/0` to `3`. Each one is exactly the log that you built in the last four chapters.

So a producer has to answer one question for every event: *which* partition? The broker answers it for the producer, from the event's **key**.
The key is a short text that the producer chooses. The ledger uses the account's id.

```go
{{#include ../../../broker/server.go:partition_of}}
```

`fnv.New32a` is **FNV-1a**, a hash that turns any text into a 32-bit number. It's tiny, fast enough, and above all *the same everywhere*: in
every program, on every machine, in every Go version. You met that rule in [Which Node?](../cache/ring.md): a hash that changes between runs
would send the same account to a different partition after every restart. The remainder `% partitions` then picks a partition.

Spreading is fair. We hashed 100,000 keys from `account-0` to `account-99999` into 4 partitions, and each partition got between 24,999 and
25,001 of them.

## Order per key, and only per key

Within one partition, offsets go up in the order the writer saved the events. So events with the same key are read in the order they were
confirmed. Events with *different* keys may land in different partitions, and then nobody can say which came first: one reader may be ahead in
partition 0 and behind in partition 3.

> [!IMPORTANT]
> **Pause and predict**
>
> The ledger needs the events of one account in order: a reader that applies "balance 50" after "balance 80" has the wrong balance. Does it
> need the events of *two* accounts in order?

No. Each account's balance depends only on its own events. That's why the account is the key: we get order exactly where it matters. Asking
for more, one order for everything, would mean one partition, and one reader at a time.

That's also why more partitions means more readers in parallel. A partition is read by one reader of a group at a time (you'll see why in
[Reader Groups](groups.md)), in order. With four partitions, four readers can work at once, each on its own accounts. A fifth one would wait.

> [!WARNING]
> **Common mistake: one key for everything**
>
> An empty key is a key too. `partitionOf("", 4)` is always 1. A producer that leaves the key out sends all its events to one partition, and
> three readers have nothing to do. The opposite mistake is a new random key for every event: perfectly spread, and no order at all. Choose the
> key by asking "whose events must stay in order?"

## Why the number can't change

> [!IMPORTANT]
> **Pause and predict**
>
> The topic grows, and you'd like 5 partitions instead of 4. How many keys go to a different partition?

We counted, with the same 100,000 keys: **80%** of them move from 4 to 5. From 4 to 3, 75% move. And from 4 to 8, exactly half, because a
number's remainder when divided by 8 is either its remainder by 4, or that plus 4.

Moving is the problem. Suppose `account-1` had two events in partition 2, and after the change its next event goes to partition 4. A reader
that's quicker in partition 4 now sees the newest event of `account-1` before the older ones. The order that we promised is gone, silently.

So the number of partitions is fixed when a topic is created. Kafka has the same rule, and the same trap. In [Which Node?](../cache/ring.md),
the cache solved this with a ring, because a cache can afford to lose a few keys. A log can't simply move old events to another partition: their
offsets are already known to readers.

> [!WARNING]
> **Common mistake: changing the number anyway**
>
> Our first version let you. Change `"partitions": 4` to `5` in the configuration and restart, and it started happily with a fifth, empty
> folder: `account-1`, which had gone to partition 2, went to partition 4 afterwards. Now the broker counts the folders of each topic when it
> starts, and refuses a different number (`TestPartitionsCantChange`). If you really need more partitions, make a new topic and have the
> producers send there from a given moment on.

## One request, kept together

A producer may send many events in one request. The handler sorts them by partition, *keeping the order of the request*, and gives each
partition its share as one batch:

```go
{{#include ../../../broker/server.go:produce_handler}}
```

Read the loop slowly:

- `batches[p]` collects the events for partition `p`, in the order they came. `where[i]` remembers, for the `i`-th event of the request,
  its partition and its place within that batch.
- Then every partition that got something appends its batch, *at the same time*, each in its own goroutine. `wg.Go` starts a goroutine and
  counts it, and `wg.Wait` waits for all of them. Each partition syncs once for the whole batch (and whatever else arrived meanwhile, as in
  [What "Saved" Means](saved.md)).
- `append` returns the offset of the batch's first event. Adding it to the place within the batch gives each event its real offset.
- The answer goes out only when every partition has its events on disk.

A batch is written whole, one record after the other, so another producer's events can't end up between them. Two events of one account in
one request keep their order, with nothing in between.

> [!IMPORTANT]
> **Pause and predict**
>
> Partition 0 saves its part of a request, and partition 3 fails. What does the producer hear, and what's on disk?

An error, `503`. But partition 0's events *are* stored. The producer sends the whole request again, and partition 0 gets them twice. That's
a duplicate, and duplicates are allowed: [At Least Once, Counted Once](once.md) makes them harmless. The other way round, saying "OK" while
something is missing, would be a loss, and losses aren't allowed.

## What the broker refuses

These are the limits, with the others that later chapters use:

```go
{{#include ../../../broker/server.go:limits}}
```

- An event (key and value together) may have 1 MiB, a whole request 4 MiB. The body is read through `http.MaxBytesReader`, so a client
  can't make the broker read 100 MiB before it says no. The answer is `413`.
- The body must be JSON with exactly the field `events`. Each event has `key` and `value`. An unknown field, like a typo `valu`, is an
  error (`400`), and doesn't silently become an event without a value.
- The value can be any JSON: an object, a text, a number, even `null`. The broker stores it exactly as it came, as `json.RawMessage`, raw
  bytes that it never looks into. A value that *isn't* JSON is refused, because the whole body wouldn't be JSON then.
- A missing value is refused (`422`, `no_value`). Why bother, when `null` is fine? Because a missing value leaves zero bytes, and zero bytes
  aren't JSON. Every later read of that partition would try to put them into a JSON answer, and fail. One careless producer could make a
  partition unreadable for everybody.
- An empty batch is refused too (`422`, `no_events`).

> [!TIP]
> **Try it**
>
> Start the broker in one window: in `broker/`, `go run . serve dev.json`. In another one:
>
> ```powershell
> $b = "http://127.0.0.1:9001"
> curl.exe -s "$b/topics/ledger.entries/events" -d '{\"events\":[{\"key\":\"account-1\",\"value\":{\"n\":1}},{\"key\":\"account-2\",\"value\":{\"n\":2}},{\"key\":\"account-1\",\"value\":{\"n\":3}}]}'
> curl.exe -s "$b/topics/ledger.entries/partitions/2/events?offset=0"
> curl.exe -s "$b/topics/ledger.entries/events" -d '{\"events\":[{\"key\":\"account-1\"}]}'
> ```
>
> (The `\"` is for Windows PowerShell 5.1, which drops plain quotes when it hands text to another program.) The first answer says that both
> events of `account-1` went to partition 2, one after the other, and `account-2` to partition 3. The read shows `{"n":1}` and `{"n":3}` in
> partition 2, in that order. The last one is refused with `no_value`.

## Passwords

Writing and reading are different rights. A program that only reads events shouldn't be able to invent them. So there are two passwords,
one for each, sent as `Authorization: Bearer <password>`:

```go
{{#include ../../../broker/server.go:allowed}}
```

The write password may also read: whoever may write can do no extra harm by reading. `subtle.ConstantTimeCompare` takes as long for a wrong
first letter as for a wrong last one, so an attacker can't guess a password letter by letter by measuring how fast the answer comes. You've
seen it in [Authentication](../api/auth.md).

And without passwords? Then anybody who can reach the port can write events into the ledger's topic. The configuration refuses that,
unless the broker listens on this machine only:

```go
{{#include ../../../broker/config.go:only_here}}
```

```go
{{#include ../../../broker/config.go:loopback}}
```

`127.0.0.1` and `localhost` are only reachable from the same machine. `0.0.0.0:9001`, or just `:9001`, means every network card, and
needs both passwords. That way, the convenient way to try things out can't become the way it runs in production by accident.

> [!WARNING]
> **Common mistake: passwords over plain HTTP**
>
> A password travels in every request, readable by anyone on the way. The broker has no encryption (it's a non-goal). It belongs on a
> private network, behind the same walls as the database.

> [!NOTE]
> **What could be different**
>
> - **The producer picks the partition.** Kafka lets a producer name the partition, or choose its own way of hashing. More freedom, and two
>   producers with different hashes would split one account over two partitions.
> - **No key, round robin.** Events without a key could be dealt out to the partitions in turn, so that they spread. Ours all go to one
>   partition, which is at least easy to predict.
> - **Users and rights per topic**, instead of two passwords for everything. Necessary once several teams share a broker.

## Exercises

1. Send an event with the key `account-42`. Which partition does it land in? Send it again: same partition?
2. In a copy of `broker/`, replace `p := partitionOf(e.Key, len(ps))` with `p := i % len(ps)`, which deals the events of a request out in
   turn. Run `go test -run "Produce|Read|Wait" -v .` (the whole suite also has a chaos test that needs the ledger's database).
   Which tests fail? `TestManyProducers` checks the order of every producer's key: why does it still pass?
3. A producer sends 3 MiB of events in a request that fails halfway because of a network error. It sends the same request again. Can a
   reader tell the second copies from new events?

<details>
<summary>Solution</summary>

1. Partition 1, every time:

   ```powershell
   curl.exe -s "$b/topics/ledger.entries/events" -d '{\"events\":[{\"key\":\"account-42\",\"value\":{}}]}'
   ```

   The hash depends on nothing but the key and the number of partitions.

2. `TestProduceAndFetch` fails (the events of key `a` are spread over partitions), and so do `TestBadReads` and `TestWaitingForNews`, which
   compute where `k` lands with `partitionOf` and then don't find it there. `TestManyProducers` sends *one* event per request, so `i` is
   always 0, and every event lands in partition 0. In one partition, everything is in order. A test is only as good as its examples.

3. Not from the broker: the copies get new offsets, and look like any other event. The reader needs something inside the value, like the
   ledger's entry id. That's [At Least Once, Counted Once](once.md).

</details>
