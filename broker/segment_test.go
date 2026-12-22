package main

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

type memFile struct{ b []byte }

func (m *memFile) ReadAt(p []byte, off int64) (int, error) { return copy(p, m.b[off:]), nil }

func TestRecordRoundTrip(t *testing.T) {
	in := record{Offset: 7, Time: time.Unix(0, 1234567890), Key: []byte("key"), Value: []byte("value")}
	f := &memFile{appendRecord(nil, in)}
	out, size, err := readRecord(f, 0, int64(len(f.b)), 7)
	if err != nil || size != int64(len(f.b)) || out.Offset != 7 || !out.Time.Equal(in.Time) ||
		string(out.Key) != "key" || string(out.Value) != "value" {
		t.Fatalf("got %+v, %d, %v", out, size, err)
	}
	if _, _, err := readRecord(f, 0, int64(len(f.b)), 8); !errors.Is(err, errBadRecord) {
		t.Fatalf("a record with an offset we didn't expect was taken: %v", err)
	}
}

// Every changed byte, and every cut, must be noticed.
func TestRecordDamageIsNoticed(t *testing.T) {
	good := appendRecord(nil, record{Offset: 3, Time: time.Now(), Key: []byte("k"), Value: []byte("some value")})
	for i := range good {
		f := &memFile{bytes.Clone(good)}
		f.b[i] ^= 0x10
		if _, _, err := readRecord(f, 0, int64(len(f.b)), 3); !errors.Is(err, errBadRecord) {
			t.Fatalf("a change in byte %d wasn't noticed: %v", i, err)
		}
		if _, _, err := readRecord(&memFile{good}, 0, int64(i), 3); !errors.Is(err, errBadRecord) {
			t.Fatalf("a record cut after %d bytes wasn't noticed: %v", i, err)
		}
	}
	zeros := &memFile{make([]byte, 100)}
	if _, _, err := readRecord(zeros, 0, 100, 0); !errors.Is(err, errBadRecord) {
		t.Fatalf("zeros were taken for a record: %v", err)
	}
}
