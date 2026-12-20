-- ANCHOR: users
create table users (
    id            uuid primary key default uuidv7(),
    email         text not null,
    password_hash text not null,
    is_admin      boolean not null default false,
    created_at    timestamptz not null default now()
);
create unique index users_email_idx on users (lower(email));

create table sessions (
    token_hash bytea primary key,
    user_id    uuid not null references users,
    expires_at timestamptz not null
);

create table api_keys (
    id         uuid primary key default uuidv7(),
    user_id    uuid not null references users,
    name       text not null,
    token_hash bytea not null unique,
    scope      text not null check (scope in ('read', 'write')),
    created_at timestamptz not null default now(),
    revoked_at timestamptz
);
create index api_keys_user_idx on api_keys (user_id);
-- ANCHOR_END: users

-- ANCHOR: accounts
create table accounts (
    id         uuid primary key default uuidv7(),
    user_id    uuid references users, -- null: a system account, where deposits come from
    name       text not null,
    currency   text not null check (currency in ('INR', 'USD', 'EUR')),
    balance    bigint not null default 0, -- in the smallest unit: paise, cents
    created_at timestamptz not null default now(),
    constraint user_balance_not_negative check (user_id is null or balance >= 0)
);
create index accounts_user_idx on accounts (user_id);
create unique index accounts_one_system_per_currency on accounts (currency) where user_id is null;
-- ANCHOR_END: accounts

-- ANCHOR: transfers
create table transfers (
    id           uuid primary key default uuidv7(),
    kind         text not null check (kind in ('transfer', 'deposit')),
    from_account uuid not null references accounts,
    to_account   uuid not null references accounts,
    amount       bigint not null check (amount > 0),
    memo         text not null default '',
    created_by   uuid not null references users,
    created_at   timestamptz not null default now(),
    check (from_account <> to_account)
);

-- One row per side of a transfer. The amounts of one transfer always add up to zero.
create table entries (
    id            bigint generated always as identity primary key,
    transfer_id   uuid not null references transfers,
    account_id    uuid not null references accounts,
    amount        bigint not null check (amount <> 0),
    balance_after bigint not null,
    created_at    timestamptz not null default now()
);
-- ANCHOR_END: transfers

-- ANCHOR: immutable
-- History is never edited. A mistake is corrected by a new transfer in the other direction.
create function refuse_change() returns trigger language plpgsql as $$
begin
    raise exception '% is append-only', tg_table_name;
end $$;

create trigger entries_append_only before update or delete or truncate on entries
    for each statement execute function refuse_change();
create trigger transfers_append_only before update or delete or truncate on transfers
    for each statement execute function refuse_change();
-- ANCHOR_END: immutable

-- ANCHOR: idempotency
create table idempotency_keys (
    user_id      uuid not null references users,
    key          text not null,
    request_hash bytea not null,
    status       int,   -- null only while the transaction that inserted it is running
    response     bytea,
    created_at   timestamptz not null default now(),
    primary key (user_id, key)
);
-- ANCHOR_END: idempotency
