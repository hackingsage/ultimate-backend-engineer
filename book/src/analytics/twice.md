# Counted Twice

> **Source:** `analytics/ingest/follow.go`, `analytics/ingest/store.go`, `analytics/ingest/manifest.go`, `analytics/ingest/lock_windows.go` ·
> **You'll learn:** why a reader that remembers its position in a second place gets wrong totals, one file that settles what's true, what a
> crash leaves behind at each step, and how to notice that somebody has exchanged the broker.

In [the last chapter](question.md), `ingest` wrote Kabir's three transfers into a file. Suppose somebody pulls the plug right after that.
When `ingest` starts again, it has to go on reading somewhere. Where?

The broker numbers the events of each [partition](../broker/partitions.md): offset 0, 1, 2 and so on. So `ingest` needs to remember one
number for each partition, the **position**: the next offset that it wants. That sounds like the easy part.

## Two places, wrong on purpose

Here's the whole problem in a toy. The "broker" is a list of five amounts, and the program adds them up. It keeps the total in one file
and the position in another:

```python
# Wrong on purpose.
import os, sys

events = [100, 250, 50, 600, 300]  # what the broker has: 1300 together

def read(name):
    return int(open(name).read()) if os.path.exists(name) else 0

def write(name, number):
    with open(name, "w") as f:
        f.write(str(number))

for offset in range(read("position.txt"), len(events)):
    write("total.txt", read("total.txt") + events[offset])
    if offset == 2 and "crash" in sys.argv:
        sys.exit("crashed")
    write("position.txt", offset + 1)
print("total:", read("total.txt"))
```

> [!IMPORTANT]
> **Pause and predict**
>
> Run it with `crash`, and it dies in the middle of the third event. Then run it again without `crash`. Which total does it print? And
> what if you swap the two `write` lines, so that the position comes first?

```text
crashed
total: 1350
```

The 50 were added, but nobody wrote down that they were. So the second run reads them again: **counted twice**. With the lines swapped, the
second run says 1250. The position said "I have the 50", and they were never added: **lost**.

A crash at each point, side by side:

| The crash comes … | total first, then position | position first, then total |
|---|---|---|
| before both | read again, right | read again, right |
| between the two | **counted twice** | **lost** |
| after both | right | right |

No order is right. Whenever two things must change together and live in two places, there's a moment between them. You can make it short, but
you can't make it go away. The usual way of reading from a broker has exactly this shape: your results are on your side, and you [commit
your progress](../broker/groups.md#committing-progress) to the broker, on *its* side.

## One place

The cure: put both into **one** file, and exchange that file as a whole. Then a crash finds either the old pair or the new pair.
In [At Least Once, Counted Once](../broker/once.md#the-other-way-one-transaction), a database transaction did this. We have no database. But
we've met a small transaction that every file system offers, the rename.

We can't put a month of events into one file and write it again every second, though. So the events go into many files that never change,
and *one small file* says which of them count. It's called the **manifest**, like the list of everything that's on board a ship:

```go
{{#include ../../../analytics/ingest/manifest.go:manifest}}
```

This was mine after Kabir's transfers, with line breaks added, and the last three fields left out:

```json
{"version":2,
 "files":[{"name":"1.col","day":"2026-12-25","rows":7,"bytes":1033,"min_time":1798174525875793,"max_time":1798174525924089,"level":0}],
 "partitions":[{"next":3,"last":{"offset":2,"time":1798174525998127,"entry":8}},{"next":0,"last":null},
               {"next":0,"last":null},{"next":4,"last":{"offset":3,"time":1798174525998127,"entry":7}}], …}
```

One file with seven rows, and in partition 0, go on at offset 3. (Seven rows, because a transfer has two events, and a deposit one.) Two rules
make it work:

- **What the manifest doesn't name doesn't exist**, even if it's in the folder.
- **Manifests are numbered, and the highest number counts.** A manifest is never changed. There's only a next one.

So `ingest` isn't a member of a reader group at all, and never tells the broker how far it got. Its position lives with its data.

## Saving

This is what happens with each batch, about once a second:

```go
{{#include ../../../analytics/ingest/follow.go:save}}
```

Look at the function in the middle, the one that's given to `f.st.add`. The new rows, the new position and everything else that we know about
them go into *the same* manifest. `take` decides which events count at all. That's [the next chapter](holes.md). And `add` does the work on
the disk:

```go
{{#include ../../../analytics/ingest/store.go:add}}
```

First the data, under a name that ends in `.tmp`. `writeFile` also syncs it, which means that it [waits until the bytes are really on the
disk](../broker/saved.md). Then the file gets its real name. When all files are safe, and not before, comes the manifest:

```go
{{#include ../../../analytics/ingest/store.go:write_manifest}}
```

It's the same dance once more: write under another name, sync, rename, make the name safe. The second line of the file is a
checksum, so that a half-written or damaged manifest is recognised. If anything fails on the way, the store remembers the error and refuses to
do anything more. After a failed write, nobody knows what's on the disk. A fresh start looks and finds out.

> [!IMPORTANT]
> **Pause and predict**
>
> Cut the power at each of these steps, in your head: while `12.col.tmp` is being written, after it has become `12.col`, while the manifest
> is being written, and after the manifest has its name. What does the next start find each time? Are events counted twice, or lost?

```mermaid
flowchart LR
    A["write<br/>12.col.tmp"] --> B["rename to<br/>12.col"] --> C["write<br/>manifest …8.json.tmp"] --> D["rename to<br/>manifest …8.json"] --> E["go on"]
    A -.->|"crash: version 7"| V7["the old files,<br/>the old position"]
    B -.->|"crash: version 7"| V7
    C -.->|"crash: version 7"| V7
    D -.->|"crash: version 8"| V8["the new file,<br/>the new position"]
```

In the first three cases, the newest manifest is still version 7. It doesn't name `12.col`, so that file doesn't exist for anybody, and its
events are read from the broker again. Nothing is lost or doubled. We only did some work for nothing. After the rename, version 8 counts,
with the file *and* the position. (If the power goes *during* the rename, it's one or the other. Both are right.)

The leftovers are removed later by `tidy`. And new files never take a number that's lying around, not even one of a `.tmp` file. Otherwise,
`tidy` might take our new file for the old leftover.

## Does a test notice?

A test that kills `ingest` at random and looks at the result sounds convincing. So I put the mistake back in: in a copy, the position is saved
in a manifest of its own, just before the data.

| The mistake | A test that kills the program 15 times | A test that cuts the power at *every* step |
|---|---|---|
| with a pause of 0.3 s between position and data | noticed in 3 of 3 runs | not run |
| without the pause | **not noticed in 3 of 3 runs** | noticed in 3 of 3 runs |

Without a pause, the dangerous moment lasts as long as writing one small file. Fifteen random kills easily miss it. In a year of real
crashes, one won't. The second test runs on [a disk that can lose power on
command](../broker/waking.md#a-disk-that-can-lose-power-on-command), the one from Part V. It cuts at the first change on the disk, then at the
second, and so on. It doesn't need luck.

> [!WARNING]
> **Common mistake: a chaos test as the only proof**
>
> Random kills find what you didn't think of. For the moment that you *did* think of, build a test that hits it every time. The big test
> of this part, in [Everything Fails at Once](everything.md), did notice the mistake in 3 of 3 runs, but with the pause.

## Seen, but not safe

This one is easy to miss. A **kill** and a **power cut** are different things. When a program is killed, the operating system goes on, and
everything that was written is still there. In a power cut, what wasn't synced may disappear. Now put them in a row:

1. `ingest` renames manifest 8, and is killed before it can sync the folder.
2. A new `ingest` starts. It sees manifest 8, believes it, and goes on from there.
3. The power fails. The rename was never synced, so manifest 8 is gone, and version 7 is back.

The second `ingest` relied on something that could still vanish. It might even have told `serve` how complete the data is. So before
it believes anything, it makes safe what it sees:

```go
{{#include ../../../analytics/ingest/store.go:load}}
```

I took the two calls of `SyncDir` out, and `TestKilledThenPowerCut` said at once `saved up to 3, not 6`. (On Windows, `SyncDir` does nothing, because a
rename there [waits for the disk by itself](../broker/saved.md). On Linux, it matters.)

The last `if` is about people. An early version treated a folder without a manifest as a new one. That's right for an empty folder. But what if
somebody "cleans up" and deletes the manifests? Then no file is named, so no file exists, and a minute later `tidy` would have removed all
the data as leftovers. Our own rule, applied faithfully, would have been the disaster.

Our first repair asked `complete.json`, which names a version, as a witness. But whoever deletes the manifests may delete that file too. The second one is
simpler. Before `add` writes the very first column file, it writes a manifest that names nothing. So there's never data without a manifest, unless
somebody took it away:

```text
ingest: D:\…\analytics\data: there's data, but no manifest. Bring the newest one back, or begin in an empty folder
```

If you can arrange things so that a bad state *can't* come from normal work, you don't have to guess when you see it. Still, don't tidy up in this
folder. That's the program's job.

## Only one may write

Two `ingest` programs on one folder would both write a version 8, and one of them would overwrite the other's. So the first one takes a
**lock**: it opens a file in a way that nobody else can open it.

```go
{{#include ../../../analytics/ingest/lock_windows.go:lock}}
```

Why not write a file "I'm running", and delete it at the end? Because a killed program deletes nothing, and the next one would wait for a
dead one forever. An open file belongs to the process, and the system closes it, however the process ends. Linux has `flock` for the same
purpose, in `lock_other.go`.

## Is it still the same broker?

The position is safe now. But a position is only a number, and "go on at offset 1,000" means something only in *that* broker. Our broker keeps
one copy of its data. If its disk dies, somebody sets up an empty one at the same address, and offsets begin at 0 again.

The obvious check: if the broker has less than we've read, it's another one. But if we were away for a day, the new broker may have grown to
5,000 events. It has an offset 1,000. We'd go on from there, and never miss the 1,000 before it.

So the manifest keeps a fingerprint, which you've seen above as `last`: the offset of the last event we read, when the broker got it, and its
entry number. `ingest` asks for that event again and compares. If it's different, `ingest` stops, and a person has to decide.

When should it ask? At the start, and after each lost connection, because behind a new connection there may be a new broker. Our
first version waited for an error, and then checked. A test exchanged the broker while `ingest` was waiting for news, and `ingest` noticed
nothing. There was no error! [Go's HTTP client](https://pkg.go.dev/net/http#Transport) repeats a `GET` by itself when an old connection turns
out to be broken, because repeating a `GET` is harmless. Usually that's a kindness. Here it hid the one thing that we wanted to know. So we don't
wait for errors. We count connections:

```go
{{#include ../../../analytics/ingest/follow.go:reconnected}}
```

`dials` goes up whenever a connection is opened, whoever asked for it. And the check comes *after* the events were fetched, but
before anybody uses them. The other way round, the connection could break right after a good check.

If it really is another broker, you say so, with `ingest restart`. It keeps all files, reads the new broker from its oldest event, and notes
that something may be lost in between. You'll do that by hand in [Holes](holes.md#sent-again).

> [!NOTE]
> **What could be different**
>
> - **Total first, then the position, and repeats recognised.** If each event can be recognised, reading it twice is harmless, and the left
>   column of our table is right everywhere. Webhooks [does it that way](../webhooks/table.md#two-commits). We recognise repeats too, but
>   we'd need the manifest anyway: when [files are merged](merging.md), the old ones must go at the very moment when the new one comes.
> - **A database** just for the position and the list of files. SQLite would give us real transactions in a single file. We need so little of
>   it that a rename is enough.
> - **Table formats** such as Apache Iceberg and Delta Lake do for thousands of Parquet files what our manifest does here: files that never
>   change, and a list that decides which of them count.

> [!TIP]
> **Try it**
>
> With everything running as in [Setting up](question.md#setting-up), open a new terminal in the `analytics` folder, and start a second
> `ingest`:
>
> ```powershell
> $env:ANALYTICS_DIR = "$PWD\data"
> $env:BROKER_URL = "http://127.0.0.1:9001"
> go -C ingest run .
> ```
>
> ```text
> ingest: D:\…\analytics\data: another ingest is using this folder
> ```
>
> `check` needs no lock. It reads all files that count, and compares every checksum:
>
> ```powershell
> go -C ingest run . check
> ```
>
> ```text
> version 2: 1 files with 7 rows are fine
> ```

Now each event that `ingest` reads is saved exactly once. But what if the *broker* gives us the same event twice, at two different offsets? Or
never gives us one? The position can't help there. We have to look at the events themselves, and that's [the next chapter](holes.md).

## Exercises

1. Repair the toy. Keep the position and the total in one file, and never leave that file half written. Check it with `crash` and without.
2. Copy the folders `analytics` and `broker` into a new folder, next to each other. Leave out `.venv` and both `data` folders. In the copy, in
   `follow.go`, put this line before `err = f.st.add(rows, …`: `f.st.add(nil, func(m *manifest) { m.Partitions = b.at })`. Which of the two
   tests in `TestPosition` do you expect to fail? Run them in the copy's `ingest` folder with `go test -run TestPosition .`
3. The checksum of the newest manifest is wrong. Why doesn't `ingest` simply take the one before? It's still there: the last ten are kept.

<details>
<summary>Solution</summary>

1. The new pair is written under another name, and `os.replace` exchanges it as a whole. Both runs together say 1300. (To survive a power cut
   too, it would need `os.fsync` before the exchange.)

   ```python
   import json, os, sys

   events = [100, 250, 50, 600, 300]
   state = {"position": 0, "total": 0}
   if os.path.exists("state.json"):
       state = json.load(open("state.json"))
   for offset in range(state["position"], len(events)):
       state = {"position": offset + 1, "total": state["total"] + events[offset]}
       if offset == 2 and "crash" in sys.argv:
           sys.exit("crashed")
       with open("state.tmp", "w") as f:
           json.dump(state, f)
       os.replace("state.tmp", "state.json")
   print("total:", state["total"])
   ```
2. `a power cut at every step` fails with `waited in vain until 1764 rows` (your number will differ): some events were never saved, and
   the position is already past them. `the program is killed` most likely passes, as it did for me three times.
3. The one before may name files that were merged and deleted since. And its position is older, so events would be read again that are in newer
   files. A damaged manifest means that the disk or somebody has done something that shouldn't happen. That's a moment for a person, not for a
   guess.

</details>
