# Gone or Just Silent?

> **Source:** `registry/silence.go`, `registry/silence_test.go` · **You'll learn:** why "remove whoever is silent" can take a healthy system
> down, why being suspicious isn't enough if you decide too early, a rule with two steps, what happens when a network heals, and what stays
> bad about our rule.

A program that ends normally signs off. One that crashes together with its machine doesn't. Its address would stay on the list for ever, and the
gateway would go on trying it.

So `registry run` sends a short report every 5 seconds: "I'm still here." If the reports stop, something is wrong. But what?

You've met this question twice, with [leases](../queue/leases.md) and with [two kings](../cache/two-kings.md). From the outside, dead, slow and
cut off look the same. Three nodes that agree perfectly don't help here. They'll agree perfectly on something that isn't true.

## Rule A: silent means gone

The simplest rule is the one that most people write first. Whoever has been silent for 15 seconds is taken off the list. That's three
reports missed in a row, so it isn't hasty.

Before we decide anything, let's build it and watch. The test has a leader with its list, a clock that only the test moves, and six copies of
one service. `kill` means that a copy's reports don't arrive any more. The programs themselves are fine.

```go
{{#include ../../../registry/silence_test.go:rule_a}}
```

> [!IMPORTANT]
> **Pause and predict**
>
> Look at the first test, `TestRuleAEmptiesTheList`. Six healthy ledgers take payments. Somebody unplugs the switch that connects them to the
> *registry*. The gateway still reaches all of them. What's on the list 20 seconds later?

Nothing. 0 of 6. Every ledger works, the way to every ledger works, and the registry tells the world that there's no ledger.

Think about how that would feel. The registry was built so that nobody has to edit a file. With the file, a broken switch between the registry and the ledgers would
have hurt nobody. We've added a machine that can switch off a healthy system, by a mistake about *itself*.

It gets worse with a bigger system. Six programs don't usually crash in the same few seconds. The registry's own network does fail, and then all of
them fall silent. So the more programs go silent at once, the *less* likely it is that they are the problem.

## Three ways out

| | What's good | What's bad |
|---|---|---|
| **A.** Remove who's silent | The list stays clean | You've just seen it |
| **B.** The registry calls each program and asks | It notices those that run but don't answer | It only knows what *it* can reach. With the switch unplugged, it's A again |
| **C.** Remove, but be suspicious | A fault of the registry can't stop healthy programs | Dead addresses may stay |

Arul decided this one: **C**. If fewer than half of a service's copies are silent, they're probably gone. If half or more are silent, we
suspect ourselves, and nobody is removed.

## Suspicious, and still wrong

That fits in one line, and `ruleA` in the test has it already, with `unlessHalf`. Look at the second test, `TestOneStepLeavesTwo`.

> [!IMPORTANT]
> **Pause and predict**
>
> The switch is unplugged again, and all six fall silent. Six of six is more than half, so nobody should be removed. But two copies are left on the list at the
> end, and four are gone. How?

The copies don't report at the same moment. Each has its own rhythm of 5 seconds, so they don't reach the 15 seconds together, but one after the
other:

| Seconds | Silent | On the list | Half or more? | |
|---|---|---|---|---|
| 15 | c0 | 6 | 1 of 6, no | c0 is removed |
| 16 | c1 | 5 | 1 of 5, no | c1 is removed |
| 17 | c2 | 4 | 1 of 4, no | c2 is removed |
| 18 | c3 | 3 | 1 of 3, no | c3 is removed |
| 19 | c4 | 2 | 1 of 2, yes | c4 stays |

Each decision was right about what could be seen at that moment. The rule compares how many are silent, but it asks too early, when only the
first has been counted. And each removal makes the list shorter and wipes away the evidence: at 16 seconds, two of six had been silent, and
the rule saw one of five.

## Two steps

So we count first, and decide later:

1. After **15 seconds** without a report, a copy becomes `unsure`. It stays on the list, and everybody can see the mark. Nothing else happens.
2. After **30 seconds**, the leader decides: if fewer than half of the service's copies are silent, this one is removed. Otherwise it stays, and
   the leader looks again every second.

```go
{{#include ../../../registry/silence.go:silence_times}}
```

If one thing silences them all, the last one reports at most 5 seconds after the first. The first is counted at 15 and decided about at 30. By then, the last one has
been counted for 10 seconds.

```mermaid
flowchart LR
    ok["ok"] -- "15 s silent" --> unsure["unsure<br/>still on the list"]
    unsure -- "a report" --> ok
    unsure -- "30 s silent, and<br/>fewer than half are" --> gone["removed"]
    unsure -- "half or more<br/>are silent" --> unsure
    gone -- "the next report<br/>gets 404" --> again["registers again"]
    again --> ok
```

This is the whole decision about one service:

```go
{{#include ../../../registry/silence.go:look_at}}
```

It *proposes* changes. They go through the log like every other change, so all nodes have the same marks. And the same six copies, with the
switch unplugged for an hour:

```go
{{#include ../../../registry/silence_test.go:all_silent}}
```

All six are still there, all `unsure`. The gateway uses an `unsure` copy like any other. Its own checks see that the ledgers answer, and the payments go on.

If one of six really dies, it's gone after 30 seconds. Until then, the gateway's own [health check](../gateway/breaker.md) keeps requests away from it.
The registry doesn't have to be quick about bad news, because somebody else is.

## When the network heals

Somebody plugs the switch in again. Now everything's fine, isn't it?

The reports don't come back at the same moment either. A `run` that got no answer tries again after a pause, and some take longer than others. Say
that after a while, four of six have been heard. Two are still silent, and have been for much longer than 30 seconds. Two of six is fewer than half. Remove them!

They're healthy, and their next report was on its way. So there's one more rule: **for 15 seconds after any copy of a service came back, none of
that service is removed.**

```go
{{#include ../../../registry/silence.go:heard}}
```

A copy that's new counts as one that came back, too. If two of six had been removed before the network failed for the others, they register
again when it heals. That's news from the same direction: something is changing, so wait a little.

I took the 15 seconds out, in a copy. The healing test lets the copies come back 7 seconds apart, and this is its list of what happened:

```text
4 copies left. What happened: […] "105 back c0" "111 back c1" "117 back c2" "123 back c3" "123 removed c4" "123 removed c5"
```

The fourth one comes back, and in the same second the last two are thrown out.

## A leader that doesn't know

When each copy was last heard is only in the leader's memory. That's on purpose. 10,000 copies that report every 5 seconds make 2,000 reports per
second. The log could take that: with 100 clients, my laptop managed 14,071 to 24,220 confirmed changes per second. But think of what would be in it. 10,000 entries make a [snapshot](snapshots.md), so all three nodes
would save the whole list every 5 seconds, day and night, only to write down that nothing has happened. In the leader's memory, a report costs next to nothing. It took 26,036 to 40,519 per second.

But a new leader has heard nobody yet. If it took that for silence, each election would empty the list. So it starts afresh: every copy counts as heard just now.
A leader that slept does the same. If more than 2 seconds lie between two looks, which should be one second apart, then it wasn't the programs that were silent. It was the leader that
didn't listen.

Being unsure about others is only fair if you've been awake yourself. The price: each time, a dead copy gets another 30 seconds. I saw that by accident. While I
tried the commands below, other programs kept my laptop's disk so busy that the nodes elected two new leaders within half a minute. The silent copy should have
gone about 16 seconds after the others came back. It was removed 31 seconds after the last election.

## What it costs

Rule C is better than A for us. It isn't free, and you should know the bill.

- **Dead addresses stay.** If three of six machines burn down, that's half, so all three stay on the list, `unsure`, for as long as nobody does anything. The registry can't
  tell it from a broken switch.
- **With one or two copies, silence alone never removes anybody.** One of one is half or more, and so is one of two. Most small systems
  have one or two copies of everything. For them, the rule says: a copy that crashed with its whole machine stays until somebody acts.
- **Copies that keep returning can block removals.** Each return starts the 15 seconds again, for the whole service. Let one program crash and register again
  every 10 seconds, and a dead neighbour stays for ever. In a test with six copies, one dead for good and two that are heard only every 20 seconds, in
  turns, the dead one was still on the list after an hour. With such a service, something is wrong anyway, but the list won't say what.
- **Whoever calls must cope with a dead address.** Our gateway can. A script that takes the first line of `registry find` might not. `--one` at least
  prefers a copy that's `ok`.

How does a dead copy leave, then? There are four ways. It starts again at the same URL, and takes its old place. Its `run` signs off,
which is what happens when only the program crashes. An operator looks at `registry status` and uses `registry forget`. Or enough new copies start elsewhere: with
a seventh copy, three of seven are fewer than half, and 15 seconds later all three dead ones are gone.

So the rule prefers one mistake to the other. A dead address on the list costs a failed attempt now and then. A healthy one that's missing can cost all payments. When
you build something that *removes*, ask which of its two mistakes you could live with, and lean to that side.

> [!WARNING]
> **Common mistake: automatic repairs without a limit**
>
> This isn't only about registries. A program restarts servers that don't answer. One day its own network is broken, and it restarts all of
> them. A cleanup deletes files that aren't in the database, and one day the database's answer is empty. Every automatic removal should
> have a point where it says: "That's too many at once. Perhaps it's me."

> [!NOTE]
> **What could be different**
>
> - **Eureka**, Netflix's registry, has a rule like ours. If too many reports are missing, it stops removing. Its limit looks at all services together.
>   Ours looks at each service, so a broken switch at one end doesn't stop the removals everywhere else.
> - **Ask from several places.** If the gateway, the registry and two others can't reach a ledger, it's probably dead. That needs a way to
>   collect opinions, and to weigh them.
> - **Consul** can remove a service after it's been failing for a time that you choose. It's rule A, with your own patience.

> [!TIP]
> **Try it**
>
> The three nodes run as in [the first chapter](who.md#setting-up). We play three programs by hand, and don't report:
>
> ```powershell
> $shop = "http://127.0.0.1:8501/v1/services/shop"
> 1..3 | ForEach-Object {
>     $body = @{ url = "http://127.0.0.1:900$_" } | ConvertTo-Json
>     Invoke-RestMethod -Method Put "$shop/copies/c$_" -ContentType application/json -Body $body
> }
> .\registry.exe status
> ```
>
> Ask for the status again until all three are `unsure`. That takes 15 to 20 seconds, or longer if your computer is so busy that the leader thinks it was
> asleep. Wait as long as you like: nobody goes. Now two of them come back, and the third doesn't:
>
> ```powershell
> 1..8 | ForEach-Object {
>     1, 2 | ForEach-Object { Invoke-RestMethod -Method Post "$shop/copies/c$_/alive" }
>     (Invoke-RestMethod $shop).copies | ForEach-Object { "$($_.id) $($_.state)" }
>     Start-Sleep 4
> }
> ```
>
> One of three is fewer than half. But c1 and c2 have just come back, so c3 stays for 15 more seconds, and then it's gone. Now stop reporting, and c1 and c2 become
> `unsure` and stay. Take them off with `.\registry.exe forget shop c1`, and the same for c2.

## Exercises

Work in a copy of the folder `registry`.

1. Set `removeAfter` to `15 * time.Second`, and run `go test -run "Silence" .` How many of the six survive the broken switch? Why more than the two
   from `TestOneStepLeavesTwo`?
2. A service has two copies, and the machine of one burns down. You start *one* replacement on another machine. Is the dead one removed? And with
   a service that had only one copy?
3. Your colleague says: "Half is arbitrary. Let's remove as long as at least one copy is left." Which of our stories goes wrong?

<details>
<summary><b>Solutions</b></summary>

1. Four: "0 ok and 4 unsure, want 0 and 6. What happened: "31 unsure c1" "32 removed c1" "32 unsure c2" "33 removed c2" …". A copy still
   gets its mark first, and is removed a second later, at the next look. In that second, the next one has fallen silent too. So the leader sees two silent
   copies, and not one: 2 of 6, then 2 of 5, and then 2 of 4, which is half. It's better by luck, and still wrong.
2. With the replacement, one of three is silent, so yes, 15 seconds after the new one registered. If there was only one, it's now one of two, and it
   stays. You'd need a second replacement, or `forget`.
3. The broken switch. Five of six healthy ledgers would be taken off, and the last one would get all the payments. It might not survive that. "At least one is
   left" protects the list from being empty, but not the system from being too small.

</details>

We have a list that three nodes agree about, that survives power cuts, and that doubts itself at the right moment. Nobody has *used* it yet. In the
[last chapter](nobody.md), programs put themselves on it, the gateway follows it, and then everything fails at once.
