# Who Is Where?

> **Source:** `registry/dev.json`, `registry/main.go`, `registry/commands.go`, `registry/run.go` · **You'll learn:** what's wrong with addresses in a file,
> why one program that knows all addresses isn't enough either, who puts a program on the list, and how to start three nodes and see your first program on
> it.

At the end of [Part VIII](../analytics/everything.md), eight systems were running, and they had found each other through addresses that you typed into
terminals. That works as long as nothing moves. In this last part, we build the program that knows where everybody is.

## A list in a file

This is how the gateway has found the ledgers since [Part III](../gateway/one-door.md):

```json
{{#include ../../../gateway/dev.json}}
```

There are three copies, and each has its line. It's easy to read, it's in git, and it can't crash. For three programs that never move, it's the right answer.

> [!IMPORTANT]
> **Pause and predict**
>
> It's Monday morning, and there's twice as much to do as usual. You start a fourth ledger, at port 8085. What else has to happen before it gets a single request?

Somebody has to edit this file, on every machine that runs a gateway, and restart each gateway. Until then, the fourth ledger does nothing. If a ledger
moves to another machine, it's the same work. If one is taken away for good, the gateways knock at an empty house once a second, until
somebody remembers the line.

The file isn't wrong. It's a **copy of what somebody once knew**. The truth is out there, in the programs that run right now, and every change has to be carried into
the file by hand.

## A list in one program

So let's turn it around. The programs say themselves where they are. There's one more program, the **registry**, with a list:

- A ledger starts, and tells the registry: "I'm a ledger, at `http://127.0.0.1:8085`." It **registers**.
- When it ends, it takes itself off the list. It **signs off**.
- The gateway asks: "Where are the ledgers?" And better still: "Tell me when that changes."

You could write this in an evening. It's a map, with three routes over HTTP. But look at what we'd have built.

> [!IMPORTANT]
> **Pause and predict**
>
> The machine with the registry dies. What stops working at once, and what stops working later?

At once: nothing, if we're careful. The gateway has the last list and goes on using it. That's a rule for this whole part: **a fault in the registry stops nobody.**

But the world goes on without the list. A ledger crashes and starts again at another port, and nobody learns the new address. A gateway restarts, and begins with
nothing. The longer it takes, the less the old list has to do with the truth. And if the registry comes back with an empty list, it's worse than
before, because now it says, very confidently, that there are no ledgers at all.

A program that everybody relies on to *find* the others mustn't depend on one machine.

## Three nodes

So we run it on several machines. We call each one a **node**.

Two aren't enough. When they can't reach each other, each could go on alone, and soon there would be two different lists. You've seen that in [Two Kings](../cache/two-kings.md). With
three, there's always at most one side that has two of them, and only that side may change something.

That's the easy half. The hard half is that all three must have **the same list**, although each of them can crash at any moment, and messages between them get lost, arrive late, or arrive
twice. And when a node has said "you're on the list", this has to stay true, even if that very node dies a millisecond later.

That's called **consensus**: several machines agree on one thing, and stick to it. We'll use a well-known way to get there, called [**Raft**](https://raft.github.io/raft.pdf).
Most of this part is about it. The list itself is the small part.

```mermaid
flowchart LR
    subgraph R["the registry"]
        A["node a<br/>8501"] <--> B["node b<br/>8502"] <--> C["node c<br/>8503"]
        A <--> C
    end
    L1["ledger<br/>8081"] -- "I'm here" --> R
    L2["ledger<br/>8083"] -- "I'm here" --> R
    G["gateway"] -- "where are the ledgers?" --> R
    G -. "requests" .-> L1 & L2
```

The dotted lines don't touch the registry. It tells you where somebody lives, and it never carries the letters.

## Who does the talking?

How does the ledger get onto the list? There are three ways:

| | What's good | What's bad |
|---|---|---|
| **The program registers itself** | No other program needed | Each program in each language needs code for it, and it has to be right in all of them |
| **The registry calls everybody**, from a list of machines | The programs don't change | Somebody has to keep that list of machines |
| **A helper starts the program**, and does the talking | Any program, unchanged | One more process beside each program |

We take the third. `registry run` starts any program, puts it on the list, says every 5 seconds that it's still there, and signs it off when it ends. The ledger in Go and the analytics in
Python don't notice, and we don't have to touch either of them.

What the registry *doesn't* do matters as much. It doesn't choose one of three ledgers, and doesn't test whether they work: the gateway [does both already](../gateway/balancing.md). It
doesn't store settings, and it doesn't restart what has crashed. A list, and nothing else.

## Setting up

You need Go, and nothing else. There's no database in this part, since the nodes keep their files themselves. In the `registry` folder, build the program:

```powershell
go build -o registry.exe .
```

`dev.json` says who the three nodes are:

```json
{{#include ../../../registry/dev.json}}
```

Each has an address for programs that ask (`client`), one where the other nodes talk to it (`peer`), and a folder. All three run on your machine. In real life, they'd be on three, or one power
cord would take them all.

Now start them, each in a terminal of its own, in the `registry` folder:

```powershell
.\registry.exe serve dev.json a
```

```powershell
.\registry.exe serve dev.json b
```

```powershell
.\registry.exe serve dev.json c
```

At first, `a` says that it's waiting: "this node's folder is empty or new. It needs an answer from every other node". That's on purpose. The *first* start needs all three, and [A Node Without
Its Disk](lost-disk.md) explains why. Once `c` runs, one of them says `this node leads`.

In a fourth terminal, also in `registry`, ask how they are:

```powershell
.\registry.exe status
```

```text
NODE            ROLE     TERM  LAST ENTRY
127.0.0.1:8501  follows  1     2
127.0.0.1:8502  follows  1     2
127.0.0.1:8503  leads    1     2

SERVICE  OK  UNSURE
```

One node leads, and the others follow. Yours may have chosen another leader. What a term is comes in [two chapters](terms.md), and the last entry in [three](log.md). The list of services is empty.

## The first program on the list

The ledger is an honest first customer. If you've worked through [Part I](../api/first-request.md), its database is there. If one is still running from an earlier part, stop it, so that
port 8081 is free. Then, in the fourth terminal:

```powershell
go -C ..\api build -o api.exe .
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
$env:ADDR = "127.0.0.1:8081"
..\api\api.exe migrate
.\registry.exe run --name ledger --url http://127.0.0.1:8081 --ready /readyz -- ..\api\api.exe serve
```

Everything after `--` is the program that you want to run, with its arguments. Before it stands what the registry has to know: the service's name, where this copy can be reached, and a path that answers
200 as soon as it's ready to work.

The lines of the two programs are mixed, because `run` gives the ledger its own terminal:

```text
time=2026-12-25T15:21:27.942+05:30 level=INFO msg=started pid=20428 service=ledger
{"time":"2026-12-25T15:21:28.0035735+05:30","level":"INFO","msg":"listening","addr":"127.0.0.1:8081"}
{"time":"2026-12-25T15:21:28.4150893+05:30","level":"INFO","msg":"request", … ,"path":"/readyz","status":200,"ms":215}
time=2026-12-25T15:21:28.455+05:30 level=INFO msg=registered service=ledger id=YAJSK2BYKJ7FFOAZRSELISXFZ6 url=http://127.0.0.1:8081
```

Started, asked whether it's ready, and only then registered. A program that's still warming up shouldn't get customers.

In a fifth terminal, in `registry`:

```powershell
.\registry.exe find ledger
```

```text
http://127.0.0.1:8081
```

That's the whole point, in one line. Now ask one of the nodes over HTTP, as the gateway will do. Take one that *doesn't* lead:

```powershell
Invoke-RestMethod "http://127.0.0.1:8502/v1/services/ledger" | ConvertTo-Json
```

```text
{
    "service":  "ledger",
    "cluster":  "BHSQQH34K5TN4DKQJXJLI4YUN6",
    "version":  3,
    "in_touch":  true,
    "copies":  [
                   {
                       "id":  "YAJSK2BYKJ7FFOAZRSELISXFZ6",
                       "url":  "http://127.0.0.1:8081",
                       "state":  "ok"
                   }
               ]
}
```

The node knows it, although `run` may have told another one. The `id` is made up anew at each start, so that the registry can tell a restarted program from the one before. The `version` goes up with each change to
this service. With it, a program can say: "I know version 3, tell me when there's a newer one." We'll need each of these fields.

> [!TIP]
> **Try it**
>
> Kill the ledger, as a crash would, and leave `run` alone. In the fifth terminal:
>
> ```powershell
> Stop-Process -Id (Get-NetTCPConnection -LocalPort 8081 -State Listen).OwningProcess
> .\registry.exe find ledger
> ```
>
> ```text
> registry: no copy of "ledger" is on the list. `registry status` shows all names. Start one with `registry run --name ledger ...`
> ```
>
> `run` noticed that its program had ended, said `signed off`, and ended too. Start it again with the same command, and it's back, with a new id.

## Three passwords

Did you notice that nobody asked who you are? Whoever may write to this list can add "I'm a ledger too", with an address of their own. The gateway would believe it, and send a part of all payments there,
together with the customers' tokens. So this small list needs better protection than many bigger ones.

There are three passwords, in environment variables: `REGISTRY_WRITE_PASSWORD` for changes, `REGISTRY_READ_PASSWORD` for looking, and `REGISTRY_PEER_PASSWORD` for the nodes among themselves. The gateway gets only the one for reading. And
`run` takes all three out of the environment before it starts your program, because the ledger has no use for them.

On your machine, they're empty, and then everybody is let in. A node only accepts that if all its addresses are on this machine. With any other address in the configuration and one password missing, it refuses to
start.

> [!WARNING]
> **Common mistake: the address that only works at home**
>
> `--url` is what *others* will use. `http://127.0.0.1:8081` means "this machine", whoever reads it. On three real machines, each gateway would call itself. The registry can't notice: the URL is
> correct, it only means something else everywhere. And if two machines do it, both copies have the same URL, and each takes the other's place on the list, again and again. After the third time, `run` says so in its log and
> waits a minute before it tries again. Use the machine's name or its address in your network.

> [!NOTE]
> **What could be different**
>
> - **DNS**, the phone book of the internet, also turns a name into addresses. Every program can use it, and it costs us nothing to build. But answers are kept for a while along the way, often longer than you'd like, and plain address
>   entries don't tell the port. Some registries, such as [Consul](https://developer.hashicorp.com/consul), answer over DNS *as well*.
> - **A table in Postgres.** We have one already! Two columns and a timestamp would do, and if everything depends on that Postgres anyway, it's a good answer. But then it's one machine again, unless somebody
>   makes copies of Postgres, and *they* have to agree on who leads.
> - **The platform knows.** Kubernetes starts your programs, so it knows where they are without being told. [The last chapter](nobody.md) compares.

## What's ahead

1. **Who Is Where?**: this chapter.
2. [Agreeing Is Hard](agreeing.md): three nodes that copy changes, and lose one all the same.
3. [Terms and Votes](terms.md): how a leader is chosen, and why there may be two for a moment.
4. [The Log](log.md): the order of all changes, and when one is safe.
5. [On Disk](disk.md): what has to be saved before which message leaves.
6. [A Node Without Its Disk](lost-disk.md): it has forgotten its promises.
7. [Reading the Truth](reading.md): why a leader can't just answer.
8. [Snapshots, and Followers That Are Far Behind](snapshots.md): a log that doesn't grow for ever.
9. [Gone or Just Silent?](silence.md) A program that says nothing isn't always dead.
10. [Nobody Edits a File](nobody.md): the gateway follows the list, everything fails at once, and the end of the book.

The three nodes on your machine look calm. The next chapter takes the obvious way to keep three lists equal, and loses a ledger with it.

## Exercises

1. With the ledger running under `run`, enter the same `run` command in another terminal, with the same port. What happens, and what would go wrong if `run` didn't check this?
2. Now kill `run` instead of the ledger. Its process is the one called `registry` whose command line has ` run `:

   ```powershell
   Stop-Process -Id (Get-CimInstance Win32_Process -Filter "Name='registry.exe' and CommandLine like '% run %'").ProcessId
   ```

   Does the ledger still answer at `http://127.0.0.1:8081/readyz`? What does `status` say after 20 seconds, and what after a minute? Get rid of the ledger, and then of its line on the list.
3. A colleague suggests: "The gateway could save the last list in a file, and read it when it starts." Which of our problems does this solve, and which not?

<details>
<summary>Solution</summary>

1. `run` refuses: `something listens at http://127.0.0.1:8081 already`. Without the check, the second ledger couldn't open the port and would end, but in the meantime, `run` could have asked `/readyz`. The *first* ledger
   would have answered, and a program that doesn't run would have been registered.
2. The ledger lives on and answers 200. A broken helper must not stop a healthy program. But nobody speaks for it any more. After 15 seconds of silence, `status` counts it as `UNSURE`, and shows its id. It
   stays like this after a minute, too, and `find` still prints it: with a single copy, the registry would rather keep a dead address than remove a living one. That's a decision with two sides, and [Gone or Just
   Silent?](silence.md) is about it. Stop the ledger with the `Stop-Process` from the Try it box, and then `.\registry.exe forget ledger <the id>`.
3. A gateway that restarts while the registry is away then has the last addresses. That's worth something, and `copies` in its settings do nearly the same. But the file has the old problem: it's a copy of what somebody once
   knew. A ledger that moved in the meantime isn't in it.

</details>
