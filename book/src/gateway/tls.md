# TLS: Who Am I Talking To?

> **Source:** `gateway/devcert.go`, `gateway/main.go`, `gateway/server_test.go` · **You'll learn:** what a certificate proves, what encryption is
> worth without one, and how to run the gateway over HTTPS.

Until now, everything went over plain HTTP. On your own machine that's fine. On a real network, everybody along the way can read along: the café's Wi-Fi, the hotel, every router. Ada's token travels in a header. Whoever sees it *is* Ada.

## Two promises

TLS makes two promises, and people usually think only of the first:

1. **Nobody can read or change what we say.** That's encryption.
2. **You're talking to whom you think you are.** That's the certificate.

> [!IMPORTANT]
> **Pause and predict**
>
> Suppose we had only the first. You have a perfectly encrypted connection. What can still go wrong?

You may have a perfectly encrypted connection *to the attacker*. They sit in the middle, talk to you in secret, and pass everything on to the real server in secret. Nobody else can listen in. Encryption without knowing who's at the other end is a sealed envelope handed to a stranger.

## What a certificate says

A certificate is a short signed statement: "this public key belongs to `bank.example`." Only the owner of the matching **private key** can use it. So when a server shows the certificate and proves that it has the key, you know whom you're talking to, *if you trust whoever signed the statement*.

Your computer comes with a list of about a hundred organisations that it trusts to sign. They check that you control the name before they do. Let's Encrypt is one, and it does it for free.

For trying things out, we sign our own:

```go
{{#include ../../../gateway/devcert.go:dev_cert}}
```

Anybody can write such a certificate, for any name. So nobody trusts it, and that's right. You have to tell your client to trust exactly this one.

## Switching it on

```go
{{#include ../../../gateway/main.go:serve}}
```

`newFollower` belongs to [Part IX](../registry/nobody.md), where the addresses of the copies come from a registry. With a certificate in the configuration, the public server speaks HTTPS, and clients that can do it get HTTP/2 without any extra work from us. The connections to the copies stay plain HTTP. That's only acceptable because they never leave this machine. It's called **TLS termination**: the encryption ends at the gateway, and everything behind it is trusted.

> [!WARNING]
> **Common mistake: switching the check off**
>
> Sooner or later, you'll meet the error "certificate signed by unknown authority", and the internet will offer you `curl -k` or `InsecureSkipVerify: true`. They make the error go away by giving up the second promise. In a quick experiment on your own machine, fine. In code that gets shipped, it's a hole that looks like a lock. Tell the client which
> certificate to trust instead.

> [!NOTE]
> **What could be different**
>
> - **TLS to the copies too**, with certificates on *both* sides, so that the copies can check that they're really talking to the gateway. It's called mutual TLS, and big systems do it everywhere, because "inside" isn't as safe as it used to be.
> - **Certificates that renew themselves.** Real ones last weeks or months, and one day somebody forgets. Programs such as Caddy fetch and renew them without being asked.

> [!TIP]
> **Try it**
>
> In the `gateway` folder, make a certificate and a second configuration that uses it:
>
> ```powershell
> go run . dev-cert
> (Get-Content dev.json -Raw).Replace('"listen": "127.0.0.1:8000"', '"cert": "cert.pem", "key": "key.pem", "listen": "127.0.0.1:8443"').Replace('8001', '8444') | Set-Content tls.json
> go run . serve tls.json
> ```
>
> From another terminal in the same folder, once without trust and once with it:
>
> ```powershell
> curl.exe https://localhost:8443/v1/accounts
> curl.exe --cacert cert.pem --ssl-no-revoke https://localhost:8443/v1/accounts
> ```
>
> The first one refuses to talk. The second gets an honest 401 from the ledger. (Windows would also ask whether the certificate has been revoked. Nobody can answer that for a homemade one, hence the last option.)

## Exercises

1. `key.pem` is in `.gitignore`. What could somebody do who has it, and what could they do with only `cert.pem`?
2. Change `"listen"` in `dev.json` to `"0.0.0.0:8000"` and start the gateway. What does it say? Is that a good reason to refuse to start?
3. The gateway sends `X-Forwarded-Proto: https` to the ledger. What might a service do with it?

<details>
<summary><b>Solution hints</b></summary>

1. With the key they can pretend to be our gateway, to everybody who trusts the certificate. `cert.pem` alone is harmless. We show it to every visitor anyway.
2. "without a certificate, listen must be an address of this machine only". A warning in the log would be read by nobody. Refusing makes sure that somebody decides.
3. Build correct links, or refuse plain HTTP. But it can believe the header only if nobody can reach it without going through the gateway.

</details>
