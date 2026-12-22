package main

import (
	"os"
	"testing"
	"time"
)

// On the real disk: a crash left half a record at the end. The broker must cut it off and go on, on every system.
func TestRealDiskCutsAnUnfinishedEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	limits := retention{MaxAge: time.Hour, MaxBytes: 1 << 20, SegmentBytes: 1 << 20}
	p, err := openPartition(osFS{}, dir, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.append(t.Context(), []record{{Key: []byte("k"), Value: []byte(`1`)}}); err != nil {
		t.Fatal(err)
	}
	p.close()
	f, err := os.OpenFile(segmentName(dir, 0), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("half a rec")) // what a crash in the middle of a write leaves
	f.Close()

	p, err = openPartition(osFS{}, dir, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if p.cut != 10 {
		t.Errorf("cut %d bytes", p.cut)
	}
	if first, err := p.append(t.Context(), []record{{Key: []byte("k"), Value: []byte(`2`)}}); err != nil || first != 1 {
		t.Fatalf("appending after the repair: %d %v", first, err)
	}
	if got, err := p.read(0, 1<<20); err != nil || len(got) != 2 || string(got[1].Value) != "2" {
		t.Errorf("read %v %v", got, err)
	}
}
