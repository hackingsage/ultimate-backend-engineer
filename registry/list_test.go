package main

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func register(service, id, url string) change {
	return change{Kind: "register", Service: service, ID: id, URL: url}
}

// must applies a change that has to work, and checks the service's version after it.
func apply(t *testing.T, l *list, index uint64, c change, version uint64) {
	t.Helper()
	if err := l.apply(index, c); err != nil {
		t.Fatalf("%+v: %v", c, err)
	}
	if _, v := l.service(c.Service); v != version {
		t.Fatalf("%+v: version %d, want %d", c, v, version)
	}
}

func wantCopies(t *testing.T, l *list, service string, want ...copyOf) {
	t.Helper()
	if got, _ := l.service(service); !slices.Equal(got, want) {
		t.Fatalf("%s has %v, want %v", service, got, want)
	}
}

func TestListLifeOfACopy(t *testing.T) {
	l := newList()
	if copies, version := l.service("ledger"); len(copies) != 0 || version != 0 {
		t.Fatalf("a name that never existed: %v, version %d", copies, version)
	}
	of := func(kind string) change { return change{Kind: kind, Service: "ledger", ID: "a"} }
	apply(t, l, 5, register("ledger", "a", "http://h:1"), 5)
	apply(t, l, 6, register("ledger", "a", "http://h:1"), 5) // the same again
	apply(t, l, 7, of("back"), 5)
	apply(t, l, 8, of("removed"), 5) // it's ok, so it must have come back
	wantCopies(t, l, "ledger", copyOf{"a", "http://h:1", stateOK})
	apply(t, l, 9, of("unsure"), 9)
	apply(t, l, 10, of("unsure"), 9)
	apply(t, l, 11, register("ledger", "a", "http://h:1"), 9)
	wantCopies(t, l, "ledger", copyOf{"a", "http://h:1", stateUnsure})
	apply(t, l, 12, of("back"), 12)
	wantCopies(t, l, "ledger", copyOf{"a", "http://h:1", stateOK})
	apply(t, l, 13, of("unsure"), 13)
	apply(t, l, 14, of("removed"), 14)
	wantCopies(t, l, "ledger") // and the version stays 14
	apply(t, l, 15, register("ledger", "a", "http://h:1"), 15)
	apply(t, l, 16, of("off"), 16)
	wantCopies(t, l, "ledger")
}

func TestListRestartedProgramReplacesItself(t *testing.T) {
	l := newList()
	apply(t, l, 1, register("ledger", "a", "http://h:1"), 1)
	apply(t, l, 2, register("ledger", "b", "http://h:2"), 2)
	apply(t, l, 3, register("web", "c", "http://h:1"), 3) // another service's copies stay out of it
	apply(t, l, 4, change{Kind: "unsure", Service: "ledger", ID: "a"}, 4)
	apply(t, l, 5, register("ledger", "d", "http://h:1"), 5)
	wantCopies(t, l, "ledger", copyOf{"d", "http://h:1", stateOK}, copyOf{"b", "http://h:2", stateOK})
	wantCopies(t, l, "web", copyOf{"c", "http://h:1", stateOK})
}

func TestListNonsenseChangesNothing(t *testing.T) {
	l := newList()
	apply(t, l, 1, register("ledger", "a", "http://h:1"), 1)
	before := l.dump()
	for _, c := range []change{
		{},
		{Kind: "explode", Service: "ledger", ID: "a"},
		{Kind: "cluster"},
		register("ledger", "a", "http://h:2"), // the id belongs to another URL
		register("Ledger", "b", "http://h:2"),
		register("ledger", "", "http://h:2"),
		register("ledger", "b", "ftp://h:2"),
	} {
		if err := l.apply(9, c); err == nil {
			t.Errorf("%+v was accepted", c)
		}
	}
	for _, kind := range []string{"off", "unsure", "back", "removed"} {
		for _, c := range []change{{Kind: kind}, {Kind: kind, Service: "ledger", ID: "z"}, {Kind: kind, Service: "nobody", ID: "a"}} {
			if err := l.apply(9, c); !errors.Is(err, errNotListed) {
				t.Errorf("%+v: %v", c, err)
			}
		}
	}
	if !bytes.Equal(before, l.dump()) {
		t.Errorf("the list was %s and is %s", before, l.dump())
	}
}

func TestListCluster(t *testing.T) {
	l := newList()
	for i, id := range []string{"first", "second"} {
		if err := l.apply(uint64(i+1), change{Kind: "cluster", ID: id}); err != nil || l.Cluster != "first" {
			t.Fatalf("cluster %q, %v", l.Cluster, err)
		}
	}
}

func TestListServiceIsACopy(t *testing.T) {
	l := newList()
	apply(t, l, 1, register("ledger", "a", "http://h:1"), 1)
	kept, _ := l.service("ledger")
	apply(t, l, 2, change{Kind: "unsure", Service: "ledger", ID: "a"}, 2)
	if kept[0].State != stateOK {
		t.Fatal("a list that somebody is reading was changed")
	}
}

func TestListFullOfCopies(t *testing.T) {
	l := newList()
	url := func(i int) string { return fmt.Sprintf("http://h%d:80", i) }
	for i := range maxCopies {
		c := register(fmt.Sprintf("s%d", i%100), fmt.Sprintf("c%d", i), url(i))
		apply(t, l, uint64(i+1), c, uint64(i+1))
	}
	before := l.dump()
	extra := register("s0", "extra", "http://extra")
	if err := l.apply(20_000, extra); err != errFull || !bytes.Equal(before, l.dump()) {
		t.Fatalf("one copy too many: %v", err)
	}
	apply(t, l, 20_001, register("s0", "c0", url(0)), 9_901)     // it's on the list already
	apply(t, l, 20_002, register("s0", "c0new", url(0)), 20_002) // it takes the old one's place
	apply(t, l, 20_003, change{Kind: "off", Service: "s1", ID: "c1"}, 20_003)
	apply(t, l, 20_004, extra, 20_004)
}

func TestListFullOfNames(t *testing.T) {
	l := newList()
	name := func(i int) string { return fmt.Sprintf("s%d", i) }
	for i := range maxNames {
		apply(t, l, uint64(i+1), register(name(i), "a", "http://h"), uint64(i+1))
	}
	if err := l.apply(2000, register("extra", "a", "http://h")); err != errFull {
		t.Fatalf("one name too many: %v", err)
	}
	apply(t, l, 2001, change{Kind: "off", Service: name(7), ID: "a"}, 2001)
	apply(t, l, 2002, change{Kind: "off", Service: name(3), ID: "a"}, 2002)

	apply(t, l, 2003, register("extra", "a", "http://h"), 2003)
	if _, known := l.Services[name(7)]; known || len(l.Services) != maxNames {
		t.Fatalf("%d names, and the one that was empty the longest is there: %v", len(l.Services), known)
	}
	// Whoever saw s7 with a copy has version 8. They must hear that it's gone.
	if copies, version := l.service(name(7)); len(copies) != 0 || version != 2001 {
		t.Fatalf("a forgotten name: %v, version %d", copies, version)
	}
	apply(t, l, 2004, register(name(3), "b", "http://h"), 2004) // a known name needs no room
	if err := l.apply(2005, register(name(7), "a", "http://h")); err != errFull {
		t.Fatalf("full again: %v", err)
	}
}

// Two nodes go through the same random log. One of them is replaced by its own snapshot again and again.
func TestListSameOnAllNodes(t *testing.T) {
	kinds := []string{"register", "register", "register", "off", "unsure", "back", "removed", "cluster", "nonsense"}
	for seed := range int64(20) {
		rng := rand.New(rand.NewSource(seed))
		a, b := newList(), newList()
		for index := uint64(1); index <= 400; index++ {
			c := change{Kind: kinds[rng.Intn(len(kinds))], Service: fmt.Sprintf("s%d", rng.Intn(6)), ID: fmt.Sprintf("c%d", rng.Intn(8)), URL: fmt.Sprintf("http://h:%d", 1+rng.Intn(5))}
			old, oldVersion := a.service(c.Service)
			checked := a.check(c)
			errA, errB := a.apply(index, c), b.apply(index, c)
			if fmt.Sprint(errA) != fmt.Sprint(errB) || fmt.Sprint(errA) != fmt.Sprint(checked) {
				t.Fatalf("seed %d, entry %d: %v, %v and before it %v", seed, index, errA, errB, checked)
			}
			now, version := a.service(c.Service)
			if want := map[bool]uint64{true: oldVersion, false: index}[slices.Equal(old, now)]; version != want {
				t.Fatalf("seed %d, entry %d, %+v: from %v to %v, version %d, want %d", seed, index, c, old, now, version, want)
			}
			if rng.Intn(20) == 0 {
				var err error
				if b, err = loadList(b.dump()); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(a.dump(), b.dump()) {
				t.Fatalf("seed %d, entry %d:\n%s\n%s", seed, index, a.dump(), b.dump())
			}
		}
	}
}

func TestListDumpAndLoad(t *testing.T) {
	l := newList()
	l.apply(1, change{Kind: "cluster", ID: "xyz"})
	for i := range 20 {
		apply(t, l, uint64(i+2), register(fmt.Sprintf("s%d", i), "a", "http://h"), uint64(i+2))
	}
	apply(t, l, 30, change{Kind: "unsure", Service: "s1", ID: "a"}, 30)
	apply(t, l, 31, change{Kind: "off", Service: "s2", ID: "a"}, 31)
	l.Forgotten = 1
	loaded, err := loadList(l.dump())
	if err != nil || !reflect.DeepEqual(l, loaded) {
		t.Fatalf("%v\n%+v\n%+v", err, l, loaded)
	}
	for range 20 {
		if !bytes.Equal(l.dump(), loaded.dump()) {
			t.Fatal("equal lists give different bytes")
		}
	}
	for _, bad := range []string{"", "{", "[]", "null", `{"services":null}`, `{"services":{"a":3}}`} {
		if _, err := loadList([]byte(bad)); err == nil {
			t.Errorf("%q was loaded", bad)
		}
	}
}

func TestListCheckNameAndURL(t *testing.T) {
	for name, good := range map[string]bool{
		"ledger": true, "a": true, "a-1": true, strings.Repeat("a", 63): true,
		"": false, strings.Repeat("a", 64): false, "Ledger": false, "a.b": false, "a/b": false, "a\n": false, "ä": false,
	} {
		if err := checkName(name); (err == nil) != good {
			t.Errorf("name %q: %v", name, err)
		}
	}
	for url, good := range map[string]bool{
		"http://127.0.0.1:8081": true, "https://ledger.example.com": true, "http://ledger_1:80": true, "http://[::1]:8081": true,
		"http://h:65535": true,
		"":               false, "h:80": false, "ftp://h": false, "//h": false, "http://": false, "http://:80": false, "http://h:": false,
		"http://h/": false, "http://h/a": false, "http://h?a=b": false, "http://h?": false, "http://h#a": false, "http://u:p@h": false, "http://u@h": false,
		"http://h:0": false, "http://h:65536": false, "http://h:80a": false, "http://a b": false, "http://h\n": false,
		"http://[::1": false, "http://[1.2.3.4]": false, "http://[:::]": false, "http://[]": false, "http://" + strings.Repeat("a", 254): false,
	} {
		if err := checkURL(url); (err == nil) != good {
			t.Errorf("URL %q: %v", url, err)
		}
	}
}
