-- The Reporting API serves the pricing model: GET /api/v1/pricing/rates answers
-- the rates of the version that prices a billing period, and
-- POST /api/v1/pricing/estimates rates one resource over one period at them.
-- Both read pricing_models through tally_reporting_reader, so Up grants that
-- role SELECT on the table.
--
-- This supersedes the sentence of migration 4 that withholds pricing_models
-- from the role because no operation of the API served it. Migration 4 stays as
-- it ran. The grant widens what a leaked tally_reporting connection string
-- reads by the price list, and it still allows no write.
--
-- A Reporting API built from this tree over a database still at version 7
-- answers the two pricing operations 500 until this migration has run, and
-- every other operation as before.
--
-- Both directions sit behind the role's existence, the guard of migration 6:
-- a server where someone dropped the role by hand still migrates, and still
-- rolls back. The rollback revokes the grant and leaves the one migration 3
-- gives tally_console_reader where it is.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        GRANT SELECT ON pricing_models TO tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tally_reporting_reader') THEN
        REVOKE SELECT ON pricing_models FROM tally_reporting_reader;
    END IF;
END $$;
-- +goose StatementEnd
