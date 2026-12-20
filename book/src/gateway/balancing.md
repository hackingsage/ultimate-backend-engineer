# Which One?

> **Source:** `gateway/balance.go`, `gateway/balance_test.go` · **You'll learn:** round robin and its weakness, why two random choices
> beat one, and why choosing and counting must be one step.

Three copies, and a request. Which one gets it?

## Taking turns

The obvious answer is **round robin**: one, two, three, one, two, three. It's fair, and it needs a single counter.

> [!IMPORTANT]
> **Pause and predict**
>
> Copy two has become slow: each request takes a second there, and 10 ms elsewhere. 300 requests per second come in. How many are waiting at copy two after a few seconds?

It still gets its fair share, 100 per second, and each stays for a second. So about 100 requests are stuck there at any time, against one on each of the others. A third of your customers wait for a second. Round robin
counts what it *hands out*, and never looks at what comes *back*.

## The least busy

Better: count the requests in progress at each copy, and choose the one with the fewest. Now a slow copy fills up and gets fewer new ones. It corrects itself, and we never had to measure how fast anybody is.

There's a catch that appears only with several gateways, or with old information. If everybody can see that copy three is the emptiest, *everybody* sends the next request there. It's swamped, the next one looks empty, and so on. It's called the
**herd effect**.

## Two random choices

The fix is wonderfully lazy. Pick **two** copies at random, and take the less busy of the two.

```go
{{#include ../../../gateway/balance.go:pick}}
```

Chance keeps the herd apart, since not everybody looks at the same copy. And the comparison keeps the load even. You might think that comparing two is only a little better than choosing one blindly. It's *enormously* better, and adding a third or fourth choice hardly helps any
more. Mathematicians call it "the power of two choices".

You can check a small case by hand. Four copies have 0, 1, 2 and 3 requests in progress. There are six possible pairs:

| Pair | Goes to |
|---|---|
| 0-1, 0-2, 0-3 | the one with 0 |
| 1-2, 1-3 | the one with 1 |
| 2-3 | the one with 2 |

So the emptiest gets half of the requests, the next a third, the next a sixth, and the busiest **none**, because it loses every comparison. Our test picks thousands of times and checks exactly these shares.

A slow copy is avoided without any rule about slowness. When we tested the gateway with a copy that had stopped answering, the waiting requests piled up there, it lost each comparison, and new requests went elsewhere, before any health check had noticed anything.

## One step, not two

> [!IMPORTANT]
> **Pause and predict**
>
> `b.inFlight++` happens inside the lock. Suppose we chose inside the lock and counted just after it. What would go wrong when 100 requests arrive together?

You've seen this bug in every part of this book. All of them look before any of them has counted, so all see the same numbers and make the same choice. Look and act have to be one step: there it was `for update`, here it's a mutex.

Forgetting to count *down* is just as bad. Each `pick` needs exactly one `done`. Miss it in some rare error path, and this copy looks a little busier forever, until it gets nothing at all. The tests check that all counters are back at zero at the end.

> [!WARNING]
> **Common mistake: treating "fast" as "healthy"**
>
> A broken copy that answers every request with an error in one millisecond looks wonderfully idle. The less busy rule sends it *more and more* traffic. Balancing alone can make an outage worse. It needs the [next chapter](breaker.md).

> [!NOTE]
> **What could be different**
>
> - **Weights**, if the copies run on different machines. Compare requests in progress divided by the weight.
> - **Choosing by key**: the same customer always goes to the same copy. Useful if the copy has that customer's data in its memory. Our cache, the next project, is built on it.
> - **Measuring response times** instead of counting. More precise, and harder: how old may a measurement be?

> [!TIP]
> **Try it**
>
> ```powershell
> go test -run TwoRandomChoices -v .
> ```
>
> Then make the choice blind, by removing the comparison in `pick`, and run it again.

## Exercises

1. With only two copies, what does "two random choices" turn into?
2. `maxInFlight` is 100 per copy. Why have a limit, when the balancer already avoids busy copies?
3. Two gateways stand in front of the same copies. Each counts only its own requests. Is the choice still good?

<details>
<summary><b>Solution hints</b></summary>

1. Both copies are always the pair, so it's simply "the less busy one".
2. If *all* are busy, the least busy one is still too busy. The limit makes the gateway say "no" quickly, instead of piling up work that nobody will finish in time.
3. Mostly. A slow copy collects requests from both, so both avoid it. This is where chance matters: two gateways that always chose the emptiest would often choose the same one.

</details>
