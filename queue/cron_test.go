package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestCronNext(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ expr, after, want string }{
		{"* * * * *", "2026-12-20 10:00:00", "2026-12-20 10:01"}, // strictly after
		{"* * * * *", "2026-12-20 10:00:59", "2026-12-20 10:01"},
		{"0 9 * * *", "2026-12-20 08:59:59", "2026-12-20 09:00"},
		{"0 9 * * *", "2026-12-20 09:00:00", "2026-12-21 09:00"},
		{"0 9 * * *", "2026-12-31 10:00:00", "2027-01-01 09:00"},
		{"*/15 * * * *", "2026-12-20 10:46:00", "2026-12-20 11:00"},
		{"10-30/10 * * * *", "2026-12-20 10:20:00", "2026-12-20 10:30"},
		{"0 0 31 * *", "2027-01-31 00:00:00", "2027-03-31 00:00"}, // February is too short
		{"0 0 29 2 *", "2026-12-20 00:00:00", "2028-02-29 00:00"},
		{"0 0 30 2 *", "2026-12-20 00:00:00", ""},
		{"0 0 29 2 *", "2096-03-01 00:00:00", ""},                  // 2100 is no leap year, so the next one is 8 years away
		{"0 9 * * 1-5", "2026-12-18 09:00:00", "2026-12-21 09:00"}, // Friday, then Monday
		{"0 0 * * 7", "2026-12-21 00:00:00", "2026-12-27 00:00"},   // 7 is Sunday
		{"0 0 * * 0", "2026-12-21 00:00:00", "2026-12-27 00:00"},   // and so is 0
		{"0 0 * * 5-7", "2026-12-26 00:00:00", "2026-12-27 00:00"}, // also at the end of a range
		{"0 0 1,15 * *", "2026-12-01 00:00:00", "2026-12-15 00:00"},
		{"0 0 13 * 5", "2026-12-20 00:00:00", "2026-12-25 00:00"},      // both set: any Friday...
		{"0 0 13 * 5", "2027-01-08 00:00:00", "2027-01-13 00:00"},      // ...and any 13th, a Wednesday here
		{"0 0 */2 * 1", "2026-12-22 00:00:00", "2027-01-11 00:00"},     // a star in front: Monday and an odd day
		{"0 0 1 1 *", "2026-12-20T10:00:00+05:30", "2027-01-01 00:00"}, // times in other zones are fine
		{"30 4 * * *", "2026-12-20T10:00:00+05:30", "2026-12-21 04:30"},
	} {
		cr, err := parseCron(c.expr)
		if err != nil {
			t.Errorf("%s: %v", c.expr, err)
			continue
		}
		after, err := time.Parse(time.DateTime, c.after)
		if err != nil {
			if after, err = time.Parse(time.RFC3339, c.after); err != nil {
				t.Fatal(err)
			}
		}
		got := ""
		if next, ok := cr.next(after); ok {
			got = next.Format("2006-01-02 15:04")
		}
		if got != c.want {
			t.Errorf("%s after %s: got %q, want %q", c.expr, c.after, got, c.want)
		}
	}
}

func TestCronErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ expr, want string }{
		{"", "got 0"},
		{"* * * *", "got 4"},
		{"* * * * * *", "got 6"},
		{"@daily", "got 1"},
		{"60 * * * *", `minute: "60" is not a number from 0 to 59`},
		{"* 24 * * *", `hour: "24"`},
		{"* * 0 * *", `day of month: "0"`},
		{"* * * 13 *", `month: "13"`},
		{"* * * jan *", `month: "jan"`},
		{"* * * * 8", `weekday: "8"`},
		{"*/0 * * * *", `minute step: "0" is not a number from 1 to 59`},
		{"*/90 * * * *", `minute step: "90"`},
		{"*/ * * * *", `minute step: ""`},
		{"5-1 * * * *", `minute: the range "5-1" runs backwards`},
		{"5/10 * * * *", `minute: the step in "5/10" needs`},
		{"1,,2 * * * *", `minute: ""`},
		{"-5 * * * *", `minute: ""`},
		{"+5 * * * *", `minute: "+5"`},
		{"1-2-3 * * * *", `minute: "2-3"`},
		{"99999999999999999999 * * * *", "minute: "},
	} {
		if _, err := parseCron(c.expr); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want %q", c.expr, err, c.want)
		}
	}
}

// ANCHOR: cron_random

// randomField returns the text of a field and, worked out separately, the values it stands for.
func randomField(r *rand.Rand, lo, hi int) (string, map[int]bool) {
	first := lo + r.IntN(hi-lo+1)
	last := first + r.IntN(hi-first+1)
	step := 1 + r.IntN(hi)
	var text string
	switch r.IntN(5) {
	case 0:
		text, first, last, step = "*", lo, hi, 1
	case 1:
		text, first, last = fmt.Sprintf("*/%d", step), lo, hi
	case 2:
		text, last = fmt.Sprint(first), first
	case 3:
		text, step = fmt.Sprintf("%d-%d", first, last), 1
	case 4:
		text = fmt.Sprintf("%d-%d/%d", first, last, step)
	}
	values := map[int]bool{}
	for v := first; v <= last; v += step {
		values[v] = true
	}
	if r.IntN(3) == 0 { // a list
		more, moreValues := randomField(r, lo, hi)
		text += "," + more
		for v := range moreValues {
			values[v] = true
		}
	}
	return text, values
}

// The fast search must agree with one too simple to be wrong: try every minute of 60 days.
func TestCronAgainstSlowSearch(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2)) // a fixed seed: a failure can be repeated
	for range 200 {
		minuteText, minutes := randomField(r, 0, 59)
		hourText, hours := randomField(r, 0, 23)
		dayText, days := randomField(r, 1, 31)
		monthText, months := randomField(r, 1, 12)
		weekdayText, weekdays := randomField(r, 0, 7)
		expr := strings.Join([]string{minuteText, hourText, dayText, monthText, weekdayText}, " ")
		either := dayText[0] != '*' && weekdayText[0] != '*'

		c, err := parseCron(expr)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		start := time.Date(2026, 1, 1, 0, 0, r.IntN(4*365*86400), 0, time.UTC)
		end := start.AddDate(0, 0, 60)
		got, ok := c.next(start)
		for m := start.Truncate(time.Minute).Add(time.Minute); m.Before(end); m = m.Add(time.Minute) {
			if !minutes[m.Minute()] || !hours[m.Hour()] || !months[int(m.Month())] {
				continue
			}
			day := days[m.Day()]
			weekday := weekdays[int(m.Weekday())] || m.Weekday() == time.Sunday && weekdays[7]
			if day && weekday || either && (day || weekday) {
				if !ok || !got.Equal(m) {
					t.Fatalf("%s after %s: got %s %t, want %s", expr, start, got, ok, m)
				}
				got, ok = c.next(m) // and on to the one after it
			}
		}
		if ok && got.Before(end) {
			t.Fatalf("%s: got %s, which the slow search doesn't have", expr, got)
		}
	}
}

// ANCHOR_END: cron_random

// Schedules come from clients. Whatever they send, parsing may refuse it but not crash, and neither may next.
func FuzzCron(f *testing.F) {
	for _, s := range []string{"", "* * * * *", "*/15 1-5 1,15 * 7", "5-1 / - , *", "0 0 30 2 *"} {
		f.Add(s)
	}
	r := rand.New(rand.NewPCG(3, 4))
	for range 500 { // plain `go test` runs these, without -fuzz
		junk := make([]byte, r.IntN(20))
		for i := range junk {
			junk[i] = "0123456789*/-,  \tx\xff"[r.IntN(19)]
		}
		f.Add(string(junk))
	}
	after := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, s string) {
		c, err := parseCron(s)
		if err != nil {
			return
		}
		if next, ok := c.next(after); ok && !next.After(after) {
			t.Errorf("%q: %s is not after %s", s, next, after)
		}
	})
}
