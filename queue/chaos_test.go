package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// victim is a real process that can be killed and started again.
type victim struct {
	program string
	args    []string
	env     []string
	cmd     *exec.Cmd
}

func (v *victim) start(t *testing.T) {
	t.Helper()
	v.cmd = exec.Command(v.program, v.args...)
	v.cmd.Env = v.env
	out, err := v.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := v.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	if _, err := lines.ReadBytes('\n'); err != nil { // "listening" or "working"
		t.Fatalf("%v did not start: %v", v.args, err)
	}
	go io.Copy(io.Discard, lines)
}

func (v *victim) kill() {
	v.cmd.Process.Kill() // no warning, no cleanup
	v.cmd.Wait()
}

var nextPort atomic.Int64

func init() { nextPort.Store(15000 + rand.Int64N(4000)) }

// freeAddr finds an address that a program can come back to after a restart. The system takes ports for outgoing connections
// from 32768 upwards, so one of those could be gone by then.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", nextPort.Add(1))
		if ln, err := net.Listen("tcp", addr); err == nil {
			ln.Close()
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

// ANCHOR: chaos
func TestChaos(t *testing.T) {
	t.Parallel()
	const transfers = 3000
	ledger := ledgerStart(t, 2*transfers) // a real ledger, with enough money to show a double payment
	url := testSchema(t)
	pool := openPool(t, url)
	if err := migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "queue.exe")
	if out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	// Two copies of the queue, and two workers for each.
	var victims []*victim
	for range 2 {
		addr := freeAddr(t)
		env := append(os.Environ(), "DATABASE_URL="+url+"&pool_max_conns=10", // Postgres allows 100 in all
			"ADDR="+addr, "QUEUE_URL=http://"+addr, "LEASE=2s",
			"PRODUCER_TOKEN="+testProducer, "WORKER_TOKEN="+testWorker, "LEDGER_URL="+ledger.url, "LEDGER_KEY="+ledger.key)
		for _, command := range []string{"serve", "work", "work"} {
			victims = append(victims, &victim{program: program, args: []string{command}, env: env})
		}
	}
	a := newApp(pool, nil, config{})
	app := &testApp{a, nil}
	app.exec(t, `insert into jobs (queue, kind, payload, max_attempts) select 'ledger', 'ledger.transfer', $1, 25 from generate_series(1, $2)`,
		ledger.pay(1), transfers)
	for _, v := range victims {
		v.start(t)
	}
	defer func() {
		for _, v := range victims {
			v.kill()
		}
	}()

	kills := 0
	for start := time.Now(); time.Since(start) < 6*time.Second; kills++ {
		time.Sleep(300 * time.Millisecond)
		one := rand.IntN(len(victims))
		hit := []*victim{victims[one]}
		if one%3 == 0 { // a server: take one of its workers too, a moment later
			hit = append(hit, victims[one+1+rand.IntN(2)])
		}
		for _, v := range hit {
			v.kill()
			time.Sleep(50 * time.Millisecond) // the worker goes on paying, but can't report it any more
		}
		for _, v := range hit {
			v.start(t)
		}
	}

	// Now leave them alone, and let them finish.
	left := func() int64 { return app.number(t, "select count(*) from jobs where state not in ('done', 'dead')") }
	for start := time.Now(); left() > 0; time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatalf("%d jobs still aren't finished", left())
		}
	}
	if n := app.number(t, "select count(*) from jobs where state = 'done'"); n != transfers {
		t.Errorf("%d jobs done, want %d", n, transfers)
	}
	if got := ledger.received(t); got != float64(transfers) {
		t.Errorf("%v arrived, want %d", got, transfers)
	}
	ledger.reconcile(t)
	again := app.number(t, "select count(*) from jobs where attempts > 1")
	repeated := ledger.answered(t) - transfers // the ledger said "201" more often than it moved money
	if repeated < 1 {
		t.Error("no paid job was tried again, so this test has proved nothing")
	}
	t.Logf("%d rounds of killing; of %d jobs, %d needed more than one attempt, and %d payments were sent again after they had worked",
		kills, transfers, again, repeated)
}

// ANCHOR_END: chaos
