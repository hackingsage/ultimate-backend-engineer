# Retries Without Double Payment

> **Source:** `api/idempotency.go`, `api/transfers_test.go` · **You'll learn:** why clients can't know what happened,
> idempotency keys, and why the key must be saved together with the money.

Your phone sends "pay 500 rupees". The train enters a tunnel. No answer arrives. Did the payment happen?

> [!IMPORTANT]
> **Pause and predict**
>
> List everything that could have happened. In which of those cases should the phone send the request again?

The request was lost on the way. Or the server crashed while working. Or it worked, and the *answer* was lost. From the
phone, all three look **identical**. If it retries, it may pay twice. If it doesn't, it may never pay.

No amount of care on the phone's side fixes this. The server has to make it safe to ask twice.

## The key

An operation is **idempotent** if doing it twice has the same effect as doing it once. Reading is idempotent. So is "set
the name to Ada". "Move 500 rupees" isn't.

We can make it so. The client invents a random **idempotency key** for each payment it *intends* to make, and sends the
same key with every attempt:

```text
POST /v1/transfers
Idempotency-Key: 7f9c2ba4e88f
```

The server remembers the keys it has seen, with the answer it gave. Same key again? Same answer again, and no money moves.

> [!WARNING]
> **Common mistake: a new key for every attempt**
>
> If the key is generated inside the retry loop, each attempt looks like a new payment, and the whole mechanism does
> nothing. The key belongs to the *intention*. Create it when the user presses the button, and keep it until you have an
> answer.

## Where to remember it

A tempting design: look for the key in a table (or in Redis), make the transfer, then save the key.

> [!IMPORTANT]
> **Pause and predict**
>
> Find two ways in which that design still pays twice.

First, two attempts arrive at the same moment. Both look, both find nothing, both pay. Second, the server crashes *after*
the transfer and *before* saving the key. The retry finds nothing, and pays again.

Both have the same cause: the key and the money are saved separately. So let's save them **together**:

```go
{{#include ../../../api/idempotency.go:idempotent}}
```

Read it as a story:

1. **Insert the key first.** The primary key allows only one row per user and key. `on conflict do nothing` means "don't
   complain, just tell me that you did nothing".
2. **If somebody is using the same key right now, the insert waits.** We didn't write any code for that. Postgres can't
   know yet whether the other transaction will commit, so it holds us until that's decided.
3. **If the key was there,** compare the hash and repeat the saved answer.
4. **If it's new,** move the money and save the answer, in the *same transaction*.
5. **Answer only after the commit.** Before it, we'd be promising something that can still be undone.

Whatever moment a crash picks, there are only two outcomes: key, money and answer are all there, or none of them is. In
both, a retry does the right thing.

## Three details that matter

**The hash.** If the same key arrives with a *different* request, something is wrong in the client. Repeating the old answer
would hide it: the client would believe that its new payment went through. So we store a fingerprint of the method, the path
and the body, and answer 422 if it differs.

**Failures aren't remembered.** If there isn't enough money, the error rolls back everything, including the key. The client
can top up and try again with the same key. It's a choice, and the box below has the other one.

**Keys belong to users.** The primary key is `(user_id, key)`. Otherwise you could send somebody else's key and get in the
way of their payment.

## Proving it

```go
{{#include ../../../api/transfers_test.go:same_key}}
```

Fifty identical requests at once. One transfer, and fifty answers that are equal *down to the byte*.

There's a nastier case, `TestDisconnectWhileWaiting`: the client hangs up while its transfer is waiting for a lock. The test
checks that nothing is left behind, and that a retry with the same key then works.

> [!NOTE]
> **What could be different**
>
> - **Remember failures too.** Some payment APIs do: once a request has started, the same key returns the same error. A client
>   then always gets one answer per key, but needs a new key after fixing the problem.
> - **Forget keys sooner.** An admin-only route, `DELETE /v1/idempotency-keys`, deletes ours once they are at least 30 days
>   old, and the job queue (project 2) calls it daily. Many APIs delete after a day or so, which needs less disk. But once a key
>   is gone, a late retry pays again, so keep keys for longer than any client keeps retrying.
> - **Natural keys.** If an order can be paid only once, then `unique (order_id)` on the payments table does the job without
>   any extra header. Use it when your data offers one.

> [!TIP]
> **Try it**
>
> Follow [What We're Building](first-request.md) to get two accounts, then run its transfer command twice without changing
> the key. Compare the `id` and `created_at` in the two answers, and then the balances.

## Exercises

1. Move the `insert into idempotency_keys` so that it runs *after* `fn`, and run the tests. Which fail, and why?
2. A client sends the same JSON with its fields in a different order. What does our server say? Is that right?
3. `POST /v1/accounts` doesn't ask for a key. What's the worst that a retry can do there? Would you add one?
4. The commit itself can fail in a strange way: Postgres commits, and the connection breaks before the confirmation reaches our
   server. We answer with an error. Walk through what happens when the client retries.

<details>
<summary><b>Solution hints</b></summary>

1. Start with `TestSameKeyAtOnce`. Now every request moves the money first and discovers the conflict afterwards. Unless you roll back at that point, they all pay,
   until the money runs out. Alice has 100 and each transfer takes 30, so three go through, and the others hear `insufficient_funds`.
2. 422, `idempotency_key_reused`, since we hash the raw bytes. A correct client resends what it sent, so it never happens by
   accident. Comparing the *meaning* of two JSON documents is more work and has its own surprises.
3. An extra, empty account. It's harmless, if untidy. A key would be reasonable, and so is leaving it out.
4. The key, the money and the answer were all saved. The retry finds the key, and gets a 201 with the original transfer. This is
   exactly the tunnel from the start of the chapter, one hop further in.

</details>
