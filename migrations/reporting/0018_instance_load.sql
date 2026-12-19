-- How long each instance ran at the limit of its size on a day, and the mean
-- rate of its disk and its network.
--
-- cpu_seconds_above and memory_seconds_above are the five-minute steps of the
-- day on which the CPU or the memory of the instance was above a share of the
-- smallest size it had that day, times 300, at most its active seconds. The
-- two shares are load_cpu_percent and load_memory_percent of the measured day,
-- the thresholds the deployment had when the day was measured. A day counts
-- in the instance load report only where they equal the thresholds the
-- deployment has now, so a changed threshold never mixes two definitions in
-- one sum.
--
-- used_network_bps and used_disk_bps are the mean rate over the day, in and out
-- or read and written together, beside the busiest hour peak_network_bps and
-- peak_disk_bps already hold.
--
-- A seconds column is NULL where the metrics store held no usable value for the
-- instance, where the day of the instance carried no size, and where the day
-- was measured without thresholds. A rate is NULL where the store held no usable
-- value. All four are 0 on a day the instance was never active. The two
-- threshold columns are NULL on a day measured without thresholds. All six are
-- NULL on every day measured before this migration. A pod of the previous
-- release keeps writing day rows during a rolling upgrade, because the
-- Reporting API's readiness accepts a database newer than its build, and those
-- rows carry NULL as well: such a day is not counted until
-- tally-reporting-admin measure-instance-usage measures it again.
--
-- Both directions carry a lock_timeout for the reason 0010 gives. Adding a
-- nullable column without a default rewrites no row, so the ACCESS EXCLUSIVE it
-- takes is held only as long as the catalog change. Both directions alter
-- instance_usage_measured_days before instance_usage_days, the order in which
-- a measure pass and the retention delete lock them, so neither deadlocks with
-- the migration. The rollback drops what it finds, the way 0011 does. It loses
-- the six values of every measured day, which tally-reporting-admin
-- measure-instance-usage restores only for the days VictoriaMetrics still holds
-- samples of.
--
-- This file takes the chain to version 18, which is the version a binary built
-- from this tree expects: migrations/reporting/embed.go carries it and the
-- Reporting API's readiness refuses a database on 17, so running
-- tally-reporting-admin migrate goes first in the deploy that rolls such an
-- image.

-- +goose Up
SET LOCAL lock_timeout = '3s';

ALTER TABLE instance_usage_measured_days
    ADD COLUMN load_cpu_percent    NUMERIC,   -- the thresholds the day was counted under
    ADD COLUMN load_memory_percent NUMERIC;
ALTER TABLE instance_usage_days
    ADD COLUMN cpu_seconds_above    INTEGER,  -- NULL when not counted
    ADD COLUMN memory_seconds_above INTEGER,
    ADD COLUMN used_network_bps     NUMERIC,  -- mean over the day, in and out together
    ADD COLUMN used_disk_bps        NUMERIC;  -- mean over the day, read and written together

-- +goose Down
SET LOCAL lock_timeout = '3s';

ALTER TABLE instance_usage_measured_days
    DROP COLUMN IF EXISTS load_memory_percent,
    DROP COLUMN IF EXISTS load_cpu_percent;
ALTER TABLE instance_usage_days
    DROP COLUMN IF EXISTS used_disk_bps,
    DROP COLUMN IF EXISTS used_network_bps,
    DROP COLUMN IF EXISTS memory_seconds_above,
    DROP COLUMN IF EXISTS cpu_seconds_above;
