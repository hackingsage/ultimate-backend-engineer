package main

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// A library that knows nothing of us, and talks to thousands of real Redis servers, has to get along with our node.
func TestRealRedisClient(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	c.want(5*time.Second, "PONG", 0, "PING")
	c.want(5*time.Second, "OK", 0, "SET", "x", "1")
	ctx := context.Background()
	r := redis.NewClient(&redis.Options{Addr: c.real[0].Client, Password: "secret", Protocol: 2, DisableIdentity: true})
	defer r.Close()
	check := func(what string, got any, err error, want any) {
		t.Helper()
		if fmt.Sprintf("%v %v", got, err) != fmt.Sprint(want) {
			t.Errorf("%s: %v %v, want %v", what, got, err, want)
		}
	}
	v, err := r.Set(ctx, "k", "väl\r\nue\x00", 0).Result()
	check("set", v, err, "OK <nil>")
	v, err = r.Get(ctx, "k").Result()
	check("get", v == "väl\r\nue\x00", err, "true <nil>")
	_, err = r.Get(ctx, "none").Result()
	check("get nothing", "", err, " redis: nil")
	b, err := r.SetNX(ctx, "k", "other", time.Minute).Result()
	check("setnx", b, err, "false <nil>")
	d, err := r.TTL(ctx, "k").Result()
	check("ttl forever", d, err, "-1ns <nil>")
	b, err = r.Expire(ctx, "k", time.Hour).Result()
	check("expire", b, err, "true <nil>")
	d, err = r.TTL(ctx, "k").Result()
	check("ttl", d, err, "1h0m0s <nil>")
	n, err := r.IncrBy(ctx, "n", 41).Result()
	check("incrby", n, err, "41 <nil>")
	n, err = r.Incr(ctx, "n").Result()
	check("incr", n, err, "42 <nil>")
	_, err = r.Incr(ctx, "k").Result()
	check("incr text", "", err, " ERR value is not an integer or out of range")
	n, err = r.Exists(ctx, "k", "n", "none").Result()
	check("exists", n, err, "2 <nil>")
	n, err = r.Del(ctx, "k", "n", "none").Result()
	check("del", n, err, "2 <nil>")
	_, err = r.LPush(ctx, "l", 1).Result()
	check("unknown", "", err, " ERR unknown command 'lpush'")
	cmds, err := r.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i := range 1000 {
			p.Set(ctx, fmt.Sprint("p", i), i, 0)
		}
		return nil
	})
	check("pipeline", len(cmds), err, "1000 <nil>")
	take, err := r.Do(ctx, "TAKE", "bucket", 60, 1).Slice()
	check("take", take, err, "[1 0] <nil>")
	take, err = r.Do(ctx, "TAKE", "bucket", 60, 1).Slice()
	if err != nil || take[0] != int64(0) || take[1].(int64) < 900 || take[1].(int64) > 1000 {
		t.Errorf("second take: %v %v", take, err)
	}
}

func TestCommandErrors(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	c.want(5*time.Second, "OK", 0, "SET", "k", "v")
	for words, want := range map[string]string{
		"SET k":                           "ERR wrong number",
		"SET k v EX":                      "ERR syntax",
		"SET k v EX x":                    "ERR value is not an integer",
		"SET k v EX 0":                    "ERR invalid expire",
		"SET k v PX -5":                   "ERR invalid expire",
		"SET k v EX 1 PX 1":               "ERR syntax",
		"SET k v NX XX":                   "ERR syntax",
		"SET k v EX 9999999999":           "ERR value is not an integer",
		"GET":                             "ERR wrong number",
		"INCRBY k x":                      "ERR value is not an integer",
		"TAKE k 0 1":                      "ERR per_minute",
		"TAKE k NaN 1":                    "ERR per_minute",
		"TAKE k 5 0":                      "ERR per_minute",
		"TAKE k 1e-300 1":                 "ERR per_minute",
		"GET " + strings.Repeat("k", 513): "ERR a key can have at most 512 bytes",
	} {
		got, err := c.ask(0, strings.Fields(words)...)
		if e, ok := got.(respError); err != nil || !ok || !strings.HasPrefix(string(e), want) {
			t.Errorf("%.40s: %s %v, want %s", words, show(got), err, want)
		}
	}
}

func TestPasswordIsNeeded(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	for _, addr := range []string{c.real[0].Client} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		p := &passage{Conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
		for _, words := range [][]string{{"GET", "k"}, {"ROUTED"}, {"INFO"}, {"AUTH", "wrong"}, {"GET", "k"}} {
			args := [][]byte{}
			for _, w := range words {
				args = append(args, []byte(w))
			}
			if got, err := p.ask(args...); err != nil || !strings.Contains(show(got), "NOAUTH") && !strings.Contains(show(got), "WRONGPASS") {
				t.Errorf("%v: %s %v", words, show(got), err)
			}
		}
	}
}

// Somebody asks for a lot, and never reads. The node must drop them, and nobody else may notice.
func TestClientThatDoesNotRead(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	c.want(5*time.Second, "OK", 0, "SET", "big", strings.Repeat("x", 1<<20-100))
	before := c.nodes[0].clients.Load()
	conn, err := net.Dial("tcp", c.real[0].Client)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "AUTH secret\r\n", strings.Repeat("GET big\r\n", 1000))
	time.Sleep(200 * time.Millisecond)
	if took := c.want(time.Second, "PONG", 0, "PING"); took > 500*time.Millisecond {
		t.Errorf("somebody else waited %v", took)
	}
	for start := time.Now(); c.nodes[0].clients.Load() > before; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > unreadLimit+3*time.Second {
			t.Fatal("it is still connected")
		}
	}
}

// One whole command, and the beginning of the next. The first answer mustn't wait for the rest.
func TestHalfACommand(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	conn, err := net.Dial("tcp", c.real[0].Client)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	fmt.Fprint(conn, "AUTH secret\r\nPING\r\n*2\r\n$3\r\nGE")
	answer := make([]byte, len("+OK\r\n+PONG\r\n"))
	if _, err := io.ReadFull(conn, answer); err != nil || string(answer) != "+OK\r\n+PONG\r\n" {
		t.Errorf("%q %v", answer, err)
	}
}

func TestAnyNodeCanBeAsked(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	for shard := range 3 {
		key := c.home(shard)
		c.want(time.Second, "OK", 0, "SET", key, key)
		for i := range 3 {
			c.want(time.Second, key, i, "GET", key)
		}
	}
	if got, _ := c.ask(1, "DEL", c.home(0), c.home(1), c.home(2), "none"); got != int64(3) {
		t.Errorf("deleted %v", got)
	}
}

// A node restarts, and nobody had anything to say to it for a while. The first message afterwards may be the vote that it
// needs. It must not go into the old, dead connection.
func TestFirstMessageAfterARestart(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := config{MaxBytes: 1 << 20, DataDir: t.TempDir(), Nodes: []nodeConfig{{Name: "a"}, {Name: "b", Peer: ln.Addr().String()}, {Name: "c"}}}
	n, err := newNode(cfg, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go n.talkTo(ctx, 1)
	for life := range 3 {
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond) // nothing to say
		n.send([]message{{Kind: "vote", To: 1, Epoch: uint64(life)}})
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		in := gob.NewDecoder(conn)
		var h hello
		var m message
		if err := errors.Join(in.Decode(&h), in.Decode(&m)); err != nil || m.Epoch != uint64(life) {
			t.Fatalf("after %d restarts: %+v %v", life, m, err)
		}
		conn.Close() // it dies, and comes back
		time.Sleep(300 * time.Millisecond)
	}
}

// Taking a snapshot of a large shard can take longer than the copy is willing to listen to silence.
func TestSlowSnapshot(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := config{MaxBytes: 1 << 20, DataDir: t.TempDir(), Nodes: []nodeConfig{{Name: "a"}, {Name: "b", Peer: ln.Addr().String()}, {Name: "c"}}}
	n, err := newNode(cfg, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s := n.shards[0]
	s.store.set("k", []byte("v"), 0, "")
	s.feed.start(7, s.store)
	s.store.mu.Lock() // the snapshot can't even begin
	go n.feedOnce(ctx, s, 1, 7)
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	in := gob.NewDecoder(conn)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var h hello
	in.Decode(&h)
	for i := range 3 {
		var f dataFrame
		if err := in.Decode(&f); err != nil || f.Complete || len(f.Changes) > 0 {
			t.Fatalf("frame %d: %+v %v", i, f, err)
		}
	}
	s.store.mu.Unlock()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	seen := 0
	for {
		var f dataFrame
		if err := in.Decode(&f); err != nil {
			t.Fatal(err)
		}
		seen += len(f.Changes)
		if f.Complete {
			break
		}
	}
	if seen != 1 {
		t.Errorf("complete after %d changes", seen)
	}
}

// Without the password, nobody may use up our memory, on either port.
func TestStrangersGetLittle(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 1, nil)
	for name, addr := range map[string]string{"client": c.real[0].Client, "peer": c.real[0].Peer} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if name == "client" {
			fmt.Fprint(conn, "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1000000\r\n")
		} else {
			conn.Write([]byte{0xfc, 0x3f, 0, 0, 0}) // gob: a message of one gigabyte follows
		}
		sent := 0
		conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		for junk := make([]byte, 10_000); sent < 50_000_000; {
			n, err := conn.Write(junk)
			sent += n
			if err != nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if sent > 1_000_000 { // what fits into the buffers of the system, and a little for us
			t.Errorf("%s port: it took %d bytes from a stranger", name, sent)
		}
	}
}

func TestDeadConnectionsAreDroppedTogether(t *testing.T) {
	t.Parallel()
	serve := func(ln net.Listener, conns chan net.Conn) {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- conn
			go func() {
				r := bufio.NewReader(conn)
				for {
					if _, err := readCommand(r); err != nil {
						return
					}
					fmt.Fprint(conn, "+OK\r\n")
				}
			}()
		}
	}
	addr := freeAddr(t)
	first, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 100)
	go serve(first, conns)
	p := &passer{addr: addr}
	var wg sync.WaitGroup
	for range 20 { // many at once, so that it opens several connections
		wg.Go(func() {
			for range 20 {
				p.try([][]byte{[]byte("PING")})
			}
		})
	}
	wg.Wait()
	first.Close() // a restart
	for len(conns) > 0 {
		(<-conns).Close()
	}
	second, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	go serve(second, conns)
	start := time.Now()
	for p.do([][]byte{[]byte("PING")}) != "OK" {
		time.Sleep(time.Millisecond)
	}
	if took := time.Since(start); took > 2*passOnPause {
		t.Errorf("reachable again after %v", took)
	}
}
