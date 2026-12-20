package main

import (
	"errors"
	"net/http"
	"net/mail"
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
	if err := c.validate(); err != nil {
		return err
	}
	hash, err := a.passwords.hash(r.Context(), c.Password)
	if err != nil {
		return err
	}
	u := user{Email: c.Email}
	err = a.pool.QueryRow(r.Context(), "insert into users (email, password_hash) values ($1, $2) returning id, created_at",
		c.Email, hash).Scan(&u.ID, &u.CreatedAt)
	if sqlState(err) == "23505" { // unique violation: let the index decide, rather than looking first
		return fail(http.StatusConflict, "email_taken", "there is already a user with this email")
	} else if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, u)
}

// ANCHOR_END: register

// ANCHOR: login
const sessionLife = 24 * time.Hour

func (a *App) login(w http.ResponseWriter, r *http.Request) error {
	var c credentials
	if err := decode(w, r, &c); err != nil {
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

func (a *App) logout(w http.ResponseWriter, r *http.Request, _ principal) error {
	token := r.Header.Get("Authorization")[len("Bearer "):] // auth has checked it
	if _, err := a.pool.Exec(r.Context(), "delete from sessions where token_hash = $1", hashToken(token)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
