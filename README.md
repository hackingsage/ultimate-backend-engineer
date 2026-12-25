# Ultimate Backend Engineer (Go/Python)

*by [Arul Tripathi](https://github.com/hackingsage)*

[![Read the book](https://img.shields.io/badge/read%20the%20book-Ultimate%20Backend%20Engineer-blue?style=for-the-badge)](https://hackingsage.github.io/ultimate-backend-engineer/)
[![CI](https://github.com/hackingsage/ultimate-backend-engineer/actions/workflows/ci.yml/badge.svg)](https://github.com/hackingsage/ultimate-backend-engineer/actions/workflows/ci.yml)

Nine backend systems, built for real and then connected, with a book that teaches every line. It's the backend companion of
[Inference From Scratch](https://github.com/hackingsage/inference-engine).

| | System | Folder | Language | What it teaches | Status |
|---|---|---|---|---|---|
| 1 | Ledger API | [`api/`](api/) | Go | HTTP, SQL, authentication, transactions, API design | **built** |
| 2 | Job queue | [`queue/`](queue/) | Go | concurrency, workers, retries, reliability | **built** |
| 3 | API gateway | [`gateway/`](gateway/) | Go | networking, proxies, load balancing, timeouts | **built** |
| 4 | Distributed cache | [`cache/`](cache/) | Go | caching, consistency, coordination | **built** |
| 5 | Message broker | [`broker/`](broker/) | Go | streaming, persistence, delivery guarantees | **built** |
| 6 | RAG platform | [`rag/`](rag/) | Python | async APIs, ingestion pipelines, AI infrastructure | **built** |
| 7 | Webhook delivery | [`webhooks/`](webhooks/) | Python | background processing, event-driven design | **built** |
| 8 | Real-time analytics | [`analytics/`](analytics/) | Go + Python | ingestion, processing, querying | **built** |
| 9 | Service registry | [`registry/`](registry/) | Go | service discovery, failure handling, consensus | **built** |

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

Put the [gateway](#project-3-the-api-gateway) in front before anybody else can reach it: TLS and most limits are there.

## Project 2: the job queue

A service that keeps work for later and hands it to workers over HTTP. Its first customer is the ledger: scheduled transfers.

| | |
|---|---|
| Crashed workers | jobs are leased for 30 seconds at a time; a silent worker loses its job to another one |
| Failures | retries with growing, randomized waits; after the last one, the job waits for a person |
| Paying once | a job can run twice, but its id is the ledger's idempotency key |
| Chaos | a test kills servers and workers during 3,000 transfers; some payments are sent twice, exactly 3,000 arrive, and the books balance |
| Speed | 8 workers: median 5,899 empty jobs/s (three rounds: 5,655 to 5,905); a waiting worker has a new job after 1.7 ms. [How it was measured](https://hackingsage.github.io/ultimate-backend-engineer/queue/chaos.html) |

```powershell
cd queue
& "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql    # once: a login and two databases
$env:DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_dev"
$env:PRODUCER_TOKEN = "dev-producer-token"; $env:WORKER_TOKEN = "dev-worker-token-1"
go run . migrate
go run . serve                                                              # http://127.0.0.1:8082
```

The book's chapter "Work That Can Wait, and a First Job" adds a worker and a first scheduled transfer.
[`queue/openapi.yaml`](queue/openapi.yaml) describes every route.

## Project 3: the API gateway

One address in front of several copies of the ledger. Standard library only.

| | |
|---|---|
| A dying copy | killed three times under load: 0 of 73,558 transfers failed, 21 were quietly sent to another copy. [Details](https://hackingsage.github.io/ultimate-backend-engineer/gateway/plugs.html) |
| Retries | only what's safe to repeat, and at most a tenth of the traffic; otherwise an honest "it may have worked" |
| Choosing a copy | the less busy of two random ones, with health checks and a circuit breaker |
| Limits | per address, per token, and strict ones for logins; HTTPS with a certificate |
| Cost | about a quarter of a millisecond per request |
| Speed | three copies on one laptop are *not* faster than one: they share a machine and a database |

```powershell
# three ledgers, in the api folder
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
go build -o api.exe .
foreach ($port in 8081, 8083, 8084) { $env:ADDR = "127.0.0.1:$port"; Start-Process .\api.exe serve -WindowStyle Hidden }
# the gateway, in the gateway folder: http://127.0.0.1:8000
go run . serve dev.json
```

## Project 4: the distributed cache

A shared memory on three nodes that speaks Redis's protocol. The gateways can share their limits through it, and the ledger can remember whose token
it is. Neither needs it: if it's gone, they go on without. Standard library only.

| | |
|---|---|
| One leader | the nodes vote, and a leader without a majority stops; 100,000 simulated disasters, never two leaders |
| A dying node | about 2 seconds until its copy has taken over (eight times: 1.9 to 2.5 s); the ledger lost 0 of 275,681 requests meanwhile |
| Speed | about 90,000 reads/s from 32 clients, and 750,000 with 100 commands per trip, on one laptop. [Small print](https://hackingsage.github.io/ultimate-backend-engineer/cache/cables.html) |
| Worth it? | not on one machine: the ledger is [no faster with it](https://hackingsage.github.io/ultimate-backend-engineer/cache/tokens.html), so it's off by default |

```powershell
cd cache
go run . serve dev.json a     # and b and c, each in a terminal of its own
go run . cli 127.0.0.1:7001 SET greeting hello
```

## Project 5: the message broker

A log of events on disk that many programs can read, each at its own pace. It carries the ledger's events: every change of a customer's
balance. Standard library only.

| | |
|---|---|
| Saved | an event is confirmed only once it's on disk; a test cuts the power thousands of times and never loses a confirmed one |
| Never missing | the ledger writes each event into an outbox, in the same transaction as the transfer, and passes it on afterwards |
| Counted once | events can arrive twice; each carries the account's previous entry, so a reader skips duplicates and notices gaps |
| Chaos | a test kills the broker, the ledgers and the readers again and again, then throws the broker's disk away; the readers still know every balance exactly. [How](https://hackingsage.github.io/ultimate-backend-engineer/broker/killing.html) |
| Speed | 1,522 to 1,971 events/s when each waits for its own sync; 517,175 to 945,675 with 64 requests of 100 events in flight. The outbox costs the ledger about a tenth of its transfers per second. [Small print](https://hackingsage.github.io/ultimate-backend-engineer/broker/saved.html) |

```powershell
cd broker
go run . serve dev.json                                                      # http://127.0.0.1:9001
go run . cli produce http://127.0.0.1:9001 ledger.entries greeting '{\"hello\": 1}'   # Windows PowerShell needs the backslashes
go run . cli read http://127.0.0.1:9001 ledger.entries 0 0
```

To send the ledger's events there, start the ledger with `$env:BROKER_URL = "http://127.0.0.1:9001"`.

## Project 6: the RAG platform

Ask questions about your documents, and get answers that name their sources. Python; the first customer of the job queue from another language.

| | |
|---|---|
| Finding | by words, by meaning, and both: the right passage is among the first five for 23, 32 and 36 of 52 test questions about this book. [How it was measured](https://hackingsage.github.io/ultimate-backend-engineer/rag/measuring.html) |
| Reading in | through the job queue; a test kills workers at random, and no passage is missing, double, or computed twice |
| Answering | streamed from any OpenAI-style server, such as [our inference engine](https://github.com/hackingsage/inference-engine), with numbered sources; two at a time, eight in line, then an honest `429` |
| Honest limits | a small model can be confidently wrong and still cite a passage. [What we saw](https://hackingsage.github.io/ultimate-backend-engineer/rag/answering.html) |

The book's chapter [Asking Your Documents](https://hackingsage.github.io/ultimate-backend-engineer/rag/asking.html) has the whole setup.

## Project 7: webhooks

Customers register an address, and we call it when money moves on their accounts. Python; reads the message broker's events.

| | |
|---|---|
| Order | each account's news arrives in order at each address; when a call fails, only that account waits |
| Nothing lost silently | tried for three days; a ping tells one bad event from a dead server; everything can be sent again |
| Slow neighbours | news took about 150 ms from the transfer to the receiver, and 143 to 173 ms next to thirty servers that hang on purpose |
| Our own network | every address is checked at the moment of the call, and we connect to exactly the one we checked |
| Chaos | real ledger, real broker, programs killed ten times, servers that refuse, lie and hang: every balance and every order was right. [How](https://hackingsage.github.io/ultimate-backend-engineer/webhooks/everything.html) |
| Speed | 1,238 to 1,401 calls/s to ten or more addresses, 207 to 312 to a single one, with two senders on one laptop |

The book's chapter [Don't Call Us, We'll Call You](https://hackingsage.github.io/ultimate-backend-engineer/webhooks/first-call.html) has the whole setup.

## Project 8: real-time analytics

How much money moved in each minute, how big a usual transfer is, and who's busiest. A Go program turns the broker's events into column files of our
own format, and a Python program answers from them with NumPy. No database.

| | |
|---|---|
| Never twice | how far we've read is saved together with the data, in one step; an event that's sent again is recognised, even months later |
| Late events | each counts in the minute when it happened, and every answer says up to when it's probably complete |
| Fresh | a transfer was in the answer after 0.54 to 0.68 s (medians of three rounds), and never later than 1.12 s |
| Small | 27 bytes per event with 100,000 accounts, against 109 for PostgreSQL's table without its index |
| Quick | with 10 million events, 2 to 10 ms for an hour and 0.2 to 1.4 s for a month. PostgreSQL is as quick for an hour, and DuckDB quicker for most big questions. [The whole table](https://hackingsage.github.io/ultimate-backend-engineer/analytics/everything.html) |
| Chaos | two real ledgers, real broker, programs killed twelve times, one ledger silent for a while: every minute and every account was right |

The book's chapter [A Question the Ledger Shouldn't Answer](https://hackingsage.github.io/ultimate-backend-engineer/analytics/question.html) has the whole setup.

## Project 9: the service registry

A list of who is where, kept by three nodes that agree with our own Raft. Programs put themselves on it, and the gateway follows it, so nobody edits
addresses in a file any more.

| | |
|---|---|
| Never forgets | a change is confirmed once two of three nodes have it on their disks; the test cuts the power at every write |
| Agreement | a simulation plays thousands of disasters: messages lost, doubled and late, nodes frozen, killed, and without their disk |
| Suspicious | a silent copy goes after 30 s, unless half or more of its service are silent: then the trouble is probably ours, and everybody stays |
| `registry run` | starts any program and keeps it on the list; about 0.24 s later, the gateway sends it requests |
| Leader dies | another one takes changes after 1.0 to 1.8 s |
| Speed | 817 to 1,029 changes/s for one client that waits for each, 14,071 to 24,220/s for 100. Everything on one laptop. [How it was measured](https://hackingsage.github.io/ultimate-backend-engineer/registry/nobody.html) |
| Chaos | ledgers crash and move, nodes die, lose their disks and are cut off, and nobody reaches the registry for 40 s: every payment worked, exactly once |

The book's chapter [Who Is Where?](https://hackingsage.github.io/ultimate-backend-engineer/registry/who.html) has the whole setup.

## Tests

```powershell
cd api
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
go vet ./...; go test ./...          # add -race if you have a C compiler
cd ../queue
$env:TEST_DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_test"
go vet ./...; go test ./...          # about 20 seconds: one test kills programs at random
cd ../gateway
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
go vet ./...; go test ./...          # about 20 seconds: one test kills, freezes and mutes ledgers
cd ../cache
go vet ./...; go test ./...          # about a minute: one test cuts cables between real nodes. No database needed
cd ../broker
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
go vet ./...; go test ./...          # about a minute: one test kills the broker, ledgers and readers
cd ../rag
$env:TEST_DATABASE_URL = "postgres://rag_dev:rag_dev@127.0.0.1:5432/rag_test"
$env:QUEUE_TEST_DATABASE_URL = "postgres://queue_dev:queue_dev@127.0.0.1:5432/queue_test"
.venv\Scripts\python -m unittest     # about a minute and a half: one test kills workers at random. It builds the queue
cd ../webhooks
$env:TEST_DATABASE_URL = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_test"
.venv\Scripts\python -m unittest     # about five minutes: one test kills everything at random. It builds the ledger and the broker
cd ../analytics/ingest
go vet ./...; go test ./...          # about two minutes: tests cut the power again and again. No database needed
cd ..
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
.venv\Scripts\python -m unittest     # about a minute and a half: one test kills everything at random. It builds the ledger and the broker
cd ../registry
go vet ./...; go test ./...          # about four minutes: one test kills everything at random. It builds the ledger and the gateway
cd ..; python book/check_links.py; mdbook build book
```

Tests use a real Postgres, and fail when they can't find it. Run the ledger's suite on its own: next to another suite, they need more than
Postgres's 100 connections.

## About

A project by **Arul Tripathi**, who conceived it, chose what to build, and approved the design. Built with **Claude** (Anthropic) as an AI
pair programmer, which wrote much of the code and drafted the book under Arul's direction. Released under the [MIT license](LICENSE).
