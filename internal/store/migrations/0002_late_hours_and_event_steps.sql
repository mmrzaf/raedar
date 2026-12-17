-- Hours that received access log lines after the hourly rollup could still
-- recompute them. Each row is a 15-minute boundary, so every time zone offset
-- maps it to exactly one local hour; the next rollup recomputes that hour and
-- removes the row.
create table rollup_pending (
    ts timestamptz primary key
);

-- A container lifecycle event that is a step of a deploy points to the deploy
-- event; lists show the deploy as one row and its steps under it.
alter table events add column parent_id bigint references events (id) on delete cascade;
create index events_parent_idx on events (parent_id) where parent_id is not null;
