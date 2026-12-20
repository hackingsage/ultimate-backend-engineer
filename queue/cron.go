package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cron is a parsed expression such as "0 9 * * 1-5". In each field, bit n is set if the value n matches.
type cron struct {
	minute, hour, day, month, weekday uint64
	eitherDay                         bool // a day matches if day or weekday does, instead of both
}

func parseCron(s string) (cron, error) {
	f := strings.Fields(s)
	if len(f) != 5 {
		return cron{}, fmt.Errorf("a schedule has 5 fields (minute, hour, day of month, month, weekday), got %d", len(f))
	}
	var c cron
	for i, field := range []struct {
		name   string
		lo, hi int
		mask   *uint64
	}{
		{"minute", 0, 59, &c.minute},
		{"hour", 0, 23, &c.hour},
		{"day of month", 1, 31, &c.day},
		{"month", 1, 12, &c.month},
		{"weekday", 0, 7, &c.weekday},
	} {
		var err error
		if *field.mask, err = parseField(field.name, f[i], field.lo, field.hi); err != nil {
			return cron{}, err
		}
	}
	c.weekday |= c.weekday >> 7 // 7 is Sunday too, and Go calls Sunday 0
	// An old rule that every cron follows: "0 0 13 * 5" means every 13th and every Friday, not only Friday the 13th.
	c.eitherDay = f[2][0] != '*' && f[4][0] != '*'
	return c, nil
}

// ANCHOR: cron_field

// parseField turns a field such as "1-5,10-30/10" into a mask.
func parseField(name, s string, lo, hi int) (uint64, error) {
	var mask uint64
	for part := range strings.SplitSeq(s, ",") {
		span, stepText, hasStep := strings.Cut(part, "/")
		first, last, step := lo, hi, 1
		var err error
		if span != "*" {
			from, to, isRange := strings.Cut(span, "-")
			if first, err = parseNumber(name, from, lo, hi); err != nil {
				return 0, err
			}
			last = first
			if isRange {
				if last, err = parseNumber(name, to, lo, hi); err != nil {
					return 0, err
				}
			} else if hasStep {
				return 0, fmt.Errorf("%s: the step in %.20q needs * or a range before it, as in */5 or 10-30/5", name, part)
			}
			if first > last {
				return 0, fmt.Errorf("%s: the range %.20q runs backwards", name, span)
			}
		}
		if hasStep {
			// Refusing large steps catches "*/90", which looks like every 90 minutes but would run every hour.
			if step, err = parseNumber(name+" step", stepText, 1, hi); err != nil {
				return 0, err
			}
		}
		for v := first; v <= last; v += step {
			mask |= 1 << v
		}
	}
	return mask, nil
}

func parseNumber(name, s string, lo, hi int) (int, error) {
	n, err := strconv.ParseUint(s, 10, 8) // unlike Atoi, it refuses a sign
	if err != nil || int(n) < lo || int(n) > hi {
		return 0, fmt.Errorf("%s: %.20q is not a number from %d to %d", name, s, lo, hi)
	}
	return int(n), nil
}

// ANCHOR_END: cron_field

// ANCHOR: cron_next

// next returns the first matching minute after the given time, in UTC. It gives up after 5 years, because
// some expressions never match: "0 0 30 2 *" waits for the 30th of February.
func (c cron) next(after time.Time) (time.Time, bool) {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute)
	for end := t.AddDate(5, 0, 0); t.Before(end); {
		// Where a part doesn't match, jump to the start of the next one. time.Date turns the 32nd into the 1st.
		switch {
		case !has(c.month, int(t.Month())):
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !c.matchesDay(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
		case !has(c.hour, t.Hour()):
			t = t.Truncate(time.Hour).Add(time.Hour)
		case !has(c.minute, t.Minute()):
			t = t.Add(time.Minute)
		default:
			return t, true
		}
	}
	return time.Time{}, false
}

func (c cron) matchesDay(t time.Time) bool {
	day, weekday := has(c.day, t.Day()), has(c.weekday, int(t.Weekday()))
	if c.eitherDay {
		return day || weekday
	}
	return day && weekday
}

func has(mask uint64, n int) bool { return mask&(1<<n) != 0 }

// ANCHOR_END: cron_next
