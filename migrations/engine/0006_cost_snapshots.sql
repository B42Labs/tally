-- The cost of a billing period so far. The hourly tick rates the running month
-- up to an instant and stores what each statement of that rating totals, which
-- is what the budget and cost anomaly alerts of the Reporting API read. A cost
-- snapshot is not a run: it writes no runs row and no usage, rated or statement
-- record, so it is never finalized, exported, superseded or listed beside the
-- runs of its period.
--
-- Both tables hold derived data. A later tick rates the current instants
-- again, but never a past midnight, so a rollback that drops them loses the
-- midnight snapshots the trend the anomaly rule reads is computed from: the
-- trend needs five days of midnights after that, unless the rows come back
-- from a dump.
--
-- as_of is the exclusive end of the rated interval [period_from, as_of). A
-- snapshot whose rating found no statement is a cost_snapshots row without
-- totals, and project_id is the statement key, as project_statements.project_id
-- holds it.
--
-- The Reporting API reads both tables through tally_reporting_reader, so Up
-- grants that role SELECT on them. The console shows runs and nothing else, so
-- tally_console_reader gets no grant. The grant is guarded by the role's
-- existence, the guard migration 4 uses in its rollback: a server where
-- someone dropped the role by hand still migrates.

-- +goose Up
CREATE TABLE cost_snapshots (
    period_from     TIMESTAMPTZ NOT NULL,
    as_of           TIMESTAMPTZ NOT NULL,
    pricing_version TEXT NOT NULL,
    computed_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (period_from, as_of),
    CHECK (period_from < as_of)
);

CREATE INDEX idx_cost_snapshots_as_of ON cost_snapshots (as_of DESC);

CREATE TABLE cost_snapshot_totals (
    period_from TIMESTAMPTZ NOT NULL,
    as_of       TIMESTAMPTZ NOT NULL,
    project_id  TEXT NOT NULL,
    total       NUMERIC(14,2) NOT NULL,
    currency    TEXT NOT NULL,
    PRIMARY KEY (period_from, as_of, project_id),
    FOREIGN KEY (period_from, as_of) REFERENCES cost_snapshots ON DELETE CASCADE
);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        GRANT SELECT ON cost_snapshots, cost_snapshot_totals TO tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE cost_snapshot_totals;
DROP TABLE cost_snapshots;
