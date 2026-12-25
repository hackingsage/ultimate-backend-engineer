package main

import (
	"maps"
	"slices"
	"time"
)

// ANCHOR: silence_times
const (
	unsureAfter = 15 * time.Second // longer than the 5 seconds between two reports, see lookAt
	removeAfter = 30 * time.Second
	restFor     = 15 * time.Second // nothing is removed for so long after a copy came back
	asleepAfter = 2 * time.Second  // between two looks, which should be a second apart
	askAgain    = 5 * time.Second  // a proposal that still hasn't been applied is probably lost
)

// ANCHOR_END: silence_times

// ANCHOR: silence_types

// silence knows when each copy was last heard. Only the leader uses it, and only in memory. It proposes changes, and sees in the
// list whether they were made. Not safe for concurrent use. The zero value works.
type silence struct {
	looked   time.Time
	services map[string]*heardService
}

type heardService struct {
	returned time.Time // when a copy last came back after a silence, or was new
	copies   map[string]*heardCopy
}

type heardCopy struct {
	last     time.Time // the last report, or when we began to listen
	reported bool      // false: we've only begun to listen
	asked    string    // the kind of our last proposal for it
	askedAt  time.Time
}

// ANCHOR_END: silence_types

// begin starts afresh: for a new leader, which doesn't know who was heard before, and for one that was asleep, which
// heard nobody only because of that. The next look then counts every copy as heard just now.
func (s *silence) begin(now time.Time) {
	s.looked, s.services = now, nil
}

// ANCHOR: heard

// heard is called for each report, and when a copy registers.
func (s *silence) heard(service, id string, now time.Time) {
	c := s.copy(service, id, now)
	if now.Sub(c.last) >= unsureAfter {
		s.services[service].returned = now
	}
	c.last, c.reported = now, true
}

// copy returns what we know about a copy. One that's new to us counts as heard just now, and as one that came back: a copy that was
// removed in a network failure registers again, and those that are still silent could suddenly be a minority.
func (s *silence) copy(service, id string, now time.Time) *heardCopy {
	if s.services == nil {
		s.services = map[string]*heardService{}
	}
	h := s.services[service]
	if h == nil {
		h = &heardService{copies: map[string]*heardCopy{}}
		s.services[service] = h
	}
	c := h.copies[id]
	if c == nil {
		c = &heardCopy{last: now}
		h.copies[id] = c
		h.returned = now
	}
	return c
}

// ANCHOR_END: heard

// ANCHOR: look

// look returns the changes that the leader should propose now. It's called every second.
func (s *silence) look(l *list, now time.Time) []change {
	if now.Sub(s.looked) > asleepAfter {
		s.begin(now)
	}
	s.looked = now
	s.forget(l)
	var changes []change
	for _, name := range slices.Sorted(maps.Keys(l.Services)) {
		if copies := l.Services[name].Copies; len(copies) > 0 {
			changes = append(changes, s.lookAt(name, copies, now)...)
		}
	}
	return changes
}

// ANCHOR: look_at

// lookAt decides about one service. It counts all silent copies before it decides about any. When a network fails, the copies fall
// silent one after the other, within the 5 seconds between two reports. Each is counted after 15 seconds, but the first one is
// decided about only after 30. By then, all of them are counted.
func (s *silence) lookAt(name string, copies []copyOf, now time.Time) []change {
	silent := 0
	for _, c := range copies {
		if now.Sub(s.copy(name, c.ID, now).last) >= unsureAfter {
			silent++
		}
	}
	h := s.services[name]
	mayRemove := 2*silent < len(copies) && now.Sub(h.returned) >= restFor

	var changes []change
	for _, c := range copies {
		known := h.copies[c.ID]
		quiet := now.Sub(known.last)
		kind := ""
		switch {
		case c.State == stateOK && quiet >= unsureAfter:
			kind = "unsure"
		case c.State == stateUnsure && quiet < unsureAfter && known.reported:
			kind = "back"
		case c.State == stateUnsure && quiet >= removeAfter && mayRemove:
			kind = "removed"
		default:
			continue
		}
		if kind == known.asked && now.Sub(known.askedAt) < askAgain {
			continue // it's on its way
		}
		known.asked, known.askedAt = kind, now
		changes = append(changes, change{Kind: kind, Service: name, ID: c.ID})
	}
	return changes
}

// ANCHOR_END: look_at

// ANCHOR_END: look

// forget drops what we know about copies that aren't on the list any more.
func (s *silence) forget(l *list) {
	for name, h := range s.services {
		listed := map[string]bool{}
		for _, c := range l.Services[name].Copies {
			listed[c.ID] = true
		}
		maps.DeleteFunc(h.copies, func(id string, _ *heardCopy) bool { return !listed[id] })
		if len(h.copies) == 0 {
			delete(s.services, name)
		}
	}
}
