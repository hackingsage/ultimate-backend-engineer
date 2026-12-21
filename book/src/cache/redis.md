# Speaking Redis

> **Source:** `cache/resp.go`, `cache/node.go`, `cache/node_test.go` · **You'll learn:** a real protocol, byte by byte, why lengths beat quotes,
> pipelining, and reading from people who lie about how much they'll send.

Until now, everybody spoke HTTP and JSON. It's friendly and it's wordy. For a question like "GET x", the packaging is ten times as large as the content.

We could invent something. But somebody already has: **RESP**, the language of Redis. If we speak it, then thousands of finished tools and libraries can talk to us from the first day. That's worth more than any clever idea of our own.

## The whole language

The client wants to say `SET name Ada`. This goes over the wire:

```text
*3\r\n         an array of 3 things follows
$3\r\n         the first has 3 bytes
SET\r\n
$4\r\n
name\r\n
$3\r\n
Ada\r\n
```

And the answer is `+OK\r\n`. The first character says what follows: `+` a short text, `-` an error, `:` a number, `$` some bytes with their length, and `*` an array. That's all.

> [!IMPORTANT]
> **Pause and predict**
>
> Why say "3 bytes follow", instead of putting quotes around the value, as JSON does?

With quotes, you have to look at every byte to find the end. And what if the value contains a quote itself? Then you need rules for escaping, and both sides have to follow them exactly. With a length, you know at once how much to read, and the value may contain anything: quotes, line breaks, a photo.

```go
{{#include ../../../cache/resp.go:write_reply}}
```

## Somebody claims to send a gigabyte

Lengths have a dark side. A client writes `$1000000000`, and then nothing. A simple server says "I'll make room for a gigabyte, then", and waits.

> [!IMPORTANT]
> **Pause and predict**
>
> The attacker sent 13 bytes. What did it cost us? What happens with a hundred such clients?

A gigabyte of memory for 13 bytes. A hundred of them, and the machine is dead. The number is only a *claim*. Memory should be given for bytes that have **arrived**:

```go
{{#include ../../../cache/resp.go:bulk}}
```

We start with 4 KiB and double each time it's full. To make us hold a megabyte, you have to send at least half of one.

There are limits on everything else too: the number of arguments, the size of a command, how deep arrays may be nested. And whoever hasn't given the password yet gets 4 KiB in all, and 5 seconds. That's enough to log in, and too little to do harm. A test throws random junk at the reader for as long as you let it. It found a real mistake: a lonely `\r` in the middle of a line was accepted.

## A hundred questions in one go

A trip through the network takes time, even to the next machine. A thousand questions, one after the other, are a thousand trips.

But nothing forces the client to wait. It can send all thousand commands at once, and then read a thousand answers. The order tells it which is which. It's called **pipelining**, and it needs almost nothing from the server:

```go
type flushFirst struct {
	from io.Reader
	w    *bufio.Writer
}

func (f flushFirst) Read(b []byte) (int, error) {
	if err := f.w.Flush(); err != nil {
		return 0, err
	}
	return f.from.Read(b)
}
```

We collect answers in a buffer, and send them right before we have to *wait* for more input. With a thousand commands in the buffer, that's once or twice, instead of a thousand times.

My first version was "send when no more commands are waiting". It's nearly the same, and wrong in one case: the client has sent one whole command, *and the first half of the next*. Something is waiting, so we don't send. The client waits for our answer, and we wait for its second half.

## An attack from your own browser

Our reader has another mode. If a line doesn't begin with `*`, it takes it as a typed command, so that you can try things out by hand. Redis does it too.

> [!IMPORTANT]
> **Pause and predict**
>
> A cache runs on your computer, without a password, reachable only from your computer. You visit a web page. How could that page delete everything in your cache?

The page can tell *your browser* to send a request to `http://127.0.0.1:7001`. The browser runs on your computer, so it gets through. HTTP is just lines of text, and the page chooses what's in the body. A line there that says `DEL everything` would be a perfectly good typed command.

It has happened, with real Redis servers. So as soon as we see a line that begins with `POST` or `Host:`, we hang up, just as Redis does. Browsers send those before the body:

```go
{{#include ../../../cache/resp.go:inline}}
```

"Only reachable from this machine" is a weaker protection than it sounds, because a lot of strangers' code runs on this machine.

> [!WARNING]
> **Common mistake: going on after an error**
>
> The reader finds something that makes no sense. It's tempting to skip it and look for the next command. But where does that begin? Perhaps in the middle of a value that the client is storing, and that value contains text which looks like a command. After an error in the framing, there's only one safe thing to do: close the connection.

> [!NOTE]
> **What could be different**
>
> **Numbered questions.** Here, answers must come in the order of the questions, so one slow answer holds up all behind it. If each question has a number, answers can come in any order. HTTP/2 works like that, and pays with a more complicated protocol.

> [!TIP]
> **Try it**
>
> A well-known Redis library for Go gets along with our node. This test uses nothing of ours:
>
> ```powershell
> go test -run RealRedisClient -v .
> ```

## Exercises

1. Write down the bytes for `INCR visits`, and for the answer 42.
2. In `serveClient`, use the plain `conn` instead of `flushFirst`, and send the answers only when `r.Buffered() == 0`. Run `go test -run HalfACommand .`
3. `TAKE` answers with an array of two numbers. What could we have done if Redis's language had no arrays?

<details>
<summary><b>Solution hints</b></summary>

1. `*2\r\n$4\r\nINCR\r\n$6\r\nvisits\r\n`, and `:42\r\n`.
2. It fails with a timeout. The answer to `PING` lies in our buffer while we wait for the rest of `GET`.
3. One text such as `1 250`, that each client has to take apart by itself, each with its own mistakes.

</details>
