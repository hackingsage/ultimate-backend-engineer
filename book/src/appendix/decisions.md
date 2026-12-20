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

**Why.** Logging out takes effect at once. We ask the database on every request anyway.

**What we gave up.** Other services can't check a token without asking us.

## 8. Tests fail without a database

**Decision.** If `TEST_DATABASE_URL` is missing, tests fail. They don't skip.

**Why.** A skipped test looks like a passing one.

**What we gave up.** `go test ./...` doesn't work in a fresh copy until Postgres is set up.
