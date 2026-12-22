-- ANCHOR: documents
create table documents (
    id         uuid primary key default uuidv7(),
    title      text not null,
    text       text not null,
    state      text not null default 'waiting' check (state in ('waiting', 'ready', 'failed')),
    attempt    int not null default 1, -- part of the job's unique_key: a retry is a new job
    error      text,                   -- why it failed, from the queue
    created_at timestamptz not null default now()
);
-- ANCHOR_END: documents

-- ANCHOR: passages
create table passages (
    id          bigint generated always as identity primary key,
    document_id uuid not null references documents on delete cascade,
    position    int not null,
    heading     text not null default '',
    text        text not null,
    -- what full-text search looks at, kept up to date by Postgres itself
    words       tsvector generated always as (to_tsvector('english', heading || ' ' || text)) stored,
    embedding   real[], -- null until the model has looked at it
    unique (document_id, position)
);
create index passages_words_idx on passages using gin (words);
-- ANCHOR_END: passages
