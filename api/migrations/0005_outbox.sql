-- ANCHOR: outbox
-- The entries of customers' accounts that the broker hasn't confirmed yet. postTransfer adds them in the transfer's own
-- transaction, so an entry and its row exist together or not at all. The event itself is built from the entry when it's sent.
create table outbox (
    entry_id   bigint primary key references entries,
    created_at timestamptz not null default now()
);
-- The cleanup drops rows that waited too long, oldest first.
create index outbox_created_idx on outbox (created_at);
-- ANCHOR_END: outbox
