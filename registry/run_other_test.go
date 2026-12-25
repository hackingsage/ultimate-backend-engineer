//go:build !windows

package main

import (
	"syscall"
	"testing"
	"time"
)

// TestRunSIGTERM: first off the list, then time for the news to get around, and only then the program hears of it.
func TestRunSIGTERM(t *testing.T) {
	f := &fakeRegistry{}
	r := startRun(t, []string{serveFake(t, f)}, func(s *runSettings) { s.spread = time.Second })
	eventually(t, "the registration", isListed(f))
	r.signals <- syscall.SIGTERM
	eventually(t, "the sign-off", func() bool { return f.count("DELETE") == 1 })
	time.Sleep(300 * time.Millisecond)
	if _, err := r.ask("/env"); err != nil {
		t.Error("the program was stopped before the news could get around:", err)
	}
	r.wantCode(128+int(syscall.SIGTERM), 5*time.Second) // the small test program doesn't handle it
	if len(f.list()) != 0 {
		t.Errorf("%v", f.events)
	}
}

// TestRunSIGTERMRegistryAway: without a registry, there's no news to wait for.
func TestRunSIGTERMRegistryAway(t *testing.T) {
	r := startRun(t, []string{freeAddr(t)}, func(s *runSettings) { s.spread = time.Minute })
	r.signals <- syscall.SIGTERM
	r.wantCode(128+int(syscall.SIGTERM), 5*time.Second)
}
