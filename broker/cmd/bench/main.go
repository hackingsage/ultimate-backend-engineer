// Command bench measures the broker: how many events it confirms per second, how fast they can be read, and how long a
// transfer takes from the ledger to a reader.
//
//	bench produce -concurrency 64 -batch 1 -duration 4s
//	bench read
//	bench latency -ledger http://127.0.0.1:8081 -n 200   (the ledger's admin token in LOADGEN_ADMIN_TOKEN)
//
// The broker's password comes from BROKER_PASSWORD.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	broker   = flag.String("url", "http://127.0.0.1:9001", "where the broker is")
	topic    = flag.String("topic", "bench", "which topic")
	password = os.Getenv("BROKER_PASSWORD")
	client   = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bench produce|read|latency [options]")
		os.Exit(2)
	}
	mode := os.Args[1]
	os.Args = append(os.Args[:1], os.Args[2:]...)
	concurrency := flag.Int("concurrency", 1, "requests in flight at once")
	batch := flag.Int("batch", 1, "events per request")
	size := flag.Int("size", 100, "bytes per event")
	duration := flag.Duration("duration", 4*time.Second, "how long to send")
	ledger := flag.String("ledger", "http://127.0.0.1:8081", "where the ledger is")
	n := flag.Int("n", 200, "how many transfers")
	flag.Parse()
	var err error
	switch mode {
	case "produce":
		err = produce(*concurrency, *batch, *size, *duration)
	case "read":
		err = read()
	case "latency":
		err = latency(*ledger, *n)
	default:
		err = fmt.Errorf("unknown mode %q", mode)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func call(method, url, token string, body, out any) (int, error) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, url, bytes.NewReader(raw))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Idempotency-Key", rand.Text())
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, err
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, int(p*float64(len(sorted))))]
}

// produce sends events with this many requests in flight, and counts what was confirmed.
func produce(concurrency, batch, size int, duration time.Duration) error {
	value, _ := json.Marshal(strings.Repeat("x", size-2)) // a JSON string of size bytes
	var events []map[string]any
	for i := range batch {
		events = append(events, map[string]any{"key": fmt.Sprint("key-", i%64), "value": json.RawMessage(value)})
	}
	body := map[string]any{"events": events}
	var confirmed, failed atomic.Int64
	var mu sync.Mutex
	var took []time.Duration
	var wg sync.WaitGroup
	end := time.Now().Add(duration)
	for range concurrency {
		wg.Go(func() {
			var mine []time.Duration
			for time.Now().Before(end) {
				start := time.Now()
				if s, err := call("POST", *broker+"/topics/"+*topic+"/events", password, body, nil); err != nil || s != 200 {
					failed.Add(1)
					continue
				}
				mine = append(mine, time.Since(start))
				confirmed.Add(int64(batch))
			}
			mu.Lock()
			took = append(took, mine...)
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(took)
	fmt.Printf("produce concurrency=%-3d batch=%-4d %9.0f events/s   p50 %6.1f ms   p99 %6.1f ms   failed %d\n",
		concurrency, batch, float64(confirmed.Load())/duration.Seconds(),
		ms(percentile(took, 0.5)), ms(percentile(took, 0.99)), failed.Load())
	return nil
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

type fetched struct {
	Events []struct {
		Value json.RawMessage
	}
	Next int64
}

// read reads every partition of the topic from the start to the end, one after the other.
func read() error {
	start, total := time.Now(), 0
	for p := 0; ; p++ {
		var info struct{ Next int64 }
		s, err := call("GET", fmt.Sprintf("%s/topics/%s/partitions/%d", *broker, *topic, p), password, nil, &info)
		if s == 404 {
			break
		}
		if err != nil || s != 200 {
			return fmt.Errorf("partition %d: %d %v", p, s, err)
		}
		for offset := int64(0); offset < info.Next; {
			var f fetched
			if s, err := call("GET", fmt.Sprintf("%s/topics/%s/partitions/%d/events?offset=%d&max_bytes=4194304", *broker, *topic, p, offset), password, nil, &f); err != nil || s != 200 {
				return fmt.Errorf("reading: %d %v", s, err)
			}
			total += len(f.Events)
			offset = f.Next
		}
	}
	took := time.Since(start)
	fmt.Printf("read %d events in %.2f s: %9.0f events/s\n", total, took.Seconds(), float64(total)/took.Seconds())
	return nil
}

// latency makes transfers one after the other, and measures how long each takes from the ledger's answer until a reader
// has its event.
func latency(ledger string, n int) error {
	admin := os.Getenv("LOADGEN_ADMIN_TOKEN")
	var ids [2]string
	for i := range ids {
		var a struct{ ID string }
		if s, err := call("POST", ledger+"/v1/accounts", admin, map[string]string{"name": "bench", "currency": "INR"}, &a); err != nil || s != 201 {
			return fmt.Errorf("account: %d %v", s, err)
		}
		ids[i] = a.ID
	}
	if s, err := call("POST", ledger+"/v1/deposits", admin, map[string]any{"to_account": ids[0], "amount": 1_000_000, "currency": "INR"}, nil); err != nil || s != 201 {
		return fmt.Errorf("deposit: %d %v", s, err)
	}
	time.Sleep(time.Second) // let the deposit's event go by

	// The reader: one long poll per partition, all the time, noting when each transfer's event arrives.
	seen := map[string]time.Time{}
	var mu sync.Mutex
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for p := 0; ; p++ {
		var info struct{ Next int64 }
		if s, _ := call("GET", fmt.Sprintf("%s/topics/ledger.entries/partitions/%d", *broker, p), password, nil, &info); s != 200 {
			break
		}
		readers.Go(func() {
			for offset := info.Next; ; {
				select {
				case <-stop:
					return
				default:
				}
				var f fetched
				if s, err := call("GET", fmt.Sprintf("%s/topics/ledger.entries/partitions/%d/events?offset=%d&wait_ms=1000", *broker, p, offset), password, nil, &f); err != nil || s != 200 {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				now := time.Now()
				mu.Lock()
				for _, e := range f.Events {
					var ev struct{ Transfer string }
					json.Unmarshal(e.Value, &ev)
					if _, ok := seen[ev.Transfer]; !ok {
						seen[ev.Transfer] = now
					}
				}
				mu.Unlock()
				offset = f.Next
			}
		})
	}
	var took []time.Duration
	for range n {
		var t struct{ ID string }
		if s, err := call("POST", ledger+"/v1/transfers", admin, map[string]any{"from_account": ids[0], "to_account": ids[1], "amount": 1, "currency": "INR"}, &t); err != nil || s != 201 {
			return fmt.Errorf("transfer: %d %v", s, err)
		}
		answered := time.Now()
		for deadline := answered.Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			mu.Lock()
			at, ok := seen[t.ID]
			mu.Unlock()
			if ok {
				took = append(took, max(at.Sub(answered), 0))
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("transfer %s never reached the reader", t.ID)
			}
		}
	}
	close(stop)
	slices.Sort(took)
	fmt.Printf("latency n=%d   from the ledger's answer to a reader: p50 %6.1f ms   p95 %6.1f ms   max %6.1f ms\n",
		n, ms(percentile(took, 0.5)), ms(percentile(took, 0.95)), ms(took[len(took)-1]))
	return nil
}
