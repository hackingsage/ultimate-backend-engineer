package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cacheTimeout = 50 * time.Millisecond // for a whole call, connecting included
	cachePause   = time.Second           // for how long we leave a broken cache alone
	cacheConns   = 32
	maxReply     = 64 << 10 // what we store is far smaller
	maxReplies   = 64       // in an array
)

// ANCHOR: cache

// cache talks to the distributed cache. Any of its nodes can be asked for any key, so one that works is enough.
// Everything here can fail at any time, and the callers must be able to do without it.
type cache struct {
	addrs          []string
	password       string
	timeout, pause time.Duration
	log            *slog.Logger
	slots          chan struct{} // one for every connection in use

	mu        sync.Mutex
	current   int          // the address that worked last
	idle      []*cacheConn // all to the current address
	restUntil time.Time    // zero while the cache works
	trying    bool         // the pause is over, and somebody is finding out whether the cache is back
}

type cacheConn struct {
	net.Conn
	r *bufio.Reader
}

// cacheError is an answer such as "NOLEADER ...". It's about one key, and the cache as a whole is fine.
type cacheError string

var errResting = errors.New("the cache failed a moment ago")

func newCache(addrs []string, password string, log *slog.Logger) *cache {
	return &cache{addrs: addrs, password: password, timeout: cacheTimeout, pause: cachePause, log: log, slots: make(chan struct{}, cacheConns)}
}

// do sends the commands in one trip, and returns an answer for each: nil, a string, an int64, a []any or a cacheError.
//
// It takes a deadline and no context: if a client hangs up, that must not look as if the cache had failed.
func (c *cache) do(deadline time.Time, commands ...[]string) ([]any, error) {
	c.mu.Lock()
	resting := !c.restUntil.IsZero()
	if resting && (c.trying || time.Now().Before(c.restUntil)) {
		c.mu.Unlock()
		return nil, errResting
	}
	c.trying = resting // then this call is the one that finds out
	c.mu.Unlock()

	replies, err := c.trip(deadline, commands...)

	c.mu.Lock()
	defer c.mu.Unlock()
	if resting {
		c.trying = false
		if err == nil {
			c.restUntil = time.Time{}
			c.log.Info("the cache is back")
		}
	} else if err != nil && c.restUntil.IsZero() {
		c.log.Warn("the cache is unavailable", "error", err.Error())
	}
	if err != nil {
		c.restUntil = time.Now().Add(c.pause)
	}
	return replies, err
}

// ANCHOR_END: cache

// ANCHOR: trip

// trip tries one address after the other. After a failure in the middle, a command may have been done already and is
// sent again. For ours that's harmless: at worst, a bucket loses a token too many.
func (c *cache) trip(deadline time.Time, commands ...[]string) (replies []any, err error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-time.After(time.Until(deadline)):
		return nil, errors.New("all connections are busy")
	}
	c.mu.Lock()
	first := c.current
	c.mu.Unlock()
	for i := range c.addrs {
		// Each address gets a fair share of what's left, or a frozen one would use up the time of the others.
		share := time.Until(deadline) / time.Duration(len(c.addrs)-i)
		replies, err = c.ask((first+i)%len(c.addrs), time.Now().Add(share), commands)
		if err == nil {
			return replies, nil
		}
	}
	return nil, err
}

func (c *cache) ask(address int, deadline time.Time, commands [][]string) ([]any, error) {
	if conn := c.reuse(address); conn != nil {
		if replies, err := conn.trip(deadline, commands); err == nil {
			c.keep(address, conn)
			return replies, nil
		}
		// Never use it again: the answer may still come, and somebody else would take it for theirs.
		conn.Close()
		// The node may only have restarted since we connected. If time is left, a new connection will tell.
	}
	dialer := net.Dialer{Deadline: deadline}
	raw, err := dialer.Dial("tcp", c.addrs[address])
	if err != nil {
		return nil, err
	}
	conn := &cacheConn{raw, bufio.NewReader(raw)}
	if c.password != "" { // goes along in the same trip
		commands = append([][]string{{"AUTH", c.password}}, commands...)
	}
	replies, err := conn.trip(deadline, commands)
	if err == nil && c.password != "" {
		if refused, ok := replies[0].(cacheError); ok {
			err = fmt.Errorf("logging in: %s", string(refused))
		}
		replies = replies[1:]
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	c.keep(address, conn)
	return replies, nil
}

func (conn *cacheConn) trip(deadline time.Time, commands [][]string) ([]any, error) {
	conn.SetDeadline(deadline) // for everything together, and not for each piece
	var b bytes.Buffer
	for _, args := range commands {
		fmt.Fprintf(&b, "*%d\r\n", len(args))
		for _, arg := range args {
			fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(arg), arg)
		}
	}
	if _, err := conn.Write(b.Bytes()); err != nil {
		return nil, err
	}
	replies := make([]any, len(commands))
	for i := range replies {
		var err error
		if replies[i], err = readReply(conn.r); err != nil {
			return nil, err
		}
	}
	if conn.r.Buffered() > 0 {
		return nil, errors.New("the cache sent more answers than there were questions")
	}
	return replies, nil
}

// ANCHOR_END: trip

func (c *cache) reuse(address int) *cacheConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	if address != c.current || len(c.idle) == 0 {
		return nil
	}
	conn := c.idle[len(c.idle)-1]
	c.idle = c.idle[:len(c.idle)-1]
	return conn
}

// keep saves a connection that has just worked, and moves to its address.
func (c *cache) keep(address int, conn *cacheConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if address != c.current {
		for _, old := range c.idle {
			old.Close()
		}
		c.current, c.idle = address, nil
	}
	c.idle = append(c.idle, conn)
}

// ANCHOR: read_reply

// readReply trusts nothing. Whoever answers may be broken, or something other than a cache.
func readReply(r *bufio.Reader) (any, error) {
	kind, text, err := readLine(r)
	if err != nil {
		return nil, err
	}
	if kind != '*' {
		return readValue(r, kind, text)
	}
	n, err := readSize(text, maxReplies)
	if err != nil || n < 0 {
		return nil, err
	}
	list := make([]any, n)
	for i := range list {
		kind, text, err := readLine(r)
		if err != nil {
			return nil, err
		}
		if list[i], err = readValue(r, kind, text); err != nil { // refuses an array in an array: we never ask for one
			return nil, err
		}
	}
	return list, nil
}

func readValue(r *bufio.Reader, kind byte, text string) (any, error) {
	switch kind {
	case '+':
		return text, nil
	case '-':
		return cacheError(text), nil
	case ':':
		return strconv.ParseInt(text, 10, 64)
	case '$':
		n, err := readSize(text, maxReply)
		if err != nil || n < 0 {
			return nil, err
		}
		value := make([]byte, n+2)
		if _, err := io.ReadFull(r, value); err != nil {
			return nil, err
		}
		if string(value[n:]) != "\r\n" {
			return nil, errors.New("a value from the cache is longer than announced")
		}
		return string(value[:n]), nil
	}
	return nil, fmt.Errorf("the cache sent something that begins with %q", kind)
}

func readLine(r *bufio.Reader) (kind byte, text string, err error) {
	line, err := r.ReadSlice('\n') // fails if the line doesn't fit into the reader's 4 KiB
	if err != nil {
		return 0, "", err
	}
	text, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok || text == "" {
		return 0, "", errors.New("the cache sent a broken line")
	}
	return text[0], text[1:], nil
}

// readSize returns -1 for "nothing here".
func readSize(text string, most int) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil || n < -1 || n > most {
		return 0, fmt.Errorf("the cache announced a size of %q", text)
	}
	return n, nil
}

// ANCHOR_END: read_reply
