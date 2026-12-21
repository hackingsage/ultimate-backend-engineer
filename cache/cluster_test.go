package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wire is the network between two nodes, in one direction of connecting. When it's cut, nothing gets through, and nobody is
// told: the connections stay open, as they do when somebody pulls a cable. What was on its way arrives when it's mended.
type wire struct {
	ln     net.Listener
	target string
	cut    *atomic.Bool
}

func (w *wire) run() {
	for {
		in, err := w.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer in.Close()
			out, err := net.Dial("tcp", w.target)
			if err != nil {
				return
			}
			defer out.Close()
			go func() { w.pass(out, in); out.Close() }()
			w.pass(in, out)
		}()
	}
}

func (w *wire) pass(to, from net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		for w.cut.Load() {
			time.Sleep(2 * time.Millisecond)
		}
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// cluster is real nodes in this process, with wires between them.
type cluster struct {
	t      *testing.T
	dir    string
	real   []nodeConfig
	cfgs   []config // each node sees the others through its own wires
	cuts   map[[2]int]*atomic.Bool
	served func(node, shard int, epoch uint64)

	mu    sync.Mutex
	nodes []*node
	stops []func()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func newCluster(t *testing.T, size int, served func(node, shard int, epoch uint64)) *cluster {
	t.Helper()
	c := &cluster{t: t, dir: t.TempDir(), cuts: map[[2]int]*atomic.Bool{}, served: served, nodes: make([]*node, size), stops: make([]func(), size)}
	for i := range size {
		c.real = append(c.real, nodeConfig{Name: string(rune('a' + i)), Client: freeAddr(t), Peer: freeAddr(t)})
	}
	for i := range size {
		cfg := config{Password: "secret", MaxBytes: 32 << 20, DataDir: c.dir}
		for j, nc := range c.real {
			if i != j {
				cut := &atomic.Bool{}
				c.cuts[[2]int{i, j}] = cut
				for _, addr := range []*string{&nc.Client, &nc.Peer} {
					ln, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { ln.Close() })
					go (&wire{ln, *addr, cut}).run()
					*addr = ln.Addr().String()
				}
			}
			cfg.Nodes = append(cfg.Nodes, nc)
		}
		if err := cfg.check(); err != nil {
			t.Fatal(err)
		}
		c.cfgs = append(c.cfgs, cfg)
	}
	t.Cleanup(func() {
		for _, cut := range c.cuts {
			cut.Store(false)
		}
		for i := range size {
			c.kill(i)
		}
	})
	for i := range size {
		c.start(i)
	}
	return c
}

func (c *cluster) start(i int) {
	c.t.Helper()
	n, err := newNode(c.cfgs[i], i, slog.New(slog.DiscardHandler))
	if err == nil {
		err = n.listen()
	}
	if err != nil {
		c.t.Fatal(err)
	}
	if c.served != nil {
		n.served = func(shard int, epoch uint64) { c.served(i, shard, epoch) }
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.run(ctx); close(done) }()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nodes[i], c.stops[i] = n, func() { cancel(); <-done }
}

// kill ends a node without a word to anybody. Everything in its memory is lost.
func (c *cluster) kill(i int) {
	c.mu.Lock()
	stop := c.stops[i]
	c.stops[i] = nil
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// cut separates two nodes, or connects them again.
func (c *cluster) cut(a, b int, yes bool) {
	c.cuts[[2]int{a, b}].Store(yes)
	c.cuts[[2]int{b, a}].Store(yes)
}

func (c *cluster) isolate(i int, yes bool) {
	for j := range c.real {
		if j != i {
			c.cut(i, j, yes)
		}
	}
}

// ask sends one command to one node.
func (c *cluster) ask(i int, words ...string) (any, error) {
	conn, err := net.DialTimeout("tcp", c.real[i].Client, time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	p := &passage{Conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
	if answer, err := p.ask([]byte("AUTH"), []byte("secret")); err != nil || answer != "OK" {
		return answer, err
	}
	args := make([][]byte, len(words))
	for i, w := range words {
		args[i] = []byte(w)
	}
	return p.ask(args...)
}

// want asks until the answer is right, or the time is up, and returns how long that took.
func (c *cluster) want(limit time.Duration, answer string, i int, words ...string) time.Duration {
	c.t.Helper()
	start := time.Now()
	for {
		got, err := c.ask(i, words...)
		if err == nil && show(got) == answer {
			return time.Since(start)
		}
		if time.Since(start) > limit {
			c.t.Fatalf("node %d, %v: %s %v, want %s", i, words, show(got), err, answer)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ready waits until every shard has a leader and a copy that is up to date.
func (c *cluster) ready() {
	c.t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		leaders, complete := 0, 0
		for i := range c.real {
			info, _ := c.ask(i, "INFO")
			leaders += strings.Count(show(info), "role=leader")
			complete += strings.Count(show(info), "up_to_date=true")
		}
		if leaders == len(c.real) && complete == 2*len(c.real) {
			return
		}
		if time.Since(start) > 15*time.Second {
			c.t.Fatalf("not ready: %d leaders, %d complete", leaders, complete)
		}
	}
}

// home returns a key whose shard is at home on node i.
func (c *cluster) home(i int) string {
	r := newRing(len(c.real), pointsPerShard)
	for n := 0; ; n++ {
		if key := fmt.Sprint("key", n); r.shard(key) == i {
			return key
		}
	}
}

// leaderOf returns the node that leads the key's shard.
func (c *cluster) leaderOf(key string) int {
	c.t.Helper()
	shard := newRing(len(c.real), pointsPerShard).shard(key)
	for i := range c.real {
		info, _ := c.ask(i, "INFO")
		if strings.Contains(show(info), fmt.Sprintf("shard%d:role=leader", shard)) {
			return i
		}
	}
	c.t.Fatal("nobody leads")
	return -1
}
