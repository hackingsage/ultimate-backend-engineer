# Glossary

Terms in the order you'll usually meet them. The chapter that explains each one is linked.

| Term | Meaning |
|---|---|
| **Ledger** | A record of who holds how much, and of every movement. [Big picture](../start/big-picture.md) |
| **Middleware** | A function that wraps a handler and adds something to every request. [HTTP](../api/http.md) |
| **Problem details** | The standard JSON format for API errors, RFC 9457. [HTTP](../api/http.md) |
| **Request id** | A name for one request, shared by the client's answer and our log. [HTTP](../api/http.md) |
| **Double entry** | Writing every movement twice, so that the amounts add up to zero. [Tables](../api/schema.md) |
| **Constraint** | A rule that the database itself enforces, whoever is writing. [Tables](../api/schema.md) |
| **Migration** | A numbered change to the tables, applied once to every copy of the database. [Tables](../api/schema.md) |
| **Transaction** | A group of statements that all happen or all don't. [Transactions](../api/transactions.md) |
| **Isolation level** | How much a transaction notices of others running at the same time. [Transactions](../api/transactions.md) |
| **Lost update** | Two writers read the same old value, and the second overwrites the first. [Transactions](../api/transactions.md) |
| **Row lock** | `for update`: others who want to change or lock this row must wait. [Transactions](../api/transactions.md) |
| **Deadlock** | A circle of transactions, each waiting for the next. [Transactions](../api/transactions.md) |
| **Invariant** | A fact that must be true at every moment, whatever the timing. [Transactions](../api/transactions.md) |
| **Idempotent** | Doing it twice has the same effect as doing it once. [Retries](../api/idempotency.md) |
| **Salt** | Random bytes that make equal passwords hash differently. [Who are you?](../api/auth.md) |
| **Argon2id** | A password hash that is slow and needs memory, on purpose. [Who are you?](../api/auth.md) |
| **Scope** | What a token may do: ours are `read` and `write`. [Who are you?](../api/auth.md) |
| **Broken object-level authorization** | Checking who you are, but not whether the thing you asked for is yours. [Who are you?](../api/auth.md) |
| **Cursor** | A bookmark into a list, used instead of "skip the first 100". [API design](../api/api-design.md) |
| **Index** | A sorted copy of some columns, pointing to the rows. [Indexes](../api/indexes.md) |
| **Query plan** | How the database intends to run a query; `explain` shows it. [Indexes](../api/indexes.md) |
| **Histogram** | Counts per range, from which percentiles can be worked out. [Running it](../api/operations.md) |
| **Liveness / readiness** | "The program runs" / "send it work". [Running it](../api/operations.md) |
| **Percentile** | p99 = 50 ms: 99% of requests took at most 50 ms. [Testing](../api/testing.md) |
| **Closed loop** | A load test whose clients wait for each answer before asking again. [Testing](../api/testing.md) |
| **Producer / worker** | Adds jobs / does them. [First job](../queue/first-job.md) |
| **`skip locked`** | Take the rows that nobody else has locked, instead of waiting. [Claiming](../queue/claiming.md) |
| **Partial index** | An index that contains only the rows matching a condition. [Claiming](../queue/claiming.md) |
| **Lease** | A lock that ends by itself unless it's renewed. [Leases](../queue/leases.md) |
| **Poison job** | One that crashes every worker that takes it. [Leases](../queue/leases.md) |
| **Exponential backoff** | Waiting twice as long after each failure. [Retries](../queue/retries.md) |
| **Jitter** | Chance added to a wait, so that not everybody comes back at once. [Retries](../queue/retries.md) |
| **Dead job** | One that has used up its attempts and waits for a person. [Retries](../queue/retries.md) |
| **At least once** | It happens, perhaps more than once. The opposite mistake is "at most once". [It will run twice](../queue/twice.md) |
| **Cron expression** | Five fields that describe repeating times. [Every day at nine](../queue/cron.md) |
| **Long polling** | A request that the server answers only when there's news, or when time is up. [Waking up](../queue/waking.md) |
| **Gateway / reverse proxy** | One address in front of many copies of a service. [One door](../gateway/one-door.md) |
| **Hop-by-hop header** | A header about one connection only, which a proxy must not pass on. [Forwarding](../gateway/forwarding.md) |
| **Round robin** | Taking turns, whoever is busy. [Which one?](../gateway/balancing.md) |
| **Two random choices** | Pick two copies by chance, and take the less busy one. [Which one?](../gateway/balancing.md) |
| **Circuit breaker** | Stops sending requests to a copy that keeps failing, and tries again later with a single one. [Dead, slow or busy](../gateway/breaker.md) |
| **Retry budget** | A limit on all retries together, as a share of the traffic. [Trying again](../gateway/retries.md) |
| **Hedging** | Asking a second copy without giving up on the first. [Trying again](../gateway/retries.md) |
| **Token bucket** | A limit that allows short bursts and a steady average. [Not so fast](../gateway/limits.md) |
| **TLS termination** | The encryption ends at the gateway. [TLS](../gateway/tls.md) |
| **Certificate** | A signed statement about whose public key this is. [TLS](../gateway/tls.md) |
| **Cache** | Remembered answers, which can be out of date. [Remembering](../cache/remembering.md) |
| **RESP** | The protocol of Redis: lengths first, then bytes. [Speaking Redis](../cache/redis.md) |
| **Pipelining** | Sending many commands without waiting for the answers in between. [Speaking Redis](../cache/redis.md) |
| **LRU** | Throw out what hasn't been used for the longest time. [Forgetting well](../cache/forgetting.md) |
| **Shard** | One part of the keys, with a leader of its own. [Which node?](../cache/ring.md) |
| **Consistent hashing** | Places on a circle, so that a new shard moves only its own share of the keys. [Which node?](../cache/ring.md) |
| **Replication** | Keeping a copy on another node up to date. [A copy that lags behind](../cache/copies.md) |
| **Network partition** | Nodes that are alive and can't reach each other. [Two kings](../cache/two-kings.md) |
| **Split brain** | Two leaders at once. [Two kings](../cache/two-kings.md) |
| **CAP theorem** | During a partition: answer and risk contradictions, or don't answer. [Two kings](../cache/two-kings.md) |
| **Epoch** | A number that goes up with every new leader. [Voting](../cache/voting.md) |
| **Majority / quorum** | More than half of *all* nodes. Two majorities always share one. [Voting](../cache/voting.md) |
| **Tombstone** | A note that says "this is gone", instead of nothing. [Whose token is this?](../cache/tokens.md) |
| **Stampede** | Everybody asks the same question at the same moment, because the remembered answer has just expired. [Whose token is this?](../cache/tokens.md) |
| **Log** | Events appended in order and kept, for many readers. [A log, not a queue](../broker/log.md) |
| **Event** | A note that something happened. It's never changed afterwards. [A log, not a queue](../broker/log.md) |
| **Offset** | An event's number within its partition: 0, 1, 2, and so on. [Appending](../broker/appending.md) |
| **Segment** | One file of a partition's log. Old ones are deleted whole. [Appending](../broker/appending.md) |
| **Checksum (CRC-32C)** | A number computed from the bytes. If they change, it no longer fits. [Appending](../broker/appending.md) |
| **Sync (fsync)** | Waiting until the data is on the disk, not only handed to the system. [What "saved" means](../broker/saved.md) |
| **Group commit** | One sync for everything that arrived while the last one ran. [What "saved" means](../broker/saved.md) |
| **Crash model** | What we assume a crash can do to a file. [Waking up](../broker/waking.md) |
| **Topic / partition** | A topic is a few logs side by side; each is a partition. [Keys and partitions](../broker/partitions.md) |
| **Key** | Decides an event's partition. The same key, the same partition, in order. [Keys and partitions](../broker/partitions.md) |
| **Reader group** | Readers that share a topic's partitions, each partition read by one of them. [Reader groups](../broker/groups.md) |
| **Generation** | A number that goes up whenever a group's members change. Old numbers are refused. [Reader groups](../broker/groups.md) |
| **Dual write** | Changing two systems that can't share a transaction. One of them can fail in between. [The outbox](../broker/outbox.md) |
| **Outbox** | A table of what still has to be sent, written in the same transaction as the change. [The outbox](../broker/outbox.md) |
| **Advisory lock** | A lock in Postgres on a number of our choosing, not on a row. [The outbox](../broker/outbox.md) |
| **Exactly-once effect** | Events may arrive twice, and still count once, because the reader recognises repeats. [At least once, counted once](../broker/once.md) |
| **RAG** | Retrieval-augmented generation: find the passages first, then let a model answer from them. [Asking your documents](../rag/asking.md) |
| **Passage** | A piece of a document, small enough to search for and to show to a model. [Asking your documents](../rag/asking.md) |
| **Event loop** | One thread that runs many tasks, and switches whenever one of them waits. [Python, asynchronously](../rag/asyncio.md) |
| **Coroutine** | A Python function that can pause at `await` and go on later. [Python, asynchronously](../rag/asyncio.md) |
| **Full-text search** | Finds texts by their words, whatever the ending: "locks" finds "locked". [Finding by words](../rag/words.md) |
| **Stop word** | A word like "the" that is in every text and so says nothing. It's left out. [Finding by words](../rag/words.md) |
| **Embedding** | A list of numbers for a text. Texts that mean something similar get similar numbers. [Finding by meaning](../rag/meaning.md) |
| **Token (of a model)** | The piece of text that a model reads at once: a word, or part of one. [Finding by meaning](../rag/meaning.md) |
| **Cosine similarity** | How much two lists of numbers point the same way: 1 is the same direction, 0 is nothing in common. [Finding by meaning](../rag/meaning.md) |
| **Reciprocal rank fusion** | Combines two result lists by places, not by scores. [Both at once](../rag/both.md) |
| **Recall@5** | How often the right passage is among the first five. [How do you know?](../rag/measuring.md) |
| **MRR** | Mean reciprocal rank: 1 for first place, 1/2 for second, and the average of that. [How do you know?](../rag/measuring.md) |
| **Test set / practice set** | Questions that judge the result, and others that you may tune on. Never the same ones. [How do you know?](../rag/measuring.md) |
| **Prompt injection** | Text in a document that tries to give the model orders. [Writing the answer](../rag/answering.md) |
| **Temperature** | How much chance a model may use when it picks the next word. 0 is none. [Writing the answer](../rag/answering.md) |
| **Server-Sent Events** | One HTTP answer that stays open and brings news piece by piece. [Too many questions](../rag/too-many.md) |
| **Webhook** | A call to the customer's own server when something happens, so that they needn't ask. [Don't call us](../webhooks/first-call.md) |
| **Endpoint** | An address that a customer registered, with its accounts and its secret. [Don't call us](../webhooks/first-call.md) |
| **Lane** | One account at one endpoint. Only its oldest unfinished delivery may be sent. [What waits?](../webhooks/lanes.md) |
| **Head-of-line blocking** | The first in line can't go on, and so nobody behind it can. [What waits?](../webhooks/lanes.md) |
| **Deadlock order** | If everybody takes locks in the same order, nobody waits in a circle. [What waits?](../webhooks/lanes.md) |
| **Bulkhead** | Separate places for separate risks, like the walls inside a ship: a flood stays in one part. [Calling strangers](../webhooks/strangers.md) |
| **Ping** | A call without news. It asks only whether anybody is there. [Trying again for three days](../webhooks/three-days.md) |
| **HMAC** | A checksum that only somebody with the secret can make or check. [Is it really you?](../webhooks/signatures.md) |
| **Replay attack** | Sending a recorded, correctly signed call again. The signed time stops it. [Is it really you?](../webhooks/signatures.md) |
| **SSRF** | Server-side request forgery: making a server call an address that the attacker can't reach. [No doors into our network](../webhooks/ssrf.md) |
| **DNS rebinding** | A name that leads to a harmless address when it's checked, and to an internal one when it's used. [No doors into our network](../webhooks/ssrf.md) |
| **Column store** | A database or file that keeps each column's values together, so that a question reads only the columns it needs. [A question](../analytics/question.md) |
| **Manifest** | A numbered list of the files that count, saved together with how far we've read. [Counted twice](../analytics/twice.md) |
| **Fingerprint** | Here: the last event that we've read. If the broker has another one there, it's another broker. [Counted twice](../analytics/twice.md) |
| **Hole** | Entries of an account that must exist, because a later one names them, but haven't arrived. [Holes](../analytics/holes.md) |
| **Footer** | A table of contents at the end of a file, written when everything else is known. [A file of columns](../analytics/columns.md) |
| **Magic number** | The first bytes of a file, which say what kind of file it is. [A file of columns](../analytics/columns.md) |
| **Little-endian** | A number is stored with its least important byte first. [Small numbers](../analytics/small.md) |
| **Dictionary** | Here: each different value stored once. The rows only hold its place in the list. [Small numbers](../analytics/small.md) |
| **Bit-packing** | Giving each number only as many bits as the largest one needs. [Small numbers](../analytics/small.md) |
| **Event time, arrival time** | When it happened, and when we heard of it. [Which minute?](../analytics/late.md) |
| **Late event** | One that arrives after its time was called complete. [Which minute?](../analytics/late.md) |
| **Watermark** | The time up to which everything has probably arrived. Our `complete_until`. [Which minute?](../analytics/late.md) |
| **Merging, compaction** | Making one large file out of several small ones, while others go on reading. [Too many files](../analytics/merging.md) |
| **Service registry** | A list of which programs run where, for other programs. [Who is where?](../registry/who.md) |
| **Node** | One of the programs, usually on machines of their own, that keep the registry's list together. [Who is where?](../registry/who.md) |
| **Consensus** | Several machines agree on one thing, and stick to it. [Agreeing is hard](../registry/agreeing.md) |
| **Raft** | The way in which our nodes agree: one leader, one log, and a majority for everything. [Agreeing is hard](../registry/agreeing.md) |
| **Confirmed** (registry) | A majority has it on its disks, and every later leader will have it. [Agreeing is hard](../registry/agreeing.md) |
| **Safety, liveness** | Nothing wrong ever happens; something good happens in the end. A good test asks for both. [Terms and votes](../registry/terms.md) |
| **Term** | A number that goes up with each attempt to lead. It tells old leaders from new ones. [Terms and votes](../registry/terms.md) |
| **Pre-vote** | Asking whether you'd win before you really stand, so that you disturb nobody. [Terms and votes](../registry/terms.md) |
| **Log matching** | A node takes an entry only if the one before it fits. So if one entry is equal, all before it are. [The log](../registry/log.md) |
| **Seed** | The number that decides a made-up story. The same seed gives the same story again. [The log](../registry/log.md) |
| **Confirmed read** | It sees every change that was confirmed before it began. [Reading the truth](../registry/reading.md) |
| **Deterministic** | The same input always gives the same result, on every machine. [Snapshots](../registry/snapshots.md) |
| **Snapshot** (registry) | The whole list as of one entry. The log before it can go. [Snapshots](../registry/snapshots.md) |
