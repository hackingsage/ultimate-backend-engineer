package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errLocked      = errors.New("another ingest is using this folder")
	errStoreClosed = errors.New("the store is closed")
)

// keepManifests: a reader that has just listed the folder must still find the manifest that it picked.
const keepManifests = 10

// ANCHOR: store

// store is the folder with the column files and the manifests. Only one program at a time may have it open.
type store struct {
	fs   fsys
	dir  string
	lock *os.File // nil on the simulated disk

	merging sync.Mutex // held during a whole merge, so that there's one at a time

	mu       sync.Mutex
	current  manifest
	number   int64                // of the newest file, finished or not
	unneeded map[string]time.Time // what tidy will remove, and since when no manifest has named it
	failed   error                // the first error. What's on the disk is unknown after it, so nothing goes on
}

// ANCHOR_END: store

// openStore opens the folder, or creates it.
func openStore(fs fsys, dir string) (*store, error) {
	if err := fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	s := &store{fs: fs, dir: dir, unneeded: map[string]time.Time{}}
	if _, ok := fs.(osFS); ok {
		var err error
		if s.lock, err = lockFile(filepath.Join(dir, "lock")); err != nil {
			return nil, fmt.Errorf("%s: %w", dir, err)
		}
	}
	if err := s.load(); err != nil {
		s.lock.Close() // on nil, it does nothing
		return nil, err
	}
	return s, nil
}

// load reads the newest manifest, and finds what earlier runs left behind.
func (s *store) load() error {
	// ANCHOR: load
	// An ingest that was killed may have renamed a manifest without syncing the folder. We're going to rely on that manifest, so
	// it must be safe first. The folder's own name must be safe too.
	if err := s.fs.SyncDir(filepath.Dir(s.dir)); err != nil && !errors.Is(err, os.ErrPermission) { // not ours to read, so somebody else made our folder
		return err
	}
	if err := s.fs.SyncDir(s.dir); err != nil {
		return err
	}
	m, names, err := newestManifest(s.fs, s.dir)
	if err != nil {
		return err
	}
	// add writes a manifest before the first column file. So if there's none, somebody deleted it. If we began anew, tidy would remove all the data.
	if m.Version == 0 && slices.ContainsFunc(names, func(name string) bool { return strings.HasSuffix(name, ".col") }) {
		return fmt.Errorf("%s: there's data, but no manifest. Bring the newest one back, or begin in an empty folder", s.dir)
	}
	// ANCHOR_END: load
	s.current = m
	named := map[string]bool{}
	for _, f := range m.Files {
		named[f.Name] = true
		names = append(names, f.Name)
	}
	start := time.Now()
	for _, name := range names {
		// Unfinished files count too. If we took such a number again, tidy would remove our new file as a leftover.
		digits, rest, _ := strings.Cut(name, ".")
		number, err := strconv.ParseInt(digits, 10, 64)
		column := err == nil && (rest == "col" || rest == "col.tmp")
		if column {
			s.number = max(s.number, number)
		}
		if version, ok := manifestVersion(name); ok && version <= m.Version-keepManifests {
			s.unneeded[name] = time.Time{}
		} else if (column || strings.HasSuffix(name, ".tmp")) && !named[name] {
			s.unneeded[name] = start
		}
	}
	return nil
}

// close waits for a running merge, and lets another program have the folder.
func (s *store) close() error {
	s.merging.Lock() // a merge that went on without the lock could take a file number that the next program takes too
	defer s.merging.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		s.failed = errStoreClosed
	}
	if s.lock == nil {
		return nil
	}
	return s.lock.Close()
}

// now returns the current manifest. It's a copy, and the caller may keep and change it.
func (s *store) now() manifest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.clone()
}

// each calls f with the rows of every current file, one file after the other.
func (s *store) each(f func(rows []row)) error {
	for _, info := range s.now().Files {
		rows, err := readNamed(s.fs, s.dir, info)
		if err != nil {
			return err
		}
		f(rows)
	}
	return nil
}

// ANCHOR: add

// add saves rows, together with what change does to the manifest. If it returns nil, both are safe. After a crash, both are there or
// neither. It writes one file for each day, and then one manifest that names them all. change must not call the store.
func (s *store) add(rows []row, change func(*manifest)) error {
	if s.now().Version == 0 && len(rows) > 0 {
		if err := s.commit(func(*manifest) {}); err != nil { // an empty one, see load
			return err
		}
	}
	days := map[string][]row{}
	for _, r := range rows {
		day := dayOf(r.Time)
		days[day] = append(days[day], r)
	}
	var files []fileInfo
	for _, day := range slices.Sorted(maps.Keys(days)) {
		f, err := s.newFile(days[day], 0)
		if err != nil {
			return s.fail(err)
		}
		files = append(files, f)
	}
	if len(files) > 0 {
		if err := s.fs.SyncDir(s.dir); err != nil { // the names must be safe before a manifest relies on them
			return s.fail(err)
		}
	}
	return s.commit(func(m *manifest) {
		m.Files = append(m.Files, files...)
		change(m)
	})
}

// newFile writes a column file under a number that was never used. Its name is only safe once the folder is synced.
func (s *store) newFile(rows []row, level int) (fileInfo, error) {
	s.mu.Lock()
	s.number++
	name, failed := fmt.Sprintf("%d.col", s.number), s.failed
	s.mu.Unlock()
	if failed != nil {
		return fileInfo{}, failed
	}
	path := filepath.Join(s.dir, name)
	info, err := writeFile(s.fs, path+".tmp", rows)
	if err != nil {
		return info, err
	}
	info.Name, info.Level = name, level
	return info, s.fs.Rename(path+".tmp", path)
}

// ANCHOR_END: add

// fail remembers the first error, and returns it.
func (s *store) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		s.failed = err
	}
	return s.failed
}

// ANCHOR: write_manifest

// commit writes the next manifest: the current one after change. From then on, that's the truth.
func (s *store) commit(change func(*manifest)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return s.failed
	}
	next := s.current.clone()
	change(&next)
	next.Version = s.current.Version + 1
	next = next.clone() // change may have put in slices that the caller goes on using
	if err := writeChecked(s.fs, s.dir, manifestName(next.Version), next); err != nil {
		s.failed = err // before anybody else gets the lock: the manifest may be there, and must not be replaced
		return err
	}
	named := map[string]bool{}
	for _, f := range next.Files {
		named[f.Name] = true
	}
	for _, f := range s.current.Files {
		if !named[f.Name] {
			s.unneeded[f.Name] = time.Now()
		}
	}
	if old := next.Version - keepManifests; old > 0 {
		s.unneeded[manifestName(old)] = time.Time{} // no need to wait
	}
	s.current = next
	return nil
}

// writeChecked writes v as a line of JSON, and its checksum as a second line. The file appears under its name only when all of it is safe.
func writeChecked(fs fsys, dir, name string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	if err := writeSynced(fs, path+".tmp", fmt.Appendf(nil, "%s\n%08x\n", line, crc32.ChecksumIEEE(line))); err != nil {
		return err
	}
	if err := fs.Rename(path+".tmp", path); err != nil {
		return err
	}
	return fs.SyncDir(dir)
}

// ANCHOR_END: write_manifest

func readChecked(fs fsys, name string, v any) error {
	data, err := readAll(fs, name)
	if err != nil {
		return err
	}
	line, sum, _ := bytes.Cut(data, []byte("\n"))
	if string(sum) != fmt.Sprintf("%08x\n", crc32.ChecksumIEEE(line)) {
		return damaged(name, "wrong checksum")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields() // from a newer ingest. We'd lose them with our next manifest
	if err := dec.Decode(v); err != nil {
		return damaged(name, "%v", err)
	}
	return nil
}

// clone copies everything, also what's behind pointers. Lists are never nil in the copy, because readers in Python expect a list.
func (m manifest) clone() manifest {
	m.Files = append([]fileInfo{}, m.Files...)
	m.Partitions = append([]partitionInfo{}, m.Partitions...)
	for i, p := range m.Partitions {
		m.Partitions[i].Last = copyOf(p.Last)
	}
	m.Losses = append([]loss{}, m.Losses...)
	for i, l := range m.Losses {
		m.Losses[i].From, m.Losses[i].ClearAt = copyOf(l.From), slices.Clone(l.ClearAt)
	}
	m.Holes = append([]hole{}, m.Holes...)
	for i, h := range m.Holes {
		m.Holes[i].From = copyOf(h.From)
	}
	return m
}

func copyOf[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func manifestName(version int64) string { return fmt.Sprintf("manifest-%012d.json", version) }

func manifestVersion(name string) (int64, bool) {
	digits, ok := strings.CutPrefix(name, "manifest-")
	digits, ok2 := strings.CutSuffix(digits, ".json")
	version, err := strconv.ParseInt(digits, 10, 64)
	return version, ok && ok2 && err == nil
}

// newestManifest reads the manifest with the highest number, and lists the folder. If that manifest is damaged, it's an error. The one before
// may name files that are gone, and everything read since would be read again.
func newestManifest(fs fsys, dir string) (manifest, []string, error) {
	m := manifest{}.clone()
	names, err := fs.ReadDir(dir)
	if err != nil {
		return m, nil, err
	}
	newest := int64(0)
	for _, name := range names {
		if version, ok := manifestVersion(name); ok {
			newest = max(newest, version)
		}
	}
	if newest == 0 {
		return m, names, nil
	}
	path := filepath.Join(dir, manifestName(newest))
	if err := readChecked(fs, path, &m); err != nil {
		return m, nil, err
	}
	if m.Version != newest {
		return m, nil, damaged(path, "it says that it's version %d", m.Version)
	}
	return m, names, nil
}

// complete is what complete.json holds.
type complete struct {
	Version       int64 `json:"version"`
	CompleteUntil int64 `json:"complete_until"`
}

// publish says up to when everything has probably arrived.
func (s *store) publish(completeUntil int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return s.failed
	}
	err := writeChecked(s.fs, s.dir, "complete.json", complete{s.current.Version, completeUntil})
	if err != nil && !inUse(err) { // in use: somebody is reading it, and the next call will replace it
		s.failed = err
		return err
	}
	return nil
}

// ANCHOR: tidy

// tidy removes files that no manifest has named for a minute, because a question may still be reading them, and old manifests.
// Windows refuses to remove an open file. Then we try again next time. The folder isn't synced: what comes back after a power cut is found
// at the next start.
func (s *store) tidy(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return s.failed
	}
	for _, name := range slices.Sorted(maps.Keys(s.unneeded)) {
		if now.Sub(s.unneeded[name]) < time.Minute {
			continue
		}
		if err := s.fs.Remove(filepath.Join(s.dir, name)); err == nil || errors.Is(err, os.ErrNotExist) {
			delete(s.unneeded, name)
		}
	}
	return nil
}

// ANCHOR_END: tidy
