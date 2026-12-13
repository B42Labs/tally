-- Every billing period, newest month first.
-- name: ListBillingPeriods :many
SELECT period_from, period_to, status, finalized_run_id, finalized_at
FROM billing_periods
ORDER BY period_from DESC;

-- The runs a client may read: the completed and the finalized ones, the rule
-- export.Exportable states. A superseded, failed or running run bills nothing
-- (roadmap WP 3.8). A NULL period_from lists the runs of every period.
-- name: ListExportableRuns :many
SELECT id, period_from, period_to, kind, corrects_run_id, pricing_version,
       status, clouds, stats, started_at, completed_at
FROM runs
WHERE status IN ('completed', 'finalized')
  AND (sqlc.narg('period_from')::timestamptz IS NULL
       OR period_from = sqlc.narg('period_from')::timestamptz)
ORDER BY period_from DESC, started_at DESC, id;

-- One run under the rule of the list above: a run of another status reads as
-- no row, the answer an unknown id gets.
-- name: GetExportableRun :one
SELECT id, period_from, period_to, kind, corrects_run_id, pricing_version,
       status, clouds, stats, started_at, completed_at
FROM runs
WHERE id = $1 AND status IN ('completed', 'finalized');

-- One page of a run's statements, ordered by the statement key and resumed
-- after the key of the last one served. A NULL after_key starts at the first.
-- name: ListStatementsPage :many
SELECT project_id, document, total, currency
FROM project_statements
WHERE run_id = sqlc.arg('run_id')
  AND (sqlc.narg('after_key')::text IS NULL OR project_id > sqlc.narg('after_key')::text)
ORDER BY project_id
LIMIT sqlc.arg('page_size');

-- The statement of one key of a run.
-- name: GetStatement :one
SELECT project_id, document, total, currency
FROM project_statements
WHERE run_id = $1 AND project_id = $2;

-- Every statement of a run without its document, ordered by the statement
-- key: what a rollup sums.
-- name: ListStatementTotals :many
SELECT project_id, total, currency
FROM project_statements
WHERE run_id = $1
ORDER BY project_id;

-- One page of a run's rated records joined to the usage records they rate, in
-- the order of ListRatedRecords in internal/engine/store/queries.sql, which is
-- a total one. A page resumes after the six columns of that order of the last
-- record served; a NULL after_cloud starts at the first. No index carries the
-- order, so each page sorts the rows of the run again.
-- name: ListRatedRecordsPage :many
SELECT u.cloud, u.platform, u.resource_type, u.resource_id, u.project_id, u.state,
       u.from_ts, u.to_ts, u.usage, r.dimension, r.amount, r.currency
FROM rated_records r
JOIN usage_records u ON u.id = r.usage_record_id
WHERE r.run_id = sqlc.arg('run_id')
  AND (sqlc.narg('after_cloud')::text IS NULL
       OR (u.cloud, u.platform, u.resource_type, u.resource_id, u.from_ts, r.dimension)
          > (sqlc.narg('after_cloud')::text, sqlc.narg('after_platform')::text,
             sqlc.narg('after_resource_type')::text, sqlc.narg('after_resource_id')::text,
             sqlc.narg('after_from_ts')::timestamptz, sqlc.narg('after_dimension')::text))
ORDER BY u.cloud, u.platform, u.resource_type, u.resource_id, u.from_ts, r.dimension
LIMIT sqlc.arg('page_size');

-- The first page of a correction's deltas, in the order of
-- ListCorrectionDeltas in internal/engine/store/queries.sql. idx_delta_page of
-- engine migration 5 holds the run id and that order, so a page reads the rows
-- it serves and no more.
-- name: ListCorrectionDeltasFirstPage :many
SELECT id, run_id, corrects_run_id, cloud, platform, resource_type, resource_id,
       project_id, dimension, old_amount, new_amount, delta, currency
FROM correction_deltas
WHERE run_id = sqlc.arg('run_id')
ORDER BY cloud, platform, resource_type, resource_id, project_id, dimension
LIMIT sqlc.arg('page_size');

-- A later page of the same deltas, resumed after the six columns of that order
-- of the last delta served. The comparison carries no guard for a missing
-- cursor, which is what the first page's query is for, so a generic plan bounds
-- the scan of idx_delta_page with it just as a custom plan does.
-- name: ListCorrectionDeltasPageAfter :many
SELECT id, run_id, corrects_run_id, cloud, platform, resource_type, resource_id,
       project_id, dimension, old_amount, new_amount, delta, currency
FROM correction_deltas
WHERE run_id = sqlc.arg('run_id')
  AND (cloud, platform, resource_type, resource_id, project_id, dimension)
      > (sqlc.arg('after_cloud')::text, sqlc.arg('after_platform')::text,
         sqlc.arg('after_resource_type')::text, sqlc.arg('after_resource_id')::text,
         sqlc.arg('after_project_id')::text, sqlc.arg('after_dimension')::text)
ORDER BY cloud, platform, resource_type, resource_id, project_id, dimension
LIMIT sqlc.arg('page_size');

-- The newest cost snapshot the engine stored, the rated cost of a running
-- month so far. idx_cost_snapshots_as_of serves the order. A snapshot rates up
-- to an instant after its period's start and at most its end, so two periods
-- never share an instant; period_from only makes the order total.
-- name: GetLatestCostSnapshot :one
SELECT period_from, as_of, pricing_version, computed_at
FROM cost_snapshots
ORDER BY as_of DESC, period_from DESC
LIMIT 1;

-- The statement totals of one cost snapshot, by statement key.
-- name: ListCostSnapshotTotals :many
SELECT project_id, total, currency
FROM cost_snapshot_totals
WHERE period_from = $1 AND as_of = $2
ORDER BY project_id;

-- The cost snapshots stored as of any of the given instants, each joined to
-- its totals. A snapshot without totals still yields one row, its total
-- columns NULL.
-- name: ListCostSnapshotsAt :many
SELECT s.period_from, s.as_of, s.pricing_version, s.computed_at,
       t.project_id, t.total, t.currency
FROM cost_snapshots s
LEFT JOIN cost_snapshot_totals t ON t.period_from = s.period_from AND t.as_of = s.as_of
WHERE s.as_of = ANY(sqlc.arg('as_of')::timestamptz[])
ORDER BY s.as_of DESC, s.period_from DESC, t.project_id;
