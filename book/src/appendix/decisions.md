# Decision Log

The significant choices in this project, collected in one place: **what we decided, why, and what we gave up.** When you
disagree with one (and you should, sometimes), write your own entry.

## 1. Nine projects, separate and then connected

**Decision.** Each system is a program of its own, with its own module. Later ones use earlier ones over the network only.

**Why.** You can study, run and test one without the rest. Connecting them over the network is also how real services meet,
with all the failures that brings.

**What we gave up.** Some code will exist twice. One big product would be more impressive at the end, but nothing would be
complete until late.

## 2. A ledger as the first system

**Decision.** Accounts and play-money transfers, with double entry.

**Why.** Correctness can be checked by adding up numbers. Bugs that other programs hide become visible.

**What we gave up.** A domain that everybody already knows. The price is five minutes of bookkeeping.

## 3. PostgreSQL 18, installed normally

**Decision.** A real Postgres for development and tests, without Docker.

**Why.** Locks, constraints and plans are the lesson, so a fake or a different database won't do. A normal install is lighter than
Docker on Windows. Version 18 has `uuidv7()`.

**What we gave up.** Docker would make it easier to throw everything away afterwards.

## 4. Few dependencies, SQL by hand

**Decision.** The standard library, plus `pgx` for talking to Postgres and `golang.org/x/crypto` for Argon2id. No framework, no ORM.

**Why.** We write by hand what we want to learn. Nobody should write their own password hash or database protocol, so those are the
two we take from others.

**What we gave up.** Some repetition, such as our own migrations and metrics.

## 5. Row locks in id order

**Decision.** `select … order by id for update`, and then ordinary Go code to check and write.

**Why.** It's easy to explain and impossible to deadlock against itself. The checks can give good error messages.

**What we gave up.** Speed on busy accounts, where transfers take turns. [Testing and Load Testing](../api/testing.md) measures how much.

## 6. The idempotency key is saved in the same transaction

**Decision.** Key, money and saved answer are committed together. Failures aren't remembered.

**Why.** There's no moment at which a crash could separate them. It needs no second system such as Redis.

**What we gave up.** Keys fill the main database until a daily job deletes them, after 30 days. A retry that comes later than that
pays again.

## 7. Random tokens in the database, not JWT

**Decision.** Sessions and API keys are 32 random bytes, stored as SHA-256.

**Why.** Logging out takes effect at once. We ask the database on every request anyway, unless the optional cache of Part IV is switched on.

**What we gave up.** Other services can't check a token without asking us.

## 8. Tests fail without a database

**Decision.** If `TEST_DATABASE_URL` is missing, tests fail. They don't skip.

**Why.** A skipped test looks like a passing one.

**What we gave up.** `go test ./...` doesn't work in a fresh copy until Postgres is set up.

## 9. The queue is a service, not a library

**Decision.** Workers get their jobs over HTTP. Only the queue service talks to Postgres.

**Why.** A worker can be written in any language, and needs no database password.

**What we gave up.** Speed: each job costs extra trips over the network. And there's one more program to run.

## 10. Jobs in Postgres, claimed with `skip locked`

**Decision.** One table for all queues, in an ordinary database.

**Why.** Everything we learned in Part I about transactions and constraints still holds. "Added" means saved.

**What we gave up.** The throughput of a system built only for this. [Chaos](../queue/chaos.md) has the numbers.

## 11. At least once, and the job's id as the ledger's key

**Decision.** A job can run twice. Handlers must be safe to repeat, and the ledger makes transfers so.

**Why.** "Exactly once" across two systems can't be promised. Losing a payment is worse than trying twice.

**What we gave up.** Simplicity for handlers whose other side offers no keys.

## 12. No leader among the copies

**Decision.** Every copy of the service runs every background loop. Row locks keep them apart.

**Why.** Choosing a leader safely is a hard problem of its own, and here we don't need one.

**What we gave up.** Some idle queries: each copy looks every second.

## 13. Our own proxy, on Go's HTTP library

**Decision.** We forward, balance and retry ourselves. Go reads and writes the HTTP.

**Why.** These are the lessons of this part. Parsing HTTP isn't, and mistakes there are security holes.

**What we gave up.** WebSockets, trailers, and the years of experience in `httputil.ReverseProxy`. We ask it for a
[second opinion](../gateway/forwarding.md) in a test.

## 14. Repeat only what is safe, and be honest about the rest

**Decision.** Reads and requests with an `Idempotency-Key` are tried on another copy. Others only if they can't have arrived.

**Why.** Opening an account twice is worse than an error message.

**What we gave up.** Some errors that a bolder gateway would have hidden, perhaps correctly.

## 15. A login limit per account, although it can be abused

**Decision.** 10 login attempts per email in 15 minutes, counted in the ledger's database. A success sets the count back to zero.

**Why.** A limit per address doesn't stop somebody with a thousand addresses.

**What we gave up.** A stranger can keep you from logging in for 15 minutes, and many logins of one user in the same instant are partly refused. [Not So Fast](../gateway/limits.md) lists ways out.

## 16. The nodes vote, and a leader without a majority stops

**Decision.** A copy takes over only with the votes of a majority of all nodes. A leader that hasn't reached a majority for a second stops
answering.

**Why.** From the outside, nobody can tell a dead leader from one that's cut off. This way there's never more than one.

**What we gave up.** About two seconds without answers when a leader dies. And with two of three nodes gone, the last one stays silent.

## 17. The leader doesn't wait for its copy

**Decision.** A change is confirmed as soon as the leader has it.

**Why.** It's a cache: it has to be fast, and everything in it can be replaced.

**What we gave up.** The last changes before a crash. Nothing that would hurt to lose may go into it.

## 18. Speaking Redis's language

**Decision.** RESP and a small part of Redis's commands, plus one of our own, `TAKE`.

**Why.** Finished tools and libraries work with it, and one of them checks us in a test.

**What we gave up.** Freedom in the protocol, such as answers in any order.

## 19. Tokens can be cached, and aren't by default

**Decision.** The ledger can remember for 5 seconds whose token it is, sealed with a key of its own. It's switched off.

**Why.** On one machine it brings nothing: [the measurements](../cache/tokens.md#was-it-worth-it) show no difference. It would help a database
that can't keep up.

**What we gave up.** With it switched on, a logged-out token can live for up to 5 seconds more if the cache breaks down at that very moment.

## 20. Confirmed means on one broker's disk

**Decision.** An event is confirmed once it's synced to the disk of a single broker. Events that arrive together share one sync.

**Why.** The disk is this part's lesson. Copies on several machines need leaders and voting, which the cache taught and the service
registry will do properly.

**What we gave up.** A dead disk loses its events. The ledger can [send them again](../broker/once.md).

## 21. The ledger always writes an outbox, and sends it only when told

**Decision.** Every entry of a customer's account gets an outbox row in the same transaction. Only `BROKER_URL` decides whether anything
is sent. One lock per schema lets one sender at a time work through it, in id order.

**Why.** A setting per ledger would silently lose the events of one that lacks it. Sending in id order keeps each account's events in order.

**What we gave up.** About a tenth of the ledger's transfers per second at 32 clients ([measured](../broker/outbox.md)), and a short delay:
about 100 ms until a reader has the event.

## 22. Readers count each event once by its entry and previous entry

**Decision.** Each event carries the account's previous entry id. A reader ignores what it has seen, and stops at a gap.

**Why.** Delivery is at least once. With this rule, duplicates are harmless and a lost event can't go unnoticed.

**What we gave up.** It works only because one account's events stay in one partition, in order. The number of partitions can never change.

## 23. HTTP and JSON, not a protocol of our own

**Decision.** Producers and readers talk HTTP; readers wait for news with long polling.

**Why.** The next projects are in Python, and need nothing but its standard library. You can try everything with `curl`.

**What we gave up.** Speed: a binary protocol would carry more events per second.

## 24. Search by words and by meaning, and measure both

**Decision.** Passages are found by Postgres's full-text search and by an embedding model. The two lists are combined by rank.

**Why.** [Measured](../rag/measuring.md): the right passage was among the first five for 23 of 52 questions by words, 32 by meaning, and 36 with
both.

**What we gave up.** A download of about 90 MB, and time on the processor for every passage.

## 25. No vector database

**Decision.** A question is compared with every passage, in memory, with `numpy`.

**Why.** This whole book makes 553 passages. Comparing with all of them is exact and takes no index.

**What we gave up.** Size. With some hundred thousand passages, you'd want an index such as HNSW.

## 26. Two answers at a time, eight in line, and then no

**Decision.** The eleventh question at once gets `429` immediately.

**Why.** The model is slow, and a line that keeps growing helps nobody. An honest "not now" lets the client decide.

**What we gave up.** Some questions that would have been answered after a long wait.

## 27. Prompts are chosen on a practice set

**Decision.** `evals/practice.json` is for trying things out. The test questions only judge.

**Why.** We changed the prompt twice after looking at the test, and noticed that we were starting to [fit it to the test](../rag/answering.md).

**What we gave up.** Certainty about the last step: the final prompt hasn't been run on the whole test set yet.

## 28. When a call fails, only the same account waits

**Decision.** News about one account stays in order at each address. Everything else goes on.

**Why.** Order matters within an account: "the balance is 40" must not arrive after "the balance is 15". Between accounts it doesn't.

**What we gave up.** Simplicity: we keep a [lane](../webhooks/lanes.md) for every account at every address.

## 29. A ping decides between a bad event and a dead server

**Decision.** An event is given up only when the server accepts a ping and still refuses the event after three days.

**Why.** If there's only one event to send, its failures look the same either way. Giving up during an outage would lose news.

**What we gave up.** Receivers have to accept calls that carry no news. One that doesn't is switched off some day, and nothing is lost.

## 30. We call only addresses that we've just checked

**Decision.** For each call, we look the name up ourselves, check every address it leads to, and connect to exactly that one.

**Why.** Checking the URL once, when it's registered, protects nobody: a name can [lead somewhere else](../webhooks/ssrf.md) a second later.

**What we gave up.** Speed: a new connection for every call.

## 31. The secret is computed, not stored

**Decision.** An endpoint's secret comes from its id, a version and one master key.

**Why.** A stolen database then contains no secrets of customers.

**What we gave up.** The master key can't be changed without changing every customer's secret.

## 32. Our own column files

**Decision.** The analytics write files in a format of our own, and read them with NumPy.

**Why.** Reading only the columns that a question needs is the central idea of every analytics database. We wanted it in front of us, not inside a library.

**What we gave up.** SQL, years of testing, and all processor cores: DuckDB answers most big questions [several times faster](../analytics/everything.md).

## 33. The position is saved with the data

**Decision.** The reader keeps its own position, in the same [manifest](../analytics/twice.md) as the list of files. The broker doesn't remember it.

**Why.** With two places, a crash between them loses events or counts them twice.

**What we gave up.** Several readers that share the work. One program reads all partitions.

## 34. An event belongs to the minute when it happened

**Decision.** Late events change the past, and each answer says up to when it's probably complete.

**Why.** Counting by arrival is easier, but after an outage it shows a wave of payments that never was.

**What we gave up.** Numbers that never change. Somebody who asks again [may get another answer](../analytics/late.md) about yesterday.

## 35. Changes are confirmed by a majority, and saved before anybody hears of them

**Decision.** The registry has our own [Raft](../registry/log.md): a change counts once two of three nodes have it on their disks.

**Why.** The cache's nodes vote too, but a new leader there may miss the last changes. For a list of addresses, that would be a program that nobody finds.

**What we gave up.** Speed, since every change waits for two disks, and changes at all when two of three nodes are away. The last list can still be read.

## 36. Silent copies are removed, but suspiciously

**Decision.** A copy that's silent for 30 seconds goes, but only if [fewer than half](../registry/silence.md) of its service are silent. Otherwise all stay, marked "unsure".

**Why.** If half of the programs fall silent at once, the trouble is probably on our side. Removing them would turn a small failure into a large one.

**What we gave up.** A clean list. With one or two copies, a dead one stays until it signs off, a person removes it, or a new one takes its URL.

## 37. A node that lost its disk asks everybody first

**Decision.** It takes no part until it has heard [all other nodes](../registry/lost-disk.md), and got everything from a leader.

**Why.** It may have confirmed something that it doesn't remember. If it voted at once, a majority could forget a confirmed change.

**What we gave up.** Losing two disks of three at the same time can't be repaired. The registry then begins anew, and the programs register again.
