-- name: CreateIngestCredential :one
INSERT INTO ingest_credentials (platform, cloud, token_hash, description)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- name: GetIngestCredentialByTokenHash :one
SELECT id, platform, cloud, token_hash, description, created_at, revoked_at
FROM ingest_credentials
WHERE token_hash = $1 AND revoked_at IS NULL;

-- name: GetIngestCredentialForUpdate :one
SELECT id, platform, cloud, token_hash, description, created_at, revoked_at
FROM ingest_credentials
WHERE id = $1
FOR UPDATE;

-- name: RevokeIngestCredential :exec
UPDATE ingest_credentials
SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: CreateAPIToken :one
INSERT INTO api_tokens (token_hash, role, project_ids, description)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- name: GetAPITokenByTokenHash :one
SELECT id, token_hash, role, project_ids, description, created_at, revoked_at
FROM api_tokens
WHERE token_hash = $1 AND revoked_at IS NULL;

-- name: GetAPITokenForUpdate :one
SELECT id, token_hash, role, project_ids, description, created_at, revoked_at
FROM api_tokens
WHERE id = $1
FOR UPDATE;

-- name: RevokeAPIToken :exec
UPDATE api_tokens
SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: InsertAuditLog :exec
INSERT INTO audit_log (actor, action, object_type, object_id, details)
VALUES ($1, $2, $3, $4, $5);

-- name: GetProjectRefsByIDs :many
SELECT id, cloud, external_id
FROM projects
WHERE id = ANY($1::uuid[]);

-- name: InsertEvent :one
INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
                    resource_type, resource_id, project_id, source, payload)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (event_id, timestamp) DO NOTHING
RETURNING received_at;

-- name: InsertRejectedEvent :exec
INSERT INTO rejected_events (reason, raw)
VALUES ($1, $2);

-- name: UpsertResourceType :one
INSERT INTO resource_types (platform, resource_type, size_schema)
VALUES ($1, $2, $3)
ON CONFLICT (platform, resource_type) DO UPDATE
SET size_schema = EXCLUDED.size_schema,
    updated_at = now()
RETURNING platform, resource_type, size_schema, updated_at;

-- name: GetResourceType :one
SELECT platform, resource_type, size_schema, updated_at
FROM resource_types
WHERE platform = $1 AND resource_type = $2;

-- name: ListResourceTypes :many
SELECT platform, resource_type, size_schema, updated_at
FROM resource_types
ORDER BY platform, resource_type;

-- name: GetCurrentResourceForUpdate :one
SELECT cloud, platform, resource_type, resource_id, project_id, state, size,
       created_at, deleted_at, last_event_type, last_event_at, last_payload,
       first_event_at, state_since, application
FROM current_resources
WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3
FOR UPDATE;

-- name: UpsertCurrentResource :exec
INSERT INTO current_resources (cloud, platform, resource_type, resource_id,
                               project_id, state, size, created_at, deleted_at,
                               last_event_type, last_event_at, last_payload,
                               first_event_at, state_since, application)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (cloud, resource_type, resource_id) DO UPDATE
SET platform = EXCLUDED.platform,
    project_id = EXCLUDED.project_id,
    state = EXCLUDED.state,
    size = EXCLUDED.size,
    created_at = EXCLUDED.created_at,
    deleted_at = EXCLUDED.deleted_at,
    last_event_type = EXCLUDED.last_event_type,
    last_event_at = EXCLUDED.last_event_at,
    last_payload = EXCLUDED.last_payload,
    first_event_at = EXCLUDED.first_event_at,
    state_since = EXCLUDED.state_since,
    application = EXCLUDED.application;

-- The history of one resource. Two callers read it: the projection replay, which
-- folds every event there is under no scope and no bound, and the two
-- per-resource routes of the API, which pass both. A NULL page size is every
-- row, which is what the replay folds.
-- name: ListEventsForResource :many
SELECT event_id, timestamp, received_at, event_type, platform, cloud,
       resource_type, resource_id, project_id, source, payload
FROM events
WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3
  -- The same pair filter the event list runs, per event rather than per
  -- resource: a transfer moves the resource to its new project, and the events
  -- it carried before the transfer stay the old project's alone.
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
ORDER BY timestamp, received_at, event_id
LIMIT sqlc.narg('page_size');

-- How long the history above is under the same scope, counted no further than
-- probe_limit. The unpaginated per-resource routes ask this before they read
-- anything, because the bound they enforce is a memory bound and the read above
-- materializes every row it returns before the caller sees the first one:
-- deciding the refusal off the rows themselves would cost exactly the payloads
-- the refusal exists to avoid.
--
-- The answer saturates at probe_limit, and a caller reads it as "at least this
-- many" rather than as the length of the history. A plain count(*) cannot stop
-- early: it would answer the bounded question of whether the history is too long
-- by walking every event the resource has, on exactly the request the bound
-- exists to keep cheap, and this table has no ceiling on how many that is. The
-- inner LIMIT is what stops the walk at the only rows the decision needs.
-- name: CountEventsForResource :one
SELECT count(*)
FROM (
    SELECT 1
    FROM events
    WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3
      AND (sqlc.narg('scope_clouds')::text[] IS NULL
           OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                             unnest(sqlc.narg('scope_projects')::text[])))
    LIMIT sqlc.arg('probe_limit')
) probe;

-- name: ListResourceKeys :many
SELECT DISTINCT cloud, resource_type, resource_id
FROM events
WHERE (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
  AND (sqlc.narg('resource_type')::text IS NULL OR resource_type = sqlc.narg('resource_type'))
ORDER BY cloud, resource_type, resource_id;

-- The keys of the projection rows that do not say since when their state
-- holds, a page at a time from after the cursor. The background pass of
-- projection.FillStateSince replays them; the cursor is what ends a pass over
-- rows that stay NULL because their history is gone, refused or fails to
-- replay. Every bound is cast, for the reason the events cursor below names.
-- name: ListResourceKeysWithoutStateSince :many
SELECT cloud, resource_type, resource_id
FROM current_resources
WHERE state_since IS NULL
  AND (sqlc.narg('cursor_cloud')::text IS NULL
       OR (cloud, resource_type, resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                 sqlc.narg('cursor_resource_type')::text,
                                                 sqlc.narg('cursor_resource_id')::text))
ORDER BY cloud, resource_type, resource_id
LIMIT sqlc.arg('page_size');

-- How many projection rows a pass of projection.FillStateSince left without a
-- state_since.
-- name: CountResourcesWithoutStateSince :one
SELECT count(*) FROM current_resources WHERE state_since IS NULL;

-- name: LockResource :exec
SELECT pg_advisory_xact_lock(hashtextextended($1::text || ':' || $2::text || ':' || $3::text, 0));

-- name: ListEvents :many
SELECT event_id, timestamp, received_at, event_type, platform, cloud,
       resource_type, resource_id, project_id, source, payload
FROM events
WHERE (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
  AND (sqlc.narg('platform')::text IS NULL OR platform = sqlc.narg('platform'))
  AND (sqlc.narg('project_id')::text IS NULL OR project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('resource_type')::text IS NULL OR resource_type = sqlc.narg('resource_type'))
  AND (sqlc.narg('event_type')::text IS NULL OR event_type = sqlc.narg('event_type'))
  AND (sqlc.narg('source')::text IS NULL OR source = sqlc.narg('source'))
  AND (sqlc.narg('from_ts')::timestamptz IS NULL OR timestamp >= sqlc.narg('from_ts'))
  AND (sqlc.narg('to_ts')::timestamptz IS NULL OR timestamp < sqlc.narg('to_ts'))
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
  -- Both bounds are cast: inside a row comparison sqlc reads the type of the
  -- second placeholder off the first one, which would make the event id a
  -- timestamp in the generated parameters.
  AND (sqlc.narg('cursor_ts')::timestamptz IS NULL
       OR (timestamp, event_id) > (sqlc.narg('cursor_ts')::timestamptz,
                                   sqlc.narg('cursor_event_id')::text))
ORDER BY timestamp, event_id
LIMIT sqlc.arg('page_size');

-- name: ListCurrentResources :many
SELECT cloud, platform, resource_type, resource_id, project_id, state, size,
       created_at, deleted_at, last_event_type, last_event_at, last_payload,
       first_event_at, state_since, application
FROM current_resources
WHERE (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
  AND (sqlc.narg('platform')::text IS NULL OR platform = sqlc.narg('platform'))
  AND (sqlc.narg('project_id')::text IS NULL OR project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('resource_type')::text IS NULL OR resource_type = sqlc.narg('resource_type'))
  AND (sqlc.narg('state')::text IS NULL OR state = sqlc.narg('state'))
  -- The status filter of the API, as the one boolean the two halves of the
  -- fleet differ in: true serves the deleted rows, false the ones that live,
  -- and NULL both.
  AND (sqlc.narg('deleted')::boolean IS NULL OR (state = 'deleted') = sqlc.narg('deleted'))
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
  -- Every bound is cast: inside a row comparison sqlc reads the type of the
  -- later placeholders off the first one, which is why the events cursor above
  -- casts both of its bounds too.
  AND (sqlc.narg('cursor_cloud')::text IS NULL
       OR (cloud, resource_type, resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                 sqlc.narg('cursor_resource_type')::text,
                                                 sqlc.narg('cursor_resource_id')::text))
ORDER BY cloud, resource_type, resource_id
LIMIT sqlc.arg('page_size');

-- name: ListRejectedEvents :many
SELECT id, received_at, reason, raw
FROM rejected_events
WHERE (sqlc.narg('from_ts')::timestamptz IS NULL OR received_at >= sqlc.narg('from_ts'))
  AND (sqlc.narg('to_ts')::timestamptz IS NULL OR received_at < sqlc.narg('to_ts'))
  -- Both bounds are cast, for the reason the events cursor above names.
  AND (sqlc.narg('cursor_ts')::timestamptz IS NULL
       OR (received_at, id) > (sqlc.narg('cursor_ts')::timestamptz, sqlc.narg('cursor_id')::uuid))
ORDER BY received_at, id
LIMIT sqlc.arg('page_size');

-- The volumes nobody uses, a page at a time: the rows of one platform and
-- resource type whose state is neither the attached one nor deleted and has
-- held since unattached_before or earlier. A NULL state_since fails the bound,
-- so a row the background pass has not filled is left out. The three names come
-- from internal/reporting/unattached, the one place that knows them.
-- The resource type is fixed, so ordering by the primary key orders the page by
-- cloud and resource id, and the cursor compares all three key columns: only a
-- row comparison over consecutive columns of an index is a bound of its scan,
-- and this one starts a page at the cursor rather than at the cloud's first row.
-- Every cursor bound is cast, for the reason the events cursor above names.
-- name: ListUnattachedVolumes :many
SELECT cloud, project_id, resource_id, state, size, state_since
FROM current_resources
WHERE platform = sqlc.arg('platform')
  AND resource_type = sqlc.arg('resource_type')
  AND state <> sqlc.arg('attached_state')
  AND state <> 'deleted'
  AND state_since <= sqlc.arg('unattached_before')::timestamptz
  AND (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
  AND (sqlc.narg('project_id')::text IS NULL OR project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('cursor_cloud')::text IS NULL
       OR (cloud, resource_type, resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                 sqlc.arg('resource_type')::text,
                                                 sqlc.narg('cursor_resource_id')::text))
ORDER BY cloud, resource_type, resource_id
LIMIT sqlc.arg('page_size');

-- The read path of one projection row. It is GetCurrentResourceForUpdate
-- without the row lock: a read must not make a writer wait on it.
-- name: GetCurrentResource :one
SELECT cloud, platform, resource_type, resource_id, project_id, state, size,
       created_at, deleted_at, last_event_type, last_event_at, last_payload,
       first_event_at, state_since, application
FROM current_resources
WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3;

-- The descriptions of the images an image report names, out of the image rows
-- the projection holds for one cloud as they stand now. A deleted image keeps
-- its row and the size it last had, so an image an instance ran before it was
-- deleted is still described.
-- name: ListImageDescriptions :many
SELECT resource_id, size
FROM current_resources
WHERE cloud = $1 AND resource_type = sqlc.arg('resource_type')
  AND resource_id = ANY(sqlc.arg('image_ids')::text[]);

-- name: InsertProject :one
INSERT INTO projects (platform, cloud, external_id, name, metadata)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, platform, cloud, external_id, name, metadata, created_at;

-- name: GetProject :one
SELECT id, platform, cloud, external_id, name, metadata, created_at
FROM projects
WHERE id = $1;

-- The batch form of the read above, for the callers that resolve a whole set of
-- ids at once. GetProjectRefsByIDs is the same read narrowed to the two columns
-- an event needs.
-- name: GetProjectsByIDs :many
SELECT id, platform, cloud, external_id, name, metadata, created_at
FROM projects
WHERE id = ANY($1::uuid[]);

-- name: ListProjects :many
SELECT id, platform, cloud, external_id, name, metadata, created_at
FROM projects
WHERE (sqlc.narg('platform')::text IS NULL OR platform = sqlc.narg('platform'))
  AND (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
  AND (sqlc.narg('external_id')::text IS NULL
       OR external_id = sqlc.narg('external_id'))
  -- Both bounds are cast, for the reason the events cursor above names.
  AND (sqlc.narg('cursor_cloud')::text IS NULL
       OR (cloud, external_id) > (sqlc.narg('cursor_cloud')::text,
                                  sqlc.narg('cursor_external_id')::text))
ORDER BY cloud, external_id
LIMIT sqlc.arg('page_size');

-- A NULL parameter leaves the column as it stands, so a request that carries
-- one field updates that field alone.
-- name: UpdateProject :one
UPDATE projects
SET name = COALESCE(sqlc.narg('name'), name),
    metadata = COALESCE(sqlc.narg('metadata'), metadata)
WHERE id = $1
RETURNING id, platform, cloud, external_id, name, metadata, created_at;

-- name: GetProjectByKey :one
SELECT id, platform, cloud, external_id, name, metadata, created_at
FROM projects
WHERE cloud = $1 AND external_id = $2;

-- name: ListProjectsOfCloud :many
SELECT id, platform, cloud, external_id, name, metadata, created_at
FROM projects
WHERE cloud = $1
ORDER BY external_id;

-- Serializes the refreshes of one cloud's registry rows, so a sync and a
-- notification never insert the same pair at once.
-- name: LockProjectRefresh :exec
SELECT pg_advisory_xact_lock(hashtextextended('projects:refresh:' || $1::text, 0));

-- A NULL valid_from means the relation starts when it is written, which is what
-- a request that names no start asks for.
-- name: InsertProjectRelation :one
INSERT INTO project_relations (source_id, target_id, relation_type, metadata,
                               valid_from)
VALUES ($1, $2, $3, $4, COALESCE(sqlc.narg('valid_from')::timestamptz, now()))
RETURNING id, source_id, target_id, relation_type, metadata, valid_from,
          valid_to, created_at;

-- The source project is part of every single-relation key: a relation is
-- addressed under the project it leaves, and an id that belongs to another
-- project reads as absent rather than as someone else's row.
-- name: GetProjectRelation :one
SELECT id, source_id, target_id, relation_type, metadata, valid_from, valid_to,
       created_at
FROM project_relations
WHERE id = $1 AND source_id = $2;

-- The relations of one project as they stood at one instant. The two direction
-- flags are what the direction filter of the API comes down to: a relation
-- counts when it leaves the project and outgoing is set, or reaches it and
-- incoming is.
-- name: ListProjectRelations :many
SELECT id, source_id, target_id, relation_type, metadata, valid_from, valid_to,
       created_at
FROM project_relations
WHERE ((sqlc.arg('outgoing')::boolean AND source_id = sqlc.arg('project_id'))
       OR (sqlc.arg('incoming')::boolean AND target_id = sqlc.arg('project_id')))
  AND valid_from <= sqlc.arg('at')
  AND (valid_to IS NULL OR valid_to > sqlc.arg('at'))
  AND (sqlc.narg('relation_type')::text IS NULL
       OR relation_type = sqlc.narg('relation_type'))
ORDER BY created_at, id;

-- The projects that were the source of one relation type to a project at any
-- instant of the half-open window [from_ts, to_ts): the members of a
-- meta-project over a window. A membership that ended at from_ts or began at
-- to_ts did not overlap it. A project that was a member twice inside the window
-- is one member.
-- name: ListMemberProjectsInWindow :many
SELECT DISTINCT p.id, p.cloud, p.external_id
FROM project_relations r
JOIN projects p ON p.id = r.source_id
WHERE r.target_id = sqlc.arg('target_id')
  AND r.relation_type = sqlc.arg('relation_type')
  AND r.valid_from < sqlc.arg('to_ts')
  AND (r.valid_to IS NULL OR r.valid_to > sqlc.arg('from_ts'))
ORDER BY p.cloud, p.external_id;

-- The project registry, read whole and unpaged, as the engine's ListProjects
-- in internal/engine/source/queries.sql reads it: a rollup of a run names its
-- groups and their members by these rows.
-- name: ListRegistryProjects :many
SELECT id, platform, cloud, external_id
FROM projects
ORDER BY id;

-- The relations of one type whose validity overlaps the half-open period
-- [period_from, period_to), with the predicates of the engine's
-- ListRelationsOverlapping in internal/engine/source/queries.sql, which is what
-- a rollup of a run sums under.
-- name: ListRelationsOverlapping :many
SELECT id, source_id, target_id, relation_type, valid_from, valid_to
FROM project_relations
WHERE relation_type = sqlc.arg('relation_type')
  AND valid_from < sqlc.arg('period_to')::timestamptz
  AND (valid_to IS NULL OR valid_to > sqlc.arg('period_from')::timestamptz)
ORDER BY id;

-- name: UpdateProjectRelation :one
UPDATE project_relations
SET metadata = COALESCE(sqlc.narg('metadata'), metadata),
    valid_to = COALESCE(sqlc.narg('valid_to'), valid_to)
WHERE id = $1 AND source_id = $2
RETURNING id, source_id, target_id, relation_type, metadata, valid_from,
          valid_to, created_at;

-- A relation is closed rather than deleted, so that a read at an earlier
-- instant still finds it. The row count tells the close apart from the relation
-- that was closed already, which no longer matches.
-- name: CloseProjectRelation :execrows
UPDATE project_relations
SET valid_to = now()
WHERE id = $1 AND source_id = $2 AND valid_to IS NULL;

-- The relations of a whole set of projects at one instant, for the callers that
-- walk the graph rather than serve one project's list.
-- name: ListRelationsValidAt :many
SELECT id, source_id, target_id, relation_type, metadata, valid_from, valid_to,
       created_at
FROM project_relations
WHERE source_id = ANY(sqlc.arg('source_ids')::uuid[])
  AND valid_from <= sqlc.arg('at')
  AND (valid_to IS NULL OR valid_to > sqlc.arg('at'))
  AND (sqlc.narg('relation_type')::text IS NULL
       OR relation_type = sqlc.narg('relation_type'))
ORDER BY source_id, created_at, id;

-- The walk the cycle check runs, which asks about the graph as it is rather
-- than as it stood at some instant: only the open relations of the attributing
-- types can carry cost, so only they can close a cycle that matters.
-- name: ListActiveAttributingRelations :many
SELECT id, source_id, target_id, relation_type, metadata, valid_from, valid_to,
       created_at
FROM project_relations
WHERE source_id = ANY(sqlc.arg('source_ids')::uuid[])
  AND valid_to IS NULL
  AND relation_type = ANY(sqlc.arg('relation_types')::text[])
ORDER BY source_id, created_at, id;

-- Serializes the creation of attributing relations, so that two racing inserts
-- cannot each pass the cycle walk and leave a cycle behind.
-- name: LockAttributingRelations :exec
SELECT pg_advisory_xact_lock(hashtextextended('project_relations:attributing', 0));

-- The run row is written before the adapter is called, so that a run in flight
-- can be seen while it works: status defaults to 'running' in the schema, and
-- the row is left at that value until the run finishes.
--
-- started_at is stated by a run that was told which instant it is at, and left
-- to now() otherwise. The told instant has to reach the column because it is
-- the bound the next run of this cloud starts from: a told run whose row said
-- now() would open the next window at the wall clock instead of at the instant
-- the run reconciled.
-- name: InsertSyncRun :one
INSERT INTO sync_runs (cloud, started_at)
VALUES ($1, COALESCE(sqlc.narg(started_at)::TIMESTAMPTZ, now()))
RETURNING id;

-- name: CompleteSyncRun :exec
UPDATE sync_runs
SET status = $2, stats = $3, completed_at = now()
WHERE id = $1;

-- Reads a finished run back, for the tests that compare the stored row against
-- the response the sync returned.
-- name: GetSyncRun :one
SELECT id, cloud, started_at, completed_at, status, stats
FROM sync_runs
WHERE id = $1;

-- Where an incremental sync starts. The bound is the previous run's started_at
-- rather than its completed_at, so that the window overlaps that run and a
-- change made while it was working cannot fall between the two.
-- name: GetLastCompletedSyncStartedAt :one
SELECT started_at
FROM sync_runs
WHERE cloud = $1 AND status = 'completed'
ORDER BY started_at DESC
LIMIT 1;

-- The stored side of the reconciliation diff, in the seven columns the diff
-- reads. Deleted resources are part of the answer: one the adapter reports
-- again has come back, and telling that apart from a first sighting needs the
-- row. last_event_at is what a correction has to be dated past to reach the
-- row at all: one the fold orders before it replays the history instead.
-- name: ListCurrentResourcesByCloud :many
SELECT resource_type, resource_id, project_id, state, size, application, last_event_at
FROM current_resources
WHERE cloud = $1;

-- Keeps two syncs of one cloud from running at once. The lock is held for the
-- session rather than for the transaction, as LockResource is, because a run
-- spans several transactions.
-- name: TrySyncLock :one
SELECT pg_try_advisory_lock(hashtextextended('sync:' || $1::text, 0));

-- name: UnlockSync :exec
SELECT pg_advisory_unlock(hashtextextended('sync:' || $1::text, 0));

-- The size names of one cloud. A sync replaces them whole, the delete and the
-- inserts in one transaction, so the ingest pipeline reads either the list of
-- the last run or the one before it and never a mix of the two.
-- name: DeleteSizeNames :exec
DELETE FROM size_names WHERE cloud = $1;

-- name: InsertSizeName :exec
INSERT INTO size_names (cloud, resource_type, member, value, name)
VALUES ($1, $2, $3, $4, $5);

-- What the ingest pipeline resolves an event's size against: every name stored
-- for its cloud and resource type.
-- name: ListSizeNames :many
SELECT member, value, name
FROM size_names
WHERE cloud = $1 AND resource_type = $2
ORDER BY member, value;

-- The type rules of one cloud. A sync replaces them, the delete and the inserts
-- in one transaction, for the reason DeleteSizeNames gives. The rules that lead
-- to a type the run did not read to its end stay.
-- name: DeleteTypeRules :exec
DELETE FROM type_rules
WHERE cloud = @cloud AND becomes <> ALL(@unread::text[]);

-- The same for a run that found no rule at all. A rule stays as well while a
-- resource is live under the type it leads to: with the last rule gone, the
-- ingest pipeline would no longer send that resource's events after it.
-- name: DeleteUnheldTypeRules :exec
DELETE FROM type_rules r
WHERE r.cloud = @cloud AND r.becomes <> ALL(@unread::text[])
  AND NOT EXISTS (
    SELECT 1
    FROM current_resources c
    WHERE c.cloud = r.cloud AND c.resource_type = r.becomes AND c.state <> 'deleted');

-- name: InsertTypeRule :exec
INSERT INTO type_rules (cloud, resource_type, member, value, becomes)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (cloud, resource_type, member, value) DO UPDATE SET becomes = EXCLUDED.becomes;

-- What the ingest pipeline re-types a collector's event by: every rule stored
-- for its cloud and the resource type it arrived under. The order decides which
-- rule an event that matches two of them takes.
-- name: ListTypeRules :many
SELECT member, value, becomes
FROM type_rules
WHERE cloud = $1 AND resource_type = $2
ORDER BY member, value;

-- What the ingest pipeline places a collector's event by: the rows the given
-- resource ids hold under the given resource types, deleted ones included. The
-- primary key of current_resources leads with the cloud and the resource type, so
-- a lookup reads at most one row per id and type.
-- name: ListResourceLives :many
SELECT resource_id, resource_type, state, created_at, deleted_at
FROM current_resources
WHERE cloud = @cloud
  AND resource_type = ANY(@resource_types::text[])
  AND resource_id = ANY(@resource_ids::text[])
ORDER BY resource_id, resource_type;

-- Keeps the type rules of one cloud and the types its resources live under as
-- they are until the transaction ends. An ingest batch takes it before it reads
-- them, and shares it with every other batch.
-- name: LockTypeMovesShared :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('type_moves:' || $1::text, 0));

-- The other side of LockTypeMovesShared: a sync takes it before it moves a
-- resource between two types or deletes the last rules. It waits for the ingest
-- batches in flight and holds back the ones behind it.
-- name: LockTypeMoves :exec
SELECT pg_advisory_xact_lock(hashtextextended('type_moves:' || $1::text, 0));

-- The fleet the projection holds, grouped the way tally_current_resources is
-- labeled. The gauge is derived from this count rather than from the events as
-- they are folded, so it cannot drift from the rows the API serves. Deleted
-- resources keep their row and are counted under state 'deleted'.
-- name: CountCurrentResources :many
SELECT platform, cloud, resource_type, state, COUNT(*) AS resources
FROM current_resources
GROUP BY platform, cloud, resource_type, state;

-- The projection counted along the five dimensions of the resource statistics
-- that idx_current_resources_stats holds. The route takes any combination of
-- them, which would be one static query each. A coarser grouping is the sum of
-- these rows over the dimensions it drops, so this one query answers every
-- combination and the handler adds the rows up in Go. A grouping by application
-- is the one it does not answer; the query below does.
--
-- The status filter and the scope pair are the ones ListCurrentResources runs,
-- so the counts cover the rows the list serves and nothing else.
--
-- row_cap bounds what one request materializes. Four of the five dimensions are
-- low-cardinality, but project_id is one value per tenant, so the row set grows
-- with the fleet's tenants rather than with the shapes it shows, and the answer
-- is not paginated.
-- name: CountCurrentResourcesGrouped :many
SELECT cloud, platform, resource_type, state, project_id, count(*) AS resources
FROM current_resources
WHERE (sqlc.narg('deleted')::boolean IS NULL OR (state = 'deleted') = sqlc.narg('deleted'))
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
GROUP BY cloud, platform, resource_type, state, project_id
LIMIT sqlc.arg('row_cap');

-- The count above along a sixth dimension, the application. It runs only for a
-- request that names application: the column is in no index, so this reads the
-- table where the query above reads idx_current_resources_stats, and a tenant
-- chooses the values, so it can return many more rows than a grouping without
-- the application. The filter, the scope and the cap are the same.
-- name: CountCurrentResourcesGroupedByApplication :many
SELECT cloud, platform, resource_type, state, project_id, application, count(*) AS resources
FROM current_resources
WHERE (sqlc.narg('deleted')::boolean IS NULL OR (state = 'deleted') = sqlc.narg('deleted'))
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
GROUP BY cloud, platform, resource_type, state, project_id, application
LIMIT sqlc.arg('row_cap');

-- The event statistics route, as one row per bucket and group. The window is
-- required and half-open, which is what keeps the read on the time dimension the
-- hypertable is chunked by: a query without both bounds has every chunk there is
-- to walk.
--
-- Both casts are there for sqlc rather than for Postgres. time_bucket is not in
-- its catalog, so without ::timestamptz the bucket column comes out as an
-- interface{} in the generated row; and the width reaches interval through text
-- because a placeholder cast straight to interval generates a pgtype.Interval,
-- where the width the route carries is a string.
--
-- row_cap bounds what one request materializes: the number of buckets grows with
-- the window divided by the width, and each bucket carries a row per cloud,
-- event type and source seen in it.
-- name: CountEventBuckets :many
SELECT time_bucket((sqlc.arg('bucket_width')::text)::interval, timestamp)::timestamptz AS bucket,
       cloud, event_type, source, count(*) AS events
FROM events
WHERE timestamp >= sqlc.arg('from_ts')::timestamptz
  AND timestamp < sqlc.arg('to_ts')::timestamptz
  AND (sqlc.narg('scope_clouds')::text[] IS NULL
       OR (cloud, project_id) IN (SELECT unnest(sqlc.narg('scope_clouds')::text[]),
                                         unnest(sqlc.narg('scope_projects')::text[])))
GROUP BY 1, 2, 3, 4
ORDER BY 1, 2, 3, 4
LIMIT sqlc.arg('row_cap');

-- How many events one project summary folds, counted no further than
-- probe_limit. The summary asks this before it runs the read below, and it
-- counts that read's own row set rather than a narrower one: a project's own
-- events say nothing about how long the histories they pull in are, because a
-- resource it holds a single event of carries the events of every project it was
-- transferred between. Counting the project's events alone would therefore bound
-- nothing about the read, which materializes and sorts the joined set whole
-- before the caller sees the first row. The inner LIMIT is what stops the walk
-- at the rows the decision needs, and the answer saturates there rather than
-- reporting how long the set is.
-- name: CountProjectFoldEvents :one
SELECT count(*)
FROM (
    SELECT 1
    FROM events e
    JOIN (
        SELECT DISTINCT own.resource_type, own.resource_id
        FROM events own
        WHERE own.cloud = $1 AND own.project_id = $2
          AND own.timestamp < sqlc.arg('to_ts')::timestamptz
    ) touched ON touched.resource_type = e.resource_type
             AND touched.resource_id = e.resource_id
    WHERE e.cloud = $1 AND e.timestamp < sqlc.arg('to_ts')::timestamptz
    LIMIT sqlc.arg('probe_limit')
) probe;

-- The events one project summary folds: for every resource the project holds an
-- event of, that resource's whole history up to an instant, ordered the way the
-- per-resource history read orders.
--
-- The set is taken per resource rather than per event because a project's own
-- events do not say when a resource left it. An ownership transfer writes the
-- new project onto the event that moves the resource, so a slice narrowed to
-- project_id ends at the last event before the transfer and folds into an
-- interval that never closes, which the summary would then accrue up to the
-- instant of the request while the new owner accrues the same resource from the
-- transfer on. Reading each resource whole puts the transfer inside the fold,
-- where the project every interval carries is what says whose it is. The read
-- narrows on (cloud, resource_type, resource_id), which is what
-- idx_events_resource leads with and whose first two columns are what the
-- hypertable segments its compressed chunks by.
--
-- No payload is read. The fold takes state, size and application out of it only
-- to split a run of intervals where one of them changed, and the pieces of a
-- split run add up to the run itself, so no number this summary reports depends
-- on them. They are what this read would cost: the column is JSONB the schema
-- puts no bound on, and every row of it would be unmarshalled into a map.
--
-- Only the upper bound of the window filters the read. The events before it are
-- what says which resources the project was already running when the window
-- opened, and the fold clips its intervals to the window itself. An event at or
-- after the bound cannot change anything inside [from, to), so that is the one
-- end the read can drop.
-- name: ListProjectFoldEvents :many
SELECT e.event_id, e.timestamp, e.received_at, e.event_type, e.platform, e.cloud,
       e.resource_type, e.resource_id, e.project_id, e.source
FROM events e
JOIN (
    SELECT DISTINCT own.resource_type, own.resource_id
    FROM events own
    WHERE own.cloud = $1 AND own.project_id = $2
      AND own.timestamp < sqlc.arg('to_ts')::timestamptz
) touched ON touched.resource_type = e.resource_type
         AND touched.resource_id = e.resource_id
WHERE e.cloud = $1 AND e.timestamp < sqlc.arg('to_ts')::timestamptz
ORDER BY e.timestamp, e.received_at, e.event_id
LIMIT sqlc.arg('page_size');

-- How many instance events one image report folds, counted no further than
-- probe_limit. It is CountProjectFoldEvents over every owner of the report at
-- once and narrowed to the instances, and it counts the read below for the
-- reason that one counts its own. The owners are the (cloud, project_id) pairs
-- the two arrays hold at one index each, and an instance that more than one of
-- them holds events of, one moved between two members of a meta-project, is
-- counted once.
-- name: CountOwnersInstanceFoldEvents :one
SELECT count(*)
FROM (
    SELECT 1
    FROM events e
    JOIN (
        SELECT DISTINCT own.cloud, own.resource_id
        FROM events own
        WHERE (own.cloud, own.project_id) IN (SELECT unnest(sqlc.arg('clouds')::text[]),
                                                     unnest(sqlc.arg('project_ids')::text[]))
          AND own.resource_type = 'instance'
          AND own.timestamp < sqlc.arg('to_ts')::timestamptz
    ) touched ON touched.cloud = e.cloud
             AND touched.resource_id = e.resource_id
    WHERE e.resource_type = 'instance'
      AND e.timestamp < sqlc.arg('to_ts')::timestamptz
    LIMIT sqlc.arg('probe_limit')
) probe;

-- The instance events one image report folds: ListProjectFoldEvents over every
-- owner of the report at once, the way the count above reads them, with the
-- state and three members of the size of each payload. The report reads the
-- image and the dimensions off the size, and whether a run accrued hours off
-- the state, so it cannot do without them the way the summary does. The rest of
-- the size and the application are left in the database: the fold splits an
-- interval on any member that changes, and an interval split on a member the
-- report does not read adds up to the same hours. A size that is not an object
-- is passed on whole, so decoding it fails as it would have, and an absent one
-- stays absent: jsonb_build_object carries a null for a member the event lacks
-- and is never SQL NULL itself.
-- name: ListOwnersInstanceFoldEvents :many
SELECT e.event_id, e.timestamp, e.received_at, e.event_type, e.platform, e.cloud,
       e.resource_type, e.resource_id, e.project_id, e.source,
       jsonb_build_object(
           'state', e.payload->'state',
           'size', CASE WHEN jsonb_typeof(e.payload->'size') = 'object'
                        THEN jsonb_strip_nulls(jsonb_build_object(
                                 'image_id', e.payload->'size'->'image_id',
                                 'vcpus', e.payload->'size'->'vcpus',
                                 'ram_gb', e.payload->'size'->'ram_gb'))
                        ELSE e.payload->'size' END
       ) AS fold_payload
FROM events e
JOIN (
    SELECT DISTINCT own.cloud, own.resource_id
    FROM events own
    WHERE (own.cloud, own.project_id) IN (SELECT unnest(sqlc.arg('clouds')::text[]),
                                                 unnest(sqlc.arg('project_ids')::text[]))
      AND own.resource_type = 'instance'
      AND own.timestamp < sqlc.arg('to_ts')::timestamptz
) touched ON touched.cloud = e.cloud
         AND touched.resource_id = e.resource_id
WHERE e.resource_type = 'instance'
  AND e.timestamp < sqlc.arg('to_ts')::timestamptz
ORDER BY e.timestamp, e.received_at, e.event_id
LIMIT sqlc.arg('page_size');

-- What the project summary calls active now: per resource type, the resources
-- the projection holds for the project as it stands. It counts the present
-- rather than the window, so a resource that was transferred away counts for its
-- new owner and never here, whatever the window saw it do under this project. A
-- deleted resource keeps its projection row, so it is excluded by its state
-- rather than by its absence.
-- name: CountProjectResourcesByType :many
SELECT resource_type, count(*) AS resources
FROM current_resources
WHERE cloud = $1 AND project_id = $2 AND state <> 'deleted'
GROUP BY resource_type;

-- The projects whose metadata carries the cost_alerts member, which the cost
-- gauges read their budgets and anomaly factors from. No index serves the
-- operator; the registry is small, and the read runs once per refresh.
-- name: ListProjectsWithCostAlerts :many
SELECT id, platform, cloud, external_id, metadata
FROM projects
WHERE metadata ? 'cost_alerts'
ORDER BY cloud, external_id;

-- The members of a set of virtual projects at one instant: the sources of the
-- member_of and managed_by relations that point at them and are valid then.
-- idx_relations_target serves the read. A project related twice to one target
-- is one member.
-- name: ListMembersOfTargetsValidAt :many
SELECT DISTINCT r.target_id, p.cloud, p.external_id
FROM project_relations r
JOIN projects p ON p.id = r.source_id
WHERE r.target_id = ANY(sqlc.arg('target_ids')::uuid[])
  AND r.relation_type IN ('member_of', 'managed_by')
  AND r.valid_from <= sqlc.arg('at')
  AND (r.valid_to IS NULL OR r.valid_to > sqlc.arg('at'))
ORDER BY r.target_id, p.cloud, p.external_id;

-- The clouds that hold a resource of one platform and type, deleted ones
-- included, each with the first event of any of them: the clouds the instance
-- measurement passes over, and where the history of each begins.
-- name: ListCloudsWithResources :many
SELECT cloud, min(first_event_at)::timestamptz AS first_event_at
FROM current_resources
WHERE platform = sqlc.arg('platform') AND resource_type = sqlc.arg('resource_type')
GROUP BY cloud
ORDER BY cloud;

-- The resources of one cloud and type that were alive at some instant of
-- [from_ts, to_ts), a page at a time from after the cursor. first_event_at
-- stands in for the creation, which a history that starts mid-life does not
-- carry.
-- name: ListResourcesAliveIn :many
SELECT resource_id
FROM current_resources
WHERE cloud = sqlc.arg('cloud')
  AND platform = sqlc.arg('platform')
  AND resource_type = sqlc.arg('resource_type')
  AND first_event_at < sqlc.arg('to_ts')::timestamptz
  AND (deleted_at IS NULL OR deleted_at > sqlc.arg('from_ts')::timestamptz)
  AND (sqlc.narg('cursor_resource_id')::text IS NULL OR resource_id > sqlc.narg('cursor_resource_id')::text)
ORDER BY resource_id
LIMIT sqlc.arg('page_size');

-- The days of [from_day, to_day) to measure for one cloud: the ones that are not
-- recorded, and the ones recorded while the projection held fewer instances that
-- began before the end of the day than it holds now. replace names every day.
--
-- known_instances is that number as it is now. The caller reads it ahead of the
-- histories and stores it with the day, so an instance booked between the two is
-- measured once more and never missed. A projection row is not removed and its
-- first_event_at only moves back, so the number does not fall.
-- name: ListInstanceUsageDueDays :many
WITH begun AS (
    SELECT greatest((first_event_at AT TIME ZONE 'UTC')::date, sqlc.arg('from_day')::date) AS day,
           count(*) AS instances
    FROM current_resources
    WHERE cloud = sqlc.arg('cloud')
      AND platform = sqlc.arg('platform')
      AND resource_type = sqlc.arg('resource_type')
    GROUP BY 1
), known AS (
    SELECT d.day, sum(coalesce(b.instances, 0)) OVER (ORDER BY d.day) AS instances
    FROM (SELECT sqlc.arg('from_day')::date + n AS day
          FROM generate_series(0, sqlc.arg('to_day')::date - sqlc.arg('from_day')::date - 1) n) d
    LEFT JOIN begun b ON b.day = d.day
)
SELECT k.day::date AS day, k.instances::int AS known_instances
FROM known k
LEFT JOIN instance_usage_measured_days m ON m.cloud = sqlc.arg('cloud') AND m.day = k.day
WHERE sqlc.arg('replace')::bool OR m.day IS NULL OR m.known_instances < k.instances
ORDER BY k.day;

-- Records that a day of a cloud is measured, with the load thresholds its time
-- above them was counted under, or NULL for a day not counted. The row count
-- is 0 for a day that is recorded already, which tells the caller to write no
-- rows: of two processes that measured one day, the second waits here for the
-- first to commit.
-- name: InsertInstanceUsageMeasuredDay :execrows
INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances, load_cpu_percent, load_memory_percent)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (cloud, day) DO NOTHING;

-- Forgets one measured day, and with it the rows of its instances: any day with
-- replace, and without it one that was recorded with fewer known instances. Of
-- two processes that measured such a day again, the second finds it recorded
-- with as many and deletes nothing.
-- name: DeleteInstanceUsageMeasuredDay :exec
DELETE FROM instance_usage_measured_days
WHERE cloud = sqlc.arg('cloud') AND day = sqlc.arg('day')
  AND (sqlc.arg('replace')::bool OR known_instances < sqlc.arg('known_instances'));

-- Forgets a day that was recorded with fewer known instances and that a second
-- measurement leaves out: it has no row of the instances booked since, and the
-- report judges none without a row on a measured day. sampled says that the
-- metrics store holds samples of the day. Where it holds none, a day recorded
-- with samples is kept, because they cannot be read again.
-- name: DeleteInstanceUsageEarlyDay :exec
DELETE FROM instance_usage_measured_days m
WHERE m.cloud = sqlc.arg('cloud') AND m.day = sqlc.arg('day')
  AND m.known_instances < sqlc.arg('known_instances')
  AND (sqlc.arg('sampled')::bool
       OR NOT EXISTS (SELECT 1 FROM instance_usage_days d
                      WHERE d.cloud = m.cloud AND d.day = m.day AND d.measured_seconds > 0));

-- The rows of a measured day, over the COPY protocol.
-- name: InsertInstanceUsageDays :copyfrom
INSERT INTO instance_usage_days (
    cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
    reserved_vcpus, reserved_ram_gb, smallest_vcpus, smallest_ram_gb, used_vcpus, used_ram_gb,
    peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps, sent_bytes,
    cpu_seconds_above, memory_seconds_above, used_network_bps, used_disk_bps)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
        $19, $20, $21, $22);

-- Forgets the measured days of every cloud before one day, and with them the
-- rows of their instances.
-- name: DeleteInstanceUsageMeasuredDaysBefore :exec
DELETE FROM instance_usage_measured_days
WHERE day < sqlc.arg('before')::date;

-- The instances the usage report finds, a page at a time. The platform, the
-- resource type and the two states come from internal/reporting/instanceusage,
-- the one place that knows them, and the thresholds from the caller.
--
-- The window of a cloud ends with its newest measured day and reaches days days
-- back, and a cloud with fewer than half of them measured is left out. A
-- candidate is an instance that is active or shut off as it stands now and was
-- in one of the two states for every second of every measured day of the
-- window. An instance without a row on one of those days, because it was
-- created later, fails that count.
--
-- covered says that the CPU samples answer for the window: on every day the
-- instance was active they cover at least half of its active seconds and the
-- busiest hour is known, and its size carries a number of vCPUs. A size member
-- that is not a number reads as NULL. The shares are compared by multiplying,
-- so no comparison divides, and a NULL on either side is not below anything.
--
-- idle_cpu, spare_cpu and spare_ram say that the busiest hour stayed below the
-- idle and the two oversized percentages on every day with a value. A day is
-- held to the smallest size the instance had on it, or to the size of today
-- where that is smaller: an instance that was enlarged because it was full used
-- a small share of the size it has now, and nearly all of the size it had then.
-- A day whose events carried no size has no smallest one, and is held to the
-- size of today.
--
-- The first branch that holds names the finding, so an instance that is both
-- idle and oversized is listed once.
--
-- The day rows are read per candidate, each by its whole primary key. Joined to
-- all candidates at once, the planner reads every row of the cloud in the
-- window to find those of one project. The cursor is the row comparison
-- ListUnattachedVolumes explains. A NULL page_size reads all.
-- name: ListInstanceUsageFindings :many
WITH windows AS (
    SELECT n.cloud, n.newest - sqlc.arg('days')::int + 1 AS from_day, n.newest AS to_day,
           count(*) AS measured_days
    FROM (SELECT cloud, max(day) AS newest
          FROM instance_usage_measured_days
          WHERE sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud')
          GROUP BY cloud) n
    JOIN instance_usage_measured_days m
      ON m.cloud = n.cloud AND m.day > n.newest - sqlc.arg('days')::int AND m.day <= n.newest
    GROUP BY n.cloud, n.newest
    HAVING count(*) * 2 >= sqlc.arg('days')::int
), candidates AS (
    SELECT r.cloud, r.project_id, r.resource_id, r.state, r.size,
           (CASE WHEN jsonb_typeof(r.size->'vcpus') = 'number' THEN r.size->'vcpus' END)::numeric AS vcpus,
           (CASE WHEN jsonb_typeof(r.size->'ram_gb') = 'number' THEN r.size->'ram_gb' END)::numeric AS ram_gb,
           w.from_day, w.to_day, w.measured_days
    FROM windows w
    JOIN current_resources r ON r.cloud = w.cloud
    WHERE r.platform = sqlc.arg('platform')
      AND r.resource_type = sqlc.arg('resource_type')
      AND r.state IN (sqlc.arg('active_state'), sqlc.arg('shutoff_state'))
      AND (sqlc.narg('project_id')::text IS NULL OR r.project_id = sqlc.narg('project_id'))
      AND (sqlc.narg('cursor_cloud')::text IS NULL
           OR (r.cloud, r.resource_type, r.resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                           sqlc.arg('resource_type')::text,
                                                           sqlc.narg('cursor_resource_id')::text))
), usage AS (
    SELECT c.*, u.*
    FROM candidates c
    CROSS JOIN LATERAL (
        SELECT count(*) FILTER (WHERE d.active_seconds + d.shutoff_seconds = 86400) AS full_days,
               sum(d.active_seconds) AS active_seconds, sum(d.shutoff_seconds) AS shutoff_seconds,
               sum(d.used_vcpus) AS used_vcpus, count(d.used_vcpus) AS used_vcpus_days,
               sum(d.used_ram_gb) AS used_ram_gb, count(d.used_ram_gb) AS used_ram_gb_days,
               max(d.peak_vcpus) AS peak_vcpus, max(d.peak_ram_gb) AS peak_ram_gb,
               max(d.peak_network_bps) AS peak_network_bps, max(d.peak_disk_bps) AS peak_disk_bps,
               bool_and(d.peak_vcpus * 100 < sqlc.arg('idle_cpu_percent')::numeric
                                             * least(c.vcpus, d.smallest_vcpus)) AS idle_cpu,
               bool_and(d.peak_vcpus * 100 < sqlc.arg('oversized_cpu_percent')::numeric
                                             * least(c.vcpus, d.smallest_vcpus)) AS spare_cpu,
               bool_and(d.peak_ram_gb * 100 < sqlc.arg('oversized_memory_percent')::numeric
                                              * least(c.ram_gb, d.smallest_ram_gb)) AS spare_ram,
               c.vcpus IS NOT NULL
                   AND bool_and(d.active_seconds = 0
                                OR (d.measured_seconds * 2 >= d.active_seconds
                                    AND d.peak_vcpus IS NOT NULL)) AS covered,
               bool_and(d.active_seconds = 0 OR d.peak_ram_gb IS NOT NULL) AS memory_measured,
               bool_and(d.active_seconds = 0
                        OR (d.peak_network_bps IS NOT NULL AND d.peak_disk_bps IS NOT NULL)) AS io_measured
        FROM instance_usage_measured_days m
        JOIN instance_usage_days d
          ON d.cloud = m.cloud AND d.day = m.day AND d.resource_id = c.resource_id
        WHERE m.cloud = c.cloud AND m.day >= c.from_day AND m.day <= c.to_day
    ) u
    WHERE u.full_days = c.measured_days
), judged AS (
    SELECT u.*,
           CASE
               WHEN u.active_seconds = 0
                    OR (u.covered AND u.io_measured AND u.idle_cpu
                        AND u.peak_network_bps < sqlc.arg('idle_network_bps')::numeric
                        AND u.peak_disk_bps < sqlc.arg('idle_disk_bps')::numeric)
                   THEN 'idle'
               WHEN u.covered AND u.memory_measured AND u.ram_gb IS NOT NULL AND u.spare_cpu AND u.spare_ram
                   THEN 'oversized'
               WHEN NOT u.covered
                    OR (NOT u.io_measured AND u.idle_cpu)
                    OR ((NOT u.memory_measured OR u.ram_gb IS NULL) AND u.spare_cpu)
                   THEN 'unmeasured'
           END AS finding
    FROM usage u
)
SELECT cloud, project_id, resource_id, finding::text AS finding, state, size, vcpus, ram_gb,
       from_day::date AS from_day, to_day::date AS to_day, measured_days::int AS measured_days,
       active_seconds::bigint AS active_seconds, shutoff_seconds::bigint AS shutoff_seconds,
       used_vcpus::numeric AS used_vcpus, used_vcpus_days::bigint AS used_vcpus_days,
       used_ram_gb::numeric AS used_ram_gb, used_ram_gb_days::bigint AS used_ram_gb_days,
       peak_vcpus::numeric AS peak_vcpus, peak_ram_gb::numeric AS peak_ram_gb,
       peak_network_bps::numeric AS peak_network_bps, peak_disk_bps::numeric AS peak_disk_bps
FROM judged
WHERE finding = ANY(sqlc.arg('findings')::text[])
ORDER BY cloud, resource_id
LIMIT sqlc.narg('page_size')::int;

-- What the instances of one project reserved and used on each of the last days
-- days before and including the newest measured day of their cloud, oldest
-- first. A used sum adds the instances that have a value, and an instance that
-- misses one of the two is counted as unmeasured.
-- name: ListInstanceUsageTrend :many
SELECT d.day, count(*) AS instances,
       count(*) FILTER (WHERE d.used_vcpus IS NULL OR d.used_ram_gb IS NULL) AS unmeasured_instances,
       sum(d.reserved_vcpus)::numeric AS reserved_vcpus, coalesce(sum(d.used_vcpus), 0)::numeric AS used_vcpus,
       sum(d.reserved_ram_gb)::numeric AS reserved_ram_gb, coalesce(sum(d.used_ram_gb), 0)::numeric AS used_ram_gb
FROM instance_usage_days d
WHERE d.cloud = sqlc.arg('cloud')
  AND d.project_id = sqlc.arg('project_id')
  AND d.day > (SELECT max(m.day) FROM instance_usage_measured_days m
               WHERE m.cloud = sqlc.arg('cloud')) - sqlc.arg('days')::int
GROUP BY d.day
ORDER BY d.day;

-- The same sums of every project on the newest measured day of its cloud. A
-- cloud without an instance on that day has one row without a project.
-- name: ListInstanceUsageNewestDays :many
SELECT n.cloud, n.day::date AS day, d.project_id, count(d.resource_id) AS instances,
       count(d.resource_id) FILTER (WHERE d.used_vcpus IS NULL OR d.used_ram_gb IS NULL) AS unmeasured_instances,
       coalesce(sum(d.reserved_vcpus), 0)::numeric AS reserved_vcpus,
       coalesce(sum(d.used_vcpus), 0)::numeric AS used_vcpus,
       coalesce(sum(d.reserved_ram_gb), 0)::numeric AS reserved_ram_gb,
       coalesce(sum(d.used_ram_gb), 0)::numeric AS used_ram_gb
FROM (SELECT cloud, max(day) AS day FROM instance_usage_measured_days GROUP BY cloud) n
LEFT JOIN instance_usage_days d ON d.cloud = n.cloud AND d.day = n.day
GROUP BY n.cloud, n.day, d.project_id
ORDER BY n.cloud, d.project_id;

-- The instances the load report lists, a page at a time: the ones whose time
-- above the load thresholds adds up to more than min_seconds over the window.
-- The platform and the resource type come from
-- internal/reporting/instanceusage, and the thresholds and the duration from the
-- caller.
--
-- The window of a cloud ends with its newest measured day and reaches days days
-- back, as the one of ListInstanceUsageFindings. A counted day is a measured day
-- of the window whose two load thresholds equal the ones of the caller, so a day
-- measured under other thresholds, or without them, adds nothing. A cloud
-- without a counted day lists nothing. A candidate is an instance that is not
-- deleted, in any state.
--
-- The seconds above are summed over the counted days that hold a value, and are
-- NULL where none does, which is not above anything. The peaks are the busiest
-- hour over the counted days.
--
-- The day rows are read per candidate, each by its whole primary key, for the
-- reason ListInstanceUsageFindings gives. The cursor is the row comparison
-- ListUnattachedVolumes explains. A NULL page_size reads all.
-- name: ListInstanceLoad :many
WITH windows AS (
    SELECT n.cloud, n.newest - sqlc.arg('days')::int + 1 AS from_day, n.newest AS to_day,
           count(*) FILTER (WHERE m.load_cpu_percent = sqlc.arg('load_cpu_percent')::numeric
                              AND m.load_memory_percent = sqlc.arg('load_memory_percent')::numeric) AS counted_days
    FROM (SELECT cloud, max(day) AS newest
          FROM instance_usage_measured_days
          WHERE sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud')
          GROUP BY cloud) n
    JOIN instance_usage_measured_days m
      ON m.cloud = n.cloud AND m.day > n.newest - sqlc.arg('days')::int AND m.day <= n.newest
    GROUP BY n.cloud, n.newest
), candidates AS (
    SELECT r.cloud, r.project_id, r.resource_id, r.state, r.size,
           (CASE WHEN jsonb_typeof(r.size->'vcpus') = 'number' THEN r.size->'vcpus' END)::numeric AS vcpus,
           (CASE WHEN jsonb_typeof(r.size->'ram_gb') = 'number' THEN r.size->'ram_gb' END)::numeric AS ram_gb,
           w.from_day, w.to_day, w.counted_days
    FROM windows w
    JOIN current_resources r ON r.cloud = w.cloud
    WHERE w.counted_days > 0
      AND r.platform = sqlc.arg('platform')
      AND r.resource_type = sqlc.arg('resource_type')
      AND r.deleted_at IS NULL
      AND (sqlc.narg('project_id')::text IS NULL OR r.project_id = sqlc.narg('project_id'))
      AND (sqlc.narg('cursor_cloud')::text IS NULL
           OR (r.cloud, r.resource_type, r.resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                           sqlc.arg('resource_type')::text,
                                                           sqlc.narg('cursor_resource_id')::text))
), load AS (
    SELECT c.*, u.*
    FROM candidates c
    CROSS JOIN LATERAL (
        SELECT coalesce(sum(d.active_seconds), 0) AS active_seconds,
               sum(d.cpu_seconds_above) AS cpu_seconds_above,
               sum(d.memory_seconds_above) AS memory_seconds_above,
               max(d.peak_vcpus) AS peak_vcpus, max(d.peak_ram_gb) AS peak_ram_gb
        FROM instance_usage_measured_days m
        JOIN instance_usage_days d
          ON d.cloud = m.cloud AND d.day = m.day AND d.resource_id = c.resource_id
        WHERE m.cloud = c.cloud AND m.day >= c.from_day AND m.day <= c.to_day
          AND m.load_cpu_percent = sqlc.arg('load_cpu_percent')::numeric
          AND m.load_memory_percent = sqlc.arg('load_memory_percent')::numeric
    ) u
)
SELECT cloud, project_id, resource_id, state, size, vcpus, ram_gb,
       from_day::date AS from_day, to_day::date AS to_day, counted_days::int AS counted_days,
       active_seconds::bigint AS active_seconds,
       cpu_seconds_above::numeric AS cpu_seconds_above, memory_seconds_above::numeric AS memory_seconds_above,
       peak_vcpus::numeric AS peak_vcpus, peak_ram_gb::numeric AS peak_ram_gb
FROM load
WHERE cpu_seconds_above > sqlc.arg('min_seconds')::bigint
   OR memory_seconds_above > sqlc.arg('min_seconds')::bigint
ORDER BY cloud, resource_id
LIMIT sqlc.narg('page_size')::int;

-- The window of every cloud that has a measured day, as ListInstanceLoad sets
-- it, with the number of its counted days, 0 where no day was measured under
-- the thresholds of the caller.
-- name: ListInstanceLoadWindows :many
SELECT n.cloud, (n.newest - sqlc.arg('days')::int + 1)::date AS from_day, n.newest::date AS to_day,
       (count(*) FILTER (WHERE m.load_cpu_percent = sqlc.arg('load_cpu_percent')::numeric
                           AND m.load_memory_percent = sqlc.arg('load_memory_percent')::numeric))::int AS counted_days
FROM (SELECT cloud, max(day) AS newest FROM instance_usage_measured_days GROUP BY cloud) n
JOIN instance_usage_measured_days m
  ON m.cloud = n.cloud AND m.day > n.newest - sqlc.arg('days')::int AND m.day <= n.newest
GROUP BY n.cloud, n.newest
ORDER BY n.cloud;

-- The instances of one project ranked by the mean disk or network rate over
-- the window of its cloud, busiest first and then by resource id. Every
-- measured day of the window counts, whatever thresholds it carries. A mean is
-- over the days that hold a value, and an instance without such a day for the
-- rate it is ranked by is left out. The busiest hour of each rate stands beside
-- its mean. The day rows are read per candidate by the primary key.
-- name: ListInstanceLoadIO :many
WITH window_of AS (
    SELECT max(n.day) - sqlc.arg('days')::int + 1 AS from_day, max(n.day) AS to_day
    FROM instance_usage_measured_days n
    WHERE n.cloud = sqlc.arg('cloud')
), ranked AS (
    SELECT r.cloud, r.project_id, r.resource_id, r.state, r.size, w.from_day, w.to_day, u.*,
           CASE WHEN sqlc.arg('by')::text = 'network' THEN u.network_days ELSE u.disk_days END AS measured_days,
           CASE WHEN sqlc.arg('by')::text = 'network' THEN u.mean_network_bps ELSE u.mean_disk_bps END AS ranked_by
    FROM window_of w
    JOIN current_resources r ON r.cloud = sqlc.arg('cloud')
    CROSS JOIN LATERAL (
        SELECT avg(d.used_disk_bps) AS mean_disk_bps,
               max(d.peak_disk_bps) AS peak_disk_bps, count(d.used_disk_bps) AS disk_days,
               avg(d.used_network_bps) AS mean_network_bps,
               max(d.peak_network_bps) AS peak_network_bps, count(d.used_network_bps) AS network_days
        FROM instance_usage_measured_days m
        JOIN instance_usage_days d
          ON d.cloud = m.cloud AND d.day = m.day AND d.resource_id = r.resource_id
        WHERE m.cloud = r.cloud AND m.day >= w.from_day AND m.day <= w.to_day
    ) u
    WHERE r.platform = sqlc.arg('platform')
      AND r.resource_type = sqlc.arg('resource_type')
      AND r.project_id = sqlc.arg('project_id')
      AND r.deleted_at IS NULL
)
SELECT cloud, project_id, resource_id, state, size,
       from_day::date AS from_day, to_day::date AS to_day, measured_days::int AS measured_days,
       mean_disk_bps::numeric AS mean_disk_bps, peak_disk_bps::numeric AS peak_disk_bps,
       mean_network_bps::numeric AS mean_network_bps, peak_network_bps::numeric AS peak_network_bps
FROM ranked
WHERE measured_days > 0
ORDER BY ranked_by DESC, resource_id
LIMIT sqlc.arg('page_size')::int;

-- The mean disk and network rate the instances of each project added up to on
-- the newest measured day of their cloud. A sum adds the instances that have a
-- value, and is NULL where none has. A cloud without an instance on that day
-- has no row.
-- name: ListInstanceLoadNewestDays :many
SELECT d.cloud, d.project_id,
       sum(d.used_disk_bps)::numeric AS disk_bps, sum(d.used_network_bps)::numeric AS network_bps
FROM (SELECT cloud, max(day) AS day FROM instance_usage_measured_days GROUP BY cloud) n
JOIN instance_usage_days d ON d.cloud = n.cloud AND d.day = n.day
GROUP BY d.cloud, d.project_id
ORDER BY d.cloud, d.project_id;

-- The floating IPs and routers stored for one cloud, with what the recorder
-- carries over from one listing to the next: the binding and since when it
-- holds, and the newest day an instance behind it was active.
-- name: ListNetworkBindings :many
SELECT kind, resource_id, port_id, bound, binding_since, last_active_day
FROM network_resources
WHERE cloud = $1;

-- The newest day on which each of the given instances of a cloud reached the
-- idle network threshold, one row per instance that ever did. The primary key
-- leads with the cloud, so the read stays inside the rows of one cloud.
-- name: ListNetworkActiveDays :many
SELECT resource_id, max(day)::date AS day
FROM instance_usage_days
WHERE cloud = sqlc.arg('cloud')
  AND resource_id = ANY(sqlc.arg('instance_ids')::text[])
  AND peak_network_bps >= sqlc.arg('threshold')::numeric
GROUP BY resource_id;

-- Forgets the floating IPs and routers of one cloud, ahead of the rows of a new
-- listing.
-- name: DeleteNetworkResources :exec
DELETE FROM network_resources WHERE cloud = $1;

-- The rows of a network listing, over the COPY protocol.
-- name: InsertNetworkResources :copyfrom
INSERT INTO network_resources (
    cloud, kind, resource_id, project_id, name, port_id, bound, binding_since,
    instance_ids, unmeasured_ports, last_active_day)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- Records when the network of a cloud was last listed.
-- name: UpsertNetworkObservedCloud :exec
INSERT INTO network_observed_clouds (cloud, observed_at)
VALUES ($1, $2)
ON CONFLICT (cloud) DO UPDATE SET observed_at = EXCLUDED.observed_at;

-- One page of the floating IPs and routers with their finding, ordered by
-- cloud, kind and id, the order of the primary key. The cursor is the row
-- comparison ListUnattachedVolumes explains.
--
-- The window of a cloud is the min_days days that end with its newest measured
-- day, however old that day is, or with default_to_day where the cloud has
-- none. A window day counts as measured when it is in
-- instance_usage_measured_days and not before recent_from, so a window that
-- went stale counts fewer days the longer the measurement stays away. The
-- caller states the instants: judged_before is now minus min_days days and
-- recent_from the UTC day of it, so every judged binding began on or before
-- every counted day.
--
-- The first branch of the CASE that holds names the finding. A binding younger
-- than min_days is used. An unbound resource is unbound. An active day in the
-- window makes a bound one used. Without the measurement, with fewer than half
-- of the window's days counted, with a port nothing measures, or with an
-- instance behind it that was active without a busiest hour of network traffic
-- on a window day since the binding began, it is unmeasured. Otherwise it is
-- silent. SummarizeNetworkUsage repeats the CASE, because sqlc shares no SQL
-- between two queries.
--
-- idle_since is binding_since for an unbound resource and, for a silent one,
-- the later of binding_since and the end of last_active_day.
-- name: ListNetworkResources :many
WITH windows AS (
    SELECT o.cloud, w.to_day - sqlc.arg('min_days')::int + 1 AS from_day, w.to_day,
           (SELECT count(*) FROM instance_usage_measured_days m
            WHERE m.cloud = o.cloud
              AND m.day > w.to_day - sqlc.arg('min_days')::int AND m.day <= w.to_day
              AND m.day >= sqlc.arg('recent_from')::date) AS measured_days
    FROM network_observed_clouds o
    CROSS JOIN LATERAL (
        SELECT coalesce(max(m.day), sqlc.arg('default_to_day')::date) AS to_day
        FROM instance_usage_measured_days m
        WHERE m.cloud = o.cloud AND sqlc.arg('measured')::bool
    ) w
    WHERE sqlc.narg('cloud')::text IS NULL OR o.cloud = sqlc.narg('cloud')
), judged AS (
    SELECT r.cloud, r.kind, r.resource_id, r.project_id, r.name, r.bound, r.binding_since,
           r.last_active_day, cardinality(r.instance_ids) AS instances, r.unmeasured_ports,
           CASE
               WHEN r.binding_since > sqlc.arg('judged_before')::timestamptz THEN 'used'
               WHEN NOT r.bound THEN 'unbound'
               WHEN sqlc.arg('measured')::bool AND r.last_active_day >= w.from_day THEN 'used'
               WHEN NOT sqlc.arg('measured')::bool
                    OR w.measured_days * 2 < sqlc.arg('min_days')::int
                    OR r.unmeasured_ports > 0
                    OR EXISTS (SELECT 1 FROM instance_usage_days d
                               WHERE d.cloud = r.cloud
                                 AND d.day >= greatest(w.from_day, (r.binding_since AT TIME ZONE 'UTC')::date)
                                 AND d.day <= w.to_day
                                 AND d.resource_id = ANY(r.instance_ids)
                                 AND d.active_seconds > 0
                                 AND d.peak_network_bps IS NULL)
                   THEN 'unmeasured'
               ELSE 'silent'
           END AS finding
    FROM windows w
    JOIN network_resources r ON r.cloud = w.cloud
    WHERE (sqlc.narg('project_id')::text IS NULL OR r.project_id = sqlc.narg('project_id'))
      AND (sqlc.narg('kind')::text IS NULL OR r.kind = sqlc.narg('kind'))
      AND (sqlc.narg('cursor_cloud')::text IS NULL
           OR (r.cloud, r.kind, r.resource_id) > (sqlc.narg('cursor_cloud')::text,
                                                  sqlc.narg('cursor_kind')::text,
                                                  sqlc.narg('cursor_resource_id')::text))
)
SELECT cloud, kind, resource_id, project_id, name, finding::text AS finding, bound, binding_since,
       (CASE finding
            WHEN 'unbound' THEN binding_since
            WHEN 'silent' THEN greatest(binding_since, (last_active_day + 1)::timestamp AT TIME ZONE 'UTC')
        END)::timestamptz AS idle_since,
       last_active_day, instances::int AS instances, unmeasured_ports
FROM judged
WHERE finding = ANY(sqlc.arg('findings')::text[])
ORDER BY cloud, kind, resource_id
LIMIT sqlc.arg('page_size')::int;

-- What the floating IPs and routers of each cloud and project add up to, by
-- kind and finding, beside the bytes the instances of the project sent on the
-- newest measured day of the cloud. The windows and the CASE are those of
-- ListNetworkResources. A project has a row when it holds a floating IP or a
-- router, or had an instance on that day. A cloud that is observed or measured
-- and has no such project has one row without an entry.
-- name: SummarizeNetworkUsage :many
WITH newest AS (
    SELECT cloud, max(day) AS day
    FROM instance_usage_measured_days
    WHERE sqlc.arg('measured')::bool
      AND (sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud'))
    GROUP BY cloud
), clouds AS (
    SELECT cloud FROM network_observed_clouds
    WHERE sqlc.narg('cloud')::text IS NULL OR cloud = sqlc.narg('cloud')
    UNION
    SELECT cloud FROM newest
), windows AS (
    SELECT c.cloud, n.day AS newest,
           coalesce(n.day, sqlc.arg('default_to_day')::date) - sqlc.arg('min_days')::int + 1 AS from_day,
           coalesce(n.day, sqlc.arg('default_to_day')::date) AS to_day
    FROM clouds c
    LEFT JOIN newest n ON n.cloud = c.cloud
), counted AS (
    SELECT w.*,
           (SELECT count(*) FROM instance_usage_measured_days m
            WHERE m.cloud = w.cloud AND m.day >= w.from_day AND m.day <= w.to_day
              AND m.day >= sqlc.arg('recent_from')::date) AS measured_days
    FROM windows w
), judged AS (
    SELECT r.cloud, r.project_id, r.kind,
           CASE
               WHEN r.binding_since > sqlc.arg('judged_before')::timestamptz THEN 'used'
               WHEN NOT r.bound THEN 'unbound'
               WHEN sqlc.arg('measured')::bool AND r.last_active_day >= w.from_day THEN 'used'
               WHEN NOT sqlc.arg('measured')::bool
                    OR w.measured_days * 2 < sqlc.arg('min_days')::int
                    OR r.unmeasured_ports > 0
                    OR EXISTS (SELECT 1 FROM instance_usage_days d
                               WHERE d.cloud = r.cloud
                                 AND d.day >= greatest(w.from_day, (r.binding_since AT TIME ZONE 'UTC')::date)
                                 AND d.day <= w.to_day
                                 AND d.resource_id = ANY(r.instance_ids)
                                 AND d.active_seconds > 0
                                 AND d.peak_network_bps IS NULL)
                   THEN 'unmeasured'
               ELSE 'silent'
           END AS finding
    FROM counted w
    JOIN network_resources r ON r.cloud = w.cloud
    WHERE sqlc.narg('project_id')::text IS NULL OR r.project_id = sqlc.narg('project_id')
), held AS (
    SELECT cloud, project_id,
           count(*) FILTER (WHERE kind = 'floating_ip' AND finding = 'unbound') AS floating_ips_unbound,
           count(*) FILTER (WHERE kind = 'floating_ip' AND finding = 'silent') AS floating_ips_silent,
           count(*) FILTER (WHERE kind = 'floating_ip' AND finding = 'unmeasured') AS floating_ips_unmeasured,
           count(*) FILTER (WHERE kind = 'floating_ip' AND finding = 'used') AS floating_ips_used,
           count(*) FILTER (WHERE kind = 'router' AND finding = 'unbound') AS routers_unbound,
           count(*) FILTER (WHERE kind = 'router' AND finding = 'silent') AS routers_silent,
           count(*) FILTER (WHERE kind = 'router' AND finding = 'unmeasured') AS routers_unmeasured,
           count(*) FILTER (WHERE kind = 'router' AND finding = 'used') AS routers_used
    FROM judged
    GROUP BY cloud, project_id
), sent AS (
    SELECT d.cloud, d.project_id, sum(d.sent_bytes) AS sent_bytes
    FROM newest n
    JOIN instance_usage_days d ON d.cloud = n.cloud AND d.day = n.day
    WHERE sqlc.narg('project_id')::text IS NULL OR d.project_id = sqlc.narg('project_id')
    GROUP BY d.cloud, d.project_id
), entries AS (
    SELECT coalesce(h.cloud, s.cloud) AS cloud, coalesce(h.project_id, s.project_id) AS project_id,
           h.floating_ips_unbound, h.floating_ips_silent, h.floating_ips_unmeasured, h.floating_ips_used,
           h.routers_unbound, h.routers_silent, h.routers_unmeasured, h.routers_used, s.sent_bytes
    FROM held h
    FULL JOIN sent s ON s.cloud = h.cloud AND s.project_id = h.project_id
)
SELECT w.cloud, (e.cloud IS NOT NULL)::bool AS has_entry, coalesce(e.project_id, '')::text AS project_id,
       coalesce(e.floating_ips_unbound, 0)::int AS floating_ips_unbound,
       coalesce(e.floating_ips_silent, 0)::int AS floating_ips_silent,
       coalesce(e.floating_ips_unmeasured, 0)::int AS floating_ips_unmeasured,
       coalesce(e.floating_ips_used, 0)::int AS floating_ips_used,
       coalesce(e.routers_unbound, 0)::int AS routers_unbound,
       coalesce(e.routers_silent, 0)::int AS routers_silent,
       coalesce(e.routers_unmeasured, 0)::int AS routers_unmeasured,
       coalesce(e.routers_used, 0)::int AS routers_used,
       e.sent_bytes::numeric AS sent_bytes, o.observed_at::timestamptz AS observed_at,
       w.newest::date AS last_day
FROM windows w
LEFT JOIN entries e ON e.cloud = w.cloud
LEFT JOIN network_observed_clouds o ON o.cloud = w.cloud
ORDER BY w.cloud, e.project_id;

-- The newest measured day of one cloud, NULL for a cloud without one.
-- name: GetNewestMeasuredDay :one
SELECT max(day)::date AS day
FROM instance_usage_measured_days
WHERE cloud = $1;

-- The bytes the instances of one cloud, or of one project of it, sent on each
-- day from from_day to to_day, oldest first. A day the cloud is not measured
-- for, or on which it or the project had no instance, has no row. An instance
-- without a value adds nothing to the sum and is counted as unmeasured, and a
-- day on which no instance has a value sums to NULL.
-- name: ListNetworkTraffic :many
SELECT d.day::date AS day, count(*)::int AS instances,
       count(*) FILTER (WHERE d.sent_bytes IS NULL)::int AS unmeasured_instances,
       sum(d.sent_bytes)::numeric AS sent_bytes
FROM instance_usage_days d
WHERE d.cloud = sqlc.arg('cloud')
  AND d.day >= sqlc.arg('from_day')::date
  AND d.day <= sqlc.arg('to_day')::date
  AND (sqlc.narg('project_id')::text IS NULL OR d.project_id = sqlc.narg('project_id'))
GROUP BY d.day
ORDER BY d.day;
