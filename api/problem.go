package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ANCHOR: problem
// problem is an error the client is meant to see, in the RFC 9457 format.
// Any other error becomes a 500 whose details go to the log only.
type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"` // stable, for programs; Detail is for people and may change
	Detail    string `json:"detail,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

func (p *problem) Error() string { return p.Code + ": " + p.Detail }

func fail(status int, code, detail string) error {
	return &problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Code: code, Detail: detail}
}

// ANCHOR_END: problem

// ANCHOR: to_problem
// toProblem decides what the client learns about err.
func toProblem(err error) *problem {
	var p *problem
	switch {
	case errors.As(err, &p):
		copied := *p
		return &copied
	case errors.Is(err, context.Canceled):
		err = fail(499, "client_closed_request", "") // nobody is listening; the number is nginx's, for the log
	case errors.Is(err, context.DeadlineExceeded):
		err = fail(http.StatusServiceUnavailable, "timeout", "the request took too long")
	case databaseDown(err):
		err = fail(http.StatusServiceUnavailable, "unavailable", "try again shortly")
	default:
		err = fail(http.StatusInternalServerError, "internal", "something went wrong on our side")
	}
	return err.(*problem)
}

// databaseDown reports whether err means "no working connection", as opposed to
// "Postgres answered, and the answer was an error".
func databaseDown(err error) bool {
	var connect *pgconn.ConnectError
	var network net.Error
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		// 08: connection trouble. 57P: the server is stopping or starting. 53300: too many connections.
		return strings.HasPrefix(pg.Code, "08") || strings.HasPrefix(pg.Code, "57P") || pg.Code == "53300"
	}
	return errors.As(err, &connect) || errors.As(err, &network) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || pgconn.SafeToRetry(err)
}

// ANCHOR_END: to_problem

// ANCHOR: decode
const maxBody = 64 << 10

// decode reads the request body into dst, which must point to a struct.
func decode(w http.ResponseWriter, r *http.Request, dst any) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	return decodeBytes(body, dst)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, fail(http.StatusRequestEntityTooLarge, "body_too_large", "the limit is 64 KiB")
	} else if err != nil {
		return nil, fail(http.StatusBadRequest, "unreadable_body", "the request body could not be read")
	}
	return body, nil
}

func decodeBytes(body []byte, dst any) error {
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return fail(http.StatusBadRequest, "bad_json", "the body must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields() // a misspelled field is an error, not silence
	if err := dec.Decode(dst); err != nil {
		return fail(http.StatusBadRequest, "bad_json", err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return fail(http.StatusBadRequest, "bad_json", "unexpected data after the JSON object")
	}
	// Postgres can't store the character U+0000. And where text isn't valid Unicode, the decoder has silently put
	// U+FFFD: two different broken passwords would become the same one, so refuse it instead.
	for dec = json.NewDecoder(bytes.NewReader(body)); ; {
		tok, err := dec.Token()
		if err != nil {
			return nil // io.EOF: the syntax was already checked above
		}
		if s, ok := tok.(string); ok && strings.ContainsAny(s, "\x00\uFFFD") {
			return fail(http.StatusBadRequest, "bad_json", "text must be valid UTF-8, without the NUL character")
		}
	}
}

// ANCHOR_END: decode

func writeJSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v) // before the header, so a failure can still become a 500
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err = w.Write(append(body, '\n'))
	return err
}
