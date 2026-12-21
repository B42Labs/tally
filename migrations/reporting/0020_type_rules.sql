-- The resource type an event belongs to by what its size holds, per cloud.
--
-- A platform can report two kinds of resource through one event type. Nova is
-- the case this table exists for: it announces a bare-metal server with the
-- notifications of an instance, and the notification names the flavor without
-- saying what the flavor stands for. The extra specs of the flavor say it, and a
-- reconciliation run reads them from the platform's API.
--
-- A row says: on this cloud, an event of resource_type whose size member member
-- holds value belongs to the resource type becomes. A reconciliation run writes
-- the rows of the cloud it syncs, from what its adapter derives, and replaces all
-- of them in one transaction. The ingest pipeline reads them and re-types a
-- matching event of a collector before it validates, stores and folds the event.
-- The table names no platform and no member on purpose, the way 0012 does, so the
-- pipeline that reads it learns no platform's vocabulary: the rows alone decide.
--
-- tally_engine_reader gets no grant. The engine reads the events, which already
-- carry the type they were booked under, and never this table.
--
-- The rollback drops what it finds, for the reason 0012 gives: a table an
-- operator already dropped by hand does not leave version 20 recorded as applied.
-- A rollback across 20 loses the rules, and until the next run of a cloud stores
-- them again, that cloud's bare-metal servers are booked as instances.
--
-- This migration and 0021 take the chain to version 21, which is the version a
-- binary built from this tree expects. Running tally-reporting-admin migrate is
-- part of the deploy that rolls a Reporting API image built from here, and it
-- goes first.

-- +goose Up
CREATE TABLE type_rules (
    cloud         TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    member        TEXT NOT NULL,
    value         TEXT NOT NULL,
    becomes       TEXT NOT NULL,
    PRIMARY KEY (cloud, resource_type, member, value)
);

-- +goose Down
DROP TABLE IF EXISTS type_rules;
