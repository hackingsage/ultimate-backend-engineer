// Command bench measures a cache node: commands per second, and how long nobody answers after a leader dies.
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type client struct {
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
}

func dial(addr string) (*client, error) {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return nil, err
	}
	c := &client{conn, bufio.NewReaderSize(conn, 64<<10), bufio.NewWriterSize(conn, 64<<10)}
	if password := os.Getenv("CACHE_PASSWORD"); password != "" {
		c.write("AUTH", password)
		if answer, err := c.answer(); err != nil || answer != "+OK" {
			return nil, fmt.Errorf("%s %v", answer, err)
		}
	}
	return c, nil
}

func (c *client) write(args ...string) {
	fmt.Fprintf(c.w, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(c.w, "$%d\r\n%s\r\n", len(a), a)
	}
}

// answer reads one answer, and returns its first line. That's enough to know whether it worked.
func (c *client) answer() (string, error) {
	c.w.Flush()
	line, err := c.r.ReadString('\n')
	line = strings.TrimSpace(line)
	if err == nil && strings.HasPrefix(line, "$") && line != "$-1" {
		n, _ := strconv.Atoi(line[1:])
		_, err = c.r.Discard(n + 2)
	}
	return line, err
}

func main() {
	addr := flag.String("addr", "127.0.0.1:7001", "which node to ask")
	clients := flag.Int("clients", 1, "how many ask at the same time")
	pipeline := flag.Int("pipeline", 1, "how many commands each one sends in one go")
	keys := flag.Int("keys", 1000, "over how many keys")
	duration := flag.Duration("duration", 2*time.Second, "how long to measure")
	pause := flag.Bool("pause", false, "count with one client, and report the longest time without an answer")
	flag.Parse()
	var err error
	if *pause {
		err = longestPause(*addr, *duration)
	} else {
		err = commands(*addr, *clients, *pipeline, *keys, *duration)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func commands(addr string, clients, pipeline, keys int, duration time.Duration) error {
	first, err := dial(addr)
	if err != nil {
		return err
	}
	value := string(bytes.Repeat([]byte("x"), 100))
	for i := range keys {
		first.write("SET", fmt.Sprint("bench:", i), value)
		if answer, err := first.answer(); answer != "+OK" {
			return fmt.Errorf("%s %v", answer, err)
		}
	}
	for _, kind := range []string{"GET", "SET"} {
		counts, errs := make([]int, clients), make([]error, clients)
		start := time.Now()
		var wg sync.WaitGroup
		for i := range clients {
			wg.Go(func() {
				c, err := dial(addr)
				for n := i; err == nil && time.Since(start) < duration; {
					for range pipeline {
						n++
						if key := fmt.Sprint("bench:", n%keys); kind == "GET" {
							c.write("GET", key)
						} else {
							c.write("SET", key, value)
						}
					}
					for range pipeline {
						var answer string
						if answer, err = c.answer(); err == nil && strings.HasPrefix(answer, "-") {
							err = fmt.Errorf("%s", answer)
						}
						if err != nil {
							break
						}
						counts[i]++
					}
				}
				errs[i] = err
			})
		}
		wg.Wait()
		total := 0
		for i, n := range counts {
			if errs[i] != nil {
				return errs[i]
			}
			total += n
		}
		fmt.Printf("%s  clients=%-3d pipeline=%-3d %9.0f commands/s\n", kind, clients, pipeline, float64(total)/time.Since(start).Seconds())
	}
	return nil
}

func longestPause(addr string, duration time.Duration) error {
	c, err := dial(addr)
	if err != nil {
		return err
	}
	last, longest, failed, worked := time.Now(), time.Duration(0), 0, 0
	for start := time.Now(); time.Since(start) < duration; time.Sleep(time.Millisecond) {
		c.write("INCR", "bench:pause")
		answer, err := c.answer()
		if err != nil {
			return err
		}
		if strings.HasPrefix(answer, ":") {
			worked++
			longest = max(longest, time.Since(last))
			last = time.Now()
		} else {
			failed++
		}
	}
	longest = max(longest, time.Since(last)) // perhaps nobody has answered since
	fmt.Printf("longest time without an answer: %4d ms   (%d commands worked, %d were refused)\n", longest.Milliseconds(), worked, failed)
	return nil
}
