package main

import (
	"strings"
	"testing"
)

func TestAPIKeyLifecycle(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	made := a.want(t, 201, "POST", "/v1/api-keys", token, obj{"name": "ci", "scope": "write"})
	key, id := made["key"].(string), made["id"].(string)
	a.account(t, key, "INR") // a write key can write

	_, list := a.do("GET", "/v1/api-keys", token, nil)
	if !strings.Contains(string(list), id) || strings.Contains(string(list), key) {
		t.Errorf("list: %s", list)
	}
	a.want(t, 204, "DELETE", "/v1/api-keys/"+id, token, nil)
	a.want(t, 401, "GET", "/v1/accounts", key, nil)
	a.want(t, 404, "DELETE", "/v1/api-keys/"+id, token, nil)
}

func TestAPIKeyValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	for _, body := range []obj{{"name": "x", "scope": "admin"}, {"name": "", "scope": "read"}, {"name": strings.Repeat("x", 101), "scope": "read"}} {
		a.want(t, 422, "POST", "/v1/api-keys", token, body)
	}
}

func TestReadKeyCannotWrite(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	key := a.want(t, 201, "POST", "/v1/api-keys", token, obj{"name": "ci", "scope": "read"})["key"].(string)
	a.want(t, 200, "GET", "/v1/accounts", key, nil)
	if got := a.want(t, 403, "POST", "/v1/accounts", key, obj{"name": "x", "currency": "INR"}); got["code"] != "insufficient_scope" {
		t.Errorf("%v", got)
	}
}

func TestKeyCannotMakeKeys(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, token := a.user(t)
	key := a.want(t, 201, "POST", "/v1/api-keys", token, obj{"name": "ci", "scope": "write"})["key"].(string)
	if got := a.want(t, 403, "POST", "/v1/api-keys", key, obj{"name": "x", "scope": "write"}); got["code"] != "session_required" {
		t.Errorf("%v", got)
	}
}

func TestCannotDeleteOthersKey(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	_, mine := a.user(t)
	_, theirs := a.user(t)
	made := a.want(t, 201, "POST", "/v1/api-keys", mine, obj{"name": "ci", "scope": "read"})
	a.want(t, 404, "DELETE", "/v1/api-keys/"+made["id"].(string), theirs, nil)
	a.want(t, 404, "DELETE", "/v1/api-keys/abc", mine, nil)
	a.want(t, 200, "GET", "/v1/accounts", made["key"].(string), nil)
}
