package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type user struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
}

func (c credentials) validate() error {
	addr, err := mail.ParseAddress(c.Email)
	if err != nil || addr.Address != c.Email || len(c.Email) > 254 {
		return fail(http.StatusUnprocessableEntity, "invalid_email", "email must be an address like ada@example.com")
	}
	if n := utf8.RuneCountInString(c.Password); n < 8 || n > 128 {
		return fail(http.StatusUnprocessableEntity, "invalid_password", "password must be 8 to 128 characters")
	}
	return nil
}

// ANCHOR: register
func (a *App) register(w http.ResponseWriter, r *http.Request) error {
	var c credentials
	if err := decode(w, r, &c); err != nil {
		return err
	}
	u, err := a.addUser(r.Context(), c, false)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, u)
}

func (a *App) addUser(ctx context.Context, c credentials, admin bool) (user, error) {
	if err := c.validate(); err != nil {
		return user{}, err
	}
	hash, err := a.passwords.hash(ctx, c.Password)
	if err != nil {
		return user{}, err
	}
	u := user{Email: c.Email}
	err = a.pool.QueryRow(ctx, "insert into users (email, password_hash, is_admin) values ($1, $2, $3) returning id, created_at",
		c.Email, hash, admin).Scan(&u.ID, &u.CreatedAt)
	if sqlState(err) == "23505" { // unique violation: let the index decide, rather than looking first
		err = fail(http.StatusConflict, "email_taken", "there is already a user with this email")
	}
	return u, err
}

// ANCHOR_END: register

// createAdmin is for the command line only: no request can make an admin.
func createAdmin(ctx context.Context, a *App, email string, stdin io.Reader) error {
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	_, err = a.addUser(ctx, credentials{Email: email, Password: strings.TrimRight(line, "\r\n")}, true)
	return err
}

// ANCHOR: login
const sessionLife = 24 * time.Hour

func (a *App) login(w http.ResponseWriter, r *http.Request) error {
	var c credentials
	if err := decode(w, r, &c); err != nil {
		return err
	}
	if err := a.countLogin(w, r, c.Email); err != nil {
		return err
	}
	var id string
	hash := a.passwords.dummy // an unknown email costs one hash too, so timing gives nothing away
	err := a.pool.QueryRow(r.Context(), "select id, password_hash from users where lower(email) = lower($1)",
		c.Email).Scan(&id, &hash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	ok, err := a.passwords.check(r.Context(), c.Password, hash)
	if err != nil {
		return err
	}
	if !ok || id == "" {
		return fail(http.StatusUnauthorized, "bad_login", "wrong email or password")
	}

	if _, err := a.pool.Exec(r.Context(), "delete from login_attempts where email_hash = "+emailHash, c.Email); err != nil {
		return err
	}
	token, tokenHash := newToken("ses_")
	expires := time.Now().UTC().Add(sessionLife).Truncate(time.Second)
	if _, err := a.pool.Exec(r.Context(), "delete from sessions where user_id = $1 and expires_at <= now()", id); err != nil {
		return err
	}
	if _, err := a.pool.Exec(r.Context(), "insert into sessions (token_hash, user_id, expires_at) values ($1, $2, $3)",
		tokenHash, id, expires); err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, map[string]any{"token": token, "expires_at": expires})
}

// ANCHOR_END: login

// ANCHOR: count_login
const (
	maxLogins   = 10
	loginWindow = 15 * time.Minute
	emailHash   = "sha256(convert_to(lower($1), 'UTF8'))"
)

// countLogin counts this attempt, and refuses it if there have been too many. It counts before the password is
// checked: if we counted failures afterwards, a hundred guesses at the same moment would all be let in.
func (a *App) countLogin(w http.ResponseWriter, r *http.Request, email string) error {
	var attempts int
	var wait float64 // seconds until the window ends
	err := a.pool.QueryRow(r.Context(), `insert into login_attempts as l (email_hash, attempts, since) values (`+emailHash+`, 1, now())
		on conflict (email_hash) do update set
			attempts = case when l.since <= now() - $2::interval then 1 else l.attempts + 1 end,
			since    = case when l.since <= now() - $2::interval then now() else l.since end
		returning attempts, extract(epoch from since + $2::interval - now())`, email, loginWindow).Scan(&attempts, &wait)
	if err != nil {
		return err
	}
	// Made-up emails leave rows behind. Each attempt adds at most one and removes up to two that are over.
	if _, err := a.pool.Exec(r.Context(), `delete from login_attempts where ctid = any(array(
		select ctid from login_attempts where since <= now() - $1::interval limit 2 for update skip locked))`, loginWindow); err != nil {
		return err
	}
	if attempts > maxLogins {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait))))
		return fail(http.StatusTooManyRequests, "too_many_logins", "too many attempts for this email; try again later")
	}
	return nil
}

// ANCHOR_END: count_login

func (a *App) logout(w http.ResponseWriter, r *http.Request, _ principal) error {
	token := r.Header.Get("Authorization")[len("Bearer "):] // auth has checked it
	hash := hashToken(token)
	if _, err := a.pool.Exec(r.Context(), "delete from sessions where token_hash = $1", hash); err != nil {
		return err
	}
	if a.tokens != nil {
		a.tokens.over(hash)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
