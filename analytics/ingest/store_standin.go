package main

// A stand-in until store.go is there: one manifest and a file for each batch, no lock, no merging. It will be deleted.

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type store struct {
	fs  fsys
	dir string
	mu  sync.Mutex
	m   manifest
}

func openStore(fs fsys, dir string) (*store, error) {
	if err := fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	names, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	s := &store{fs: fs, dir: dir, m: manifest{Files: []fileInfo{}, Partitions: []partitionInfo{}, Losses: []loss{}, Holes: []hole{}}}
	slices.Sort(names)
	for _, name := range slices.Backward(names) {
		if strings.HasPrefix(name, "manifest-") && strings.HasSuffix(name, ".json") {
			data, err := readAll(fs, filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			line, _, _ := strings.Cut(string(data), "\n")
			return s, json.Unmarshal([]byte(line), &s.m)
		}
	}
	return s, nil
}

func (s *store) close() error { return nil }

func (s *store) now() manifest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m
}

func (s *store) each(f func(rows []row)) error {
	for _, info := range s.now().Files {
		rows, err := readFile(s.fs, filepath.Join(s.dir, info.Name))
		if err != nil {
			return err
		}
		f(rows)
	}
	return nil
}

func (s *store) replace(name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	name = filepath.Join(s.dir, name)
	if err := writeSynced(s.fs, name+".tmp", fmt.Appendf(raw, "\n%08x\n", crc32.ChecksumIEEE(raw))); err != nil {
		return err
	}
	return errors.Join(s.fs.Rename(name+".tmp", name), s.fs.SyncDir(s.dir))
}

func (s *store) add(rows []row, change func(*manifest)) error {
	m := s.now()
	m.Version++
	m.Files = slices.Clone(m.Files)
	days := map[string][]row{}
	for _, r := range rows {
		days[dayOf(r.Time)] = append(days[dayOf(r.Time)], r)
	}
	for _, rows := range days {
		name := fmt.Sprintf("%d%04d.col", m.Version, len(m.Files))
		info, err := writeFile(s.fs, filepath.Join(s.dir, name), rows)
		if err != nil {
			return err
		}
		info.Name = name
		m.Files = append(m.Files, info)
	}
	if err := s.fs.SyncDir(s.dir); err != nil {
		return err
	}
	change(&m)
	if err := s.replace(fmt.Sprintf("manifest-%012d.json", m.Version), m); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m = m
	return nil
}

func (s *store) publish(completeUntil int64) error {
	s.replace("complete.json", map[string]int64{"version": s.now().Version, "complete_until": completeUntil}) // may be in use
	return nil
}

func (s *store) mergeOnce() (bool, error) { return false, nil }
func (s *store) tidy(now time.Time) error { return nil }

func check(fs fsys, dir string, out io.Writer) error {
	s, err := openStore(fs, dir)
	if err != nil {
		return err
	}
	n := 0
	err = s.each(func(rows []row) { n += len(rows) })
	fmt.Fprintln(out, n, "rows")
	return err
}
