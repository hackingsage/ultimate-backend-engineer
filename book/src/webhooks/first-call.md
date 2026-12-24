# Don't Call Us, We'll Call You

> **Source:** `webhooks/webhooks/__main__.py`, `webhooks/webhooks/config.py`, `webhooks/webhooks/deliver.py`, `webhooks/dev-db.sql`,
> `book/data/webhooks-bench.txt` · **You'll learn:** what a webhook is, why asking all the time is a waste, the path of one event through
> six programs, and how to get your first call.

Meera sells tea online. Her customers pay into an account at our ledger, and as soon as the money is there, her shop should pack the box.
How does the shop find out?

## Are we there yet?

The simplest way is to ask. `GET /v1/accounts/{id}/entries`, look for something new, wait a bit, ask again. That's called **polling**, and
you've seen it before: a worker that [asks the queue for jobs](../queue/waking.md) does it too.

> [!IMPORTANT]
> **Pause and predict**
>
> The shop asks every ten seconds and gets twenty payments a day. How many of its questions are answered with "nothing new"? And how long
> does a customer wait, on average, until the shop knows?

A day has 86,400 seconds, so that's 8,640 questions, and at least 8,620 of them were for nothing. Still, the news is five seconds old on
average. Ask more often, and you waste more. Ask less often, and you wait longer. And it's the same for every other customer of the
ledger, all day and all night.

So we turn it around. The shop gives us an address, once: "when something happens on my account, `POST` it here". Then it does nothing
until we call. Such a call is a **webhook**. There's no new technology in it. It's an ordinary HTTP request, only the roles are swapped:
our server is the client now, and the customer's program is the server.

An address that somebody registered, together with the accounts whose news goes there, is called an **endpoint**.

## The path of one event

```mermaid
flowchart LR
    T["transfer"] --> L[("ledger:<br/>entries and<br/>outbox")] -->|"same<br/>order"| B["broker"]
    B --> R["read"] --> P[("Postgres:<br/>events,<br/>deliveries")] --> D["deliver"] -->|"signed<br/>POST"| S["Meera's<br/>shop"]
    C["Meera"] -->|"registers<br/>an endpoint"| A["serve"] --> P
```

The left half exists already. A transfer writes its entries and its rows in the [outbox](../broker/outbox.md) in one transaction. The
sender passes them on to the [broker](../broker/log.md). The right half is new, and it's three commands of one Python program:

- `serve` is the HTTP API. Customers register their endpoints there, and look up what was sent.
- `read` takes the events from the broker and writes down what has to be delivered, and to whom.
- `deliver` makes the calls.

They never talk to each other. They share a database, and that's all. So any of them can stop, crash or be restarted while the others go
on. Customers can't register anything while `serve` is down, but the calls go out. If `deliver` is down, the news piles up in the table and
waits.

## What's hard about calling strangers

One `POST` is one line of code. This part has ten chapters. What are the other nine about?

So far, all our programs called programs that *we* wrote. If one of them was slow, we could repair it. Now we call servers that we've
never seen, run by people we don't know:

- **They're down**, for a minute or for a weekend. Do we throw the news away? For how long do we try?
- **They're slow.** One that answers after 14 seconds holds up a call for that long. Thirty of them mustn't hold up everybody else.
- **They lose our call, or their answer gets lost.** Then they hear the same thing twice, as in [At Least Once, Counted
  Once](../broker/once.md).
- **They must be able to trust us.** Anybody can send a `POST` to the shop's address and claim that money has arrived. How does the shop
  know it's really us?
- **Some are attackers.** They register an address *inside our own network*, and let us call it for them.

And one promise comes from the earlier parts: the ledger and the broker keep one account's events in order. It would be a pity to lose
that in the last step.

## Setting up

You need the ledger from [Part I](../api/first-request.md), the broker from [Part V](../broker/log.md) and Python 3.13. If you've done
Part VI, this looks familiar. In the `webhooks` folder:

```powershell
python -m venv .venv
.venv\Scripts\python -m pip install -e .
& "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
```

The first two lines make a [virtual environment](../rag/asking.md#setting-up) and install our package in it. The third asks for the
`postgres` password, and creates a login and two databases.

Now the programs, each in a terminal of its own. First **the broker**, in the `broker` folder:

```powershell
go run . serve dev.json
```

Then **the ledger**, in the `api` folder. New is `BROKER_URL`. Without it, the events stay in the outbox:

```powershell
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
$env:BROKER_URL = "http://127.0.0.1:9001"
go run . migrate
go run . serve
```

The three new programs run in the `webhooks` folder. Open three terminals there, and type these settings into **each** of them:

```powershell
$env:DATABASE_URL = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_dev"
$env:SECRET_KEY = "only-for-development-0123456789-abcdef"
$env:ALLOW_NETWORKS = "127.0.0.1/32"
```

Then, one line in each terminal, and `migrate` before the first:

```powershell
.venv\Scripts\python -m webhooks migrate
.venv\Scripts\python -m webhooks serve
```

```powershell
.venv\Scripts\python -m webhooks read
```

```powershell
.venv\Scripts\python -m webhooks deliver
```

`serve` listens on `http://127.0.0.1:8095`. It finds the ledger at port 8081 and the broker at 9001, unless `LEDGER_URL` and `BROKER_URL`
say otherwise. What are the two new settings?

**`SECRET_KEY`** is what every endpoint's secret is computed from. It must have at least 32 characters, and `serve` and `deliver` need the
same one. [Is It Really You?](signatures.md) explains it.

**`ALLOW_NETWORKS`** names networks that may be called although they aren't public. Your "customer" will run on your own machine, at
`127.0.0.1`, and normally we refuse to call that. `serve` and `deliver` both complain when they see the setting:

```text
WARNING webhooks.api ALLOW_NETWORKS is set: customers may register addresses in 127.0.0.1/32. Never do this in production
```

> [!WARNING]
> **Common mistake: taking a development setting along to production**
>
> With this setting, a customer can register `http://127.0.0.1:9001/`, and our own server calls our own broker for them. On your laptop
> you're the only customer. On a real server, that's a hole in the wall. So it's empty unless somebody sets it, and it's loud when
> somebody does. [No Doors Into Our Network](ssrf.md) is all about this.

## The first call

One more terminal, for you. We need a customer with two accounts and some money. This is the function from [Part
I](../api/first-request.md), a little more general, so that it can talk to two services:

```powershell
$ledger = "http://127.0.0.1:8081/v1"
$hooks = "http://127.0.0.1:8095/v1"
function Send($url, $body, $token, $key) {
    $headers = @{}
    if ($token) { $headers["Authorization"] = "Bearer $token" }
    if ($key) { $headers["Idempotency-Key"] = $key }
    Invoke-RestMethod $url -Method Post -Headers $headers -ContentType "application/json" `
        -Body ([Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json)))
}
$meera = @{ email = "meera@example.com"; password = "tea for two" }
Send "$ledger/users" $meera
$token = (Send "$ledger/sessions" $meera).token
$shop = (Send "$ledger/accounts" @{ name = "shop"; currency = "INR" } $token).id
$taxes = (Send "$ledger/accounts" @{ name = "taxes"; currency = "INR" } $token).id
```

Meera registers her endpoint, for the shop's account only:

```powershell
$endpoint = Send "$hooks/endpoints" @{ url = "http://127.0.0.1:9100/"; accounts = @($shop) } $token
$endpoint
```

```text
id               : 01a29ec6-0633-7bce-8665-3dde7562967c
url              : http://127.0.0.1:9100/
state            : active
…
accounts         : {01a29ec6-0621-7c22-b899-d9055fa2744b}
pending          : 0
waiting          : 0
secret           : whsec_/sreIcQxf/hLA2U6eUEp7KAPdaLENMPKhI/LSsHeYxU=
```

She used her *ledger* token. How can this service know it? That's [the next chapter](whose.md). And look at `secret`: you see it now, and
never again.

The secret goes to Meera's shop, because that's how it will recognise us. Let's start the shop, in one more terminal in the `webhooks`
folder. `receive` is a small example of a receiver that does everything right. Put your own secret in, in quotes:

```powershell
.venv\Scripts\python -m webhooks receive 9100 "whsec_…"
```

Money comes from an admin. If you don't have one any more, make a new one in the `api` folder, with `DATABASE_URL` set as above:

```powershell
go run . create-admin boss@example.com
```

Then, back in your terminal:

```powershell
$admin = (Send "$ledger/sessions" @{ email = "boss@example.com"; password = "the password you typed" }).token
Send "$ledger/deposits" @{ to_account = $shop; amount = 10000; currency = "INR" } $admin "tea-1"
Send "$ledger/transfers" @{ from_account = $shop; to_account = $taxes; amount = 1800; currency = "INR" } $token "tax-1"
```

Look at the terminal of `receive`:

```text
======== Running on http://127.0.0.1:9100 ========
(Press CTRL+C to quit)
2026-12-22 22:51:51,275 INFO aiohttp.access 127.0.0.1 [22/Dec/2026:22:51:51 +0530] "POST / HTTP/1.1" 204 119 "-" "webhooks"
2026-12-22 22:51:51,299 INFO aiohttp.access 127.0.0.1 [22/Dec/2026:22:51:51 +0530] "POST / HTTP/1.1" 204 119 "-" "webhooks"
```

Two calls, and nobody asked for them. What did the shop make of them?

```powershell
curl.exe -s http://127.0.0.1:9100/
```

```json
[{"account": "01a29ec6-0621-7c22-b899-d9055fa2744b", "events": 2, "entry": 3, "balance": 8200}]
```

₹100.00 came in, ₹18.00 went to the taxes, and the shop knows that ₹82.00 are left.

> [!IMPORTANT]
> **Pause and predict**
>
> The transfer changed *two* accounts, the shop and the taxes. Why were there only two calls, and not three?

The endpoint is for the shop's account alone. The other half of the transfer arrived at `read` too, and was written down, but nobody has
registered for it.

The news itself looks like this:

```json
{"type": "account.entry", "timestamp": "2026-12-22T17:21:51.051501Z", "data": {"kind": "transfer", "entry": 3, "previous": 2,
 "account": "01a29ec6-0621-7c22-b899-d9055fa2744b", "amount": -1800, "balance_after": 8200, "currency": "INR", …}}
```

`data` is the ledger's event, with the same fields that went through [the broker](../broker/once.md#the-rule). A call with a signature
needs a few headers too, and they come in [Is It Really You?](signatures.md)

(Meera's token is good for 24 hours. If you come back tomorrow and get 401, run the line with `/sessions` again.)

How fast is it? We measured from the ledger's answer to a transfer until the receiver had the news, with everything on one laptop (Intel
Core Ultra 9 185H, Windows 11). In three rounds of 40 transfers, the median was 155, 141 and 154 milliseconds. The shop that asks every
ten seconds waits five *seconds* on average.

> [!NOTE]
> **What could be different**
>
> - **Polling, after all.** It's simple, it needs no public address, and the customer decides when. For a report that's made once a night,
>   it's the right choice. Good webhook services offer both: a call says "something happened", and the API can always be asked.
> - **A connection that stays open**, with [events that are sent down the line](../rag/too-many.md#an-answer-in-pieces) or a WebSocket.
>   Good for a web page that's open now. A server that wants to hear about things for years would have to keep a connection for years.
> - **Let customers read the broker.** That's what our own services do. But then every customer needs an account at the broker, and may see
>   only their own events. An HTTP `POST` is something that everybody can receive.

## What's ahead

1. **Don't Call Us, We'll Call You**: this chapter.
2. [Whose News Is It?](whose.md) Asking the ledger who somebody is.
3. [From the Broker to the Table](table.md): saved once, released in order.
4. [What Waits?](lanes.md) When a call fails, what has to wait for it?
5. [Calling Strangers](strangers.md): time limits, leases, and a fair share of places.
6. [Trying Again for Three Days](three-days.md): a bad event, or a dead server?
7. [Is It Really You?](signatures.md) Signatures, old calls, and changing the secret.
8. [No Doors Into Our Network](ssrf.md): customers who want us to call ourselves.
9. [The Other Side](receiver.md): writing a receiver that counts once.
10. [Everything Fails at Once](everything.md): the chaos test, and measurements.

## Exercises

1. Stop `deliver` with Ctrl+C, and make another transfer with a new key, `"tax-2"`. What does the shop know? Ask our API too:
   `(Invoke-RestMethod "$hooks/endpoints/$($endpoint.id)" -Headers @{ Authorization = "Bearer $token" }).pending`. Then start `deliver`
   again.
2. Now stop `receive` instead, make a transfer, wait a few seconds, and start `receive` again. How long does it take until the news
   arrives? And what does the shop say about the balance now, and about the number of events? Why?
3. Start a second `serve` in a new terminal, with the same `DATABASE_URL` and `SECRET_KEY`, with `$env:ADDR = "127.0.0.1:8096"`, and
   *without* `ALLOW_NETWORKS`. Try to register `http://127.0.0.1:9100/` there, and then `https://127.0.0.1/`. PowerShell shows you the
   body of the error.

<details>
<summary>Solution</summary>

1. The shop knows nothing yet, and `pending` is 1: the delivery is written down, and waits. When `deliver` is back, the news arrives at
   once. I saw `"events": 3` and a balance of 8000 at my next look.
2. `deliver` tried once, found nobody there, and tries again after 5 to 10 seconds. (The next pauses are longer.) The balance is right,
   but `events` is **1**! Our little shop keeps its notes in memory, and forgot everything when it stopped. The balance is still right
   because every call carries `balance_after`. Give `receive` a file name after the secret, `shop.db`, and it remembers.
3. The first one is refused with 422, `bad_url`: "the URL must start with https:// and use port 443 or 8443". The second one has the right
   form, and still isn't allowed: "this address isn't allowed: it must be a public one".

</details>
