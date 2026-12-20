# Every Day at Nine

> **Source:** `queue/cron.go`, `queue/schedules.go`, `queue/schedules_test.go` · **You'll learn:** cron expressions and their
> traps, a search that skips years in microseconds, and running a schedule on several servers without doing it twice.

"Pay the rent on the 1st." "Clean up every night." Jobs like these need nobody to add them. They need a clock.

## Five little fields

```text
 0 9 * * 1-5
 │ │ │ │ └── weekday: 0 to 7, both 0 and 7 are Sunday
 │ │ │ └──── month
 │ │ └────── day of the month
 │ └──────── hour
 └────────── minute
```

That's 9:00 from Monday to Friday. The format is from the 1970s, and everybody still uses it. `*` is "any", `1-5` a range, `1,15` a list, and `*/15` every fifteenth.

```go
{{#include ../../../queue/cron.go:cron_field}}
```

Each field becomes a **bit mask**: one 64-bit number in which bit 9 says "9 is allowed". No field has more than 60 values, so it always fits, and the question "is 9 allowed?" is a single operation.

> [!IMPORTANT]
> **Pause and predict**
>
> When does `0 0 13 * 5` run?

"Friday the 13th" is the obvious answer, and it's wrong. It runs on *every* 13th and on *every* Friday. If both the day and the weekday are restricted, cron wants **either** of them. It's an old rule that nobody would invent today. We follow it, because
people bring their expressions from elsewhere and expect them to mean the same.

We do refuse one thing that others allow: `*/90` in the minutes. It looks like "every 90 minutes", but there's no minute 90, so it would run every hour. An error is kinder.

## Finding the next time

```go
{{#include ../../../queue/cron.go:cron_next}}
```

The simple way is to try minute after minute until one fits. For `0 0 29 2 *`, the 29th of February, that can be four years of minutes: about two million tries. So if the *month* doesn't fit, we jump to the next month, and if the day doesn't
fit, to the next day.

How do you trust such clever code? You also write the stupid version, and compare. `TestCronAgainstSlowSearch` makes up 200 random expressions and checks each against a search that does try every minute. The slow one is too simple to be wrong.

And `0 0 30 2 *`, the 30th of February? It never comes. Without the 5-year limit, our loop would look for it until the end of time. The API refuses such a schedule when you create it.

## Several clocks, one job

We run more than one copy of the service, so that one may fail. But then each copy has a clock, and at nine o'clock all of them want to add the job.

> [!IMPORTANT]
> **Pause and predict**
>
> One solution is to choose a "leader" that does all the scheduling. What new problem do you get?

Who chooses the leader? And what if it dies, or is only slow, and a second one takes over? You met that trap in [Leases](leases.md). Choosing a leader properly is hard enough to fill our ninth project. Here we don't need one:

```go
{{#include ../../../queue/schedules.go:run_schedules}}
```

Every copy tries, every second. The first one locks the schedule's row, adds the job, and moves `next_at`, all in **one transaction**. The others skip the locked row. When they look again, `next_at` is in the future.

Behind that stands a second guard, a unique index on the schedule and its time:

```sql
{{#include ../../../queue/migrations/0002_schedules.sql:schedules}}
```

### A test that tested nothing

My first test started ten schedulers at once and counted the jobs: one. Then I removed the lock, *and* the index, to see it fail. It still passed. The first scheduler was simply done before the others had started, so nothing ever overlapped.

Here's the better one. It holds a lock that stops everybody from adding jobs, so that all five pile up at the same point:

```go
{{#include ../../../queue/schedules_test.go:two_schedulers}}
```

Now the results are clear. Without the lock, the index still keeps it to one job. Without both: five. Starting things "at the same time" doesn't make them overlap. If a test depends on an overlap, *force* it.

## After an outage

The service was down for three days. A daily job was missed three times. What now? Three reports at once? We add only the **latest** missed one. For a cleanup or a report, that's what you want.

> [!WARNING]
> **Common mistake: using a schedule where every run counts**
>
> If the job is "pay today's salary", then skipping two days is a disaster. Let such a job find out what's missing by itself: "pay everybody who hasn't been paid up to today". Then it doesn't matter how often it runs, or how late.

> [!NOTE]
> **What could be different**
>
> - **Time zones.** Ours is UTC only, so 9:00 in India has to be written as `30 3`. In countries with daylight saving time, "9:00 local" moves twice a year, and 2:30 at night happens twice on one day and never on another. Real calendars need the zone's name, and an
>   answer to both questions.
> - **Every `n` seconds** instead of cron. Simpler, if you don't care about the time of day.

> [!TIP]
> **Try it**
>
> With the queue and the worker running, this moves one rupee every minute:
>
> ```powershell
> $every = Queue POST "/schedules" @{ name = "one-rupee"; cron = "* * * * *"; queue = "ledger"; kind = "ledger.transfer"; payload = @{ from_account = $main; to_account = $savings; amount = 100; currency = "INR" } }
> $every.next_at
> ```
>
> Watch it for two or three minutes, and then stop it: `Queue DELETE "/schedules/$($every.id)"`.
>
> A real system would have the nightly cleanup here. It needs an *admin's* ledger key in the worker's `LEDGER_ADMIN_KEY`:
>
> ```powershell
> Queue POST "/schedules" @{ name = "ledger-cleanup"; cron = "0 3 * * *"; queue = "ledger"; kind = "ledger.cleanup"; payload = @{} }
> ```

## Exercises

1. Write cron expressions for: every quarter of an hour during office hours; midnight on the first of January; every second hour at half past.
2. Remove `skip locked`, `for update`, and ` on conflict do nothing` from `runSchedules`, and run `go test -run TwoSchedulers .` What protects you now, and how does it look?
3. Could you write "the last day of the month"? What would you change?

<details>
<summary><b>Solution hints</b></summary>

1. `*/15 9-16 * * 1-5`, `0 0 1 1 *`, `30 */2 * * *`.
2. The unique index. There's one job, but the other schedulers fail with error `23505`. Correct, and noisy: your log fills up with errors that aren't any.
3. Not with five fields, since the last day is 28 to 31. Some systems accept `L` for it. Or run it daily, and let the job check whether tomorrow is the 1st.

</details>
