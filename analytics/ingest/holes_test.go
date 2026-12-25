package main

import (
	"cmp"
	"math/rand"
	"slices"
	"testing"
)

// slowRanges finds the holes the obvious way: sort what's there, and look for neighbours that don't know each other.
func slowRanges(there map[int64]row) []hole {
	accounts := map[[16]byte][]row{}
	for _, r := range there {
		accounts[r.Account] = append(accounts[r.Account], r)
	}
	type span struct {
		from, to int64
		always   bool
	}
	var all []span
	for _, rows := range accounts {
		slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.Entry, b.Entry) })
		before := row{}
		for _, r := range rows {
			if r.Previous != before.Entry {
				all = append(all, span{before.Time - 15e6, r.Time + 15e6, before.Entry == 0})
			}
			before = r
		}
	}
	// Join two that overlap until there are none.
	out := []hole{}
	for _, s := range all {
		h := hole{From: &s.from, To: s.to, Count: 1}
		if s.always {
			h.From = nil
		}
		for again := true; again; {
			again = false
			for i, o := range out {
				if (o.From == nil || *o.From <= h.To) && (h.From == nil || *h.From <= o.To) {
					if o.From == nil || h.From != nil && *o.From < *h.From {
						h.From = o.From
					}
					h.To, h.Count = max(h.To, o.To), h.Count+o.Count
					out = slices.Delete(out, i, i+1)
					again = true
					break
				}
			}
		}
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b hole) int { return cmp.Compare(a.To, b.To) })
	return out
}

func sameHoles(a, b []hole) bool {
	return slices.EqualFunc(a, b, func(a, b hole) bool {
		return a.To == b.To && a.Count == b.Count && (a.From == nil) == (b.From == nil) && (a.From == nil || *a.From == *b.From)
	})
}

func TestHolesAgainstASet(t *testing.T) {
	split := 0
	for seed := range int64(3000) {
		rng := rand.New(rand.NewSource(seed))
		var rows []row
		last := map[int]int64{}
		for i := range 5 + rng.Intn(60) {
			a, entry := rng.Intn(4), int64(3*i+1+rng.Intn(3))
			// Up to 5 seconds out of order, as in the ledger. Far apart, so that some ranges overlap and others don't.
			at := noon + int64(i)*[]int64{1e6, 20e6, 100e6}[seed%3] + rng.Int63n(5e6)
			rows = append(rows, row{Time: at, Entry: entry, Previous: last[a], Amount: 1, Account: id(a)})
			last[a] = entry
		}
		s, there := &seen{}, map[int64]row{}
		take := func(r row) {
			_, repeat := there[r.Entry]
			before := len(s.holes[r.Account])
			if s.take(r) == repeat {
				t.Fatalf("seed %d: entry %d was counted: %v, and was there already: %v", seed, r.Entry, !repeat, repeat)
			}
			if there[r.Entry] = r; len(s.holes[r.Account]) > before && before > 0 {
				split++
			}
			if got, want := s.ranges(), slowRanges(there); !sameHoles(got, want) {
				t.Fatalf("seed %d, after entry %d: holes are %+v, and should be %+v", seed, r.Entry, got, want)
			}
		}
		// In order, with losses and with small swaps.
		for i := range rows {
			if j := i + rng.Intn(3); rng.Intn(4) == 0 && j < len(rows) {
				rows[i], rows[j] = rows[j], rows[i]
			}
			if rng.Intn(3) > 0 {
				take(rows[i])
			}
		}
		// Later, some or all of them once more, in any order, with restarts in between.
		for _, i := range rng.Perm(len(rows)) {
			if rng.Intn(10) == 0 {
				var files []row
				for _, r := range there {
					files = append(files, r) // in the random order of a map
				}
				s = &seen{}
				s.load(files)
				if s.twice != 0 {
					t.Fatalf("seed %d: %d entries twice in files without any", seed, s.twice)
				}
			}
			if seed%2 == 0 || rng.Intn(2) == 0 {
				take(rows[i])
			}
		}
		if seed%2 == 0 && len(s.holes) > 0 {
			t.Fatalf("seed %d: everything is there, and holes are left: %v", seed, s.holes)
		}
	}
	if split < 1000 {
		t.Errorf("a hole was split only %d times", split)
	}
}
