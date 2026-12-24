alter table endpoints
    add column slips        int not null default 0, -- how often it was quick and then answered slowly
    add column slow_until   timestamptz,            -- it stays in the slow room until then at least, longer after each slip
    add column last_ping_at timestamptz,
    add column replayed_at  timestamptz,            -- a customer may ask for everything again only now and then
    add column deleted_at   timestamptz;            -- gone for its owner; its rows are deleted in parts
alter table endpoints alter column slow set default true; -- a newcomer first has to show that it's quick
create index endpoints_deleted_idx on endpoints (deleted_at) where deleted_at is not null;
