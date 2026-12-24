# Everything Fails at Once

> **Source:** `webhooks/tests/test_chaos.py`, `webhooks/bench/bench.py`, `book/data/webhooks-bench.txt` · **You'll learn:** how to test a
> whole chain of programs while they're being killed, why a test that found every bug had still proved nothing, and how fast it all is.

Every chapter had its own tests: a call that hangs, a bad event, a deliverer that dies. Each looked at one failure, with the rest of the
world in order. Real trouble doesn't wait for its turn. So here comes everything together.

## Six shops

The test starts the real ledger and the real broker, both in Go, and our own programs: `serve`, two of `read` and two of `deliver`. Two
customers have four accounts each, and each customer registers three servers:

- **A good one.** It takes everything.
- **A bad one.** It has trouble with 30 percent of the calls.
- **A small one.** It only hears of the customer's first account, and has trouble with 10 percent.

All six follow the [four rules for receivers](receiver.md#four-rules). And here's what "trouble" means:

```python
{{#include ../../../webhooks/tests/test_chaos.py:shop}}
```

- It **refuses**: `503`, and nothing is done.
- It **lies**: it does the work, and answers `500`.
- It **hangs** for 2.5 seconds, long enough to land in [the slow room](strangers.md).
- It **hangs up** after the work, without an answer.

> [!IMPORTANT]
> **Pause and predict**
>
> Which of the four is the most dangerous for the shop's books?

The lie, and hanging up is the same thing without words. The event is counted already, and we send it again, because we think that it
failed. If the shop didn't remember the ids, it would count it twice. That's why a good receiver matters, and why more than half of the trouble is
of this kind.

## Ten kills

Then ten payers make 1,000 transfers between the eight accounts, and meanwhile this happens:

```python
{{#include ../../../webhooks/tests/test_chaos.py:killing}}
```

Ten times, a `read`, a `deliver` or the broker is killed, without a chance to say goodbye, and started again within half a second. (`hurry`
makes the pauses shorter, or the test would need hours. It never touches a [lease](strangers.md). A lease that ends too early would be a bug
that the test brought along.)

## What must be true at the end

The truth is in the ledger. The test asks it for each account's entries and balance, over the same API that customers use, and compares:

```python
{{#include ../../../webhooks/tests/test_chaos.py:checking}}
```

For every shop and every account:

1. It has **every entry**, and no other.
2. It knows the right **balance**.
3. It heard of the entries **for the first time in the right order**. Repeats may come at any time.
4. It heard nothing about accounts that aren't its own.

Afterwards the test looks into our table too: nothing may have been given up, and nothing may still be waiting for a missing event.

Three runs on my laptop (Intel Core Ultra 9 185H, Windows 11):

```text
killed {'read': 5, 'deliver': 4, 'broker': 1}; 4505 deliveries; the shops {'lied': 446, 'hung up': 103, 'refused': 370, 'heard twice': 548, 'hung': 12}
killed {'deliver': 5, 'broker': 3, 'read': 2}; 4527 deliveries; the shops {'refused': 397, 'lied': 435, 'heard twice': 542, 'hung up': 105, 'hung': 18}
killed {'broker': 2, 'deliver': 5, 'read': 3}; 4529 deliveries; the shops {'refused': 376, 'lied': 449, 'heard twice': 535, 'hung up': 86, 'hung': 18}
```

They took 102, 115 and 285 seconds. During the last one, the machine was busy with other work. Remember that number for later.

Look at "heard twice": more than 500 times in each run, a shop was told something that it knew already. All of them were counted once.

## Does it catch anything?

A test that always passes might not look at all. So we put bugs in, one at a time, in a copy, as in [the other](../broker/killing.md) [chaos
chapters](../rag/breaking.md):

| The bug | What the test said |
|---|---|
| A lane sends any of its deliveries, not the oldest | a shop "heard of them for the first time in another order" |
| `read` commits its progress at the broker *before* it saves the events | some accounts lack events for good: "anything new; still missing …" |
| A failed call is counted as delivered | only the bad shops lack some |
| No lease: a claimed lane is free again at once | "it hardly gets on", after ten minutes |

In my run with the second bug, one account of each customer was missing something:

```text
not in 45 s: anything new; still missing {…, 'good0 4df0': 196, …, 'bad0 4df0': 196, …, 'good1 7c75': 237, …, 'bad1 7c75': 237, …}
```

The good shop and the bad one lack exactly as many. And 196 events weren't lost. Probably only a few were, in the moment of a kill. But
[everything after a gap waits](table.md), because we'd rather say nothing than tell the story in the wrong order.

The bugs leave different traces, and you can read them. With progress that's committed too early, *all* shops of a customer lack the same
events, because these were lost, or got stuck, before anybody was called. With failures that are counted as deliveries, the good shops have
everything. So the first question in a real accident is the same: who's missing something, and who isn't?

And the last one is a surprise. Without a lease, the same lane is handed out again while its first call is still on the way. Each time it
gets a new token, so the first call's report has an old one, and [doesn't count](strangers.md). In my run, the deliverers reported 17,347
calls in vain, and only 701 counted. After ten minutes, 3,897 events were still waiting. Most calls brought the shops news that they already
had. The test never got as far as comparing balances: only the clock noticed.

## The test that was right for the wrong reason

The clock had a story of its own. The first version of this test gave the shops 90 seconds to hear everything. We put bugs in, ran several
of these tests at the same time, and it failed for each of them. Wonderful!

> [!IMPORTANT]
> **Pause and predict**
>
> What's missing before we can say that the test catches these bugs?

A run *without* a bug, under the same conditions. We made one, and it failed too. The machine was so busy with all these ledgers, brokers
and databases that correct code didn't get done in 90 seconds either. So the failures had proved nothing. Maybe the test had seen the bugs.
Maybe it had only seen a busy laptop.

That run is called a **control**. In medicine, some patients get a pill with nothing in it, for the same reason: you want to know what would
have happened anyway.

So what should the limit be? 90 seconds is wrong on a slow machine, and ten minutes means waiting ten minutes for every bug. The question
was wrong. We don't want to know how *long* it takes, but whether it still **gets on**. Now the test fails when no shop has heard anything
new for 45 seconds. An event that's lost for good is noticed after 45 seconds, and a slow machine may take its time. That's how the run with
285 seconds passed. The ten minutes are still there, for the case where it gets on, but hardly. The table above is from after that change,
and I ran mine one after the other, with a control at the end.

> [!WARNING]
> **Common mistake: believing a failure because you expected it**
>
> You break something, the test turns red, and you're content. Read *why* it's red. In the [last
> part](../rag/too-many.md#the-test-that-passed-too-easily), a test passed for the wrong reason. This one failed for the wrong reason. Both
> look like success if you only look at the color.

## What we measured

All on one laptop (Intel Core Ultra 9 185H, 32 GB, Windows 11), with the ledger, the broker, the database and the receivers on it, two
`read` and two `deliver`. The raw numbers are in `book/data/webhooks-bench.txt`.

| | Three rounds |
|---|---|
| From the ledger's answer until the shop has the news, median | 155, 141, 154 ms |
| 95 of 100 are faster than | 245, 243, 243 ms |
| The same beside 30 addresses that hang for 14 seconds, median | 173, 161, 143 ms |
| … 95 of 100 are faster than | 349, 226, 231 ms |
| Calls per second to 1 address, when thousands wait | 207, 279, 312 |
| … to 10 addresses | 1272, 1238, 1288 |
| … to 50 addresses | 1401, 1382, 1363 |

The second pair of rows is what [the two rooms](strangers.md) are for. Thirty hanging neighbours, and you can hardly tell from the numbers.
One round's slowest calls were slower, the other two weren't.

One address gets far fewer calls, since each deliverer makes at most 4 at once to the same one. That protects our customers' servers from
us.

The first set of numbers was wrong, by the way: 87 to 97 calls per second, whether we called one address or fifty. [Calling
Strangers](strangers.md#always-the-same-number) tells that story.

## What it can't do

- **It can't reach a server that's gone.** After three days without a single accepted call, the endpoint is [disabled](three-days.md). News
  for it is kept for 30 days, and then deleted.
- **It can't promise "once".** Receivers must recognise repeats.
- **It keeps no order across accounts.** The two halves of one transfer may arrive in any order.
- **It can't tell whose server an address is.** [Somebody can register a stranger's](ssrf.md#what-remains).
- **It depends on one key.** If `SECRET_KEY` leaks, all secrets have.
- **One database.** While it's down, nothing is delivered. Nothing is lost either. If it's away for more than 7 days, the broker has
  deleted some events, and somebody has to run [`api events resend`](table.md).

> [!NOTE]
> **What could be different**
>
> - **Kill the ledger and the database too.** The ledger's [outbox](../broker/outbox.md) has tests of its own for that. Here it lives, since
>   it's the witness.
> - **Freeze programs instead of killing them.** A deliverer that sleeps for a minute and then goes on is nastier than a dead one.
>   [Leases](strangers.md) have a test for exactly that.
> - **A repeatable run.** The test prints its seed, but the seed doesn't control when the operating system lets which program run. The same
>   seed gives the same kills, not the same run.

> [!TIP]
> **Try it**
>
> In the `webhooks` folder. The test builds the ledger and the broker, so you need Go. Nothing else should be running:
>
> ```powershell
> $env:TEST_DATABASE_URL = "postgres://webhooks_dev:webhooks_dev@127.0.0.1:5432/webhooks_test"
> .venv\Scripts\python -m unittest tests.test_chaos
> ```
>
> It takes about two minutes on my laptop, and its last lines tell you who was killed, and what the shops did. (A long line that begins with
> `Executing
> <Task` is only Python remarking that something took a while.)

## Where we stand

The four questions once more, for this part:

1. **What if it happens twice?** Every event has an id that never changes, and a receiver that remembers it counts it once.
2. **What if two happen at once?** Several deliverers share the work, and a lease says who has which lane.
3. **What if it stops halfway?** Save first, then tell the broker. Call first, then note it. So the worst that happens is a repeat.
4. **How would I know?** Each attempt is in the table, the customer can look it up, and an event that waits says why.

What was new is that the other side isn't ours. We can't repair it, can't trust it, and can't even be sure that it's who it claims to be.
All we can do is to be clear about what we promise, and careful about everything else.

Seven of the [nine systems](../start/big-picture.md) stand. Two are left:

- **Part VIII: real-time analytics**, in Go and Python. It reads the same events from the broker and adds them up while they arrive. "How
  much was paid in the last hour?" sounds easy, until some events come late.
- **Part IX: the service registry**, in Go. So far, every address stands in a configuration file, and you've just filled three terminals
  with them. The registry knows where everybody is, and because nobody finds anybody without it, it runs on several machines that lose
  nothing when one of them dies.

## Exercises

1. Put the first bug in, in a copy of the whole repo. In `_oldest` in `lanes.py`, change `order by id limit 1` to `order by random() limit
   1`. Before you run the test: which of the four checks at the end will fail, and will the balances be right?
2. In a run with the second bug, `still missing` names the good, the bad and the small shop of a customer. How do you see from that alone
   that the calls aren't the problem?
3. The test calls a run stuck when nothing is new for 45 seconds. A lease lasts 30 seconds. Would 20 seconds be a good limit?

<details>
<summary>Solution</summary>

1. The third one, the order. In my run it was the *good* shop: it had heard of entry 44 first, and entry 2 later. It never refuses anything,
   so a good server is no protection. The balances and the entries are right: all shops follow the rules, and [take the balance from the
   highest entry](receiver.md#rule-3-the-highest-entry-wins). A receiver that believes the last message would be wrong.
2. The good shop never fails a call. If it lacks something, the call was never made. And if all shops lack the *same* events of one account,
   they were lost before the paths part, so in `read`.
3. No. When a deliverer is killed, its lanes are blocked until their leases end, up to 30 seconds. If those are the last ones that are
   missing something, nothing new happens in that time, and correct code would fail. The limit has to be longer than every pause that
   belongs to the plan.

</details>
