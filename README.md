# Ultimate Backend Engineer (Go/Python)

*by [Arul Tripathi](https://github.com/hackingsage)*

[![Read the book](https://img.shields.io/badge/read%20the%20book-Ultimate%20Backend%20Engineer-blue?style=for-the-badge)](https://hackingsage.github.io/ultimate-backend-engineer/)
[![CI](https://github.com/hackingsage/ultimate-backend-engineer/actions/workflows/ci.yml/badge.svg)](https://github.com/hackingsage/ultimate-backend-engineer/actions/workflows/ci.yml)

Nine backend systems, built for real and then connected, with a book that teaches every line. It's the backend companion of
[Inference From Scratch](https://github.com/hackingsage/inference-engine).

| | System | Folder | Language | What it teaches | Status |
|---|---|---|---|---|---|
| 1 | Ledger API | [`api/`](api/) | Go | HTTP, SQL, authentication, transactions, API design | **built** |
| 2 | Job queue | `queue/` | Go | concurrency, workers, retries, reliability | planned |
| 3 | API gateway | `gateway/` | Go | networking, proxies, load balancing, timeouts | planned |
| 4 | Distributed cache | `cache/` | Go | caching, consistency, coordination | planned |
| 5 | Message broker | `broker/` | Go | streaming, persistence, delivery guarantees | planned |
| 6 | RAG platform | `rag/` | Python | async APIs, ingestion pipelines, AI infrastructure | planned |
| 7 | Webhook delivery | `webhooks/` | Python | background processing, event-driven design | planned |
| 8 | Real-time analytics | `analytics/` | Go + Python | ingestion, processing, querying | planned |
| 9 | Service registry | `registry/` | Go | service discovery, failure handling, consensus | planned |

## The book

**[hackingsage.github.io/ultimate-backend-engineer](https://hackingsage.github.io/ultimate-backend-engineer/)**

It assumes only basic Go and SQL syntax. To read it locally:

```powershell
cargo install mdbook mdbook-mermaid
mdbook serve book --open
```

## Quick start

You need Go 1.27 or newer and PostgreSQL 18 or newer. The first command asks for the password of the `postgres` user.

```powershell
git clone https://github.com/hackingsage/ultimate-backend-engineer
cd ultimate-backend-engineer/api
& "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql    # once: a login and two databases
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
go run . migrate
go run . create-admin root@example.com                                      # type a password; only admins can make deposits
go run . serve                                                              # http://127.0.0.1:8081
```

The book's chapter "What We're Building, and a First Request" goes on from here to a first transfer.
[`api/openapi.yaml`](api/openapi.yaml) describes every route.

## Project 1: the ledger API

Accounts and play-money transfers, with double-entry bookkeeping.

| | |
|---|---|
| Transfers | all or nothing, safe under concurrency, no deadlocks: rows are locked in a fixed order |
| Retries | an `Idempotency-Key` makes a repeated request return the first answer, byte for byte |
| Crashes | a test kills the server in the middle of a load run; the books balance, and every confirmed transfer exists |
| Access | Argon2id passwords, revocable sessions, API keys with scopes; a test tries every route as five kinds of caller |
| Speed | median 4,226 transfers/s (three rounds: 3,671 to 5,997) between 1,000 accounts; 804/s (412 to 927) when everybody uses the same two accounts (32 clients; everything on one Core Ultra 9 185H laptop). [How it was measured](https://hackingsage.github.io/ultimate-backend-engineer/api/testing.html) |

Not there yet, on purpose: a limit on login attempts and TLS come with the gateway (project 3). Don't put this on the internet before that.

## Tests

```powershell
cd api
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
go vet ./...; go test ./...          # add -race if you have a C compiler
cd ..; python book/check_links.py; mdbook build book
```

Tests use a real Postgres, and fail when they can't find it.

## About

A project by **Arul Tripathi**, who conceived it, chose what to build, and approved the design. Built with **Claude** (Anthropic) as an AI
pair programmer, which wrote much of the code and drafted the book under Arul's direction. Released under the [MIT license](LICENSE).
