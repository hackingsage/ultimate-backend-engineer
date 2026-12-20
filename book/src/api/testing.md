# Testing and Load Testing

> **Source:** `api/*_test.go`, `api/cmd/loadgen/main.go`, `book/data/ledger-load.txt` · **You'll learn:** what's worth
> testing, how to measure speed without fooling yourself, percentiles, Little's Law, and what limits our API.

You've met most of our tests already. Let's step back and look at them as a whole, and then find out how fast this thing is.

## What's worth testing?

Our tests send requests to the whole program, with a real Postgres behind it. Few of them test a single function. That's the
opposite of the advice you often hear, and it has a reason: in this program, the hard parts live *between* the pieces. A lock
is correct or wrong together with the query, the transaction and the retry.

| Kind | Example | What it catches |
|---|---|---|
| One step at a time | `TestNaiveTransferLosesMoney` | shows one exact overlap, every time |
| Many at once | `TestConcurrentTransfers` | overlaps that nobody thought of |
| A whole table | `TestAccessMatrix` | the route somebody forgot |
| Break something | `TestHealthWithoutDatabase`, `TestKillDuringTransfers` | what happens on a bad day |
| Two sources agree | `TestOpenAPIMatchesRoutes` | documentation that drifts |

> [!IMPORTANT]
> **Pause and predict**
>
> All tests are green. What's the one thing you still don't know about them?

Whether they *can* be red. So break the code, and watch. I did it with the lock in [Transactions](transactions.md). Ten seconds of
sabotage tell you more about a test than reading it.

Go also has a **race detector**, `go test -race`, which finds two goroutines using the same memory without protection. It needs a C
compiler. Don't confuse it with our kind of race: it knows nothing about rows in a database.

## Measuring speed

How many transfers per second can we do? I could guess. I've learned not to.

The load generator starts a number of clients. Each sends a transfer, waits for the answer, and sends the next. That's called a
**closed loop**. It notes how long each one took, and reports **percentiles**:

```go
{{#include ../../../api/cmd/loadgen/main.go:percentile}}
```

Sort all the times and look 99% of the way along: that's p99. One request in a hundred was slower.

### My first measurement was wrong

I ran the whole series while I was also using the laptop. With one client, the three rounds gave 587, 48 and 225 transfers per second.
Same code, same settings. If I had run it once, I would have printed one of these in the book and drawn conclusions from it.

So I did it again with nothing else running. Now the same three rounds gave 652, 611 and 696.

> [!WARNING]
> **Common mistake: measuring once**
>
> Repeat a measurement at least three times, and mix the order: not all of A and then all of B, but A, B, A, B. Laptops slow down when they get
> hot, and then whatever came second looks worse. If the rounds disagree wildly, you've learned something about your *measurement*, and
> nothing yet about your program.

### The result

The server, Postgres and the load generator all shared one laptop, with Postgres at its default settings. Each number is the median of three
rounds of four seconds. The raw output is in `book/data/ledger-load.txt`.

| Clients | 1,000 accounts: transfers/s | p50 | p99 | 2 accounts: transfers/s | p50 | p99 |
|---|---|---|---|---|---|---|
| 1 | 641 | 1.4 ms | 3.7 ms | 652 | 1.4 ms | 3.5 ms |
| 8 | 2,806 | 2.7 ms | 4.4 ms | 936 | 4.3 ms | 51.7 ms |
| 32 | 4,226 | 7.2 ms | 16.3 ms | 804 | 42.7 ms | 104.3 ms |
| 64 | 4,145 | 14.8 ms | 37.3 ms | 949 | 67.8 ms | 117.2 ms |

Not one request failed, and the books balanced afterwards.

> [!IMPORTANT]
> **Pause and predict**
>
> The two halves of the table run exactly the same code. Why does one grow with more clients, while the other doesn't?

## The cost of taking turns

With two accounts, every transfer needs the same two rows. `for update` makes them take turns, so one transfer is being made at any
moment, however many clients there are. More clients only make the line longer: p50 goes from 1.4 to 68 ms, and the throughput hardly moves.

With a thousand accounts, two transfers rarely want the same row, so many run at once.

That's the price of the safety we bought, and now you know it in numbers. For normal customers, it's nothing. For the account of a huge shop
that receives thousands of payments per second, it's a wall. The way past it is in one of the exercises of the transactions chapter: spread one
hot account over several rows.

## Little's Law: a sanity check

There's a law of queues that's almost too simple:

> requests in progress = requests per second × seconds per request

Take the row with 32 clients: 4,226 per second × 0.0072 s = 30. We had 32 clients, so it fits. (I used p50 where the law wants the average, hence
the small difference.) If your numbers *don't* fit, your load generator is lying to you, and you should find out why before you believe
anything else it says.

It explains the last row, too. Beyond 32 clients the throughput stops growing. The system is full, so twice as many clients simply wait twice as
long: 7.2 ms becomes 14.8.

## What limits a single client?

One client manages about 650 transfers per second, so one takes around 1.5 ms. Where does it go?

My guess was the disk. At each commit, Postgres waits until its log is safely *on* the disk, and disks are slow. A guess can be tested: the
setting `synchronous_commit = off` tells Postgres not to wait. (Then a power cut can lose the last moments of confirmed transfers, so we never use it
for real.)

| 1 client, 100 accounts | Round 1 | Round 2 | Round 3 |
|---|---|---|---|
| waiting for the disk | 658 | 720 | 715 |
| not waiting | 837 | 797 | 843 |

> [!IMPORTANT]
> **Pause and predict**
>
> Was my guess right?

Mostly not. Without the disk it's only about 17% faster, so the disk isn't where most of the time goes. Now count the conversations with Postgres in one
transfer: check the token, begin, save the key, lock the accounts, insert the transfer, insert the entries, update the balances, save the answer, commit.
That's **nine** trips there and back, one after the other. I think that's where most of it goes, but I haven't measured it, so treat it as a guess. The first
exercise lets you find out.

I kept my wrong guess in the book on purpose. "Obviously it's the disk" is how people spend a week making the wrong thing faster.

> [!NOTE]
> **What could be different**
>
> - **An open loop.** Our clients wait for an answer before they ask again, so when the server gets slow, they ask less. Real customers don't do that. They
>   arrive at their own pace, and a slow server gets *more* crowded. An open-loop generator sends at a fixed rate and shows that problem. Keep it in mind
>   when you read our p99: the real world would be less kind.
> - **Two machines.** With everything on one laptop, the three programs compete for the same cores. These numbers are good for comparing two versions, and bad
>   for promising anything to anybody.

> [!TIP]
> **Try it**
>
> With the server running, and the admin's token from the [first request](first-request.md) in `$admin`:
>
> ```powershell
> $env:LOADGEN_ADMIN_TOKEN = $admin
> go run ./cmd/loadgen -accounts 2 -concurrency 32 -duration 5s
> go run ./cmd/loadgen -accounts 1000 -concurrency 32 -duration 5s
> go run . reconcile
> ```

## What you've built

Go back to the four questions from [the big picture](../start/big-picture.md):

1. **What if it happens twice?** The idempotency key.
2. **What if two happen at once?** Row locks in a fixed order, and constraints behind them.
3. **What if it stops halfway?** One transaction, and an answer only after the commit.
4. **How would I know?** Logs, metrics, `readyz`, and `reconcile`.

Say them out loud with an example for each. If you can do that, you can explain this project in an interview. These four aren't about ledgers. They'll be
waiting for us in the job queue, where "what if it stops halfway" becomes the whole point.

## Exercises

1. `pgx` can send several statements in one trip with a `pgx.Batch`. Combine the two inserts and the balance update in `postTransfer`. Measure before and
   after, in turns, three times each. Was it the round trips?
2. The connection pool allows 22 connections here. Add `?pool_max_conns=64` to `DATABASE_URL` and measure with 64 clients. Predict the result first.
3. Build an open-loop mode into `loadgen`: a `-rate` option that starts a request every 1/rate seconds, whether or not earlier ones have finished. Choose a rate
   above our limit, and watch what happens to p99.
4. Pick any line in `transfers.go` or `idempotency.go`. Change it so that it's wrong, and see whether a test notices. If none does, you've found the
   next test to write.

<details>
<summary><b>Solution hints</b></summary>

1. The entries need the transfer's id, which the database makes. Create the id in Go, or write all three steps as one statement with `with`. Whatever you find,
   write down the numbers of all the rounds and not only the best.
2. More connections help only if Postgres has free cores to use them. If it doesn't, you've moved the queue from the pool into the database.
3. Above the limit, the line grows for as long as you keep sending. p99 then depends on how long you measure, which is a sign that "p99" has stopped meaning
   anything.
4. This is called mutation testing, and there are tools that do it for you. Doing it by hand once teaches you more.

</details>
