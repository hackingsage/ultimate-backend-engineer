package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const longestWait = 60 * time.Second

// badRequest is an error that the client caused.
type badRequest struct{ text string }

func (b badRequest) Error() string { return b.text }

// problem is an error in the RFC 9457 format that the other systems use too.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

func fail(w http.ResponseWriter, status int, code, detail string) {
	body, _ := json.Marshal(problem{"about:blank", http.StatusText(status), status, code, detail})
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

func failWith(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNoLeader):
		fail(w, http.StatusServiceUnavailable, "no_leader", err.Error())
	case errors.Is(err, errMaybe):
		fail(w, http.StatusServiceUnavailable, "maybe", err.Error())
	case errors.Is(err, errNotListed):
		fail(w, http.StatusNotFound, "not_listed", err.Error())
	case errors.Is(err, errFull):
		fail(w, http.StatusConflict, "full", err.Error())
	default:
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v) // our own types: can't fail
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

func readJSON(w http.ResponseWriter, r *http.Request, most int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, most))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "the body isn't the JSON that's expected: "+err.Error())
		return false
	}
	return true
}

// ANCHOR: password

// needPassword lets a request through if it has one of the passwords. An empty one lets everybody in: the settings allow that only
// on this machine.
func needPassword(next http.Handler, passwords ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		a, right := sha256.Sum256([]byte(given)), 0
		for _, password := range passwords {
			b := sha256.Sum256([]byte(password))
			right |= subtle.ConstantTimeCompare(a[:], b[:]) // takes the same time for every wrong password
			if password == "" {
				right = 1
			}
		}
		if right == 0 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "unauthorized", "the password is missing or wrong")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ANCHOR_END: password

type route struct {
	method, path string
	access       string // write, read, or open for everybody
	handler      http.HandlerFunc
}

func (n *node) routes() []route {
	return []route{
		{"PUT", "/v1/services/{name}/copies/{id}", "write", n.register},
		{"POST", "/v1/services/{name}/copies/{id}/alive", "write", n.reportAlive},
		{"DELETE", "/v1/services/{name}/copies/{id}", "write", n.signOff},
		{"GET", "/v1/services/{name}", "read", n.getService},
		{"GET", "/v1/services", "read", n.getServices},
		{"GET", "/v1/status", "read", n.getStatus},
		{"GET", "/healthz", "open", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") }},
		{"GET", "/metrics", "read", n.metrics},
	}
}

func (n *node) clientRoutes(c config) http.Handler {
	mux := http.NewServeMux()
	for _, r := range n.routes() {
		var h http.Handler = r.handler
		switch r.access {
		case "write":
			h = needPassword(h, c.writePassword)
		case "read":
			h = needPassword(h, c.readPassword, c.writePassword)
		}
		mux.Handle(r.method+" "+r.path, h)
	}
	return mux
}

func (n *node) register(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if !readJSON(w, r, 1<<16, &body) {
		return
	}
	name, id := r.PathValue("name"), r.PathValue("id")
	if err := errors.Join(checkName(name), checkID(id), checkURL(body.URL)); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	n.answerChange(w, r, change{Kind: "register", Service: name, ID: id, URL: body.URL})
}

func (n *node) signOff(w http.ResponseWriter, r *http.Request) {
	name, id := r.PathValue("name"), r.PathValue("id")
	if err := errors.Join(checkName(name), checkID(id)); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	n.answerChange(w, r, change{Kind: "off", Service: name, ID: id})
}

func (n *node) answerChange(w http.ResponseWriter, r *http.Request, c change) {
	_, err := n.change(r.Context(), c)
	if err != nil && !(c.Kind == "off" && errors.Is(err, errNotListed)) { // it's gone, which is what they wanted
		failWith(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (n *node) reportAlive(w http.ResponseWriter, r *http.Request) {
	if err := n.alive(r.Context(), r.PathValue("name"), r.PathValue("id")); err != nil {
		failWith(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ANCHOR: get_service

func (n *node) getService(w http.ResponseWriter, r *http.Request) {
	name, q := r.PathValue("name"), r.URL.Query()
	if err := checkName(name); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var after uint64
	var wait time.Duration
	var err error
	if q.Has("after") {
		if after, err = strconv.ParseUint(q.Get("after"), 10, 64); err != nil {
			fail(w, http.StatusBadRequest, "bad_request", "after must be a version, like 17")
			return
		}
	}
	if q.Has("wait") {
		if wait, err = time.ParseDuration(q.Get("wait")); err != nil || wait < 0 || wait > longestWait {
			fail(w, http.StatusBadRequest, "bad_request", "wait must be a time of at most 60s, like 30s")
			return
		}
	}
	if q.Get("confirmed") == "true" {
		if err := n.confirmedRead(r.Context()); err != nil {
			failWith(w, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	writeJSON(w, http.StatusOK, n.wait(ctx, name, after))
}

// ANCHOR_END: get_service

func (n *node) getServices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"services": n.counts()})
}

// status is what one node knows about itself and the cluster.
type status struct {
	Node    int    `json:"node"`
	Leader  *int   `json:"leader"` // null: it knows none
	Term    uint64 `json:"term"`
	InTouch bool   `json:"in_touch"`
	Applied uint64 `json:"applied"` // the last entry in its list
	Cluster string `json:"cluster"`
	Waiting string `json:"waiting,omitempty"`
}

func (n *node) status() status {
	n.mu.RLock()
	defer n.mu.RUnlock()
	s := status{Node: n.self, Term: n.touch.Term, InTouch: n.inTouch(), Applied: n.applied, Cluster: n.list.Cluster, Waiting: n.touch.Waiting}
	if leader := n.touch.Leader; leader != nobody { // a copy, because the answer is written after the lock is gone
		s.Leader = &leader
	}
	return s
}

func (n *node) getStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, n.status())
}

func (n *node) metrics(w http.ResponseWriter, r *http.Request) {
	s := n.status()
	yes := map[bool]int{true: 1}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "registry_leads %d\nregistry_in_touch %d\nregistry_term %d\nregistry_applied %d\n",
		yes[s.Leader != nil && *s.Leader == s.Node], yes[s.InTouch], s.Term, s.Applied)
	for _, c := range n.counts() {
		fmt.Fprintf(w, "registry_copies{service=%q,state=\"ok\"} %d\nregistry_copies{service=%q,state=\"unsure\"} %d\n", c.Service, c.OK, c.Service, c.Unsure)
	}
}
