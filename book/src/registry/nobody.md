# Nobody Edits a File

> **Source:** `registry/run.go`, `gateway/registry.go`, `registry/chaos_test.go`, `book/data/registry-bench.txt` · **You'll learn:** how a program says goodbye, how
> a gateway follows a list without trusting it blindly, what happens when everything fails at once, what you'd use at work, and what nine systems have in common.

Three nodes agree on a list, and [the last chapter](silence.md) made them careful with programs that say nothing. Now the two ends: the programs that get onto the list, and the gateway that reads it. When both work, nobody has to edit [that file](who.md#a-list-in-a-file)
any more.

## The life of a program

`registry run` stays next to the program that it started, from the first moment to the last:

```go
{{#include ../../../registry/run.go:run_program}}
```

`startKeeping` starts a goroutine that registers the program once it's ready, and then reports every 5 seconds. It logs when something goes wrong with the registry, and that's all it does about it. The program runs on. Read the loop once more with that in mind: only two things matter in it, that the program has
ended, or that we were told to stop.

On Linux, a program is asked to stop with a signal, `SIGTERM`. Then the order is: first sign off, then wait 2 seconds until the news has got around, and only then stop the program. So the gateway sends it nothing new while it's finishing.

And when `run` ends, it does so with the program's own exit code. Whoever started it can't tell the difference.

## Three seconds for a goodbye

When a program has ended, it must go from the list. That sounds easy:

```go
{{#include ../../../registry/run.go:say_goodbye}}
```

`limit` is how long we try. At first, that was always 3 seconds. All tests were green, and so was the big one at the end of this chapter, on its first complete run. It writes down how long each step took until the list was right again. Two of its lines were these:

```text
a node loses its disk                                         33.8 s, 10923 payments
a node loses its disk                                          1.8 s, 590 payments
```

> [!IMPORTANT]
> **Pause and predict**
>
> It's the same step, twice. The test allowed 40 seconds, so both passed. In this step, a node loses its disk, and at about the same time, a ledger crashes. What takes more than 30 seconds in this registry?

A silent copy is [removed after 30](silence.md). So the dead ledger hadn't been signed off at all. It had stayed on the list until the rule for silence found it.

A node without its disk makes the leader [step down](lost-disk.md), and the others need a second or two to elect a new one. `run` asked during that time, was told "there's no leader now", tried again and again, and gave up after 3 seconds. That was a little too early. With one or two ledgers, it would have been
worse: [those are never removed](silence.md).

We repeated only this step. With 3 seconds, 12 of the repetitions took 33 to 34 seconds, within 9 minutes, and all others less than 4. Today, `run` tries for 8 seconds once its program has ended, since nobody is waiting for anything then. In 60 repetitions, the slowest took 3.6 seconds. And the test now allows 20 seconds
instead of 40, less than the rule for silence needs.

> [!WARNING]
> **Common mistake: a second safety net that hides a hole in the first**
>
> The rule for silence repaired what the sign-off had missed, and the test saw a list that was right in the end. In [Part VIII](../analytics/everything.md#first-look-then-repair), a test did the same by sending everything twice. If two mechanisms can reach the same result, a test has to see *which one* did.

## The gateway listens

The gateway gets two new settings, and loses its list of copies:

```json
{{#include ../../../gateway/dev-registry.json}}
```

For each route with a `service`, one goroutine asks a node: "I know version 3. Tell me when there's a newer one." The node [holds the question](reading.md) for up to 30 seconds. When a list arrives, the gateway has to decide what to do with it:

```go
{{#include ../../../gateway/registry.go:use}}
```

It doesn't believe everything. There are three moments in which a perfectly honest list would do harm:

| The moment | What the gateway does |
|---|---|
| The registry was just set up again. It knows one ledger, and the other two will register in the next few seconds | For 15 seconds after the first list, it only **adds** |
| The list is empty | It keeps the old addresses, and logs a warning |
| The node is behind, and its list is older than ours | It ignores it. The version says so |

The second one needs a reason. What if the ledgers really are all gone? Then calling the old addresses fails, and having no address fails as well. The customer can't tell the difference. But if the *list* is wrong, the old addresses save the day. One choice costs nothing, and the other could cost everything.

Everything that the gateway has learned in Part III still holds. It checks each copy's health itself, and has a [circuit breaker](../gateway/breaker.md) for each. The registry says who *exists*. The gateway finds out who *works*. And no request ever waits for the registry.

> [!TIP]
> **Try it**
>
> The three nodes and the ledger from [the first chapter](who.md#setting-up) are running. Start the gateway, in the `gateway` folder:
>
> ```powershell
> go run . serve dev-registry.json
> ```
>
> It says `news from the registry`, with one copy. Now a second ledger, in a new terminal in the `registry` folder:
>
> ```powershell
> $env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
> $env:ADDR = "127.0.0.1:8083"
> .\registry.exe run --name ledger --url http://127.0.0.1:8083 --ready /readyz -- ..\api\api.exe serve
> ```
>
> ```text
> … "msg":"news from the registry","service":"ledger","version":4,"copies":2}
> ```
>
> You didn't touch the gateway. Stop the first ledger with Ctrl+C: `run` signs it off, and the gateway has one copy again. Then stop all three nodes, and send a request:
>
> ```powershell
> $body = @{ email = "noor@example.com"; password = "nobody edits a file" } | ConvertTo-Json
> Invoke-RestMethod "http://127.0.0.1:8000/v1/users" -Method Post -ContentType "application/json" -Body $body
> ```
>
> Noor gets an account. The log says `the registry doesn't answer; keeping the addresses`, and nobody else notices anything. Start the nodes again, and it says `the registry answers`.

## Everything fails at once

One last time, everything runs as separate programs, and breaks. Three nodes, three ledgers with their `run`, a real gateway, and eight people who pay through it without a pause. Then:

- a ledger crashes, and comes back at another port,
- a node dies while a ledger moves,
- a node is cut off from the other two, but not from the programs,
- a node loses its disk,
- a whole machine dies: the ledger *and* its `run`, so nobody signs off,
- all three nodes are killed at the same time.

After each step, the test waits until all three nodes and the gateway know exactly the ledgers that really run. And one step tries out the promise from the first chapter:

```go
{{#include ../../../registry/chaos_test.go:chaos_away}}
```

For 40 seconds, neither the gateway nor any `run` reaches a node. That's longer than it takes to remove a silent copy, and *all* are silent. If the nodes were gullible, they'd have an empty list in the end.

In the first complete run, 13,357 payments went through during this step, and 37,763 altogether. None failed, and none was made twice. The ledger's books balanced.

### Four mistakes

As in every part, we put mistakes in, one at a time in a copy, with three runs for each and eight of correct code:

| The mistake | What the test said |
|---|---|
| None, as a control | 8 of 8 passed: 137,328 payments, each exactly once |
| Silent copies are removed even if all are silent | 3 of 3: "node 0 has forgotten healthy ledgers", and all three nodes had an empty list |
| The gateway never takes a copy out | 3 of 3: the first ledger that crashed was still at the gateway after 20 seconds |
| `run` doesn't sign off when its program ends | 3 of 3: the first ledger that crashed was still on the list after 20 seconds |
| A restarted node ignores its log | 3 of 3: twice the lists didn't fit in the end, and once all three nodes had begun a new cluster |

The second and the last one taught us something about our own test. In its first version, the gateway's mistake went through. The test only counted the *healthy* copies there, and a dead one that's never taken out isn't healthy. And for the
nodes that forget everything, we first had to ask: would we even notice? The programs register again within seconds, and the list looks perfect. So the test now compares the cluster's id and its version before and after. A system
that repairs itself is good at hiding what went wrong.

> [!TIP]
> **Try it**
>
> In the `registry` folder. The test builds the ledger and the gateway, and takes a bit more than two minutes:
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
> go test -v -run TestChaos .
> ```

## What we measured

On one laptop (Intel Core Ultra 9 185H, 32 GB, Windows 11), with the nodes, the clients and the gateway all on it. We ran everything twice, with three rounds each time. All numbers are in `book/data/registry-bench.txt`.

| | |
|---|---|
| Changes, 1 client that waits for each | 817 to 1,029 per second |
| Changes, 10 clients | 3,282 to 3,898 per second |
| Changes, 100 clients | 14,071 to 24,220 per second |
| The leader is killed, until a change works again, twenty times | 0.95 to 1.79 s |
| From `registry run` until the new copy answers through the gateway, ten times | 219 to 301 ms |
| Reports that the leader can hear, with 9,989 copies on the list | 26,036 to 40,519 per second |

The last row is worth a calculation. Each copy reports every 5 seconds, so 10,000 copies make 2,000 reports per second. The nodes heard 13 to 20 times as many, because reports [don't go through the log](silence.md).

> [!WARNING]
> **Common mistake: measuring with company**
>
> The first version of this table said 65 to 68 changes per second for one client. That's about 15 times too few, and we believed it: disks are slow, aren't they? We'd even written "nothing else running" above it. But on the same afternoon, a broken copy of our own tests was
> restarting itself in the background, and it kept the disk busy with hundreds of writes per second. Nobody saw it until we looked for something else.
>
> Two habits would have shown it. Look at the list of running programs *before* you measure. And ask if a number fits what you know: one sync takes half a millisecond on this disk, and a change needs two of them. So where did the other 10 milliseconds come from?

## What we'd use at work

Not ours. Consensus is a place where a mistake can sleep for years, and other people have spent those years finding them.

- **On Kubernetes**, you have a registry already. A [Service](https://kubernetes.io/docs/concepts/services-networking/service/) is a name, and behind it stand the addresses of the copies that are ready. The platform started the programs, so it knows. The list is kept in etcd.
- **[etcd](https://etcd.io)** is a small store with Raft inside. It has what we built: confirmed changes, waiting for news, and entries that vanish when nobody renews them. You'd write the rest, such as the suspicion, yourself.
- **[Consul](https://developer.hashicorp.com/consul)** is a finished registry, also with Raft inside, and with health checks and answers over DNS.
- **For three programs that seldom move**, a file is still right. A list that's edited twice a year doesn't need three machines.

When you read their documentation, you'll meet old friends: leader, term, quorum, snapshot, lease, watch.

## What it can't do

- **The nodes themselves are in a file.** Somebody has to know where the registry is. Real systems can also swap a node for a new one while they run. Ours must be stopped for that.
- **Only the gateway follows the list.** The queue's worker, the webhooks and the analytics read an address once, when they start. `find` can fill it in, as in the second exercise, but if the ledger moves later, they don't hear of it.
- **Two lost disks at once** can't be repaired. You empty all three, and the list fills itself again.
- **A dead address can stay** with one or two copies.
- **Nothing is encrypted between the nodes**, so they belong on a private network.

The four questions, for this part:

1. **What if it happens twice?** Each copy has an id, so registering and signing off can be repeated.
2. **What if two happen at once?** The log puts them in one order, and it's the same on all nodes.
3. **What if it stops halfway?** Either a majority has the change, or nobody was told that it counts. In between, we say "maybe".
4. **How would I know?** `status` says who leads and who's unsure, and each list says whether its node is in touch.

## Nine systems

That was the last one. Here's [the big picture](../start/big-picture.md) once more, as the way of one payment.

Meera pays the rent. Her request reaches the **gateway**, which knows the ledgers from the **registry**, and may have counted her requests in the **cache**. A **ledger** moves the money, and writes an event in the same transaction. The **broker** stores it. The **webhooks** tell her landlord's server, and the **analytics** count it, in the
minute when it happened. Next month's rent is already waiting in the **job queue**. Only the **RAG platform** stands a little aside. It answers questions about documents, and shares nothing with the payment but the queue.

Now kill any one of the programs on this way. A ledger: another one takes the request. The cache: the gateway counts alone. The broker: the event waits in the ledger. The webhooks or the analytics: they go on where they stopped. The registry: you've just seen it. One is different. If **Postgres** stops, nobody pays. We never gave it a
second copy. That's an honest gap, and not a small one.

### What kept coming back

The nine have little in common on the surface. Underneath, it was the same few ideas:

- **Answer only when it's safe.** After the [commit](../api/transactions.md), after the [sync](../broker/saved.md), after the majority. Each time, "done" was a promise.
- **It will happen twice, so make that harmless.** An [idempotency key](../api/idempotency.md), a [job's id](../queue/twice.md), [the entry before this one](../broker/once.md), a copy's id. We never found a way to send something exactly once. We found many to count it once.
- **Silence means nothing for sure.** [Leases](../queue/leases.md), [timeouts](../gateway/timeouts.md), "maybe", "unsure". From outside, slow, dead and cut off look the same.
- **A number tells old from new.** A token, an epoch, a version, a term. Never a clock.
- **Decide who may fail.** The ledger can live without the cache, the broker and the registry. That wasn't luck. Somebody wrote the line that goes on without them.
- **Look at the test that's green.** We put mistakes into every system, and in most parts, some weren't noticed at first. Those tests taught us the most.

### What we didn't get

We measured a lot, and some of it was sobering. The [cache made the ledger no faster](../cache/tokens.md#was-it-worth-it). [Three ledgers were no faster than one](../gateway/plugs.md#three-copies-three-times-as-fast), on one machine. [DuckDB beat our column files](../analytics/everything.md#how-quick-is-it) at half of the questions, and
[our search](../rag/measuring.md) found the right passage among its first five for 36 of 52 questions, and not for the other 16.

And all of this ran on one laptop, with play money and made-up customers. No stranger has ever attacked it, no real network has lost its messages, and nobody was woken by it at night. What you've built is a very good place to learn. It isn't a bank.

### What to do next

Pick one. One that you finish is worth more than five on a list.

1. **Leave the laptop.** Three small machines, a node and a ledger on each, and a real network between them. Set the passwords. Pull out a cable. Much of what's in this book will feel different when `127.0.0.1` is gone.
2. **Close the gap.** Give Postgres a second copy, and find out what your ledger does when the first one dies. Then restore a backup, and run `api reconcile` on it. A backup that nobody has restored is a hope.
3. **Teach the registry something.** Let the queue's worker follow the list, as the gateway does. That's a small project. Replacing a node without stopping the others is a large one: chapter 6 of the [Raft paper](https://raft.github.io/raft.pdf) says how, and the simulation will tell you whether you got it right.
4. **Do it once without our help.** Take a system that you liked, close the book, and build it again, smaller. You'll find out what you understood, and what you only read.
5. **Read somebody else's.** The source of etcd's Raft, or a report by [Jepsen](https://jepsen.io/analyses) about a database that you use. You know the words now. The [reading list](../appendix/reading.md) has more, and if you take one book from it, take *Designing Data-Intensive Applications*.
6. **Use the real ones.** Redis, Kafka, nginx, Kubernetes. You won't see boxes any more. You'll see somebody's answers to the questions that you've worked on.

And at work, before any of that: take a program that you're responsible for, and ask it the four questions. What if it happens twice? What if two happen at once? What if it stops halfway? How would I know?

You don't need nine systems for that. You need one, and an honest answer.

## Exercises

1. Copy the folder `gateway` to a place outside the repo. There, in `use` in `registry.go`, let the gateway believe an empty list: change `if len(urls) == 0 {` to `if false {`. Which customers would notice, and when? Then run `go test -run Follow .` in the copy.
2. Put the broker on the list, and let a program find it. In the `broker` folder, with the nodes running:

   ```powershell
   go build -o broker.exe .
   ..\registry\registry.exe run --name broker --url http://127.0.0.1:9001 --ready /healthz -- .\broker.exe serve dev.json
   ```

   Then, in another terminal, in the `registry` folder: `$env:BROKER_URL = .\registry.exe find broker --one`. What's in the variable, and what happens to a ledger that you start with it if the broker moves to another port an hour later?
3. The last one has no solution. Look at the four questions for the program that you've worked on most recently. Which one can't you answer?

<details>
<summary>Solution</summary>

1. If all ledgers are really gone, nobody notices a difference. If only the *list* is empty, for example because somebody set the registry up anew, all customers do, although every ledger is healthy. `TestFollowEmptyList` fails with `the copies are [http://a], want [http://a http://file]`. The copy
   called `file` comes from the settings. The registry had never heard of the service, said so with an empty list, and the gateway threw its only address away.
2. `http://127.0.0.1:9001`. The ledger reads it once. When the broker moves, the ledger goes on trying the old address, its events wait in the outbox, and somebody has to start it again with the new one. No event is lost. That's the outbox at work, and a good reason to let more programs follow the list.
3. Yours.

</details>
