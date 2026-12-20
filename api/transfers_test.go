package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	randv2 "math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

// pair is two users with one INR account each; the first holds 100.
type pair struct {
	*testApp
	admin, alice, bob string // tokens
	from, to          string // accounts
}

func newPair(t *testing.T) pair {
	t.Helper()
	p := pair{testApp: newTestApp(t)}
	p.admin = p.testApp.admin(t)
	_, p.alice = p.user(t)
	_, p.bob = p.user(t)
	p.from, p.to = p.account(t, p.alice, "INR"), p.account(t, p.bob, "INR")
	p.deposit(t, p.admin, p.from, 100)
	return p
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	status, raw := p.transfer(p.alice, "k1", p.from, p.to, 30)
	if status != 201 {
		t.Fatalf("%d %s", status, raw)
	}
	if p.balance(t, p.from) != 70 || p.balance(t, p.to) != 30 {
		t.Errorf("balances %d and %d", p.balance(t, p.from), p.balance(t, p.to))
	}
	id := decodeObj(t, raw)["id"]
	if n := p.number(t, "select count(*) from entries where transfer_id = $1", id); n != 2 {
		t.Errorf("%d entries", n)
	}
	if n := p.number(t, "select sum(amount)::bigint from entries where transfer_id = $1", id); n != 0 {
		t.Errorf("entries add up to %d", n)
	}
	if n := p.number(t, `select count(*) from entries e join accounts a on a.id = e.account_id
		where e.transfer_id = $1 and e.balance_after = a.balance`, id); n != 2 {
		t.Error("balance_after is wrong")
	}
}

func TestTransferRejected(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	usd := p.account(t, p.bob, "USD")
	var system string
	if err := p.pool.QueryRow(context.Background(), "select id from accounts where user_id is null").Scan(&system); err != nil {
		t.Fatal(err)
	}
	const missing = "00000000-0000-7000-8000-000000000000"
	body := func(from, to string, amount any, currency string) obj {
		return obj{"from_account": from, "to_account": to, "amount": amount, "currency": currency}
	}
	before := p.number(t, "select count(*) from entries")
	for _, c := range []struct {
		name, key string
		body      obj
		status    int
		code      string
	}{
		{"not enough money", "k", body(p.from, p.to, 101, "INR"), 422, "insufficient_funds"},
		{"zero", "k", body(p.from, p.to, 0, "INR"), 422, "invalid_amount"},
		{"negative", "k", body(p.from, p.to, -5, "INR"), 422, "invalid_amount"},
		{"over the limit", "k", body(p.from, p.to, 1_000_000_000_001, "INR"), 422, "invalid_amount"},
		{"same account", "k", body(p.from, p.from, 5, "INR"), 422, "same_account"},
		{"same account, other case", "k", body(p.from, strings.ToUpper(p.from), 5, "INR"), 422, "same_account"},
		{"target currency", "k", body(p.from, usd, 5, "INR"), 422, "currency_mismatch"},
		{"request currency", "k", body(p.from, p.to, 5, "USD"), 422, "currency_mismatch"},
		{"not your account", "k", body(p.to, p.from, 5, "INR"), 404, "account_not_found"},
		{"no such target", "k", body(p.from, missing, 5, "INR"), 404, "account_not_found"},
		{"malformed target", "k", body(p.from, "abc", 5, "INR"), 404, "account_not_found"},
		{"system target", "k", body(p.from, system, 5, "INR"), 404, "account_not_found"},
		{"system source", "k", body(system, p.from, 5, "INR"), 404, "account_not_found"},
		{"no key", "", body(p.from, p.to, 5, "INR"), 400, "idempotency_key_required"},
		{"long key", strings.Repeat("k", 256), body(p.from, p.to, 5, "INR"), 400, "invalid_idempotency_key"},
		{"key that isn't plain text", "k\xff", body(p.from, p.to, 5, "INR"), 400, "invalid_idempotency_key"},
		{"long memo", "k", obj{"from_account": p.from, "to_account": p.to, "amount": 5, "currency": "INR",
			"memo": strings.Repeat("m", 201)}, 422, "invalid_memo"},
	} {
		status, raw := p.send(context.Background(), "POST", "/v1/transfers", p.alice, c.key, c.body)
		if status != c.status || code(raw) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, status, raw, c.status, c.code)
		}
	}
	if p.balance(t, p.from) != 100 || p.balance(t, p.to) != 0 || p.number(t, "select count(*) from entries") != before {
		t.Error("a rejected transfer changed something")
	}
}

// ANCHOR: concurrent
func TestConcurrentTransfers(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	admin := a.admin(t)
	_, token := a.user(t)
	accounts := make([]string, 4)
	for i := range accounts {
		accounts[i] = a.account(t, token, "INR")
		a.deposit(t, admin, accounts[i], 100)
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 25 {
				i := randv2.IntN(4)
				j := (i + 1 + randv2.IntN(3)) % 4
				status, raw := a.transfer(token, rand.Text(), accounts[i], accounts[j], 1+randv2.Int64N(60))
				if status != 201 && code(raw) != "insufficient_funds" {
					t.Errorf("%d %s", status, raw)
				}
			}
		})
	}
	wg.Wait()

	var total int64
	for _, id := range accounts {
		b := a.balance(t, id)
		total += b
		if b < 0 {
			t.Errorf("balance %d", b)
		}
		if sum := a.number(t, "select sum(amount)::bigint from entries where account_id = $1", id); sum != b {
			t.Errorf("balance is %d but the entries add up to %d", b, sum)
		}
	}
	if total != 400 {
		t.Errorf("total is %d, want 400", total)
	}
}

// ANCHOR_END: concurrent

// ANCHOR: same_key
func TestSameKeyAtOnce(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	var mu sync.Mutex
	answers := map[string]int{}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			status, raw := p.transfer(p.alice, "same", p.from, p.to, 30)
			mu.Lock()
			answers[fmt.Sprint(status, " ", string(raw))]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(answers) != 1 {
		t.Errorf("%d different answers: %v", len(answers), answers)
	}
	if p.balance(t, p.from) != 70 || p.number(t, "select count(*) from transfers where kind = 'transfer'") != 1 {
		t.Errorf("balance %d", p.balance(t, p.from))
	}
}

// ANCHOR_END: same_key

func TestKeyReusedWithDifferentBody(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.transfer(p.alice, "k", p.from, p.to, 30)
	if status, raw := p.transfer(p.alice, "k", p.from, p.to, 31); status != 422 || code(raw) != "idempotency_key_reused" {
		t.Errorf("%d %s", status, raw)
	}
	if status, raw := p.transfer(p.bob, "k", p.to, p.from, 5); status != 201 {
		t.Errorf("another user's key: %d %s", status, raw)
	}
}

func TestFailedTransferCanRetry(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	if status, raw := p.transfer(p.alice, "k", p.from, p.to, 150); code(raw) != "insufficient_funds" {
		t.Fatalf("%d %s", status, raw)
	}
	p.deposit(t, p.admin, p.from, 100)
	if status, raw := p.transfer(p.alice, "k", p.from, p.to, 150); status != 201 {
		t.Errorf("%d %s", status, raw)
	}
}

func TestDisconnectWhileWaiting(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	ctx := context.Background()
	holder, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, "select 1 from accounts where id = $1 for update", p.from); err != nil {
		t.Fatal(err)
	}

	client, hangUp := context.WithCancel(ctx)
	body := obj{"from_account": p.from, "to_account": p.to, "amount": 30, "currency": "INR"}
	done := make(chan struct{})
	go func() {
		p.send(client, "POST", "/v1/transfers", p.alice, "k", body)
		close(done)
	}()
	for start := time.Now(); p.number(t, "select count(*) from pg_stat_activity where $1::int = any(pg_blocking_pids(pid))",
		int32(holder.Conn().PgConn().PID())) == 0; {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the transfer never waited for the lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	hangUp()
	<-done
	holder.Rollback(ctx)

	if p.balance(t, p.from) != 100 || p.number(t, "select count(*) from idempotency_keys where key = 'k'") != 0 {
		t.Error("the abandoned transfer left something behind")
	}
	if status, raw := p.send(ctx, "POST", "/v1/transfers", p.alice, "k", body); status != 201 {
		t.Errorf("retry: %d %s", status, raw)
	}
}

func TestBalanceLimit(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	if _, err := p.pool.Exec(context.Background(), "update accounts set balance = $1 where id = $2", int64(math.MaxInt64), p.to); err != nil {
		t.Fatal(err)
	}
	if status, raw := p.transfer(p.alice, "k", p.from, p.to, 1); status != 422 || code(raw) != "balance_limit" {
		t.Errorf("%d %s", status, raw)
	}
	status, raw := p.send(context.Background(), "POST", "/v1/deposits", p.admin, "k", obj{"to_account": p.to, "amount": 1, "currency": "INR"})
	if status != 422 || code(raw) != "balance_limit" {
		t.Errorf("%d %s", status, raw)
	}
}

func TestDeposit(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	if n := p.number(t, "select balance from accounts where user_id is null and currency = 'INR'"); n != -100 {
		t.Errorf("system account holds %d, want -100", n)
	}
	body := obj{"to_account": p.from, "amount": 5, "currency": "INR"}
	if status, raw := p.send(context.Background(), "POST", "/v1/deposits", p.alice, "k", body); status != 403 || code(raw) != "admin_required" {
		t.Errorf("%d %s", status, raw)
	}
	body["from_account"] = p.to
	if status, _ := p.send(context.Background(), "POST", "/v1/deposits", p.admin, "k", body); status != 400 {
		t.Errorf("a deposit with from_account: %d", status)
	}
}

func TestViewTransfer(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	_, stranger := p.user(t)
	_, raw := p.transfer(p.alice, "k", p.from, p.to, 30)
	made := decodeObj(t, raw)
	path := "/v1/transfers/" + made["id"].(string)
	for _, token := range []string{p.alice, p.bob} {
		if got := p.want(t, 200, "GET", path, token, nil); fmt.Sprint(got) != fmt.Sprint(made) {
			t.Errorf("got %v, want %v", got, made)
		}
	}
	p.want(t, 404, "GET", path, stranger, nil)
	p.want(t, 404, "GET", "/v1/transfers/abc", p.alice, nil)
}
