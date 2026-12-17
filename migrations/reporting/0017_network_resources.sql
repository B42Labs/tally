-- The floating IPs and the routers of each cloud, as its last network listing
-- saw them, and the bytes each instance sent per day.
--
-- The reconciliation sync of a cloud whose entry in the clouds file sets
-- observe_network replaces the rows of that cloud in one transaction, with
-- internal/reporting/network as the only writer. No event carries a binding:
-- the collector books a floating IP as active whether a port holds it or not,
-- and it does not know routers. The events, the projection and the billing
-- built on them do not read these tables.
--
-- binding_since is the instant of the first sync that saw the binding the row
-- holds, and not an instant neutron states. Deleting a port disassociates its
-- addresses in a bulk update that leaves updated_at alone, so that field may be
-- older than the change. A row therefore never claims a longer binding than
-- Tally observed.
--
-- instance_ids are the instances whose traffic a resource is judged by: the one
-- on the port of a floating IP, and every one with a port on a network a router
-- is connected to. unmeasured_ports counts the ports behind it that belong to
-- no instance, so nothing measures their traffic. last_active_day is the newest
-- day on which one of the instances reached the idle network threshold, and
-- NULL until one did since the binding began. It outlives the instance: a row
-- keeps the day after the listing dropped the instance that set it.
--
-- network_observed_clouds says when a cloud was last listed. A cloud that holds
-- neither an address nor a router has a row there and none in
-- network_resources, which is how it differs from a cloud nobody lists.
--
-- sent_bytes is NULL where the metrics store held no usable value for the
-- instance, where the usage queries file of the deployment has no egress
-- expression, and on every day measured before this migration. It is 0 on a day
-- the instance was never active. tally-reporting-admin measure-instance-usage
-- measures an old day again while VictoriaMetrics still holds its samples. A
-- pod of the previous release keeps writing day rows during a rolling upgrade,
-- because the Reporting API's readiness accepts a database newer than its
-- build, and those rows carry NULL as well.
--
-- Both directions carry a lock_timeout for the reason 0010 gives. Adding a
-- nullable column without a default rewrites no row, so the ACCESS EXCLUSIVE it
-- takes is held only as long as the catalog change. The rollback drops what it
-- finds, the way 0011 does. It loses binding_since and last_active_day, which
-- nothing else records: after a repeated upgrade both start again with the next
-- sync. It also loses the sent_bytes of every measured day, which
-- tally-reporting-admin measure-instance-usage restores only for the days
-- VictoriaMetrics still holds samples of.
--
-- This file takes the chain to version 17, which is the version a binary built
-- from this tree expects: migrations/reporting/embed.go carries it and the
-- Reporting API's readiness refuses a database on 16, so running
-- tally-reporting-admin migrate goes first in the deploy that rolls such an
-- image.

-- +goose Up
SET LOCAL lock_timeout = '3s';

CREATE TABLE network_resources (
    cloud            TEXT NOT NULL,
    kind             TEXT NOT NULL CHECK (kind IN ('floating_ip', 'router')),
    resource_id      TEXT NOT NULL,
    project_id       TEXT NOT NULL,
    name             TEXT NOT NULL,         -- the address of a floating IP, the name of a router
    port_id          TEXT,                  -- the port of a bound floating IP
    bound            BOOLEAN NOT NULL,
    binding_since    TIMESTAMPTZ NOT NULL,  -- the first sync that saw this binding
    instance_ids     TEXT[] NOT NULL,
    unmeasured_ports INTEGER NOT NULL,
    last_active_day  DATE,                  -- NULL while no instance reached the threshold
    PRIMARY KEY (cloud, kind, resource_id)
);

CREATE INDEX idx_network_resources_project ON network_resources (cloud, project_id);

CREATE TABLE network_observed_clouds (
    cloud       TEXT PRIMARY KEY,
    observed_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE instance_usage_days ADD COLUMN sent_bytes NUMERIC;

-- +goose Down
SET LOCAL lock_timeout = '3s';

ALTER TABLE instance_usage_days DROP COLUMN IF EXISTS sent_bytes;
DROP TABLE IF EXISTS network_observed_clouds;
DROP TABLE IF EXISTS network_resources;
