package main

import "slices"

// mergeFiles is how many files become one, and maxMerged how many rows that one may have.
const (
	mergeFiles = 8
	maxMerged  = 4_000_000
)

// ANCHOR: pick

// pick chooses eight files of the same day and level, or none. The merged file is one level higher, so a row is rewritten at most once
// for each level. Files with more than an eighth of the allowed rows stay as they are: then any eight others fit.
//
// shortcut: fewer than eight of a level stay as they are, also when their day is over: about 13 files a day with a batch each second
// (simulated). Every manifest names them all, so after a year it has 650 kB. Merge finished days completely if that's too much.
func pick(files []fileInfo) []fileInfo {
	type group struct {
		day   string
		level int
	}
	groups := map[group][]fileInfo{}
	for _, f := range files { // oldest first, so that a merged file covers a short time
		if f.Rows > maxMerged/mergeFiles {
			continue
		}
		g := group{f.Day, f.Level}
		groups[g] = append(groups[g], f)
		if len(groups[g]) == mergeFiles {
			return groups[g]
		}
	}
	return nil
}

// ANCHOR_END: pick

// ANCHOR: merge

// mergeOnce merges eight files into one, if there are eight. Meanwhile, add goes on: the store is only locked to choose the files and
// to write the manifest, which exchanges them all at once.
//
// shortcut: all rows of a merge are in memory, up to 1.6 GiB for 4 million (measured on a Windows 11 laptop). Merge block by block, or lower
// maxMerged, if ingest has to run on a small machine.
func (s *store) mergeOnce() (bool, error) {
	s.merging.Lock()
	defer s.merging.Unlock()
	s.mu.Lock()
	old, failed := pick(s.current.Files), s.failed
	s.mu.Unlock()
	if failed != nil || old == nil {
		return false, failed
	}
	var rows []row
	for _, f := range old {
		more, err := readNamed(s.fs, s.dir, f)
		if err != nil {
			return false, s.fail(err)
		}
		rows = append(rows, more...)
	}
	merged, err := s.newFile(rows, old[0].Level+1)
	if err == nil {
		err = s.fs.SyncDir(s.dir)
	}
	if err != nil {
		return false, s.fail(err)
	}
	err = s.commit(func(m *manifest) {
		m.Files = append(slices.DeleteFunc(m.Files, func(f fileInfo) bool { return slices.Contains(old, f) }), merged)
	})
	return err == nil, err
}

// ANCHOR_END: merge
