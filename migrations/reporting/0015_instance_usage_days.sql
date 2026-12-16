-- What each OpenStack instance reserved and used, one row per instance and UTC
-- day.
--
-- A pass in tally-reporting measures each finished day once: it folds the
-- history of every instance for the seconds and the reserved capacity of the
-- day, and reads the consumed capacity from VictoriaMetrics. The instance usage
-- report answers from these rows, so no request queries the metrics store.
--
-- instance_usage_measured_days says which days of a cloud are measured. A day
-- on which no instance was alive has a row there and none in
-- instance_usage_days. A day whose samples cover no active instance for half of
-- its active seconds has neither: the report then shows a gap instead of a day
-- of zero consumption, and the next pass measures the day again. The foreign
-- key deletes the rows of a day together with the day, which is how the
-- retention and measure-instance-usage remove one.
--
-- known_instances tells a day that was measured too early. A reconciliation
-- sync books the instances that are older than the first notification of their
-- cloud with the day each was created, so the projection may come to hold more
-- instances that began before the end of a recorded day than it held when the
-- day was measured. The next pass measures such a day again.
--
-- A used or peak column is NULL where the metrics store held no usable value
-- for the instance, and 0 on a day the instance was never active. The seconds
-- count the states active and shutoff alone, so a day whose two counts do not
-- add up to 86400 saw the instance in another state, or not for the whole day.
--
-- A reserved column is the mean over the day, so on the day of a resize it is
-- no size the instance had. The smallest columns hold the smallest one it had,
-- which is what the report judges the day by.
--
-- idx_instance_usage_project serves the trend of one project. The primary key
-- serves the report, which reads the days of an instance.
--
-- Both tables hold derived data. A rollback drops them and loses only what
-- tally-reporting-admin measure-instance-usage measures again while
-- VictoriaMetrics still holds the samples.
--
-- This file takes the chain to version 15, which is the version a binary built
-- from this tree expects: migrations/reporting/embed.go carries it and the
-- Reporting API's readiness refuses a database on 14, so running
-- tally-reporting-admin migrate goes first in the deploy that rolls such an
-- image.

-- +goose Up
CREATE TABLE instance_usage_measured_days (
    cloud           TEXT NOT NULL,
    day             DATE NOT NULL,
    instances       INTEGER NOT NULL,
    known_instances INTEGER NOT NULL,   -- how many the projection held that began before the end of the day
    measured_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cloud, day)
);

CREATE TABLE instance_usage_days (
    cloud            TEXT NOT NULL,
    day              DATE NOT NULL,
    resource_id      TEXT NOT NULL,
    project_id       TEXT NOT NULL,     -- the owner at the end of the day
    active_seconds   INTEGER NOT NULL,
    shutoff_seconds  INTEGER NOT NULL,
    measured_seconds INTEGER NOT NULL,
    reserved_vcpus   NUMERIC NOT NULL,  -- mean over the 86400 s of the day
    reserved_ram_gb  NUMERIC NOT NULL,
    smallest_vcpus   NUMERIC,           -- the smallest size of the day, NULL when no event carried one
    smallest_ram_gb  NUMERIC,
    used_vcpus       NUMERIC,           -- mean over the day, NULL when not measured
    used_ram_gb      NUMERIC,
    peak_vcpus       NUMERIC,           -- the busiest hour, NULL when not measured
    peak_ram_gb      NUMERIC,
    peak_network_bps NUMERIC,
    peak_disk_bps    NUMERIC,
    PRIMARY KEY (cloud, day, resource_id),
    FOREIGN KEY (cloud, day) REFERENCES instance_usage_measured_days ON DELETE CASCADE
);

CREATE INDEX idx_instance_usage_project ON instance_usage_days (cloud, project_id, day);

-- +goose Down
DROP TABLE IF EXISTS instance_usage_days;
DROP TABLE IF EXISTS instance_usage_measured_days;
