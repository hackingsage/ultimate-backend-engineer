package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const day = 24 * 3600 * 1_000_000

func open(t *testing.T, fs fsys, dir string) *store {
	t.Helper()
	s, err := openStore(fs, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close() })
	return s
}

// events are the entries from first to last, on up to three days. An entry's row is always the same.
func events(first, last int64) (rows []row) {
	for n := first; n <= last; n++ {
		rows = append(rows, row{Time: noon + n%3*day + n, Entry: n, Previous: n - 1, Amount: -n, Account: id(int(n % 5)), Other: id(9), Kind: "transfer", Currency: "INR"})
	}
	return rows
}

// put adds the entries from first to last in the way that ingest does it: with the position after them.
func put(s *store, first, last int64) error {
	return s.add(events(first, last), func(m *manifest) { m.Partitions = []partitionInfo{{Next: last + 1}} })
}

func mustPut(t *testing.T, s *store, first, last int64) {
	t.Helper()
	if err := put(s, first, last); err != nil {
		t.Fatal(err)
	}
}

// saved checks that the files hold exactly the entries before the position, each once, and returns the last one.
func saved(s *store) (int64, error) {
	var got []row
	if err := s.each(func(rows []row) { got = append(got, rows...) }); err != nil {
		return 0, err
	}
	last := int64(0)
	if p := s.now().Partitions; len(p) > 0 {
		last = p[0].Next - 1
	}
	slices.SortFunc(got, func(a, b row) int { return int(a.Entry - b.Entry) })
	if !slices.Equal(got, events(1, last)) {
		return last, fmt.Errorf("the position is after entry %d, but there are %d rows, or wrong ones", last, len(got))
	}
	return last, nil
}

func mustHave(t *testing.T, s *store, want int64) {
	t.Helper()
	if got, err := saved(s); err != nil || got != want {
		t.Fatalf("saved up to %d, not %d: %v", got, want, err)
	}
}

func list(t *testing.T, fs fsys, dir, suffix string) (names []string) {
	t.Helper()
	all, err := fs.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range all {
		if strings.HasSuffix(name, suffix) {
			names = append(names, name)
		}
	}
	return names
}

func mustTidy(t *testing.T, s *store, later time.Duration) {
	t.Helper()
	if err := s.tidy(time.Now().Add(later)); err != nil {
		t.Fatal(err)
	}
}

func TestAddAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "folder")
	s := open(t, osFS{}, dir)
	if m := s.now(); m.Version != 0 || m.Files == nil || m.Losses == nil {
		t.Fatalf("a new store: %+v", m)
	}
	mustPut(t, s, 1, 10)
	if m := s.now(); m.Version != 2 || len(m.Files) != 3 {
		t.Fatalf("10 rows of three days: %+v", m)
	}
	if err := s.add(nil, func(m *manifest) { m.Late = 7 }); err != nil {
		t.Fatal(err)
	}
	want := s.now()
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if err := put(s, 11, 12); err != errStoreClosed {
		t.Fatalf("add after close: %v", err)
	}
	s = open(t, osFS{}, dir)
	if got := s.now(); fmt.Sprint(got) != fmt.Sprint(want) || got.Version != 3 || got.Late != 7 {
		t.Fatalf("reopened: %+v, not %+v", got, want)
	}
	mustHave(t, s, 10)
}

// The caller goes on using what it gave to add and what it got from now. If the store shared it, a merge would save a position whose
// rows aren't saved yet.
func TestManifestIsACopy(t *testing.T) {
	s := open(t, newCrashFS(1), "d")
	from := int64(5)
	mine := []partitionInfo{{Next: 1, Last: &lastRead{Entry: 1}}}
	losses, holes := []loss{{From: &from, ClearAt: []int64{1}}}, []hole{{From: &from}}
	if err := s.add(nil, func(m *manifest) { m.Partitions, m.Losses, m.Holes = mine, losses, holes }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		mine[0].Next, mine[0].Last.Entry, losses[0].ClearAt[0], from = 99, 99, 99, 99
		m := s.now()
		if p := m.Partitions[0]; p.Next != 1 || p.Last.Entry != 1 || m.Losses[0].ClearAt[0] != 1 || *m.Losses[0].From != 5 || *m.Holes[0].From != 5 {
			t.Fatalf("the store's manifest changed: %+v", m)
		}
		mine, losses, holes = m.Partitions, m.Losses, m.Holes
		*m.Losses[0].From, *m.Holes[0].From = 99, 99
	}
}

// ANCHOR: test_power_cuts

// TestPowerCuts lets a store work, and cuts the power at the first change on the disk, then at the second, and so on until it gets through.
func TestPowerCuts(t *testing.T) {
	for seed := range int64(4) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			cuts := 0
			for n := 1; powerCuts(t, seed, n); n++ {
				cuts += 4
			}
			t.Logf("%d power cuts or kills", cuts)
		})
	}
}

// powerCuts makes the nth change fail, and three later ones at random. It returns false if all the work was done before the nth.
func powerCuts(t *testing.T, seed int64, n int) bool {
	c := newCrashFS(seed*10_000 + int64(n))
	w := &worker{fs: c, rng: rand.New(rand.NewSource(seed))}
	c.cutAfter(n)
	err := w.work()
	if err == nil {
		return false
	}
	for range 4 {
		if err != nil && !errors.Is(err, errCrashed) {
			t.Fatalf("cut %d: %v", n, err)
		}
		w.reboot()
		if err := w.checkAll(); err != nil {
			t.Fatalf("cut %d: %v", n, err)
		}
		c.cutAfter(1 + w.rng.Intn(150))
		err = w.work()
	}
	return true
}

// ANCHOR_END: test_power_cuts

// worker does what ingest does, and remembers what it was promised.
type worker struct {
	fs       *crashFS
	rng      *rand.Rand
	promised int64 // the last entry for which add returned without an error
	tried    int64 // the last entry that was given to add
}

func (w *worker) work() error {
	s, err := openStore(w.fs, "d")
	if err != nil {
		return err
	}
	last, err := saved(s)
	if err != nil {
		return err
	}
	for range 15 {
		w.tried = last + 1 + w.rng.Int63n(4)
		if err := put(s, last+1, w.tried); err != nil {
			return err
		}
		last, w.promised = w.tried, w.tried
		if w.rng.Intn(2) == 0 {
			if err := s.publish(last); err != nil {
				return err
			}
		}
		if w.rng.Intn(2) == 0 {
			if _, err := s.mergeOnce(); err != nil {
				return err
			}
		}
		if err := s.tidy(time.Now().Add(time.Duration(w.rng.Intn(2)) * 2 * time.Minute)); err != nil {
			return err
		}
	}
	return s.close()
}

// reboot cuts the power, or only kills the program: then everything it wrote is still there, but what wasn't synced can still be lost at
// the next power cut.
func (w *worker) reboot() {
	if w.rng.Intn(3) > 0 {
		w.fs.crash()
		return
	}
	kill(w.fs)
}

func kill(c *crashFS) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.era++
	c.down, c.opsLeft = false, 0
}

// TestKilledThenPowerCut: a manifest that was only renamed when ingest was killed is there for the next one, which goes on from it. So a power
// cut must not take it away any more.
func TestKilledThenPowerCut(t *testing.T) {
	for seed := range int64(20) {
		for n := 1; ; n++ {
			c := newCrashFS(seed)
			s := open(t, c, "d")
			mustPut(t, s, 1, 3)
			c.cutAfter(n)
			if put(s, 4, 6) == nil {
				break
			}
			kill(c)
			seen, err := saved(open(t, c, "d"))
			if err != nil {
				t.Fatal(err)
			}
			c.crash()
			mustHave(t, open(t, c, "d"), seen)
		}
	}
}

func (w *worker) checkAll() error {
	s, err := openStore(w.fs, "d")
	if err != nil {
		return err
	}
	last, err := saved(s)
	if err != nil {
		return err
	}
	if last < w.promised || last > w.tried {
		return fmt.Errorf("entries up to %d were promised and up to %d tried, but it's %d", w.promised, w.tried, last)
	}
	w.promised = last // it was seen, so it must stay
	var c complete
	err = readChecked(w.fs, "d/complete.json", &c)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Version > s.now().Version || c.CompleteUntil > last {
		return fmt.Errorf("complete.json promises %+v, but the manifest is version %d with entries up to %d", c, s.now().Version, last)
	}
	return nil
}

// ANCHOR: test_one_writer
func TestOneWriter(t *testing.T) {
	if dir := os.Getenv("STORE_DIR"); dir != "" { // we're the other process
		s, err := openStore(osFS{}, dir)
		if err != nil {
			fmt.Println("refused:", err)
			return
		}
		fmt.Println("open")
		io.Copy(io.Discard, os.Stdin) // until it's killed
		s.close()
		return
	}
	dir := t.TempDir()
	start := func() (*exec.Cmd, string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOneWriter$")
		cmd.Env = append(os.Environ(), "STORE_DIR="+dir)
		if _, err := cmd.StdinPipe(); err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		line, _ := bufio.NewReader(out).ReadString('\n')
		return cmd, strings.TrimSpace(line)
	}
	first, said := start()
	if said != "open" {
		t.Fatalf("the first process says %q", said)
	}
	if _, said := start(); !strings.HasPrefix(said, "refused:") || !strings.HasSuffix(said, errLocked.Error()) {
		t.Fatalf("a second process says %q", said)
	}
	if _, err := openStore(osFS{}, dir); !errors.Is(err, errLocked) {
		t.Fatalf("this process got %v", err)
	}
	first.Process.Kill()
	first.Wait()
	s := open(t, osFS{}, dir)
	if _, err := openStore(osFS{}, dir); !errors.Is(err, errLocked) {
		t.Fatalf("a second store in the same process got %v", err)
	}
	s.close()
	open(t, osFS{}, dir)
}

// ANCHOR_END: test_one_writer

func TestTidyWaits(t *testing.T) {
	dir := t.TempDir()
	first := open(t, osFS{}, dir) // without any manifest, column files aren't leftovers
	if err := errors.Join(first.add(nil, func(*manifest) {}), first.close()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"77.col", "78.col.tmp", "complete.json.tmp", "notes.txt", "repaired"} { // left over, or not ours
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := open(t, osFS{}, dir)
	for n := range int64(8) {
		mustPut(t, s, 3*n+1, 3*n+1) // always the same day
	}
	if name := s.now().Files[0].Name; name != "79.col" {
		t.Fatalf("the first file is %s, but 78 was taken", name)
	}
	if ok, err := s.mergeOnce(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	mustTidy(t, s, 50*time.Second)
	if got := list(t, osFS{}, dir, ""); len(list(t, osFS{}, dir, ".col")) != 10 || len(list(t, osFS{}, dir, ".tmp")) != 2 {
		t.Fatalf("after less than a minute: %v", got)
	}
	reader, err := os.Open(filepath.Join(dir, "80.col"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	mustTidy(t, s, 61*time.Second)
	want := []string{"87.col"}
	if runtime.GOOS == "windows" {
		want = []string{"80.col", "87.col"}
	}
	if got := list(t, osFS{}, dir, ".col"); !slices.Equal(got, want) {
		t.Fatalf("with a reader: %v, not %v", got, want)
	}
	reader.Close()
	mustTidy(t, s, 61*time.Second)
	want = []string{"87.col", "lock", "notes.txt", "repaired"}
	got := slices.DeleteFunc(list(t, osFS{}, dir, ""), func(name string) bool { return strings.HasPrefix(name, "manifest-") })
	if !slices.Equal(got, want) {
		t.Fatalf("at the end: %v, not %v", got, want)
	}
}

func TestTidyKeepsTenManifests(t *testing.T) {
	c := newCrashFS(1)
	s := open(t, c, "d")
	want := func(first, last int64) {
		t.Helper()
		var names []string
		for v := first; v <= last; v++ {
			names = append(names, manifestName(v))
		}
		if got := list(t, c, "d", ".json"); !slices.Equal(got, names) {
			t.Fatalf("%v, not %d to %d", got, first, last)
		}
	}
	for n := range int64(25) {
		mustPut(t, s, n+1, n+1)
	}
	want(1, 26)         // the first one is empty
	s = open(t, c, "d") // what an earlier run left is found too
	mustTidy(t, s, 0)
	want(17, 26)
	mustPut(t, s, 26, 26)
	mustTidy(t, s, 0)
	want(18, 27)
}

func TestPublish(t *testing.T) {
	dir := t.TempDir()
	s := open(t, osFS{}, dir)
	path := filepath.Join(dir, "complete.json")
	expect := func(want complete) {
		t.Helper()
		var got complete
		if err := readChecked(osFS{}, path, &got); err != nil || got != want {
			t.Fatalf("%+v, not %+v: %v", got, want, err)
		}
	}
	publish := func(until int64) {
		t.Helper()
		if err := s.publish(until); err != nil {
			t.Fatal(err)
		}
	}
	mustPut(t, s, 1, 1)
	publish(5)
	expect(complete{2, 5})
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	mustPut(t, s, 2, 2)
	publish(6)
	if runtime.GOOS == "windows" {
		expect(complete{2, 5}) // the old one, whole
	}
	reader.Close()
	publish(7)
	expect(complete{3, 7})
}

func TestErrorIsFinal(t *testing.T) {
	c := newCrashFS(1)
	s := open(t, c, "d")
	mustPut(t, s, 1, 3)
	c.cutAfter(1)
	if err := put(s, 4, 4); err != errCrashed {
		t.Fatal(err)
	}
	c.down = false // even if the disk works again
	_, merge := s.mergeOnce()
	for what, err := range map[string]error{"add": put(s, 4, 4), "publish": s.publish(1), "merge": merge, "tidy": s.tidy(time.Now())} {
		if err != errCrashed {
			t.Errorf("%s after an error: %v", what, err)
		}
	}
}

func TestDamagedManifest(t *testing.T) {
	c := newCrashFS(1)
	s := open(t, c, "d")
	mustPut(t, s, 1, 3)
	mustPut(t, s, 4, 6)
	newest := "d/" + manifestName(3)
	good, err := readAll(c, newest)
	if err != nil {
		t.Fatal(err)
	}
	try := func(what string, data []byte) {
		t.Helper()
		if err := writeSynced(c, newest, data); err != nil {
			t.Fatal(err)
		}
		if _, err := openStore(c, "d"); !errors.Is(err, errDamaged) || !strings.Contains(err.Error(), manifestName(3)) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for at := range good {
		bad := bytes.Clone(good)
		bad[at] ^= 1
		try(fmt.Sprint("a flipped bit at ", at), bad)
		try(fmt.Sprint("cut off at ", at), good[:at])
	}
	before, err := readAll(c, "d/"+manifestName(2))
	if err != nil {
		t.Fatal(err)
	}
	try("the one before under this name", before)
	if err := writeSynced(c, newest, good); err != nil {
		t.Fatal(err)
	}
	mustHave(t, open(t, c, "d"), 6)
}

func TestCheck(t *testing.T) {
	c := newCrashFS(1)
	s := open(t, c, "d")
	for n := range int64(6) {
		mustPut(t, s, 3*n+1, 3*n+1)
	}
	var out bytes.Buffer
	if err := check(c, "d", &out); err != nil || out.String() != "version 7: 6 files with 6 rows are fine\n" {
		t.Fatalf("%v: %s", err, &out)
	}
	c.corrupt("d/2.col", 100)
	c.Remove("d/4.col")
	whole, err := readAll(c, "d/6.col")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSynced(c, "d/5.col", whole); err != nil { // nothing in it is wrong, but it's another file
		t.Fatal(err)
	}
	out.Reset()
	err = check(c, "d", &out)
	if err == nil || err.Error() != "3 of 6 files are damaged or missing" {
		t.Fatal(err)
	}
	for _, name := range []string{"1.col", "2.col", "3.col", "4.col", "5.col", "6.col"} {
		bad := slices.Contains([]string{"2.col", "4.col", "5.col"}, name)
		if strings.Contains(out.String(), name) != bad {
			t.Errorf("%s, damaged: %v. The report:\n%s", name, bad, &out)
		}
	}
	if err := s.each(func([]row) {}); err == nil {
		t.Error("each read damaged files")
	}
	c.corrupt("d/"+manifestName(7), 5)
	if err := check(c, "d", io.Discard); !errors.Is(err, errDamaged) {
		t.Errorf("a damaged manifest: %v", err)
	}
}

// hookFS calls hook before a file is opened.
type hookFS struct {
	fsys
	hook func(name string, flag int)
}

func (h hookFS) OpenFile(name string, flag int) (file, error) {
	h.hook(filepath.Base(name), flag)
	return h.fsys.OpenFile(name, flag)
}

func TestCheckWhileMerging(t *testing.T) {
	c := newCrashFS(1)
	s := open(t, c, "d")
	for n := range int64(8) {
		mustPut(t, s, 3*n+1, 3*n+1)
	}
	merged := false
	var out bytes.Buffer
	err := check(hookFS{c, func(name string, _ int) {
		if name == "5.col" && !merged { // the check has read the manifest and four files
			merged = true
			if ok, err := s.mergeOnce(); !ok || err != nil {
				t.Error(ok, err)
			}
			mustTidy(t, s, 2*time.Minute)
		}
	}}, "d", &out)
	if err != nil || strings.Count(out.String(), "merged into another file") != 4 {
		t.Fatalf("%v: %s", err, &out)
	}
}

func TestDeletedManifests(t *testing.T) {
	dir := t.TempDir()
	s, err := openStore(osFS{}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil { // before the first manifest, there's nothing to miss
		t.Fatal(err)
	}
	if s, err = openStore(osFS{}, dir); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.add(extremeRows(), func(*manifest) {}), s.close(), os.Remove(filepath.Join(dir, manifestName(1))), os.Remove(filepath.Join(dir, manifestName(2)))); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(osFS{}, dir); err == nil {
		t.Fatal("it began anew beside the old files")
	}
	if _, err := os.Stat(filepath.Join(dir, "1.col")); err != nil {
		t.Error(err)
	}
}
