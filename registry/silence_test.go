package main

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

// world is a leader with its list, and a clock that only the test moves.
type world struct {
	t     *testing.T
	l     *list
	s     silence
	now   time.Time
	index uint64
	dead  map[string]bool // copies whose reports don't arrive
	look  func() []change // what decides: silence, unless a test has another rule
	log   []string        // "31 removed c0"
	lost  bool            // nothing that's proposed is applied
}

var noon = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// newWorld is a second old: the leader has taken its first look, and all copies count as heard at 1.
// It has one service, x, with n copies: c0, c1, ...
func newWorld(t *testing.T, n int) *world {
	w := &world{t: t, l: newList(), now: noon, dead: map[string]bool{}}
	w.look = func() []change { return w.s.look(w.l, w.now) }
	for i := range n {
		w.apply(register("x", fmt.Sprintf("c%d", i), fmt.Sprintf("http://h%d", i)))
	}
	w.run(1)
	return w
}

func (w *world) apply(c change) {
	w.index++
	if err := w.l.apply(w.index, c); err != nil {
		w.t.Fatalf("%+v: %v", c, err)
	}
}

// second returns how many seconds have gone by.
func (w *world) second() int { return int(w.now.Sub(noon) / time.Second) }

// run lets time go by. Each copy reports every 5 seconds: c0 at 0, 5, 10, c1 at 1, 6, 11, and so on. The leader looks each second.
func (w *world) run(seconds int) {
	for range seconds {
		w.now = w.now.Add(time.Second)
		copies, _ := w.l.service("x")
		for _, c := range copies {
			var number int
			fmt.Sscanf(c.ID, "c%d", &number)
			if !w.dead[c.ID] && w.second()%5 == number%5 {
				w.s.heard("x", c.ID, w.now)
			}
		}
		for _, c := range w.look() {
			w.log = append(w.log, fmt.Sprintf("%d %s %s", w.second(), c.Kind, c.ID))
			if !w.lost {
				w.apply(c)
			}
		}
	}
}

func (w *world) kill(numbers ...int) {
	for _, n := range numbers {
		w.dead[fmt.Sprintf("c%d", n)] = true
	}
}

func (w *world) want(ok, unsure int) {
	w.t.Helper()
	count := map[string]int{}
	copies, _ := w.l.service("x")
	for _, c := range copies {
		count[c.State]++
	}
	if count[stateOK] != ok || count[stateUnsure] != unsure {
		w.t.Fatalf("after %d s: %d ok and %d unsure, want %d and %d. What happened: %q", w.second(), count[stateOK], count[stateUnsure], ok, unsure, w.log)
	}
}

func (w *world) wantLog(want ...string) {
	w.t.Helper()
	if !slices.Equal(w.log, want) {
		w.t.Fatalf("what happened: %q, want %q", w.log, want)
	}
}

func TestSilenceOneOfSixDies(t *testing.T) {
	w := newWorld(t, 6)
	w.run(19)
	w.kill(0) // last heard at 20
	w.run(60)
	w.wantLog("35 unsure c0", "50 removed c0")
	w.want(5, 0)
}

// ANCHOR: all_silent

func TestSilenceAllSixAtOnce(t *testing.T) {
	w := newWorld(t, 6)
	w.run(19)
	w.kill(0, 1, 2, 3, 4, 5) // the network fails. They were last heard at 16, 17, 18, 19 and 20
	w.run(3600)
	w.want(0, 6)
}

// ANCHOR_END: all_silent

// ANCHOR: rule_a

// Rule A: whoever was silent for 15 seconds goes. The network of the registry fails, and takes all healthy programs off the list.
func TestRuleAEmptiesTheList(t *testing.T) {
	w := newWorld(t, 6)
	w.look = func() []change { return ruleA(w, false) }
	w.run(20)
	w.want(6, 0)
	w.kill(0, 1, 2, 3, 4, 5)
	w.run(20)
	w.want(0, 0)
}

// Being suspicious isn't enough, if it's done in one step: the first one is one of six, the next is one of five, ...
func TestOneStepLeavesTwo(t *testing.T) {
	w := newWorld(t, 6)
	w.look = func() []change { return ruleA(w, true) }
	w.kill(0, 1, 2, 3, 4, 5)
	for i := range 6 { // so that they fall silent a second apart
		w.s.heard("x", fmt.Sprintf("c%d", i), noon.Add(time.Duration(i)*time.Second))
	}
	w.run(3600)
	w.want(2, 0)
}

func ruleA(w *world, unlessHalf bool) []change {
	copies, _ := w.l.service("x")
	var silent []change
	for _, c := range copies {
		if w.now.Sub(w.s.copy("x", c.ID, w.now).last) >= 15*time.Second {
			silent = append(silent, change{Kind: "off", Service: "x", ID: c.ID})
		}
	}
	if unlessHalf && 2*len(silent) >= len(copies) {
		return nil
	}
	return silent
}

// ANCHOR_END: rule_a

// ANCHOR: healing

func TestSilenceHealing(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0, 1, 2, 3, 4, 5)
	w.run(100)
	w.want(0, 6)
	for i := range 5 { // one after the other, 7 seconds apart. From the fourth on, the rest is a minority
		delete(w.dead, fmt.Sprintf("c%d", i))
		w.run(7)
		if copies, _ := w.l.service("x"); len(copies) != 6 {
			t.Fatalf("%d copies left. What happened: %q", len(copies), w.log)
		}
	}
	w.want(5, 1)
	w.run(15) // c5 didn't come back
	w.want(5, 0)
}

// ANCHOR_END: healing

// Two of six were removed when the network failed for the others too. They register again, and that makes the others a minority.
func TestSilenceHealingByRegistering(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0, 1)
	w.run(40)
	w.want(4, 0)
	w.kill(2, 3)
	w.run(60)
	w.want(2, 2)
	for i := range 2 {
		delete(w.dead, fmt.Sprintf("c%d", i))
		c := register("x", fmt.Sprintf("c%d", i), fmt.Sprintf("http://h%d", i))
		w.apply(c)
		w.s.heard("x", c.ID, w.now)
	}
	w.run(10)
	w.want(4, 2)
	delete(w.dead, "c2")
	delete(w.dead, "c3")
	w.run(60)
	w.want(6, 0)
}

func TestSilenceHalfOrMoreStays(t *testing.T) {
	for _, c := range []struct{ copies, dead int }{{1, 1}, {2, 1}, {2, 2}, {4, 2}, {5, 3}, {6, 3}} {
		w := newWorld(t, c.copies)
		for i := range c.dead {
			w.kill(i)
		}
		w.run(1000)
		w.want(c.copies-c.dead, c.dead)
	}
	for _, c := range []struct{ copies, dead int }{{3, 1}, {5, 2}, {6, 2}} { // all of them at once
		w := newWorld(t, c.copies)
		for i := range c.dead {
			w.kill(i)
		}
		w.run(1000)
		w.want(c.copies-c.dead, 0)
	}
}

func TestSilenceBack(t *testing.T) {
	w := newWorld(t, 1)
	w.kill(0)
	w.run(17)
	delete(w.dead, "c0")
	w.run(30)
	w.wantLog("16 unsure c0", "20 back c0")
}

func TestSilenceNewLeader(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0)
	w.run(28)
	w.want(5, 1)
	w.s.begin(w.now)
	w.run(30)
	w.want(5, 1) // it isn't ok either: nobody has heard it
	w.run(1)
	w.want(5, 0)
	w.wantLog("16 unsure c0", "60 removed c0")
}

func TestSilenceLeaderWasAsleep(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0)
	w.run(29)
	w.now = w.now.Add(100 * time.Second)
	w.s.heard("x", "c1", w.now) // some reports may come in before the first look
	w.run(29)
	w.want(5, 1)
	w.run(2)
	w.want(5, 0)
}

func TestSilenceProposalsNotApplied(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0)
	w.lost = true
	w.run(26)
	w.wantLog("16 unsure c0", "21 unsure c0", "26 unsure c0")
	w.lost = false
	w.run(20)
	w.wantLog("16 unsure c0", "21 unsure c0", "26 unsure c0", "31 unsure c0", "32 removed c0")
}

// The proposal is applied late, after the copy has reported again.
func TestSilenceProposalAppliedLate(t *testing.T) {
	w := newWorld(t, 6)
	w.kill(0)
	w.lost = true
	w.run(16)
	delete(w.dead, "c0")
	w.run(10)
	w.lost = false
	w.apply(change{Kind: "unsure", Service: "x", ID: "c0"})
	w.run(1)
	w.wantLog("16 unsure c0", "28 back c0")
}

func TestSilenceForgetsWhoIsGone(t *testing.T) {
	w := newWorld(t, 3)
	w.run(5)
	w.s.heard("nobody", "z", w.now)
	for i := range 3 {
		w.apply(change{Kind: "off", Service: "x", ID: fmt.Sprintf("c%d", i)})
	}
	w.run(1)
	if len(w.s.services) != 0 {
		t.Fatalf("still in memory: %v", w.s.services)
	}
}

// slowSilence keeps everything that ever happened, and works out each answer from the start.
type slowSilence struct {
	looked time.Time
	events []event
}

type event struct {
	at          time.Time
	service, id string
	what        string // new, report, or the kind of a proposal
}

func (s *slowSilence) heard(service, id string, now time.Time) {
	if len(s.of(service, id)) == 0 {
		s.events = append(s.events, event{now, service, id, "new"})
	}
	s.events = append(s.events, event{now, service, id, "report"})
}

func (s *slowSilence) of(service, id string) (events []event) {
	for _, e := range s.events {
		if e.service == service && e.id == id {
			events = append(events, e)
		}
	}
	return events
}

// quiet returns how long a copy hasn't been heard.
func (s *slowSilence) quiet(service, id string, now time.Time) time.Duration {
	var last time.Time
	for _, e := range s.of(service, id) {
		if e.what == "new" || e.what == "report" {
			last = e.at
		}
	}
	return now.Sub(last)
}

// cameBack says whether a copy of the service came back, or was new, within the last 15 seconds.
func (s *slowSilence) cameBack(service string, now time.Time) bool {
	last := map[string]time.Time{}
	for _, e := range s.events {
		if e.service != service || e.what != "new" && e.what != "report" {
			continue
		}
		if (e.what == "new" || e.at.Sub(last[e.id]) >= 15*time.Second) && now.Sub(e.at) < 15*time.Second {
			return true
		}
		last[e.id] = e.at
	}
	return false
}

func (s *slowSilence) look(l *list, now time.Time) (changes []change) {
	if now.Sub(s.looked) > 2*time.Second {
		s.events = nil
	}
	s.looked = now
	for i, e := range s.events {
		if l.Services[e.service].find(e.id) < 0 && !strings.HasSuffix(e.id, " gone") {
			s.events[i].id += " gone" // if it registers again, it's new. But that it came back still counts
		}
	}
	names := slices.Sorted(maps.Keys(l.Services))
	for _, name := range names {
		for _, c := range l.Services[name].Copies {
			if len(s.of(name, c.ID)) == 0 {
				s.events = append(s.events, event{now, name, c.ID, "new"})
			}
		}
	}
	for _, name := range names {
		copies := l.Services[name].Copies
		silent := 0
		for _, c := range copies {
			if s.quiet(name, c.ID, now) >= 15*time.Second {
				silent++
			}
		}
		for _, c := range copies {
			events := s.of(name, c.ID)
			quiet := s.quiet(name, c.ID, now)
			reported := slices.ContainsFunc(events, func(e event) bool { return e.what == "report" })
			kind := ""
			if c.State == stateOK && quiet >= 15*time.Second {
				kind = "unsure"
			}
			if c.State == stateUnsure && quiet < 15*time.Second && reported {
				kind = "back"
			}
			if c.State == stateUnsure && quiet >= 30*time.Second && float64(silent) < float64(len(copies))/2 && !s.cameBack(name, now) {
				kind = "removed"
			}
			var asked event
			for _, e := range events {
				if e.what != "new" && e.what != "report" {
					asked = e
				}
			}
			if kind == "" || kind == asked.what && now.Sub(asked.at) < 5*time.Second {
				continue
			}
			s.events = append(s.events, event{now, name, c.ID, kind})
			changes = append(changes, change{Kind: kind, Service: name, ID: c.ID})
		}
	}
	return changes
}

func TestSilenceAgainstSlow(t *testing.T) {
	count := map[string]int{}
	for seed := range int64(50) {
		rng := rand.New(rand.NewSource(seed))
		l, now, index := newList(), noon, uint64(0)
		var fast silence
		var slow slowSilence
		var waiting []change // proposed, and not applied yet
		silentUntil := map[string]time.Time{}
		apply := func(c change) {
			index++
			l.apply(index, c)
		}
		for range 400 {
			now = now.Add(time.Second + time.Duration(rng.Intn(100)-50)*time.Millisecond)
			if rng.Intn(150) == 0 {
				now = now.Add(time.Duration(rng.Intn(5000)) * time.Millisecond) // the leader was asleep
			}
			if rng.Intn(300) == 0 { // a new leader
				fast.begin(now)
				slow = slowSilence{looked: now}
			}
			for _, name := range []string{"x", "y"} {
				if rng.Intn(60) == 0 { // some of the network fails
					for i := range 7 {
						if rng.Intn(3) > 0 {
							silentUntil[fmt.Sprint(name, i)] = now.Add(time.Duration(rng.Intn(60)) * time.Second)
						}
					}
				}
				for i := range 7 {
					id := fmt.Sprintf("c%d", i)
					switch {
					case now.Before(silentUntil[fmt.Sprint(name, i)]) || rng.Intn(5) > 0:
						continue
					case l.Services[name].find(id) >= 0 && rng.Intn(100) == 0:
						apply(change{Kind: "off", Service: name, ID: id})
						continue
					case l.Services[name].find(id) < 0:
						if rng.Intn(5) > 0 {
							continue
						}
						apply(register(name, id, "http://"+id))
						if rng.Intn(2) == 0 { // look must cope with a copy that it hasn't heard
							continue
						}
					}
					fast.heard(name, id, now)
					slow.heard(name, id, now)
				}
			}
			got, want := fast.look(l, now), slow.look(l, now)
			if !slices.Equal(got, want) {
				t.Fatalf("seed %d, after %v:\n%v, want\n%v", seed, now.Sub(noon), got, want)
			}
			for _, c := range got {
				count[c.Kind]++
				if rng.Intn(10) > 0 { // the others are lost
					waiting = append(waiting, c)
				}
			}
			for len(waiting) > 0 && rng.Intn(4) > 0 {
				apply(waiting[0])
				waiting = waiting[1:]
			}
		}
	}
	t.Log(count)
	for _, kind := range []string{"unsure", "back", "removed"} {
		if count[kind] < 100 {
			t.Errorf("only %d times %s: this test doesn't test much", count[kind], kind)
		}
	}
}
