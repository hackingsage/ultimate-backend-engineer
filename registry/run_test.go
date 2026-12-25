package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// init: the programs that these tests start are this test binary itself. "program" is a small server, and with anything else, it's
// the registry's own main.
func init() {
	if len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-") {
		return // go test starts it with flags only
	}
	// Never run the tests here, whatever else is wrong: they'd start such a program again, and that one the next, without end.
	if os.Args[1] == "program" {
		testProgram(os.Args[2])
	}
	main()
	os.Exit(0)
}

func testProgram(addr string) {
	var ready atomic.Bool
	http.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			w.WriteHeader(503)
		}
	})
	http.HandleFunc("/be-ready", func(w http.ResponseWriter, r *http.Request) { ready.Store(true) })
	http.HandleFunc("/env", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, strings.Join(os.Environ(), "\n")) })
	http.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.FormValue("code"))
		os.Exit(code)
	})
	http.HandleFunc("/crash", func(w http.ResponseWriter, r *http.Request) { go func() { panic("as planned") }() })
	fmt.Println("the program listens")
	go func() {
		time.Sleep(2 * time.Minute) // never outlive a broken test for long
		os.Exit(99)
	}()
	fmt.Fprintln(os.Stderr, http.ListenAndServe(addr, nil))
	os.Exit(98)
}

// running is one `registry run` in this process, with a real program.
type running struct {
	t       *testing.T
	addr    string
	signals chan os.Signal
	code    chan int
	log     *bytes.Buffer // only read it after the end
}

func startRun(t *testing.T, nodes []string, change func(*runSettings)) *running {
	r := &running{t: t, addr: freeAddr(t), signals: make(chan os.Signal, 1), code: make(chan int, 1), log: &bytes.Buffer{}}
	cmd := exec.Command(os.Args[0], "program", r.addr)
	s := runSettings{name: "ledger", url: "http://" + r.addr, cmd: cmd, client: clientFor(nodes, "write"), signals: r.signals,
		log: slog.New(slog.NewTextHandler(io.MultiWriter(t.Output(), r.log), nil)), reportEvery: 100 * time.Millisecond, retryEvery: 50 * time.Millisecond,
		goodbye: time.Second, lastTry: 3 * time.Second, spread: 300 * time.Millisecond, late: time.Second}
	if change != nil {
		change(&s)
	}
	go func() {
		code, err := runProgram(s)
		if err != nil {
			t.Error(err)
		}
		r.code <- code
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
	})
	r.answers()
	return r
}

func (r *running) ask(path string) (string, error) {
	resp, err := (&http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + r.addr + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return string(raw), err
}

// answers waits until the program runs.
func (r *running) answers() {
	r.t.Helper()
	eventually(r.t, "the program to answer", func() bool { _, err := r.ask("/env"); return err == nil })
}

func (r *running) wantCode(want int, within time.Duration) {
	r.t.Helper()
	select {
	case got := <-r.code:
		if got != want {
			r.t.Errorf("exit code %d, want %d", got, want)
		}
	case <-time.After(within):
		r.t.Fatalf("run hasn't ended after %v", within)
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
	}
}

func isListed(f *fakeRegistry) func() bool { return func() bool { return len(f.list()) == 1 } }

// TestRunOnRealNodes goes through a whole life: not ready, ready, reporting, and the end.
func TestRunOnRealNodes(t *testing.T) {
	tr := newTrio(t)
	tr.leader(0, 1, 2)
	var nodes []string
	for _, n := range tr.c.Nodes {
		nodes = append(nodes, n.Client)
	}
	r := startRun(t, nodes, func(s *runSettings) { s.ready = "/readyz" })
	time.Sleep(500 * time.Millisecond)
	if l := tr.list(0, "?confirmed=true"); len(l.Copies) != 0 {
		t.Errorf("the program isn't ready, but it's on the list: %+v", l)
	}
	r.ask("/be-ready")
	eventually(t, "the registration", func() bool { return len(tr.list(0, "?confirmed=true").Copies) == 1 })
	if c := tr.list(0, "").Copies[0]; c.URL != "http://"+r.addr {
		t.Errorf("%+v", c)
	}
	r.ask("/exit?code=7")
	r.wantCode(7, 5*time.Second)
	if l := tr.list(0, "?confirmed=true"); len(l.Copies) != 0 {
		t.Errorf("the program has ended, but it's on the list: %+v", l)
	}
	if !regexp.MustCompile(`msg=started pid=\d+`).MatchString(r.log.String()) {
		t.Errorf("the program's number isn't in the log:\n%s", r.log)
	}
}

func TestRunCrash(t *testing.T) {
	f := &fakeRegistry{}
	r := startRun(t, []string{serveFake(t, f)}, nil)
	eventually(t, "the registration", isListed(f))
	r.ask("/crash")
	r.wantCode(2, 5*time.Second) // what a panic gives
	if f.count("DELETE") != 1 || len(f.list()) != 0 {
		t.Errorf("a program that crashed is still on the list: %v", f.events)
	}
}

// TestRunEndsWithoutLeader: the program ends while the nodes choose a new leader, which can take longer than run waits before it stops a
// program. Whoever gives up too early leaves a dead copy on the list.
func TestRunEndsWithoutLeader(t *testing.T) {
	f := &fakeRegistry{}
	var since atomic.Int64
	f.first = func(w http.ResponseWriter, r *http.Request) bool {
		if began := since.Load(); began != 0 && time.Since(time.UnixMilli(began)) < 1500*time.Millisecond {
			failWith(w, errNoLeader)
			return true
		}
		return false
	}
	r := startRun(t, []string{serveFake(t, f)}, nil)
	eventually(t, "the registration", isListed(f))
	since.Store(time.Now().UnixMilli())
	r.ask("/exit?code=0")
	r.wantCode(0, 5*time.Second)
	if l := f.list(); len(l) != 0 {
		t.Errorf("a program that has ended is still on the list: %q", l)
	}
}

// TestRunReplaced: another copy took our URL. When our program ends, that one must stay.
func TestRunReplaced(t *testing.T) {
	f := &fakeRegistry{}
	r := startRun(t, []string{serveFake(t, f)}, func(s *runSettings) { s.reportEvery = time.Hour })
	eventually(t, "the registration", isListed(f))
	f.mu.Lock()
	clear(f.copies)
	f.put("newer", "http://"+r.addr)
	f.mu.Unlock()
	r.ask("/exit?code=0")
	r.wantCode(0, 5*time.Second)
	if l := f.list(); len(l) != 1 || l[0] != "newer" {
		t.Errorf("the list has %q, but the newer copy still runs", l)
	}
}

func TestRunIDsDiffer(t *testing.T) {
	f := &fakeRegistry{}
	addr := serveFake(t, f)
	for range 2 {
		r := startRun(t, []string{addr}, nil)
		defer r.ask("/exit")
	}
	eventually(t, "two copies with two ids", func() bool { return len(f.list()) == 2 })
}

func TestRunRegistryAway(t *testing.T) {
	addr := freeAddr(t)
	r := startRun(t, []string{addr}, nil) // startRun waits until the program answers
	r.ask("/exit?code=3")
	r.wantCode(3, 700*time.Millisecond) // nothing holds up the end: there's nobody to sign off from

	r = startRun(t, []string{addr}, nil)
	time.Sleep(300 * time.Millisecond)
	f := &fakeRegistry{}
	l, err := net.Listen("tcp", addr)
	must(t, err)
	server := &http.Server{Handler: f}
	defer server.Close()
	go server.Serve(l)
	eventually(t, "the registration at a registry that came later", isListed(f))

	// It goes away again, for good. The program doesn't notice, and its end isn't held up for long.
	server.Close()
	time.Sleep(300 * time.Millisecond)
	if _, err := r.ask("/env"); err != nil {
		t.Error("the program stopped together with the registry:", err)
	}
	r.ask("/exit?code=4")
	r.wantCode(4, 5*time.Second)
}

func TestRunRegistrySetUpAnew(t *testing.T) {
	f := &fakeRegistry{}
	r := startRun(t, []string{serveFake(t, f)}, nil)
	eventually(t, "a report", func() bool { return f.count("alive") > 0 })
	before := f.list()
	f.mu.Lock()
	clear(f.copies)
	f.mu.Unlock()
	eventually(t, "the second registration", isListed(f))
	if after := f.list(); after[0] != before[0] {
		t.Errorf("the copy was %q and is now %q", before, after)
	}
	r.ask("/exit")
	r.wantCode(0, 5*time.Second)
}

// TestRunSameURLTwice: --url is wrong on one of two machines, and each copy takes the other's place. The list must come to rest.
func TestRunSameURLTwice(t *testing.T) {
	f := &fakeRegistry{}
	// The fake keeps both copies. So whoever registers throws out the others, as the real list does.
	f.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "PUT" {
			f.mu.Lock()
			clear(f.copies)
			f.mu.Unlock()
		}
		return false
	}
	addr := serveFake(t, f)
	one, two := startRun(t, []string{addr}, nil), startRun(t, []string{addr}, nil)
	time.Sleep(3 * time.Second) // 30 reports of each
	if n := f.count("PUT"); n > 14 {
		t.Errorf("two copies with the same URL registered %d times in 30 periods", n)
	}
	for _, r := range []*running{one, two} {
		r.ask("/exit")
		r.wantCode(0, 10*time.Second)
	}
	if !strings.Contains(one.log.String()+two.log.String(), "same URL") {
		t.Error("nobody said what's wrong")
	}
}

// TestRunFrozenNode: the node that has taken all reports so far freezes. The others must hear of us before we count as silent.
func TestRunFrozenNode(t *testing.T) {
	var frozen atomic.Bool
	release := make(chan struct{})
	good := &fakeRegistry{}
	first := &fakeRegistry{first: func(w http.ResponseWriter, r *http.Request) bool {
		if frozen.Load() {
			<-release
			return true
		}
		return false
	}}
	addrs := []string{serveFake(t, first), serveFake(t, good)}
	t.Cleanup(func() { close(release) }) // runs before the servers' own end, which waits for their requests
	r := startRun(t, addrs, func(s *runSettings) { s.client.limit = time.Second })
	eventually(t, "the first node to hear a report", func() bool { return first.count("alive") > 0 })
	good.mu.Lock()
	good.put(first.list()[0], "http://"+r.addr) // the nodes have the same list
	good.mu.Unlock()
	frozen.Store(true)
	began := time.Now()
	eventually(t, "reports at the other node", func() bool { return good.count("alive") >= 3 })
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the other node heard us only after %v", took)
	}
	r.ask("/exit")
	r.wantCode(0, 5*time.Second)
}

// TestRunLateRegister: a node takes a register and says nothing. The program ends, and only then the register takes effect.
func TestRunLateRegister(t *testing.T) {
	f := &fakeRegistry{}
	arrived, done := make(chan struct{}), make(chan struct{})
	var puts atomic.Int32
	f.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "PUT" || puts.Add(1) > 1 {
			if r.Method == "PUT" {
				failWith(w, errNoLeader)
			}
			return r.Method == "PUT"
		}
		id := strings.Split(r.URL.Path, "/")[5]
		close(arrived)
		go func() {
			defer close(done)
			for f.count("DELETE") == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(200 * time.Millisecond)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.put(id, "http://gone")
		}()
		failWith(w, errMaybe)
		return true
	}
	r := startRun(t, []string{serveFake(t, f)}, nil)
	<-arrived
	r.ask("/exit?code=5")
	r.wantCode(5, 5*time.Second)
	<-done
	if l := f.list(); len(l) != 0 {
		t.Errorf("a program that has ended is on the list for good: %q", l)
	}
}

// TestRunCtrlC: the program heard it too. We sign off, don't come back with a report, and wait.
func TestRunCtrlC(t *testing.T) {
	f := &fakeRegistry{}
	r := startRun(t, []string{serveFake(t, f)}, nil)
	eventually(t, "the registration", isListed(f))
	r.signals <- os.Interrupt
	eventually(t, "the sign-off", func() bool { return f.count("DELETE") == 1 })
	time.Sleep(700 * time.Millisecond)
	if len(f.list()) != 0 {
		t.Error("the copy came back after the sign-off")
	}
	if _, err := r.ask("/env"); err != nil {
		t.Error("run stopped the program, which was still busy:", err)
	}
	r.ask("/exit?code=6")
	r.wantCode(6, 5*time.Second)
}

func TestRunPortInUse(t *testing.T) {
	addr := frozenAddr(t)
	cmd := exec.Command(os.Args[0], "program", addr)
	_, err := runProgram(runSettings{name: "ledger", url: "http://" + addr, cmd: cmd})
	if err == nil || !strings.Contains(err.Error(), "listens") || cmd.Process != nil {
		t.Errorf("an older program listens at our URL, and we said %v", err)
	}
	if err := nobodyAt("http://" + freeAddr(t)); err != nil {
		t.Error(err)
	}
}

func TestRunNoSuchProgram(t *testing.T) {
	f := &fakeRegistry{}
	_, err := runProgram(runSettings{name: "ledger", url: "http://" + freeAddr(t), cmd: exec.Command("there-is-no-such-program"),
		client: clientFor([]string{serveFake(t, f)}, "")})
	if err == nil || len(f.events) != 0 {
		t.Errorf("%v, and the registry heard %q", err, f.events)
	}
}

// runCommand is `registry run` as a process of its own.
func runCommand(t *testing.T, r *running, registry string) *exec.Cmd {
	r.t, r.addr = t, freeAddr(t)
	cmd := exec.Command(os.Args[0], "run", "--name", "ledger", "--url", "http://"+r.addr, "--", os.Args[0], "program", r.addr)
	cmd.Env = append(os.Environ(), "REGISTRY_ADDRESSES="+registry, "REGISTRY_WRITE_PASSWORD=write", "Registry_Read_Password=read",
		"REGISTRY_PEER_PASSWORD=peer")
	return cmd
}

// TestRunCommand: what the program sees and says, through the real command.
func TestRunCommand(t *testing.T) {
	f := &fakeRegistry{}
	var r running
	var out, log bytes.Buffer
	cmd := runCommand(t, &r, serveFake(t, f))
	cmd.Stdout, cmd.Stderr = &out, &log
	must(t, cmd.Start())
	defer cmd.Process.Kill()
	r.answers()
	eventually(t, "the registration", isListed(f))
	env, err := r.ask("/env")
	must(t, err)
	if strings.Contains(env, "REGISTRY_WRITE_PASSWORD") || strings.Contains(env, "REGISTRY_PEER_PASSWORD") || !strings.Contains(env, "REGISTRY_ADDRESSES") {
		t.Errorf("the program's environment:\n%s", env)
	}
	r.ask("/exit?code=9")
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 9 || out.String() != "the program listens\n" || len(f.list()) != 0 {
		t.Errorf("code %d, output %q, list %q, log:\n%s", code, &out, f.list(), &log)
	}
}

func TestWithoutPasswords(t *testing.T) {
	got := withoutPasswords([]string{"A=1", "REGISTRY_WRITE_PASSWORD=x", "registry_read_password=x", "REGISTRY_PEER_PASSWORD=x", "REGISTRY_ADDRESSES=a:1"})
	if strings.Join(got, " ") != "A=1 REGISTRY_ADDRESSES=a:1" {
		t.Errorf("%q", got)
	}
}

// TestRunKilled: a broken helper mustn't stop a healthy program.
func TestRunKilled(t *testing.T) {
	f := &fakeRegistry{}
	var r running
	log, err := os.CreateTemp(t.TempDir(), "log") // a file and no pipe: Wait would wait for the program too
	must(t, err)
	defer log.Close()
	cmd := runCommand(t, &r, serveFake(t, f))
	cmd.Stderr = log
	must(t, cmd.Start())
	r.answers()
	defer r.ask("/exit")
	eventually(t, "the registration", isListed(f))
	must(t, cmd.Process.Kill())
	cmd.Wait()
	time.Sleep(300 * time.Millisecond)
	if _, err := r.ask("/env"); err != nil {
		t.Error("the program died together with run:", err)
	}
	if len(f.list()) != 1 || f.count("DELETE") != 0 {
		t.Errorf("%v", f.events)
	}

	// An operator can stop it with the number from the log.
	said, err := os.ReadFile(log.Name())
	must(t, err)
	m := regexp.MustCompile(`msg=started pid=(\d+)`).FindSubmatch(said)
	if m == nil {
		t.Fatalf("no pid in the log:\n%s", said)
	}
	pid, _ := strconv.Atoi(string(m[1]))
	p, err := os.FindProcess(pid)
	must(t, err)
	must(t, p.Kill())
	eventually(t, "the program's end", func() bool { _, err := r.ask("/env"); return err != nil })
}
