-- The share resource type and the JSON Schema its reported sizes are validated
-- against. The OpenStack collector books manila's share notifications, and the
-- reconciliation adapter lists manila's shares on every sync of a cloud whose
-- entry sets include_manila. The strict-mode pipeline refuses an event that
-- carries a size for a (platform, resource_type) pair no row registers, so the
-- pair rides the chain and every database the chain reaches knows it without an
-- operator registering it first.
--
-- A share is sized by its provisioned size in GiB and named by its share type,
-- so that a price list can tell the share types apart through its
-- type_modifiers. The type is optional: a manila before 2023.2 names no share
-- type in its notifications, and the first sync books it.

-- +goose Up
-- x-tally-seed marks the document as the chain's, for the reason 0006 gives: an
-- operator who registered the pair by hand before this migration could have
-- registered the very same document, and the rollback below deletes only what
-- this migration wrote.
INSERT INTO resource_types (platform, resource_type, size_schema) VALUES
    ('openstack', 'share', '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0},
            "type": {"type": "string"}
        },
        "additionalProperties": true,
        "x-tally-seed": 19
    }')
-- A pair an operator registered before this migration reached their database is
-- theirs, not the chain's, and keeps the document they registered.
ON CONFLICT (platform, resource_type) DO NOTHING;

-- +goose Down
-- Named by content rather than by key, the way 0006 names its row: a document an
-- operator registered or edited after the seed stays where it is, and only a row
-- that still holds the seeded document is deleted.
DELETE FROM resource_types
WHERE (platform, resource_type) = ('openstack', 'share')
  AND size_schema = '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "exclusiveMinimum": 0},
            "type": {"type": "string"}
        },
        "additionalProperties": true,
        "x-tally-seed": 19
    }'::jsonb;
