# Project 4, the distributed cache: design

Status: waiting for Arul's approval. Nothing is built yet.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

A fast shared memory on several nodes. It teaches eviction, spreading keys, copies that lag behind, and the question that everything in distributed
systems comes back to: **who is in charge, and how does everybody know?**

**Decided by Arul:** Go, and nodes that vote before a copy takes over. The rest is Claude's proposal.

### Goals

- At no moment do two nodes both accept changes for the same keys.
- Losing one node of three costs a pause of a few seconds, and not the data on it, apart from the last moments.
- Losing the *whole* cache costs speed only. The gateway and the ledger go on working.

### Non-goals

- Keeping data safe. Everything in a cache must be replaceable. Project 9 is where nothing may get lost.
- Being Redis: no lists, sets, scripts, transactions or subscriptions, and not its cluster protocol.
- Changing the number of nodes while running. The list is in a file, and changing it means a restart.
- Encryption between nodes. They belong on a private network, and the book says so.

### What would make it a failure

- Two leaders at once, or a deposed leader that goes on answering.
- A balance read from the cache, anywhere.
- Somebody becoming an admin by writing to the cache.

## Approaches

What happens when a node dies?

| | Trade-off | |
|---|---|---|
| A. Nothing automatic | Simplest; part of the cache is empty until the node returns | |
| B. The nodes vote | A copy takes over only with a majority, and a leader without one steps down; a pause of a few seconds | **Picked by Arul** |
| C. The copy decides alone | Fastest, and can lead to two leaders | Built as a demonstration that fails |

## One node

`cache/`, one program: `cache serve config.json`, plus `cache cli` for typing commands. Only the standard library. The tests also use a well-known Redis client library, to check
that it understands us.

- **Protocol:** RESP2, what Redis speaks. `PING`, `AUTH`, `GET`, `SET` (with `EX`, `PX`, `NX`, `XX`), `DEL`, `EXISTS`, `EXPIRE`, `PEXPIRE`, `TTL`, `PTTL`, `INCR`, `INCRBY`, `DBSIZE`,
  `INFO`, and enough of `COMMAND` and `HELLO` for clients that ask. Pipelining works.
- **One command of our own:** `TAKE key per_minute burst` takes a token from a bucket, and answers whether there was one and how long to wait. It has to be one command, because reading, deciding and writing in three would be the lost update again.
- **Expiry:** checked on every read, and a background task looks for forgotten ones.
- **Eviction:** a limit in bytes, 256 MiB by default. When it's reached, the key that wasn't used for longest goes.
- **Limits:** keys up to 512 bytes, values up to 1 MiB, and a cap on connections and on what one client may leave unread. Project 3 taught us to ask who can make us hold something.
- **Access:** a password. Without one, a node listens only on its own machine.

## Several nodes

Three or more, all listed in the configuration file. Ports 7001 to 7003 for clients, 7101 to 7103 between nodes.

**Which node has a key?** Keys belong to **shards**, as many as there are nodes, through consistent hashing with many points per shard. Adding a fourth node moves about a quarter of the keys, and not nearly all of them. The book shows the simple way, `hash % n`, first.

**Each shard has a leader and one copy**, on the next node in the list. The leader does all reads and writes, and sends every change to the copy *without waiting*. So the last changes before a crash can be lost.

- It sends **results and not commands**. "Take a token" depends on the time, and would come out differently on the copy.
- Expiry travels as time left, not as a time of day, because two machines never agree on the time.
- A copy that was away gets everything anew, and throws away what it had.

**Any node can be asked.** One that isn't the leader passes the command on, once. A client that knows the layout goes to the right node directly.

## Who is in charge

Each shard has an **epoch**, a number that goes up with every new leader.

**The leader's lease.** Every 200 ms, the leader greets all nodes, and they confirm. If for one second fewer than a majority have confirmed, it stops answering for that shard, reads included. It counts from when it *sent* the greeting.

**Taking over.** When a copy hasn't heard from its leader for 2 seconds, it asks every node for its vote for the next epoch. It needs a majority of *all* nodes, and not only of those that answer. A node says yes only if

- it hasn't heard from the current leader for 2 seconds either, and
- it hasn't voted in this epoch before. Votes are written to disk before they're given, because a node that restarts must not vote twice.

**After a restart** a node has forgotten whom it supported a moment ago. So it doesn't vote for its first 2 seconds. And nobody starts as a leader, not even the one that led before: it has to be elected
like anybody else. That's also how the very first leader is chosen.

**Why it's safe:** a majority that has promised for 2 seconds to support the old leader can't elect a new one, and the old one has stopped after 1 second. Nobody compares clocks between machines. They only have to run at about the same speed.

**The old leader comes back** as the copy. Changes with an old epoch are refused everywhere.

**With three nodes, one may fail.** With two gone, there's no majority, and the remaining one stops answering for every shard. That's the price of never having two leaders.

A process can be frozen *between* checking its lease and answering. The check is repeated just before the answer goes out, which makes the gap tiny, and not zero. The book says so, and project 9 does better.

## Used by the gateway

Optional, in `gateway/`'s configuration: addresses and password of the cache. Then all limits use `TAKE`, and several gateways share them.

If the cache doesn't answer within 50 ms, or at all, the gateway counts by itself as before, and asks the cache again a second later. **Better a limit that is too generous for a moment than a gateway that stands still.**

Tokens go into the cache only as hashes.

## Used by the ledger

Optional. The answer to "whose token is this?" is remembered for **5 seconds**, and never longer than the session itself.

**Staying honest about logging out.** Part I promises that it works at once. Deleting the remembered answer isn't enough: a request that has just read the old state from Postgres could store it again a moment later. So logging out *writes* a marker, "this one is over", which lives for longer than any answer, and an answer is only ever stored where there's
nothing yet (`SET … NX`). What remains: if the marker itself is lost in a takeover, a logged-out token can work for up to 5 more seconds. The book shows both.

**Sealed answers.** What's stored says who somebody is, and whether they're an admin. Whoever can write to the cache could write themselves an admin. So the ledger signs each answer, together with the token it belongs to and its time, with a key that only the ledgers have. An answer with a wrong signature counts as none.

**The rush.** When a much-used answer expires, hundreds of requests want it at the same moment. In each ledger, one fetches it and the others wait for that one.

**Never from the cache:** balances, transfers, idempotency keys, login attempts.

If the cache is away, the ledger asks Postgres as before. After a failure it leaves the cache alone for a second, so that a dead cache doesn't slow down every request.

## Tests

- **Two leaders, on purpose:** the version in which the copy decides alone. Cut the network, and both sides accept changes.
- **Chaos:** three real nodes with relays between them that can cut, freeze and mute. Clients count with `INCR`. For each shard, the times at which different nodes confirmed changes must never overlap. While a majority can talk, the pause stays under a limit.
- The same with the bugs put back in, several times: votes that aren't saved, a majority of those who answered, no lease, counting the lease from the answer.
- Random commands against a simple model, and the same ones through a real Redis client library.
- Eviction and memory: the estimate must be close to what the process really uses.
- **The ledger:** logging out while many requests use the token, forged and swapped answers, a rush of 500 requests that causes one query.
- **The gateway:** two gateways let through as much as one. With the cache killed and frozen, no request fails because of it.
- The chaos tests of the earlier projects must still pass, with the cache switched on.

## Chapters

1. Remembering on Purpose: what a cache is for, and what must never be in one
2. Speaking Redis: a protocol by hand, and pipelining
3. Forgetting Well: expiry, eviction, and counting bytes
4. Which Node? Consistent hashing
5. A Copy That Lags Behind: replication, and results instead of commands
6. Two Kings: what goes wrong when the copy decides alone
7. Voting: epochs, leases and majorities
8. Shared Limits: the gateway, `TAKE`, and failing well
9. Whose Token Is This? Stale answers, sealed answers, and the rush
10. Cutting Cables: partitions, and measured results

## Done when

- Everything above works, and all tests pass with the race detector, with and without the cache.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- Part I's text about logging out, and the gateway's about limits, are still true or corrected.
- Measured on this laptop: commands per second with and without pipelining, the length of a takeover, what the ledger and the gateway gain or lose. On one laptop, asking Postgres may be nearly as fast as asking the cache. If so, the book says it.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

Nothing to install, and no new database.

## Left to the builder

File layout, message format between nodes, metric names, the number of points per shard, and chapter wording.
