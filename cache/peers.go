package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/gob"
	"errors"
	"io"
	"math"
	"net"
	"time"
)

const (
	peerTimeout = time.Second // for connecting, and for every write
	quietLimit  = 3 * time.Second
	batchBytes  = 256 << 10
)

// hello opens every connection between nodes.
type hello struct {
	Password string
	From     int
	Data     bool   // this connection carries a shard's changes; otherwise it carries messages about elections
	Shard    int    // for data
	Epoch    uint64 // for data
}

// dataFrame is a piece of a shard's data on its way to the copy. An empty one says "I'm still here, and that's all there is".
type dataFrame struct {
	Changes  []change
	Complete bool // from here on, the copy has everything
}

// ANCHOR: messages

// talkTo keeps a connection to another node for messages about elections. They don't share it with the data: a greeting that
// waits behind a megabyte of changes would look like a dead leader.
func (n *node) talkTo(ctx context.Context, peer int) {
	for ctx.Err() == nil {
		conn, err := n.dialPeer(ctx, peer)
		if err == nil {
			out := gob.NewEncoder(conn)
			err = out.Encode(hello{Password: n.cfg.Password, From: n.self})
			// The other side never says anything here. So if reading ends, it's gone. Without this, we'd find out by losing the
			// next message, and that could be the vote that a restarted node is waiting for.
			gone := make(chan struct{})
			go func() { conn.Read(make([]byte, 1)); close(gone) }()
			// And if a cable was cut, the system tries to deliver old data again at ever longer intervals, up to minutes. So if
			// the other side has been silent for a while, a new connection is quicker when the cable is mended.
			beat := time.NewTicker(time.Second)
			since := time.Now()
			for err == nil {
				select {
				case <-gone:
					err = net.ErrClosed
				case <-beat.C:
					conn.SetWriteDeadline(time.Now().Add(peerTimeout))
					err = out.Encode(message{Kind: "here", From: n.self, To: peer})
					if heard := time.Unix(0, n.heard[peer].Load()); err == nil && time.Since(since) > quietLimit && time.Since(heard) > quietLimit {
						err = errors.New("silent for too long")
					}
				case m := <-n.outbox[peer]:
					conn.SetWriteDeadline(time.Now().Add(peerTimeout))
					err = out.Encode(m)
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			beat.Stop()
			conn.Close()
		}
		pause(ctx, greetEvery)
	}
}

// send hands messages to the connections. If one is stuck, its message is lost. That's allowed: the next greeting comes soon.
func (n *node) send(messages []message) {
	for _, m := range messages {
		if m.To == n.self {
			n.deliver(m)
			continue
		}
		select {
		case n.outbox[m.To] <- m:
		default:
		}
	}
}

func (n *node) deliver(m message) {
	if m.Shard < 0 || m.Shard >= len(n.shards) || m.From < 0 || m.From >= len(n.shards) {
		return
	}
	n.heard[m.From].Store(time.Now().UnixNano())
	if m.Kind == "here" {
		return
	}
	s := n.shards[m.Shard]
	now := clock()
	s.mu.Lock()
	answers := s.election.receive(m, now)
	if _, epoch, known := s.election.leader(); m.Kind == "greet" && known && epoch == m.Epoch {
		s.lastGreet = now
	}
	s.mu.Unlock()
	n.send(answers)
}

// ANCHOR_END: messages

// ANCHOR: feed_copy

// feedCopy brings a shard's copy up to date and keeps it there, for as long as we lead.
func (n *node) feedCopy(ctx context.Context, s *shard) {
	copy := (s.id + 1) % len(n.shards)
	if copy == n.self {
		copy = s.id // we are the copy, and have taken over: the shard's home is our copy now
	}
	for ctx.Err() == nil {
		if epoch := s.feed.leads(); epoch > 0 {
			if err := n.feedOnce(ctx, s, copy, epoch); err != nil && ctx.Err() == nil {
				n.log.Info("the copy has to start again", "shard", s.id, "reason", err.Error())
			}
		}
		pause(ctx, greetEvery)
	}
}

func (n *node) feedOnce(ctx context.Context, s *shard, copy int, epoch uint64) error {
	conn, err := n.dialPeer(ctx, copy)
	if err != nil {
		return err
	}
	defer conn.Close()
	w := bufio.NewWriterSize(conn, 64<<10)
	out := gob.NewEncoder(w)
	send := func(v any) error {
		conn.SetWriteDeadline(time.Now().Add(peerTimeout))
		if err := out.Encode(v); err != nil {
			return err
		}
		return w.Flush()
	}
	if err := send(hello{Password: n.cfg.Password, From: n.self, Data: true, Shard: s.id, Epoch: epoch}); err != nil {
		return err
	}
	everything, ok := s.feed.begin(epoch)
	if !ok {
		return errors.New("we don't lead any more")
	}
	complete := false
	for ctx.Err() == nil {
		ready := false // look before taking: what was added until then is part of what we take
		select {
		case <-everything:
			ready = !complete
		default:
		}
		changes, ok := s.feed.take(epoch)
		if !ok {
			return errors.New("it fell too far behind, or we don't lead any more")
		}
		for len(changes) > 0 { // in pieces, so that each has a deadline of its own
			size, i := 0, 0
			for i < len(changes) && size < batchBytes {
				size += len(changes[i].Key) + len(changes[i].Value)
				i++
			}
			if err := send(dataFrame{Changes: changes[:i]}); err != nil {
				return err
			}
			changes = changes[i:]
		}
		if err := send(dataFrame{Complete: ready}); err != nil {
			return err
		}
		complete = complete || ready
		select {
		case <-s.feed.more:
		case <-time.After(greetEvery): // an empty frame, or the copy would think that its data is getting old
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// ANCHOR_END: feed_copy

// servePeer answers one connection from another node.
func (n *node) servePeer(conn net.Conn) {
	defer conn.Close()
	stranger := &limited{conn, 4 << 10} // until we know the password, anybody could be talking to us
	in := gob.NewDecoder(bufio.NewReader(stranger))
	conn.SetReadDeadline(time.Now().Add(peerTimeout))
	var h hello
	if in.Decode(&h) != nil || !same(h.Password, n.cfg.Password) || h.Shard < 0 || h.Shard >= len(n.shards) {
		return
	}
	stranger.left = math.MaxInt64
	if !h.Data {
		conn.SetReadDeadline(time.Time{})
		for {
			var m message
			if in.Decode(&m) != nil {
				return
			}
			if m.From == h.From && m.To == n.self {
				n.deliver(m)
			}
		}
	}
	s, from := n.shards[h.Shard], &source{epoch: h.Epoch}
	if !s.follow(from, clock()) {
		return
	}
	for {
		conn.SetReadDeadline(time.Now().Add(quietLimit))
		var f dataFrame
		if in.Decode(&f) != nil || !s.receive(from, f, clock()) {
			return
		}
	}
}

// limited lets only so many bytes through, until somebody raises left.
type limited struct {
	from io.Reader
	left int64
}

func (l *limited) Read(b []byte) (int, error) {
	if l.left <= 0 {
		return 0, errTooLarge
	}
	n, err := l.from.Read(b[:min(int64(len(b)), l.left)])
	l.left -= int64(n)
	return n, err
}

func (n *node) dialPeer(ctx context.Context, peer int) (net.Conn, error) {
	return (&net.Dialer{Timeout: peerTimeout}).DialContext(ctx, "tcp", n.cfg.Nodes[peer].Peer)
}

// same compares two secrets without telling, by the time it takes, how much of a guess was right.
func same(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
