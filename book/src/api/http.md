# HTTP Done Carefully

> **Source:** `api/server.go`, `api/problem.go`, `api/main.go` · **You'll learn:** routing with the standard library,
> one place for errors, how to read untrusted JSON, middleware, and the timeouts every server needs.

Go's standard library can serve HTTP in three lines. Everything in this chapter is about what those three lines leave
out.

## One table of routes

```go
{{#include ../../../api/server.go:routes}}
```

The patterns come from Go's own `http.ServeMux`. `{id}` matches one piece of the path, and the handler gets it with
`r.PathValue("id")`. No framework is needed for that any more.

I keep the routes in a table, as data, because two other things want to read it: a test that compares it with the
API's documentation, and another that tries every route as every kind of user. You'll meet both in later chapters.

> [!IMPORTANT]
> **Pause and predict**
>
> Every path is registered twice: once as `GET /healthz`, and once as plain `/healthz`. What does the second one do?

It catches the *wrong* methods. The mux prefers the more specific pattern, so `GET /healthz` wins for a GET, and
`DELETE /healthz` falls through to the plain one. That one answers **405 Method Not Allowed** and lists what is
allowed. Without it, our catch-all `/` would claim the path doesn't exist, and somebody would spend an hour looking
for a typo.

## Handlers that return errors

An ordinary Go handler returns nothing, so each one has to write its own error response and then remember to
`return`. Forget that `return` once, and the handler reports an error and then carries on.

Ours return an `error`, and one function deals with all of them:

```go
{{#include ../../../api/server.go:handle}}
```

Errors meant for the client have a type of their own:

```go
{{#include ../../../api/problem.go:problem}}
```

The format is an internet standard, RFC 9457, "Problem Details". Notice the two audiences. `code` is for programs, so
it never changes. `detail` is for people, so we can improve the wording whenever we like. If you only offer a
sentence, clients will search for words inside it, and then you can never fix a spelling mistake again.

What about every *other* error, such as a failed query?

```go
{{#include ../../../api/problem.go:to_problem}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> The last case says "something went wrong on our side" and nothing else. Wouldn't the real message help the client?

It would help the wrong client. A database error can contain table names, values from other people's rows, or the
address of a server. So the details go to our log, next to a **request id**, and the client gets the same id. When
they write to us, we search for it and find the whole story.

Look at `databaseDown` too. "Postgres said no" and "Postgres isn't there" are different failures. The first is usually
our bug: 500. The second is temporary: 503, which tells a well-behaved client to try again.

## Reading JSON from strangers

```go
{{#include ../../../api/problem.go:decode}}
```

Four decisions are hiding in there:

- **A size limit.** Without it, somebody sends ten gigabytes and we try to hold them in memory.
- **No unknown fields.** If a client sends `"ammount": 500`, ignoring it would be a silent bug. An error is a kindness.
- **Nothing after the object.** `{"a":1}{"a":2}` is two requests pretending to be one.
- **Only text we can keep.** JSON may contain the character `\u0000`, which Postgres can't store, so one odd character would
  become a 500. Worse is text that isn't valid UTF-8. Go's decoder doesn't complain. It quietly replaces each broken piece with
  the character U+FFFD, `�`.

That last one was a real bug in this project, found in review. A client that sent its text in an old encoding could register with
the password `pésswérd` and then log in with `püsswürd`: after the replacement, both were `p�ssw�rd`. Silent repairs are dangerous.
If you can't read something, say so.

> [!WARNING]
> **Common mistake: trusting the type to do the validation**
>
> Decoding into `Amount int64` guarantees a whole number. It doesn't guarantee a *positive* one. `-500` decodes
> perfectly, and a transfer of minus five rupees would pull money out of someone else's account. Types check the
> shape. You still have to check the meaning.

## Middleware: what every request gets

```go
{{#include ../../../api/server.go:middleware}}
```

Middleware is a function that wraps a handler in another handler. Ours gives each request an id, a deadline of ten
seconds, protection from panics, one line in the log, and a place in the statistics.

The deadline travels inside the `context`, and every database call receives that context. When the time is up, or the
client hangs up, the query is cancelled too. Nobody keeps working for a client who left.

> [!IMPORTANT]
> **Pause and predict**
>
> A client may send its own `X-Request-ID`, and we keep it if it looks harmless. What could go wrong if we kept *any*
> value?

It ends up in the log. Somebody could fill the disk with enormous ids, or, in a log format less careful than our JSON,
use a line break to forge an entry. Anything from outside is untrusted, including the parts that feel like plumbing.

## The server's own timeouts

```go
{{#include ../../../api/main.go:serve}}
```

By default, Go's server waits **forever** for a slow client. Open a few thousand connections, send one byte a minute on
each, and the server runs out of room while doing no work at all. That attack is old enough to have a name, Slowloris,
and `ReadHeaderTimeout` is the cure.

The second half is about stopping politely. We'll come back to it in [Running It](operations.md).

> [!NOTE]
> **What could be different**
>
> - **A framework** such as Gin, Echo or Chi. They offer shorter handlers, and middleware written by others. Since Go's
>   mux learned about methods and path values in version 1.22, they save less than they used to, and here the plumbing
>   *is* the lesson.
> - **gRPC** instead of JSON over HTTP: faster, with a strict contract, and a good choice between your own services.
>   It's harder to use from a browser or with `curl`.

> [!TIP]
> **Try it**
>
> With the server running:
>
> ```powershell
> curl.exe -i -X DELETE http://127.0.0.1:8081/healthz
> curl.exe -i http://127.0.0.1:8081/nope
> ```
>
> Find the `Allow` header in the first answer, and match the `request_id` in the second with a line in the server's log.

## Exercises

1. Remove `DisallowUnknownFields` and run the tests. Which case fails? Now think of an API where ignoring unknown
   fields is the *better* choice.
2. `requestTimeout` is 10 seconds and the server's `WriteTimeout` is 15. What would a client see if the two were
   swapped?
3. Add a middleware that refuses a `POST` whose `Content-Type` isn't `application/json`, with status 415. Write the
   test first.
4. `recorder` has a method called `Unwrap` that nothing in this repository calls. Find out who would.

<details>
<summary><b>Solution hints</b></summary>

1. `unknown field`, and `TestDeposit`, which checks that a deposit can't name a `from_account`. Ignoring them helps when the *server* may be older than the client, for example during a gradual
   rollout. Many public APIs do it for that reason, and pay with silent typos.
2. After 15 seconds, a broken connection instead of an explanation. `WriteTimeout` doesn't stop the handler. It only makes writes fail once
   the time has passed, so our handler works on until its own deadline, and then its 503 can't be sent.
3. `mime.ParseMediaType` handles `application/json; charset=utf-8`. A test that only tries the short form would miss it.
   (Note that `curl -d` sends a different type by default.)
4. `http.ResponseController`, in the standard library. It looks for `Unwrap` to reach the real writer underneath a
   wrapper.

</details>
