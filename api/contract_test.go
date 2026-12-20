package main

import (
	"context"
	"crypto/rand"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The description and the server must list the same operations. Indentation is enough to find them:
// two spaces before a path, four before a method.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	raw, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var described, served []string
	path := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if m := regexp.MustCompile(`^  (/\S*):\s*$`).FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if m := regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`).FindStringSubmatch(line); m != nil && path != "" {
			described = append(described, strings.ToUpper(m[1])+" "+path)
		} else if regexp.MustCompile(`^\S`).MatchString(line) {
			path = ""
		}
	}
	a, _ := logged()
	for _, rt := range a.routeTable() {
		served = append(served, rt.method+" "+rt.path)
	}
	slices.Sort(described)
	slices.Sort(served)
	if !slices.Equal(described, served) {
		t.Errorf("openapi.yaml: %q\nserver:       %q", described, served)
	}
}

// ANCHOR: matrix
// TestAccessMatrix asks every route as five different callers. A new route fails the test until it has a row.
func TestAccessMatrix(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	_, raw := p.transfer(p.alice, "first", p.from, p.to, 10)
	transferID := decodeObj(t, raw)["id"].(string)
	made := p.want(t, 201, "POST", "/v1/api-keys", p.alice, obj{"name": "r", "scope": "read"})
	readKey, keyID := made["key"].(string), made["id"].(string)
	_, stranger := p.user(t)

	creds := obj{"email": "new@example.com", "password": "short"} // 422: let in, then refused for its content
	move := obj{"from_account": p.from, "to_account": p.to, "amount": 1, "currency": "INR"}
	deposit := obj{"to_account": p.from, "amount": 1, "currency": "INR"}
	newKey, newAccount := obj{"name": "k", "scope": "read"}, obj{"name": "a", "currency": "INR"}

	type row struct {
		body any
		// no token, a made-up token, Alice's read key, a stranger, Alice
		want [5]int
	}
	table := map[string]row{
		"POST /v1/users":                {creds, [5]int{422, 422, 422, 422, 422}},
		"POST /v1/sessions":             {creds, [5]int{401, 401, 401, 401, 401}},
		"GET /v1/api-keys":              {nil, [5]int{401, 401, 403, 200, 200}},
		"POST /v1/api-keys":             {newKey, [5]int{401, 401, 403, 201, 201}},
		"GET /v1/accounts":              {nil, [5]int{401, 401, 200, 200, 200}},
		"POST /v1/accounts":             {newAccount, [5]int{401, 401, 403, 201, 201}},
		"GET /v1/accounts/{id}":         {nil, [5]int{401, 401, 200, 404, 200}},
		"GET /v1/accounts/{id}/entries": {nil, [5]int{401, 401, 200, 404, 200}},
		"POST /v1/transfers":            {move, [5]int{401, 401, 403, 404, 201}},
		"GET /v1/transfers/{id}":        {nil, [5]int{401, 401, 200, 404, 200}},
		"POST /v1/deposits":             {deposit, [5]int{401, 401, 403, 403, 403}},
		"GET /healthz":                  {nil, [5]int{200, 200, 200, 200, 200}},
		"GET /readyz":                   {nil, [5]int{200, 200, 200, 200, 200}},
		"GET /metrics":                  {nil, [5]int{200, 200, 200, 200, 200}},
		"DELETE /v1/api-keys/{id}":      {nil, [5]int{401, 401, 403, 404, 204}},
		"DELETE /v1/idempotency-keys":   {nil, [5]int{401, 401, 403, 403, 403}},
		"DELETE /v1/sessions/current":   {nil, [5]int{401, 401, 403, 204, 204}},
	}
	routes := p.routeTable()
	order := func(rt route) string { // deletes last, and logging out last of all: they take away what the others use
		return strings.Replace(rt.method, "DELETE", "Z", 1) + rt.path
	}
	slices.SortFunc(routes, func(x, y route) int { return strings.Compare(order(x), order(y)) })
	for _, rt := range routes {
		name := rt.method + " " + rt.path
		r, ok := table[name]
		if !ok {
			t.Errorf("%s has no row in this table", name)
			continue
		}
		id := p.from
		if strings.Contains(rt.path, "transfers") {
			id = transferID
		} else if strings.Contains(rt.path, "api-keys") {
			id = keyID
		}
		for i, token := range []string{"", "ses_madeup", readKey, stranger, p.alice} {
			if i == 2 && (name == "DELETE /v1/idempotency-keys" || name == "DELETE /v1/sessions/current") {
				// "DELETE /v1/api-keys/{id}" has revoked the read key by now, so these need a fresh one.
				token = p.want(t, 201, "POST", "/v1/api-keys", p.alice, newKey)["key"].(string)
			}
			got, raw := p.send(context.Background(), rt.method, strings.Replace(rt.path, "{id}", id, 1), token, rand.Text(), r.body)
			if got != r.want[i] {
				t.Errorf("%s as caller %d: got %d, want %d: %s", name, i, got, r.want[i], raw)
			}
		}
	}
}

// ANCHOR_END: matrix
