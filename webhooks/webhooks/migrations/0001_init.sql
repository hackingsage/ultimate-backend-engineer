-- ANCHOR: endpoints
create table endpoints (
    id               uuid primary key default uuidv7(),
    url              text not null,
    secret_version   int not null default 1,  -- the secret itself is computed, never stored
    old_secret_until timestamptz,             -- until then, calls are signed with the version before as well
    state            text not null default 'active' check (state in ('active', 'paused', 'disabled')),
    reason           text,                    -- why it's paused or disabled, for the customer
    failures         int not null default 0,  -- in a row, whatever the lanes
    pings            int not null default 0,  -- sent since it paused; decides how long to wait for the next
    next_ping_at     timestamptz,
    last_accepted_at timestamptz not null default now(), -- the last 2xx, for news or a ping
    recovered_at     timestamptz not null default now(), -- the end of its last pause. Older failures don't count against an event
    slow             boolean not null default false,     -- which room its calls wait in
    created_at       timestamptz not null default now()
);
create index endpoints_ping_idx on endpoints (next_ping_at) where next_ping_at is not null;

create table endpoint_accounts (
    endpoint_id uuid not null references endpoints on delete cascade,
    account     uuid not null,
    primary key (endpoint_id, account)
);
create index endpoint_accounts_account_idx on endpoint_accounts (account);
-- ANCHOR_END: endpoints

-- ANCHOR: events
-- The last entry of each account whose deliveries were created. Kept forever: it's how we recognise an old event that comes back.
create table released (
    account    uuid primary key,
    last_entry bigint not null
);

create table events (
    entry       bigint primary key,       -- the ledger's id. It grows for each account
    account     uuid not null,
    previous    bigint not null,          -- the account's entry before this one, 0 if none
    body        jsonb not null,           -- the ledger's event, as it came
    arrived_at  timestamptz not null default now(),
    released_at timestamptz               -- null: an earlier one is missing
);
create index events_waiting_idx on events (account, entry) where released_at is null;
create index events_arrived_idx on events (arrived_at);
-- ANCHOR_END: events

-- ANCHOR: lanes
-- One account at one endpoint. The row is the lock: whoever adds a delivery or reports one takes it first.
create table lanes (
    endpoint_id  uuid not null references endpoints on delete cascade,
    account      uuid not null,
    next_at      timestamptz,             -- when its oldest pending delivery is due; null: nothing to send
    leased_until timestamptz,             -- a deliverer is at work on it
    token        uuid,                    -- whose lease it is
    primary key (endpoint_id, account)
);
create index lanes_due_idx on lanes (next_at) where next_at is not null;

create table deliveries (
    id               bigint generated always as identity primary key, -- the order within a lane
    endpoint_id      uuid not null,
    account          uuid not null,
    entry            bigint not null references events on delete cascade,
    state            text not null default 'pending' check (state in ('pending', 'delivered', 'given_up')),
    replay           boolean not null default false,
    attempts         int not null default 0,
    first_attempt_at timestamptz,
    finished_at      timestamptz,
    created_at       timestamptz not null default now(),
    foreign key (endpoint_id, account) references lanes on delete cascade
);
create index deliveries_pending_idx on deliveries (endpoint_id, account, id) where state = 'pending';
create index deliveries_endpoint_idx on deliveries (endpoint_id, id desc);
create index deliveries_entry_idx on deliveries (entry);

create table attempts (
    id           bigint generated always as identity primary key,
    delivery_id  bigint not null references deliveries on delete cascade,
    at           timestamptz not null default now(),
    milliseconds int not null,
    status       int,                     -- null: no answer
    error        text                     -- our words about what went wrong, never the server's
);
create index attempts_delivery_idx on attempts (delivery_id, id);
-- ANCHOR_END: lanes
