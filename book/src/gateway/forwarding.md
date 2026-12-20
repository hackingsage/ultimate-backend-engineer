# Forwarding a Request

> **Source:** `gateway/try.go`, `gateway/try_test.go`, `gateway/second_opinion_test.go` · **You'll learn:** which headers must not travel
> on, why a broken answer must look broken, and how to test against somebody else's work.

Read a request, send it on, read the answer, send it back. It sounds like copying. The details are where real proxies have had their security holes.

## Two kinds of headers

Most headers are about the **request**: the token, the type of the body. Some are about the **connection** that it happens to travel on: keep it open, close it, the body comes in chunks. A proxy has *two* connections, one to the
client and one to the copy, and they have nothing to do with each other.

```go
{{#include ../../../gateway/try.go:clean_headers}}
```

The loop at the top is the surprising part. A client may declare *any* header to be about the connection only, by naming it in `Connection`. The standard says that a proxy must then remove it.

> [!IMPORTANT]
> **Pause and predict**
>
> A client sends a payment with `Idempotency-Key: abc`, and also with `Connection: Idempotency-Key`. What does the ledger receive? And what does the gateway think about sending it twice?

The ledger gets the payment *without* a key, and refuses it, or worse, some other service accepts it. But if the gateway looked for the key in the *original* request, it would believe that repeating is safe. Two parts of our own program would hold different ideas about the same request. We had exactly this bug. Now the headers are cleaned
once, at the very beginning, and everything after that decides on what the copy will really see.

Remember the general rule, because it's behind a surprising number of security holes: **check the thing that you use, and not an earlier version of it.**

## Building the request

```go
{{#include ../../../gateway/try.go:outgoing}}
```

Look at what it *throws away*. Whatever the client wrote in `X-Forwarded-For` is gone, because anybody can write anything there. Then we put in what we know ourselves. And that happens *after* the cleaning. The other way round, a client could name our own headers in `Connection` and make us remove them.

`RawPath` is another trap. In a URL, `a%2Fb` is one name that contains a slash, and `a/b` is two names. Go decodes the path for you, and then they look the same. If you build the new URL from the decoded path, you've changed the request.

## Passing the answer back

We hold back the first 64 KiB of every answer. Until the client has received something, we're free to change our mind: if the copy breaks off in there, we simply ask another one. After that, the rest is passed on as it comes. A huge answer never has to fit into our memory.

> [!IMPORTANT]
> **Pause and predict**
>
> We've already sent "200 OK" and half of a large answer. Then the copy dies. What should we do?

We can't take back the 200. If we just stopped, Go would finish the answer properly, and the client would see a complete, successful answer that happens to be half as long. Half a list of transactions, looking exactly like a whole one! The only honest way is to **break the connection**, so that the client gets an error:

```go
{{#include ../../../gateway/try.go:send}}
```

The caller panics with `http.ErrAbortHandler`, which is Go's official way to say "cut this connection". An ugly error beats a beautiful lie.

## A second opinion

How do you know that you've thought of every odd case? You don't. But other people have been thinking about it for years. Go's standard library has a finished proxy, `httputil.ReverseProxy`. We didn't use it, since we wanted to learn. We can still *ask* it.

A test makes up hundreds of strange requests and sends each through both proxies, to a server that writes down exactly what arrives. Both must agree, about the request and about the answer. Where we differ on purpose, the test says why.

It found no mistakes in ours. But it has a blind spot that's worth knowing: where *both* are wrong, they agree. Both proxies use the same Go library to read a URL, so if that library changes a strange path, then it changes it twice in the same way, and the test is happy. That really happened: `/a%2Fb|` arrived as `/a/b%7C`, through either proxy.
We found it by reading, and refuse such paths now. A second opinion from somebody who learned from the same teacher isn't fully independent.

> [!WARNING]
> **Common mistake: one error for two meanings**
>
> To read "up to 64 KiB", `io.ReadFull` looks perfect. If the answer is shorter, it returns `io.ErrUnexpectedEOF`, and you ignore that, because short answers are normal. But when the copy *dies* in the middle, the body returns the very same error. Ignore one, and you've ignored both. That's why `roundTrip` uses `io.LimitReader`, with a
> comment.

> [!NOTE]
> **What could be different**
>
> - **`ReverseProxy`** with a few lines of configuration. For work, that's what I'd use. It handles upgrades to WebSockets, trailers, and things that ours politely refuses.
> - **Not holding back anything.** The first byte reaches the client sooner. We chose the chance to switch to another copy instead.

> [!TIP]
> **Try it**
>
> Ask the gateway for something with a forged address and a connection header, and then look at the test that checks what arrives:
>
> ```powershell
> curl.exe -i http://127.0.0.1:8000/v1/accounts -H "X-Forwarded-For: 1.2.3.4" -H "Connection: X-Request-ID" -H "X-Request-ID: my-id"
> go test -run "TrySendsTheRequest|SecondOpinion" -v .
> ```
>
> Why doesn't the answer carry `my-id`?

## Exercises

1. In `newForwarder`, remove the line `Proxy: sendOnce`, and run `go test -run SendsOnlyOnce .` Which requests does Go send twice by itself?
2. In `try`, use `context.WithTimeout(ctx, limit)` and no timer. Which test fails, and what would a customer notice?
3. The gateway keeps request bodies of up to 64 KiB in memory. What would you have to change to allow uploads of 1 GB? What would you lose?

<details>
<summary><b>Solution hints</b></summary>

1. `GET`, `HEAD`, and an empty `POST` with an `Idempotency-Key`, if they went over a connection that had been used before and then broke. A `POST` with a key *and a body* isn't among them, but only because we don't give Go a way to read our body a second time. An ordinary Go program that uses `http.NewRequest` does, and there it's sent
twice as well.
2. A streaming test. The limit would go on running while the answer is being passed on, so every download that takes longer than 4 seconds would be cut off.
3. Pass the body on as a stream. But a stream can be read only once, so there's nothing left to send to a second copy, and such requests can't be retried.

</details>
