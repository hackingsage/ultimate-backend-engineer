-- ANCHOR: jobs
create table jobs (
    id               uuid primary key default uuidv7(),
    queue            text not null,
    kind             text not null,
    payload          jsonb not null,
    state            text not null default 'ready' check (state in ('ready', 'leased', 'done', 'dead', 'cancelled')),
    run_at           timestamptz not null default now(),
    attempts         int not null default 0,
    max_attempts     int not null default 10 check (max_attempts between 1 and 25),
    unique_key       text,
    request_hash     bytea,
    lease_token      uuid, -- new for every attempt; stays on a done job, so that "done" can be reported twice
    lease_until      timestamptz,
    worker           text,
    last_error       text,
    created_at       timestamptz not null default now(),
    first_attempt_at timestamptz,
    finished_at      timestamptz,
    unique (queue, unique_key),
    constraint leased_means_until_when check ((state = 'leased') = (lease_until is not null))
);
-- ANCHOR_END: jobs

-- ANCHOR: indexes
-- Each index covers only the rows its query can want. Finished jobs, the great majority, aren't in the first two.
create index jobs_ready_idx on jobs (queue, run_at, id) where state = 'ready';
create index jobs_leased_idx on jobs (lease_until) where state = 'leased';
create unique index jobs_lease_token_idx on jobs (lease_token) where lease_token is not null;
create index jobs_finished_idx on jobs (finished_at) where finished_at is not null;
-- ANCHOR_END: indexes
