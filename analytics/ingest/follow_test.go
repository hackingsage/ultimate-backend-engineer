package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBroker answers like the real one, and can do what the real one can't be made to: choose the times, and forget at once.
type fakeBroker struct {
	*httptest.Server
	mu         sync.Mutex
	partitions [][]fakeEvent
	oldest     []int
	away       bool
	slow       map[int]time.Duration // answers of these partitions take this long
	most       int                   // events in one answer
}

type fakeEvent struct {
	Offset int             `json:"offset"`
	Time   time.Time       `json:"time"`
	Value  json.RawMessage `json:"value"`
}

func newFakeBroker(t *testing.T, partitions int) *fakeBroker {
	b := &fakeBroker{partitions: make([][]fakeEvent, partitions), oldest: make([]int, partitions), slow: map[int]time.Duration{}, most: 500}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /topics/ledger.entries/partitions/{partition}/events", func(w http.ResponseWriter, r *http.Request) {
		p, _ := strconv.Atoi(r.PathValue("partition"))
		offset, _ := strconv.Atoi(r.FormValue("offset"))
		wait, _ := strconv.Atoi(r.FormValue("wait_ms"))
		over := time.Now().Add(time.Duration(wait) * time.Millisecond)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.sleep(b.slow[p])
		for {
			switch {
			case b.away:
				answer(w, 503, map[string]any{"code": "unavailable"})
				return
			case p >= len(b.partitions):
				answer(w, 404, map[string]any{"code": "no_partition"})
				return
			case offset > len(b.partitions[p]):
				answer(w, 422, map[string]any{"code": "beyond_end", "next": len(b.partitions[p])})
				return
			case offset < b.oldest[p]:
				answer(w, 410, map[string]any{"code": "gone", "oldest": b.oldest[p]})
				return
			case offset < len(b.partitions[p]) || time.Now().After(over) || r.Context().Err() != nil:
				events := b.partitions[p][offset:]
				if r.FormValue("max_bytes") == "1" {
					events = events[:min(1, len(events))]
				}
				answer(w, 200, map[string]any{"events": events[:min(b.most, len(events))]})
				return
			}
			b.sleep(2 * time.Millisecond)
		}
	})
	mux.HandleFunc("GET /topics/ledger.entries/partitions/{partition}", func(w http.ResponseWriter, r *http.Request) {
		p, _ := strconv.Atoi(r.PathValue("partition"))
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case b.away:
			answer(w, 503, map[string]any{"code": "unavailable"})
		case p >= len(b.partitions):
			answer(w, 404, map[string]any{"code": "no_partition"})
		default:
			answer(w, 200, map[string]any{"oldest": b.oldest[p], "next": len(b.partitions[p])})
		}
	})
	b.Server = httptest.NewServer(mux)
	t.Cleanup(b.Close)
	return b
}

func answer(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// sleep lets others in meanwhile.
func (b *fakeBroker) sleep(d time.Duration) {
	b.mu.Unlock()
	time.Sleep(d)
	b.mu.Lock()
}

func (b *fakeBroker) do(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
}

// got puts events into a partition, as if they had come at that time.
func (b *fakeBroker) got(p int, at time.Time, rows ...row) {
	b.do(func() {
		for _, r := range rows {
			b.partitions[p] = append(b.partitions[p], fakeEvent{len(b.partitions[p]), at, valueOf(r)})
		}
	})
}

func valueOf(r row) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"entry": r.Entry, "previous": r.Previous, "account": formatID(r.Account), "transfer": formatID(id(7)), "kind": r.Kind,
		"amount": r.Amount, "currency": r.Currency, "balance_after": 1, "other_account": formatID(r.Other), "time": time.UnixMicro(r.Time).UTC()})
	return raw
}

// ledger makes up events that follow one another.
type ledger struct {
	entry int64
	last  map[[16]byte]int64
	made  []row
}

func (l *ledger) make(account int, at time.Time) row {
	if l.last == nil {
		l.last = map[[16]byte]int64{}
	}
	l.entry++
	a := id(account)
	r := row{Time: at.UnixMicro(), Entry: l.entry, Previous: l.last[a], Amount: -l.entry, Account: a, Other: id(999), Kind: "transfer", Currency: "INR"}
	l.last[a] = l.entry
	l.made = append(l.made, r)
	return r
}

func (l *ledger) some(n, accounts int) []row {
	from := len(l.made)
	for i := range n {
		l.make(i%accounts, time.Now())
	}
	return slices.Clone(l.made[from:])
}

// running is a follower that can be stopped.
type running struct {
	*follower
	t     *testing.T
	stop  context.CancelFunc
	ended chan struct{}
	err   error
	said  *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

const quick = 30 * time.Millisecond

func start(t *testing.T, fs fsys, cfg config, every time.Duration) (*running, error) {
	t.Helper()
	st, err := openStore(fs, cfg.dir)
	if err != nil {
		return nil, err
	}
	r := &running{t: t, ended: make(chan struct{}), said: &lockedBuffer{}}
	if r.follower, err = newFollower(cfg, fs, st, slog.New(slog.NewTextHandler(r.said, nil))); err != nil {
		st.close()
		return nil, err
	}
	r.every = every
	ctx, stop := context.WithCancel(context.Background())
	r.stop = stop
	go func() {
		defer close(r.ended)
		r.err = r.run(ctx)
		st.close()
	}()
	t.Cleanup(func() { stop(); <-r.ended })
	return r, nil
}

func mustStart(t *testing.T, cfg config) *running {
	t.Helper()
	r, err := start(t, osFS{}, cfg, quick)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *running) end() {
	r.t.Helper()
	r.stop()
	if <-r.ended; r.err != nil {
		r.t.Fatal(r.err)
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for over := time.Now().Add(20 * time.Second); !f(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(over) {
			t.Fatal("waited in vain until ", what)
		}
	}
}

// until waits for a manifest.
func (r *running) until(what string, f func(m manifest) bool) manifest {
	r.t.Helper()
	eventually(r.t, what, func() bool {
		select {
		case <-r.ended:
			r.t.Fatalf("it ended before %s: %v", what, r.err)
		default:
		}
		return f(r.st.now())
	})
	return r.st.now()
}

func rowsIn(m manifest) (n int) {
	for _, f := range m.Files {
		n += f.Rows
	}
	return n
}

func (r *running) untilRows(n int) manifest {
	r.t.Helper()
	return r.until(fmt.Sprint(n, " rows"), func(m manifest) bool { return rowsIn(m) >= n })
}

// stopsWith waits until it ends by itself.
func (r *running) stopsWith(text string) {
	r.t.Helper()
	select {
	case <-r.ended:
	case <-time.After(20 * time.Second):
		r.t.Fatalf("it goes on, and should stop with %q", text)
	}
	if r.err == nil || !strings.Contains(r.err.Error(), text) {
		r.t.Fatalf("it stopped with %v, and should with %q", r.err, text)
	}
}

// sameRows says whether the files have exactly these events, each once.
func sameRows(t *testing.T, fs fsys, dir string, want []row) manifest {
	t.Helper()
	st, err := openStore(fs, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var got []row
	if err := st.each(func(rows []row) { got = append(got, rows...) }); err != nil {
		t.Fatal(err)
	}
	byEntry := func(a, b row) int { return int(a.Entry - b.Entry) }
	slices.SortFunc(got, byEntry)
	if want = slices.SortedFunc(slices.Values(want), byEntry); !slices.Equal(got, want) {
		have := map[int64]int{}
		for _, r := range got {
			have[r.Entry]++
		}
		missing, twice := 0, 0
		for _, r := range want {
			if have[r.Entry] == 0 {
				missing++
			} else if have[r.Entry] > 1 {
				twice++
			}
		}
		t.Fatalf("%d events in the files instead of %d: %d missing, %d more than once", len(got), len(want), missing, twice)
	}
	return st.now()
}

func configFor(t *testing.T, url string) config {
	return config{dir: filepath.Join(t.TempDir(), "files"), broker: url, topic: "ledger.entries"}
}

// realBroker is the program from broker/, which can be killed and started again at the same address.
type realBroker struct {
	t                            *testing.T
	program, folder, config, url string
	cmd                          *exec.Cmd
	died                         chan struct{}
}

func build(t *testing.T, dir string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "program.exe")
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = dir
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, msg)
	}
	return out
}

// freeAddr is below 32768, from where the system takes ports for outgoing connections: a program must be able to come back to it.
func freeAddr(t *testing.T) string {
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+rand.Intn(12000))
		if ln, err := net.Listen("tcp", addr); err == nil {
			ln.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

func newRealBroker(t *testing.T, partitions int) *realBroker {
	t.Helper()
	b := &realBroker{t: t, program: build(t, "../../broker"), folder: t.TempDir()}
	b.config = filepath.Join(b.folder, "broker.json")
	addr := freeAddr(t)
	b.url = "http://" + addr
	raw, _ := json.Marshal(map[string]any{"addr": addr, "data_dir": filepath.Join(b.folder, "data"), "read_password": "r", "write_password": "w",
		"topics": []any{map[string]any{"name": "ledger.entries", "partitions": partitions}}})
	if err := os.WriteFile(b.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b.start()
	t.Cleanup(b.kill)
	return b
}

func (b *realBroker) start() {
	b.t.Helper()
	b.died = make(chan struct{})
	close(b.died)
	eventually(b.t, "the broker answers", func() bool {
		if isClosed(b.died) { // right after a kill, the system may still hold on to the port
			b.cmd, b.died = exec.Command(b.program, "serve", b.config), make(chan struct{})
			if err := b.cmd.Start(); err != nil {
				b.t.Fatal(err)
			}
			go func(cmd *exec.Cmd, died chan struct{}) { cmd.Wait(); close(died) }(b.cmd, b.died)
		}
		time.Sleep(20 * time.Millisecond)
		resp, err := http.Get(b.url + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil
	})
}

func (b *realBroker) kill() {
	b.cmd.Process.Kill()
	<-b.died
}

func (b *realBroker) send(rows ...row) error {
	type keyed struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	var events []keyed
	for _, r := range rows {
		events = append(events, keyed{formatID(r.Account), valueOf(r)})
	}
	body, _ := json.Marshal(map[string]any{"events": events})
	req, _ := http.NewRequest("POST", b.url+"/topics/ledger.entries/events", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer w")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%d %s", resp.StatusCode, msg)
	}
	return nil
}

func (b *realBroker) mustSend(rows ...row) {
	b.t.Helper()
	if err := b.send(rows...); err != nil {
		b.t.Fatal(err)
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestPosition(t *testing.T) {
	t.Run("a power cut at every step", func(t *testing.T) {
		b, l, fs := newRealBroker(t, 3), &ledger{}, newCrashFS(1)
		cfg := configFor(t, b.url)
		cfg.password = "r"
		useful, before := 0, 0
		for n := 1; n <= 90; n++ {
			fs.cutAfter(n)
			r, err := start(t, fs, cfg, 5*time.Millisecond)
			for err == nil && !isClosed(r.ended) {
				b.mustSend(l.some(3, 7)...)
				time.Sleep(time.Millisecond)
			}
			fs.crash()
			st, err := openStore(fs, cfg.dir)
			if err != nil {
				t.Fatal(n, err)
			}
			if now := rowsIn(st.now()); now > before {
				useful, before = useful+1, now
			}
			st.close()
		}
		r, err := start(t, fs, cfg, quick)
		if err != nil {
			t.Fatal(err)
		}
		r.untilRows(len(l.made))
		r.end()
		m := sameRows(t, fs, cfg.dir, l.made)
		if len(m.Holes)+len(m.Losses) > 0 || useful < 30 {
			t.Errorf("holes %v, losses %v, and only %d runs saved something", m.Holes, m.Losses, useful)
		}
	})

	t.Run("the program is killed", func(t *testing.T) {
		b, l, program := newRealBroker(t, 4), &ledger{}, build(t, ".")
		cfg := configFor(t, b.url)
		addr := freeAddr(t)
		var cmd *exec.Cmd
		run := func() {
			cmd = exec.Command(program)
			cmd.Env = append(os.Environ(), "ANALYTICS_DIR="+cfg.dir, "BROKER_URL="+b.url, "BROKER_PASSWORD=r", "METRICS_ADDR="+addr)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		}
		kill := func() { cmd.Process.Kill(); cmd.Wait() }
		over, sent := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(sent)
			for !isClosed(over) {
				for rows := l.some(20, 50); b.send(rows...) != nil; { // again until the broker has them, as the ledger does
					time.Sleep(10 * time.Millisecond)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		run()
		for i := range 15 {
			time.Sleep(time.Duration(900+rand.Intn(1000)) * time.Millisecond)
			kill()
			if i%4 == 0 {
				b.kill()
				b.start()
			}
			run()
		}
		close(over)
		<-sent
		defer kill()
		eventually(t, "the program has saved everything", func() bool {
			resp, err := http.Get("http://" + addr + "/metrics")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			text, _ := io.ReadAll(resp.Body)
			return strings.Contains(string(text), fmt.Sprintf("\ningest_rows %d\n", len(l.made)))
		})
		kill()
		if m := sameRows(t, osFS{}, cfg.dir, l.made); len(m.Holes)+len(m.Losses) > 0 {
			t.Errorf("holes %v, losses %v", m.Holes, m.Losses)
		}
	})
}

func TestLoss(t *testing.T) {
	b, l, cfg := newFakeBroker(t, 2), &ledger{}, config{}
	cfg = configFor(t, b.URL)
	at := func(minutes int) time.Time { return time.UnixMicro(noon).Add(time.Duration(minutes) * time.Minute) }
	// The first start: partition 0 has forgotten two of three, partition 1 is empty.
	for i := range 3 {
		b.got(0, at(i), l.make(1, at(i)))
	}
	b.do(func() { b.oldest[0] = 2 })
	r := mustStart(t, cfg)
	m := r.untilRows(1)
	if len(m.Losses) != 1 || m.Losses[0].Partition != 0 || m.Losses[0].From != nil || m.Losses[0].To != at(2).UnixMicro() {
		t.Fatalf("losses at the first start: %+v", m.Losses)
	}
	if len(m.Holes) != 1 || m.Holes[0].From != nil || m.Holes[0].To != at(2).UnixMicro()+margin {
		t.Fatalf("holes at the first start: %+v", m.Holes)
	}
	r.end()

	// While we're away, a segment goes that ends exactly where we've read to. Nothing is lost.
	b.do(func() { b.oldest[0] = 3 })
	b.got(0, at(10), l.make(1, at(10)))
	r = mustStart(t, cfg)
	if m = r.untilRows(2); len(m.Losses) != 1 {
		t.Fatalf("losses though nothing was lost: %+v", m.Losses)
	}
	r.end()

	// Now two of an account that has no news later. Only the loss tells.
	b.got(0, at(100), l.make(2, at(100)), l.make(2, at(100)))
	b.got(0, at(120), l.make(1, at(120)))
	b.do(func() { b.oldest[0] = 6 })
	r = mustStart(t, cfg)
	m = r.untilRows(3)
	if len(m.Losses) != 2 || m.Losses[1].From == nil || *m.Losses[1].From != at(10-60).UnixMicro() || m.Losses[1].To != at(120).UnixMicro() || len(m.Holes) != 1 {
		t.Fatalf("losses %+v, holes %+v", m.Losses, m.Holes)
	}

	// Everything is deleted, and nothing came after it.
	b.do(func() { b.away = true })
	before := time.Now().UnixMicro()
	b.got(0, at(130), l.make(1, at(130)))
	b.do(func() { b.oldest[0], b.away = 8, false })
	m = r.until("a third loss", func(m manifest) bool { return len(m.Losses) == 3 })
	if m.Losses[2].To < before || m.Partitions[0].Next != 8 || !strings.Contains(r.said.String(), "EVENTS LOST") {
		t.Fatalf("%+v %+v", m.Losses[2], m.Partitions)
	}
}

func TestRepaired(t *testing.T) {
	b, l := newFakeBroker(t, 2), &ledger{}
	cfg := configFor(t, b.URL)
	lost := []row{l.make(1, time.Now()), l.make(2, time.Now())}
	b.got(0, time.Now(), lost...)
	b.got(0, time.Now(), l.make(1, time.Now()))
	b.do(func() { b.oldest[0] = 2 })
	r := mustStart(t, cfg)
	r.untilRows(1)

	ask := func() {
		t.Setenv("ANALYTICS_DIR", cfg.dir)
		if err := run(context.Background(), []string{"repaired"}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	accepted := func() bool { _, err := os.Stat(filepath.Join(cfg.dir, "repaired")); return os.IsNotExist(err) }

	// While the broker is away, the request waits.
	b.do(func() { b.away = true })
	ask()
	time.Sleep(10 * quick)
	if accepted() || len(r.st.now().Losses) != 1 {
		t.Fatal("a request was accepted that nobody could answer")
	}
	// What was sent again is there, but the partition gives it slowly. Until it's saved, the loss stays.
	b.do(func() { b.slow[1] = 500 * time.Millisecond })
	b.got(1, time.Now(), lost...)
	b.do(func() { b.away = false })
	r.until("clear_at", func(m manifest) bool { return len(m.Losses) == 1 && m.Losses[0].ClearAt != nil || rowsIn(m) == 3 })
	m := r.st.now()
	if len(m.Losses) != 1 || !slices.Equal(m.Losses[0].ClearAt, []int64{3, 2}) || !accepted() {
		t.Fatalf("asked, and nothing saved yet: %+v, accepted: %v", m.Losses, accepted())
	}
	m = r.until("no losses", func(m manifest) bool { return len(m.Losses) == 0 })
	if rowsIn(m) != 3 || len(m.Holes) != 0 {
		t.Fatalf("the loss was forgotten with %d rows and holes %v", rowsIn(m), m.Holes)
	}
	// Without a loss, it does no harm.
	ask()
	eventually(t, "it's accepted", accepted)
	r.end()
	sameRows(t, osFS{}, cfg.dir, l.made)
}

func TestOtherBroker(t *testing.T) {
	const message = "ingest restart"
	for what, more := range map[string]int{"smaller": -50, "already larger": 200} {
		for _, stopped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, while ingest is stopped: %v", what, stopped), func(t *testing.T) {
				b, l := newRealBroker(t, 2), &ledger{}
				// The other one, with other events of the same accounts, made ready in its own folder.
				other := newRealBroker(t, 2)
				second := &ledger{entry: 1000}
				other.mustSend(second.some(100+more, 10)...)
				other.kill()

				cfg := configFor(t, b.url)
				cfg.password = "r"
				b.mustSend(l.some(100, 10)...)
				r := mustStart(t, cfg)
				last := r.untilRows(100).Partitions[0].Last
				if stopped {
					r.end()
				}
				b.kill()
				if err := os.RemoveAll(filepath.Join(b.folder, "data")); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(other.folder, "data"), filepath.Join(b.folder, "data")); err != nil {
					t.Fatal(err)
				}
				b.start()
				if stopped {
					r = mustStart(t, cfg)
				}
				r.stopsWith(message)

				if err := restart(context.Background(), cfg, osFS{}); err != nil {
					t.Fatal(err)
				}
				r = mustStart(t, cfg)
				m := r.untilRows(200 + more)
				if len(m.Losses) != 2 || *m.Losses[0].From != last.Time-lossMargin || m.Losses[0].To <= last.Time {
					t.Errorf("losses after the restart: %+v", m.Losses)
				}
				r.end()
				sameRows(t, osFS{}, cfg.dir, append(l.made, second.made...))
			})
		}
	}

	// The connection breaks while we wait for news, and the next one already leads to the other broker. Go's client hides that.
	t.Run("exchanged without an error", func(t *testing.T) {
		b, l := newFakeBroker(t, 1), &ledger{}
		b.got(0, time.Now(), l.some(5, 2)...)
		r, err := start(t, osFS{}, configFor(t, b.URL), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		r.untilRows(5)
		time.Sleep(300 * time.Millisecond) // it waits for news
		second := &ledger{entry: 1000}
		b.do(func() { b.partitions[0] = nil })
		b.got(0, time.Now(), second.some(20, 2)...)
		b.CloseClientConnections()
		r.stopsWith(message)
		sameRows(t, osFS{}, r.cfg.dir, l.made)
	})

	t.Run("more partitions", func(t *testing.T) {
		b := newFakeBroker(t, 1)
		r := mustStart(t, configFor(t, b.URL))
		r.until("the first manifest", func(m manifest) bool { return len(m.Partitions) == 1 })
		r.end()
		b.do(func() { b.partitions, b.oldest = make([][]fakeEvent, 2), make([]int, 2) })
		mustStart(t, r.cfg).stopsWith(message)
	})

	t.Run("restart takes back older requests", func(t *testing.T) {
		b, l := newFakeBroker(t, 1), &ledger{}
		cfg := configFor(t, b.URL)
		if err := restart(context.Background(), cfg, osFS{}); err == nil {
			t.Error("restart accepted an empty folder")
		}
		b.got(0, time.Now(), l.some(5, 2)...)
		r := mustStart(t, cfg)
		r.untilRows(5)
		r.end()
		os.WriteFile(filepath.Join(cfg.dir, "repaired"), nil, 0o600)
		if err := restart(context.Background(), cfg, osFS{}); err != nil {
			t.Fatal(err)
		}
		r = mustStart(t, cfg)
		m := r.until("everything is read again", func(m manifest) bool { return m.Partitions[0].Next == 5 })
		time.Sleep(5 * quick)
		if m = r.st.now(); len(m.Losses) != 1 || rowsIn(m) != 5 || r.repeats.Load() != 5 {
			t.Errorf("%+v, %d rows, %d repeats", m.Losses, rowsIn(m), r.repeats.Load())
		}
	})
}

func (r *running) promised() int64 {
	return readComplete(r.fs, filepath.Join(r.cfg.dir, "complete.json"))
}

func TestCompleteUntil(t *testing.T) {
	t.Run("caught up, behind, away", func(t *testing.T) {
		b, l := newFakeBroker(t, 2), &ledger{}
		cfg := configFor(t, b.URL)
		r := mustStart(t, cfg)
		// Caught up: 15 seconds before the last look, though nothing ever came.
		fresh := func() bool { late := time.Now().UnixMicro() - r.promised() - margin; return late >= 0 && late < 1e6 }
		eventually(t, "it's caught up", fresh)
		r.end()

		// Behind: partition 0 has old events, and gives only the first 500 before it gets slow.
		stood := r.promised()
		began := time.Now().Add(5 * time.Second)
		b.got(0, began, l.some(500, 5)...)
		b.got(0, began.Add(time.Second), l.some(500, 5)...)
		b.do(func() { b.slow[0] = time.Second })
		r = mustStart(t, cfg)
		time.Sleep(500 * time.Millisecond)
		if got := r.promised(); got != stood {
			t.Errorf("nothing was read from partition 0 yet, and the promise moved by %d", got-stood)
		}
		r.untilRows(1000)
		b.do(func() { b.slow[0] = 0 })
		eventually(t, "it's caught up again", fresh)

		// Away: it stands still.
		b.do(func() { b.away = true })
		time.Sleep(200 * time.Millisecond)
		stood = r.promised()
		time.Sleep(500 * time.Millisecond)
		if got := r.promised(); got != stood {
			t.Errorf("the broker is away, and the promise moved by %d", got-stood)
		}
		if n := strings.Count(r.said.String(), "the broker is away"); n != 1 {
			t.Errorf("said %d times that the broker is away", n)
		}
		b.do(func() { b.away = false })
		eventually(t, "it's caught up after the broker is back", fresh)
	})

	// One partition holds old events back. The promise mustn't pass the first of them, whatever the other one does.
	t.Run("the slowest partition decides", func(t *testing.T) {
		b, l := newFakeBroker(t, 2), &ledger{}
		old := time.Now().Add(-time.Hour)
		b.got(0, old, l.some(500, 5)...)
		b.got(0, old.Add(time.Minute), l.some(500, 5)...)
		cfg := configFor(t, b.URL)
		r := mustStart(t, cfg)
		b.do(func() { b.slow[0] = 400 * time.Millisecond })
		for over := false; !over; time.Sleep(time.Millisecond) {
			promised := r.promised() // before the manifest, as serve does
			m := r.st.now()
			over = rowsIn(m) == 1000
			if !over && promised > old.Add(time.Minute).UnixMicro()-margin {
				t.Fatal("promised more than what's saved, with ", rowsIn(m), " rows")
			}
		}
		for range 5 { // the other one goes on meanwhile
			b.got(1, time.Now(), l.make(1, time.Now()))
			rows := rowsIn(r.st.now())
			r.untilRows(rows + 1)
		}
	})

	// Power cuts at every step: what was promised is in the files, and the promise never goes back.
	t.Run("never ahead of what's saved", func(t *testing.T) {
		b, l, fs := newFakeBroker(t, 2), &ledger{}, newCrashFS(2)
		cfg := configFor(t, b.URL)
		b.most = 20                              // so that there's always more: nothing would be written after the last one, and the power never go off
		clock := time.Now().Add(-48 * time.Hour) // the broker got everything long ago
		for i := range 60_000 {
			clock = clock.Add(2 * time.Second)
			b.got(i%2, clock, l.make(i%9, clock))
		}
		before, moved := int64(0), 0
		for n := 1; n <= 70; n++ {
			fs.cutAfter(n)
			if r, err := start(t, fs, cfg, time.Millisecond); err == nil {
				eventually(t, "the power goes off", func() bool { return isClosed(r.ended) })
			}
			fs.crash()
			promised := readComplete(fs, filepath.Join(cfg.dir, "complete.json"))
			if promised > 0 && promised < before {
				t.Fatalf("cut %d: the promise went back by %d", n, before-promised)
			}
			if promised > before {
				before, moved = promised, moved+1
			}
			st, err := openStore(fs, cfg.dir)
			if err != nil {
				t.Fatal(err)
			}
			there := map[int64]bool{}
			st.each(func(rows []row) {
				for _, r := range rows {
					there[r.Entry] = true
				}
			})
			st.close()
			for _, r := range l.made {
				if r.Time < promised && !there[r.Entry] {
					t.Fatalf("cut %d: complete until %d, and entry %d of %d isn't there", n, promised, r.Entry, r.Time)
				}
			}
		}
		if moved < 10 {
			t.Errorf("the promise moved only %d times", moved)
		}
	})
}

func TestLate(t *testing.T) {
	b, l := newFakeBroker(t, 1), &ledger{}
	cfg := configFor(t, b.URL)
	r := mustStart(t, cfg)
	eventually(t, "something is promised", func() bool { return r.promised() > 0 })
	b.got(0, time.Now(), l.make(1, time.Now()))
	late := l.make(1, time.Now().Add(-time.Minute))
	b.got(0, time.Now(), late, late) // the repeat isn't one more
	if m := r.untilRows(2); m.Late != 1 {
		t.Errorf("%d late events instead of 1", m.Late)
	}
	r.end()
	// A new start knows what was promised before it.
	b.got(0, time.Now(), l.make(1, time.Now().Add(-time.Minute)))
	if m := mustStart(t, cfg).untilRows(3); m.Late != 2 {
		t.Errorf("%d late events instead of 2", m.Late)
	}
}

func TestBadEvent(t *testing.T) {
	change := func(field string, v any) json.RawMessage {
		var e map[string]any
		json.Unmarshal(valueOf(row{Time: noon, Entry: 6, Previous: 5, Amount: 1, Account: id(1), Other: id(2), Kind: "transfer", Currency: "INR"}), &e)
		if e[field] = v; v == nil {
			delete(e, field)
		}
		raw, _ := json.Marshal(e)
		return raw
	}
	if _, err := parse(change("memo", "a field that we don't know is fine")); err != nil {
		t.Fatal(err)
	}
	bad := []json.RawMessage{[]byte(`null`), []byte(`5`), []byte(`{}`), []byte(`[]`), change("amount", 0), change("amount", "5"), change("amount", 1.5),
		change("amount", nil), change("time", nil), change("time", "now"), change("entry", 0), change("entry", nil), change("entry", 5), change("previous", -1),
		change("account", nil), change("account", "x"), change("account", strings.ReplaceAll(formatID(id(1)), "-", "")), change("other_account", nil),
		change("kind", nil), change("currency", "")}
	for _, value := range bad {
		if _, err := parse(value); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
	b, l := newFakeBroker(t, 2), &ledger{}
	b.got(0, time.Now(), l.some(3, 1)...)
	cfg := configFor(t, b.URL)
	r := mustStart(t, cfg)
	r.untilRows(3)
	b.do(func() { b.partitions[0] = append(b.partitions[0], fakeEvent{3, time.Now(), change("amount", 0)}) })
	r.stopsWith("offset 3 of partition 0")
	// It isn't skipped at the next start either.
	mustStart(t, cfg).stopsWith("no amount")
	if m := sameRows(t, osFS{}, cfg.dir, l.made); m.Partitions[0].Next != 3 {
		t.Errorf("the position is %+v", m.Partitions[0])
	}
}

func TestStopsCleanly(t *testing.T) {
	b, l := newFakeBroker(t, 2), &ledger{}
	b.got(0, time.Now(), l.some(300, 5)...)
	cfg := configFor(t, b.URL)
	r, err := start(t, osFS{}, cfg, 10*time.Second) // so nothing is saved before we stop it
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := rowsIn(r.st.now()); n > 0 {
		t.Fatal("saved too early: ", n)
	}
	began := time.Now()
	r.end()
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("stopping took %v", took)
	}
	sameRows(t, osFS{}, cfg.dir, l.made)

	b.do(func() { b.away = true })
	r = mustStart(t, cfg)
	eventually(t, "it has noticed", func() bool { return r.away.Load() == 2 })
	r.end()
}

// The broker may delete events that were sent again before we've read them. Then we mustn't believe that an old loss is repaired.
func TestLossWhileRepairing(t *testing.T) {
	old := loss{To: 5, ClearAt: []int64{10}}
	at := []partitionInfo{{Next: 12}}
	if left := stillLost([]loss{old}, nil, batch{at: at}); len(left) != 0 {
		t.Errorf("read past the end of what was sent again, and still there: %v", left)
	}
	for _, ends := range [][]int64{nil, {10}} {
		if left := stillLost([]loss{old}, ends, batch{at: at, losses: []loss{{}}}); len(left) != 1 || left[0].ClearAt != nil {
			t.Errorf("a new loss on the way, and the old one is %v", left)
		}
	}
}

func TestNotABroker(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") }))
	defer s.Close()
	if _, err := newClient(config{broker: s.URL, topic: "x"}).extents(t.Context()); err == nil {
		t.Error("something that has every partition was taken for a broker")
	}
}
