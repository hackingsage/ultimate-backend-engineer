// bench measures the registry with real programs on this machine:
//
//	go run ./cmd/bench <registry program> <gateway program>
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	rounds    = 3
	allCopies = 10_000 // the registry's limit
	copyAddr  = "127.0.0.1:18090"
	gateway   = "127.0.0.1:18000"
)

var client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 300}}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "copy" { // the program that `registry run` starts: it answers everything
		log.Fatal(http.ListenAndServe(os.Args[2], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	}
	if len(os.Args) != 3 {
		log.Fatal("usage: bench <registry program> <gateway program>")
	}
	dir, err := os.MkdirTemp("", "registry-bench")
	check(err)
	c := newCluster(dir, os.Args[1])
	defer func() {
		for i := range c.nodes {
			c.kill(i)
		}
		time.Sleep(300 * time.Millisecond)
		os.RemoveAll(dir)
	}()
	c.leader()

	for round := range rounds {
		fmt.Printf("round %d\n", round+1)
		for _, clients := range []int{1, 10, 100} {
			c.changes(clients)
		}
	}
	for range 10 {
		c.failover()
	}
	for range 5 {
		c.newCopy(dir, os.Args[2])
	}
	c.reports()
}

func check(err error) {
	if err != nil {
		log.Panic(err) // so that main still stops the nodes
	}
}

type cluster struct {
	program, config string
	addrs           [3]string
	nodes           [3]*exec.Cmd
}

func newCluster(dir, program string) *cluster {
	c := &cluster{program: program, config: filepath.Join(dir, "nodes.json")}
	var nodes []map[string]string
	for i := range c.addrs {
		c.addrs[i] = fmt.Sprintf("127.0.0.1:%d", 18501+i)
		nodes = append(nodes, map[string]string{"name": strconv.Itoa(i), "client": c.addrs[i], "peer": fmt.Sprintf("127.0.0.1:%d", 18601+i), "dir": "node" + strconv.Itoa(i)})
	}
	raw, _ := json.Marshal(map[string]any{"nodes": nodes})
	check(os.WriteFile(c.config, raw, 0o600))
	for i := range c.nodes {
		c.start(i)
	}
	return c
}

func (c *cluster) start(i int) {
	c.nodes[i] = exec.Command(c.program, "serve", c.config, strconv.Itoa(i))
	check(c.nodes[i].Start())
}

func (c *cluster) kill(i int) {
	c.nodes[i].Process.Kill()
	c.nodes[i].Wait()
}

// ask returns the status, or 0 without an answer.
func ask(method, url, body string) (int, []byte) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	check(err)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (c *cluster) register(node, copy int) int {
	code, _ := ask("PUT", fmt.Sprintf("http://%s/v1/services/bench/copies/c%d", c.addrs[node], copy), fmt.Sprintf(`{"url":"http://10.0.%d.%d:80"}`, copy/250, copy%250))
	return code
}

// leader waits until all three agree on a leader that takes changes.
func (c *cluster) leader() int {
	for {
		found := map[int]int{}
		for _, addr := range c.addrs {
			var s struct {
				Leader  *int `json:"leader"`
				InTouch bool `json:"in_touch"`
			}
			if _, raw := ask("GET", "http://"+addr+"/v1/status", ""); json.Unmarshal(raw, &s) == nil && s.Leader != nil && s.InTouch {
				found[*s.Leader]++
			}
		}
		for leader, n := range found {
			if n == 3 && c.register(leader, 0) == 204 {
				return leader
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// changes lets clients register and sign off in turn, at the leader, for 5 seconds. Each is confirmed by a majority's disks.
func (c *cluster) changes(clients int) {
	leader := c.leader()
	var mu sync.Mutex
	var took []time.Duration
	var failed atomic.Int64
	var all sync.WaitGroup
	began := time.Now()
	for i := range clients {
		all.Go(func() {
			for n := 0; time.Since(began) < 5*time.Second; n++ {
				start, code := time.Now(), 0
				if n%2 == 0 {
					code = c.register(leader, 1+i)
				} else {
					code, _ = ask("DELETE", fmt.Sprintf("http://%s/v1/services/bench/copies/c%d", c.addrs[leader], 1+i), "")
				}
				if code != 204 {
					failed.Add(1)
					continue
				}
				mu.Lock()
				took = append(took, time.Since(start))
				mu.Unlock()
			}
		})
	}
	all.Wait()
	slices.Sort(took)
	fmt.Printf("changes, %3d clients: %6.0f per second, median %5.1f ms, 99%% within %5.1f ms, %d failed\n",
		clients, float64(len(took))/time.Since(began).Seconds(), ms(took[len(took)/2]), ms(took[len(took)*99/100]), failed.Load())
}

// failover kills the leader, and asks another node to register something until it works.
func (c *cluster) failover() {
	leader := c.leader()
	time.Sleep(time.Second)
	c.kill(leader)
	began := time.Now()
	for c.register((leader+1)%3, 0) != 204 {
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Printf("leader killed: a change works again after %5.2f s\n", time.Since(began).Seconds())
	c.start(leader)
}

// newCopy measures from the start of `registry run` to the first request that the gateway gets answered by the new copy.
func (c *cluster) newCopy(dir, program string) {
	c.leader()
	settings, _ := json.Marshal(map[string]any{"listen": gateway, "admin": "127.0.0.1:18001", "registry": map[string]any{"addresses": c.addrs},
		"limits": map[string]any{"address": map[string]int{"per_minute": 1e9, "burst": 1e9}},
		"routes": []any{map[string]any{"prefix": "/", "service": "hello"}}})
	path := filepath.Join(dir, "gateway.json")
	check(os.WriteFile(path, settings, 0o600))
	g := exec.Command(program, "serve", path)
	check(g.Start())
	defer func() { g.Process.Kill(); g.Wait() }()
	time.Sleep(3 * time.Second) // it follows the list by now, and has no copy

	self, err := os.Executable()
	check(err)
	run := exec.Command(c.program, "run", "--name", "hello", "--url", "http://"+copyAddr, "--ready", "/", "--", self, "copy", copyAddr)
	run.Env = append(os.Environ(), "REGISTRY_ADDRESSES="+strings.Join(c.addrs[:], ","))
	stderr, err := run.StderrPipe()
	check(err)
	began := time.Now()
	check(run.Start())
	var direct time.Duration
	for {
		if direct == 0 {
			if code, _ := ask("GET", "http://"+copyAddr, ""); code == 200 {
				direct = time.Since(began)
			}
		}
		if code, _ := ask("GET", "http://"+gateway+"/hello", ""); code == 200 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Printf("registry run: the program answers after %4.0f ms, and through the gateway after %4.0f ms\n", ms(direct), ms(time.Since(began)))
	log := make([]byte, 4096)
	n, _ := stderr.Read(log)
	run.Process.Kill()
	if _, rest, ok := strings.Cut(string(log[:n]), "pid="); ok { // run is gone, but its program lives on
		if pid, err := strconv.Atoi(strings.FieldsFunc(rest, func(r rune) bool { return r < '0' || r > '9' })[0]); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				p.Kill()
			}
		}
	}
	run.Wait()
	for range 100 {
		if code, _ := ask("GET", "http://"+copyAddr, ""); code == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	client.CloseIdleConnections()
}

// reports fills the list, and then sends reports as fast as it can, to all three nodes.
func (c *cluster) reports() {
	leader := c.leader()
	var all sync.WaitGroup
	var next atomic.Int64
	for range 100 {
		all.Go(func() {
			for i := int(next.Add(1)); i < allCopies-10; i = int(next.Add(1)) {
				if code := c.register(leader, i); code != 204 {
					log.Printf("registering: %d", code)
				}
			}
		})
	}
	all.Wait()
	for round := range rounds {
		var good, bad atomic.Int64
		began := time.Now()
		for range 100 {
			all.Go(func() {
				for time.Since(began) < 5*time.Second {
					i := 1 + int(next.Add(1))%(allCopies-20)
					if code, _ := ask("POST", fmt.Sprintf("http://%s/v1/services/bench/copies/c%d/alive", c.addrs[i%3], i), ""); code == 204 {
						good.Add(1)
					} else {
						bad.Add(1)
					}
				}
			})
		}
		all.Wait()
		fmt.Printf("reports, round %d, %d copies on the list: %.0f per second, %d failed\n", round+1, allCopies-11, float64(good.Load())/time.Since(began).Seconds(), bad.Load())
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
