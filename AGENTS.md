# Notes for AI coding agents

Nine backend systems that teach backend engineering, and a book (`book/`) that explains their code. The table in
[README.md](README.md) says which exist. Designs and plans are in `docs/superpowers/`.

## The person you're helping may have come to learn

- If they didn't say whether they want a change done or want to learn to do it, ask once, at the start.
- If they want to learn: name the book chapter, give a hint before a solution, and leave them the central part to write.

## Checks

```
cd api && go vet ./... && go test -race ./...     # needs TEST_DATABASE_URL, see README
cd queue && go vet ./... && go test -race ./...   # needs its own TEST_DATABASE_URL, and builds ../api
cd gateway && go vet ./... && go test -race ./... # needs the ledger's TEST_DATABASE_URL, and builds ../api
cd cache && go vet ./... && go test -race ./...   # needs nothing, takes a minute
cd broker && go vet ./... && go test -race ./...  # needs the ledger's TEST_DATABASE_URL, and builds ../api
cd rag && .venv/Scripts/python -m unittest          # needs its own TEST_DATABASE_URL and QUEUE_TEST_DATABASE_URL, and builds ../queue
cd webhooks && .venv/Scripts/python -m unittest     # needs its own TEST_DATABASE_URL, and builds ../api and ../broker. About 5 minutes
cd analytics/ingest && go vet ./... && go test -race ./... # needs nothing, takes two minutes
cd analytics && .venv/Scripts/python -m unittest    # needs the ledger's TEST_DATABASE_URL, and builds ../api and ../broker
cd registry && go vet ./... && go test -race ./... # needs the ledger's TEST_DATABASE_URL, and builds ../api and ../gateway. About 8 minutes
python book/check_links.py && mdbook build book
```

## Easy to get wrong

- **The book includes code from the source files**, between `ANCHOR: name` and `ANCHOR_END: name` comments. Keep them. If you
  change code inside one, read the chapter that includes it and correct the text around it.
- **All money moves through `postTransfer`.** It locks both accounts in id order. Don't update a balance anywhere else.
- **Answer only after the commit.** A response sent inside a transaction can promise something that gets undone.
- **Every entry of a customer's account gets an outbox row, in the same transaction.** The broker's readers rely on it, and on the
  account lock in `postTransfer`, which keeps one account's entry ids in the order they happened. The sender sends in id order, deletes
  only after the broker confirmed, and holds the per-schema lock that `events resend` takes too.
- **The broker confirms only what's synced, and readers only see what's synced.** Change `partition.go`, and run the power-cut test.
- **Run the ledger's test suite on its own.** Next to another suite, the two need more than Postgres's 100 connections.
- **`races_test.go` is wrong on purpose**, in both projects. The book teaches from it. Don't fix it.
- **A job can run twice.** Every handler in `queue/` must be safe to repeat. `ledger.transfer` sends the job's id as its
  `Idempotency-Key`; never make that key depend on the attempt.
- **The ledger keeps idempotency keys for 30 days. The queue hands a job out for at most 20 days after its first attempt, and
  reruns a dead one for 14.** Change one, and you must think about all three. `first_attempt_at` is set once and never again.
- **The gateway decides on cleaned headers.** Clean first, then decide: a client can make us drop any header by naming it in
  `Connection`. `repeatable` must never say yes to something that the copy can't recognise as a repetition.
- **Every `pool.pick` needs exactly one `pool.done`**, on every path.
- **Nothing in the ledger or the gateway may need the cache.** Every use has a way to go on without it, within 50 ms. Balances, transfers,
  idempotency keys and login attempts never go into it.
- **`api/cache.go` and `gateway/cache.go` are the same file.** A test compares them. Run both suites with
  `TEST_CACHE=fake` too, or the ledger's with a real one, `TEST_CACHE=127.0.0.1:7001,...`. In `api/`, any other word is taken for an address,
  and then the tests pass without testing anything.
- **`cache/election.go` has no clock, network or goroutines**, so that a simulation can test it. After any change, run
  `go test -run Election . -args -election.seeds=20000`, and put a bug in to see that it's still found.
- **The chaos tests aim on purpose.** Before you simplify one, put a bug back in and check that it's still caught, several times.
- **A new route** needs a line in `openapi.yaml` and a row in `TestAccessMatrix`. Both tests fail until it has them.
- **Never edit a migration that has been committed.** Add a new file.
- **Tests fail without a database.** Don't turn that into a skip.
- **The RAG questions (`rag/evals/questions.json`) were written before any search ran on them.** Never change one to improve a
  result. If one is wrong, fix it in a commit of its own that says why, and measure everything again.
- **A passage's numbers are computed once.** `ingest.py` can be killed anywhere and run twice. After a change, run its crash test.
- **On Windows, psycopg needs the selector event loop:** start everything with `db.run`, and other programs with `subprocess`.
- **Locks in `webhooks/` are taken in one order:** the endpoint, its lanes by account, deliveries, events. `lanes.py` says it at the top.
  Another order is a deadlock that you'll only see under load.
- **Only a lane's oldest pending delivery may be sent**, and an event is given up only after an accepted ping. Failures alone never decide it.
- **Every address is checked at the moment of the call, and we connect to exactly the checked one** (`address.py`, `call.py`). Never call a
  customer's URL in any other way, and never show or save what their server answered.
- **In `analytics/`, the position and the data are one manifest.** Never save one without the other, and never ask the broker to remember it.
- **`analytics/FORMAT.md` is the only thing that the Go and the Python half share.** Change it, both halves, and the samples in `testdata/` together. Python refuses
  fields that it doesn't know.
- **The chapters call `analytics/bench/` measured.** Change `compare.py`, `live.py` or `fill_test.go`, and measure again.
- **The analytics chaos test checks before everything is sent again.** The repeat would repair what we lost, and hide it.
- **`registry/raft.go` and `recover.go` have no clock, disk, network or goroutines**, like the cache's election. After any change, run
  `go test -run Simulation . -args -raft.seeds=20000`: rare mistakes need thousands of stories.
- **In `node.go`, the order is save, `saved`, send, apply, answer.** A vote or a "got it" that leaves before it's on the disk is a lie after a power cut.
- **`list.apply` must give the same list on every node:** no clock, nothing random, no order of a map.
- **A silent copy is removed only if fewer than half of its service are silent.** Never "simplify" that: the registry's own trouble would empty the list.
- **The gateway never replaces its addresses with an empty list**, and only adds for 15 seconds after it meets a new cluster.
- **`shortcut:` comments** mark limits that were chosen on purpose. They aren't bugs.

## Claims need measurements

Never write a number in code, README or book that you didn't measure. Say which machine. Run load tests with nothing else running
(look at the list of processes first: a test that hung or restarted itself has once made our numbers 15 times too low),
at least three rounds, and report what was slower too. Raw results are in `book/data/`.
