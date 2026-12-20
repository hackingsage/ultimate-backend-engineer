-- ANCHOR: schedules
create table schedules (
    id           uuid primary key default uuidv7(),
    name         text not null unique,
    cron         text not null, -- five fields, in UTC
    queue        text not null,
    kind         text not null,
    payload      jsonb not null,
    max_attempts int not null default 10 check (max_attempts between 1 and 25),
    next_at      timestamptz not null,
    created_at   timestamptz not null default now()
);
create index schedules_next_idx on schedules (next_at);

alter table jobs
    add column schedule_id   uuid references schedules on delete set null, -- the jobs outlive their schedule
    add column scheduled_for timestamptz;
-- However many copies of the service try, there is one job per schedule and time.
create unique index jobs_schedule_idx on jobs (schedule_id, scheduled_for) where schedule_id is not null;
-- ANCHOR_END: schedules
