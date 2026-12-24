# Project 7, webhooks: design

Status: approved by Arul on 2026-12-22.

Part of [Ultimate Backend Engineer](2026-12-20-ultimate-backend-engineer-design.md). Its rules for the repo, the book, dependencies and
measurements apply here too.

## What and why

A customer registers a web address, and from then on we call it whenever money moves on their accounts. The events come from the broker
(project 5).

It teaches how to call servers that you don't control: slow ones, broken ones, ones that are gone, and ones that were registered to attack
you. And it carries a promise to its end: the ledger and the broker keep one account's events in order, and so does the last step.

**Decided by Arul:** Python, and when a call fails, only the news about the *same account* waits. The rest is Claude's proposal.

### Goals

- **No event is lost silently.** Each one is delivered, or its customer can see why it wasn't. Repeats are allowed, and recognisable.
- **One account's events arrive in order at each address**, also after failures, crashes and restarts.
- **One customer's server can't slow down another's.**
- **We never connect to an address inside our own network**, whatever name a customer registers.
- **A receiver can prove that a call is from us**, and recent.

### Non-goals

- Order across accounts.
- Other kinds of events than the ledger's entries.
- Filters, custom headers or transformations per customer.
- A web page. Customers use the HTTP API.
- Proving that the customer owns the *server* they registered. Somebody could send us to a stranger's public address. What limits the harm: a call for each
  transfer of the customer, a replay at most every ten minutes, a ping at most once a minute, and an address that fails is soon called only once in
  a while. The book says so. (Replays and pings had no limit until the review.)

### What would make it a failure

- An event that is neither delivered nor visible as undelivered.
- Two events of one account reach one address *for the first time* in the wrong order. (Late repeats and replays are allowed.)
- A request that reaches an internal address: through a name, a redirect, an unusual way to write an IP address, or a name that changes its
  address between the check and the call.
- Customer A's hanging server delays customer B's news.
- Somebody sees or changes the endpoints of an account that isn't theirs.

## Approaches

What waits when a call fails?

| | Trade-off | |
|---|---|---|
| A. Everything for that address | Perfect order. One event that a server can't handle blocks everything, for days | |
| B. Nothing | Fast and simple. Events arrive in any order, and many receivers get it wrong | Built as a demonstration that goes wrong |
| C. Only the same account | Order where it matters. We track each account at each address | **Picked by Arul** |

## The pieces

`webhooks/`, a Python package with its own `pyproject.toml`. One program, `python -m webhooks`:

- `serve`: the HTTP API for customers.
- `read`: reads the broker's events and writes down what has to be delivered.
- `deliver`: makes the calls. Several can run at once.
- `migrate`, and `receive`: a small example of a receiver that does everything right.

**Dependencies:** `aiohttp` and `psycopg` with its pool, as in project 6. Signatures use the standard library. Tests use `unittest`.

**A PostgreSQL database of its own**, `webhooks_dev` and `webhooks_test`. Not the job queue: it doesn't keep order, and says so.

## Endpoints

An **endpoint** is a web address, a set of accounts whose news goes there, and a secret.

- `POST /v1/endpoints` with a `url` and `accounts`. `GET`, `DELETE`, and `POST …/enable`, `…/rotate`, `…/replay`.
- `GET /v1/endpoints/{id}/deliveries`: what was sent, every attempt, and what went wrong. `POST /v1/deliveries/{id}/retry`.

**Who may do this?** Customers send their ledger token or API key, and we ask the ledger: `GET /v1/accounts/{id}` answers only for the owner,
with 404 for everybody else. All accounts of an endpoint must pass when it's created, so they have one owner, and later one of them is
enough to recognise that owner. We store no tokens, and ask every time. Changing something needs the same right as reading the account. If the
ledger is away, managing endpoints answers `503`, and deliveries go on.

**The secret isn't stored.** It's computed from the endpoint's id, a version number and a master key that only this service has (`SECRET_KEY`,
HMAC-SHA256). It's shown when the endpoint is created and at each rotation, and never again. Rotating raises the version; for 24 hours, calls
carry both signatures, so that the receiver can switch without missing one. A second rotation within that time is refused, unless the customer says
that the old secret has leaked: then only the newest one counts, at once.

**Limits** *(Claude's call)*: 100 accounts per endpoint, 10 endpoints per account.

## Reading the events

`read` is a member of the broker's group `webhooks`. For each batch, in one database transaction, it saves the events and the deliveries
they need. Then it commits its progress at the broker. If it dies in between, the batch comes again.

**Released in order.** We remember the last released entry of each account, forever. Each event names the account's previous entry, so there
are three cases:

- It isn't newer than the last released one: a repeat. It's dropped, also when it comes back months later through `api events resend`.
- Its previous entry is the last released one: it's **released**, which means that its deliveries are created.
- Something is missing in between: it's saved and **waits**. When the missing one arrives, everything after it is released in order.

Other accounts go on meanwhile. Normally nothing is ever missing. It can happen when `read` was down for longer than the broker keeps its events (7
days). Then an operator runs `api events resend`, which can always fill the gap, because the ledger never deletes its entries. Until then, a metric and
the log say so loudly, waiting events aren't deleted, and the customer sees them in the API as `waiting`, with the reason.

When an endpoint is created, we ask the ledger for the latest entry of each account that we don't know yet: its news begins after that one. The first
event of an account that nobody has registered is released as it is. (Until the review, that was so for every account, and lost first events went
unnoticed.) An endpoint gets the events that are released after it was created.

## Delivering

A **lane** is one account at one endpoint. Only the oldest unfinished delivery of a lane may be sent. That's the whole rule for the order.

- A deliverer claims deliveries that are due, with `for update skip locked` and a **lease** longer than the call may take. It holds no database
  connection while it calls. If it dies, the lease runs out, and the call is made again. It reports with a token, so a deliverer that was frozen
  can't overwrite the result of the one that took over. Just before sending, it checks that its lease still has enough time. That leaves a tiny
  gap in which a frozen one can still send a late repeat. Receivers must cope with repeats anyway.
- A call may take 15 seconds in all, 3 of them to connect. Any `2xx` is success. Everything else, redirects included, is a failure.

**A fair share of places.** A deliverer makes at most 100 calls at once, and at most 4 to one endpoint. That alone isn't enough: 25 endpoints that answer
after 14 seconds would hold all 100 places. So there are two rooms: 75 places for endpoints that answer quickly, and 25 for those whose last
calls took longer than 2 seconds, and for new ones until their first quick answer. After each slip, it takes longer to come back, up to a day. Slow ones only get in each other's way. Looking up names has threads of its own in each room, because a
name server can be slow on purpose too.

**Trying again** with growing, randomised pauses, from 5 seconds up to 3 hours. If the server says when to come back (`Retry-After`), we
listen, up to 3 hours.

**One bad event, or a dead server?** Failures alone can't tell, least of all when there's only one event to send. So we ask with a **ping**: a signed
call of type `webhook.ping` that carries no news, and that every receiver has to accept.

- After five failures in a row, whatever the lanes, the endpoint **pauses**, and a ping is sent, again and again with growing pauses. When one is
  accepted, everything goes on. So one bad event can hold up the other accounts only for the moment that a ping takes.
- An event that has failed for three days *while pings are accepted* is the problem itself. It's **given up**, and its lane goes on. The three days count
  from its first attempt or from the endpoint's last recovery, whichever is later: an outage never counts against an event.
- When nothing at all has been accepted for three days, not even a ping, the endpoint is **disabled**, with the reason. Nothing is given up. Enabling it
  starts with a ping. If that's accepted, everything that waited is sent, in order. A server that answers `410 Gone` is disabled at once.

Delivered and given-up events, with their attempts, are kept for 30 days from their arrival. News for a disabled endpoint is kept just as long, and
the API says from when on something was deleted.

**Replay:** a customer can have one delivery sent again, also one that was given up, or everything since a moment that this endpoint has already got or
given up. Replays go to the end of their lanes, in order, with the same id. A header says that it's a replay. It isn't signed, so it's a hint for people, and no
receiver needs it.

## The call

`POST` with JSON: `type`, `timestamp`, and `data`, which is the ledger's event with entry, previous, account, amount, balance afterwards, and so on.

It follows the public [Standard Webhooks](https://www.standardwebhooks.com/) format, so customers can use existing libraries: `webhook-id` (the same for every attempt and
replay of an event), `webhook-timestamp`, and `webhook-signature` over the id, the time and the exact body. 

**What a receiver has to do** (`receive` does it, and chapter 9 explains it):

1. Check the signature over the exact bytes, and refuse calls whose time is more than five minutes off.
2. Remember each `webhook-id` together with the work, in one transaction. An id it has seen gets a `2xx` and nothing else.
3. The current balance is the one after the *highest* entry seen, whatever arrived last.
4. Accept pings, and types it doesn't know.

This is gentler than the rule for our own readers of the broker, which stop at a gap. A receiver that stopped would refuse everything after a given-up event, and a
replay could never repair it. A receiver that follows all four would even survive events in the wrong order. Many don't, and for them we keep the order.

## No doors into our own network

- Only `https`, and only ports 443 and 8443. No user name in the URL.
- When calling, we look the name up ourselves. **Every** address it leads to must be public: not private, loopback, link-local (where clouds keep their secrets),
  multicast or reserved, also when an IPv4 address is wrapped into an IPv6 one. (Python's own `is_global` calls some of those public, so it can't be the only check.) We then connect to exactly the address we checked, so a name can't change its
  mind in between. Addresses written directly into the URL go through the same check, which needs code of its own, because `aiohttp` doesn't look those up.
- Redirects are never followed, and proxy settings from the environment are ignored.
- We store the status and the kind of error, never what the server answered: otherwise our own API would be a window for the attacker.
- For development and tests, a setting allows named address ranges and plain `http` to them. It's empty by default, and `serve` and `deliver` say loudly
  when it's set.

## Tests

- **The order, broken on purpose:** version B delivers a balance of 40 after a balance of 15, and a simple receiver believes it.
- **SSRF:** a list of nasty addresses, and a name server that answers with a public address first and an internal one the second time. An internal
  server in the test must never see a connection.
- **Slow neighbours:** thirty endpoints that answer just before the time limit, with a thousand events waiting, and one that's quick. The quick one's news must stay quick.
- **Signatures** against the published examples of Standard Webhooks, and the receiver against old, changed and wrongly signed calls.
- **One bad event** is given up, and its lane goes on, also when it's the only account at the endpoint. **A dead server** gets its endpoint disabled, and
  nothing is lost when it's enabled again. An outage of 2.9 days doesn't cost an event.
- **Gaps:** a missing event holds back its account only, and `events resend` releases the rest in order. Old entries that come back are dropped.
- **Strangers:** every route as the wrong customer.
- **The chaos test:** the real ledger, the real broker, and thousands of transfers. The receivers fail, hang, and do the work but answer `500`. `read` and
  `deliver` are killed again and again. At the end, each receiver, using the published rule, must know every balance and every entry exactly, and must have seen each account's events for the first time in order. The test must fail with version B, with progress committed too early, and without the lease.

## Chapters

1. Don't Call Us, We'll Call You: what webhooks are, and a first call
2. Whose News Is It? Asking the ledger who somebody is
3. From the Broker to the Table: saved once, released in order
4. What Waits? The three choices, and lanes
5. Calling Strangers: timeouts, leases, and a fair share of places
6. Trying Again for Three Days: a bad event or a dead server
7. Is It Really You? Signatures, old calls, and changing the secret
8. No Doors Into Our Network: SSRF
9. The Other Side: writing a receiver that counts once
10. Everything Fails at Once: the chaos test, and measured results

## Done when

- Everything above works, and all tests pass, on Windows and on Linux.
- The chapters are written with every claim tried out, every command followed from a clean clone, and the book builds.
- Measured on this laptop: calls per second, the time from a transfer to the receiver, and what a hanging neighbour costs.
- An independent review is done, and its important findings are fixed.

## Needed from Arul

To run `dev-db.sql` once with the `postgres` password, as before. Nothing to download.

## Left to the builder

File layout, table and column names, exact pauses, how a claim finds the oldest delivery of each lane quickly, metric names, and chapter
wording.
