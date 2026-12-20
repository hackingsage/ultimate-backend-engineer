-- Finds the oldest keys, for the cleanup, without reading the whole table.
create index idempotency_keys_created_idx on idempotency_keys (created_at);
