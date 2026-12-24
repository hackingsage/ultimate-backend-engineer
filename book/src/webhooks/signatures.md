# Is It Really You?

> **Source:** `webhooks/webhooks/sign.py`, `webhooks/webhooks/api.py`, `webhooks/tests/test_sign.py` · **You'll learn:** what an HMAC is,
> what we sign and why each part is in it, how old calls are refused, how to compare without giving hints, and how to change a secret
> without missing a call.

A customer's server has a public address. It has to, or we couldn't call it. But then everybody else can call it too, and send this:

```json
{"type": "account.entry", "timestamp": "2026-12-22T10:00:00Z", "data": {"account": "…", "amount": 1000000, "balance_after": 1000000}}
```

If the shop behind it believes that, it ships goods that nobody paid for. So the receiver needs a way to tell our calls from all others.

## A fingerprint with a secret in it

Start with a **hash**. SHA-256 is a function that turns any bytes into 32 bytes, always the same ones for the same input. Change one
character, and the result is a completely different one:

```text
sha256("pay 10")   6342c1bb43f96dc6…
sha256("pay 11")   4ea3728cb28864b7…
```

Nobody knows a way back, from the 32 bytes to a text that gives them. So a hash is like a fingerprint of a message.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose we send the hash of the body along in a header, and the receiver computes it again and compares. Which attack does that stop?

None. SHA-256 is no secret. Whoever invents a message can compute its hash as well as we can. It only helps against accidents.

What's missing is something that only we and the receiver know: a **secret**. Mix it into the hash, and nobody else can compute the result.
There's a standard way of mixing, called **HMAC**. (Just putting the secret in front of the message isn't safe with SHA-256: somebody who
has seen one hash can compute the right one for a longer message, without knowing the secret. HMAC hashes twice, and closes that hole.) With
`our secret` as the secret:

```text
hmac("our secret", "pay 10")   5fc0fe8ea454854f…
hmac("our secret", "pay 11")   25260ae3d23f0fc7…
```

We send the message together with this value, the **signature**. The receiver has the same secret, computes the value from what arrived, and
compares. If both are equal, two things are clear: the sender knew the secret, and nobody changed a byte on the way.

Python has it built in: `hmac.digest(key, message, "sha256")`.

## What's in it

A call carries three headers, and the signature covers three things:

```python
{{#include ../../../webhooks/webhooks/sign.py:sign}}
```

The text that gets signed is the id, a dot, the time, a dot, and the body. Each part is there for a reason:

- **The body**, byte for byte. Otherwise somebody on the way could turn 10 into 1000000.
- **The id.** The receiver uses it to recognise [repeats](receiver.md). If it weren't signed, somebody who has caught one real call could
  send it again and again under new ids, and each would count.
- **The time.** Without it, a call that was caught today would still be good in a year.

And the dots keep the parts apart. Without a border, the id `a1` with the time `23` would give the same text as `a` with `123`. But a border
only works if it can't occur inside a part. That's why an id with a dot is refused, when we sign and when we check.
`test_a_dot_cannot_move_the_border` shows the trick that this stops: one real signature that also fits a call with another id, another time
and another body.

> [!WARNING]
> **Common mistake: signing the JSON that you understood**
>
> Many frameworks hand you the body as an object, already read. If you write that back to JSON to check the signature, a space, the order of
> the fields or the way a number is written may differ. Then the hash is a completely different one, and real calls are refused. Take the
> bytes as they came, check them, and only then read them.

## The other side of it

```python
{{#include ../../../webhooks/webhooks/sign.py:verify}}
```

### Old calls

Sending a caught call again is called a **replay attack**. The signature is right, since we made it. So the receiver looks at the time: more
than 300 seconds off, in either direction, and it's refused. An attacker can't change the time, because it's signed.

Why not 10 seconds? Because two computers never quite agree what time it is, and a call can take a while. Five minutes is what the
standard's own libraries use too. And within these five minutes? Then the id stops it: it has been seen already.

When *we* try again after a failure, the call gets a new time and a new signature. The id and the body stay the same.

### Comparing without hints

> [!IMPORTANT]
> **Pause and predict**
>
> `==` on two byte strings may stop at the first difference. How could an attacker use that, without ever seeing the right signature?

They send a made-up call with a signature that starts with `A`, then one with `B`, and so on, many times each, and measure how long we take
to say no. If one letter takes a tiny bit longer, the comparison got one step further: that letter was right. Then comes the next one.
Instead of trying all possible signatures, they'd find one character after the other.

Over a real network that's hard, because the differences are far smaller than the noise. But it costs us nothing to rule it out.
`hmac.compare_digest` takes equally long wherever the first difference is. You met it when the RAG platform [checked its
keys](../rag/too-many.md#who-may-ask).

## Not our own invention

We didn't make this format up. It's called [Standard Webhooks](https://www.standardwebhooks.com/), and several companies agreed on it. So
our customers don't have to write what you've just read. There are ready libraries, and they know the names of the headers, the dots and the
five minutes.

But then ours must be *exactly* the same. A test that signs with our code and checks with our code proves nothing about that. If both had
the same mistake, it would pass. So our tests use an example from the standard's own libraries:

```python
{{#include ../../../webhooks/tests/test_sign.py:published}}
```

Same secret, same id, same time, same body. If our signature is the published one, down to the last character, our code speaks the same
language as theirs.

## A secret that nobody stores

Every endpoint has a secret of its own, or one customer could sign calls to another. Where do we keep them?

The usual answer is a column in the database. But a password can be stored [as a hash](../api/auth.md), and this can't: we need the real
secret for every call. So whoever gets to see the table, or an old backup of it, could sign calls to every customer.

We don't store them at all. We compute them:

```python
{{#include ../../../webhooks/webhooks/sign.py:secret}}
```

It's HMAC again, for another purpose. The key is the setting `SECRET_KEY`, which only this service has. The message is the endpoint's id and
a version number. The same input always gives the same secret, so we can compute it again for each call. The table holds the id and the
version, and neither is worth stealing.

What it costs: everything hangs on that one key. If it leaks, all secrets have leaked. If you lose or change it, every customer needs a new
secret. So keep it where you keep your most important password, and not next to the backups.

The customer sees the secret in the answer to creating the endpoint, and when it's changed. No other route shows it. And because it's in the
answer, that one says `Cache-Control: no-store`: nothing on the way may keep a copy.

## Changing it

Somebody leaves the company, or a rule says "once a year". The customer wants a new secret. That's called **rotation**.

> [!IMPORTANT]
> **Pause and predict**
>
> We switch to the new secret at once, and tell the customer. Their server still has the old one. What happens until they've changed it?

All our calls are refused. Five in a row, and the endpoint [is paused](three-days.md). And the customer can't change it *before* we do,
because then their server refuses what's still signed with the old one. Two computers can't switch at the same moment.

So for 24 hours, a call carries **two** signatures, separated by a space:

```text
webhook-signature: v1,<made with the new secret> v1,<made with the old secret>
```

`verify` looks at each of them, and one that fits is enough. A server with the old secret finds the second one, and a server with the new
secret finds the first. The customer has a day to change it, whenever they like, and no call is missed.

```python
{{#include ../../../webhooks/webhooks/api.py:rotate}}
```

Look at the `where`. A second rotation within the 24 hours would make version 3. We'd sign with 3 and 2, and a server that still has version
1 would be locked out, although we promised it a day. So the answer is `409`, and says until when the older secret counts.

### Leaked

There's one case in which a day of patience is wrong: somebody else has the secret. With `{"leaked": true}`, only the newest one counts, at
once, and it works within the 24 hours too. Calls fail until the customer's server has the new secret, but none is lost: we [try
again](three-days.md).

Be careful about what this does. It changes what *we* sign with. A forger with the old secret doesn't need us. They're stopped at the moment
when the *receiver* forgets the old one, and only the customer can do that.

> [!NOTE]
> **What could be different**
>
> - **A pair of keys.** With HMAC, both sides know the secret, so the receiver could forge a call to itself, and claim that it was us. With
>   a private key for signing and a public one for checking, only we could have done it. Standard Webhooks has that too, as `v1a`. It's
>   worth it when somebody has to prove a call to a third person.
> - **A list of our IP addresses** that the customer lets in. Some want that in addition. Alone it's weak: addresses change, and everybody
>   else in the same cloud may share them.

> [!TIP]
> **Try it**
>
> The published example, in the `webhooks` folder:
>
> ```powershell
> $code = @'
> from webhooks import sign
> secret = 'whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw'
> print(sign.headers('msg_p5jXN8AQM9LWM0D4loKWxJek', 1614265330, b'{"test": 2432232314}', [secret]))
> '@
> $code | .venv\Scripts\python -
> ```
>
> Compare the signature with the one in the test above. Then change one character of the body.

## Exercises

1. In a copy of the project, take the time out of the signature: in `_signature`, write `f"{id}."` instead of `f"{id}.{timestamp}."`. What
   can an attacker do now, although the receiver still checks the five minutes? Which tests notice?
2. A receiver reads the body with `json.loads`, and checks the signature over `json.dumps` of the result. It works with all our events, in
   Python. Why, and what would you say to somebody who ships it?

<details>
<summary>Solution</summary>

1. They catch one real call, and can use it forever: they write the current time into the header, and the signature still fits, because it
   doesn't cover the time. Three tests of `tests.test_sign` notice, `test_published_example` first. The receiver's own test with an old call
   still passes. It leaves the old time in the header, so the five minutes stop it. That's one more reason for the published example: it
   catches mistakes that both of our sides make together.
2. Our bodies happen to be written the way Python writes JSON, with a space after each comma and colon. So reading and writing gives back
   the same bytes. Nobody promises that. JavaScript, for example, leaves the spaces out, and the day we change a space on our side, every
   call is refused. It's right by accident, and that's the worst kind of right.

</details>
