# No Doors Into Our Network

> **Source:** `webhooks/webhooks/address.py`, `webhooks/webhooks/call.py`, `webhooks/tests/test_address.py`, `webhooks/tests/test_call.py` ·
> **You'll learn:** what SSRF is, why looking at the URL isn't enough, how to connect to exactly the address that you checked, and why an
> error message can be a leak.

Your broker listens on a private address. No firewall lets strangers in, so they can't reach it. But there's one program inside your network
that calls any address a stranger types in. You've just built it.

## What could go wrong

A customer registers `https://10.0.0.5/admin` as their "server". Then they make a transfer, and `deliver` calls it. Our program stands
*inside* the network, where the door is open. That's called **server-side request forgery**, SSRF: somebody makes our server send a request
that they couldn't send themselves.

What would they aim at? Databases and admin pages that ask for no password, "because only we can reach them". And in many clouds, there's a
special address, `169.254.169.254`, where a machine can ask for its own keys. Of all programs, one that sends webhooks is the most obvious
target: calling strangers' addresses is its whole job.

> [!IMPORTANT]
> **Pause and predict**
>
> We check each URL when it's registered: no `localhost`, no `127.0.0.1`, nothing that starts with `10.` or `192.168.`. Find three ways
> around that.

Here are four, and we need an answer to each:

1. **A name.** Anybody who owns a domain decides which address it leads to. `hook.example.com` looks harmless, and can lead to `10.0.0.5`.
2. **A name that changes its mind.** It leads to a public address when we check, and to an internal one a second later, when we call.
3. **A redirect.** The server is really public, and answers "please go to `http://127.0.0.1/`". Many HTTP clients do that by themselves.
4. **A strange spelling.** `2130706433`, `0x7f.1`, `127.1` and `0177.0.0.1` all mean `127.0.0.1` to many programs. And IPv6 has ways to wrap
   an IPv4 address: `::ffff:127.0.0.1` is the same machine again.

Look at what the list has in common. The first two can't be seen in the URL at all. So the check that counts isn't the one at registration.
It's the one right before the call, on the *address*.

## Which addresses are public?

There's an official list of address ranges with a special purpose. This is ours:

```python
{{#include ../../../webhooks/webhooks/address.py:networks}}
```

Something like `10.0.0.0/8` means: all addresses whose first 8 bits are the same as in `10.0.0.0`, so everything that starts with `10.`.

For IPv4, we list what's *not* public. For IPv6, it's the other way round: only `2000::/3` is allowed, because all public servers are in
there, and a few exceptions are taken out. The second way is the safer one. A range that we've never heard of is refused, and so are nearly
all the wrapped IPv4 addresses.

> [!WARNING]
> **Common mistake: trusting a function because of its name**
>
> Python has `ipaddress.ip_address(x).is_global`. It sounds perfect. I asked it about our test's list of addresses that must be refused,
> with Python 3.13.1, and it says yes to 17 of them. Among them are `224.0.0.1`, which speaks to a whole group of machines, and
> `64:ff9b::7f00:1`, which is `127.0.0.1` in an IPv6 wrapping. It isn't broken. It answers another question than ours: how a range is
> *registered*, not whether it's wise to call it.

## Strange spellings

We could try to understand all of them. We do the opposite, and allow so little that nothing strange fits through:

```python
{{#include ../../../webhooks/webhooks/address.py:target}}
```

Why so strict? Because a URL is read twice: once by our check, and once by the HTTP client. If the two disagree about which part is the
host, we check one server and call another. `https://example.com\@127.0.0.1/` is a famous one: some programs see `example.com` in it, others
`127.0.0.1`. So a URL that isn't plain is refused. No real customer needs a backslash there.

## Look up, check, and connect to that

Now the call itself. First the name is looked up, by us:

```python
{{#include ../../../webhooks/webhooks/address.py:lookup}}
```

A name can lead to several addresses, and **every** one must be allowed. If one in four is internal, a client that picks at random gets in
after a few tries. (The class has threads of its own because looking up a name can be [slow on purpose](strangers.md) as well.)

> [!IMPORTANT]
> **Pause and predict**
>
> The addresses are fine. Now we give the URL to the HTTP client, and it calls. What's still wrong?

The client looks the name up *again*. The attacker runs the name server for their own domain, so they decide what it says each time. The
first answer is a public address, for our check. The second one is `127.0.0.1`, for the call. This is called **DNS rebinding**, and it's the
same mistake as in [Transactions](../api/transactions.md): between the check and the action, the world has changed.

TLS helps a bit: an internal server has no certificate for the attacker's name, so the call would end there. But that's luck and not a plan,
and by then the connection is already open.

So there must be no second lookup. We hand the client the addresses that we've checked:

```python
{{#include ../../../webhooks/webhooks/call.py:checked}}
```

`resolve` is what aiohttp asks instead of a name server, and it always says the same. `open` is a second lock on the same door. Every
connection needs a socket, and it refuses to make one for an address that isn't on the list.

Is `open` needed at all? I took it out, and only `test_the_last_door`, which was written for it, noticed. But then I also let aiohttp follow
redirects. *Without* `open`, the internal server got the call. *With* it, the answer was "address not allowed". That's what a second lock is
for: the day when somebody breaks the first one, without knowing it.

Here's the whole call:

```python
{{#include ../../../webhooks/webhooks/call.py:call}}
```

Three lines in it close three more doors:

- **`allow_redirects=False`**: a redirect is a failure, and the customer reads *"answered 301, and we don't follow redirects"*. A webhook
  address that has moved should be registered again.
- **`trust_env=False`**: many HTTP libraries take a proxy from environment variables. Then the *proxy* would look the name up, and all of
  our checks would have been about something else.
- **`ssl=tls or True`**: we choose the address, but the certificate is still checked against the *name* in the URL. If we had put the
  address into the URL instead, which is a common shortcut, the certificate wouldn't fit, and the next shortcut would be to switch that
  check off.

And there's no port of your choice: only 443 and 8443. Databases and admin pages usually listen elsewhere.

## What we say, and to whom

The attacker can't reach anything now. But they can still *ask*.

> [!IMPORTANT]
> **Pause and predict**
>
> An earlier version had different words for a name that doesn't exist and for one that leads inside. That was helpful for honest customers.
> What could somebody else do with it?

They try names: `db.internal`, `jenkins.internal`, `payroll.internal`. For each, our own API tells them whether it exists. After an
afternoon they have a map of our network, without a single connection. So both cases now have the same words, *"no public address found for
this name"*.

Then nobody could ever find out what's going on? *We* can. The log has the truth:

```text
refused to call hook.test: it leads to 127.0.0.2, 127.0.0.1
```

One message for the customer, another for us. The same rule goes for errors:

```python
{{#include ../../../webhooks/webhooks/call.py:words}}
```

An exception's own text may contain addresses, so it's never shown. And we never store what the server *answered*, only its status. If we
showed the answer to help with debugging, our API would be a window: even if one call got inside one day, nobody could look through it.

## The setting that opens a door

In development, your customer *is* `127.0.0.1`. That's what `ALLOW_NETWORKS` is for:

```python
{{#include ../../../webhooks/webhooks/address.py:allowed}}
```

It names exact ranges, and only for those are plain `http` and other ports allowed. An "allow everything" switch would have been simpler.
But settings like that get copied to places where they don't belong. This one is empty by default, and `serve` and `deliver` print a warning
at every start when it isn't.

## What remains

- **An operator's own wrapping.** Some networks translate IPv6 addresses to IPv4 with a prefix of their own (**NAT64**). From outside it
  looks like any public address, so our list can't know it. If your network has one, add it to `NOT_PUBLIC_6`. The comment in the code says
  so.
- **Your own public addresses.** A server of yours with a public address counts as public, also if it trusts calls from inside. Don't let a
  server trust somebody only because of where they come from.
- **Strangers.** A customer can register the address of somebody else's public server, and we'd call it. We can't tell, and don't pretend
  to. What limits the harm: we call when the customer's money moves, and after five failures in a row, [the endpoint is paused](three-days.md) and
  only gets a ping now and then. Our first version stopped there, and forgot the buttons that we gave the customer. With `replay` they could
  have every event sent again and again, and with `enable` a ping at any moment: the reviewer got 39 in ten seconds. Now a replay is
  possible every ten minutes, for each event as well, and there's at most one ping a minute.

> [!NOTE]
> **What could be different**
>
> - **Make them prove it.** Before the first call, send a random word to the address and ask for it back. Then nobody can register a
>   stranger's server. Several services do that. It costs every customer a bit of extra work.
> - **A network without anything in it.** Run `deliver` on a machine that can reach the internet and its database, and nothing else. Then a
>   mistake in our code hits a wall. In a real company I'd do that *as well*. A check in the code and a wall around it fail for different
>   reasons.

> [!TIP]
> **Try it**
>
> The tests play the whole story on your machine: `127.0.0.2` is the public server, and `127.0.0.1` the internal one that may never see a
> connection. In the `webhooks` folder (it needs no database):
>
> ```powershell
> .venv\Scripts\python -m unittest tests.test_address tests.test_call.InsideTest
> ```
>
> The lines that start with "refused to call" are our log. Then ask the check yourself:
>
> ```powershell
> $code = @'
> from webhooks.address import Allowed, BadAddress
> for url in ('https://example.com/', 'https://127.1/', 'https://[::ffff:127.0.0.1]/', 'http://example.com/'):
>     try:
>         Allowed().check_url(url)
>         print('fine   ', url)
>     except BadAddress as e:
>         print('refused', url, '-', e)
> '@
> $code | .venv\Scripts\python -
> ```

## Exercises

Work in a copy of the `webhooks` folder, and only against the tests, which stay on your machine.

1. In `_post`, take `resolver=checked, ` out, and run `tests.test_call`. What does `test_a_name_that_changes_its_mind` say? Did the internal
   server get a connection? Why not?
2. In `Lookup.addresses`, write `any` instead of `all`. Which test counts the connections of the internal server, and what does it count?
3. A colleague suggests: "Let's look the name up when the endpoint is registered, store the address, and always call that. Then nothing can
   change." What's good about it, and what goes wrong?

<details>
<summary>Solution</summary>

1. It fails with `(False, None, 2) != (True, 200, 1)`: the name was looked up twice, and the call failed. The second lookup gave aiohttp the
   internal address, but `open` made no socket for it. That's why there are two protections. Take `socket_factory=checked.open, ` out as
   well, and the message changes to `(True, 200, 2) != (True, 200, 1)`: "success", because the call really reached the *internal* server.
2. `test_one_internal_address_among_others`, with `(2, 1) != (0, 0)`. The public server was called twice, and the internal one once. (Take
   the change out again.)
3. It's safe against names that change their mind. But honest servers move, too: a new provider, a new address, and all their news go to
   whoever has the old address now. TLS would notice, since the certificate wouldn't fit, but the customer would hear nothing until they
   register again. Looking up each time and checking each time costs one lookup per call, and has neither problem.

</details>
