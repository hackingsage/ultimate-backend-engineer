package main

import (
	"cmp"
	"math"
	"slices"
)

// margin: entries aren't quite in the order of their times. A transfer can begin first and get the account's lock second, but a
// request to the ledger takes at most 10 seconds.
const margin = 15e6 // microseconds

// ANCHOR: seen

// seen knows for each account which entries we have: all up to the last one, except those in its holes.
//
// shortcut: it's worked out from all files when ingest starts, and stays in memory. Save it next to the manifest once
// starting takes too long, or the accounts don't fit.
type seen struct {
	last  map[[16]byte]entryAt
	holes map[[16]byte][]gap // only accounts that have some
	twice int                // entries that load found more than once. There must be none
}

type entryAt struct{ entry, time int64 }

// gap is a hole in one account: the entries after one that we have, up to and including until, which we've only heard of.
type gap struct {
	after entryAt // entry 0: the account's beginning
	until int64
	to    int64 // when the next entry that we have happened
}

// ANCHOR_END: seen

// load takes what's in the files, in any order: a hole that opens because a later file came first is closed by the earlier one.
func (s *seen) load(rows []row) {
	for _, r := range rows {
		if !s.take(r) {
			s.twice++
		}
	}
}

// ANCHOR: take

// take says whether an event counts, and remembers it. It's false for a repeat.
func (s *seen) take(r row) bool {
	if s.last == nil {
		s.last, s.holes = map[[16]byte]entryAt{}, map[[16]byte][]gap{}
	}
	last, holes := s.last[r.Account], s.holes[r.Account] // entry 0 if we've never seen the account
	if r.Entry > last.entry {
		if r.Previous > last.entry {
			s.holes[r.Account] = append(holes, gap{last, r.Previous, r.Time})
		}
		s.last[r.Account] = entryAt{r.Entry, r.Time}
		return true
	}
	i := slices.IndexFunc(holes, func(g gap) bool { return g.after.entry < r.Entry && r.Entry <= g.until })
	if i < 0 {
		return false
	}
	// The event names its previous one, so what's between those two doesn't exist. Up to two smaller holes are left.
	g := holes[i]
	var left []gap
	if r.Previous > g.after.entry {
		left = append(left, gap{g.after, r.Previous, r.Time})
	}
	if r.Entry < g.until {
		left = append(left, gap{entryAt{r.Entry, r.Time}, g.until, g.to})
	}
	if holes = slices.Replace(holes, i, i+1, left...); len(holes) == 0 {
		delete(s.holes, r.Account)
	} else {
		s.holes[r.Account] = holes
	}
	return true
}

// ANCHOR_END: take

// ranges returns the times in which something may be missing, with overlapping ones joined.
//
// shortcut: it sorts all holes for every batch. Fine for thousands. After a loss that concerns millions of accounts, keep the
// ranges and change only what changed.
func (s *seen) ranges() []hole {
	out := []hole{}
	for _, gaps := range s.holes {
		// ANCHOR: reach
		for _, g := range gaps {
			h := hole{To: g.to + margin, Count: 1}
			if g.after.entry > 0 {
				from := g.after.time - margin
				h.From = &from
			}
			out = append(out, h)
		}
		// ANCHOR_END: reach
	}
	start := func(h hole) int64 {
		if h.From == nil {
			return math.MinInt64
		}
		return *h.From
	}
	slices.SortFunc(out, func(a, b hole) int { return cmp.Compare(start(a), start(b)) })
	joined := out[:0]
	for _, h := range out {
		if n := len(joined); n > 0 && start(h) <= joined[n-1].To {
			joined[n-1].To = max(joined[n-1].To, h.To)
			joined[n-1].Count += h.Count
		} else {
			joined = append(joined, h)
		}
	}
	return joined
}
