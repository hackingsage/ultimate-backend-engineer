# API Gateway (project 3) Implementation Plan

**Goal:** A gateway in front of several ledgers that hides a dying copy from clients, never repeats an unsafe request, and limits abuse.

**Spec:** `docs/superpowers/specs/2026-12-21-api-gateway-design.md`. It has the numbers; this plan has the files, names and tests.

**Global constraints:** standard library only (`pgx` in tests, to make a schema for the real ledger). Flat `package main` in `gateway/`. Book, commit and
measuring rules as before. Tests fail without `TEST_DATABASE_URL` (the ledger's). Nothing is pushed without Arul's OK.

## Review focus

1. The client hangs up in the middle of a try: cancelled at the copy, and the breaker doesn't count it against the copy.
2. A copy breaks off in the middle of an answer: retried if nothing was sent to the client yet, otherwise the client sees a *broken* answer and never a shortened one that looks complete.
3. Paths such as `/v1/../metrics` and `/v1/%2e%2e/metrics` don't reach anything outside the route.
4. Many requests arrive while the breaker is waiting for its trial: exactly one goes through.
5. A copy answers 503 to a request that isn't repeatable: passed on as it is, not repeated.

## Files in `gateway/`

| File | Responsibility | Key names |
|---|---|---|
| `config.go` | JSON file, defaults, refusing a public address without TLS | `config`, `loadConfig(path)` |
| `gateway.go` | The life of a request | `gateway`, `ServeHTTP`, `forward` |
| `try.go` | One request to one copy; headers | `try`, `cleanHeaders`, `result` |
| `balance.go` | Copies, choosing, breaker, health checks | `copies.pick(tried, repeatable)`, `copies.done(c, trial, outcome)`, `watch` |
| `retry.go` | What may be repeated; the budget | `repeatable(r)`, `budget` |
| `limit.go` | Token buckets, client address | `limiter.allow(key)`, `clientAddress(r)` |
| `problem.go`, `metrics.go`, `devcert.go`, `main.go` | As their names say | |

## Tasks

1. **Ledger: login limit.** `migrations/0004_login_attempts.sql`, `users.go`, `openapi.yaml`. Tests: the 11th failure in 15 minutes is 429 with `Retry-After`; the same for an unknown email; 30 guesses at once check at most 10
   passwords; success resets; other emails, sessions and keys unaffected; it ends after 15 minutes.
2. **Forwarding.** Tests: method, path, query, body and headers arrive; hop-by-hop headers don't, in either direction; forged `X-Forwarded-*` are replaced; request ids; redirects and compressed answers pass through; 413;
   bad paths; large answers are streamed; an answer that breaks off.
3. **Timeouts.** Tests: no connection within 1 s; a frozen copy; a slow unrepeatable request gets the whole time; a client that hangs up.
4. **Balancing and breaker.** Tests with a fake clock: two-choices prefers the idle copy; `max_in_flight`; opens after 5, one trial, 1-2-4-5-5 s; health out after 2 and back after 1; nothing left gives 503.
5. **Retries.** Tests: the spec's table, row by row, counting what each copy received; the budget in an outage; Go's client doesn't resend by itself.
6. **Limits.** Tests: bucket arithmetic, `Retry-After`, /64, forged addresses, buckets forgotten, login paths.
7. **TLS, admin port, shutdown.** Tests: HTTPS with a `dev-cert`, HTTP/2; `/metrics` only on the private port; no public address without TLS.
8. **Second opinion:** random requests through ours and `httputil.ReverseProxy` to an echoing server.
9. **Chaos** with three real ledgers behind relays that can be frozen. With sabotage runs: retry everything, retry without a key, no breaker.
10. **Measurements:** overhead; 1, 2 and 3 copies; what clients see while a copy dies or freezes.
11. **Book**, then README, CI, AGENTS.md, clean clone.
12. **Independent review**, fixes, then ask Arul about pushing.
