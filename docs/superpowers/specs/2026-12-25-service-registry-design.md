# Project 9, the service registry: design

Status: approved by Arul on 2026-12-25.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

The gateway has the addresses of three ledgers in a file. If a fourth one starts, or one moves, somebody has to edit that file and restart the
gateway. The registry is a list of who is where right now. Programs put themselves on it, and whoever wants to call them asks it, and hears about changes.

If nobody finds anybody without it, it mustn't fail when one machine does. So it runs on three nodes that agree with **Raft**. It teaches consensus:
how several machines that crash, and a network that loses and delays messages, can still act like one that never forgets. The cache (project 4) voted for
leaders, but could lose confirmed changes, and its leader could answer with old data if it was frozen at the wrong moment. Raft closes both gaps.

**Decided by Arul:** a program that goes silent is removed, but if half or more of a service's copies are silent, they stay on the list, marked "unsure".
The rest is Claude's proposal.

### Goals

- **A confirmed change is never lost** while a majority of the nodes keeps its disks, whatever is killed, cut off or delayed, power cuts included.
- **One order of changes.** All nodes go through the same changes in the same order. A confirmed read sees every change that was confirmed before it began.
- **A fault in the registry stops nobody.** Whoever has a list goes on with it.
- **Quick news:** the gateway knows a new copy within about a second. We measure it.
- **Any program, unchanged**, in Go, Python or anything else.

### Non-goals

- Changing the number of nodes, or their addresses, while they run. One node at a time may lose its disk and come back empty, though.
- DNS, settings, locks, or storing anything else.
- Choosing a copy, or checking whether it works. The gateway does both already.
- Following changes in the other programs. The queue's worker, webhooks and the analytics read an address once, when they start. `registry find` helps to fill it in.
- Encryption between the nodes. Like the broker, the registry belongs on a private network.
- Starting a program again when it dies. `run` isn't a supervisor.

### What would make it a failure

- Two leaders in one term, or two nodes that disagree about a confirmed change.
- A confirmed registration that's gone without a sign-off, a removal for silence, or an operator.
- Healthy ledgers that get no payments because the *registry*, or somebody's way to it, has a problem.
- A stranger who can put an address on the list, and so receives other people's payments.

## Approaches

What happens when a program goes silent?

| | Trade-off | |
|---|---|---|
| A. Remove it | Simple, and the list stays clean. If the registry's own network fails, all healthy programs vanish | Built first in the book, to watch it fail |
| B. The registry calls each program | Notices those that run but don't answer. It only knows what *it* can reach, so it has the same problem | |
| C. Remove, but be suspicious | A fault in the registry can't stop healthy programs. A bit more code, and dead addresses may stay longer | **Picked by Arul** |

## The pieces

`registry/`, in Go with the standard library only. One program, with these commands:

| | |
|---|---|
| `serve <config> <node>` | One node |
| `run --name ledger --url http://127.0.0.1:8081 [--ready /readyz] -- api.exe serve` | Starts a program and keeps it on the list |
| `find ledger` | Prints the URLs, one per line. `--one` prints a single one, for scripts |
| `forget ledger <id>` | An operator takes a copy off the list |
| `status` | The nodes: who leads, the term, how far each one is |

`dev.json` has three nodes: 127.0.0.1:8501 to 8503 for clients, 8601 to 8603 between the nodes, data in `data/a` to `data/c`.

Passwords come from the environment, as elsewhere: `REGISTRY_WRITE_PASSWORD` (register, sign off, forget), `REGISTRY_READ_PASSWORD`, `REGISTRY_PEER_PASSWORD`. A node listens
beyond its own machine only if all three are set. The write password also allows reading.

## Raft

**A core without surroundings.** Like the cache's `election.go`, the core has no clock, network, disk or goroutines. The caller tells it the time and
hands it messages; it returns messages to send, records to save, and entries that are now confirmed. It must never send a message that relies on a record before that record is synced.
That's what lets a simulation run it.

- **Terms and votes.** Randomised patience of 1 to 2 seconds, greetings every 200 ms. Term and vote are synced before a vote leaves the node. A vote goes only to a candidate whose log is at least
  as new.
- **Asking first (pre-vote).** Before a node raises its term, it asks whether it would win. The others say no if its log is older, or if they've heard from a leader within the last second. So a node that was cut off doesn't disturb a healthy leader when it comes back.
- **The log.** The leader appends, and a follower takes entries only if the one before them matches. An entry is confirmed when a majority has it on disk *and* it's from
  the leader's own term. A new leader begins with an empty entry of its term, because of that rule.
- **A leader steps down** when it learns of a higher term, and when it hasn't heard from a majority for 2 seconds. Then it refuses changes. The clock isn't needed for safety anywhere, only for progress.
- **Confirmed reads.** The leader notes how far the log is confirmed, makes sure with one round of greetings that it still leads, waits until its list is that far, and then answers. That closes the gap
  that the cache left: a leader that was frozen in between gets no majority for its round. A new leader answers them only once its first entry is confirmed.
- **Snapshots.** Every 10,000 entries, a node writes the whole list to a file and drops the older log. A follower that's too far behind gets the file.

**On disk**, one folder per node: `vote.json` (term and vote), `log` (one record with a CRC-32 for each group of entries that's synced together), `snapshot.json`. Each is replaced or extended so that a power cut leaves
the old state or the new one. A power cut can only damage the last record, because the next one is written after the sync. A damaged last record is dropped. One with a good record behind it stops the node with an error, because a node that forgets
what it promised is dangerous. (If the disk itself later spoils the very last record, we can't tell that from a power cut.) The broker's simulated disk (`crashfs_test.go`) is copied for the tests.

### A node without its disk

A node confirms entries and gives votes. If it comes back with an empty folder under its old name, it has forgotten both, and could help to elect a leader that misses a confirmed
change. So an empty node takes no part at first: no votes, and its confirmations don't count. The first thing it saves is that it's **recovering**, so that a restart doesn't make it look normal.
Then it asks **all** other nodes. Each answers as a *member* (with its term), as *new* (it has never voted and never saved an entry), or as *recovering*, and:

- **Nobody is a member yet:** this is the very first start. It becomes *new*, and may vote. So the first start needs all nodes.
- **All others are members, or new:** it lost its disk.
  1. It goes one term above the highest that it was told. Any vote of its own that mattered was given to a node that has at least that term.
  2. By that, today's leader learns of a higher term and steps down. The next one is elected without our node, so it has every confirmed entry.
  3. Our node counts again once it has saved everything up to and including the *first entry of such a leader's own term*. Less isn't enough: what the leader knows to be confirmed may lag behind what is.
- **One is a member and another is recovering:** two disks are gone. That's more than we promise. It waits, and says in the log what to do.

What to do is the same whenever a majority is lost for good: stop all nodes, empty all folders, and start again. Every `run` registers its program again within seconds, so the list fills itself. Meanwhile the gateway keeps
its own. Raft's care is for the time when it isn't an operator who decides.

## The list

An entry is a **copy**: the service's name, an id, a URL, and the state `ok` or `unsure`. `run` makes up a random id at each start. Changes that go through the log:

- **register** (name, id, URL). The same id again changes nothing. The same name and URL under a new id replaces the old copy: that program was restarted.
- **sign off** and **forget**.
- **unsure**, **back** and **removed**, which only the leader proposes.

Each change to a service gives it a new **version**, the number of the log entry. The first leader ever also logs a random **cluster id**. Limits: 1,000 names, 10,000 copies, and names like `[a-z0-9-]{1,63}`. A URL must be `http` or `https`, with a host, and without path, query or password.

### Silence

`run` sends a report every 5 seconds, which any node passes on to the leader. Reports don't go through the log: the leader keeps the times in memory. That's thousands of disk writes less, and what's lost is
only how long a silence has lasted.

1. **After 15 seconds** without a report, a copy becomes `unsure`. It stays on the list.
2. **After 30 seconds**, the leader decides. If *fewer than half* of the service's copies are silent, the silent one is removed. Otherwise it stays, and the leader looks again each second.
3. A report brings an `unsure` copy back to `ok`. One that was removed gets `404`, and registers again.
4. **For 15 seconds after any copy of a service came back**, none of that service is removed. When a network heals, some are heard before others, and the last ones mustn't suddenly look like a minority.

Why two steps? Reports come at different moments. When the network fails, six copies fall silent one after the other, within 5 seconds. With one step, the first is one of
six, and goes. The next is one of five, and goes. In the end, one or two are left. The 15 seconds in between are longer than the time between two reports, so all of them are counted.

Every copy starts afresh, as if it had just reported, when a leader is new, and when the leader notices that it was itself asleep (more than 2 seconds between two looks at the clock).

With one or two copies, one silent copy is already half. So it stays until it's back, replaced, signed off or forgotten, however long that takes. The same holds when three of six really died. That's the price of the rule, and whoever calls them must cope with a dead address.
`status` and a metric show how many are `unsure`.

## The API

JSON over HTTP on the client port, described in `openapi.yaml`, with a test that both agree.

| | |
|---|---|
| `PUT /v1/services/{name}/copies/{id}` | Register. `{"url": …}` |
| `POST /v1/services/{name}/copies/{id}/alive` | A report. `404` if it isn't on the list |
| `DELETE /v1/services/{name}/copies/{id}` | Sign off, or forget. Fine if it's already gone |
| `GET /v1/services/{name}` | The list, with `version` and `cluster` |
| `GET /v1/services` | All names, with how many copies are `ok` and `unsure` |
| `GET /v1/status`, `/healthz`, `/metrics` | For operators |

- **Changes and reports** go to any node, which passes them on to the leader. So a program that can reach *one* node isn't silent, even if its way to the leader is broken. If there's no leader, the answer is `503`, and the client tries the next node. A change is answered only once it's confirmed. If a leader steps down in between, the
  answer is `503` with "it may have happened", and repeating is safe, because the id makes register and sign-off repeatable.
- **Lists come from any node**, also without a majority. They may be a little old, and `in_touch: false` says that this node hasn't heard from a leader for 2 seconds. `?confirmed=true` gives a confirmed read, or `503`.
- **Waiting for news:** `?after=<version>&wait=30s` answers as soon as the service has a newer version, or after the time, with the same list. A node that's behind that version waits too, so nobody
  goes back in time. A node that loses touch with the leader answers at once. A name that never existed has version 0 and an empty list.

## `registry run`

It first makes sure that nothing listens at the URL yet: an older program there would answer in place of ours. Then it starts the program, waits until `--ready` answers 200 (without it: at once), registers, and reports every 5 seconds. It passes on the program's output and its exit code.

- **The program ends by itself:** sign off at once, then end with the same exit code.
- **`run` is told to stop, on Linux** (`SIGTERM`): sign off, wait 2 seconds so that the news gets around, then pass the signal on. **Ctrl+C**, on both systems, reaches both programs at the same moment, so `run` only signs off and waits for the
  program. On Windows, `run` never sends a signal itself: I tried it, and Python programs end without cleaning up.
- **The registry can't be reached:** the program runs anyway. `run` keeps trying, and says so in the log. It registers again when a report gets `404`, which is also how it notices a registry that was set up anew.
- **`run` itself is killed:** the program lives on, and its copy goes silent. A broken helper must not stop a healthy program.

A program that's frozen but not dead stays on the list, because `run` still reports. The gateway's own check of `/readyz` takes care of that.

## The gateway

Two new, optional settings: `"registry": {"addresses": [...]}` with `REGISTRY_READ_PASSWORD`, and `"service": "ledger"` in a route. `copies` stay as the start: they're used until the first list arrives, and may be left out if the route has a
service.

- Each copy has its own health check, which ends when the copy is taken out. Today they're started once, for a fixed list.
- One goroutine per route waits for news. When a list arrives, new URLs are added to the pool, missing ones are taken out, and those that stay keep their state (health, breaker, requests in progress). A copy that's taken out finishes its requests: `pool.done` works on it as before.
- **`unsure` copies are used like any other.** The health check and the breaker decide.
- **For 15 seconds after its first list with copies, or the first one of another cluster, the gateway only adds.** A registry that was just set up knows one ledger before it knows three.
- **An empty list never replaces one that has copies.** The gateway keeps the old addresses, remembers the new version, and logs a warning. If they really are all gone, calling them fails just the same.
- It ignores a list with an older version than its own, unless the `cluster` is another one: then the registry was set up anew, and versions begin again. It prefers a node that's in touch.
- If no node answers, it keeps its list and goes on asking, with pauses up to 5 seconds. **Nothing in the gateway waits for the registry**, neither a request nor the start.

Who can register a ledger receives payments and tokens. That's why writing has its own password, which the gateway doesn't have.

## Tests

- **Simulation:** three and five nodes, thousands of seeds: messages lost, doubled, delayed and reordered; nodes cut off, frozen, killed at every point between saving and sending, and wiped, one at a time. After each step: at most one leader per term, equal logs up to what's confirmed, nothing confirmed ever changes.
  Histories of changes and confirmed reads are checked for one possible order (linearizability). After the trouble ends, there's a leader again.
- **Planted mistakes**, each caught several times: a vote sent before it's synced; confirming an entry of an older term by counting; a vote for a candidate with an older log; reading without the round of greetings; a wiped node that votes at once, that counts too early, or that forgets in a restart that it was recovering; no pre-vote (it must disturb, not break).
- **Power cuts** on the simulated disk, at every write.
- **Silence:** with a clock in the test: one of six dies; all six come back one after the other; a program that reaches only one follower; all six fall silent spread over 5 seconds; the same with rule A, where only a few survive; a new leader; a leader that was asleep.
- **`run`** with real programs: exit codes, sign-off, killed `run`, registry away. On Windows and Linux.
- **The gateway:** adding, removing and keeping copies while requests run; an empty list; an older version; another cluster. Its existing tests and chaos test stay as they are.
- **Chaos:** three real nodes, ledgers started with `run` that come, go and move to other ports, a real gateway, and payments with idempotency keys. Nodes and ledgers are killed, and connections between nodes are cut. For 40 seconds, nobody can reach the registry at all. At the end: every confirmed payment exists once, the books
  balance, the gateway's list is the true one, and during the 40 seconds payments went on.

## Chapters

1. Who Is Where? A list in a file, a list in one program, and why three nodes; setting up and a first `run`
2. Agreeing Is Hard: a wrong version that copies changes to the others and loses a confirmed one
3. Terms and Votes: what the cache's voting lacked, and asking first
4. The Log: matching, confirming, and the entry of an older term
5. On Disk: what must be synced before which message, and power cuts
6. A Node Without Its Disk
7. Reading the Truth: the frozen leader, and reads that are allowed to be old
8. Snapshots, and Followers That Are Far Behind
9. Gone or Just Silent? Rule A takes a healthy system down, then C
10. Nobody Edits a File: the gateway, `run`, everything fails at once, and the end of the book: nine systems, and what to do next

## Done when

- Everything above works, and all tests pass, on Windows and on Linux.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- Measured on this laptop: registrations per second with one and with many clients, the time until a new leader takes changes after a kill, the time from `run` to the gateway's first request to the new copy, payments that failed while the registry was away, and how many copies the leader can hear from.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

Nothing to set up. The chaos test uses the ledger's test database, which exists.

## Left to the builder

File layout, message and record formats, how the nodes connect (as in the cache, or HTTP), metric names, log texts, the length of pauses that aren't given here, and chapter wording. If Raft's parameters turn out to be too tight on a busy laptop or in CI, they may grow, and the
measurements say so.
