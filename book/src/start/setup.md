# Setting Up Your Machine

Let's get everything running *before* we explain any of it.

## What you need

| Tool | Version | Why |
|---|---|---|
| Go | 1.27 or newer | the first five systems |
| PostgreSQL | 18 or newer | the database; our ids use a function that is new in 18 |
| Python | 3.13 or newer | the RAG platform, from Part VI on |
| Git | any | to get the code, and to undo your experiments |

On Windows, this installs PostgreSQL. It asks you to choose a password for its administrator, `postgres`. Keep the
default port, 5432, and skip Stack Builder at the end.

```powershell
winget install --id PostgreSQL.PostgreSQL.18 --source winget --interactive
```

## Get the code and create the databases

```powershell
git clone https://github.com/hackingsage/ultimate-backend-engineer
cd ultimate-backend-engineer/api
& "C:\Program Files\PostgreSQL\18\bin\psql.exe" -U postgres -f dev-db.sql
```

The last command asks for the password you just chose, and runs this short file:

```sql
{{#include ../../../api/dev-db.sql}}
```

Why not simply use `postgres` for everything? Because `postgres` can do *anything*, including deleting every other
database on your machine. Our program gets a login that owns two databases and nothing else. If somebody takes over
the program, that's all they get.

> [!WARNING]
> **Common mistake: shipping the development password**
>
> `api_dev` is public: it's in the repository. That's fine for a database only your own machine can reach. A real
> deployment gets its own password, from the environment, never from a file in git.

## Run the tests

Tell the tests where their database is, then run them:

```powershell
$env:TEST_DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_test"
go test ./...
```

It prints `ok` twice: once for the API and once for the load generator. If the variable isn't set, the tests
**fail**. They don't skip. A skipped test prints a friendly green `ok` while checking nothing, and one day you'll
trust it.

## Run the server

```powershell
$env:DATABASE_URL = "postgres://api_dev:api_dev@127.0.0.1:5432/api_dev"
go run . migrate
go run . serve
```

`migrate` creates the tables. `serve` answers requests on `http://127.0.0.1:8081` until you press Ctrl+C. In a
second terminal:

```powershell
curl.exe http://127.0.0.1:8081/healthz
```

```json
{"status":"ok"}
```

It's alive. (Part II has its own folder, `queue/`, with its own databases. Its [first chapter](../queue/first-job.md) sets them up.)

Before we send it something interesting, let's look at [the big picture](big-picture.md).
