-- The application a usage record and a correction delta are billed under: the
-- name the fold of internal/core/timeline gives the interval the record was
-- metered from, which is 'untagged' for a resource that names no application.
--
-- The default is that name, so every row written before this migration reads as
-- untagged, which is what a correction diffs such a run's amounts under. Adding
-- a column with a constant default rewrites no row and fires no row trigger, so
-- the records of finalized runs, which the triggers of migration 1 hold
-- immutable, stay as they were written. The run writes both tables over COPY,
-- which evaluates no default for a column it names, so the writers name the
-- application themselves.
--
-- correction_deltas carries the column because the application is part of the
-- key a correction diffs by: usage that moves from one application to another
-- is a credit and a debit that agree in every other column. idx_delta_page
-- stays as it is. It still bounds a page read by its seven columns, and the few
-- rows that share them are sorted by application as they are read.
--
-- usage_records is altered first, the order a run writes the two tables in, so
-- this migration and a correction that is being written wait for each other in
-- one order rather than in two.
--
-- A rollback drops the applications of finalized runs along with the columns.
-- Their amounts stay, and their documents, which are immutable, go on naming
-- the application.

-- +goose Up
ALTER TABLE usage_records ADD COLUMN application TEXT NOT NULL DEFAULT 'untagged';
ALTER TABLE correction_deltas ADD COLUMN application TEXT NOT NULL DEFAULT 'untagged';

-- +goose Down
ALTER TABLE usage_records DROP COLUMN application;
ALTER TABLE correction_deltas DROP COLUMN application;
