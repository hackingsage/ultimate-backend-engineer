// Command loadgen measures how many transfers per second the ledger API can make.
package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	randv2 "math/rand/v2"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

type client struct {
	url  string
	http *http.Client
}

func (c client) post(path, token string, body any) (status int, answer map[string]any) {
	raw, _ := json.Marshal(body)
	return c.send("POST", path, token, bytes.NewReader(raw))
}

// send sends one request. Status 0 means it got no answer.
func (c client) send(method, path, token string, body io.Reader) (status int, answer map[string]any) {
	r, err := http.NewRequest(method, c.url+path, body)
	if err != nil {
		return 0, map[string]any{"error": err.Error()}
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Idempotency-Key", rand.Text())
	resp, err := c.http.Do(r)
	if err != nil {
		return 0, map[string]any{"error": err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body) // read to the end, so the connection can be used again
	json.Unmarshal(raw, &answer)
	return resp.StatusCode, answer
}

// ANCHOR: percentile
// percentile expects sorted durations. At least p percent of them are no longer than the result.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[max(0, int(math.Ceil(p/100*float64(len(sorted))))-1)]
}

// ANCHOR_END: percentile

func main() {
	url := flag.String("url", "http://127.0.0.1:8081", "where the API is")
	accounts := flag.Int("accounts", 100, "how many accounts the money moves between (2 or more)")
	concurrency := flag.Int("concurrency", 8, "how many transfers are in progress at once")
	duration := flag.Duration("duration", 10*time.Second, "how long to measure")
	read := flag.Bool("read", false, "look at accounts instead of moving money")
	flag.Parse()
	if err := run(*url, *accounts, *concurrency, *duration, *read); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func run(url string, accounts, concurrency int, duration time.Duration, read bool) error {
	admin := os.Getenv("LOADGEN_ADMIN_TOKEN")
	if admin == "" || accounts < 2 || concurrency < 1 {
		return fmt.Errorf("set LOADGEN_ADMIN_TOKEN to an admin's session token, and use at least 2 accounts and 1 client")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = max(concurrency, 16) // the default of 2 would measure reconnecting
	c := client{url, &http.Client{Transport: transport, Timeout: 15 * time.Second}}

	ids, token, err := setUp(c, admin, accounts)
	if err != nil {
		return err
	}

	type result struct {
		took     []time.Duration
		statuses map[int]int
	}
	results := make([]result, concurrency)
	start := time.Now()
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			mine := result{statuses: map[int]int{}}
			for time.Since(start) < duration {
				from := randv2.IntN(len(ids))
				to := (from + 1 + randv2.IntN(len(ids)-1)) % len(ids)
				sent := time.Now()
				var status int
				if read {
					status, _ = c.send("GET", "/v1/accounts/"+ids[from], token, nil)
				} else {
					status, _ = c.post("/v1/transfers", token, map[string]any{
						"from_account": ids[from], "to_account": ids[to], "amount": 1, "currency": "INR"})
				}
				mine.took = append(mine.took, time.Since(sent))
				mine.statuses[status]++
			}
			results[i] = mine
		})
	}
	wg.Wait()
	elapsed := time.Since(start)

	var took []time.Duration
	statuses := map[int]int{}
	for _, r := range results {
		took = append(took, r.took...)
		for s, n := range r.statuses {
			statuses[s] += n
		}
	}
	slices.Sort(took)
	what := "transfers"
	if read {
		what = "reads"
	}
	ms := func(p float64) float64 { return float64(percentile(took, p).Microseconds()) / 1000 }
	fmt.Printf("accounts=%-5d concurrency=%-3d %8.1f %s/s   p50 %6.1f ms   p95 %6.1f ms   p99 %6.1f ms   max %6.1f ms   ",
		accounts, concurrency, float64(statuses[http.StatusCreated]+statuses[http.StatusOK])/elapsed.Seconds(), what, ms(50), ms(95), ms(99), ms(100))
	for _, s := range slices.Sorted(maps.Keys(statuses)) {
		fmt.Printf("status %d: %d  ", s, statuses[s])
	}
	fmt.Println()
	return nil
}

// setUp registers one user, and opens accounts with plenty of money in each.
func setUp(c client, admin string, n int) (ids []string, token string, err error) {
	login := map[string]string{"email": rand.Text() + "@loadgen.example", "password": rand.Text()}
	if status, a := c.post("/v1/users", "", login); status != http.StatusCreated {
		return nil, "", fmt.Errorf("register: %d %v", status, a)
	}
	status, a := c.post("/v1/sessions", "", login)
	if status != http.StatusCreated {
		return nil, "", fmt.Errorf("log in: %d %v", status, a)
	}
	token = a["token"].(string)

	ids = make([]string, n)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for worker := range errs {
		wg.Go(func() {
			for i := worker; i < n; i += len(errs) {
				status, a := c.post("/v1/accounts", token, map[string]any{"name": "load", "currency": "INR"})
				if status != http.StatusCreated {
					errs[worker] = fmt.Errorf("open an account: %d %v", status, a)
					return
				}
				ids[i] = a["id"].(string)
				status, a = c.post("/v1/deposits", admin, map[string]any{"to_account": ids[i], "amount": 1_000_000_000, "currency": "INR"})
				if status != http.StatusCreated {
					errs[worker] = fmt.Errorf("deposit: %d %v", status, a)
					return
				}
			}
		})
	}
	wg.Wait()
	return ids, token, cmp.Or(errs...)
}
