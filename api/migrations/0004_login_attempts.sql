-- ANCHOR: login_attempts
-- One row per email that somebody tried to log in with, whether or not it has an account. Only a hash is kept:
-- people type all kinds of things into an email field, their password included.
create table login_attempts (
    email_hash bytea primary key,
    attempts   int not null,
    since      timestamptz not null
);
create index login_attempts_since_idx on login_attempts (since);
-- ANCHOR_END: login_attempts
