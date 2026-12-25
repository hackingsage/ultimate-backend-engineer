package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"os"
	"slices"
	"time"
)

// row is one event of the ledger: money on one account.
type row struct {
	Time, Entry, Previous, Amount int64 // Time: microseconds since 1970
	Account, Other                [16]byte
	Kind, Currency                string
}

// magic begins and ends every file: the format's name, and its version.
const magic = "UBECOL01"

const blockRows = 1 << 16

var errDamaged = errors.New("damaged")

func damaged(name, format string, args ...any) error {
	return fmt.Errorf("%s: %w: %s", name, errDamaged, fmt.Sprintf(format, args...))
}

// ANCHOR: footer

// footer says where everything is. It's written last, because only then we know.
type footer struct {
	Day        string   `json:"day"`
	Rows       int      `json:"rows"`
	Accounts   piece    `json:"accounts"`
	Kinds      []string `json:"kinds"`
	Currencies []string `json:"currencies"`
	Blocks     []block  `json:"blocks"`
}

type block struct {
	Rows    int               `json:"rows"`
	MinTime int64             `json:"min_time"`
	MaxTime int64             `json:"max_time"`
	Columns map[string]column `json:"columns"`
}

// piece is a part of the file, with its checksum.
type piece struct {
	At   int64  `json:"at"`
	Size int64  `json:"size"`
	CRC  uint32 `json:"crc"`
}

type column struct {
	piece
	How   string `json:"how"`   // "distance": to base. "step": from the value before
	Width int    `json:"width"` // bytes for each number. 0: every value is base, and nothing is stored
	Base  int64  `json:"base"`
}

// ANCHOR_END: footer

// columnNames is the order in which they're stored.
var columnNames = []string{"time", "entry", "previous", "amount", "account", "other_account", "kind", "currency"}

func dayOf(micros int64) string { return time.UnixMicro(micros).UTC().Format(time.DateOnly) }

// ANCHOR: encode

// encode makes numbers small, and stores them in as few whole bytes as the largest one needs.
func encode(values []int64, how string) ([]byte, column) {
	c := column{How: how, Base: values[0]}
	if how == "distance" {
		c.Base = slices.Min(values)
	}
	small, largest := make([]uint64, len(values)), uint64(0)
	from := c.Base
	for i, v := range values {
		small[i] = uint64(v) - uint64(from) // wraps around, so that every distance fits into 64 bits
		largest = max(largest, small[i])
		if how == "step" {
			from = v
		}
	}
	for bits.Len64(largest) > 8*c.Width {
		c.Width = max(1, 2*c.Width) // 0, 1, 2, 4, 8
	}
	out := make([]byte, 0, len(values)*c.Width)
	for _, n := range small {
		switch c.Width {
		case 1:
			out = append(out, byte(n))
		case 2:
			out = binary.LittleEndian.AppendUint16(out, uint16(n))
		case 4:
			out = binary.LittleEndian.AppendUint32(out, uint32(n))
		case 8:
			out = binary.LittleEndian.AppendUint64(out, n)
		}
	}
	return out, c
}

// ANCHOR_END: encode

func decode(raw []byte, c column, rows int) ([]int64, error) {
	if c.How != "distance" && c.How != "step" || !slices.Contains([]int{0, 1, 2, 4, 8}, c.Width) || len(raw) != rows*c.Width {
		return nil, fmt.Errorf("%d rows stored as %q in %d bytes of width %d", rows, c.How, len(raw), c.Width)
	}
	out, from := make([]int64, rows), uint64(c.Base)
	for i := range out {
		var n uint64
		switch c.Width {
		case 1:
			n = uint64(raw[i])
		case 2:
			n = uint64(binary.LittleEndian.Uint16(raw[2*i:]))
		case 4:
			n = uint64(binary.LittleEndian.Uint32(raw[4*i:]))
		case 8:
			n = binary.LittleEndian.Uint64(raw[8*i:])
		}
		out[i] = int64(from + n)
		if c.How == "step" {
			from = uint64(out[i])
		}
	}
	return out, nil
}

// ANCHOR: write

// writeFile writes the rows of one day, sorted by time, and returns once they're on the disk. The name isn't safe yet: see store.
func writeFile(fs fsys, name string, rows []row) (fileInfo, error) {
	info := fileInfo{Rows: len(rows)}
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b row) int { return cmp.Or(cmp.Compare(a.Time, b.Time), cmp.Compare(a.Entry, b.Entry)) })
	foot := footer{Rows: len(rows), Kinds: []string{}, Currencies: []string{}, Blocks: []block{}}
	if len(rows) > 0 {
		info.MinTime, info.MaxTime = rows[0].Time, rows[len(rows)-1].Time
		foot.Day = dayOf(info.MinTime)
		if last := dayOf(info.MaxTime); last != foot.Day {
			return info, fmt.Errorf("rows of %s and %s don't belong into one file", foot.Day, last)
		}
	}
	info.Day = foot.Day

	out := []byte(magic)
	add := func(raw []byte) piece {
		p := piece{At: int64(len(out)), Size: int64(len(raw)), CRC: crc32.ChecksumIEEE(raw)}
		out = append(out, raw...)
		return p
	}

	// What repeats is stored once. The rows only hold its position in the list.
	var accounts [][16]byte
	for _, r := range rows {
		accounts = append(accounts, r.Account, r.Other)
		foot.Kinds, foot.Currencies = append(foot.Kinds, r.Kind), append(foot.Currencies, r.Currency)
	}
	slices.SortFunc(accounts, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	accounts = slices.Compact(accounts)
	slices.Sort(foot.Kinds)
	slices.Sort(foot.Currencies)
	foot.Kinds, foot.Currencies = slices.Compact(foot.Kinds), slices.Compact(foot.Currencies)
	var ids []byte
	position := make(map[[16]byte]int64, len(accounts))
	for i, a := range accounts {
		ids = append(ids, a[:]...)
		position[a] = int64(i)
	}
	foot.Accounts = add(ids)

	for part := range slices.Chunk(rows, blockRows) {
		b := block{Rows: len(part), MinTime: part[0].Time, MaxTime: part[len(part)-1].Time, Columns: map[string]column{}}
		values := make([]int64, len(part))
		for _, name := range columnNames {
			for i, r := range part {
				values[i] = r.number(name, position, foot)
			}
			how := "distance"
			if name == "time" {
				how = "step"
			}
			raw, c := encode(values, how)
			c.piece = add(raw)
			b.Columns[name] = c
		}
		foot.Blocks = append(foot.Blocks, b)
	}

	end, err := json.Marshal(foot)
	if err != nil {
		return info, err
	}
	out = append(out, end...)
	out = binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(end))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(end)))
	out = append(out, magic...)
	info.Bytes = int64(len(out))
	return info, writeSynced(fs, name, out)
}

// ANCHOR_END: write

func (r row) number(column string, position map[[16]byte]int64, foot footer) int64 {
	in := func(list []string, s string) int64 { i, _ := slices.BinarySearch(list, s); return int64(i) }
	switch column {
	case "time":
		return r.Time
	case "entry":
		return r.Entry
	case "previous":
		return r.Previous
	case "amount":
		return r.Amount
	case "account":
		return position[r.Account]
	case "other_account":
		return position[r.Other]
	case "kind":
		return in(foot.Kinds, r.Kind)
	case "currency":
		return in(foot.Currencies, r.Currency)
	}
	panic("no such column: " + column)
}

// ANCHOR: write_synced
func writeSynced(fs fsys, name string, data []byte) error {
	f, err := fs.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_RDWR)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// ANCHOR_END: write_synced

func readAll(fs fsys, name string) ([]byte, error) {
	f, err := fs.OpenFile(name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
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

// ANCHOR: read

// readFile checks a whole file and returns its rows. A file with a single wrong bit is an error, never a wrong number.
func readFile(fs fsys, name string) ([]row, error) {
	data, err := readAll(fs, name)
	if err != nil {
		return nil, err
	}
	foot, body, err := readFooter(data)
	if err != nil {
		return nil, damaged(name, "%v", err)
	}
	// The pieces must follow one another without a gap: then every byte has a checksum.
	at := int64(len(magic))
	take := func(p piece) ([]byte, error) {
		if p.At != at || p.Size < 0 || p.Size > int64(len(body))-at {
			return nil, fmt.Errorf("a piece of %d bytes at %d, but the last one ended at %d", p.Size, p.At, at)
		}
		raw := body[at : at+p.Size]
		at += p.Size
		if crc32.ChecksumIEEE(raw) != p.CRC {
			return nil, fmt.Errorf("wrong checksum at %d", p.At)
		}
		return raw, nil
	}
	ids, err := take(foot.Accounts)
	if err != nil {
		return nil, damaged(name, "accounts: %v", err)
	}
	if len(ids)%16 != 0 {
		return nil, damaged(name, "accounts: %d bytes", len(ids))
	}

	var rows []row
	last := int64(math.MinInt64)
	for i, b := range foot.Blocks {
		if b.Rows < 1 || b.Rows > blockRows || len(b.Columns) != len(columnNames) {
			return nil, damaged(name, "block %d has %d rows and %d columns", i, b.Rows, len(b.Columns))
		}
		columns := map[string][]int64{}
		for _, column := range columnNames {
			c, ok := b.Columns[column]
			if !ok {
				return nil, damaged(name, "block %d has no column %s", i, column)
			}
			raw, err := take(c.piece)
			if err == nil {
				columns[column], err = decode(raw, c, b.Rows)
			}
			if err != nil {
				return nil, damaged(name, "block %d, %s: %v", i, column, err)
			}
		}
		times := columns["time"]
		if times[0] != b.MinTime || times[b.Rows-1] != b.MaxTime || times[0] < last || !slices.IsSorted(times) ||
			dayOf(times[0]) != foot.Day || dayOf(b.MaxTime) != foot.Day {
			return nil, damaged(name, "block %d: its times aren't what the end of the file says", i)
		}
		last = b.MaxTime
		for column, length := range map[string]int{"account": len(ids) / 16, "other_account": len(ids) / 16, "kind": len(foot.Kinds), "currency": len(foot.Currencies)} {
			if slices.Min(columns[column]) < 0 || slices.Max(columns[column]) >= int64(length) {
				return nil, damaged(name, "block %d, %s: not in the list", i, column)
			}
		}
		for n := range b.Rows {
			rows = append(rows, row{Time: times[n], Entry: columns["entry"][n], Previous: columns["previous"][n], Amount: columns["amount"][n],
				Account: [16]byte(ids[16*columns["account"][n]:]), Other: [16]byte(ids[16*columns["other_account"][n]:]),
				Kind: foot.Kinds[columns["kind"][n]], Currency: foot.Currencies[columns["currency"][n]]})
		}
	}
	if at != int64(len(body)) || len(rows) != foot.Rows {
		return nil, damaged(name, "%d rows until %d, but there should be %d until %d", len(rows), at, foot.Rows, len(body))
	}
	return rows, nil
}

// ANCHOR_END: read

// readFooter returns the end of the file, and everything before it.
func readFooter(data []byte) (foot footer, body []byte, err error) {
	tail := 8 + len(magic) // checksum, length, magic
	if len(data) < len(magic)+tail || string(data[:len(magic)]) != magic || string(data[len(data)-len(magic):]) != magic {
		return foot, nil, errors.New("not a column file of a version we know, or not a whole one")
	}
	end := len(data) - tail
	size := int64(binary.LittleEndian.Uint32(data[end+4:]))
	if size > int64(end-len(magic)) {
		return foot, nil, errors.New("the end of the file is longer than the file")
	}
	raw := data[end-int(size) : end]
	if crc32.ChecksumIEEE(raw) != binary.LittleEndian.Uint32(data[end:]) {
		return foot, nil, errors.New("wrong checksum at the end")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&foot); err != nil {
		return foot, nil, err
	}
	return foot, data[:end-int(size)], nil
}
