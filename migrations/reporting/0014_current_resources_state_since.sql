-- Since when the state of a projection row holds.
--
-- The row says what state a resource is in and carries first_event_at and
-- last_event_at, and neither of them answers since when that state holds: the
-- last event may be a resize or a transfer that left the state as it was. A
-- question such as "available for 90 days" would have to fold the history of
-- every resource it asks about.
--
-- state_since is the start of the trailing run of the resource's intervals that
-- share its state: a size or project change inside one state does not restart
-- it, a change of state and a delete followed by a later create do. On a deleted
-- row it is deleted_at. The column is generic, the fold computes it for every
-- resource type, and nothing here names a provider's state.
--
-- The column carries no backfill. The fold in internal/reporting/projection is
-- the only place that computes the value, so a row written before this
-- migration keeps NULL until tally-reporting replays its history: a background
-- pass does that at start and once an hour, and Apply replays such a row the
-- first time an event reaches it.
--
-- The guard below is for a pod of the previous release. The Reporting API's
-- readiness refuses a database older than its build and accepts a newer one, so
-- during a rolling upgrade such a pod keeps folding events into this table. Its
-- upsert does not name state_since: a row it inserts gets NULL, which the pass
-- repairs, but a row it updates would keep the old instant under a new state,
-- and nothing could tell that value from a right one. The trigger sets
-- state_since to NULL whenever an update changes the state and leaves the column
-- as it was, which turns that wrong value into one the pass and Apply repair. It
-- stays after the upgrade as the guard against any later writer that forgets
-- the column. One write of the current code meets its condition: a replay that
-- changes the state and computes the instant the row already held, which is a
-- state change at the very instant the previous state began. That row is NULL
-- until the next event or the next pass.
--
-- Both directions carry a lock_timeout for the reason 0010 gives. Adding a
-- nullable column without a default rewrites no row, so the ACCESS EXCLUSIVE it
-- takes is held only as long as the catalog change. The rollback drops what it
-- finds, the way 0011 does.
--
-- This file takes the chain to version 14, which is the version a binary built
-- from this tree expects: migrations/reporting/embed.go carries it and the
-- Reporting API's readiness refuses a database on 13, so running
-- tally-reporting-admin migrate goes first in the deploy that rolls such an
-- image.

-- +goose Up
SET LOCAL lock_timeout = '3s';

ALTER TABLE current_resources ADD COLUMN state_since TIMESTAMPTZ;

-- +goose StatementBegin
CREATE FUNCTION forget_stale_state_since() RETURNS trigger AS $$
BEGIN
    NEW.state_since := NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER trg_current_resources_state_since BEFORE UPDATE ON current_resources
    FOR EACH ROW
    WHEN (NEW.state IS DISTINCT FROM OLD.state AND NEW.state_since IS NOT DISTINCT FROM OLD.state_since)
    EXECUTE FUNCTION forget_stale_state_since();

-- +goose Down
SET LOCAL lock_timeout = '3s';

DROP TRIGGER IF EXISTS trg_current_resources_state_since ON current_resources;
DROP FUNCTION IF EXISTS forget_stale_state_since();
ALTER TABLE current_resources DROP COLUMN IF EXISTS state_since;
