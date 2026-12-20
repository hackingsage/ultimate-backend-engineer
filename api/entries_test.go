package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestPagesCoverEverythingOnce(t *testing.T) {
	t.Parallel()
	p := newPair(t) // the deposit is entry 1
	for i := range 124 {
		if status, raw := p.transfer(p.alice, fmt.Sprint("k", i), p.from, p.to, 1); i < 100 && status != 201 {
			t.Fatalf("%d %s", status, raw)
		} else if i == 99 {
			p.deposit(t, p.admin, p.from, 100)
		}
	}
	want := p.number(t, "select count(*) from entries where account_id = $1", p.from)
	newest := p.number(t, "select max(id) from entries where account_id = $1", p.from)

	seen := map[float64]bool{}
	last := float64(1 << 60)
	path := "/v1/accounts/" + p.from + "/entries?limit=50"
	pages := 0
	for cursor := ""; ; {
		page := p.want(t, 200, "GET", path+cursor, p.alice, nil)
		pages++
		for _, e := range page["entries"].([]any) {
			id := e.(obj)["id"].(float64)
			if id >= last || seen[id] || id > float64(newest) {
				t.Errorf("entry %v out of order, repeated, or too new", id)
			}
			last, seen[id] = id, true
		}
		next, more := page["next_cursor"].(string)
		if !more {
			break
		}
		cursor = "&cursor=" + next
		p.deposit(t, p.admin, p.from, 1) // something new arrives between two pages
	}
	if int64(len(seen)) != want || pages != 3 {
		t.Errorf("saw %d of %d entries on %d pages", len(seen), want, pages)
	}
}

func TestLastFullPageHasNoCursor(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	page := p.want(t, 200, "GET", "/v1/accounts/"+p.from+"/entries?limit=1", p.alice, nil)
	if page["next_cursor"] != nil || len(page["entries"].([]any)) != 1 {
		t.Errorf("%v", page)
	}
}

func TestBadCursorAndLimit(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	for _, q := range []string{"cursor=abc", "cursor=%21", "cursor=LTE", "limit=0", "limit=101", "limit=x", "limit=-1"} {
		p.want(t, 400, "GET", "/v1/accounts/"+p.from+"/entries?"+q, p.alice, nil)
	}
}

func TestOthersEntries(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.want(t, 404, "GET", "/v1/accounts/"+p.from+"/entries", p.bob, nil)
}

func TestEntriesUseIndex(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	ctx := context.Background()
	// 500 accounts with 100 entries each. With one account owning every row, reading them all
	// backwards by id would be just as fast, and Postgres would rightly skip this index.
	if _, err := p.pool.Exec(ctx, `with many as (
			insert into accounts (user_id, name, currency)
			select user_id, 'many', 'INR' from accounts, generate_series(1, 500) where id = $1 returning id)
		insert into entries (transfer_id, account_id, amount, balance_after)
		select (select id from transfers limit 1), many.id, 1, 1 from generate_series(1, 100), many`, p.from); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, "analyze entries"); err != nil {
		t.Fatal(err)
	}
	rows, err := p.pool.Query(ctx, "explain "+entriesSQL, p.from, int64(1<<60), 51)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		rows.Scan(&line)
		plan.WriteString(line + "\n")
	}
	if rows.Err() != nil || !strings.Contains(plan.String(), "entries_account_id_id_idx") || strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("%v\n%s", rows.Err(), &plan)
	}
}
