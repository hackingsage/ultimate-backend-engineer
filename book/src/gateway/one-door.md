# One Door

> **Source:** `gateway/gateway.go`, `gateway/config.go`, `gateway/dev.json` · **You'll learn:** why systems put a gateway in front,
> what it should and shouldn't do, and how to run three ledgers behind one address.

Our ledger runs on one machine. If it stops, everything stops. So we start three copies. Now a client has three addresses, and has to know
which of them is alive. That's not the client's job.

A **gateway** is one program at one address. It takes every request, chooses a copy, and passes the answer back. The clients never learn
how many copies there are.

> [!IMPORTANT]
> **Pause and predict**
>
> We put one program in front of three, so that one failure doesn't stop everything. What have we just built?

A new single point of failure. If the gateway dies, all three ledgers are unreachable. That's true, and it's still a good trade, because the
gateway is *simple*. It has no database. It remembers nothing that matters. You can restart it in a second, or run two of them. The hard,
changing part, the ledger, can now fail, be updated and be repaired behind it.

That only works as long as the gateway stays simple. People love to put things into it: a little login logic, a small change to an answer, one special rule
for one customer. After a few years it knows everything about every service, and nobody dares to touch it.

## The life of a request

```go
{{#include ../../../gateway/gateway.go:relay}}
```

That's the whole idea in one function. It's the longest one in this part, and every later chapter zooms in on a few of its lines:

| Lines | Chapter |
|---|---|
| `forwarder.try` | [Forwarding a Request](forwarding.md) |
| `ctx`, `limit` | [Time Is a Budget](timeouts.md) |
| `pool.pick` | [Which One?](balancing.md) |
| `pool.done` | [Dead, Slow or Busy](breaker.md) |
| `repeatable`, `budget` | [Trying Again, Safely](retries.md) |

## What isn't listed doesn't exist

```go
{{#include ../../../gateway/gateway.go:route}}
```

The ledger also answers `/metrics` and `/healthz`. They're for us, not for the world. The gateway passes on only what begins with `/v1/`, so the rest can't be
reached from outside. That's a safer way round than a list of forbidden paths: forget something on a list of *allowed* things, and somebody complains.
Forget something on a list of *forbidden* things, and nobody does.

> [!IMPORTANT]
> **Pause and predict**
>
> `/v1/../metrics` begins with `/v1/`. What could happen if we passed it on?

In a file system, `..` means "one up". Many servers tidy a path before they use it, and then this one is `/metrics`. The gateway looked at one path, and the ledger served
another. A whole family of attacks lives in such differences: two programs read the same bytes and understand different things. So we don't repair strange paths. We refuse
them.

## A configuration you can't get badly wrong

```go
{{#include ../../../gateway/config.go:config}}
```

You can ignore `Cache`, `Registry` and `Service` for now. They're optional. Part IV is about the cache, and Part IX about the registry, which then replaces the list of copies in this file.

Two checks in `config.go` are worth copying. An unknown field is an error, because a misspelled `"limts"` would otherwise silently mean "no limits". And without a certificate, the
gateway refuses to serve the public on any address that others can reach. The private address, which has no password, must always be one of this machine. You can't be insecure by accident.

> [!WARNING]
> **Common mistake: checking who the user is in the gateway only**
>
> It's tempting: the gateway checks the token once, and all services behind it simply trust what arrives. Then one forgotten open port, or one hacked service inside, and everybody can be anybody. Our
> ledger still checks every token itself, as if there were no gateway.

> [!NOTE]
> **What could be different**
>
> - **nginx, HAProxy, Envoy, Traefik.** Ready-made, faster than ours, and used by everybody. In a real company, take one of them. After this part, you'll understand their configuration files, because you'll have built
>   what each setting controls.
> - **DNS with three addresses.** No gateway at all: the name simply has three answers. But clients remember old answers for a long time, so a dead copy stays in use.
> - **Balancing in the client.** Between your own services, the caller can choose the copy itself, and save the detour. Every client then needs all the knowledge of this part.

> [!TIP]
> **Try it**
>
> Start three copies of the ledger over one database. In the `api` folder:
>
> ```powershell
> $env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
> go build -o api.exe .
> .\api.exe migrate
> foreach ($port in 8081, 8083, 8084) { $env:ADDR = "127.0.0.1:$port"; Start-Process .\api.exe serve -WindowStyle Hidden }
> ```
>
> In a second terminal, in the `gateway` folder:
>
> ```powershell
> go run . serve dev.json
> ```
>
> Now everything from [Part I](../api/first-request.md) works through port 8000. Set `$api = "http://127.0.0.1:8000/v1"` there, and repeat a few of its requests. Then ask each copy how much it had to do:
>
> ```powershell
> (Invoke-RestMethod "http://127.0.0.1:8001/metrics") -split "`n" | Select-String "gateway_tries"
> ```
>
> When you've finished with this part, stop the three copies: `Stop-Process -Name api`.

## Exercises

1. Ask for `http://127.0.0.1:8000/metrics` and `http://127.0.0.1:8001/metrics`. Why is the second one on an address of its own, and not simply protected with a password?
2. All three copies share one Postgres. Which failures does our gateway help with, and which not?
3. Add a second route in `dev.json` for the job queue of Part II, with the prefix `/queue/`. What goes wrong when you use it?

<details>
<summary><b>Solution hints</b></summary>

1. An address that can't be reached from outside can't be attacked from outside. A password can be guessed, leaked or forgotten.
2. It helps when one *program* or its machine fails. If Postgres stops, all three copies answer 503, and the gateway can only report it quickly.
3. The queue receives `/queue/v1/jobs` and answers 404, since it knows only `/v1/jobs`. Many gateways can cut off a prefix. Ours can't. But ask first whether the queue should be reachable from outside at all.

</details>
