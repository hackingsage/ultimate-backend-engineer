package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
)

// The list: who is where. Every node has one, and brings it up to date with the confirmed entries of the log.

const (
	maxNames  = 1000
	maxCopies = 10_000 // of all services together
)

var (
	errNotListed = errors.New("this copy isn't on the list")
	errFull      = errors.New("the list is full")
)

// ANCHOR: list

// list isn't safe for concurrent use. Its fields are exported only for dump.
type list struct {
	Cluster   string             `json:"cluster"`   // random, set by the first leader ever
	Forgotten uint64             `json:"forgotten"` // the newest version among the names that makeRoom has dropped
	Services  map[string]service `json:"services"`
}

type service struct {
	Version uint64   `json:"version"` // the number of the log entry that changed it last
	Copies  []copyOf `json:"copies"`
}

// ANCHOR_END: list

func newList() *list { return &list{Services: map[string]service{}} }

// ANCHOR: apply

// apply makes a confirmed change. All nodes must get the same list from the same log, whenever they read it. So there's no clock
// in here, nothing random, and nothing that depends on the order of a map. If it returns an error, nothing has changed, and all
// nodes get the same error.
func (l *list) apply(index uint64, c change) error {
	if err := l.check(c); err != nil {
		return err
	}
	if c.Kind == "cluster" {
		if l.Cluster == "" { // two leaders may both have tried to be the first
			l.Cluster = c.ID
		}
		return nil
	}
	s := l.Services[c.Service]
	at := s.find(c.ID)
	switch {
	case c.Kind == "register" && at < 0:
		l.makeRoom(c.Service)
		now := copyOf{ID: c.ID, URL: c.URL, State: stateOK}
		if old := s.findURL(c.URL); old >= 0 {
			s.Copies[old] = now // the program was restarted
		} else {
			s.Copies = append(s.Copies, now)
		}
	case c.Kind == "off":
		s.Copies = slices.Delete(s.Copies, at, at+1)
	case c.Kind == "removed" && s.Copies[at].State == stateUnsure: // if it's ok, it came back in the meantime
		s.Copies = slices.Delete(s.Copies, at, at+1)
	case c.Kind == "unsure" && s.Copies[at].State == stateOK:
		s.Copies[at].State = stateUnsure
	case c.Kind == "back" && s.Copies[at].State == stateUnsure:
		s.Copies[at].State = stateOK
	default:
		return nil // it's like that already, so there's no news and no new version
	}
	s.Version = index
	l.Services[c.Service] = s
	return nil
}

// ANCHOR_END: apply

// check says what is wrong with a change, without making it. The leader asks before it puts a change into the log, to spare us a
// useless entry. That answer can be out of date once the entry is confirmed, so apply asks again.
func (l *list) check(c change) error {
	switch c.Kind {
	case "register":
		return l.checkRegister(c)
	case "off", "unsure", "back", "removed":
		if l.Services[c.Service].find(c.ID) < 0 {
			return errNotListed
		}
		return nil
	case "cluster":
		return checkID(c.ID)
	}
	return fmt.Errorf("unknown kind of change %q", c.Kind)
}

func (l *list) checkRegister(c change) error {
	if err := errors.Join(checkName(c.Service), checkID(c.ID), checkURL(c.URL)); err != nil {
		return err
	}
	s, known := l.Services[c.Service]
	if at := s.find(c.ID); at >= 0 {
		if s.Copies[at].URL != c.URL {
			return errors.New("this id is on the list with another URL")
		}
		return nil
	}
	if s.findURL(c.URL) >= 0 {
		return nil // it takes the place of the old one
	}
	total := 0
	for _, other := range l.Services {
		total += len(other.Copies)
	}
	if total >= maxCopies || !known && len(l.Services) >= maxNames && l.oldestEmpty() == "" {
		return errFull
	}
	return nil
}

// ANCHOR: room

// makeRoom is called before a name gets a copy. A name whose last copy went stays, with its version: otherwise its version would
// fall back to 0, and whoever waits for a newer one wouldn't hear that the copies are gone. But then the list could fill up with names
// that nobody uses. So if there's no room for a new name, the one that has been empty the longest goes. Forgotten keeps its version.
func (l *list) makeRoom(name string) {
	if _, known := l.Services[name]; known || len(l.Services) < maxNames {
		return
	}
	empty := l.oldestEmpty()
	l.Forgotten = max(l.Forgotten, l.Services[empty].Version)
	delete(l.Services, empty)
}

// ANCHOR_END: room

func (l *list) oldestEmpty() string {
	oldest := ""
	for _, name := range slices.Sorted(maps.Keys(l.Services)) { // sorted, so that all nodes choose the same one
		s := l.Services[name]
		if len(s.Copies) == 0 && (oldest == "" || s.Version < l.Services[oldest].Version) {
			oldest = name
		}
	}
	return oldest
}

// service returns the copies, which the caller may keep, and the version. A name that isn't on the list may be one that we have
// forgotten, so it gets the version Forgotten: 0 as long as we never had to forget any.
func (l *list) service(name string) (copies []copyOf, version uint64) {
	s, known := l.Services[name]
	if !known {
		return nil, l.Forgotten
	}
	return slices.Clone(s.Copies), s.Version
}

// find returns the place of a copy, or -1.
//
// shortcut: it goes through all copies of the service, make it a map if one service has many thousands.
func (s service) find(id string) int {
	return slices.IndexFunc(s.Copies, func(c copyOf) bool { return c.ID == id })
}

func (s service) findURL(url string) int {
	return slices.IndexFunc(s.Copies, func(c copyOf) bool { return c.URL == url })
}

// ANCHOR: dump

// dump returns the whole list, for a snapshot. Equal lists give equal bytes, because encoding/json sorts the keys of a map.
func (l *list) dump() []byte {
	data, err := json.Marshal(l)
	if err != nil {
		panic(err) // strings and numbers always work
	}
	return data
}

func loadList(data []byte) (*list, error) {
	var l list
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("the list in the snapshot: %w", err)
	}
	if l.Services == nil {
		return nil, errors.New("the list in the snapshot has no services")
	}
	return &l, nil
}

// ANCHOR_END: dump

var (
	goodName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	goodID   = regexp.MustCompile(`^[A-Za-z0-9-]{1,63}$`)
	// The host is a name, an IPv4 address, or an IPv6 address in brackets.
	goodURL = regexp.MustCompile(`^https?://(?:[A-Za-z0-9._-]{1,253}|\[([0-9A-Fa-f:.]+)\])(?::([0-9]{1,5}))?$`)
)

func checkName(name string) error {
	if !goodName.MatchString(name) {
		return errors.New("a service's name has 1 to 63 characters, of a-z, 0-9 and -")
	}
	return nil
}

func checkID(id string) error {
	if !goodID.MatchString(id) {
		return errors.New("an id has 1 to 63 characters, of a-z, A-Z, 0-9 and -")
	}
	return nil
}

// ANCHOR: check_url

// checkURL doesn't use url.Parse. What that accepts has changed between versions of Go, and apply needs all nodes to agree, also
// while they're being updated one by one.
func checkURL(url string) error {
	parts := goodURL.FindStringSubmatch(url)
	if parts == nil {
		return errors.New("a URL looks like http://host:port, without a path, a query or a password")
	}
	if ip := parts[1]; ip != "" {
		if a, err := netip.ParseAddr(ip); err != nil || !a.Is6() {
			return errors.New("the URL has a wrong IPv6 address")
		}
	}
	if port := parts[2]; port != "" {
		if n, _ := strconv.Atoi(port); n < 1 || n > 65535 {
			return errors.New("the URL's port must be 1 to 65535")
		}
	}
	return nil
}

// ANCHOR_END: check_url
