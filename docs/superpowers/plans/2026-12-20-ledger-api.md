# Ledger API (project 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build a tested, production-style ledger API in Go, and the book part that teaches every line of it.

**Architecture:** One Go program, flat `package main` in `api/` (as in the inference engine's `server/`), talking to
Postgres. Handlers are methods on `*App`. All money movement goes through one function, `postTransfer`, inside one
database transaction. The book includes code from the source files through `ANCHOR` comments.

**Tech Stack:** Go 1.27, `net/http`, `log/slog`, `pgx/v5`, `golang.org/x/crypto/argon2`, PostgreSQL 18, mdBook 0.5.4,
mdbook-mermaid 0.17.1.

**Spec:** `docs/superpowers/specs/2026-12-20-ultimate-backend-engineer-design.md`

## Global Constraints

- The only Go dependencies are `pgx/v5` and `golang.org/x/crypto`. No ORM. Module: `github.com/hackingsage/ultimate-backend-engineer/api`.
- Money is an `int64` count of the smallest unit. Never a float. Currencies: `INR`, `USD`, `EUR`.
- Tests use a real Postgres through `TEST_DATABASE_URL` and fail, not skip, when it's missing.
- Every number in code, README or book was measured, with the machine named.
- The book assumes only basic Go and SQL syntax. Voice and boxes follow `Inference Engine/book/src/start/how-to-read.md`.
- Known limits on purpose are marked `shortcut: <limit>, <when to upgrade>`.
- Commits are local only. Never push or create a remote.

## Review Focus

1. Malformed id in a path (`/v1/accounts/abc`): 404, never 500. Test in Task 5.
2. Text containing a NUL byte, which Postgres rejects: 400, never 500. Test in Task 2.
3. A balance that would pass the `int64` limit: 422 `balance_limit`, nothing written. Test in Task 6.
4. Client disconnects while its transfer waits for a lock: nothing written, and a retry with the same key works. Test in Task 6.
5. Postgres unreachable while the server runs: `/healthz` 200, `/readyz` 503, other routes 503, and recovery without a restart. Test in Task 8.

## Files

| File in `api/` | Responsibility |
|---|---|
| `main.go`, `config.go` | Commands, environment variables, shutdown |
| `server.go` | `App`, routes, middleware |
| `problem.go` | Error responses, JSON decoding |
| `migrate.go`, `migrations/*.sql` | Schema and its runner |
| `auth.go` | Password hashing, tokens, `requireAuth` |
| `users.go`, `apikeys.go`, `accounts.go` | Handlers for those resources |
| `transfers.go`, `idempotency.go` | Money movement, deposits, replay |
| `entries.go` | History and cursors |
| `metrics.go`, `reconcile.go` | `/metrics`, books-balance check |
| `openapi.yaml` | API description |
| `cmd/loadgen/main.go` | Load generator |
| `dev-db.sql` | Creates the local role and databases |

## Before Task 1: the database

Arul installs PostgreSQL 18 and chooses the `postgres` password, which Claude never needs. Arul then runs
`dev-db.sql` once. It creates the role `api_dev` (password `api_dev`, local development only) and the databases
`api_dev` and `api_test`, both owned by it.

---

### Task 1: Skeleton, schema and test database

**Files:** Create `.gitignore`, `.gitattributes`, `api/go.mod`, `api/dev-db.sql`, `api/migrate.go`,
`api/migrations/0001_init.sql`, `api/helpers_test.go`, `api/migrate_test.go`

**Interfaces, produces:**
- `func migrate(ctx context.Context, pool *pgxpool.Pool) error`
- `func testPool(t *testing.T) *pgxpool.Pool`: creates a random schema in `TEST_DATABASE_URL`, sets `search_path`
  to it, migrates, and drops the schema in cleanup. `MaxConns` is 10.
- Tables:

| Table | Columns and rules |
|---|---|
| `users` | `id uuid default uuidv7()`, `email`, `password_hash`, `is_admin`, `created_at`; unique on `lower(email)` |
| `sessions` | `token_hash bytea` key, `user_id`, `expires_at` |
| `api_keys` | `id`, `user_id`, `name`, `token_hash` unique, `scope` in (`read`, `write`), `created_at`, `revoked_at` |
| `accounts` | `id`, `user_id` (null = system), `name`, `currency`, `balance bigint default 0`, `created_at`; check `user_id is null or balance >= 0`; one system account per currency |
| `transfers` | `id`, `kind` in (`transfer`, `deposit`), `from_account`, `to_account`, `amount > 0`, `memo`, `created_by`, `created_at`; check from and to differ |
| `entries` | `id bigint identity`, `transfer_id`, `account_id`, `amount <> 0`, `balance_after`, `created_at` |
| `idempotency_keys` | key (`user_id`, `key`), `request_hash bytea`, `status int`, `response bytea`, `created_at` |

- [ ] **Step 1:** `git init -b main`, then `go mod init` and `go get` the two dependencies.
- [ ] **Step 2: Write failing tests**
  - `TestMigrateTwice`: the second `migrate` returns nil and `schema_migrations` still has one row per file.
  - `TestMigrateConcurrently`: 5 simultaneous `migrate` calls on an empty schema all return nil.
  - `TestUserBalanceCannotGoNegative`: `update accounts set balance = -1` on a user account gives SQLSTATE `23514`; on a system account it works.
  - `TestEntriesAreImmutable`: `update` and `delete` on `entries` and `transfers` both give an error.
- [ ] **Step 3:** Run `go test ./...`. Expected: fails to compile, `undefined: migrate`.
- [ ] **Step 4:** Implement. Files are embedded and applied in name order in one transaction that first takes
  `pg_advisory_xact_lock`. A trigger raises on update or delete of `entries` and `transfers`.
- [ ] **Step 5:** Run `go test ./...` (passes), then again with `TEST_DATABASE_URL` unset (fails, naming the variable).
- [ ] **Step 6:** Commit: `API: schema, migrations, test database`.

### Task 2: HTTP foundation

**Files:** Create `api/config.go`, `server.go`, `problem.go`, `main.go`, `server_test.go`, `problem_test.go`

**Interfaces, produces:**
- `type App struct { pool *pgxpool.Pool; log *slog.Logger; ... }`, `func newApp(pool *pgxpool.Pool, log *slog.Logger) *App`,
  `func (a *App) routes() http.Handler`
- `type handler func(w http.ResponseWriter, r *http.Request) error`. The wrapper turns the error into a response.
- `type problem struct { Type, Title string; Status int; Code, Detail string }`, which implements `error`;
  `func fail(status int, code, detail string) error`
- `func decode(w http.ResponseWriter, r *http.Request, dst any) error`, `func writeJSON(w http.ResponseWriter, status int, v any) error`
- Config: `DATABASE_URL` (required), `ADDR` (default `127.0.0.1:8081`)

- [ ] **Step 1: Write failing tests**
  - `TestProblemShape`: an unknown route gives 404, `Content-Type: application/problem+json`, body has `type`, `title`, `status`, `code`.
  - `TestDecodeRejects`, a table: unknown field, two JSON values, wrong type, empty body, NUL byte in a string (400 each); body over 64 KiB (413).
  - `TestInternalErrorsAreHidden`: a handler returning `errors.New("secret")` gives 500 without `secret` in the body, and the log has it with the request id.
  - `TestPanicBecomes500`: the server answers the next request.
  - `TestRequestID`: each response has `X-Request-ID`. A client's own value is kept only if it matches `[A-Za-z0-9_-]{1,64}`.
- [ ] **Step 2:** Run and see them fail.
- [ ] **Step 3:** Implement. Server timeouts: header 5 s, read 10 s, write 15 s, idle 60 s. Each request's context ends after 10 s.
  Connection errors become 503 `unavailable`.
- [ ] **Step 4:** Run and see them pass. Commit: `API: server, errors, request limits`.

### Task 3: Users and sessions

**Files:** Create `api/auth.go`, `users.go`, `auth_test.go`

**Interfaces, produces:**
- `func hashPassword(ctx context.Context, pw string) (string, error)`, `func checkPassword(ctx context.Context, pw, encoded string) (bool, error)`
- `func newToken(prefix string) (token string, hash []byte)`: 32 random bytes; prefixes `ses_` and `key_`
- `type principal struct { UserID string; Admin bool; Scope string; Session bool }`
- `func (a *App) auth(scope string, h func(http.ResponseWriter, *http.Request, principal) error) handler`
- Test helpers: `newTestApp(t) *testApp`, `(*testApp) do(method, path, token string, body any) (status int, response []byte)`, `(*testApp) user(t) (id, token string)`

- [ ] **Step 1: Write failing tests**
  - `TestRegisterAndLogin`: 201, then 201 with a token and `expires_at` 24 hours ahead; the token works on `GET /v1/accounts`.
  - `TestRegisterValidation`: a bad email, or a password under 8 or over 128 characters, gives 422.
  - `TestDuplicateEmail`: `A@x.com` after `a@x.com` gives 409; 10 simultaneous registrations give one 201 and nine 409.
  - `TestLoginSameAnswer`: wrong password and unknown email give byte-identical 401 bodies apart from the request id, and both run one Argon2 check (count calls, don't time them).
  - `TestLogout`, `TestExpiredSession`: 401 afterwards.
  - `TestTokensAreStoredHashed`: no column in `sessions` contains the token.
- [ ] **Step 2:** Run and see them fail.
- [ ] **Step 3:** Implement. Argon2id with 19 MiB, 2 passes, 1 lane and a 16-byte salt, in the standard `$argon2id$...` text form.
  A semaphore of `runtime.NumCPU()` caps simultaneous hashes. Unknown emails are checked against a fixed dummy hash.
- [ ] **Step 4:** Run and see them pass. Commit: `API: users and sessions`.

### Task 4: API keys and scopes

**Files:** Create `api/apikeys.go`, `apikeys_test.go`. Modify `auth.go`.

**Interfaces:** Consumes `auth`, `newToken`. The three `/v1/api-keys` routes need a session, not a key.

- [ ] **Step 1: Write failing tests**
  - `TestAPIKeyLifecycle`: create shows the token once; list never shows it; after delete it gives 401.
  - `TestReadKeyCannotWrite`: `POST /v1/accounts` gives 403 `insufficient_scope`; `GET` works.
  - `TestKeyCannotMakeKeys`: 403 `session_required`.
  - `TestCannotDeleteOthersKey`: 404, and the key still works.
- [ ] **Step 2:** Run and see them fail. **Step 3:** Implement. **Step 4:** Run and see them pass.
- [ ] **Step 5:** Commit: `API: API keys with scopes`.

### Task 5: Accounts

**Files:** Create `api/accounts.go`, `accounts_test.go`

**Interfaces, produces:** `type account struct` with JSON `id, name, currency, balance, created_at`; helper `(*testApp) account(t, token, currency string) (id string)`

- [ ] **Step 1: Write failing tests**
  - `TestOpenAndListAccounts`: balance 0; the list has only your own.
  - `TestUnknownCurrency`: 422.
  - `TestOthersAccountIs404`: the body is identical to that of an id that doesn't exist, apart from the request id.
  - `TestMalformedAccountID`: `/v1/accounts/abc` gives 404.
- [ ] **Step 2:** Run and see them fail. **Step 3:** Implement. **Step 4:** Run and see them pass.
- [ ] **Step 5:** Commit: `API: accounts`.

### Task 6: Moving money

**Files:** Create `api/transfers.go`, `idempotency.go`, `transfers_test.go`, `races_test.go`

**Interfaces, produces:**
- `type transferRequest struct` with JSON `from_account, to_account, amount, currency, memo`; a deposit omits `from_account`
- `func postTransfer(ctx context.Context, tx pgx.Tx, kind, from, to string, amount int64, currency, memo, createdBy string) (transfer, error)`
- `func (a *App) idempotent(w http.ResponseWriter, r *http.Request, p principal, body []byte, fn func(pgx.Tx) (any, error)) error`
- Helper `(*testApp) deposit(t, account string, amount int64)`

- [ ] **Step 1: Write the failing demonstrations** in `races_test.go`. The broken versions live only in this file and are stepped by hand, so the result is the same every run.
  - `TestNaiveTransferLosesMoney`: two transactions read 100, then both write; the total is wrong.
  - `TestUnorderedLocksDeadlock`: A then B against B then A gives SQLSTATE `40P01`.
- [ ] **Step 2: Write failing tests** in `transfers_test.go`
  - `TestTransfer`: 201; both balances right; two entries that sum to zero, with correct `balance_after`.
  - `TestTransferRejected`, a table, each leaving balances and row counts unchanged: not enough money 422 `insufficient_funds`; amount 0, negative, or over 1,000,000,000,000 422; same account 422; currency mismatch 422; someone else's source 404; unknown destination 404; system account as destination 404; no `Idempotency-Key` 400; key over 255 characters 400.
  - `TestConcurrentTransfers`: 500 transfers both ways among 4 accounts from 20 goroutines. Every answer is 201 or `insufficient_funds`, the total is unchanged, and no balance is negative.
  - `TestSameKeyAtOnce`: 50 simultaneous identical requests give one transfer row and 50 byte-identical 201 bodies.
  - `TestKeyReusedWithDifferentBody`: 422 `idempotency_key_reused`. Two users may use the same key.
  - `TestFailedTransferCanRetry`: `insufficient_funds`, then a deposit, then the same key gives 201.
  - `TestDisconnectWhileWaiting`: the client cancels while another transaction holds the row lock; no transfer is written, and a retry with the same key gives 201.
  - `TestBalanceLimit`: a deposit into an account at `9223372036854775807` gives 422 `balance_limit`.
  - `TestDeposit`: 201 for an admin, 403 for others; the system account goes negative by the amount.
  - `TestViewTransfer`: 200 for either side, 404 for anyone else.
- [ ] **Step 3:** Run and see them fail.
- [ ] **Step 4: Implement.** The order inside the one transaction decides correctness:

```
insert into idempotency_keys ... on conflict do nothing     -- waits for an identical request in progress
  no row inserted: select the saved row; hash differs: 422; otherwise replay status and response bytes
select ... from accounts where id in (from, to) order by id for update
check owner, currency, balance
insert transfer; insert two entries; update both balances
update idempotency_keys set status, response
commit, and only then write the response
```

  The request hash is SHA-256 over method, path and raw body. Any error rolls everything back, the key included.
  Mark: `shortcut: idempotency keys are kept forever, delete old ones once the queue (project 2) can run the cleanup`.
- [ ] **Step 5:** Run `go test -race -count=3 -run 'Transfer|Key|Deposit|Balance|Disconnect|Deadlock' ./...`. Expected: passes, no race reports.
- [ ] **Step 6:** Commit: `API: transfers, deposits, idempotency`.

### Task 7: History, pagination and query plans

**Files:** Create `api/entries.go`, `entries_test.go`, `api/migrations/0002_entries_index.sql`

**Interfaces, produces:** `GET /v1/accounts/{id}/entries?limit=&cursor=` returns `{"entries": [...], "next_cursor": "..."}`;
`next_cursor` is missing on the last page. `limit` is 1 to 100, default 50. The cursor is base64url of the last entry's id.

- [ ] **Step 1: Write failing tests**
  - `TestPagesCoverEverythingOnce`: 125 entries in pages of 50, with new ones added between pages; the original 125 each appear once, newest first.
  - `TestBadCursorAndLimit`: a damaged cursor, `limit=0`, `limit=101` and `limit=x` each give 400.
  - `TestOthersEntries`: 404.
  - `TestEntriesUseIndex`: with 50,000 rows and `analyze`, `explain` names `entries_account_id_id_idx` and has no `Seq Scan`.
- [ ] **Step 2:** Run and see them fail. Save the `explain analyze` output from before the index, for chapter 8.
- [ ] **Step 3:** Implement: `where account_id = $1 and id < $2 order by id desc limit $3`, with an index on `(account_id, id desc)`.
- [ ] **Step 4:** Run and see them pass; save the plan from after. Commit: `API: account history with cursors`.

### Task 8: Running it

**Files:** Create `api/metrics.go`, `reconcile.go`, `ops_test.go`. Modify `main.go`, `server.go`.

**Interfaces, produces:**
- Commands `api serve | migrate | create-admin <email> | reconcile`. `create-admin` reads the password from standard input.
- `func reconcile(ctx context.Context, pool *pgxpool.Pool) ([]string, error)`: one line per mismatch. The command exits 1 if there are any.
- Metrics: `http_requests_total{route,method,status}`, `http_request_duration_seconds` histogram, `db_pool_connections{state}`. The route label is the pattern, never the raw path.

- [ ] **Step 1: Write failing tests**
  - `TestReconcileFindsDamage`: clean books give none; a balance changed by SQL is reported; so is a transfer whose entries don't sum to zero.
  - `TestMetrics`: counts match the requests made; `/v1/accounts/<uuid>` never appears as a label.
  - `TestHealthWithoutDatabase`: through a TCP forwarder that the test stops and restarts: `/healthz` 200, `/readyz` 503, `/v1/accounts` 503, then all recover.
  - `TestGracefulShutdown`: a request in progress finishes with 201 after shutdown begins, and new connections are refused.
  - `TestKillDuringTransfers`: build the real program, run transfers for 2 seconds, kill it, and `reconcile` finds nothing. Every transfer the client saw as 201 exists.
- [ ] **Step 2:** Run and see them fail. **Step 3:** Implement. Shutdown waits up to 15 s. `reconcile` reads in one `repeatable read` transaction.
- [ ] **Step 4:** Run and see them pass. Commit: `API: metrics, reconcile, shutdown`.

### Task 9: The contract

**Files:** Create `api/openapi.yaml`, `contract_test.go`

- [ ] **Step 1: Write failing tests**
  - `TestOpenAPIMatchesRoutes`: the set of method and path pairs in `openapi.yaml` equals the server's route table. A small line reader is enough; no YAML dependency.
  - `TestAccessMatrix`: for every route, the status with no login, a wrong token, a read key, another user, and the owner. A route missing from the table fails the test.
- [ ] **Step 2:** Run and see them fail. **Step 3:** Write the file. **Step 4:** Run and see them pass.
- [ ] **Step 5:** Commit: `API: OpenAPI description, access tests`.

### Task 10: Load generator and measurements

**Files:** Create `api/cmd/loadgen/main.go`, `main_test.go`

**Interfaces, produces:** `loadgen -url -accounts -concurrency -duration`. It prints requests per second, p50, p95, p99, and counts by status. The admin token comes from `LOADGEN_ADMIN_TOKEN`.

- [ ] **Step 1:** Write `TestPercentile`: for 1 to 100, p50 is 50 and p99 is 99; empty input gives 0. See it fail, implement, see it pass.
- [ ] **Step 2:** Measure with nothing else running, three alternating 15-second runs each: 2 accounts against 1,000 accounts, at concurrency 1, 8, 32 and 64. Run `reconcile` after each.
- [ ] **Step 3:** Save the raw output in `book/data/ledger-load.txt` with the date, machine and versions. Commit: `API: load generator and measurements`.

### Task 11: Book foundation and chapters 1 to 5

**Files:** Create `book/book.toml`, `mermaid.min.js`, `mermaid-init.js`, `check_links.py` (the last three copied from the
inference-engine book), `book/src/SUMMARY.md`, `README.md`, `start/{how-to-read,setup,big-picture}.md`,
`api/{first-request,http,schema,transactions,idempotency}.md`, `appendix/{glossary,decisions,reading}.md`.
Add `ANCHOR` comments to `api/*.go`.

Every chapter has a source and "you'll learn" line, at least two "pause and predict" boxes, one "common mistake", one
"what could be different", one "try it", and 3 to 5 exercises with folded solutions. Every command shown was run, and
its output is real.

- [ ] **Step 1:** Scaffold and write the opening chapters and the appendix pages.
- [ ] **Step 2:** Write chapters 1 to 5 with the spec's titles. Chapter 4 walks through both demonstrations in `races_test.go` before the fix.
- [ ] **Step 3:** Run `python book/check_links.py` and `mdbook build book`. Expected: no errors, and no `{{#include` left in `book/book/`.
- [ ] **Step 4:** Commit: `Book: opening and chapters 1-5`.

### Task 12: Chapters 6 to 10

**Files:** Create `book/src/api/{auth,api-design,indexes,operations,testing}.md`. Modify `SUMMARY.md` and the appendix.

- [ ] **Step 1:** Write them with the spec's titles. Chapter 6 covers why not JWT, and says login rate limiting waits for project 3. Chapter 8 shows Task 7's two plans. Chapter 10 uses only numbers from `book/data/ledger-load.txt`.
- [ ] **Step 2:** Run the checks from Task 11, and read the built pages in a browser.
- [ ] **Step 3:** Commit: `Book: chapters 6-10`.

### Task 13: README, CI and a clean-clone check

**Files:** Create `README.md`, `AGENTS.md`, `CLAUDE.md` (`@AGENTS.md`), `LICENSE` (MIT, Arul Tripathi), `.github/workflows/ci.yml`, `pages.yml`

- [ ] **Step 1:** Write them, modeled on the inference-engine repo. The README lists the nine projects and marks only the first as built. CI runs `go vet`, `go test -race` against a `postgres:18` service, and the book checks.
- [ ] **Step 2:** Clone the repo into a temporary folder and follow the README's quick start exactly, through one transfer.
- [ ] **Step 3:** Run everything one last time: `go vet ./...`, `go test -race ./...`, the link check, the book build.
- [ ] **Step 4:** Commit: `README, CI, notes for AI agents`. Tell Arul that the workflows have not run, since nothing is published.
