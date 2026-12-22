package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var tiny = retention{MaxAge: time.Hour, MaxBytes: 1 << 30, SegmentBytes: 300}

func open(t *testing.T, fs fsys, limits retention) *partition {
	t.Helper()
	p, err := openPartition(fs, "p", limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.close() })
	return p
}

// fill appends n records, one per append, and returns their values.
func fill(t *testing.T, p *partition, n int) []string {
	t.Helper()
	var values []string
	for i := range n {
		v := fmt.Sprintf("value %d", i)
		if _, err := p.append(context.Background(), []record{{Key: []byte("k"), Value: []byte(v)}}); err != nil {
			t.Fatal(err)
		}
		values = append(values, v)
	}
	return values
}

// readAll reads from offset to the end, a few records at a time.
func readAll(t *testing.T, p *partition, offset int64) []record {
	t.Helper()
	var all []record
	for {
		recs, err := p.read(offset, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) == 0 {
			return all
		}
		for _, r := range recs {
			if r.Offset != offset {
				t.Fatalf("read offset %d where %d belongs", r.Offset, offset)
			}
			offset++
		}
		all = append(all, recs...)
	}
}

func TestAppendAndRead(t *testing.T) {
	fs := newCrashFS(1)
	p := open(t, fs, tiny)
	first, err := p.append(context.Background(), []record{{Value: []byte("a")}, {Value: []byte("b")}})
	if err != nil || first != 0 {
		t.Fatalf("first %d, %v", first, err)
	}
	values := append([]string{"a", "b"}, fill(t, p, 50)...)
	if p.next() != 52 || p.oldest() != 0 {
		t.Fatalf("oldest %d, next %d", p.oldest(), p.next())
	}
	if names, _ := fs.ReadDir("p"); len(names) < 5 {
		t.Fatalf("50 records of 300-byte segments made only these files: %v", names)
	}
	check := func(p *partition) {
		for from := range int64(52) { // from every offset, so that every index entry is used
			recs := readAll(t, p, from)
			if len(recs) != 52-int(from) || string(recs[0].Value) != values[from] {
				t.Fatalf("from %d: %d records, the first %q", from, len(recs), recs[0].Value)
			}
		}
		if recs, err := p.read(52, 100); len(recs) != 0 || err != nil {
			t.Fatalf("beyond the end: %v, %v", recs, err)
		}
		if recs, _ := p.read(10, 1); len(recs) != 1 {
			t.Fatalf("a small maxBytes gave %d records, not one", len(recs))
		}
	}
	check(p)
	p.close()
	check(open(t, fs, tiny)) // the index is rebuilt from the log
}

func TestTooLarge(t *testing.T) {
	p := open(t, newCrashFS(1), tiny)
	if _, err := p.append(context.Background(), []record{{Value: make([]byte, 1<<20+1)}}); !errors.Is(err, errTooLarge) {
		t.Fatal(err)
	}
	if _, err := p.append(context.Background(), []record{{Value: make([]byte, 1<<20)}}); err != nil {
		t.Fatal(err)
	}
}

func TestOnRealFiles(t *testing.T) {
	dir := t.TempDir()
	p, err := openPartition(osFS{}, dir, tiny)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, p, 20)
	p.close()
	p, err = openPartition(osFS{}, dir, retention{MaxAge: time.Hour, MaxBytes: 600, SegmentBytes: 300})
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	fill(t, p, 5)
	if n := len(readAll(t, p, 0)); n != 25 {
		t.Fatalf("read %d records", n)
	}
	if p.forget(time.Now()) == 0 || p.oldest() == 0 {
		t.Fatal("nothing was forgotten")
	}
}

// ANCHOR: test_group_commit
func TestOneSyncForManyAppends(t *testing.T) {
	p := open(t, newCrashFS(1), retention{MaxAge: time.Hour, MaxBytes: 1 << 30, SegmentBytes: 1 << 20})
	var syncs atomic.Int64
	p.sync = func(f file) error {
		syncs.Add(1)
		time.Sleep(2 * time.Millisecond) // as slow as a disk
		return f.Sync()
	}
	const n = 200
	var wg sync.WaitGroup
	firsts := make(chan int64, n)
	for range n {
		wg.Go(func() {
			first, err := p.append(context.Background(), []record{{Value: []byte("x")}, {Value: []byte("y")}})
			if err != nil {
				t.Error(err)
			}
			firsts <- first
		})
	}
	wg.Wait()
	close(firsts)
	seen := map[int64]bool{}
	for f := range firsts {
		if f%2 != 0 || seen[f] {
			t.Fatalf("a batch was split or two got offset %d", f)
		}
		seen[f] = true
	}
	if s := syncs.Load(); s > n/10 {
		t.Fatalf("%d appends took %d syncs", n, s)
	}
}

// ANCHOR_END: test_group_commit

// ANCHOR: test_readers_wait_for_sync
func TestReadersSeeOnlySyncedRecords(t *testing.T) {
	p := open(t, newCrashFS(1), tiny)
	syncing, release := make(chan bool), make(chan bool)
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo) // before close, even if the test fails
	p.sync = func(f file) error {
		syncing <- true
		<-release
		return f.Sync()
	}
	done := make(chan error)
	go func() {
		_, err := p.append(context.Background(), []record{{Value: []byte("not yet")}})
		done <- err
	}()
	<-syncing // written, not synced
	if recs, err := p.read(0, 100); len(recs) != 0 || err != nil || p.next() != 0 {
		t.Fatalf("a reader saw %d records before the sync, next %d, %v", len(recs), p.next(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if p.wait(ctx, 0) {
		t.Fatal("wait said yes before the sync")
	}
	letGo()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if recs, _ := p.read(0, 100); len(recs) != 1 {
		t.Fatalf("after the sync, %d records", len(recs))
	}
}

// ANCHOR_END: test_readers_wait_for_sync

func TestWait(t *testing.T) {
	p := open(t, newCrashFS(1), tiny)
	woke := make(chan bool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { woke <- p.wait(ctx, 0) }()
	time.Sleep(10 * time.Millisecond)
	fill(t, p, 1)
	if !<-woke {
		t.Fatal("wait didn't wake up for an append")
	}
	if !p.wait(context.Background(), 0) {
		t.Fatal("wait for something that's there")
	}
	ctx, cancel = context.WithCancel(context.Background())
	go func() { time.Sleep(10 * time.Millisecond); cancel() }()
	if p.wait(ctx, 1) {
		t.Fatal("wait said yes without anything new")
	}
}

func TestForget(t *testing.T) {
	fs := newCrashFS(1)
	p := open(t, fs, retention{MaxAge: time.Hour, MaxBytes: 1000, SegmentBytes: 300})
	fill(t, p, 40)
	segments := func() int { names, _ := fs.ReadDir("p"); return len(names) }
	before := segments()

	n := p.forget(time.Now())
	if n == 0 || segments() != before-n || p.oldest() == 0 {
		t.Fatalf("by size: forgot %d of %d, oldest %d", n, before, p.oldest())
	}
	var gone goneError
	if _, err := p.read(0, 100); !errors.As(err, &gone) || gone.Oldest != p.oldest() {
		t.Fatalf("reading what's gone: %v", err)
	}
	if recs := readAll(t, p, p.oldest()); int64(len(recs)) != 40-p.oldest() {
		t.Fatalf("%d records left from %d", len(recs), p.oldest())
	}

	if n := p.forget(time.Now().Add(2 * time.Hour)); n == 0 || segments() != 1 {
		t.Fatalf("by age: forgot %d, %d segments left", n, segments())
	}
	if p.next() != 40 {
		t.Fatalf("next %d after forgetting", p.next())
	}
	fill(t, p, 1)
	if p.forget(time.Now().Add(2 * time.Hour)); segments() != 1 {
		t.Fatal("the active segment was deleted")
	}
}

func TestDamageInAnEarlierSegmentIsRefused(t *testing.T) {
	fs := newCrashFS(1)
	p := open(t, fs, tiny)
	fill(t, p, 30)
	p.close()
	first := filepath.Join("p", fmt.Sprintf("%020d.log", 0))
	fs.corrupt(first, 100)
	_, err := openPartition(fs, "p", tiny)
	if !errors.Is(err, errDamaged) || !strings.Contains(err.Error(), "00000000000000000000.log") {
		t.Fatalf("got %v", err)
	}
	t.Log(err)
}

func TestDamageAtTheEndIsCut(t *testing.T) {
	fs := newCrashFS(1)
	p := open(t, fs, tiny)
	fill(t, p, 30)
	last := p.segments[len(p.segments)-1]
	if last.next-last.base < 3 {
		t.Fatalf("the last segment has only %d records", last.next-last.base)
	}
	p.close()
	// Damage the second record of the last segment: it and everything after it go.
	_, size, _ := readRecord(last.f, 0, last.size, last.base)
	fs.corrupt(last.name, int(size)+10)
	p = open(t, fs, tiny)
	if p.next() != last.base+1 || p.cut != last.size-size {
		t.Fatalf("next %d, cut %d bytes; want %d, %d", p.next(), p.cut, last.base+1, last.size-size)
	}
	first, err := p.append(context.Background(), []record{{Value: []byte("again")}})
	if err != nil || first != last.base+1 {
		t.Fatalf("first %d, %v", first, err)
	}
	if recs := readAll(t, p, 0); len(recs) != int(first)+1 || string(recs[first].Value) != "again" {
		t.Fatalf("%d records", len(recs))
	}
}

// ANCHOR: test_power_cuts
func TestPowerCuts(t *testing.T) {
	crashes := 0
	for seed := range int64(1000) {
		lost, n := powerCuts(t, seed, true)
		if lost > 0 {
			t.Fatalf("seed %d: %d confirmed records were lost", seed, lost)
		}
		crashes += n
	}
	t.Logf("%d power cuts", crashes)
}

// ANCHOR_END: test_power_cuts

// ANCHOR: test_version_c

// TestWithoutSyncConfirmedEventsAreLost shows version C, which is wrong on purpose: it confirms events
// without syncing them. A power cut then loses events that a producer was told are saved.
func TestWithoutSyncConfirmedEventsAreLost(t *testing.T) {
	lost := 0
	for seed := range int64(50) {
		l, _ := powerCuts(t, seed, false)
		lost += l
	}
	if lost == 0 {
		t.Fatal("without syncing, nothing confirmed was lost")
	}
	t.Logf("%d confirmed records lost in 50 runs", lost)
}

// ANCHOR_END: test_version_c

// powerCuts appends from several goroutines, forgets now and then, and cuts the power at a random moment,
// several times. After each reboot, it checks what's there. It fails the test for anything wrong
// except lost confirmed records, which it counts. It also returns how many power cuts there were.
func powerCuts(t *testing.T, seed int64, withSync bool) (lost, crashes int) {
	t.Helper()
	limits := retention{MaxAge: time.Hour, MaxBytes: 3000, SegmentBytes: 400}
	rng := rand.New(rand.NewSource(seed))
	fs := newCrashFS(seed)
	var mu sync.Mutex
	confirmed := map[int64]string{}
	tried := map[string]bool{}
	count := 0

	for round := range 5 {
		last := round == 4
		if !last {
			fs.cutAfter(1 + rng.Intn(150))
		}
		p, err := openPartition(fs, "p", limits)
		if errors.Is(err, errCrashed) { // the power went off while it repaired
			fs.crash()
			crashes++
			continue
		}
		if !withSync && errors.Is(err, errDamaged) { // without syncing, even earlier segments can be damaged
			return lost + len(confirmed), crashes
		}
		if err != nil {
			t.Fatalf("seed %d, round %d: %v", seed, round, err)
		}
		lost += checkAfterCrash(t, p, confirmed, tried)
		if !withSync {
			p.sync = func(file) error { return nil }
		}

		var wg sync.WaitGroup
		for g := range 3 {
			grng := rand.New(rand.NewSource(seed*100 + int64(round*10+g)))
			wg.Go(func() {
				for range 8 {
					batch := make([]record, 1+grng.Intn(5))
					mu.Lock()
					for i := range batch {
						count++
						v := fmt.Sprintf("%d %d/%d", count, i+1, len(batch))
						batch[i] = record{Key: []byte("k" + v), Value: []byte(v)}
						tried[v] = true
					}
					mu.Unlock()
					first, err := p.append(context.Background(), batch)
					if err != nil {
						return
					}
					mu.Lock()
					for i, r := range batch {
						confirmed[first+int64(i)] = string(r.Value)
					}
					mu.Unlock()
				}
			})
		}
		pause := time.Duration(rng.Intn(300)) * time.Microsecond
		wg.Go(func() {
			for range 3 {
				time.Sleep(pause)
				p.forget(time.Now())
			}
		})
		wg.Wait()

		if last {
			next := p.next()
			first, err := p.append(context.Background(), []record{{Value: []byte("after")}})
			if err != nil || first != next {
				t.Fatalf("seed %d: appending after the power cuts: first %d, next %d, %v", seed, first, next, err)
			}
			p.close()
			return lost, crashes
		}
		fs.crash()
		crashes++
		p.close()
	}
	return lost, crashes
}

// ANCHOR: check_after_crash
// checkAfterCrash checks a partition after a reboot: offsets without gaps, records whole and as they were
// sent, each at most once, and every confirmed one there. It returns how many confirmed ones are missing,
// and then forgets them, so that the next round starts from what's really there.
func checkAfterCrash(t *testing.T, p *partition, confirmed map[int64]string, tried map[string]bool) (lost int) {
	t.Helper()
	oldest := p.oldest()
	recs := readAll(t, p, oldest)
	if p.next() != oldest+int64(len(recs)) {
		t.Fatalf("records %d to %d, but next is %d", oldest, oldest+int64(len(recs)), p.next())
	}
	seen := map[string]bool{}
	there := map[int64]string{}
	for _, r := range recs {
		v := string(r.Value)
		if !tried[v] || string(r.Key) != "k"+v {
			t.Fatalf("offset %d holds %q, %q, which nobody sent", r.Offset, r.Key, v)
		}
		if seen[v] {
			t.Fatalf("%q is there twice", v)
		}
		seen[v] = true
		there[r.Offset] = v
	}
	for offset, v := range confirmed {
		if offset >= oldest && there[offset] != v {
			lost++
		}
	}
	clear(confirmed)
	for offset, v := range there {
		confirmed[offset] = v
	}
	return lost
}

// ANCHOR_END: check_after_crash

// The process dies between writing and syncing. The system still has the data in memory, so after a restart it reads back
// fine. If we served it now, a power cut a moment later could take it away again, after readers had acted on it, and new
// events would get its offsets. So whatever is served after a restart must survive a power cut.
func TestProcessCrashThenPowerCut(t *testing.T) {
	t.Parallel()
	for seed := range int64(200) {
		fs := newCrashFS(seed)
		p := open(t, fs, tiny)
		fill(t, p, 2)
		p.sync = func(file) error { return errors.New("the process dies before the sync") }
		p.append(context.Background(), []record{{Key: []byte("k"), Value: []byte("never confirmed")}})
		p.close()

		p = open(t, fs, tiny)
		served, _ := p.read(0, 1<<20)
		p.close()
		fs.crash()
		p = open(t, fs, tiny)
		if p.next() < int64(len(served)) {
			t.Fatalf("seed %d: %d records were served after the restart, and only %d survived the power cut", seed, len(served), p.next())
		}
		p.close()
	}
}
