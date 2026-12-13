-- The volume_snapshot and volume_backup resource types and the JSON Schemas
-- their reported sizes are validated against. The OpenStack collector books
-- cinder's snapshot and backup notifications, and the reconciliation adapter
-- lists both on every sync. The strict-mode pipeline refuses an event that
-- carries a size for a (platform, resource_type) pair no row registers, so the
-- pairs ride the chain and every database the chain reaches knows them without
-- an operator registering them first.
--
-- A snapshot is sized by the volume it was taken of, at the time it was taken.
-- A backup is sized by its volume as well, whether it is full or incremental,
-- and names which of the two it is, so that a price list can tell them apart
-- through its type_modifiers.

-- +goose Up
-- x-tally-seed marks both documents as the chain's, for the reason 0006 gives:
-- an operator who registered either pair by hand before this migration could
-- have registered the very same document, and the rollback below deletes only
-- what this migration wrote.
INSERT INTO resource_types (platform, resource_type, size_schema) VALUES
    ('openstack', 'volume_snapshot', '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0}
        },
        "additionalProperties": true,
        "x-tally-seed": 13
    }'),
    ('openstack', 'volume_backup', '{
        "type": "object",
        "required": ["size_gb", "type"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0},
            "type": {"enum": ["full", "incremental"]}
        },
        "additionalProperties": true,
        "x-tally-seed": 13
    }')
-- A pair an operator registered before this migration reached their database is
-- theirs, not the chain's, and keeps the document they registered.
ON CONFLICT (platform, resource_type) DO NOTHING;

-- +goose Down
-- Named by content rather than by key, the way 0006 names its row: a document an
-- operator registered or edited after the seed stays where it is, and only a row
-- that still holds the seeded document is deleted.
DELETE FROM resource_types
WHERE (platform, resource_type) = ('openstack', 'volume_snapshot')
  AND size_schema = '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0}
        },
        "additionalProperties": true,
        "x-tally-seed": 13
    }'::jsonb;

DELETE FROM resource_types
WHERE (platform, resource_type) = ('openstack', 'volume_backup')
  AND size_schema = '{
        "type": "object",
        "required": ["size_gb", "type"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0},
            "type": {"enum": ["full", "incremental"]}
        },
        "additionalProperties": true,
        "x-tally-seed": 13
    }'::jsonb;
