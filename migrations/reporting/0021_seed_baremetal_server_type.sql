-- The bare-metal server resource type and the JSON Schema its reported sizes are
-- validated against. The reconciliation adapter observes a server on a
-- bare-metal flavor under it on every sync of a cloud whose entry sets
-- include_baremetal, and the ingest pipeline moves the collector's events of
-- such a server to it by the rules of 0020. The strict-mode pipeline refuses an
-- event that carries a size for a (platform, resource_type) pair no row
-- registers, so the pair rides the chain and every database the chain reaches
-- knows it without an operator registering it first.
--
-- A bare-metal server is priced by its server model, which is the flavor name
-- the size carries as type. A server without one could be billed at no price, so
-- the member is the one the document requires. The flavor's vCPUs, memory and
-- disk travel with the size and are not priced.

-- +goose Up
-- x-tally-seed marks the document as the chain's, for the reason 0006 gives: an
-- operator who registered the pair by hand before this migration could have
-- registered the very same document, and the rollback below deletes only what
-- this migration wrote.
INSERT INTO resource_types (platform, resource_type, size_schema) VALUES
    ('openstack', 'baremetal_server', '{
        "type": "object",
        "required": ["type"],
        "properties": {
            "type": {"type": "string", "minLength": 1}
        },
        "additionalProperties": true,
        "x-tally-seed": 21
    }')
-- A pair an operator registered before this migration reached their database is
-- theirs, not the chain's, and keeps the document they registered.
ON CONFLICT (platform, resource_type) DO NOTHING;

-- +goose Down
-- Named by content rather than by key, the way 0006 names its row: a document an
-- operator registered or edited after the seed stays where it is, and only a row
-- that still holds the seeded document is deleted.
DELETE FROM resource_types
WHERE (platform, resource_type) = ('openstack', 'baremetal_server')
  AND size_schema = '{
        "type": "object",
        "required": ["type"],
        "properties": {
            "type": {"type": "string", "minLength": 1}
        },
        "additionalProperties": true,
        "x-tally-seed": 21
    }'::jsonb;
