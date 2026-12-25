package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
)

var (
	errLocked     = errors.New("another node is using this folder")
	errDamaged    = errors.New("damaged")
	errDiskClosed = errors.New("the disk is closed")
)

func damaged(name, format string, args ...any) error {
	return fmt.Errorf("%s: %w: %s", name, errDamaged, fmt.Sprintf(format, args...))
}

// ANCHOR: disk

// disk is a node's folder: vote.json, snapshot.json and log. Only the goroutine that owns the core may use it.
type disk struct {
	fs   fsys
	dir  string
	lock *os.File // nil on the simulated disk

	log         file   // nil until the first vote is saved
	first, next uint64 // the log file begins at entry first, and the next new entry is next
	cut         int    // how many bytes of a damaged last record opening cut off, for the node's messages

	failed error // the first error. What's on the disk is unknown after it, so nothing goes on
}

// savedVote is what vote.json holds.
type savedVote struct {
	vote
	Log bool `json:"log"` // there was a log when this was written. So if it's missing now, somebody deleted it
}

// logRecord is one group of entries that were synced together.
type logRecord struct {
	From uint64 `json:"from"` // the index of the first entry. If it lies before the end, the record replaces what follows
	// After is the term of the entry before From. Only a file's first record has it. It shows whether the log belongs to the snapshot.
	After   uint64  `json:"after,omitempty"`
	Entries []entry `json:"entries,omitempty"`
}

// ANCHOR_END: disk

// ANCHOR: open_disk

// openDisk opens a node's folder, or creates it. In an empty one, the vote's State is unknown. The log that it returns begins right behind the snapshot.
func openDisk(fs fsys, dir string) (d *disk, v vote, s snapshot, log []entry, err error) {
	d = &disk{fs: fs, dir: dir}
	if err = fs.MkdirAll(dir); err != nil {
		return nil, v, s, nil, err
	}
	if _, ok := fs.(osFS); ok {
		if d.lock, err = lockFile(d.path("lock")); err != nil { // two processes for one node would vote twice
			return nil, v, s, nil, fmt.Errorf("%s: %w", dir, err)
		}
	}
	if v, s, log, err = d.load(); err != nil {
		d.close()
		return nil, vote{}, snapshot{}, nil, err
	}
	return d, v, s, log, nil
}

func (d *disk) load() (v vote, s snapshot, log []entry, err error) {
	// A node that was killed may have renamed a file without syncing the folder. We're going to rely on that file, so its name must be
	// safe first. The folder's own name must be safe too.
	if err := d.fs.SyncDir(filepath.Dir(d.dir)); err != nil && !errors.Is(err, os.ErrPermission) { // not ours to read, so somebody else made our folder
		return v, s, nil, err
	}
	if err := d.fs.SyncDir(d.dir); err != nil {
		return v, s, nil, err
	}
	var saved savedVote
	err = readChecked(d.fs, d.path("vote.json"), &saved)
	if errors.Is(err, os.ErrNotExist) {
		return vote{For: nobody}, s, nil, d.mustBeNew()
	}
	if err != nil {
		return v, s, nil, err
	}
	if err := readChecked(d.fs, d.path("snapshot.json"), &s); err != nil && !errors.Is(err, os.ErrNotExist) {
		return v, s, nil, err
	}
	d.log, err = d.fs.OpenFile(d.path("log"), os.O_RDWR)
	if errors.Is(err, os.ErrNotExist) && !saved.Log && s.Index == 0 {
		return saved.vote, s, nil, d.newLog(s, nil) // the power failed right after the very first vote
	}
	if errors.Is(err, os.ErrNotExist) {
		return v, s, nil, damaged(d.path("log"), "it's missing")
	}
	if err != nil {
		return v, s, nil, err
	}
	log, after, err := d.readLog()
	if err != nil {
		return v, s, nil, err
	}
	log, err = d.join(s, log, after)
	return saved.vote, s, log, err
}

// mustBeNew is asked when there's no vote. The vote is the first thing that a node saves. If there's anything else, the node has
// forgotten whom it voted for, and must not pass for a new one.
func (d *disk) mustBeNew() error {
	names, err := d.fs.ReadDir(d.dir)
	if err != nil {
		return err
	}
	for _, name := range []string{"log", "snapshot.json"} {
		if slices.Contains(names, name) {
			return damaged(d.path("vote.json"), "it's missing, but there's a %s. If the vote is lost, empty the folder, and the node will recover from the others", name)
		}
	}
	return nil
}

// ANCHOR_END: open_disk

// ANCHOR: join

// join returns the entries behind the snapshot. after is the term of the entry before the log's first one.
//
// The snapshot is always saved before the log is exchanged. A power cut in between leaves the new snapshot with the old log, and we finish
// the exchange here. But what of the old log may stay? In Raft, two logs that have an entry with the same index and term are equal up to there.
// So if our log has the snapshot's last entry, what follows it belongs to it. If it has another entry in that place, or none, then
// it's from another history, and all of it goes.
func (d *disk) join(s snapshot, log []entry, after uint64) ([]entry, error) {
	if s.Index+1 < d.first {
		return nil, damaged(d.path("log"), "it begins at entry %d, but the snapshot ends at %d", d.first, s.Index)
	}
	if s.Index+1 == d.first {
		if s.Term != after {
			return nil, damaged(d.path("log"), "it continues an entry of term %d, but the snapshot ends in term %d", after, s.Term)
		}
		return log, nil // no exchange was interrupted
	}
	var rest []entry
	if s.Index < d.next && log[s.Index-d.first].Term == s.Term {
		rest = log[s.Index-d.first+1:]
	}
	return rest, d.newLog(s, rest)
}

// ANCHOR_END: join

// ANCHOR: save

// save saves the vote, the snapshot and the entries, in this order, and each is safe before the next one begins. Once it returns nil, all
// of it survives a power cut. After an error, all calls return that error: open the folder again.
func (d *disk) save(w work) error {
	return d.unlessFailed(func() error {
		if w.Vote != nil {
			if err := writeChecked(d.fs, d.dir, "vote.json", savedVote{*w.Vote, d.log != nil}); err != nil {
				return err
			}
			if d.log == nil {
				if err := d.newLog(snapshot{}, nil); err != nil {
					return err
				}
			}
		}
		if w.Snapshot != nil {
			if err := d.exchange(*w.Snapshot, nil); err != nil {
				return err
			}
		}
		if len(w.Entries) == 0 {
			return nil
		}
		return d.append(logRecord{From: w.Entries[0].Index, Entries: w.Entries})
	})
}

// compact puts s in the place of the log up to s.Index. rest is the log behind it.
func (d *disk) compact(s snapshot, rest []entry) error {
	return d.unlessFailed(func() error { return d.exchange(s, rest) })
}

// ANCHOR: exchange

// exchange saves the snapshot first. With the new log but without the snapshot, everything before that log would be lost.
func (d *disk) exchange(s snapshot, rest []entry) error {
	if d.log == nil {
		return errNoVote
	}
	if err := writeChecked(d.fs, d.dir, "snapshot.json", s); err != nil {
		return err
	}
	return d.newLog(s, rest)
}

// ANCHOR_END: exchange

// append writes one record at the end of the log, and syncs it.
func (d *disk) append(r logRecord) error {
	if d.log == nil {
		return errNoVote
	}
	if err := d.take(r); err != nil {
		return err
	}
	data, err := encodeRecord(r)
	if err != nil {
		return err
	}
	if _, err := d.log.Write(data); err != nil {
		return err
	}
	return d.log.Sync()
}

// newLog puts a new log file in the place of the old one. It continues s with rest.
func (d *disk) newLog(s snapshot, rest []entry) error {
	r := logRecord{From: s.Index + 1, After: s.Term, Entries: rest}
	d.first, d.next = r.From, r.From
	if err := d.take(r); err != nil {
		return err
	}
	data, err := encodeRecord(r)
	if err != nil {
		return err
	}
	if d.log != nil { // Windows doesn't replace an open file
		if err := d.log.Close(); err != nil {
			return err
		}
	}
	if err := replaceFile(d.fs, d.dir, "log", data); err != nil {
		return err
	}
	d.log, err = d.fs.OpenFile(d.path("log"), os.O_RDWR)
	return err
}

// ANCHOR_END: save

// errNoVote: a log without a vote would look like damage at the next start.
var errNoVote = errors.New("the first thing to save is the vote")

func (d *disk) unlessFailed(f func() error) error {
	if d.failed == nil {
		d.failed = f()
	}
	return d.failed
}

// close lets another process have the folder.
func (d *disk) close() error {
	if d.failed == nil {
		d.failed = errDiskClosed
	}
	var err error
	if d.log != nil {
		err = d.log.Close()
	}
	if d.lock != nil {
		err = errors.Join(err, d.lock.Close())
	}
	return err
}

func (d *disk) path(name string) string { return filepath.Join(d.dir, name) }

// take checks that r leaves no gap in the log, and moves the end. Both writing and reading use it, so we never write what we couldn't read.
func (d *disk) take(r logRecord) error {
	if r.From < d.first || r.From > d.next {
		return fmt.Errorf("entries from %d on don't fit a log from %d to %d", r.From, d.first, d.next-1)
	}
	for i, e := range r.Entries {
		if e.Index != r.From+uint64(i) {
			return fmt.Errorf("entry %d is where %d belongs", e.Index, r.From+uint64(i))
		}
	}
	d.next = r.From + uint64(len(r.Entries))
	return nil
}

// ANCHOR: log_format

// A record in the log, numbers in big-endian:
//
//	length    4 bytes   of the JSON
//	checksum  4 bytes   CRC-32 of the JSON
//	JSON      a logRecord
const recordHeader = 8

func encodeRecord(r logRecord) ([]byte, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	data := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	data = binary.BigEndian.AppendUint32(data, crc32.ChecksumIEEE(body))
	return append(data, body...), nil
}

// cutRecord returns the JSON of the record with which data begins, or false if there's no whole and correct one. An empty one is never
// correct: otherwise, the zeros that a power cut can leave would be records, because the checksum of nothing is 0.
func cutRecord(data []byte) (body []byte, ok bool) {
	if len(data) < recordHeader {
		return nil, false
	}
	size := int64(binary.BigEndian.Uint32(data))
	if size == 0 || size > int64(len(data)-recordHeader) {
		return nil, false
	}
	body = data[recordHeader : recordHeader+size]
	return body, crc32.ChecksumIEEE(body) == binary.BigEndian.Uint32(data[4:])
}

// ANCHOR_END: log_format

// ANCHOR: read_log

// readLog reads all records, and cuts off a damaged last one: the power failed while it was written, so nobody was told that it was saved.
//
// A damaged record with a good one behind it is an error. The good one was only written after the damaged one was synced, so the disk has
// lost something that we promised.
//
// Some cases look exactly like a power cut, and we can't tell: the disk spoiled the very last record later, or it spoiled several
// records and the last is one of them. Then we do forget something that we promised.
func (d *disk) readLog() (log []entry, after uint64, err error) {
	name := d.path("log")
	data, err := readAll(d.log)
	if err != nil {
		return nil, 0, err
	}
	for at := 0; at < len(data) || at == 0; {
		body, ok := cutRecord(data[at:])
		if !ok && at == 0 { // the file got its name only once this record was safe
			return nil, 0, damaged(name, "the first record")
		}
		if !ok && goodRecordIn(data[at+1:]) {
			return nil, 0, damaged(name, "the record at byte %d, and there's a good one behind it", at)
		}
		if !ok {
			d.cut = len(data) - at
			if err := d.log.Truncate(int64(at)); err != nil {
				return nil, 0, err
			}
			break
		}
		var r logRecord
		if err := unmarshalStrict(body, &r); err != nil {
			return nil, 0, damaged(name, "the record at byte %d: %v", at, err)
		}
		if at == 0 {
			d.first, d.next, after = r.From, r.From, r.After
		}
		if err := d.take(r); err != nil {
			return nil, 0, damaged(name, "the record at byte %d: %v", at, err)
		}
		log = append(log[:r.From-d.first], r.Entries...)
		at += recordHeader + len(body)
	}
	// This makes the cut safe before anything is written behind it. It's needed without a cut too: if the node was killed between a write and
	// its sync, we've just read a record that's only in the system's memory.
	return log, after, d.log.Sync()
}

// goodRecordIn tries every byte, because the length of a damaged record can't be trusted. It finds none inside of a record: JSON is
// text, and four characters of text, read as a length, are more than 500 MB.
func goodRecordIn(data []byte) bool {
	for at := range data {
		if _, ok := cutRecord(data[at:]); ok {
			return true
		}
	}
	return false
}

// ANCHOR_END: read_log

// ANCHOR: replace_file

// replaceFile gives a file new content. After a power cut, the file has all of the old content or all of the new one.
func replaceFile(fs fsys, dir, name string, data []byte) error {
	path := filepath.Join(dir, name)
	f, err := fs.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_RDWR)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync() // before the rename, or the name could survive without the content
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := fs.Rename(path+".tmp", path); err != nil {
		return err
	}
	return fs.SyncDir(dir)
}

// ANCHOR_END: replace_file

// writeChecked replaces a file with v as a line of JSON, and its checksum as a second line.
func writeChecked(fs fsys, dir, name string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return replaceFile(fs, dir, name, fmt.Appendf(nil, "%s\n%08x\n", line, crc32.ChecksumIEEE(line)))
}

func readChecked(fs fsys, name string, v any) error {
	f, err := fs.OpenFile(name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := readAll(f)
	if err != nil {
		return err
	}
	line, sum, _ := bytes.Cut(data, []byte("\n"))
	if string(sum) != fmt.Sprintf("%08x\n", crc32.ChecksumIEEE(line)) {
		return damaged(name, "wrong checksum")
	}
	if err := unmarshalStrict(line, v); err != nil {
		return damaged(name, "%v", err)
	}
	return nil
}

// unmarshalStrict refuses fields that it doesn't know. They're from a newer registry, and we'd lose them.
func unmarshalStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func readAll(f file) ([]byte, error) {
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if n, err := f.ReadAt(data, 0); n < len(data) {
		return nil, err
	}
	return data, nil
}
