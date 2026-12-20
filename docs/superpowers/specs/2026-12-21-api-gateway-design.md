# Project 3, the API gateway: design

Status: waiting for Arul's approval. Nothing is built yet.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

One program that stands between clients and several copies of the ledger. It teaches networking, proxies, load balancing and timeouts, and
above all how to stay up when something behind you is slow or gone.

**Decided by Arul:** Go, and our own proxy built on Go's HTTP library. The rest is Claude's proposal.

### Goals

- A client notices nothing when one copy of the ledger dies, as long as its request is safe to repeat.
- The gateway never makes an outage worse, and never turns one payment into two.
- It keeps the promises that the book has already made: a login limit, TLS, a retry budget, a circuit breaker, and `/metrics` out of reach.

### Non-goals

- Checking who the user is. The ledger does that.
- WebSockets and other upgrades, gRPC, response caching, changing bodies.
- Reloading the configuration without a restart, and finding copies by itself. The service registry (project 9) does the second.
- Rate limits shared by several gateways. Each has its own until the cache (project 4).

### What would make it a failure

- Repeating a request that wasn't safe to repeat.
- Believing anything a client says about itself, such as its address.

## Approaches

| | Trade-off | |
|---|---|---|
| A. Our own proxy on `net/http` | We write forwarding, balancing, retries and timeouts; Go reads and writes the HTTP | **Picked by Arul** |
| B. `httputil.ReverseProxy` | Least code and well tested, but hides what this project teaches | Used in tests, as a second opinion |
| C. Raw TCP with our own HTTP parser | The deepest lesson, but mostly about parsing, and easy to get dangerously wrong | |

## How it's run

`gateway/`, one program: `gateway serve config.json`. Only the standard library.

- **Public address:** `127.0.0.1:8000` by default. With a certificate and key it speaks HTTPS, and HTTP/2 comes with that. Without them it refuses to listen on
  anything but the machine itself.
- **Private address:** `127.0.0.1:8001` for its own `/healthz`, `/readyz` and `/metrics`.
- `gateway dev-cert` writes a self-signed certificate for trying out TLS.

The JSON file lists routes. Each has a path prefix, the copies behind it, timeouts and limits. For now there is one: `/v1/` goes to the ledger. Anything
else is 404, so the ledger's `/metrics` can't be reached from outside. The queue isn't listed: it is for our own programs.

## The life of a request

```
limits -> read body (64 KiB at most) -> choose a copy -> forward -> retry? -> stream the answer back
```

### Forwarding

- Removes the headers that concern only one connection (`Connection` and whatever it names, `Transfer-Encoding`, `Upgrade` and so on), in both directions.
- **Replaces** `X-Forwarded-For`, `-Host` and `-Proto`. What the client sent there is dropped, because anybody can write anything.
- Keeps or creates `X-Request-ID`, by the ledger's rules, so that one id leads through both logs.
- Small request bodies are held in memory, so they can be sent again. Answers are streamed.
- Doesn't follow redirects, and doesn't decompress.

### Choosing a copy

**The less busy of two random ones**, counted in requests in progress. A copy can be out for three reasons:

| Why | When it's back |
|---|---|
| Its `/readyz` failed twice in a row (asked every second, 500 ms limit) | after one success |
| **Circuit breaker:** 5 failures in a row: no connection, timeout, 502, 503 or 504 | one trial request after 1 s, then 2 s, and at most 5 s |
| It already has 100 requests in progress | when it has fewer |

If none is left, the client gets 503 with `Retry-After` at once. Waiting in line would only make a full system fuller.

### Retrying

| Situation | Retry on another copy? |
|---|---|
| No connection was made, so the request can't have arrived | any request |
| `GET`, `HEAD`, or a request with an `Idempotency-Key`: timeout, broken connection, 502, 503, 504 | yes |
| Anything else that may have arrived, such as `POST /v1/accounts` | never; 502 or 504, saying that it may have worked |
| 500 and every 4xx | never |

At most 2 retries, only while there's time left, and only within the **budget**: every request adds 0.1 to an account, and every retry costs 1. So in an
outage retries add a tenth to the traffic, and not triple it.

`DELETE` is not retried, although HTTP calls it repeatable: the second one would answer 404, and the client would think that the first had failed.

**The interesting case:** copy 1 is slow with a transfer, and the gateway retries it on copy 2 while copy 1 is *still working*. The ledger already handles it.
The second one waits for the first one's idempotency key, and then repeats its answer.

Go's own HTTP client sometimes resends requests by itself. That has to follow the same rules, and be seen by the budget, or be switched off.

### Timeouts

Connecting: 1 s. Everything together: 12 s, a little more than the ledger allows itself. One try: 4 s if the request may be repeated. If it may not, it gets all the time there is,
because giving up early would only leave the client guessing. When a client hangs up, the forwarded request is cancelled.

### Limits

Token buckets in memory. Going over gives 429 with `Retry-After`.

| Counted by | Default | Why |
|---|---|---|
| Client address, all requests | 100/s, bursts of 200 | Made-up tokens would otherwise each get a fresh allowance |
| Client address, login and registration | 10/min, bursts of 10 | Guessing passwords; each try costs the ledger 19 MiB and a core |
| Token (its hash) | 50/s, bursts of 100 | One customer shouldn't use up everybody's room |

IPv6 addresses count per /64, because one customer gets that many. Buckets that have filled up again are forgotten, so made-up addresses can't fill the memory.

## One change in the ledger

A limit per address doesn't stop somebody with a thousand addresses from guessing *one* person's password. So the ledger gets its own: **10 failed logins per email in 15 minutes**, then 429.

- It's counted in Postgres, so all copies share it, and counted **before** the password is checked, so that many guesses at once can't slip through.
- It also counts emails that don't exist. Otherwise the 429 would reveal who has an account.
- A successful login sets it back to zero. Sessions and API keys that exist go on working.
- **The price:** a stranger can lock you out of *logging in* for 15 minutes. The book says so, and what real systems do about it.

## Tests

With real copies of the ledger and a real Postgres. The ones that matter most:

- **Chaos:** three ledgers, thousands of transfers and reads. Copies are killed, and some are *frozen* by a relay that stops passing data, which is worse than dying. No safe request may fail while
  one copy is healthy, every transfer happens exactly once, and the books balance.
- A `POST /v1/accounts` whose answer gets lost is never sent twice. One whose connection was refused is.
- With every copy failing, the copies receive at most 10% more requests than the clients sent, plus a small fixed start.
- **Second opinion:** the same odd requests through our proxy and through Go's `ReverseProxy`. What arrives and what comes back must match, except where we differ on purpose.
- A client that lies in `X-Forwarded-For` gains nothing.
- The breaker sends exactly one trial request, even with many waiting.
- Tests that depend on luck are run with the bug put back in, several times, as project 2 taught us.

## Chapters

1. One Door: why a gateway, and a first request through it
2. Forwarding a Request: streams, headers, and what must not be passed on
3. Time Is a Budget: connect, try and total timeouts, and cancelling
4. Which One? Balancing, and why two random choices beat one
5. Dead, Slow or Busy: health checks and circuit breakers
6. Trying Again, Safely: what may be repeated, and the retry budget
7. Not So Fast: rate limits, addresses that lie, and logins
8. TLS: certificates, and what they prove
9. Pulling Plugs: killing and freezing, and measured results

## Done when

- Everything above works, and all tests pass with the race detector.
- The chapters are written with every claim tried out, the book builds, and the README's quick start works from a clean clone.
- Measured on this laptop: what the gateway adds to one request, throughput with 1, 2 and 3 ledgers, and what clients see while a copy dies. One laptop and one Postgres mean that three copies may *not* be
  faster. If so, the book says it.
- The book's earlier warnings about the missing login limit are updated.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

Nothing to install, and no new database.

## Left to the builder

File layout, names in the configuration file, metric names, and chapter wording.
