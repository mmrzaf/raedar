-- Hours that received access log lines after the hourly rollup could still
-- recompute them. Each row is a 15-minute boundary, so every time zone offset
-- maps it to exactly one local hour; the next rollup recomputes that hour and
-- removes the row.
create table rollup_pending (
    ts timestamptz primary key
);
