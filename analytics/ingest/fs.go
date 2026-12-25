package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// ANCHOR: fsys

// file is what ingest needs from a file. Writes go to the end; Sync returns once they're on the disk.
type file interface {
	io.ReaderAt
	io.Writer
	Sync() error
	Truncate(size int64) error
	Size() (int64, error)
	Close() error
}

// fsys is the part of the file system that ingest uses. Tests replace it with one that can simulate a power cut.
type fsys interface {
	OpenFile(name string, flag int) (file, error) // flag as in os.OpenFile; writes always go to the end
	Remove(name string) error
	Rename(from, to string) error
	SyncDir(dir string) error // makes created, renamed and removed names in dir safe
	ReadDir(dir string) ([]string, error)
	MkdirAll(dir string) error
}

// ANCHOR_END: fsys

// osFS lets nobody else read the files: they hold what the API protects with a password. So serve must run as the same user as ingest.
type osFS struct{}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// OpenFile opens a file and puts the position at its end, where writes go. Not with O_APPEND: on Windows, a file opened that way
// can't be truncated, and repairing a file after a crash needs exactly that.
func (osFS) OpenFile(name string, flag int) (file, error) {
	f, err := os.OpenFile(name, flag, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, err
	}
	return osFile{f}, nil
}

// Truncate cuts the file, and moves the position to the new end, where the next write belongs.
func (f osFile) Truncate(size int64) error {
	if err := f.File.Truncate(size); err != nil {
		return err
	}
	_, err := f.Seek(size, io.SeekStart)
	return err
}

func (osFS) Remove(name string) error     { return os.Remove(name) }
func (osFS) Rename(from, to string) error { return rename(from, to) }

// MkdirAll also makes the names of the new folders safe. Otherwise a power cut could take the whole folder away, with everything synced in it.
func (o osFS) MkdirAll(dir string) error {
	var parents []string // of the folders that don't exist yet
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) || d == filepath.Dir(d) {
			break
		}
		parents = append(parents, filepath.Dir(d))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, parent := range parents {
		if err := o.SyncDir(parent); err != nil && !errors.Is(err, os.ErrPermission) {
			return err
		}
	}
	return nil
}

func (osFS) ReadDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

// ANCHOR: syncdir
// SyncDir: on Linux, a new name is only safe once its folder is synced. Windows has no such step, and can't open a folder to sync it.
func (osFS) SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ANCHOR_END: syncdir
