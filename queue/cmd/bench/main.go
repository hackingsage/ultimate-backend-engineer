// Command bench measures the queue with jobs that do nothing: how many per second, and how soon a new one starts.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type bench struct {
	url, producer, worker, queue string
	http                         *http.Client
}

func (b bench) post(path, token string, body, out any) error {
	raw, _ := json.Marshal(body)
	r, err := http.NewRequest("POST", b.url+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := b.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode >= 300 {
		err = fmt.Errorf("%s: %d %s", path, resp.StatusCode, raw)
	}
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (b bench) add() error {
	return b.post("/v1/jobs", b.producer, map[string]any{"queue": b.queue, "kind": "nothing", "payload": time.Now().UnixNano()}, nil)
}

type leased struct {
	Token string
	Job   struct{ Payload int64 } // when it was added
}

func (b bench) take(max, wait int) ([]leased, error) {
	var out struct{ Leases []leased }
	err := b.post("/v1/leases", b.worker, map[string]any{"queue": b.queue, "worker": "bench", "max": max, "wait_seconds": wait}, &out)
	return out.Leases, err
}

func (b bench) complete(l leased) error {
	return b.post("/v1/leases/"+l.Token+"/complete", b.worker, struct{}{}, nil)
}

func main() {
	mode := flag.String("mode", "throughput", "throughput or latency")
	url := flag.String("url", "http://127.0.0.1:8082", "where the queue is")
	workers := flag.Int("workers", 8, "how many workers")
	batch := flag.Int("batch", 1, "how many jobs a worker takes at once")
	jobs := flag.Int("jobs", 4000, "how many jobs")
	flag.Parse()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 200
	b := bench{*url, os.Getenv("PRODUCER_TOKEN"), os.Getenv("WORKER_TOKEN"), "bench-" + strings.ToLower(rand.Text()[:8]),
		&http.Client{Transport: transport, Timeout: 30 * time.Second}}
	run := b.throughput
	if *mode == "latency" {
		run = b.latency
	}
	if err := run(*workers, *batch, *jobs); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

// each runs f n times at once and returns the first error.
func each(n int, f func() error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = f() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// throughput adds all jobs first, and then measures how long the workers need to empty the queue.
func (b bench) throughput(workers, batch, jobs int) error {
	start := time.Now()
	if err := each(32, func() error {
		for range jobs / 32 {
			if err := b.add(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	jobs = jobs / 32 * 32
	added := time.Since(start)
	start = time.Now()
	err := each(workers, func() error {
		for {
			got, err := b.take(batch, 0)
			if err != nil || len(got) == 0 {
				return err
			}
			for _, l := range got {
				if err := b.complete(l); err != nil {
					return err
				}
			}
		}
	})
	fmt.Printf("throughput  workers=%-3d batch=%-3d %7.0f jobs/s done   (added by 32 clients: %.0f jobs/s)\n",
		workers, batch, float64(jobs)/time.Since(start).Seconds(), float64(jobs)/added.Seconds())
	return err
}

// latency adds a job every 10 ms while the workers are waiting, and measures how long each one waits.
func (b bench) latency(workers, batch, jobs int) error {
	var mu sync.Mutex
	var waits []time.Duration
	done := make(chan error, 1)
	go func() {
		done <- each(workers, func() error {
			for {
				mu.Lock()
				all := len(waits) >= jobs
				mu.Unlock()
				if all {
					return nil
				}
				got, err := b.take(batch, 2)
				now := time.Now().UnixNano()
				if err != nil {
					return err
				}
				for _, l := range got {
					mu.Lock()
					waits = append(waits, time.Duration(now-l.Job.Payload))
					mu.Unlock()
					if err := b.complete(l); err != nil {
						return err
					}
				}
			}
		})
	}()
	time.Sleep(500 * time.Millisecond)
	for range jobs {
		if err := b.add(); err != nil {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-done; err != nil {
		return err
	}
	slices.Sort(waits)
	ms := func(p int) float64 { return float64(waits[(len(waits)-1)*p/100].Microseconds()) / 1000 }
	fmt.Printf("latency     workers=%-3d batch=%-3d p50 %7.1f ms   p95 %7.1f ms   p99 %7.1f ms   (from adding a job until a worker has it)\n",
		workers, batch, ms(50), ms(95), ms(99))
	return nil
}
