-- One account's history, newest first: its entries sit next to each other in this index, already in order.
create index entries_account_id_id_idx on entries (account_id, id desc);
-- Postgres doesn't index foreign keys by itself. `api reconcile` looks entries up by transfer.
create index entries_transfer_idx on entries (transfer_id);
