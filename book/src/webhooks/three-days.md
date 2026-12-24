# Trying Again for Three Days

> **Source:** `webhooks/webhooks/lanes.py`, `webhooks/tests/test_lanes.py`, `webhooks/tests/test_lanes_model.py` · **You'll learn:** pauses
> that grow, how to tell a bad event from a dead server, when to give up and when never to, sending things again, and how to test three days
> in a second.

A call has failed. Maybe the server is restarting, and it works again in ten seconds. Maybe somebody has pulled a cable, and it's Friday
evening. And maybe the server is fine, and only *this one event* makes it stumble. We can't see which. But we have to do something.

## Again, but not at once

The first part you know from [the job queue](../queue/retries.md#how-long-to-wait): wait, and wait longer each time. This is the second half
of `report`:

```python
{{#include ../../../webhooks/webhooks/lanes.py:report_failed}}
```

And `pause_after`, from [the last chapter's listing](strangers.md#why-a-limit-isnt-enough), makes the pause. The base is 5 seconds, then 10,
20, 40, and so on. The real pause is a random time between the base and twice the base, and never longer than three hours. The chance keeps
a hundred lanes that failed together from coming back together.

Some servers say when they want us back, with the header `Retry-After`. We listen, with two limits. More than three hours isn't accepted, or
a server could switch off its own news for a year by mistake. And we never come *sooner* than we would have by ourselves.

## Two very different problems

> [!IMPORTANT]
> **Pause and predict**
>
> An endpoint has one account and one event. Its call has failed five times, always with a 500. Is the server broken, or does it only choke
> on this event? What would you look at to find out?

There's nothing to look at. With only one event, both look exactly the same: 500, 500, 500. And yet we must do opposite things:

| | What's right |
|---|---|
| **A dead server** | Keep everything, however long it takes. When it's back, send it all, in order. |
| **A bad event** | Give this one up at some point. Otherwise it blocks its lane forever. |

Take the one for the other, and it hurts. Give up events while the server is dead, and a weekend's outage deletes a weekend's news. Never
give up, and one odd event stops an account forever.

If you can't tell from what you have, **ask a question whose answer tells you**. We send a **ping**: a signed call of the type
`webhook.ping`, with no news in it. Every receiver has to accept it, and that's written in [the rules](receiver.md). Now the two look
different. A dead server refuses the ping as well. A server that accepts pings and refuses this event has a problem with this event.

## Pausing

After five failures in a row, whatever the lanes, an endpoint **pauses**. No news is sent, only pings:

```python
{{#include ../../../webhooks/webhooks/lanes.py:pings}}
```

Each failed ping makes the next pause as long as the whole outage has lasted so far, or up to twice that, but never more than three hours.
As soon as *one* is accepted, the lanes go on. If the outage lasted longer than an hour, everything that waits is due at once, however long its own pause
was (`_all_due`). So if the server is dead, it
gets one small call now and then, instead of a thousand lanes knocking at the door. It's the [circuit breaker](../gateway/breaker.md) from
Part III, with its "is it better now?".

And if it was a bad event after all? Then the first ping is accepted, and the pause is over almost at once. The other accounts hardly
notice.

```mermaid
stateDiagram-v2
    active --> paused: 5 failures in a row, or an event failed for 3 days
    paused --> active: a ping is accepted
    paused --> disabled: nothing accepted for 3 days
    active --> disabled: 410 Gone
    paused --> disabled: 410 Gone
    disabled --> paused: the customer enables it
```

**Disabled** means that we stop calling. That happens when nothing at all has been accepted for three days, not even a ping. The customer
sees the reason in the API. Nothing is given up: the news is kept for 30 days and waits.

A server can also ask for it. The status `410 Gone` means "this doesn't exist any more, and it won't come back", so one such answer is
enough. Look at the condition in `report`, though: `since <= claimed_at`. If the customer enables the endpoint again while an old call is
still on its way, that call's 410 comes from before, and doesn't count.

## Giving up, carefully

An event is given up at exactly one moment: when a ping has been accepted.

```python
{{#include ../../../webhooks/webhooks/lanes.py:recover}}
```

Three things must be true at the same time:

1. **It has failed for three days**, counted from its first try or from the end of the last outage, whichever is later. An outage never
   counts against an event.
2. **Its last failure came after those three days.** Imagine that no deliverer ran since Friday. On Monday, three days have passed, but the
   event was tried only once. It gets another chance first.
3. **The server accepts something right now**, namely this ping.

That's also why `report` pauses the endpoint when an event is `overdue`, although there may not have been five failures in a row. With many
healthy accounts, there never are: each success sets the counter back to zero. So the pause is there to *ask*.

> [!IMPORTANT]
> **Pause and predict**
>
> `recovered_at` is the end of the last outage, and an event's three days start again from there. Suppose we set it after *every* pause. The
> endpoint has one bad event. What happens?

It fails five times. The endpoint pauses, the ping is accepted, and `recovered_at` is set to now. The event's three days start again. It
fails five times, and so on: the bad event resets its own clock, and is never given up.

So only a pause of more than an hour counts as an outage. A bad event causes pauses too, but short ones, since the ping is accepted at once.
There's a nastier kind that makes the server *crash*. Then the ping fails as well, until the server is up again a minute later. That's still
less than an hour.

I tried what happens without this rule. In all three tests with a bad event, it still wasn't given up after five days, when the tests stop.

## Coming back

The customer has repaired the server and calls `POST /v1/endpoints/{id}/enable`:

```python
{{#include ../../../webhooks/webhooks/lanes.py:enable}}
```

It doesn't become `active`, only `paused`, with a ping that's due now. We don't take anybody's word for it. If the ping is accepted,
everything that waited is sent, in order. If not, the endpoint has another three days. The same call helps when an endpoint is only paused,
and the next ping would be hours away: then the ping goes out now.

**Replays.** A shop loses its database and restores a copy from yesterday. It has accepted today's news, so for us everything is fine, but
for the shop it's gone. It can ask us to send everything again since yesterday:

```python
{{#include ../../../webhooks/webhooks/lanes.py:replay_since}}
```

Each part of it goes through `add`, so the events go to the *end* of their lanes, in the order of their entries, with the same `webhook-id`
as the first time. An event that's still waiting to be sent isn't added a second time. The receiver may therefore see an old balance after a
newer one, and [that's why it looks at the entry's number](receiver.md).

Why in parts of 1,000? `add` locks the lane until the commit, and a reader with fresh news would wait. I ran the test with 100,000 events
twice (Intel Core Ultra 9 185H, Windows 11). The replay took 16.4 seconds, and 27.5 when the laptop was busy with other things. Nobody
waited longer than 390 ms for the lane, and 826 ms in the busy run. In one single transaction, somebody could have waited for all of it.

The price: a crash in the middle leaves half a replay. But asking again is safe, ten minutes later. (Why not at once? The server
[may not be theirs](ssrf.md#what-remains).) Events that are waiting already are left out. Those that
went out in the meantime are sent once more, and a receiver that follows the rules doesn't mind.

**Cleaning up.** Once or twice an hour, `cleanup` deletes what arrived more than 30 days ago and is finished. News for an endpoint that has
been disabled for more than 30 days goes too, and the API says so, in `deleted_until`. What still waits for an endpoint that isn't disabled
stays, however old it is.

## Three days in a second

How do you test all this? You can't wait for three days. The usual trick is a clock that the test can move. But our clock is the database's
`now()`, on purpose: several deliverers share it, and their own clocks may differ.

So we don't move the clock. We move **everything else**:

```python
{{#include ../../../webhooks/tests/test_lanes.py:later}}
```

If every time in the database is three days older, then three days have passed. No line of the real code knows about it. There's one danger:
a new column with a time in it that somebody forgets to add here.

With that, a test reads like a story. "The server is away for 2.9 days, then accepts pings, but the event still fails for a day. It isn't
given up. Then it's accepted." That's `test_outage_of_2_9_days`.

But I only write the stories that I can think of. The rules above have many parts that touch each other: pauses, leases, late reports,
enabling during a call. So there's one more test, and it makes up its own stories. It's a **model test**: the same rules a second time, as
simply as possible, in plain Python without a database. This is the part for pings:

```python
{{#include ../../../webhooks/tests/test_lanes_model.py:model_ping}}
```

Compare it with `report_ping` and `_recover`. No locks, no SQL, one endpoint, and you can read it at a glance. Then the test rolls dice, 130
times: new events, a claim, a report, a late report, an hour or three days pass, a ping, a replay. Each step is done to both, the real thing
and the model, and afterwards both must agree on everything. It does that for 25 different sequences.

At the end, it checks that every kind of thing has really *happened*: something was given up, some endpoint was disabled, a report came
late. Otherwise the dice might never reach the interesting corners, and the test would pass for that reason.

Is it worth the trouble? I put a small bug into [`add`](lanes.md#lanes): a new event makes its lane due *now*, even if the lane is waiting
for its next try. So whoever gets a lot of news gets called again and again while their server is down. All 50 ordinary tests of the lanes
passed. The model test failed in every one of its 25 sequences.

> [!WARNING]
> **Common mistake: copying the code into the model**
>
> A model that's written by looking at the code has the same mistakes as the code, and they agree happily. Write it from the *rules*, in
> another way. If you can't make it much simpler than the real thing, it isn't worth it.

> [!NOTE]
> **What could be different**
>
> - **Longer or shorter than three days.** It should survive a weekend, and a bad event shouldn't block an account for a month.
> - **Let the customer skip an event** that they know is bad, instead of waiting for three days.
> - **Send an email** when an endpoint is disabled. Now, a customer only finds out by asking. We have [a queue](../queue/first-job.md) that
>   could do it.

> [!TIP]
> **Try it**
>
> Do what [What Waits?](lanes.md) ended with: stop `receive`, and make three transfers. Then wait for two minutes, and ask:
>
> ```powershell
> $me = @{ Authorization = "Bearer $token" }
> $url = "$hooks/endpoints/$($endpoint.id)"
> Invoke-RestMethod $url -Headers $me | Format-List state, reason, pending
> (Invoke-RestMethod "$url/deliveries" -Headers $me).deliveries.attempts | Format-Table
> ```
>
> ```text
> state   : paused
> reason  : 5 calls in a row failed, the last one with: refused the connection
> pending : 3
> ```
>
> It took me 119 seconds to get there. In the list of attempts, you see the pauses grow: 11, 17, 35 and 52 seconds, from one try to the
> next. Now start `receive` again, with the same secret, and tell us that it's repaired:
>
> ```powershell
> Invoke-RestMethod "$url/enable" -Method Post -Headers $me | Format-List state, reason, pending
> ```
>
> If a ping is due within a minute anyway, `enable` changes nothing, and you wait for that one. Then the news may need two minutes more: the
> lane waits for the pause after its fifth failure, between 80 and 160 seconds. Otherwise the ping goes out at once, and the news right after it.
>
> And now look at what the shop knows, with `curl.exe -s http://127.0.0.1:9100/`. It has the three transfers, but nothing from before:
> `receive` keeps everything in memory, and you've restarted it. So the shop has lost its database. Ask for a replay:
>
> ```powershell
> Send "$url/replay" @{ since = "2026-01-01T00:00:00Z" } $token
> ```
>
> It says how many events are sent again. A few seconds later, the shop has counted all of them, once each, and its balance is still right.

## Exercises

1. In a copy, let every accepted ping reset the clock: in `_recover`, set `recovered_at = now()` always. Which tests of
   `tests.test_lanes.ThreeDaysTest` fail? Then the opposite, `recovered_at = recovered_at`. Which now, and why others?
2. A receiver accepts pings, but answers `500` to every event, because of a bug in the customer's program. Five events of one account are
   waiting. What happens to them, and when?
3. Why is `failures` counted for the whole endpoint, and not for each lane?

<details>
<summary>Solution</summary>

1. With `now()`, the three tests with a bad event fail: `bad_event_alone`, `bad_event_among_others` and `bad_event_that_crashes_the_server`.
   It's never given up. With `recovered_at`, the two tests with a long outage fail, `outage_of_2_9_days` and
   `overdue_but_the_server_is_dead`: the outage counts against the event, and it's given up too early. The rule stands between two mistakes,
   and each group of tests guards one side.
2. The first one fails for three days, and is given up. Only then is the second one tried for the first time, and *its* three days begin. So
   it takes about 15 days until all five are given up. The endpoint is never disabled, because its pings are accepted. When the bug is
   repaired in the meantime, the rest goes out in order. The ones that were given up can be replayed, until 30 days after they arrived.
3. A server that's down is down for all lanes. With a counter for each lane, a thousand lanes would need 5,000 failed calls to learn what
   five can tell. The price is that five failures may also come from one bad event. But that costs only a ping.

</details>
