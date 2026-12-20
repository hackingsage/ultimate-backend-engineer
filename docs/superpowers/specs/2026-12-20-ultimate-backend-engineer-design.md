# Ultimate Backend Engineer (Go/Python): design

Status: approved by Arul on 2026-12-20. Project 1 is next.

## What and why

One repo with nine backend systems, built for real, plus a book that teaches every line of them. It is the
backend counterpart of the inference-engine project and follows its format.

**Decided by Arul:** the nine projects, their order and languages, the name, the inference-engine format, and
"separate, then connected". Everything else here is Claude's proposal.

### Goals

- Each project runs, is tested, and makes sense alone.
- Later projects use earlier ones over the network, never by importing their code.
- The book assumes only basic Go, Python and SQL syntax.
- Every number in the code, README or book was measured, with the machine named.

### Non-goals

- Replacing Postgres, Redis, Kafka or Consul in production. The book compares ours with them honestly.
- Real money. The ledger in project 1 uses play money only.
- A frontend, unless a later project's design calls for one.
- Publishing. Everything stays local until Arul says otherwise.

### What would make it a failure

- Nine shallow demos. Each project must show the hard part failing (a race, a crash, a split brain) and then fix it.
- Starting project N+1 while project N has missing chapters or failing tests.

## Approaches considered

| | Trade-off | |
|---|---|---|
| A. Nine separate projects | Read in any order, but feels like nine demos | |
| B. One big system | Impressive, but nothing is complete until late and no piece can be learned alone | |
| C. Separate, then connected | Each runs alone; costs some connecting work | **Picked by Arul** |

## The nine projects

| # | Folder | Language | What it is | The hard part it teaches | Connects to |
|---|---|---|---|---|---|
| 1 | `api/` | Go | A ledger API: accounts and money transfers | Transactions, idempotency, auth | - |
| 2 | `queue/` | Go | Job queue stored in Postgres, many worker processes | Leases, retries, crashed workers, dead letters | Runs the ledger's scheduled transfers |
| 3 | `gateway/` | Go | Reverse proxy and load balancer | Timeouts, retry budgets, circuit breaking, rate limits | Fronts several copies of `api/` |
| 4 | `cache/` | Go | Sharded, replicated in-memory cache speaking the Redis protocol | Eviction, stale reads, split brain and fencing | Shared rate-limit counters for `gateway/` |
| 5 | `broker/` | Go | Partitioned, append-only log on disk | fsync, crash recovery, consumer groups, delivery semantics | Carries ledger events, through an outbox added to `api/` |
| 6 | `rag/` | Python | Document ingestion, retrieval and answers | Async APIs, backpressure, ingestion that can resume, evals | Ingestion through `queue/`; answers from the inference engine's OpenAI-style API |
| 7 | `webhooks/` | Python | Signed webhook delivery to customers' URLs | Retries per endpoint, ordering, replay, blocking internal addresses | Consumes ledger events from `broker/` |
| 8 | `analytics/` | Go + Python | Go ingests events, Python processes and queries them | Windows, late events, columnar storage | Consumes the same events |
| 9 | `registry/` | Go | Service registry built on Raft | Consensus, failure detection, health checks | `gateway/` finds every service through it |

Two threads run through the book:

- **One domain.** Ledger events created in project 1 flow through projects 2, 3, 5, 7 and 8.
- **Failover.** Project 4 shows simple failover going wrong. Project 9 solves it properly with Raft.

Each of projects 2 to 9 gets its own short design, approved before it is built. This table is direction, not
their spec.

## Repo

```
api/ queue/ gateway/ cache/ broker/ rag/ webhooks/ analytics/ registry/    created when each project starts
book/                  mdBook, one part per project
.github/workflows/     CI and Pages; they first run when the repo is published
README.md  AGENTS.md  CLAUDE.md  LICENSE (MIT)
```

- Each Go project has its own `go.mod`, and each Python project its own `pyproject.toml`. No shared library.
- Few dependencies: write by hand what the project teaches, and use a library for the rest.
- `CONTRIBUTING.md` and issue templates wait until publishing.
- Code and book are finished together. One set of commits per project.

## The book

Title: **Ultimate Backend Engineer**. Same tools and voice as *Inference From Scratch*: mdBook with mermaid,
code included from source files through `ANCHOR` comments, "pause and predict", "common mistake", "what could be
different" and "try it" boxes, exercises with folded solutions, and a link checker.

It opens with How to Read This Book, Setting Up, and The Big Picture. It ends with a glossary, decision log and
reading list, which grow with each project. Expect 6 to 10 chapters per project, about 70 in all.

## Project 1: the ledger API

A ledger is the pick because transactions matter in it: a bug loses or creates money, and a test can prove it.

### What it does

| Endpoint | Does |
|---|---|
| `POST /v1/users` | Register |
| `POST /v1/sessions`, `DELETE /v1/sessions/current` | Log in, log out |
| `POST`, `GET /v1/api-keys`, `DELETE /v1/api-keys/{id}` | Manage API keys with `read` or `write` scope |
| `POST`, `GET /v1/accounts`, `GET /v1/accounts/{id}` | Open and view your accounts |
| `GET /v1/accounts/{id}/entries` | History, newest first, with cursor pagination |
| `POST /v1/transfers`, `GET /v1/transfers/{id}` | Move money, view a transfer |
| `POST /v1/deposits` | Admin only: put play money into an account |
| `GET /healthz`, `/readyz`, `/metrics` | Operations |

The program has four commands: `api serve`, `api migrate`, `api create-admin`, and `api reconcile`, which checks
that the books balance.

### Rules

- **Money** is an integer count of the smallest unit (paise, cents). Never a float. Each account has one currency,
  and both sides of a transfer must match. No currency conversion.
- **Double entry.** A transfer writes two entries that sum to zero. Deposits come from a system account per
  currency, the only kind allowed to go negative. Entries are never changed or deleted.
- **Balance** is stored on the account and updated in the same transaction as the entries. A database constraint
  stops user accounts going below zero, whatever the Go code does.
- **Locking.** A transfer locks both accounts in id order, so opposite transfers can't deadlock. The book first
  shows the lost update and the deadlock happening.
- **Idempotency.** `POST /v1/transfers` and `/v1/deposits` require an `Idempotency-Key`. The key, a hash of the
  request, and the response are saved in the same transaction as the transfer. The same key and body replays the
  saved response; the same key with a different body gets 422. A failed transfer saves nothing, so it can be retried.
- **Access.** You can send only from accounts you own, to any account. Someone else's account reads as 404, not 403,
  so ids can't be probed.

### Auth

- Passwords are hashed with Argon2id. Simultaneous hashes are capped so logins can't exhaust memory.
- Sessions and API keys are random tokens, stored only as SHA-256 hashes, and can be revoked at once. Sessions expire
  after 24 hours. The book explains why not JWT here, and when JWT is the better choice.
- A login gives the same answer, in about the same time, whether the email or the password was wrong.
- Login rate limiting comes with the gateway in project 3. The book says so plainly.

### How it's built

- Standard library `net/http` routing and `log/slog`. Dependencies: `pgx` (Postgres driver) and
  `golang.org/x/crypto` (Argon2id). SQL is written by hand, with no ORM.
- Migrations are numbered `.sql` files built into the program and applied by a small runner that takes a lock, so two
  copies can't migrate at once.
- Errors use the standard problem-details format (RFC 9457). Request bodies have a size limit and unknown fields are
  rejected.
- `openapi.yaml` describes the API, and a test checks that its routes match the server's.
- Server timeouts, a request id in every log line, and graceful shutdown that finishes requests in progress.

### Tests

They use a real Postgres through `TEST_DATABASE_URL` and **fail, not skip,** when it's missing. A skipped test that
looks green was a known trap in the inference-engine repo. The ones that matter most:

- Hundreds of concurrent transfers in both directions: total money unchanged, no negative balance, no deadlock.
- The same idempotency key sent many times at once: exactly one transfer.
- The process killed in the middle of a load run: `api reconcile` still passes.
- Every endpoint as the wrong user, with the wrong scope, and with no login.

### Chapters

1. What We're Building, and a First Request
2. HTTP Done Carefully: routing, limits, timeouts, errors
3. Tables, Constraints and Migrations
4. Transactions: losing money on purpose, then fixing it
5. Retries Without Double Payment: idempotency
6. Who Are You? Passwords, sessions and API keys
7. Designing an API People Can Live With: pagination, errors, versioning, OpenAPI
8. Indexes and Query Plans
9. Running It: logs, metrics, shutdown
10. Testing and Load Testing, with measured results

### Done when

- Every endpoint and rule above works, and the tests pass, including with Go's race detector where it can run.
- All ten chapters and the opening chapters are written, the book builds, and its links check out.
- The load-test numbers in the book come from this laptop.
- The README's quick start works from a clean clone.

## Constraints

- Windows 11, Go 1.27, Python 3.13, mdBook 0.5.4. No Postgres and no Docker installed today.
- **PostgreSQL 18 or newer is needed**, because the ids use its built-in `uuidv7()`. A normal Windows install is the
  pick: lighter than Docker Desktop and simpler for readers. Arul confirms the exact download first.
- CI uses a Postgres container on GitHub's Linux machines.

## Left to the builder

Package layout inside `api/`, exact column names, metric names, and chapter wording.
