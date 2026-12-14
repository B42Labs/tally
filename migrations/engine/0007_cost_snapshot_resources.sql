-- What the current state run of a resource has been rated so far in a month.
-- Beside the statement totals of a cost snapshot, the hourly tick stores one
-- row per live resource of the types TALLY_ENGINE_TO_DATE_RESOURCE_TYPES names:
-- the state the resource is in at as_of, the instant that state began within
-- the rated interval (state_from, the period's start for a state that began
-- before it), and the sum of the base rated amounts of its usage from then on.
-- The unattached-volume report of the Reporting API reads them, because the
-- rated cost of one resource otherwise exists per finished run only.
--
-- Only the newest snapshot of a period keeps its rows: the tick deletes the
-- rows of every older snapshot of the same period when it stores a new one, so
-- the closing snapshot of last month keeps its rows until the snapshot itself
-- expires. The rows hold derived data, and a rollback that drops them loses
-- nothing the next tick does not store again for the running month.
--
-- idx_rated_usage_record lets the report reach the rated records of one
-- resource's usage records without reading every rated record of a run:
-- idx_rated_run of migration 1 holds the run id alone. rated_records is a run
-- artifact the engine writes once per run, so the plain CREATE INDEX holds its
-- lock on the table for as long as the build of the rows already there takes,
-- and a run that starts meanwhile waits for it, which is the reasoning of 0005.
-- Up builds the index before it creates the table. The foreign key locks
-- cost_snapshots against writes until the commit, and taken after the build
-- that lock lasts only from the end of the build to the commit, so a tick of
-- the running release that stores a snapshot meanwhile does not wait out the
-- build.
--
-- The Reporting API reads the table through tally_reporting_reader, so Up
-- grants that role SELECT on it, behind the role's existence as 0006 does.

-- +goose Up
CREATE INDEX idx_rated_usage_record ON rated_records (usage_record_id);

CREATE TABLE cost_snapshot_resources (
    period_from   TIMESTAMPTZ NOT NULL,
    as_of         TIMESTAMPTZ NOT NULL,
    resource_type TEXT NOT NULL,
    cloud         TEXT NOT NULL,
    resource_id   TEXT NOT NULL,
    state         TEXT NOT NULL,
    state_from    TIMESTAMPTZ NOT NULL,
    amount        NUMERIC(14,2) NOT NULL,
    currency      TEXT NOT NULL,
    PRIMARY KEY (period_from, as_of, resource_type, cloud, resource_id),
    FOREIGN KEY (period_from, as_of) REFERENCES cost_snapshots ON DELETE CASCADE
);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        GRANT SELECT ON cost_snapshot_resources TO tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX idx_rated_usage_record;
DROP TABLE cost_snapshot_resources;
