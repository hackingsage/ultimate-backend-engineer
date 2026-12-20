# What We're Building, and a First Request

> **Source:** `api/main.go`, `api/server.go` · **You'll learn:** what the ledger API does, how one request travels
> through it, and how to move your first rupee.

Let's use the thing before we take it apart. Start the server as in [Setting Up](../start/setup.md) and keep it running.
You need a second terminal, in the same `api` folder.

## Five minutes as a customer

PowerShell can speak HTTP and JSON by itself, so we'll use that. First, a small helper that sends JSON:

```powershell
$api = "http://127.0.0.1:8081/v1"
function Send($path, $body, $token, $key) {
    $headers = @{}
    if ($token) { $headers["Authorization"] = "Bearer $token" }
    if ($key) { $headers["Idempotency-Key"] = $key }
    Invoke-RestMethod "$api$path" -Method Post -Headers $headers -ContentType "application/json" `
        -Body ([Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json)))
}
```

(`GetBytes` is there for names like `café`. JSON must travel as UTF-8, and Windows PowerShell would use an older encoding.)

Register, log in, and open two accounts:

```powershell
$ada = @{ email = "ada@example.com"; password = "correct horse" }
Send "/users" $ada
$token = (Send "/sessions" $ada).token
$main = (Send "/accounts" @{ name = "main"; currency = "INR" } $token).id
$savings = (Send "/accounts" @{ name = "savings"; currency = "INR" } $token).id
```

Both accounts are empty, and Ada can't change that. Only an **admin** can bring money in, and no request can make you an
admin. It takes someone with access to the database:

```powershell
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
go run . create-admin root@example.com
```

Type a password of at least 8 characters, then use the same one here:

```powershell
$admin = (Send "/sessions" @{ email = "root@example.com"; password = "the password you typed" }).token
Send "/deposits" @{ to_account = $main; amount = 10000; currency = "INR" } $admin "gift-1"
```

That's ₹100.00, counted in paise. Now Ada moves ₹25.00 into her savings:

```powershell
Send "/transfers" @{ from_account = $main; to_account = $savings; amount = 2500; currency = "INR"; memo = "first savings" } $token "rent-1"
```

Here is an answer as it travels over the wire:

```json
{"id":"01a2940f-4310-7132-bbfa-106acfdc243f","kind":"transfer","from_account":"01a2940f-4205-769b-9c41-59b879c03f1d","to_account":"01a2940f-4291-73b5-b3dd-bf7744ded59d","amount":2500,"currency":"INR","memo":"first savings","created_at":"2026-12-20T15:25:57.903601Z"}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Run the last command again, exactly as it is. How much money does Ada have in savings now?

Still ₹25.00. You got the *same* transfer back: same `id`, same `created_at`. The `rent-1` at the end is an idempotency key,
and it has [a chapter of its own](idempotency.md).

Now try to spend too much:

```powershell
curl.exe -s "$api/transfers" -H "Authorization: Bearer $token" -H "Idempotency-Key: rent-2" -d (@{ from_account = $main; to_account = $savings; amount = 999999; currency = "INR" } | ConvertTo-Json -Compress).Replace('"', '\"')
```

```json
{"type":"about:blank","title":"Unprocessable Entity","status":422,"code":"insufficient_funds","detail":"from_account doesn't hold enough","request_id":"JXZ4KVGPO2DDBCL45QH6HDOG2C"}
```

(I switched to `curl.exe` because PowerShell hides the body of a failed request. The `.Replace` is there because Windows
PowerShell 5.1, the one that comes with Windows, drops the quotes when it starts another program. Newer versions don't, so leave it out there.)

## The journey of one request

```mermaid
sequenceDiagram
    participant C as Client
    participant M as Middleware
    participant A as auth
    participant H as createTransfer
    participant P as Postgres
    C->>M: POST /v1/transfers
    M->>M: request id, 10 s deadline
    M->>A: route found
    A->>P: whose token is this?
    A->>H: user, scope
    H->>H: read and check the JSON
    H->>P: begin
    H->>P: save the idempotency key
    H->>P: lock both accounts
    H->>P: transfer, entries, balances
    H->>P: save the answer, commit
    H->>C: 201 and the transfer
    M->>M: log, count
```

Nearly every chapter of Part I is one of these arrows:

| Chapter | Arrow |
|---|---|
| [HTTP Done Carefully](http.md) | everything in the middleware, and reading the JSON |
| [Tables, Constraints and Migrations](schema.md) | what Postgres stores, and what it refuses |
| [Transactions](transactions.md) | lock both accounts |
| [Retries Without Double Payment](idempotency.md) | save the key, save the answer |
| [Who Are You?](auth.md) | whose token is this? |

## The program itself

It's one small program with four commands:

| Command | Does |
|---|---|
| `api serve` | answers requests |
| `api migrate` | brings the tables up to date |
| `api create-admin <email>` | makes an administrator |
| `api reconcile` | checks that the books balance |

All of its code is in one Go package, a dozen files in one folder. You could split it into `handlers`, `models` and
`services`, and many projects do. But those folders don't separate anything here: every feature would touch all three. Files
named after *what they're about* (`accounts.go`, `transfers.go`) are easier to find your way around.

> [!WARNING]
> **Common mistake: building the big structure first**
>
> Layers and interfaces are easy to add once you feel the pain they cure, and hard to remove when you don't. Start flat.

> [!NOTE]
> **What could be different**
>
> We could migrate automatically whenever the server starts. It's convenient, and then every copy of the server needs
> permission to change tables, and a slow migration looks like a server that won't start. As a separate command, you decide
> when it happens.

> [!TIP]
> **Try it**
>
> Ask the ledger to check itself:
>
> ```powershell
> go run . reconcile
> ```
> ```text
> the books balance
> ```

## Exercises

1. List Ada's accounts, and then the history of the main one, at `/accounts/{id}/entries`. `Invoke-RestMethod` with
   `-Headers @{ Authorization = "Bearer $token" }` will do. What do the two entries add up to?
2. Register a second user and try to look at Ada's account with their token. Compare the answer with the one for an id you
   made up.
3. Follow one `request_id` from an error back to the server's log. What does the log say that the client wasn't told? Now
   stop Postgres and ask again.

<details>
<summary><b>Solution hints</b></summary>

1. 10000 − 2500 = 7500, the account's balance. That's always true, and `reconcile` checks it for every account.
2. Both are 404 with the same words. [Who Are You?](auth.md) explains why it isn't 403.
3. For a 4xx, the log has the path, the status and the time taken. With Postgres stopped you get a 503, and the log has the
   real connection error while the client only hears "try again shortly". (Stopping the Windows service needs an administrator's
   PowerShell. Start it again afterwards.)

</details>
