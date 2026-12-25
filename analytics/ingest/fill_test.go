package main

import (
	"flag"
	"math/rand"
	"runtime"
	"testing"
	"time"
)

var (
	fillDir    = flag.String("fill", "", "for bench/compare.py: write made-up events into this folder")
	fillEvents = flag.Int("events", 10_000_000, "how many")
)

// TestFill makes 30 days of transfers between 100,000 accounts, a few of them much busier than the rest. It uses the store as ingest does,
// in batches of 100,000, and merges at the end.
func TestFill(t *testing.T) {
	if *fillDir == "" {
		t.Skip("only for the benchmark: go test -run Fill . -args -fill=<folder>")
	}
	const accounts, span = 100_000, 30 * 24 * int64(time.Hour/time.Microsecond)
	rng := rand.New(rand.NewSource(1))
	busy := rand.NewZipf(rng, 1.1, 50, accounts-1)
	var ids [accounts][16]byte
	for i := range ids {
		rng.Read(ids[i][:])
	}
	last := make([]int64, accounts)
	begin := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMicro()

	st, err := openStore(osFS{}, *fillDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var rows []row
	writing := time.Duration(0)
	for entry := int64(1); entry <= int64(*fillEvents); entry += 2 {
		from, to := int(busy.Uint64()), rng.Intn(accounts-1)
		if to >= from {
			to++
		}
		at := begin + int64(float64(span)*float64(entry)/float64(*fillEvents+1))
		amount, currency := int64(rng.ExpFloat64()*50_000)+1, "INR"
		if rng.Intn(10) == 0 {
			currency = "USD"
		}
		rows = append(rows, row{at, entry, last[from], -amount, ids[from], ids[to], "transfer", currency}, row{at, entry + 1, last[to], amount, ids[to], ids[from], "transfer", currency})
		last[from], last[to] = entry, entry+1
		if len(rows) >= maxBatch || entry+2 > int64(*fillEvents) {
			start := time.Now()
			if err := st.add(rows, func(*manifest) {}); err != nil {
				t.Fatal(err)
			}
			writing += time.Since(start)
			rows = rows[:0]
		}
	}
	start := time.Now()
	for merged := true; merged; {
		if merged, err = st.mergeOnce(); err != nil {
			t.Fatal(err)
		}
	}
	merging := time.Since(start)
	bytes, files := int64(0), st.now().Files
	for _, f := range files {
		bytes += f.Bytes
	}
	t.Logf("%d events, %d files, %.1f bytes per event; writing %.1f s, merging %.1f s", *fillEvents, len(files), float64(bytes)/float64(*fillEvents), writing.Seconds(), merging.Seconds())

	start = time.Now()
	s := &seen{}
	if err := st.each(s.load); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	var mem runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mem)
	runtime.KeepAlive(s)
	t.Logf("start of ingest: reading all files %.1f s, %d MB kept for %d accounts", took.Seconds(), mem.HeapAlloc>>20, len(s.last))
}
