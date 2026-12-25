# Dead, Slow or Busy

> **Source:** `gateway/balance.go`, `gateway/balance_test.go` · **You'll learn:** health checks, circuit breakers, why you want both, and how
> to find out whether something broken works again.

A copy is in trouble. How do we notice, how quickly, and when do we trust it again?

## Asking

```go
{{#include ../../../gateway/balance.go:watch}}
```

Once a second, we ask every copy's `/readyz`. Part I built it for exactly this: it says 200 only if the copy can reach its database. Two failures in a row take the copy out, and a single success brings it back.

> [!IMPORTANT]
> **Pause and predict**
>
> Why two failures, and only one success?

One failed check can be bad luck, such as a lost packet. Taking out a healthy copy puts its load on the others, so we want to be sure. Bringing one back costs little if we're wrong, because we'll notice soon enough.

Each copy has a goroutine of its own, which runs this function. If one loop asked them in turn, a frozen copy would hold up the questions to the healthy ones.

## Watching

Asking has two weaknesses. It's slow: up to two seconds and a half can pass before the second failure. And it asks the wrong question. A copy may answer `/readyz` happily, and fail at every real request.

But we have better information. Hundreds of real requests go through our hands every second, and we see how each one ends. Five bad endings in a row, and we stop sending anything to that copy. It's called a **circuit breaker**, after the device in your fuse
box that cuts the power before the house burns down.

```go
{{#include ../../../gateway/balance.go:done}}
```

It helps *both* sides. Clients don't wait for something that won't work. And the copy gets some peace: if it's struggling under its load, then more requests are the last thing it needs.

## Is it better now?

The breaker is open, and the copy gets nothing. So we learn nothing about it either. Somebody has to try.

After one second, the breaker lets **one** real request through, as a trial. If it works, the copy is back. If it fails, we wait longer: 2 seconds, then 4, then 5.

> [!IMPORTANT]
> **Pause and predict**
>
> Why exactly one? A hundred requests are waiting, and the second is over for all of them.

The copy may have just started up, with empty caches and no open connections. A hundred requests in the same instant could knock it over again, and it would never get back on its feet. The `onTrial` flag makes sure of it, and a test lets 100 goroutines race for that single trial.

The trial will often fail. So we don't give it to just anybody: if we have the choice, it goes to a request that we may repeat. If it fails, we ask another copy, and the client never knows that it was a guinea pig.

## Three small questions with interesting answers

**The client hung up. Whose fault is that?** Nobody's. It says nothing about the copy, so there's a third outcome, `unknown`. Without it, a few impatient users who close a slow page would take a healthy copy out of service.

**What about requests that were already on their way when the breaker opened?** Ten are waiting at a frozen copy. Five fail, and the breaker opens. Then the other five fail. That's old news, not a fresh failure, so it doesn't make the wait any longer.

(We accept a small flaw here. If the trial succeeds *before* the old ones have failed, they count against the copy that has just come back, and can take it out for another second. To fix it, every request would have to remember when it was sent. We decided that it isn't worth it.)

**Is a 500 a failure?** Not for the breaker. The copy answered. It has a bug, perhaps for this one strange request, and the other copies have the same bug. If 500 counted, a single user who keeps sending the same strange request could take out all the copies, one after the other.

```go
{{#include ../../../gateway/gateway.go:judge}}
```

> [!WARNING]
> **Common mistake: a health check that checks too much**
>
> All our copies share one Postgres. When Postgres has a hiccup, *all* `/readyz` fail, and all copies are out at the same moment. For us that's right, since no copy can do anything without its database. But suppose the check also asked some unimportant service, for sending emails
> perhaps. Then a broken mail server would take down the whole ledger. Check only what you can't work without.

> [!NOTE]
> **What could be different**
>
> - **Percentages instead of "in a row"**: open at 50% errors within ten seconds. Better for a copy that fails every second request, which ours never notices, since a success always sets the count back to zero.
> - **Panic mode**: if nearly all copies look sick, perhaps the *checks* are wrong. Some gateways then ignore the checks and send requests everywhere. It's a bet that a wrong attempt beats a certain no.

> [!TIP]
> **Try it**
>
> With the gateway and three copies running as in [One Door](one-door.md), stop one of them and watch the state:
>
> ```powershell
> Stop-Process -Id (Get-NetTCPConnection -LocalPort 8083 -State Listen).OwningProcess
> Start-Sleep 3
> (Invoke-RestMethod "http://127.0.0.1:8001/metrics") -split "`n" | Select-String "gateway_copy_state"
> ```
>
> Start it again from the `api` folder, and look once more:
>
> ```powershell
> $env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"; $env:ADDR = "127.0.0.1:8083"; Start-Process .\api.exe serve -WindowStyle Hidden
> ```

## Exercises

1. Set `breakAfter` to a huge number, and run `go test -run Chaos .` What do you expect? What do you see?
2. Now put it back, and switch off the health checks instead: never call `setUnhealthy` with `true`. The chaos test still passes. Why have health checks at all?
3. The waits are 1, 2, 4, 5, 5 seconds. The job queue's go up to an hour. Why is the limit so low here?

<details>
<summary><b>Solution hints</b></summary>

1. Many requests fail, in our runs well over a thousand. Health checks alone are too slow: until the second one fails, the gateway keeps sending requests to the sick copy, and the retries use up their [budget](retries.md).
2. The breaker covers for them, because there's plenty of traffic. Without traffic there are no failures to count. Then the first customer in the morning finds out that a copy died at night. And a breaker can only learn by risking real requests, while a check risks nothing.
3. A job can wait for an hour, and nobody is watching. Here, a copy that works again is missing until the next trial, and the others carry its load.

</details>
