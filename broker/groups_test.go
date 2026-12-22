package main

import (
	"bytes"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// groupTestFS is a file system in memory where a power cut loses what wasn't synced: written bytes until Sync,
// and new names until SyncDir. Tests can make it fail at its n-th change, as if the power went out right then.
type groupTestFS struct {
	mu          sync.Mutex
	names       map[string]*groupTestInode // path → contents, as the program sees it now
	syncedNames map[string]*groupTestInode // as they'd be after a power cut
	changes     int                        // writes, syncs, renames, creations and removals so far
	failAt      int                        // the change at which the power goes out; 0 for never
	dead        bool
}

type groupTestInode struct{ data, synced []byte }

type groupTestFile struct {
	fs  *groupTestFS
	ino *groupTestInode
}

var errGroupTestPowerCut = errors.New("power cut")

func newGroupTestFS() *groupTestFS {
	return &groupTestFS{names: map[string]*groupTestInode{}, syncedNames: map[string]*groupTestInode{}}
}

// change counts one change, and refuses it if the power is out, or goes out now.
func (f *groupTestFS) change() error {
	if f.dead {
		return errGroupTestPowerCut
	}
	f.changes++
	if f.failAt > 0 && f.changes >= f.failAt {
		f.dead = true
		return errGroupTestPowerCut
	}
	return nil
}

// powerCut throws away what wasn't synced. keepNames keeps unsynced names anyway, and data is "lose" (keep only what
// was synced), "keep" (keep what was written) or "half" (keep the first half of a file that wasn't synced).
func (f *groupTestFS) powerCut(keepNames bool, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !keepNames {
		f.names = maps.Clone(f.syncedNames)
	}
	for _, ino := range f.names {
		switch {
		case data == "lose":
			ino.data = slices.Clone(ino.synced)
		case data == "half" && !bytes.Equal(ino.data, ino.synced):
			ino.data = ino.data[:len(ino.data)/2]
		}
		ino.synced = slices.Clone(ino.data)
	}
	f.syncedNames = maps.Clone(f.names)
	f.dead, f.failAt = false, 0
}

func (f *groupTestFS) OpenFile(name string, flag int) (file, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return nil, errGroupTestPowerCut
	}
	ino := f.names[name]
	if ino == nil {
		if flag&os.O_CREATE == 0 {
			return nil, iofs.ErrNotExist
		}
		if err := f.change(); err != nil {
			return nil, err
		}
		ino = &groupTestInode{}
		f.names[name] = ino
	}
	if flag&os.O_TRUNC != 0 {
		if err := f.change(); err != nil {
			return nil, err
		}
		ino.data = nil
	}
	return &groupTestFile{f, ino}, nil
}

func (f *groupTestFS) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.change(); err != nil {
		return err
	}
	if f.names[name] == nil {
		return iofs.ErrNotExist
	}
	delete(f.names, name)
	return nil
}

func (f *groupTestFS) Rename(from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.change(); err != nil {
		return err
	}
	if f.names[from] == nil {
		return iofs.ErrNotExist
	}
	f.names[to] = f.names[from]
	delete(f.names, from)
	return nil
}

func (f *groupTestFS) SyncDir(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.change(); err != nil {
		return err
	}
	for n := range f.syncedNames {
		if filepath.Dir(n) == filepath.Clean(dir) {
			delete(f.syncedNames, n)
		}
	}
	for n, ino := range f.names {
		if filepath.Dir(n) == filepath.Clean(dir) {
			f.syncedNames[n] = ino
		}
	}
	return nil
}

func (f *groupTestFS) ReadDir(dir string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return nil, errGroupTestPowerCut
	}
	var names []string
	for n := range f.names {
		if filepath.Dir(n) == filepath.Clean(dir) {
			names = append(names, filepath.Base(n))
		}
	}
	slices.Sort(names)
	return names, nil
}

func (f *groupTestFS) MkdirAll(dir string) error { return nil }

func (h *groupTestFile) Write(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.change(); err != nil {
		return 0, err
	}
	h.ino.data = append(h.ino.data, p...)
	return len(p), nil
}

func (h *groupTestFile) Sync() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.change(); err != nil {
		return err
	}
	h.ino.synced = slices.Clone(h.ino.data)
	return nil
}

func (h *groupTestFile) ReadAt(p []byte, off int64) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if off >= int64(len(h.ino.data)) {
		return 0, errors.New("EOF")
	}
	n := copy(p, h.ino.data[off:])
	if n < len(p) {
		return n, errors.New("EOF")
	}
	return n, nil
}

func (h *groupTestFile) Truncate(size int64) error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.fs.change(); err != nil {
		return err
	}
	h.ino.data = h.ino.data[:size]
	return nil
}

func (h *groupTestFile) Size() (int64, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	return int64(len(h.ino.data)), nil
}

func (h *groupTestFile) Close() error { return nil }

// The tests.

var (
	t0      = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	timeout = 10 * time.Second
	topics  = map[string]int{"ledger": 3, "audit": 2}
)

func openTestGroups(t *testing.T, fs fsys) *groups {
	t.Helper()
	g, err := openGroups(fs, "groups", timeout)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func mustJoin(t *testing.T, g *groups, member string, now time.Time) assignment {
	t.Helper()
	a, err := g.join("readers", member, topics, now)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestGroupJoinLeaveRejoin(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	a := mustJoin(t, g, "a", t0)
	if a.Generation != 1 || len(a.Partitions["ledger"]) != 3 || len(a.Partitions["audit"]) != 2 {
		t.Fatalf("alone, a should get everything at generation 1: %+v", a)
	}
	b := mustJoin(t, g, "b", t0)
	if b.Generation != 2 {
		t.Fatalf("a new member should raise the generation: %+v", b)
	}
	again := mustJoin(t, g, "b", t0.Add(time.Second))
	if again.Generation != 2 || fmt.Sprint(again.Partitions) != fmt.Sprint(b.Partitions) {
		t.Fatalf("rejoining should change nothing: %+v, then %+v", b, again)
	}
	if err := g.heartbeat("readers", "a", 1, t0); !errors.Is(err, errRejoin) {
		t.Fatalf("a's generation is old, its heartbeat should say rejoin: %v", err)
	}
	if err := g.heartbeat("readers", "b", 2, t0); err != nil {
		t.Fatal(err)
	}
	if err := g.leave("readers", "b", t0); err != nil {
		t.Fatal(err)
	}
	if err := g.heartbeat("readers", "b", 2, t0); !errors.Is(err, errRejoin) {
		t.Fatalf("b left: %v", err)
	}
	a = mustJoin(t, g, "a", t0)
	if a.Generation != 3 || len(a.Partitions["ledger"]) != 3 {
		t.Fatalf("after b left, a should have everything at generation 3: %+v", a)
	}
}

func TestGroupDifferentTopicsRefused(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	mustJoin(t, g, "a", t0)
	if _, err := g.join("readers", "b", map[string]int{"ledger": 3}, t0); err == nil {
		t.Fatal("b asked for other topics than a, and was let in")
	}
	if _, err := g.join("../x", "b", topics, t0); err == nil {
		t.Fatal("a group name that isn't a safe file name was accepted")
	}
}

func TestGroupExpiry(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	mustJoin(t, g, "a", t0)
	b := mustJoin(t, g, "b", t0)
	if err := g.heartbeat("readers", "b", b.Generation, t0.Add(timeout)); err != nil {
		t.Fatalf("b isn't late yet: %v", err)
	}
	// a has been silent for longer than the timeout. b hears that it must rejoin, and then gets everything.
	err := g.heartbeat("readers", "b", b.Generation, t0.Add(timeout+time.Millisecond))
	if !errors.Is(err, errRejoin) {
		t.Fatalf("a expired, so the generation should have gone up: %v", err)
	}
	b = mustJoin(t, g, "b", t0.Add(timeout+time.Millisecond))
	if b.Generation != 3 || len(b.Partitions["ledger"]) != 3 || len(b.Partitions["audit"]) != 2 {
		t.Fatalf("b should own everything: %+v", b)
	}
}

// ANCHOR: frozen
func TestGroupFrozenMemberCantCommit(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	a := mustJoin(t, g, "a", t0)
	work := map[string]map[int]int64{"ledger": {0: 10, 1: 10, 2: 10}, "audit": {0: 10, 1: 10}}
	if err := g.commit("readers", "a", a.Generation, work); err != nil {
		t.Fatal(err)
	}
	// a freezes. b joins and takes over some of its partitions.
	b := mustJoin(t, g, "b", t0.Add(time.Second))
	if err := g.commit("readers", "a", a.Generation, work); !errors.Is(err, errRejoin) {
		t.Fatalf("a's commit after the rebalance: %v", err)
	}
	// a stays frozen until it expires. b takes everything and commits; a wakes up, and must not overwrite that.
	if err := g.heartbeat("readers", "b", b.Generation, t0.Add(timeout)); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(timeout + 2*time.Second)
	if err := g.heartbeat("readers", "b", b.Generation, later); !errors.Is(err, errRejoin) {
		t.Fatalf("a expired: %v", err)
	}
	b = mustJoin(t, g, "b", later)
	done := map[string]map[int]int64{"ledger": {0: 20, 1: 20, 2: 20}, "audit": {0: 20, 1: 20}}
	if err := g.commit("readers", "b", b.Generation, done); err != nil {
		t.Fatal(err)
	}
	for _, gen := range []int64{a.Generation, b.Generation} {
		if err := g.commit("readers", "a", gen, work); !errors.Is(err, errRejoin) {
			t.Fatalf("a woke up and committed at generation %d: %v", gen, err)
		}
	}
	if p := g.progress("readers"); p["ledger"][0] != 20 || p["audit"][1] != 20 {
		t.Fatalf("b's progress was overwritten: %v", p)
	}
}

// ANCHOR_END: frozen

func TestGroupCommitOnlyOwnPartitions(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	mustJoin(t, g, "a", t0)
	b := mustJoin(t, g, "b", t0)
	a := mustJoin(t, g, "a", t0)
	for topic, n := range topics {
		for p := range n {
			want := slices.Contains(a.Partitions[topic], p)
			err := g.commit("readers", "a", a.Generation, map[string]map[int]int64{topic: {p: 1}})
			if want && err != nil || !want && err == nil {
				t.Errorf("a commits %s/%d, which it owns: %v; error: %v", topic, p, want, err)
			}
		}
	}
	if err := g.commit("readers", "b", b.Generation, map[string]map[int]int64{"other": {0: 1}}); err == nil {
		t.Error("a commit for a topic that the group doesn't read was accepted")
	}
	if err := g.commit("readers", "a", a.Generation, map[string]map[int]int64{"ledger": {a.Partitions["ledger"][0]: -1}}); err == nil {
		t.Error("a negative offset was accepted")
	}
}

// TestGroupOwners makes random members come, go and fall silent, and checks after every step that each partition
// has exactly one owner, and that the generation went up exactly when the members changed.
func TestGroupOwners(t *testing.T) {
	for seed := range int64(500) {
		rnd := rand.New(rand.NewSource(seed))
		g := openTestGroups(t, newGroupTestFS())
		now := t0
		before, gen := "", int64(0)
		for range 100 {
			m := fmt.Sprint("m", rnd.Intn(6))
			switch rnd.Intn(4) {
			case 0:
				mustJoin(t, g, m, now)
			case 1:
				if err := g.leave("readers", m, now); err != nil {
					t.Fatal(err)
				}
			case 2:
				g.heartbeat("readers", m, gen, now)
			case 3:
				now = now.Add(time.Duration(rnd.Int63n(int64(timeout))))
			}
			g.heartbeat("readers", "nobody", 0, now) // checks for silent members
			gr := g.groups["readers"]
			if gr == nil {
				continue
			}
			members := slices.Sorted(maps.Keys(gr.members))
			if fmt.Sprint(members) != before && gr.Generation <= gen || fmt.Sprint(members) == before && gr.Generation != gen {
				t.Fatalf("seed %d: members %v → %v, generation %d → %d", seed, before, members, gen, gr.Generation)
			}
			before, gen = fmt.Sprint(members), gr.Generation
			owners := map[string]int{}
			for _, member := range members {
				a, err := g.join("readers", member, topics, now) // a known member: changes nothing but its heartbeat
				if err != nil || a.Generation != gen {
					t.Fatalf("seed %d: %v %+v", seed, err, a)
				}
				for topic, ps := range a.Partitions {
					for _, p := range ps {
						owners[fmt.Sprint(topic, "/", p)]++
					}
				}
			}
			if len(members) > 0 && (len(owners) != 5 || slices.Max(slices.Collect(maps.Values(owners))) != 1) {
				t.Fatalf("seed %d: members %v, owners %v", seed, members, owners)
			}
		}
	}
}

func TestGroupProgressSurvivesRestart(t *testing.T) {
	fs := newGroupTestFS()
	g := openTestGroups(t, fs)
	a := mustJoin(t, g, "a", t0)
	if err := g.commit("readers", "a", a.Generation, map[string]map[int]int64{"ledger": {2: 42}}); err != nil {
		t.Fatal(err)
	}
	fs.powerCut(false, "lose")
	g = openTestGroups(t, fs)
	if p := g.progress("readers"); p["ledger"][2] != 42 {
		t.Fatalf("progress after a restart: %v", p)
	}
	if err := g.heartbeat("readers", "a", a.Generation, t0); !errors.Is(err, errRejoin) {
		t.Fatalf("a member from before the restart must rejoin: %v", err)
	}
}

// TestGroupRestartRaisesGeneration restarts on a real disk, and checks that each start raises the generation by one.
func TestGroupRestartRaisesGeneration(t *testing.T) {
	dir := t.TempDir()
	last := int64(0)
	for i := range 5 {
		g, err := openGroups(osFS{}, dir, timeout)
		if err != nil {
			t.Fatal(err)
		}
		a := mustJoin(t, g, "a", t0)
		if want := last + 2; i > 0 && a.Generation != want {
			t.Fatalf("restart %d: generation %d, want %d (one for the start, one for the join)", i, a.Generation, want)
		}
		last = a.Generation
	}
	if err := os.WriteFile(filepath.Join(dir, "group-readers.json.tmp"), []byte("{half"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openGroups(osFS{}, dir, timeout); err != nil {
		t.Fatalf("a temporary file left by a crash should be ignored: %v", err)
	}
}

// TestGroupCrashes cuts the power at every change to the disk in turn, in every way that groupTestFS can, and
// checks that the next start never hands out a generation that was handed out before, and keeps confirmed progress.
func TestGroupCrashes(t *testing.T) {
	ways := []struct {
		keepNames bool
		data      string
	}{{false, "lose"}, {true, "lose"}, {false, "keep"}, {true, "keep"}, {false, "half"}, {true, "half"}}
	for failAt := 1; ; failAt++ {
		finished := false
		for _, way := range ways {
			fs := newGroupTestFS()
			fs.failAt = failAt
			handedOut, confirmed := int64(0), int64(0)
			err := func() error {
				now := t0
				g, err := openGroups(fs, "groups", timeout)
				for step := 0; err == nil && step < 8; step++ {
					var a assignment
					if a, err = g.join("readers", "a", topics, now); err != nil {
						break
					}
					handedOut = max(handedOut, a.Generation)
					offset := int64(step + 1)
					all := map[string]map[int]int64{"ledger": {0: offset, 1: offset, 2: offset}, "audit": {0: offset, 1: offset}}
					if err = g.commit("readers", "a", a.Generation, all); err != nil {
						break
					}
					confirmed = offset
					switch step % 4 {
					case 0:
						err = g.leave("readers", "a", now)
					case 1:
						now = now.Add(2 * timeout) // a expires at the next call
					case 2:
						g, err = openGroups(fs, "groups", timeout)
					}
				}
				return err
			}()
			if err != nil && !errors.Is(err, errGroupTestPowerCut) {
				t.Fatalf("power cut at change %d: %v", failAt, err)
			}
			finished = err == nil
			fs.powerCut(way.keepNames, way.data)
			g, err := openGroups(fs, "groups", timeout)
			if err != nil {
				t.Fatalf("power cut at change %d (%+v): can't start: %v", failAt, way, err)
			}
			a, err := g.join("readers", "z", topics, t0)
			if err != nil {
				t.Fatal(err)
			}
			if a.Generation <= handedOut {
				t.Fatalf("power cut at change %d (%+v): generation %d again, after %d", failAt, way, a.Generation, handedOut)
			}
			for topic, n := range topics {
				for p := range n {
					if got := g.progress("readers")[topic][p]; got < confirmed {
						t.Fatalf("power cut at change %d (%+v): %s/%d is at %d, but %d was confirmed", failAt, way, topic, p, got, confirmed)
					}
				}
			}
		}
		if finished {
			if failAt < 50 {
				t.Fatalf("only %d changes to the disk; is the test still cutting the power?", failAt)
			}
			return
		}
	}
}

// TestGroupDamagedFile checks that a file that can't be read stops the start, instead of starting again from generation 0.
func TestGroupDamagedFile(t *testing.T) {
	for _, damage := range []string{"", "{\"Generation\":", "\x00\x00\x00\x00", "garbage"} {
		fs := newGroupTestFS()
		g := openTestGroups(t, fs)
		mustJoin(t, g, "a", t0)
		fs.names[filepath.Join("groups", "group-readers.json")].data = []byte(damage)
		if _, err := openGroups(fs, "groups", timeout); err == nil {
			t.Errorf("started with a damaged file: %q", damage)
		}
	}
}

func TestGroupConcurrent(t *testing.T) {
	g := openTestGroups(t, newGroupTestFS())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			m := fmt.Sprint("m", i)
			for j := range 50 {
				a, err := g.join("readers", m, topics, t0)
				if err != nil {
					t.Error(err)
					return
				}
				g.heartbeat("readers", m, a.Generation, t0)
				g.commit("readers", m, a.Generation, map[string]map[int]int64{"ledger": {0: int64(j)}})
				g.progress("readers")
				if j%10 == 9 {
					g.leave("readers", m, t0)
				}
			}
		})
	}
	wg.Wait()
}

// On Windows, group-A.json and group-a.json are the same file. Two groups would share progress and generations.
func TestGroupNamesInLowerCase(t *testing.T) {
	t.Parallel()
	g, err := openGroups(osFS{}, t.TempDir(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"A", "Billing", "a-B"} {
		if _, err := g.join(name, "m", map[string]int{"t": 1}, time.Now()); err == nil {
			t.Errorf("group %q was accepted", name)
		}
	}
	if _, err := g.join("billing", strings.Repeat("m", 201), map[string]int{"t": 1}, time.Now()); err == nil {
		t.Error("a member name of 201 bytes was accepted")
	}
}
