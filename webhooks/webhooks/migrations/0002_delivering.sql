-- ANCHOR: delivering
alter table endpoints
    add column state_since   timestamptz not null default now(), -- since when it's active, paused or disabled
    add column quick_calls   int not null default 0,             -- quick answers in a row, counted up to 10
    add column deleted_until timestamptz;                        -- news that arrived until then was deleted unsent: it was disabled too long

-- A claim asks each endpoint for its first due lanes. So one with a hundred thousand of them costs no more than the others,
-- and it can't hide them. Nothing asks for the first due lanes of all endpoints together.
drop index lanes_due_idx;
create index lanes_endpoint_due_idx on lanes (endpoint_id, next_at) where next_at is not null;

-- Only a lane's oldest delivery is ever tried, so this holds at most one row for each lane.
create index deliveries_tried_idx on deliveries (endpoint_id, first_attempt_at) where state = 'pending' and first_attempt_at is not null;

-- For replays, which go through a lane by entry. And for deleting an endpoint: each of its lanes looks for its deliveries.
create index deliveries_lane_idx on deliveries (endpoint_id, account, entry);
-- ANCHOR_END: delivering
