# Designing an API People Can Live With

> **Source:** `api/entries.go`, `api/openapi.yaml`, `api/contract_test.go` · **You'll learn:** naming, status codes,
> pagination that doesn't skip rows, changing an API without breaking it, and documentation that can't lie.

You can rewrite your code any weekend. You can't rewrite your API, because other people's programs depend on it. So it
deserves more thought than its size suggests.

## Nouns, and a few verbs

URLs name **things**, and the HTTP method says what to do with them:

| | |
|---|---|
| `POST /v1/accounts` | open an account |
| `GET /v1/accounts` | list yours |
| `GET /v1/accounts/{id}` | look at one |
| `GET /v1/accounts/{id}/entries` | its history |

> [!IMPORTANT]
> **Pause and predict**
>
> Moving money is an action. Why isn't it `POST /v1/accounts/{id}/send-money`?

Because a transfer is a *thing* as well: it has an id, a time and a memo, and you want to look at it tomorrow. When an action
feels awkward as a noun, ask what it leaves behind. Logging in leaves a session, so it's `POST /v1/sessions`, and logging out
deletes one.

## Status codes that mean something

| Code | We say it when |
|---|---|
| 400 | we can't understand the request: broken JSON, unknown field |
| 401 | we don't know who you are |
| 403 | we know, and this kind of token may not do that |
| 404 | it doesn't exist, or it isn't yours |
| 409 | it clashes with something that exists: the email is taken |
| 422 | we understood perfectly, and the answer is no: not enough money |
| 503 | not now; try again |

The first digit is the part that programs act on. **4xx**: sending it again won't help, so fix the request. **5xx**: it's our
fault, and trying again might help. Get that wrong, and clients will retry hopeless requests forever, or give up on good ones.

## Turning pages

An account can have a million entries, so we send them in pages. The obvious way is `limit 50 offset 100`: skip 100, give me
50.

> [!IMPORTANT]
> **Pause and predict**
>
> You're looking at page 1, newest first. Three new entries arrive. You ask for page 2, with `offset 50`. What do you see?

The last three entries of page 1 again, because everything moved down by three. If rows could disappear, you'd skip some instead,
and that's worse, because you'd never notice. And `offset 1000000` makes the database walk past a million rows to throw them
away.

A **cursor** says *where you were*, not how far you've counted:

```go
{{#include ../../../api/entries.go:entries}}
```

"Entries of this account with an id below the last one I saw." New arrivals have higher ids, so they can't disturb you. Page
one thousand costs the same as page one, with [the right index](indexes.md).

```go
{{#include ../../../api/entries.go:cursor}}
```

A client could decode the cursor, see a number, and start making its own. Then we could never change how cursors work. Wrapping it
in base64 is a polite sign: *this is ours*.

There's a subtle condition here, and it's easy to miss. "Higher id" must really mean "arrived later". Postgres hands out ids when
a row is *inserted*, but others see the row when its transaction *commits*, so in general a lower id can appear after a higher
one. A reader who has already gone past would miss it.

> [!IMPORTANT]
> **Pause and predict**
>
> Why can't that happen to the entries of *one* account?

`postTransfer` locks the account before it inserts, and holds the lock until the commit. So two transfers on the same account
never overlap. The lock from [Transactions](transactions.md) gives us correct paging as a present. For a feed of *all* entries it
would not hold, and we'll have to face that when the message broker wants one. (We do, in [The Outbox](../broker/outbox.md).)

## Changing without breaking

Adding is safe, if you warn clients to expect it: a new route, a new optional field, a new field in an answer. These are **not**
safe:

- removing or renaming a field, or changing its type;
- making an optional field required, or a rule stricter;
- a new *meaning* for the same thing, which is the worst one, because nothing fails.

For those there is the `/v1` in every path. A `/v2` can live next to it while clients move over. Most good APIs never need one,
because they grow by adding.

## Documentation that can't lie

`openapi.yaml` describes every route in OpenAPI, a standard format. Tools can turn it into web pages, client libraries or test
requests.

> [!WARNING]
> **Common mistake: documentation next to the code, with nothing in between**
>
> On the day it's written, it's correct. Six months later it's a trap. Unless something *fails* when they drift apart, they will.

Ours has a test. `TestOpenAPIMatchesRoutes` reads the routes from the file and from the server, and the two lists must be equal. It's
the reason the routes are a table. It doesn't compare the fields, so part of the promise still rests on us.

> [!NOTE]
> **What could be different**
>
> - **Generate the code from the description**, or the description from the code. They can't drift apart at all then. You pay
>   with a build step and generated code that you have to live with.
> - **GraphQL**: one route, and clients ask for exactly the fields they want. Lovely for complicated screens. Limiting what one
>   query may cost becomes your problem.
> - **Numbers as text.** JavaScript loses precision above 2⁵³, about nine quadrillion. Our amounts stop at a trillion, so plain
>   numbers are safe. A *balance* could in theory pass that limit, and many money APIs send strings for that reason.

> [!TIP]
> **Try it**
>
> With `$api`, `$token` and `$main` from the [first request](first-request.md), read the history one entry at a time:
>
> ```powershell
> $h = @{ Authorization = "Bearer $token" }
> $page = Invoke-RestMethod "$api/accounts/$main/entries?limit=1" -Headers $h
> $page.entries
> Invoke-RestMethod "$api/accounts/$main/entries?limit=1&cursor=$($page.next_cursor)" -Headers $h
> ```
>
> The second answer has no `next_cursor`. Ada's main account has two entries, so that was the last page.

## Exercises

1. Give `GET /v1/accounts` the same paging. Its ids are UUIDs. Why can you still say "below the last one I saw"?
2. We ask the database for `limit + 1` rows. What else could we do to learn whether there's another page? What does each cost?
3. Someone wants entries between two dates. Design the parameters. What happens to a cursor if the dates change between pages?
4. Is adding a new `kind` of transfer, say `refund`, a breaking change?

<details>
<summary><b>Solution hints</b></summary>

1. Version 7 UUIDs start with the time, so they sort by when they were made. Listing your own accounts by id is listing them by
   age.
2. A `count(*)` reads everything. Always sending a cursor costs the client one extra, empty page at the end. One extra row is
   the cheapest.
3. The cursor only says where to continue, so changed filters would mix two lists. Put the filters into the cursor, or refuse a
   cursor that was made with others.
4. For a client whose code says "if it isn't a transfer, it's a deposit", yes. That's why documentation should say from the first
   day that more kinds may come.

</details>
