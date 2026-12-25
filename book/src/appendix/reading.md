# Reading List

Primary sources first: standards, official documentation and real source code. When a blog post disagrees with the source, the source
wins.

## HTTP and API design

- [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110), *HTTP Semantics*: what the methods and status codes mean.
- [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457), *Problem Details for HTTP APIs*: our error format.
- [The OpenAPI Specification](https://spec.openapis.org/oas/latest.html).
- [`net/http`](https://pkg.go.dev/net/http): read the documentation of `Server` and `ServeMux` once from start to end.

## Postgres

- The manual's chapters on [concurrency control](https://www.postgresql.org/docs/current/mvcc.html),
  [indexes](https://www.postgresql.org/docs/current/indexes.html) and
  [using `EXPLAIN`](https://www.postgresql.org/docs/current/using-explain.html). It's one of the best manuals there is.
- Markus Winand, [*Use The Index, Luke*](https://use-the-index-luke.com/): indexes explained for developers, including paging.
- [RFC 9562](https://www.rfc-editor.org/rfc/rfc9562), *Universally Unique IDentifiers*: version 7 is in section 5.7.

## Data and distributed systems

- Martin Kleppmann, *Designing Data-Intensive Applications*. If you read one book next to this one, take this. Its chapter on
  transactions goes deeper than ours, and the later ones prepare you for the cache, the broker and the registry.

## Security

- [OWASP Password Storage Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html): where our
  Argon2id settings come from.
- [OWASP API Security Top 10](https://owasp.org/API-Security/): number one is the check that gets forgotten.
- [RFC 9106](https://www.rfc-editor.org/rfc/rfc9106), *Argon2*.

## Operations

- Google, [*Site Reliability Engineering*](https://sre.google/books/): free online. Begin with "Monitoring Distributed Systems".
- [Prometheus: histograms and summaries](https://prometheus.io/docs/practices/histograms/).

## Queues and retries

- The Postgres manual on [`SELECT … FOR UPDATE SKIP LOCKED`](https://www.postgresql.org/docs/current/sql-select.html) and
  [`NOTIFY`](https://www.postgresql.org/docs/current/sql-notify.html).
- Marc Brooker, [*Exponential Backoff And Jitter*](https://aws.amazon.com/blogs/architecture/exponential-backoff-and-jitter/): with
  simulations that show why chance helps.
- Martin Kleppmann, [*How to do distributed locking*](https://martin.kleppmann.com/2016/02/08/how-to-do-distributed-locking.html): leases,
  and why a token is needed.
- [River](https://github.com/riverqueue/river), a job queue for Go and Postgres used in production. Compare its claiming query with ours.

## Gateways and overload

- Michael Mitzenmacher, *The Power of Two Choices in Randomized Load Balancing*: the paper behind [Which One?](../gateway/balancing.md)
- Google, [*Handling Overload*](https://sre.google/sre-book/handling-overload/) and
  [*Addressing Cascading Failures*](https://sre.google/sre-book/addressing-cascading-failures/), from the SRE book: retry budgets, and why
  they exist.
- Jeffrey Dean and Luiz André Barroso, *The Tail at Scale*: hedging, and why the slowest requests matter most.
- The source of [`httputil.ReverseProxy`](https://pkg.go.dev/net/http/httputil#ReverseProxy). After this part, you can read all of it.

## Caches, copies and leaders

- The [Redis protocol specification](https://redis.io/docs/latest/develop/reference/protocol-spec/): short and clear.
- Karger et al., 1997, *Consistent Hashing and Random Trees*: where the ring comes from.
- Gray and Cheriton, 1989, *Leases: An Efficient Fault-Tolerant Mechanism for Distributed File Cache Consistency*.
- Gilbert and Lynch, 2002: the proof of the CAP theorem. And Martin Kleppmann, *A Critique of the CAP Theorem*, on how to use it with care.
- Nishtala et al., 2013, *Scaling Memcache at Facebook*: stampedes, stale answers and leases, at a size that's hard to imagine.
- [Jepsen](https://jepsen.io/analyses): what happens to real databases when somebody cuts the cables.
- Kyle Kingsbury, [*The trouble with timestamps*](https://aphyr.com/posts/299-the-trouble-with-timestamps): why we never compare clocks.

## Logs and events

- Jay Kreps, [*The Log: What every software engineer should know about real-time data's unifying abstraction*](https://engineering.linkedin.com/distributed-systems/log-what-every-software-engineer-should-know-about-real-time-datas-unifying): why a log is the heart of so many systems.
- Pillai et al., 2014, *All File Systems Are Not Created Equal: On the Complexity of Crafting Crash-Consistent Applications*: what a crash
  really does to files, and how often programs get it wrong.
- The [Kafka documentation](https://kafka.apache.org/documentation/#design), its design part: partitions, consumer groups, and an idempotent
  producer.
- Chris Richardson, [*Transactional outbox*](https://microservices.io/patterns/data/transactional-outbox.html): the pattern of Part V, with
  its relatives.

## Finding and answering

- Lewis et al., 2020, *Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks*: where the name RAG comes from.
- Cormack, Clarke and Büttcher, 2009, *Reciprocal Rank Fusion outperforms Condorcet and individual Rank Learning Methods*: two pages, and the
  60 in our code.
- Malkov and Yashunin, *Efficient and robust approximate nearest neighbor search using Hierarchical Navigable Small World graphs*: the index
  we didn't need.
- The Postgres manual on [full-text search](https://www.postgresql.org/docs/current/textsearch.html).
- Python's [*Developing with asyncio*](https://docs.python.org/3/library/asyncio-dev.html): the mistakes everybody makes once.
- OWASP, [*LLM Prompt Injection Prevention*](https://cheatsheetseries.owasp.org/cheatsheets/LLM_Prompt_Injection_Prevention_Cheat_Sheet.html).

## Calling other people's servers

- [Standard Webhooks](https://www.standardwebhooks.com/): the format we use, with a short and good specification.
- OWASP, [*Server-Side Request Forgery Prevention*](https://cheatsheetseries.owasp.org/cheatsheets/Server_Side_Request_Forgery_Prevention_Cheat_Sheet.html).
- RFC 2104, [*HMAC: Keyed-Hashing for Message Authentication*](https://www.rfc-editor.org/rfc/rfc2104): eleven pages, from 1997, and still how
  it's done.

## Counting what happened

- Abadi, Madden and Hachem, 2008, *Column-Stores vs. Row-Stores: How Different Are They Really?*: what storing by column brings, step by step.
- Akidau et al., 2015, *The Dataflow Model*: when something happened, when it arrived, and what to say in between.
- The [Parquet format](https://parquet.apache.org/docs/file-format/): the column files that everybody uses. You'll recognise a lot.

## Agreeing on a list

- Ongaro and Ousterhout, 2014, [*In Search of an Understandable Consensus Algorithm*](https://raft.github.io/raft.pdf): the Raft paper. After Part IX, you can
  read all of it.
- Ongaro, 2014, *Consensus: Bridging Theory and Practice*: the long version, with asking first, confirmed reads and snapshots.
- Howard and Mortier, 2020, *Paxos vs Raft: Have we reached consensus on distributed consensus?*: how close Raft is to its older relative.
