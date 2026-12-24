# The Other Side

> **Source:** `webhooks/webhooks/receive.py`, `webhooks/tests/test_receive.py` · **You'll learn:** how to write a receiver that counts every
> event once, four rules that are enough, and what happens when it dies at the worst moment.

So far we've been the caller. Now change sides: you're Meera, and calls arrive at your shop. Some come twice. Some come late. Some aren't
from us. In the end, your books must be right to the last coin.

Our example receiver, `receive.py`, is one short file. This chapter shows all of it, part by part.

## Four rules

1. **Check the signature** over the exact bytes, and refuse calls that are more than five minutes off.
2. **Remember each `webhook-id` together with the work**, in one transaction. An id that you've seen gets a `2xx` and nothing else.
3. **The current balance is the one after the highest entry** that you've seen, whatever arrived last.
4. **Accept pings, and types that you don't know.**

That's what we tell our customers. The rest of the chapter is about why.

The receiver keeps its data in SQLite, a database that's a single file and comes with Python. There are two tables, one for the ids and one
for the accounts:

```python
{{#include ../../../webhooks/webhooks/receive.py:tables}}
```

```python
{{#include ../../../webhooks/webhooks/receive.py:init}}
```

## Rule 1: who's calling?

This is where a call arrives:

```python
{{#include ../../../webhooks/webhooks/receive.py:post}}
```

It reads the raw bytes, checks them with [`sign.verify`](signatures.md), and answers `401` if anything is wrong. Only then does it read the
JSON. The order matters: until the signature fits, the body is just something that a stranger wrote.

## Rule 2: once

> [!IMPORTANT]
> **Pause and predict**
>
> The shop does its work and answers `204`. Then the connection breaks, before the answer reaches us. What do we do? What does the shop get?

We don't know whether it worked, so we call again. The shop gets the same event a second time, and nobody did anything wrong. You know this
from [the broker](../broker/once.md): *at least once* is the best that anybody can promise over a network. So the receiver has to recognise
a repeat.

That's what `webhook-id` is for. It's the same for every attempt, and for every [replay](three-days.md). `insert or ignore` puts it into
`seen`, and says whether it was new. If not, there's nothing to do. The answer is still `204`. It means "I have it", and that's true. With
an error, we'd call again, and again.

The important word in the rule is *together*:

```python
{{#include ../../../webhooks/webhooks/receive.py:take}}
```

`with self.db` is a transaction. At its end, both are saved, the id and the work, or neither is.

> [!WARNING]
> **Common mistake: remembering the id first**
>
> Save the id, then do the work. It looks tidy, and works in every demo. But if the program dies between the two, the id is there and the
> work isn't. We call again, the shop says "I know that one", and the event is lost for good. The other way round, work first and then the
> id, counts it twice. Only one transaction does it right.

### Killed between work and answer

What if the receiver dies *after* the transaction, but before its answer? Then the work is done and we don't know it. We call again, the id
is there, and it says `204`. Nothing is counted twice. If it dies *before* the end of the transaction, nothing is saved, and the next call
does it all.

There's no third case. That's the beauty of a transaction: it has no middle. `KilledTest` checks it with the real program. It kills it six
times at random moments while it sends 300 events or more, each one until it's accepted. At the end, the number of events and the balance
must be exactly right.

## Rule 3: the highest entry wins

Each event says what the balance is afterwards, `balance_after`. So the shop doesn't have to add anything up. But which event is the current
one?

> [!IMPORTANT]
> **Pause and predict**
>
> "The last one that arrived" is the obvious answer. When is it wrong?

When an old one comes late. Say that Meera's account had 30 after entry 3, and entry 2 arrives after it: a [replay](three-days.md), for
example, that somebody asked for, of an event that had been given up. The ledger's entry ids only grow for each account. So the event with
the highest `entry` is the newest, no matter when it arrives:

```python
{{#include ../../../webhooks/webhooks/receive.py:work}}
```

I replaced the `case` by `balance = excluded.balance`, so that the last one wins. The test sends the entries 1, 3 and 2, and the shop ends
with 99 instead of 30.

### Would it survive version B?

In [What Waits?](lanes.md), version B sent events in any order, and a simple receiver ended up with the wrong balance. Ours wouldn't. It
counts each id once, and takes the balance from the highest entry. The order doesn't matter to either of them.

Then why did we go to so much trouble to keep it? Because we can't choose our customers' code. Many receivers believe the last message, and
never notice. And some work really needs the order: "the balance fell below 100, so send a warning" makes no sense if the story is told
backwards. A good service keeps the order, and a good receiver doesn't depend on it. If both do their part, one of them may fail.

### Why not stop at a gap?

Our own readers of the broker [stop when something is missing](../broker/once.md#the-rule). Each event names the one before, so the shop
could do that too. It mustn't. Suppose we gave an event up after three days because the shop's server couldn't handle it. A shop that
insists on it would refuse everything that comes after, forever. So it goes on. Its balance is right anyway, and if it wants the missing
one, it can ask for a replay. Then its id is new, it's counted, and the balance stays, because its entry isn't the highest.

## Rule 4: say yes to what you don't know

A ping asks "are you there?". It has a type of its own, `webhook.ping`, and no news. If you refuse it, we think that your server is down,
and the endpoint [stays paused](three-days.md).

And one day we may have a new type of event. A receiver that answers `400` to it fails five times in a row, and gets no news about its money
because of a message that it doesn't care about. So: check the signature, remember the id, and answer `204`.

## The rest of it

`show` lets you look at the books, and `app` puts everything together:

```python
{{#include ../../../webhooks/webhooks/receive.py:app}}
```

A body of more than 64 KiB gets a `413`, before anything is done with it. Our calls are far smaller, and strangers can send anything.

`GET /` asks for no password, because this is an example, and it listens on `127.0.0.1` only. A real shop must not show its books to
everybody.

## Answer quickly

We wait 15 seconds, and whoever takes longer than 2 goes to [the slow room](strangers.md). Our receiver works before it answers, because one
line in a table is quick. If your work takes longer, such as sending an email or making a PDF, don't do it during the call. Save the event
and its id in one transaction, answer, and let a [job queue](../queue/first-job.md) do the rest. Rule 2 still holds. The "work" is now
"write down that there's work".

> [!NOTE]
> **What could be different**
>
> - **Take the call only as a hint.** "Something happened on this account": then ask the ledger's API for the truth. Lost, doubled and
>   swapped calls can't hurt any more. It costs one more request for each call, and needs the ledger to be up.
> - **Forget old ids.** Ours are kept forever. We delete finished deliveries after 30 days, so a receiver that keeps its ids for longer than
>   that recognises everything that we can still replay for a customer.
> - **A bigger database.** With several copies of the shop, SQLite's single file isn't enough. In Postgres, it's the same two steps in one
>   transaction, with `on conflict do nothing`.

> [!TIP]
> **Try it**
>
> You can play the caller yourself. In the `webhooks` folder, start a receiver with a secret of your own:
>
> ```powershell
> .venv\Scripts\python -m webhooks receive 9300 "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
> ```
>
> And in a second terminal, send it entries in the wrong order, and one of them twice:
>
> ```powershell
> $code = @'
> import json, time, urllib.request
> from webhooks import sign
> for entry, balance in ((1, 10), (3, 30), (2, 99), (3, 30)):
>     data = {'entry': entry, 'account': 'a', 'balance_after': balance}
>     body = json.dumps({'type': 'account.entry', 'data': data}).encode()
>     headers = sign.headers(f'evt_{entry}', int(time.time()), body, ['whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw'])
>     with urllib.request.urlopen(urllib.request.Request('http://127.0.0.1:9300/', body, headers)) as answer:
>         print(entry, answer.status)
> '@
> $code | .venv\Scripts\python -
> curl.exe -s http://127.0.0.1:9300/
> ```
>
> It says `204` four times, and the books are right:
>
> ```text
> [{"account": "a", "events": 3, "entry": 3, "balance": 30}]
> ```
>
> Four calls, three events, and the balance of entry 3, although entry 2 came after it. Now change the secret in the second terminal, and
> send again.

## Exercises

1. In a copy of the folder, make the mistake from above: put `self.db.commit()` right after the line with `insert or ignore`. Run
   `tests.test_receive`. What does it say?
2. Take `new and` out of `if new and event["type"] …`. Which numbers are wrong now, and which one is still right? Why?
3. A shop sends an email for each payment. Emails can't be rolled back. What should it do, and what can still go wrong?

<details>
<summary>Solution</summary>

1. `test_failing_in_the_middle_of_the_work` fails with `[] != [('a', 1, 1, 10)]`. The work failed, the id stayed, and the repeat was taken
   for something that was done. The shop will never hear of entry 1.
2. The number of events: 5 instead of 3, since two were repeats. The balance is still right. "The balance is 30" can be said twice without
   harm, and "one more event" can't. That's the difference between setting and adding, as in [It Will Run Twice](../queue/twice.md).
3. Write "send this email" into a table, in the same transaction as the id, and let another program send it. If that one dies between
   sending and noting that it did, the customer gets two emails. That can't be ruled out completely, only made rare, or harmless with a key
   that the email service recognises.

</details>
