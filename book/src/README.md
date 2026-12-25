# Ultimate Backend Engineer

> Nine backend systems in **Go** and **Python**, built from scratch and then connected: a ledger API, a job
> queue, a gateway, a cache, a message broker, a RAG platform, webhooks, analytics and a service registry.
> Every line is explained.

Hello, and welcome.

Most backend tutorials stop when the happy path works. You save a row, you read it back, and it feels finished.
Then two people press "Pay" at the same moment, or a phone loses signal just after the request left, or the
server's plug is pulled. This book is about those moments.

So we'll do something tutorials rarely do: we'll write the version that breaks, watch it lose money, and only then
fix it. By the end you'll know *why* each line of the real version is there, because you'll have seen what happens
without it.

## The nine systems

| | System | Language | What it teaches | |
|---|---|---|---|---|
| 1 | **Ledger API** | Go | HTTP, SQL, authentication, transactions, API design | **in this book** |
| 2 | **Job queue** | Go | concurrency, workers, retries, reliability | **in this book** |
| 3 | **API gateway** | Go | networking, proxies, load balancing, timeouts | **in this book** |
| 4 | **Distributed cache** | Go | caching, consistency, coordination | **in this book** |
| 5 | **Message broker** | Go | streaming, persistence, delivery guarantees | **in this book** |
| 6 | **RAG platform** | Python | async APIs, ingestion pipelines, AI infrastructure | **in this book** |
| 7 | **Webhook delivery** | Python | background processing, event-driven design | **in this book** |
| 8 | **Real-time analytics** | Go + Python | ingestion, processing, querying | **in this book** |
| 9 | **Service registry** | Go | service discovery, failure handling, consensus | **in this book** |

Each one runs alone. Later ones also use the earlier ones, over the network, the way real services do.

## Who this book is for

You know the *basic syntax* of Go: functions, structs, loops, `if err != nil`. You've seen a goroutine. You know
that `select name from users` reads a table. That's all. What an isolation level is, how a password should be
stored, why a timeout matters: we'll build those up from nothing.

## How this book was built

This is a project by **Arul Tripathi**, who conceived it, chose what to build, and approved the design. It was built
with **Claude** (Anthropic) as an AI pair programmer, which wrote much of the code and drafted this book under
Arul's direction.

The code and the book live in one repository. Go and SQL listings are pulled from the real source files when the
book is built, so a listing taken from `transfers.go` *is* `transfers.go`.

Every performance number was measured on one laptop: an Intel Core Ultra 9 185H with 32 GB of RAM, running
Windows 11. Yours will differ, and you should measure it yourself.

Ready? Start with [how to read this book](start/how-to-read.md).
