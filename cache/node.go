package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxClients  = 10_000
	maxKey      = 512
	idleLimit   = 5 * time.Minute
	unreadLimit = 5 * time.Second // for a client that doesn't read its answers
	// Whoever asks us is waiting, and would rather go without the cache than wait for a frozen node.
	passOnLimit = 10 * time.Millisecond
	passOnPause = 200 * time.Millisecond // after a failure, don't even try
)

type node struct {
	cfg    config
	self   int
	ring   *ring
	shards []*shard
	outbox []chan message // by node
	heard  []atomic.Int64 // by node: when it last said something, for telling a cut cable from a quiet one
	others []*passer      // by node
	log    *slog.Logger

	clients           atomic.Int64
	commands, passed  atomic.Int64
	served            func(shard int, epoch uint64) // for the tests: called right before an answer goes out
	client, peerplane net.Listener
}

func newNode(c config, self int, log *slog.Logger) (*node, error) {
	n := &node{cfg: c, self: self, ring: newRing(len(c.Nodes), pointsPerShard), log: log, heard: make([]atomic.Int64, len(c.Nodes))}
	saved, err := n.loadBallots()
	if err != nil {
		return nil, err
	}
	for i, nc := range c.Nodes {
		n.outbox = append(n.outbox, make(chan message, 256))
		n.others = append(n.others, &passer{addr: nc.Client, password: c.Password})
		home, copy := i, (i+1)%len(c.Nodes)
		s := &shard{id: i, feed: newFeed(c.MaxBytes + 16<<20)} // a whole shard must fit, and some news on top
		if self == home || self == copy {
			s.store = newStore(c.MaxBytes, time.Now)
		}
		s.election = newElection(electionConfig{Shard: i, Self: self, Nodes: len(c.Nodes), Candidate: s.store != nil,
			GreetEvery: greetEvery, Lease: leaseTime, Patience: patience, Random: randomFloat,
			Save: func(b ballot) error { return n.saveBallot(i, b) }}, saved[i], clock())
		n.shards = append(n.shards, s)
	}
	return n, nil
}

// ANCHOR: ballots

// ballots are in one small file per shard. The new one is complete on the disk before it replaces the old one: a power cut
// leaves one or the other, and never half of each.
func (n *node) ballotPath(shard int) string {
	return filepath.Join(n.cfg.DataDir, fmt.Sprintf("votes-%s-%d.json", n.cfg.Nodes[n.self].Name, shard))
}

func (n *node) saveBallot(shard int, b ballot) error {
	raw, _ := json.Marshal(b) // two numbers: can't fail
	f, err := os.Create(n.ballotPath(shard) + ".new")
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		n.log.Error("can't save a vote, so it isn't given", "error", err.Error())
		return err
	}
	if err := os.Rename(f.Name(), n.ballotPath(shard)); err != nil || runtime.GOOS == "windows" {
		return err
	}
	dir, err := os.Open(n.cfg.DataDir) // elsewhere, the new name is safe only once the folder is
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (n *node) loadBallots() ([]ballot, error) {
	saved := make([]ballot, len(n.cfg.Nodes))
	for i := range saved {
		raw, err := os.ReadFile(n.ballotPath(i))
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err == nil {
			err = json.Unmarshal(raw, &saved[i])
		}
		if err != nil {
			return nil, fmt.Errorf("the saved votes can't be read, and without them this node might vote twice: %w", err)
		}
	}
	return saved, nil
}

// ANCHOR_END: ballots

// listen opens both ports, so that a wrong address is an error at the start.
func (n *node) listen() (err error) {
	if n.client, err = net.Listen("tcp", n.cfg.Nodes[n.self].Client); err != nil {
		return err
	}
	if n.peerplane, err = net.Listen("tcp", n.cfg.Nodes[n.self].Peer); err != nil {
		n.client.Close()
	}
	return err
}

// run does everything until ctx ends.
func (n *node) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	accept := func(ln net.Listener, serve func(net.Conn)) {
		for {
			conn, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			} else if err != nil { // too many open files, for example: that passes
				n.log.Error("can't accept a connection", "error", err.Error())
				pause(ctx, 100*time.Millisecond)
				continue
			}
			wg.Go(func() {
				defer context.AfterFunc(ctx, func() { conn.Close() })()
				serve(conn)
			})
		}
	}
	wg.Go(func() { accept(n.client, n.serveClient) })
	wg.Go(func() { accept(n.peerplane, n.servePeer) })
	for i, s := range n.shards {
		if i != n.self {
			wg.Go(func() { n.talkTo(ctx, i) })
		}
		if s.store != nil && len(n.shards) > 1 {
			wg.Go(func() { n.feedCopy(ctx, s) })
		}
	}
	wg.Go(func() { n.tick(ctx) })
	<-ctx.Done()
	n.client.Close()
	n.peerplane.Close()
}

// tick moves the elections along and removes what has expired.
func (n *node) tick(ctx context.Context) {
	leading := make([]bool, len(n.shards))
	for ctx.Err() == nil {
		for i, s := range n.shards {
			now := clock()
			s.mu.Lock()
			messages := s.election.tick(now)
			epoch, ok := s.leadLocked(now)
			s.mu.Unlock()
			n.send(messages)
			if ok != leading[i] {
				leading[i] = ok
				n.log.Info("leadership", "shard", i, "leading", ok, "epoch", epoch)
			}
			if ok {
				s.store.sweep(1000) // the copy gets the deletions from us
			}
		}
		pause(ctx, 20*time.Millisecond)
	}
}

// serveClient answers one client's commands, in order.
func (n *node) serveClient(conn net.Conn) {
	defer conn.Close()
	if n.clients.Add(1) > maxClients {
		n.clients.Add(-1)
		return
	}
	defer n.clients.Add(-1)
	w := bufio.NewWriter(patient{conn})
	from := &limited{conn, math.MaxInt64}
	r := bufio.NewReader(flushFirst{from, w})
	allowed, routed := n.cfg.Password == "", false
	if !allowed {
		from.left = 4 << 10 // enough to log in
	}
	for {
		wait := idleLimit
		if !allowed {
			wait = 5 * time.Second
		}
		conn.SetReadDeadline(time.Now().Add(wait))
		args, err := readCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		n.commands.Add(1)
		name := strings.ToUpper(string(args[0]))
		var answer any
		switch {
		case name == "AUTH":
			// AUTH password, or AUTH user password: there are no users here, but some clients send one
			allowed = len(args) > 1 && (n.cfg.Password == "" || same(string(args[len(args)-1]), n.cfg.Password))
			answer = "OK"
			if !allowed {
				answer = respError("WRONGPASS wrong password")
			} else {
				from.left = math.MaxInt64
			}
		case !allowed:
			answer = respError("NOAUTH Authentication required.")
		case name == "ROUTED": // another node speaks for its client. Don't pass its commands on again, or they could go in circles.
			routed, answer = true, "OK"
		case name == "QUIT":
			writeReply(w, "OK")
			w.Flush()
			return
		default:
			answer = n.do(name, args, !routed)
		}
		if err := writeReply(w, answer); err != nil {
			return
		}
	}
}

// flushFirst sends the waiting answers right before we wait for the client. So a hundred commands in one go get their
// answers in one go too, and nobody waits for an answer that sits in our buffer.
type flushFirst struct {
	from io.Reader
	w    *bufio.Writer
}

func (f flushFirst) Read(b []byte) (int, error) {
	if err := f.w.Flush(); err != nil {
		return 0, err
	}
	return f.from.Read(b)
}

// patient gives every write to a client a deadline of its own. Somebody who never reads must not keep us for ever.
type patient struct{ net.Conn }

func (p patient) Write(b []byte) (int, error) {
	p.SetWriteDeadline(time.Now().Add(unreadLimit))
	return p.Conn.Write(b)
}

// ANCHOR: do

// do answers a command that isn't about the connection itself.
func (n *node) do(name string, args [][]byte, mayPassOn bool) any {
	c, known := commands[name]
	if !known {
		return respError(fmt.Sprintf("ERR unknown command '%.40s'", args[0]))
	}
	if len(args) < c.least || c.most > 0 && len(args) > c.most {
		return respError(fmt.Sprintf("ERR wrong number of arguments for '%s' command", strings.ToLower(name)))
	}
	if c.about != nil {
		return c.about(n, args)
	}
	if len(args) > 2 && c.each { // DEL a b c: each key may belong to another shard
		total := int64(0)
		for _, key := range args[1:] {
			got, ok := n.do(name, [][]byte{args[0], key}, mayPassOn).(int64)
			if !ok {
				return respError("ERR not all of the keys could be reached")
			}
			total += got
		}
		return total
	}
	if len(args[1]) > maxKey {
		return respError("ERR a key can have at most 512 bytes")
	}
	shard := n.ring.shard(string(args[1]))
	s := n.shards[shard]
	// With the shard's lock held, from the question whether we lead until the work is done. Otherwise we could stand still in
	// between, become somebody's copy meanwhile, and then change the new leader's data.
	s.mu.Lock()
	epoch, ok := s.leadLocked(clock())
	var answer any
	if ok {
		answer = c.run(s.store, args)
	}
	leader, _, someone := s.election.leader()
	s.mu.Unlock()
	if !ok {
		if !someone || leader == n.self || !mayPassOn {
			return respError("NOLEADER " + errNoLeader.Error())
		}
		n.passed.Add(1)
		return n.others[leader].do(args)
	}
	// Ask again, right before answering. We may have been frozen in between, for so long that somebody else is in charge now.
	if now, ok := s.lead(clock()); !ok || now != epoch {
		return respError("NOLEADER this node lost its place while it worked on the command; it may or may not have been done")
	}
	if n.served != nil {
		n.served(shard, epoch)
	}
	return answer
}

// ANCHOR_END: do

type command struct {
	least, most int // how many arguments, the name included. most 0: any number
	each        bool
	run         func(s *store, args [][]byte) any
	about       func(n *node, args [][]byte) any // for commands without a key
}

var commands map[string]command

func init() { // not in the declaration, because info refers to commands, which refers to info
	commands = map[string]command{
		"PING": {least: 1, most: 2, about: func(_ *node, args [][]byte) any {
			if len(args) == 2 {
				return args[1]
			}
			return "PONG"
		}},
		"INFO":    {least: 1, about: func(n *node, _ [][]byte) any { return []byte(n.info()) }},
		"DBSIZE":  {least: 1, most: 1, about: func(n *node, _ [][]byte) any { return n.size() }},
		"COMMAND": {least: 1, about: func(*node, [][]byte) any { return []any{} }}, // redis-cli asks at the start
		"GET": {least: 2, most: 2, run: func(s *store, args [][]byte) any {
			if value, ok := s.get(string(args[1])); ok {
				return value
			}
			return nil
		}},
		"SET": {least: 3, run: runSet},
		"DEL": {least: 2, each: true, run: func(s *store, args [][]byte) any { return number(s.del(string(args[1]))) }},
		"EXISTS": {least: 2, each: true, run: func(s *store, args [][]byte) any {
			_, exists := s.ttl(string(args[1]))
			return number(exists)
		}},
		"EXPIRE":  {least: 3, most: 3, run: func(s *store, args [][]byte) any { return runExpire(s, args, time.Second) }},
		"PEXPIRE": {least: 3, most: 3, run: func(s *store, args [][]byte) any { return runExpire(s, args, time.Millisecond) }},
		"TTL":     {least: 2, most: 2, run: func(s *store, args [][]byte) any { return runTTL(s, args, time.Second) }},
		"PTTL":    {least: 2, most: 2, run: func(s *store, args [][]byte) any { return runTTL(s, args, time.Millisecond) }},
		"INCR":    {least: 2, most: 2, run: func(s *store, args [][]byte) any { return runIncr(s, args[1], 1) }},
		"INCRBY": {least: 3, most: 3, run: func(s *store, args [][]byte) any {
			by, err := strconv.ParseInt(string(args[2]), 10, 64)
			if err != nil {
				return errNotInteger
			}
			return runIncr(s, args[1], by)
		}},
		"TAKE": {least: 4, most: 4, run: runTake},
	}
}

const errSyntax = respError("ERR syntax error")

func number(yes bool) int64 {
	if yes {
		return 1
	}
	return 0
}

// runSet is SET key value [EX seconds | PX milliseconds] [NX | XX].
func runSet(s *store, args [][]byte) any {
	var ttl time.Duration
	only := ""
	for i := 3; i < len(args); i++ {
		switch option := strings.ToUpper(string(args[i])); {
		case (option == "EX" || option == "PX") && ttl == 0 && i+1 < len(args):
			i++
			unit := time.Second
			if option == "PX" {
				unit = time.Millisecond
			}
			var err error
			if ttl, err = parseTTL(args[i], unit); err != nil {
				return errNotInteger
			} else if ttl <= 0 {
				return respError("ERR invalid expire time in 'set' command")
			}
		case (option == "NX" || option == "XX") && only == "":
			only = option
		default:
			return errSyntax
		}
	}
	if s.set(string(args[1]), args[2], ttl, only) {
		return "OK"
	}
	if only != "" {
		return nil
	}
	return errNoRoom
}

func parseTTL(arg []byte, unit time.Duration) (time.Duration, error) {
	n, err := strconv.ParseInt(string(arg), 10, 64)
	if limit := int64(100 * 365 * 24 * time.Hour / unit); err == nil && (n > limit || n < -limit) {
		err = errors.New("too large")
	}
	return time.Duration(n) * unit, err
}

func runExpire(s *store, args [][]byte, unit time.Duration) any {
	ttl, err := parseTTL(args[2], unit)
	if err != nil {
		return errNotInteger
	}
	if ttl <= 0 { // as Redis does: a time that is over already removes the key
		return number(s.del(string(args[1])))
	}
	return number(s.expire(string(args[1]), ttl))
}

func runTTL(s *store, args [][]byte, unit time.Duration) any {
	left, exists := s.ttl(string(args[1]))
	switch {
	case !exists:
		return int64(-2)
	case left == 0:
		return int64(-1)
	}
	return int64((left + unit/2) / unit)
}

func runIncr(s *store, key []byte, by int64) any {
	value, err := s.incr(string(key), by)
	if err != nil {
		return err // a respError
	}
	return value
}

// runTake is TAKE key per_minute burst: a token from a bucket, or how many milliseconds to wait for one.
func runTake(s *store, args [][]byte) any {
	perMinute, err1 := strconv.ParseFloat(string(args[2]), 64)
	burst, err2 := strconv.Atoi(string(args[3]))
	const year = 365 * 24 * 60 // minutes
	if err1 != nil || err2 != nil || !(perMinute > 0 && perMinute <= 1e9) || burst < 1 || burst > 1e9 || float64(burst)/perMinute > year {
		return respError("ERR per_minute must be a positive number and burst a positive integer, up to 1000000000, and an empty bucket must be full within a year")
	}
	ok, wait := s.take(string(args[1]), perMinute, burst)
	return []any{number(ok), int64((wait + time.Millisecond - 1) / time.Millisecond)}
}

// size is the number of keys that this node is in charge of.
func (n *node) size() int64 {
	total := int64(0)
	for _, s := range n.shards {
		if _, ok := s.lead(clock()); ok {
			keys, _ := s.store.stats()
			total += int64(keys)
		}
	}
	return total
}

func (n *node) info() string {
	var b strings.Builder
	fmt.Fprintf(&b, "node:%s\r\nclients:%d\r\ncommands:%d\r\npassed_on:%d\r\n", n.cfg.Nodes[n.self].Name, n.clients.Load(), n.commands.Load(), n.passed.Load())
	for i, s := range n.shards {
		now := clock()
		epoch, leads := s.lead(now)
		s.mu.Lock()
		leader, known, someone := s.election.leader()
		role, complete := "none", s.dataEpoch == known && now.Sub(s.lastWord) < leaseTime
		s.mu.Unlock()
		keys, bytes := 0, int64(0)
		if s.store != nil {
			keys, bytes = s.store.stats()
			role = "copy"
		}
		if leads {
			role, known = "leader", epoch
		}
		name := "nobody"
		if someone {
			name = n.cfg.Nodes[leader].Name
		}
		fmt.Fprintf(&b, "shard%d:role=%s,leader=%s,epoch=%d,up_to_date=%t,keys=%d,bytes=%d\r\n", i, role, name, known, role != "none" && complete, keys, bytes)
	}
	return b.String()
}

// passer passes commands on to another node, over connections that it keeps.
type passer struct {
	addr, password string
	mu             sync.Mutex
	free           []*passage
	pausedUntil    time.Time
}

type passage struct {
	net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	used time.Time
}

func (p *passer) do(args [][]byte) any {
	p.mu.Lock()
	paused := time.Now().Before(p.pausedUntil)
	p.mu.Unlock()
	if paused {
		return respError("NOLEADER " + errNoLeader.Error())
	}
	answer, err := p.try(args)
	if err != nil {
		p.mu.Lock()
		p.pausedUntil = time.Now().Add(passOnPause)
		for _, c := range p.free { // if the node has restarted, all of them are dead
			c.Close()
		}
		p.free = nil
		p.mu.Unlock()
		return respError("NOLEADER the node in charge of this key didn't answer; the command may or may not have been done")
	}
	return answer
}

func (p *passer) try(args [][]byte) (any, error) {
	c, err := p.get()
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(passOnLimit))
	answer, err := c.ask(args...)
	if err != nil {
		c.Close() // whatever comes on it later would be the answer to a question that nobody asks any more
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.used = time.Now()
	if len(p.free) < 100 {
		p.free = append(p.free, c)
	} else {
		c.Close()
	}
	return answer, nil
}

func (p *passer) get() (*passage, error) {
	p.mu.Lock()
	if last := len(p.free) - 1; last >= 0 {
		c := p.free[last]
		p.free = p.free[:last]
		if time.Since(c.used) < idleLimit/2 { // or the other side may be hanging up just now
			p.mu.Unlock()
			return c, nil
		}
		c.Close()
	}
	p.mu.Unlock()
	conn, err := net.DialTimeout("tcp", p.addr, passOnLimit)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(passOnLimit))
	c := &passage{Conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
	greetings := [][][]byte{{[]byte("ROUTED")}}
	if p.password != "" {
		greetings = [][][]byte{{[]byte("AUTH"), []byte(p.password)}, {[]byte("ROUTED")}}
	}
	for _, g := range greetings {
		if answer, err := c.ask(g...); err != nil || answer != "OK" {
			conn.Close()
			return nil, fmt.Errorf("%v %v", answer, err)
		}
	}
	return c, nil
}

func (c *passage) ask(args ...[]byte) (any, error) {
	if err := writeCommand(c.w, args...); err != nil {
		return nil, err
	}
	if err := c.w.Flush(); err != nil {
		return nil, err
	}
	return readReply(c.r)
}
