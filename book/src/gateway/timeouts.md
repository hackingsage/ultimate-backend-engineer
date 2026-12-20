# Time Is a Budget

> **Source:** `gateway/try.go`, `gateway/gateway.go`, `gateway/main.go` · **You'll learn:** why "frozen" is worse than "dead", three
> different timeouts, how to know whether a request has arrived, and cancelling work that nobody wants.

When a program dies, its connections break, and you know it at once. The unpleasant case is a program that's still there and does *nothing*: stuck in a lock, out of memory, or behind a cable that somebody has just pulled. The connection is open. No error comes. You wait.

Without timeouts, you wait forever. And while you do, you hold a connection, some memory, and a customer.

## Three clocks

| Clock | Ours | What it protects from |
|---|---|---|
| Connecting | 1 s | a machine that isn't there |
| One try | 4 s | a copy that accepted the request and then went quiet |
| Everything together | 12 s | several slow tries that add up |

They nest. The last one belongs to the *client*: it's the longest we keep a customer waiting, whatever we do behind the scenes.

> [!IMPORTANT]
> **Pause and predict**
>
> A try may take 4 seconds, and we make up to three. Why isn't the total simply 12 because 3 × 4 = 12? What's the real reason behind the number?

It's the ledger's own limit. It gives up on a request after 10 seconds. If the gateway gave up *earlier*, say after 5, it would throw away answers that were about to come. So from the outside to the inside, limits should get **shorter**: the client waits longest, then the gateway, then the ledger. Each layer then gets to hear the answer of the next one, even if that answer is "sorry".

## A different clock for different requests

```go
	safe := repeatable(r)
	limit := rt.cfg.TotalTimeout.Duration
	if safe {
		limit = rt.cfg.TryTimeout.Duration
	}
```

> [!IMPORTANT]
> **Pause and predict**
>
> For a request that mustn't be repeated, there's only one try, and it may take the whole 12 seconds. Why not give up after 4, like everywhere else?

Giving up is only useful if you then do something better. For a read, we ask another copy. For `POST /v1/accounts` we may not, so after 4 seconds we could only tell the customer "it may have worked, we don't know". After 10 seconds we might be able to say "it worked". A timeout isn't a goal. It's the moment when waiting stops being the best option.

## Did it arrive?

When a try fails, the next chapters need to know one thing: can the copy have seen the request?

```go
{{#include ../../../gateway/try.go:try}}
```

The safe answer is only possible at one moment. If there never was a **connection**, then nothing can have arrived. As soon as we have one, all bets are off. Even an error while writing proves nothing: the bytes may have got there, and only the confirmation is missing.

Go doesn't tell you this in the error. But with `httptrace` you can ask to be called when a connection is ready, and that happens before the first byte is sent.

## When the client leaves

A customer closes the page. The gateway is still waiting for the ledger, and the ledger for Postgres. All of that work is for nobody.

The `context` carries the news. When the client's connection ends, `r.Context()` ends. The request to the copy was made with that context, so its connection is closed too. In the ledger, *its* `r.Context()` ends, and Postgres gets told to stop. One closed page, and the whole chain puts down its tools. You built the ledger's half of it in
[Part I](../api/http.md), without knowing what it would be good for.

> [!WARNING]
> **Common mistake: believing that a timeout has stopped the work**
>
> We gave up after 4 seconds. Has the copy stopped? *Perhaps.* If it's frozen, it hasn't even heard that we left. It may wake up a minute later and calmly finish the payment. A timeout tells you that **you** have stopped waiting, and nothing else. What that means for trying again is the subject of [Trying Again, Safely](retries.md).

> [!NOTE]
> **What could be different**
>
> - **Passing the deadline on**: a header tells the copy how much time is left, so that it doesn't start work that can't finish in time. gRPC does that by itself.
> - **Limits from measurements**: if 99.9% of the answers come within 50 ms, then 4 seconds is very patient. A limit of, say, ten times the usual maximum notices frozen copies much sooner. It also cuts off honest slow requests on a bad day.

> [!TIP]
> **Try it**
>
> There's a server in the tests that accepts connections and never answers:
>
> ```powershell
> go test -run "RetryRules/.*frozen" -v .
> ```
>
> Compare the two frozen cases, with and without a key: which status does the client get, and how long does each take?

## Exercises

1. In `gateway.go`, remove the `if safe { … }`, so that every try may take the whole time. Run `go test -run RetryRules .` Which rows fail, and why?
2. Why does `try` stop its timer with `timer.Stop()` and look at the result?
3. The health check gives a copy 500 ms. What happens if you set that to 50 ms on a busy day?

<details>
<summary><b>Solution hints</b></summary>

1. The frozen ones that are safe to repeat. The first try uses up all the time, so there's none left for another copy, and the client gets a 504.
2. `Stop` returns false if the timer has already fired. Then the answer arrived in the same instant in which we gave up, and the context is cancelled, so we can't use it any more.
3. All copies are a little slow, so all fail the check, and all are taken out at once, although every one of them works. The gateway has turned "slow" into "down".

</details>
