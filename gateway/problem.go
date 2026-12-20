package main

import (
	"encoding/json"
	"net/http"
)

// problem is an error that the gateway itself reports, in the RFC 9457 format that the ledger uses too.
type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Detail    string `json:"detail,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

func fail(status int, code, detail string) *problem {
	return &problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Code: code, Detail: detail}
}

func (p *problem) send(w http.ResponseWriter, requestID string) {
	p.RequestID = requestID
	body, _ := json.Marshal(p) // strings and an int: can't fail
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	w.Write(append(body, '\n'))
}
