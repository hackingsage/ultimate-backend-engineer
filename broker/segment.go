package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ANCHOR: record_format

// A record on disk, numbers in big-endian:
//
//	length    4 bytes   of everything after the checksum
//	checksum  4 bytes   CRC-32C of everything after the checksum
//	offset    8 bytes
//	time      8 bytes   Unix nanoseconds
//	key size  4 bytes
//	key, value
const header = 28

const maxRecord = 1 << 20 // key and value together

var castagnoli = crc32.MakeTable(crc32.Castagnoli) // the one that processors compute in hardware

func appendRecord(buf []byte, r record) []byte {
	start := len(buf)
	buf = binary.BigEndian.AppendUint32(buf, uint32(header-8+len(r.Key)+len(r.Value)))
	buf = binary.BigEndian.AppendUint32(buf, 0) // the checksum, once the rest is there
	buf = binary.BigEndian.AppendUint64(buf, uint64(r.Offset))
	buf = binary.BigEndian.AppendUint64(buf, uint64(r.Time.UnixNano()))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(r.Key)))
	buf = append(buf, r.Key...)
	buf = append(buf, r.Value...)
	binary.BigEndian.PutUint32(buf[start+4:], crc32.Checksum(buf[start+8:], castagnoli))
	return buf
}

// errBadRecord: what's there isn't a whole, correct record with the offset that we expected.
var errBadRecord = errors.New("bad record")

// readRecord reads the record that starts at pos, and must end by end. It returns the record and its size on disk.
func readRecord(f io.ReaderAt, pos, end, offset int64) (record, int64, error) {
	var start [8]byte
	if end-pos < header {
		return record{}, 0, errBadRecord
	}
	if _, err := f.ReadAt(start[:], pos); err != nil {
		return record{}, 0, err
	}
	n := int64(binary.BigEndian.Uint32(start[:]))
	if n < header-8 || n > header-8+maxRecord || pos+8+n > end {
		return record{}, 0, errBadRecord
	}
	body := make([]byte, n)
	if _, err := f.ReadAt(body, pos+8); err != nil {
		return record{}, 0, err
	}
	if crc32.Checksum(body, castagnoli) != binary.BigEndian.Uint32(start[4:]) {
		return record{}, 0, errBadRecord
	}
	keySize := int64(binary.BigEndian.Uint32(body[16:]))
	if keySize > n-20 || int64(binary.BigEndian.Uint64(body)) != offset {
		return record{}, 0, errBadRecord
	}
	r := record{
		Offset: offset,
		Time:   time.Unix(0, int64(binary.BigEndian.Uint64(body[8:]))),
		Key:    body[20 : 20+keySize],
		Value:  body[20+keySize:],
	}
	return r, 8 + n, nil
}

// ANCHOR_END: record_format

// ANCHOR: segment

// segment is one file of a partition. Its records have the offsets from base on.
type segment struct {
	name   string
	base   int64
	f      file
	size   int64      // bytes that are synced: readers never look further
	next   int64      // the offset after the last synced record
	newest time.Time  // the time of the last record, for forgetting
	index  []position // where some records start, at least one in every indexEvery bytes
}

type position struct{ offset, at int64 }

// indexEvery: a reader that starts in the middle of a segment reads at most this much in vain.
const indexEvery = 4096

func segmentName(dir string, base int64) string {
	return filepath.Join(dir, fmt.Sprintf("%020d.log", base)) // 20 digits, so that names sort like offsets
}

// add takes note of a synced record of size bytes at the end.
func (s *segment) add(size int64, t time.Time) {
	if len(s.index) == 0 || s.size-s.index[len(s.index)-1].at >= indexEvery {
		s.index = append(s.index, position{s.next, s.size})
	}
	s.size += size
	s.next++
	s.newest = t
}

// ANCHOR_END: segment

// ANCHOR: open_segment

// openSegment reads a segment from the start, checking every record, and builds its index.
//
// In the last segment, it cuts the file at the first record that isn't right, even if good ones follow.
// That's safe: a sync covers everything written before it. So if this record wasn't synced, nothing after
// it was, and nobody was told that it was saved. An earlier segment was synced before the next one was
// started, so damage there can't be a power cut: it's an error.
//
// shortcut: the index lives in memory and is rebuilt at every start, by reading every segment, up to 1 GiB per
// partition. That's what lets us refuse damage in the middle. Keep an index file and check old segments in
// the background, if starting ever takes too long.
func openSegment(fs fsys, name string, base int64, last bool) (s *segment, cut int64, err error) {
	f, err := fs.OpenFile(name, os.O_RDWR)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	end, err := f.Size()
	if err != nil {
		return nil, 0, err
	}
	s = &segment{name: name, base: base, f: f, next: base}
	for s.size < end {
		r, size, err := readRecord(f, s.size, end, s.next)
		if errors.Is(err, errBadRecord) && last {
			if err := f.Truncate(s.size); err != nil {
				return nil, 0, err
			}
			if err := f.Sync(); err != nil {
				return nil, 0, err
			}
			return s, end - s.size, nil
		}
		if errors.Is(err, errBadRecord) {
			return nil, 0, fmt.Errorf("%w: %s at byte %d", errDamaged, name, s.size)
		}
		if err != nil {
			return nil, 0, err
		}
		s.add(size, r.Time)
	}
	// If the process died between a write and its sync, the system may still hold those records in memory, and we've just read
	// them back. Readers may only see what's on the disk: a power cut could still take these away, after readers acted on them.
	if last {
		if err := f.Sync(); err != nil {
			return nil, 0, err
		}
	}
	return s, 0, nil
}

// ANCHOR_END: open_segment

// ANCHOR: segment_read

// read returns the synced records from offset on, up to maxBytes, but at least one if there is one.
func (s *segment) read(offset int64, maxBytes int) ([]record, error) {
	i := sort.Search(len(s.index), func(i int) bool { return s.index[i].offset > offset }) - 1
	if i < 0 {
		return nil, nil // the segment is empty
	}
	next, at := s.index[i].offset, s.index[i].at
	var recs []record
	total := 0
	for at < s.size {
		r, size, err := readRecord(s.f, at, s.size, next)
		if errors.Is(err, errBadRecord) {
			return nil, fmt.Errorf("%w: %s at byte %d", errDamaged, s.name, at)
		}
		if err != nil {
			return nil, err
		}
		at, next = at+size, next+1
		if r.Offset < offset {
			continue
		}
		if len(recs) > 0 && total+int(size) > maxBytes {
			break
		}
		recs = append(recs, r)
		total += int(size)
	}
	return recs, nil
}

// ANCHOR_END: segment_read
