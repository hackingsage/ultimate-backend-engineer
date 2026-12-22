# A Log, Not a Queue

> **Source:** `broker/main.go`, `broker/server.go`, `broker/dev.json` · **You'll learn:** what a message broker is for, how a log differs from
> the job queue of Part II, the one big choice of this project, and how to send and read your first events.

Every time Ada pays somebody, the ledger writes two entries: money leaves one account and arrives in another. So far, only the ledger knows.

Soon, other programs will want to know too. In project 7, a **webhook sender** will tell a shop "your customer has paid" by calling the shop's
own URL. In project 8, an **analytics** program will add up how much moves through the ledger every hour. Neither should have to ask the ledger
every second "anything new?". And the ledger shouldn't have to know they exist.

What they need is a place where the ledger writes down what happened, once, and where each of them can read it, whenever it likes. That place is
a **message broker**, and building one is this part.

## Why not the job queue?

You already built something that passes work from one program to another: the job queue of Part II. Why not use it?

> [!IMPORTANT]
> **Pause and predict**
>
> The ledger adds a job "Ada paid 25 rupees" to the queue. The webhook sender and the analytics program both run workers. Which of them gets the
> job?

Only one. That's the whole point of a queue: a job is handed to **one** worker, the worker does it, and the queue forgets it. If the webhook sender
takes it, analytics never hears about the payment. You could add two jobs, one for each reader. But then the ledger must know every reader, and a
third reader next year means changing the ledger.

A broker turns this around. It doesn't hand out *work*. It keeps a record of *what happened*: an **event**.

| | A job (Part II) | An event (this part) |
|---|---|---|
| says | "please do this" | "this happened" |
| goes to | one worker | everybody who wants it |
| afterwards | done, and forgotten | kept, until it's old |
| order | whatever is ready first | the order in which it happened |
| reading it again | impossible: it's gone | any time, from any point |

## A log

The shape that keeps events is a **log**: a list that only ever grows at the end. You can't change an entry, and you can't insert one in the middle.
Each entry gets a number, its **offset**: 0, 1, 2, and so on, in the order they arrived.

```mermaid
flowchart LR
    L["ledger"] -- "appends" --> E
    subgraph E["the log"]
        direction LR
        e0["0"] --- e1["1"] --- e2["2"] --- e3["3"] --- e4["4"] --- e5["5"]
    end
    W["webhook sender<br/>next: 5"] -. "reads from 5" .-> e5
    A["analytics<br/>next: 2"] -. "reads from 2" .-> e2
```

Look at the two readers. The webhook sender is almost at the end. Analytics is behind, perhaps because it was stopped for an hour. That's fine: the
log doesn't care. Each reader only has to remember one number, the next offset it wants. Reading doesn't change the log, so a reader that made a
mistake can go back to offset 0 and read everything again.

That's what the word *log* means in this part. It isn't the text that a program prints about itself. It's the list of events, and it is the data.

## What the ledger will send

For every entry on a customer's account, the ledger will send one event: which account, how much, in which direction, the balance afterwards, and
when. The account's id is the event's **key**. In [Keys and Partitions](partitions.md) you'll see why that key keeps one account's events in order.

How the ledger sends them without ever losing one is a story of its own, and a tricky one. It waits for us in [The Outbox](outbox.md). For the next
four chapters, we only care about the broker: how it stores an event so that it's still there after a crash.

## The one big choice

When may the broker tell the ledger "I have your event"? That moment is called **confirming**, and everything else depends on it.

| | When is an event confirmed? | What it costs |
|---|---|---|
| A | once it's on the disk of one broker | survives crashes and power cuts; while the broker is down, everybody waits; a dead disk loses events |
| B | once two of three brokers have it on disk | also survives a dead machine; much larger, and the hard part is leaders and voting |
| C | once it's in memory | simplest and fastest; a power cut loses confirmed events |

We build **A**. Arul chose it, and you'll see that it already has plenty to teach. B is what you saw the beginnings of in
[Voting](../cache/voting.md), and what project 9 does properly. C we build too, but only to watch it fail, in
[What "Saved" Means](saved.md).

A dead disk losing events sounds bad. It's softened by the ledger: it can send its events again, as you'll see in [The Outbox](outbox.md).

## The broker, from outside

The broker is one Go program with no dependencies outside the standard library. It speaks HTTP with JSON, like the ledger and the queue, so the
Python programs of projects 7 and 8 need nothing special to use it. A binary protocol would be faster. [Killing Everything](killing.md) measures what
HTTP costs.

Its topics come from a configuration file. A **topic** is one log with a name, such as `ledger.entries`. Here's the one for your laptop:

```json
{{#include ../../../broker/dev.json}}
```

Ignore `partitions` for now. A topic is really four logs side by side, and [Keys and Partitions](partitions.md) explains why. Events go in with a
`POST`, and the answer comes only once they're safely stored:

```go
{{#include ../../../broker/server.go:produce}}
```

You don't need to follow all of it yet. Notice two things. The value of an event can be any JSON, and the broker stores it exactly as it came. And
the answer, the last line, only comes after every `append` has returned.

> [!TIP]
> **Try it**
>
> In the `broker` folder, start the broker:
>
> ```powershell
> go run . serve dev.json
> ```
>
> It makes a folder `data` next to `dev.json` and keeps everything there. In a second terminal, in the same folder, send three events:
>
> ```powershell
> go run . cli produce http://127.0.0.1:9001 ledger.entries ada '{\"amount\": 25}'
> go run . cli produce http://127.0.0.1:9001 ledger.entries ada '{\"amount\": -10}'
> go run . cli produce http://127.0.0.1:9001 ledger.entries bob '{\"amount\": 7}'
> ```
>
> Each answer says where the event went, for example `{"events":[{"partition":3,"offset":0}]}`. Now read partition 3 from the start, and again
> from offset 1:
>
> ```powershell
> go run . cli read http://127.0.0.1:9001 ledger.entries 3 0
> go run . cli read http://127.0.0.1:9001 ledger.entries 3 1
> ```
>
> The second read gives you an event that you already read. Nothing was used up. Stop the broker with Ctrl+C. To start again from nothing, delete
> the `data` folder.

> [!WARNING]
> **Common mistake: the quotes in Windows PowerShell**
>
> Windows PowerShell 5.1 removes the double quotes inside an argument before it hands it to a program. Write `'{"amount": 25}'`, and the broker gets
> `{amount: 25}`, which isn't JSON, and you see `broker: the value isn't JSON: {amount: 25}`. The backslashes in `'{\"amount\": 25}'` keep the quotes
> alive. That's a quirk of Windows PowerShell, not of the broker.

> [!NOTE]
> **What could be different**
>
> - **Kafka** is the best known log of events, and it's what this design borrows from: topics, partitions, offsets, segments, and groups of readers.
>   It also keeps copies on several machines (our choice B), and much more. After this part, its documentation will read like a familiar story.
> - **A queue with fan-out.** RabbitMQ and others can copy each message into one queue per reader. Each reader then has its own queue, which forgets
>   what it handed out. That works well when nobody ever needs to read again.
> - **Asking the database.** The readers could ask the ledger's Postgres for new entries every second. That's simple, and it's what
>   [The Outbox](outbox.md) shows going wrong in a surprising way.

## What's ahead

1. **A Log, Not a Queue**: this chapter.
2. [Appending](appending.md): how an event is laid out in a file, and found again.
3. [What "Saved" Means](saved.md): when data is really on the disk, and why we wait for it once for many events.
4. [Waking Up](waking.md): what a power cut leaves behind, and how the broker repairs it.
5. [Keys and Partitions](partitions.md): order where it matters, and only there.
6. [Reading](reading.md): offsets, waiting for news, and forgetting old events.
7. [Reader Groups](groups.md): sharing the work, and a reader that wakes up too late.
8. [The Outbox](outbox.md): the ledger and the broker must agree.
9. [At Least Once, Counted Once](once.md): duplicates, and how to make them harmless.
10. [Killing Everything](killing.md): the chaos test, and measured results.

## Exercises

1. After the *Try it*, ask for offset 5 of partition 3. What does the broker say, and why is it a different answer from asking for offset 2?
2. Send another event with the key `ada`. Which partition does it go to? Try a few other keys. What rule do you see?
3. The webhook sender is broken for a whole day, and then fixed. With the job queue of Part II, which payments would it still hear about? And with
   the broker?

<details>
<summary><b>Solution hints</b></summary>

1. Offset 5 gives `beyond_end` with `"next":2`: nothing will ever be at 5 until 2, 3 and 4 exist. Offset 2 is simply *the next one*, so you get an
   empty list, `{"events":[],"next":2}`. Ask again after another `produce`, and it's there.
2. Partition 3 again. The same key always goes to the same partition, because the partition is computed from the key. Different keys may or may not
   share one; `bob` went to partition 0.
3. With the queue, only if the ledger had added a job *for the webhook sender* for every payment. Then they wait for it, and nobody else can have
   them. With the broker, the webhook sender goes on reading where it stopped, and gets every payment of that day, as long as they're younger than
   the topic's age limit (7 days, unless the configuration says otherwise). Analytics never noticed anything.

</details>
