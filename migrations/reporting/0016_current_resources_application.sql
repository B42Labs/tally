-- The application a projection row is reported under: the value of the metadata
-- key an operator configured for the cloud, and 'untagged' for a resource that
-- names none.
--
-- The default is the name of a resource without the tag, so the rows written
-- before this migration, whose events named no application, are right as they
-- stand. The column is in no index. idx_current_resources_stats already holds
-- five columns of up to 512 bytes, 2560 of the 2704 bytes a btree tuple may
-- have, and an application may be 1024 bytes long. The one query that groups by
-- it reads the table.
--
-- A pod of the previous release keeps folding events into this table during a
-- rolling upgrade, because the Reporting API's readiness accepts a database
-- newer than its build. Its upsert does not name the column: a row it inserts
-- gets the default and a row it updates keeps the old name, whatever the event
-- said. Nothing in the row tells such a value from a right one. The next event
-- or sync that names the application corrects it, and so does a replay through
-- POST /internal/projection/rebuild. Billing folds the events and never reads
-- this column.
--
-- Both directions carry a lock_timeout for the reason 0010 gives. Adding a
-- column with a constant default rewrites no row, so the ACCESS EXCLUSIVE it
-- takes is held only as long as the catalog change. The rollback drops what it
-- finds, the way 0011 does, and loses no source data: the events keep the
-- member.
--
-- This file takes the chain to version 16, which is the version a binary built
-- from this tree expects: migrations/reporting/embed.go carries it and the
-- Reporting API's readiness refuses a database on 15, so running
-- tally-reporting-admin migrate goes first in the deploy that rolls such an
-- image.

-- +goose Up
SET LOCAL lock_timeout = '3s';

ALTER TABLE current_resources ADD COLUMN application TEXT NOT NULL DEFAULT 'untagged';

-- +goose Down
SET LOCAL lock_timeout = '3s';

ALTER TABLE current_resources DROP COLUMN IF EXISTS application;
