package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// readNamed reads a file that a manifest names, and compares it with what the manifest says. So a file that's whole, but not the right one, is
// found too.
func readNamed(fs fsys, dir string, want fileInfo) ([]row, error) {
	path := filepath.Join(dir, want.Name)
	rows, err := readFile(fs, path)
	if err != nil {
		return nil, err
	}
	f, err := fs.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	got := fileInfo{Name: want.Name, Rows: len(rows), Level: want.Level}
	if got.Bytes, err = f.Size(); err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		got.MinTime, got.MaxTime = rows[0].Time, rows[len(rows)-1].Time
		got.Day = dayOf(got.MinTime)
	}
	if got != want {
		return nil, damaged(path, "the manifest says %+v, but it is %+v", want, got)
	}
	return rows, nil
}

// check reads every file that counts, and writes all damage to out. It needs no lock, so it also works while ingest runs.
func check(fs fsys, dir string, out io.Writer) error {
	m, _, err := newestManifest(fs, dir)
	if err != nil {
		return err
	}
	bad, rows := 0, 0
	for _, f := range m.Files {
		got, err := readNamed(fs, dir, f)
		if errors.Is(err, os.ErrNotExist) {
			// A running ingest may have merged and removed it since we read the manifest.
			now, _, err := newestManifest(fs, dir)
			if err != nil {
				return err
			}
			if !slices.Contains(now.Files, f) {
				fmt.Fprintf(out, "%s was merged into another file meanwhile. Run the check again to include it\n", f.Name)
				continue
			}
		}
		if err != nil {
			bad++
			fmt.Fprintln(out, err)
		}
		rows += len(got)
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d files are damaged or missing", bad, len(m.Files))
	}
	fmt.Fprintf(out, "version %d: %d files with %d rows are fine\n", m.Version, len(m.Files), rows)
	return nil
}
