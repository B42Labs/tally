-- What every live resource has been rated so far in a month, draft by draft.
-- The hourly tick stores one row per usage draft of each live resource of the
-- types TALLY_ENGINE_TO_DATE_RECORD_TYPES names, `instance` by default: the
-- interval of the draft and the sum of its base rated amounts. A finished month
-- has the same facts in usage_records and rated_records. The running month has
-- no run, so without these rows the cost of an interval inside it is known to
-- nothing.
--
-- cost_snapshot_resources of migration 7 does not answer that: it holds one sum
-- per resource from the start of its current state, and an instance that is
-- idle has been active for months.
--
-- Only the newest snapshot of a period keeps its rows: the tick deletes the
-- rows of every older snapshot of the same period when it stores a new one, so
-- the closing snapshot of last month keeps its rows until the snapshot itself
-- expires. The rows hold derived data, and a rollback that drops them loses
-- nothing the next tick does not store again for the running month.
--
-- Up fills nothing in. A closing snapshot the previous release stored has no
-- rows here and is not rated again, so after an upgrade the cost of a window
-- that starts in last month is missing until last month's run completes.
--
-- The Reporting API reads the table through tally_reporting_reader, so Up
-- grants that role SELECT on it, behind the role's existence as 0006 does.

-- +goose Up
CREATE TABLE cost_snapshot_records (
    period_from   TIMESTAMPTZ NOT NULL,
    as_of         TIMESTAMPTZ NOT NULL,
    resource_type TEXT NOT NULL,
    cloud         TEXT NOT NULL,
    resource_id   TEXT NOT NULL,
    from_ts       TIMESTAMPTZ NOT NULL,
    to_ts         TIMESTAMPTZ NOT NULL,
    amount        NUMERIC(14,2) NOT NULL,
    currency      TEXT NOT NULL,
    PRIMARY KEY (period_from, as_of, resource_type, cloud, resource_id, from_ts),
    FOREIGN KEY (period_from, as_of) REFERENCES cost_snapshots ON DELETE CASCADE
);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        GRANT SELECT ON cost_snapshot_records TO tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE cost_snapshot_records;
