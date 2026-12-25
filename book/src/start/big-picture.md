# The Big Picture: Nine Systems, One Ledger

Here is where we're going. The ledger API, the job queue, the gateway, the cache, the broker, the RAG platform, the webhooks and the
analytics exist today. The one with a dashed border is the rest of the journey.

```mermaid
flowchart LR
    C["client"] --> G["gateway (3)"]
    G --> A["ledger API (1)"]
    A --- P[("Postgres")]
    Q["job queue (2)"] -- "scheduled transfers" --> A
    Q --- P
    G -- "rate-limit counters" --> K["cache (4)"]
    A -- "whose token?" --> K
    A -- "events" --> B["broker (5)"]
    B --> W["webhooks (7)"]
    W -- "whose account?" --> A
    B --> N["analytics (8)"]
    R["registry (9)"] -. "where is everyone?" .-> G
    D["RAG platform (6)"] -- "ingestion jobs" --> Q
    classDef plan stroke-dasharray: 5 5
    class R plan
```

## Why a ledger?

The first system could have been a to-do list or a blog. I chose a **ledger**, a program that records who holds how
much money and moves it around, for one reason: *you can tell when it's wrong*.

If a to-do app loses one update in ten thousand, nobody will ever prove it. If a ledger does, the money doesn't add
up. There is a sum you can check at any moment, and it must be exactly right. That makes bugs visible that other
programs hide.

It's play money. We never talk to a bank. But the techniques are the ones real payment systems use.

## Two threads to watch

**One transfer, many systems.** A transfer made through the API in Part I is scheduled by the queue in Part II. Part V announces it
through the broker. Part VII delivers it to the customer's own server. Part VIII counts it, in the minute when it happened.

**Who's in charge?** In Part I, Postgres is the single source of truth, and that makes everything easier. Then the
cache gets copies, copies need a leader, and leaders die. Part IV shows a simple takeover going wrong, with two
leaders at once, and then lets the nodes vote. The service registry will go one step further, so that nothing gets lost.

## How backend engineers think

You'll see the same four questions in every part. Try them on anything you build:

1. **What if it happens twice?** Networks repeat things.
2. **What if two happen at once?** They will, at the worst moment.
3. **What if it stops halfway?** Programs crash between any two lines.
4. **How would I know?** If it broke at 3 a.m., what would tell me?

Part I answers all four for one API, Part II for work that happens later, Part III for a service with several copies, and Part IV for copies of the data itself. Let's [send it a request](../api/first-request.md).
