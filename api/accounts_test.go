package main

import "testing"

func TestOpenAndListAccounts(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, mine := a.user(t)
	_, theirs := a.user(t)
	id := a.account(t, mine, "INR")
	a.account(t, theirs, "INR")

	got := a.want(t, 200, "GET", "/v1/accounts/"+id, mine, nil)
	if got["balance"] != 0.0 || got["currency"] != "INR" || got["name"] != "main" {
		t.Errorf("%v", got)
	}
	list := a.want(t, 200, "GET", "/v1/accounts", mine, nil)["accounts"].([]any)
	if len(list) != 1 || list[0].(obj)["id"] != id {
		t.Errorf("%v", list)
	}
}

func TestEmptyListIsNotNull(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	if list, ok := a.want(t, 200, "GET", "/v1/accounts", token, nil)["accounts"].([]any); !ok || len(list) != 0 {
		t.Error("want an empty list, not null")
	}
}

func TestAccountValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	a.want(t, 422, "POST", "/v1/accounts", token, obj{"name": "x", "currency": "XYZ"})
	a.want(t, 422, "POST", "/v1/accounts", token, obj{"name": " ", "currency": "INR"})
}

func TestOthersAccountIs404(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, mine := a.user(t)
	_, theirs := a.user(t)
	id := a.account(t, mine, "INR")
	s1, exists := a.do("GET", "/v1/accounts/"+id, theirs, nil)
	s2, missing := a.do("GET", "/v1/accounts/00000000-0000-7000-8000-000000000000", theirs, nil)
	if s1 != 404 || s2 != 404 || !sameProblem(t, exists, missing) {
		t.Errorf("%d %s\n%d %s", s1, exists, s2, missing)
	}
}

func TestMalformedAccountID(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	a.want(t, 404, "GET", "/v1/accounts/abc", token, nil)
}
