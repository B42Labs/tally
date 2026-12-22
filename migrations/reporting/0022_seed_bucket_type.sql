-- The bucket resource type and the JSON Schema its reported sizes are validated
-- against. The reconciliation adapter lists the buckets of a Ceph Object
-- Gateway on every sync of a cloud whose entry sets include_rgw, and no
-- notification announces one. The strict-mode pipeline refuses an event that
-- carries a size for a (platform, resource_type) pair no row registers, so the
-- pair rides the chain and every database the chain reaches knows it without an
-- operator registering it first.
--
-- A bucket is sized by the volume it stores, in GiB. An empty bucket is a valid
-- observation, so its size may be 0, where the size of a share has to be above
-- it.

-- +goose Up
-- x-tally-seed marks the document as the chain's, for the reason 0006 gives: an
-- operator who registered the pair by hand before this migration could have
-- registered the very same document, and the rollback below deletes only what
-- this migration wrote.
INSERT INTO resource_types (platform, resource_type, size_schema) VALUES
    ('openstack', 'bucket', '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "minimum": 0}
        },
        "additionalProperties": true,
        "x-tally-seed": 22
    }')
-- A pair an operator registered before this migration reached their database is
-- theirs, not the chain's, and keeps the document they registered.
ON CONFLICT (platform, resource_type) DO NOTHING;

-- +goose Down
-- Named by content rather than by key, the way 0006 names its row: a document an
-- operator registered or edited after the seed stays where it is, and only a row
-- that still holds the seeded document is deleted.
DELETE FROM resource_types
WHERE (platform, resource_type) = ('openstack', 'bucket')
  AND size_schema = '{
        "type": "object",
        "required": ["size_gb"],
        "properties": {
            "size_gb": {"type": "number", "minimum": 0}
        },
        "additionalProperties": true,
        "x-tally-seed": 22
    }'::jsonb;
