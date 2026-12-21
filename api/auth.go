package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"
)

// ANCHOR: passwords
// Argon2id settings from OWASP's password storage advice: 19 MiB of memory, 2 passes, 1 lane.
const (
	argonMemory = 19 * 1024 // KiB
	argonPasses = 2
	argonLanes  = 1
)

// passwords hashes and checks passwords, a few at a time: each one takes 19 MiB and a core.
type passwords struct {
	slots chan struct{}
	runs  atomic.Int64
	dummy string // a real hash of nothing in particular, for logins with an unknown email
}

func newPasswords() *passwords {
	p := &passwords{slots: make(chan struct{}, runtime.NumCPU())}
	salt := make([]byte, 16)
	rand.Read(salt)
	p.dummy = encodeHash(salt, make([]byte, 32)) // no password hashes to all zeros
	return p
}

func (p *passwords) key(ctx context.Context, pw string, salt []byte, memory, passes uint32, lanes uint8) ([]byte, error) {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.runs.Add(1)
	return argon2.IDKey([]byte(pw), salt, passes, memory, lanes, 32), nil
}

func (p *passwords) hash(ctx context.Context, pw string) (string, error) {
	salt := make([]byte, 16)
	rand.Read(salt) // never fails
	key, err := p.key(ctx, pw, salt, argonMemory, argonPasses, argonLanes)
	if err != nil {
		return "", err
	}
	return encodeHash(salt, key), nil
}

// The text form carries its own settings, so they can be raised later without breaking old passwords.
func encodeHash(salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonPasses, argonLanes,
		b64.EncodeToString(salt), b64.EncodeToString(key))
}

func (p *passwords) check(ctx context.Context, pw, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$") // "", argon2id, v=19, m=..,t=..,p=.., salt, key
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("unknown password hash format")
	}
	var memory, passes uint32
	var lanes uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &passes, &lanes); err != nil {
		return false, fmt.Errorf("password hash settings: %w", err)
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err := errors.Join(err1, err2); err != nil {
		return false, fmt.Errorf("password hash: %w", err)
	}
	got, err := p.key(ctx, pw, salt, memory, passes, lanes)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// ANCHOR_END: passwords

// ANCHOR: tokens
// newToken returns a secret for the client, and the hash we store. Unlike a password, a token is 32 random
// bytes, so nobody can guess it and a fast hash is enough.
func newToken(prefix string) (token string, hash []byte) {
	b := make([]byte, 32)
	rand.Read(b)
	token = prefix + base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// ANCHOR_END: tokens

// ANCHOR: auth
// principal is who is asking.
type principal struct {
	UserID  string
	Admin   bool
	Scope   string // read or write
	Session bool   // logged in with a password, rather than using an API key
}

// What a route asks for.
const (
	needRead    = "read"
	needWrite   = "write"
	needSession = "session"
	needAdmin   = "admin"
)

type authedHandler func(w http.ResponseWriter, r *http.Request, p principal) error

// auth runs h only for someone who is allowed to call it.
func (a *App) auth(need string, h authedHandler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		p, err := a.identify(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			return err
		}
		switch {
		case need == needSession && !p.Session:
			return fail(http.StatusForbidden, "session_required", "an API key can't do this; log in")
		case need != needRead && p.Scope != "write":
			return fail(http.StatusForbidden, "insufficient_scope", "this key can only read")
		case need == needAdmin && !p.Admin:
			return fail(http.StatusForbidden, "admin_required", "")
		}
		return h(w, r, p)
	}
}

func (a *App) identify(r *http.Request) (principal, error) {
	denied := fail(http.StatusUnauthorized, "unauthorized", "missing, wrong or expired token")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return principal{}, denied
	}
	var p principal
	var err error
	if a.tokens != nil {
		p, err = a.tokens.flights.who(r.Context(), token) // remembers the answer for a few seconds
	} else {
		p, _, err = a.lookUp(r.Context(), token)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return principal{}, denied
	}
	return p, err
}

// lookUp asks Postgres whose token this is, and for how long it will be valid.
func (a *App) lookUp(ctx context.Context, token string) (p principal, left time.Duration, err error) {
	if strings.HasPrefix(token, "ses_") {
		p.Session, p.Scope = true, "write"
		var seconds float64
		err = a.pool.QueryRow(ctx, `select u.id, u.is_admin, extract(epoch from s.expires_at - now()) from sessions s join users u on u.id = s.user_id
			where s.token_hash = $1 and s.expires_at > now()`, hashToken(token)).Scan(&p.UserID, &p.Admin, &seconds)
		return p, time.Duration(seconds * float64(time.Second)), err
	}
	err = a.pool.QueryRow(ctx, `select u.id, u.is_admin, k.scope from api_keys k join users u on u.id = k.user_id
		where k.token_hash = $1 and k.revoked_at is null`, hashToken(token)).Scan(&p.UserID, &p.Admin, &p.Scope)
	return p, math.MaxInt64, err // until somebody revokes it
}

// ANCHOR_END: auth
