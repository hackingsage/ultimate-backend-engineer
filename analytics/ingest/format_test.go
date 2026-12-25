package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "write the sample files again")

// noon is the middle of a day, in microseconds.
var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC).UnixMicro()

func id(n int) (out [16]byte) {
	out[0], out[14], out[15] = 1, byte(n>>8), byte(n)
	return out
}

func randomRows(rng *rand.Rand, n int) []row {
	var out []row
	for i := range n {
		amount := rng.Int63n(1 << (1 + rng.Intn(40)))
		if rng.Intn(2) == 0 {
			amount = -amount
		}
		out = append(out, row{Time: noon + rng.Int63n(3600e6), Entry: int64(i + 1), Previous: int64(rng.Intn(i + 1)), Amount: amount,
			Account: id(rng.Intn(300)), Other: id(rng.Intn(300)), Kind: []string{"transfer", "deposit"}[rng.Intn(2)], Currency: []string{"INR", "USD", "EUR"}[rng.Intn(3)]})
	}
	return out
}

func extremeRows() []row {
	day := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	return []row{
		{day.UnixMicro(), 1, 0, math.MinInt64, id(1), id(2), "transfer", "INR"},
		{day.UnixMicro(), math.MaxInt64, math.MaxInt64 - 1, math.MaxInt64, id(2), id(1), "transfer", "USD"},
		{day.Add(24*time.Hour).UnixMicro() - 1, 3, 1, -1, id(1), id(3), "deposit", "INR"},
	}
}

func inOrder(rows []row) []row {
	return slices.SortedFunc(slices.Values(rows), func(a, b row) int {
		if a.Time != b.Time {
			return int(max(-1, min(1, a.Time-b.Time)))
		}
		return int(max(-1, min(1, a.Entry-b.Entry)))
	})
}

func TestRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	name := filepath.Join(t.TempDir(), "x.col")
	for what, rows := range map[string][]row{
		"none": nil, "one": randomRows(rng, 1), "a full block": randomRows(rng, blockRows), "one more": randomRows(rng, blockRows+1), "extreme": extremeRows(),
	} {
		info, err := writeFile(osFS{}, name, rows)
		if err != nil {
			t.Fatal(what, err)
		}
		got, err := readFile(osFS{}, name)
		if err != nil {
			t.Fatal(what, err)
		}
		if want := inOrder(rows); !slices.Equal(got, want) {
			t.Errorf("%s: %d rows came back differently", what, len(want))
		}
		st, _ := os.Stat(name)
		if info.Rows != len(rows) || info.Bytes != st.Size() || len(rows) > 0 && (info.Day != "2026-12-24" || info.MinTime != got[0].Time || info.MaxTime != got[len(got)-1].Time) {
			t.Errorf("%s: %+v", what, info)
		}
	}
	two := []row{{Time: noon}, {Time: noon + 24*3600e6}}
	if _, err := writeFile(osFS{}, name, two); err == nil {
		t.Error("rows of two days went into one file")
	}
}

func TestWidths(t *testing.T) {
	for _, c := range []struct {
		values []int64
		width  int
	}{
		{[]int64{7, 7, 7}, 0}, {[]int64{-1, 254}, 1}, {[]int64{-1, 255}, 2}, {[]int64{0, 1 << 16}, 4}, {[]int64{0, 1 << 32}, 8},
		{[]int64{math.MinInt64, math.MaxInt64}, 8},
	} {
		for _, how := range []string{"distance", "step"} {
			raw, col := encode(c.values, how)
			got, err := decode(raw, col, len(c.values))
			if err != nil || col.Width != c.width || !slices.Equal(got, c.values) {
				t.Errorf("%v as %s: width %d, came back as %v, %v", c.values, how, col.Width, got, err)
			}
		}
	}
}

// ANCHOR: test_flipped_bits
func TestEveryFlippedBit(t *testing.T) {
	fs := newCrashFS(1)
	if _, err := writeFile(fs, "d/x.col", randomRows(rand.New(rand.NewSource(2)), 20)); err != nil {
		t.Fatal(err)
	}
	good, err := readAll(fs, "d/x.col")
	if err != nil {
		t.Fatal(err)
	}
	try := func(what string, at int, data []byte) {
		if err := writeSynced(fs, "d/y.col", data); err != nil {
			t.Fatal(err)
		}
		if _, err := readFile(fs, "d/y.col"); !errors.Is(err, errDamaged) {
			t.Fatalf("%s at %d: %v", what, at, err)
		}
	}
	for at := range good {
		for bit := range 8 {
			bad := bytes.Clone(good)
			bad[at] ^= 1 << bit
			try("a flipped bit", at, bad)
		}
		try("cut off", at, good[:at])
	}
}

// ANCHOR_END: test_flipped_bits

// The samples are what Python's tests read. If this fails, the format has changed: then its version must change too.
func TestSamplesAreCurrent(t *testing.T) {
	for name, rows := range map[string][]row{"none": nil, "extreme": extremeRows(), "thousand": randomRows(rand.New(rand.NewSource(3)), 1000)} {
		file, list := "../testdata/"+name+".col", "../testdata/"+name+".json"
		fresh := filepath.Join(t.TempDir(), "x.col")
		if *update {
			fresh = file
		}
		if _, err := writeFile(osFS{}, fresh, rows); err != nil {
			t.Fatal(err)
		}
		type line struct {
			Time, Entry, Previous, Amount  int64
			Account, Other, Kind, Currency string
		}
		lines := []line{}
		for _, r := range inOrder(rows) {
			lines = append(lines, line{r.Time, r.Entry, r.Previous, r.Amount, hex.EncodeToString(r.Account[:]), hex.EncodeToString(r.Other[:]), r.Kind, r.Currency})
		}
		want, _ := json.MarshalIndent(lines, "", " ")
		if *update {
			if err := os.WriteFile(list, want, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		a, err1 := os.ReadFile(file)
		b, err2 := os.ReadFile(fresh)
		had, err3 := os.ReadFile(list)
		if err := errors.Join(err1, err2, err3); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) || !bytes.Equal(had, want) {
			t.Errorf("%s isn't what we write today. Run: go test -run Samples . -update", name)
		}
	}
}
