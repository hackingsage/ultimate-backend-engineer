# Who Are You? Passwords, Sessions and API Keys

> **Source:** `api/auth.go`, `api/users.go`, `api/apikeys.go`, `api/auth_test.go` · **You'll learn:** how to store a
> password, why login must be boring, tokens, why we don't use JWT here, and checking access on every route.

Two questions hide in the word "auth". **Authentication**: who are you? **Authorization**: are you allowed to do that?
Mixing them up is how people end up reading each other's bank statements.

## Storing a password

You can't store the password itself, because one day somebody will copy your database. So you store a **hash**: a
one-way scramble. When the user logs in, you scramble what they typed and compare.

> [!IMPORTANT]
> **Pause and predict**
>
> SHA-256 is a good, modern hash. Why is it a *terrible* choice for passwords?

It's fast. A graphics card computes billions of them per second, and people choose passwords from a small set. An attacker
with your database simply tries them all.

So for passwords we want a hash that is slow *on purpose*, and hungry for memory too, because a graphics card has thousands
of cores but can't give each of them much memory. That's **Argon2id**:

```go
{{#include ../../../api/auth.go:passwords}}
```

- **The salt** is random and different for each user. Two people with the same password get different hashes, so the attacker
  has to attack each one separately.
- **The settings are stored with the hash.** When computers get faster, we raise them for new passwords, and old ones still
  work.
- **The slots** protect *us*. Each hash takes 19 MiB and a busy core. Without a limit, a thousand simultaneous logins would
  ask for 19 GB. Now they wait in line, and the request's deadline limits how long.

## Login must be boring

```go
{{#include ../../../api/users.go:login}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> If the email doesn't exist, we check the password against `a.passwords.dummy`, a hash that nothing matches. Why waste the
> work?

Because the *time* would talk. A known email costs one slow hash. If an unknown one answered at once, a stranger with a
stopwatch could find out who has an account here. For a dating site or a clinic, that alone is a leak. So both answers say
the same words and cost the same work.

How do you test that? Measuring time in a test gives you a test that fails on busy days. Ours counts hashes instead:

```go
before := a.passwords.runs.Load()
// … one login …
after := a.passwords.runs.Load() // must be exactly one more, whether or not the email exists
```

We aren't perfect. Registration still says "there is already a user with this email". The usual cure is to answer "check your
inbox" in both cases and send an email. We have no email, so I'm telling you instead of hiding it.

## Tokens

After login, the client needs something to show with each request:

```go
{{#include ../../../api/auth.go:tokens}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> I just said SHA-256 is terrible for passwords. Here I use it for tokens. Did I forget?

No. The slow hash makes up for passwords being *guessable*. A token is 32 random bytes, and nobody will guess it in the life
of the universe. All we need is that a stolen database doesn't contain usable tokens. We also check one on every request, so
it had better be fast.

There are two kinds. A **session** comes from a password and lasts 24 hours. An **API key** is for programs, lasts until you
revoke it, and has a **scope**: `read` or `write`. The prefixes `ses_` and `key_` let you see what you're holding, and they
help tools that search for secrets published by accident.

## One gate for every route

```go
{{#include ../../../api/auth.go:auth}}
```

In the [route table](http.md), each route says what it needs: `a.auth(needWrite, a.createTransfer)`. The handler receives a
`principal`, and it can't run without one. You can't forget the check inside a handler, because it isn't inside the handler.

`a.tokens` is empty unless you switch a cache on, and that's a story for Part IV. Until then, every request goes straight to
`lookUp`, and asks Postgres.

An API key can't create more keys, whatever its scope. Otherwise somebody with a leaked key could make themselves a second one,
and keep it after you've revoked the first.

### The check that gets forgotten

The gate knows *who* you are. It doesn't know whose account `/v1/accounts/01a2…` is. Only the query can answer that:

```go
{{#include ../../../api/accounts.go:accounts}}
```

`where id = $1 and user_id = $2`. Leave out the second half and everything still works, all your tests pass, and any user can
read any account by changing the URL. It's called **broken object-level authorization**, and it's number one on OWASP's list of
API security risks.

```go
{{#include ../../../api/accounts.go:path_id}}
```

We answer 404 and not 403, because "you may not see this" admits that it exists.

> [!WARNING]
> **Common mistake: testing only as the owner**
>
> Tests log in as Ada and read Ada's data. Nobody tests as a *stranger*.

Ours has a table with every route and five kinds of caller. A new route without a row fails the test:

```go
{{#include ../../../api/contract_test.go:matrix}}
```

## Why not JWT?

A JWT is a token that carries its own facts ("I'm user 42, until 3 p.m."), signed by the server. Anybody with the right key can
check it *without asking a database*. That's the whole advantage, and it's a real one when many services must check the same
token.

The price is that you can't take it back. Until it expires, a stolen JWT works, even after the user presses "log out". The usual
repair is a list of revoked tokens, which is a lookup on every request again.

We have one database, and we ask it something on every request anyway. So a random token and one lookup is simpler, and logging
out really logs you out.

In Part IV, the ledger may remember the answer for up to 5 seconds. Logging out still has to work at once, and that turns out to
be the hard part. It costs a little, too: if the cache breaks down at the wrong moment, a logged-out token can live for 5 seconds
more.

> [!NOTE]
> **What could be different**
>
> - **Let somebody else do it.** "Log in with Google", or an identity service such as Keycloak. For a real company that's
>   often wise: passwords are a responsibility.
> - **Cookies.** A browser would hold the session in an `HttpOnly` cookie, where scripts on the page can't read it. Then you
>   need protection against other sites sending requests with it.
> - **No limit on login attempts.** Then anybody could guess passwords as fast as the slots allow. The call to `countLogin` above
>   prevents that, together with a second limit in the gateway. Part III explains both, in [Not So Fast](../gateway/limits.md).

> [!TIP]
> **Try it**
>
> Look at what a thief would get:
>
> ```powershell
> & "C:\Program Files\PostgreSQL\18\bin\psql.exe" "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev" -c "select email, password_hash from users limit 2"
> ```

## Exercises

1. Write a benchmark for `passwords.hash`. How many logins per second can your machine check? What happens to that number if you
   double the memory?
2. Add `POST /v1/sessions/revoke-all`, which logs a user out everywhere. Which of the four `need…` values should it ask for?
   Run the tests before you add its row to the access matrix.
3. Logging in again when the settings have been raised is the perfect moment to upgrade an old hash. Why only then? Add it.
4. We compare passwords with `subtle.ConstantTimeCompare`, but look up tokens with a plain `=` in SQL. Is that a hole?

<details>
<summary><b>Solution hints</b></summary>

1. `b.RunParallel` shows the limit of the slots. Twice the memory takes roughly twice the time.
2. `needSession`. Both tests in `contract_test.go` complain: one wants the route in `openapi.yaml`, the other wants a row. Then
   the matrix fails again, with 401s on rows you didn't touch, because your route logs its own callers out. Make `order` put it
   last, like the deletes. With a cache, each session that you delete also needs its marker, as in `logout`: get the hashes with
   `returning token_hash`.
3. It's the only moment when you have the password itself. After a successful check, compare the stored settings with the current
   ones, and hash again if they differ.
4. No. We look up the *hash* of the token. Timing could at most reveal something about the hash, and you can't work backwards from
   that to a token.

</details>
