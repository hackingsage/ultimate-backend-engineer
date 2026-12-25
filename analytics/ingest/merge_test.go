package main

import (
	"math/rand"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestPick(t *testing.T) {
	var files []fileInfo
	put := func(n int, day string, level, rows int) {
		for range n {
			files = append(files, fileInfo{Name: string(rune('a' + len(files))), Day: day, Level: level, Rows: rows})
		}
	}
	put(7, "2026-12-24", 0, 1)
	put(7, "2026-12-25", 0, 1)
	put(7, "2026-12-24", 1, 1)
	put(1, "2026-12-24", 0, maxMerged/mergeFiles+1) // too large to be one of eight
	if got := pick(files); got != nil {
		t.Fatalf("picked %v", got)
	}
	put(2, "2026-12-24", 1, maxMerged/mergeFiles)
	got := pick(files)
	if want := append(slices.Clone(files[14:21]), files[22]); !slices.Equal(got, want) {
		t.Fatalf("picked %v, not the eight oldest of level 1", got)
	}
}

// TestMergeSteps adds many small files of three days, and counts how often each row is written.
func TestMergeSteps(t *testing.T) {
	const adds = 600
	c := newCrashFS(1)
	s := open(t, c, "d")
	written := map[int64]int{} // by entry
	names := map[string]bool{}
	for n := int64(1); n <= adds; n++ {
		mustPut(t, s, n, n)
		written[n]++
		for {
			before := s.now().Files
			ok, err := s.mergeOnce()
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			after := s.now().Files
			merged := after[len(after)-1]
			if len(after) != len(before)-7 || names[merged.Name] {
				t.Fatalf("%d files became %d, the new one is %s", len(before), len(after), merged.Name)
			}
			names[merged.Name] = true
			rows, err := readNamed(c, "d", merged)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if written[r.Entry]++; written[r.Entry] != merged.Level+1 {
					t.Fatalf("entry %d is on level %d, but was written %d times", r.Entry, merged.Level, written[r.Entry])
				}
			}
		}
	}
	mustHave(t, s, adds)
	// 200 files for each of three days, and 200 is 310 in the base 8: at most 3+1+0 files are left of each, on three levels.
	files := s.now().Files
	if len(files) != 3*4 {
		t.Fatalf("%d files are left: %v", len(files), files)
	}
}

// TestAddWhileMerging stops a merge while it reads, and again while it writes. Adding must go on, and tidying must leave the unfinished file alone.
func TestAddWhileMerging(t *testing.T) {
	c := newCrashFS(1)
	var mu sync.Mutex
	at := map[string]chan bool{} // where the merge stops
	stopped, giveUp := make(chan bool), make(chan bool)
	s := open(t, hookFS{c, func(name string, flag int) {
		mu.Lock()
		wait := at[name]
		delete(at, name)
		mu.Unlock()
		if wait != nil {
			select {
			case stopped <- true:
			case <-giveUp:
			}
			select {
			case <-wait:
			case <-giveUp:
			}
		}
	}}, "d")
	last := int64(0)
	for range 8 {
		mustPut(t, s, last+1, last+1)
		last += 3 // all of one day; the entries between come later
	}
	reading, writing := make(chan bool), make(chan bool)
	t.Cleanup(func() { close(giveUp) }) // before close, which waits for the merge
	mu.Lock()
	at["3.col"], at["19.col.tmp"] = reading, writing // the merge takes its number after ten more files
	mu.Unlock()
	merge := make(chan error, 1)
	go func() {
		ok, err := s.mergeOnce()
		if err == nil && !ok {
			err = os.ErrInvalid
		}
		merge <- err
	}()
	for _, step := range []chan bool{reading, writing} {
		<-stopped
		done := make(chan bool)
		go func() {
			defer close(done)
			for range 10 {
				if err := s.add(events(last+1, last+1), func(*manifest) {}); err != nil {
					t.Error(err)
				}
				last++
			}
			mustPublishAndTidy(t, s)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("add waits for the merge")
		}
		close(step)
	}
	if err := <-merge; err != nil {
		t.Fatal(err)
	}
	seen := map[int64]int{}
	if err := s.each(func(rows []row) {
		for _, r := range rows {
			seen[r.Entry]++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 28 {
		t.Fatalf("%d different entries, not 28", len(seen))
	}
	for entry, n := range seen {
		if n != 1 {
			t.Errorf("entry %d is there %d times", entry, n)
		}
	}
}

func mustPublishAndTidy(t *testing.T, s *store) {
	if err := s.publish(1); err != nil {
		t.Error(err)
	}
	if err := s.tidy(time.Now().Add(2 * time.Minute)); err != nil {
		t.Error(err)
	}
}

// TestAllAtOnce does everything at the same time on real files, for the race detector. A reader does what Python does: it takes
// the newest manifest, and reads its files.
func TestAllAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := open(t, osFS{}, dir)
	stop := make(chan bool)
	var wg sync.WaitGroup
	loop := func(f func() error) {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := f(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	merges := 0
	loop(func() error {
		ok, err := s.mergeOnce()
		if ok {
			merges++
		}
		return err
	})
	loop(func() error { return s.tidy(time.Now()) }) // nothing is a minute old, but old manifests go
	loop(func() error {
		_, err := saved(&store{fs: osFS{}, dir: dir, current: s.now()})
		return err
	})
	rng := rand.New(rand.NewSource(1))
	last := int64(0)
	for range 150 {
		next := last + 1 + rng.Int63n(20)
		mustPut(t, s, last+1, next)
		if err := s.publish(next); err != nil {
			t.Fatal(err)
		}
		last = next
	}
	close(stop)
	wg.Wait()
	mustHave(t, s, last)
	if merges == 0 {
		t.Error("nothing was merged")
	}
	s.close()
	mustHave(t, open(t, osFS{}, dir), last)
}
