# Summary

[Welcome](README.md)

# Getting Started

- [How to Read This Book](start/how-to-read.md)
- [Setting Up Your Machine](start/setup.md)
- [The Big Picture: Nine Systems, One Ledger](start/big-picture.md)

# Part I: The Ledger API (Go)

- [What We're Building, and a First Request](api/first-request.md)
- [HTTP Done Carefully](api/http.md)
- [Tables, Constraints and Migrations](api/schema.md)
- [Transactions: Losing Money on Purpose](api/transactions.md)
- [Retries Without Double Payment](api/idempotency.md)
- [Who Are You? Passwords, Sessions and API Keys](api/auth.md)
- [Designing an API People Can Live With](api/api-design.md)
- [Indexes and Query Plans](api/indexes.md)
- [Running It](api/operations.md)
- [Testing and Load Testing](api/testing.md)

# Part II: The Job Queue (Go)

- [Work That Can Wait, and a First Job](queue/first-job.md)
- [Claiming Without Colliding](queue/claiming.md)
- [Leases: When a Worker Vanishes](queue/leases.md)
- [Retries That Don't Make It Worse](queue/retries.md)
- [It Will Run Twice](queue/twice.md)
- [The Worker](queue/worker.md)
- [Every Day at Nine](queue/cron.md)
- [Waking Up](queue/waking.md)
- [Chaos](queue/chaos.md)

# Part III: The API Gateway (Go)

- [One Door](gateway/one-door.md)
- [Forwarding a Request](gateway/forwarding.md)
- [Time Is a Budget](gateway/timeouts.md)
- [Which One?](gateway/balancing.md)
- [Dead, Slow or Busy](gateway/breaker.md)
- [Trying Again, Safely](gateway/retries.md)
- [Not So Fast](gateway/limits.md)
- [TLS: Who Am I Talking To?](gateway/tls.md)
- [Pulling Plugs](gateway/plugs.md)

# Part IV: The Distributed Cache (Go)

- [Remembering on Purpose](cache/remembering.md)
- [Speaking Redis](cache/redis.md)
- [Forgetting Well](cache/forgetting.md)
- [Which Node?](cache/ring.md)
- [A Copy That Lags Behind](cache/copies.md)
- [Two Kings](cache/two-kings.md)
- [Voting](cache/voting.md)
- [Shared Limits](cache/shared.md)
- [Whose Token Is This?](cache/tokens.md)
- [Cutting Cables](cache/cables.md)

# Part V: The Message Broker (Go)

- [A Log, Not a Queue](broker/log.md)
- [Appending](broker/appending.md)
- [What "Saved" Means](broker/saved.md)
- [Waking Up](broker/waking.md)
- [Keys and Partitions](broker/partitions.md)
- [Reading](broker/reading.md)
- [Reader Groups](broker/groups.md)
- [The Outbox](broker/outbox.md)
- [At Least Once, Counted Once](broker/once.md)
- [Killing Everything](broker/killing.md)

# Part VI: The RAG Platform (Python)

- [Asking Your Documents](rag/asking.md)
- [Python, Asynchronously](rag/asyncio.md)
- [Reading In](rag/reading-in.md)
- [Finding by Words](rag/words.md)
- [Finding by Meaning](rag/meaning.md)
- [Both at Once](rag/both.md)
- [How Do You Know?](rag/measuring.md)
- [Writing the Answer](rag/answering.md)
- [Too Many Questions](rag/too-many.md)
- [Breaking It](rag/breaking.md)

# Part VII: Webhooks (Python)

- [Don't Call Us, We'll Call You](webhooks/first-call.md)
- [Whose News Is It?](webhooks/whose.md)
- [From the Broker to the Table](webhooks/table.md)
- [What Waits?](webhooks/lanes.md)
- [Calling Strangers](webhooks/strangers.md)
- [Trying Again for Three Days](webhooks/three-days.md)
- [Is It Really You?](webhooks/signatures.md)
- [No Doors Into Our Network](webhooks/ssrf.md)
- [The Other Side](webhooks/receiver.md)
- [Everything Fails at Once](webhooks/everything.md)

# Part VIII: Real-Time Analytics (Go and Python)

- [A Question the Ledger Shouldn't Answer](analytics/question.md)
- [Counted Twice](analytics/twice.md)
- [Holes](analytics/holes.md)
- [A File of Columns](analytics/columns.md)
- [Small Numbers](analytics/small.md)
- [Read by Python](analytics/numpy.md)
- [Which Minute Does It Belong To?](analytics/late.md)
- [Too Many Files](analytics/merging.md)
- [Three Questions](analytics/three-questions.md)
- [Everything Fails at Once, Again](analytics/everything.md)

# Part IX: Service Registry (Go)

- [Who Is Where?](registry/who.md)
- [Agreeing Is Hard](registry/agreeing.md)
- [Terms and Votes](registry/terms.md)
- [The Log](registry/log.md)
- [On Disk](registry/disk.md)
- [A Node Without Its Disk](registry/lost-disk.md)
- [Reading the Truth](registry/reading.md)
- [Snapshots, and Followers That Are Far Behind](registry/snapshots.md)
- [Gone or Just Silent?](registry/silence.md)
- [Nobody Edits a File](registry/nobody.md)

---

[Glossary](appendix/glossary.md)
[Decision Log](appendix/decisions.md)
[Reading List](appendix/reading.md)
