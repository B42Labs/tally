-- The role the Reporting API reads this database through. tally-reporting
-- serves the rated cost of a run out of the rows the engine wrote and never
-- writes here, so it gets SELECT on the seven tables a run's cost is read from
-- and nothing else: not pricing_models, which no operation of the API serves,
-- not goose_db_version_engine, and no right to insert, update, delete or
-- truncate. A connection string that leaks reads billing data and stops there.
--
-- It is a group role of its own rather than a second member of
-- tally_console_reader: tally-engine ensure-console-role refuses a reader role
-- another login is a member of, so the console and the Reporting API each read
-- through their own.
--
-- tally_reporting_reader is a group role without a login. The role that
-- actually connects is tally_reporting, which tally-engine
-- ensure-reporting-role creates, gives its password and makes a member of this
-- one, which is where the password belongs. A password written here would
-- travel in every image built from this tree and be the same in every
-- deployment.
--
-- The rest is migration 3's, for the reasons its header gives: the role is
-- created only when pg_roles lacks it, a creation another chain on the same
-- server got to first is success under either of the two error codes it is
-- reported with, a migrating role without CREATEROLE fails naming the
-- statement to run beforehand, the grant names the tables one by one, and the
-- rollback revokes and keeps the role, only while pg_roles still holds it.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        CREATE ROLE tally_reporting_reader NOLOGIN;
    END IF;
EXCEPTION
    WHEN duplicate_object OR unique_violation THEN
        NULL;  -- a chain against another database on this server got there first
    WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'creating the role tally_reporting_reader: %', SQLERRM
            USING HINT = 'create the role beforehand with CREATE ROLE tally_reporting_reader NOLOGIN,'
                         ' or grant CREATEROLE to the migrating role;'
                         ' tally-engine ensure-reporting-role needs CREATEROLE either way';
END $$;
-- +goose StatementEnd

GRANT SELECT ON adjustment_records, billing_periods, correction_deltas,
    project_statements, rated_records, runs, usage_records TO tally_reporting_reader;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        REVOKE SELECT ON adjustment_records, billing_periods, correction_deltas,
            project_statements, rated_records, runs, usage_records FROM tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd
