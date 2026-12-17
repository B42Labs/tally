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
       u.from_ts, u.to_ts, u.usage, r.dimension, r.amount, r.currency, u.application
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
-- engine migration 5 holds the run id and that order up to the dimension, so a
-- page reads the rows it serves and sorts the few that agree up to there by
-- their application.
-- name: ListCorrectionDeltasFirstPage :many
SELECT id, run_id, corrects_run_id, cloud, platform, resource_type, resource_id,
       project_id, dimension, old_amount, new_amount, delta, currency, application
FROM correction_deltas
WHERE run_id = sqlc.arg('run_id')
ORDER BY cloud, platform, resource_type, resource_id, project_id, dimension, application
LIMIT sqlc.arg('page_size');

-- A later page of the same deltas, resumed after the seven columns of that order
-- of the last delta served. The comparison carries no guard for a missing
-- cursor, which is what the first page's query is for, so a generic plan bounds
-- the scan of idx_delta_page with it just as a custom plan does.
-- name: ListCorrectionDeltasPageAfter :many
SELECT id, run_id, corrects_run_id, cloud, platform, resource_type, resource_id,
       project_id, dimension, old_amount, new_amount, delta, currency, application
FROM correction_deltas
WHERE run_id = sqlc.arg('run_id')
  AND (cloud, platform, resource_type, resource_id, project_id, dimension, application)
      > (sqlc.arg('after_cloud')::text, sqlc.arg('after_platform')::text,
         sqlc.arg('after_resource_type')::text, sqlc.arg('after_resource_id')::text,
         sqlc.arg('after_project_id')::text, sqlc.arg('after_dimension')::text,
         sqlc.arg('after_application')::text)
ORDER BY cloud, platform, resource_type, resource_id, project_id, dimension, application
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

-- The first period the engine rated, by a completed or finalized regular run,
-- the runs ListRegularRunPeriods reads, or by a cost snapshot. A run that
-- failed or was left running by a killed process rated nothing the walk can
-- read, and a billing period nothing prices is recorded before the engine
-- refuses it and has neither, so none of them moves the start. The aggregate
-- answers over empty tables too, with one NULL row.
-- name: EarliestRatedPeriod :one
SELECT min(period_from)::timestamptz
FROM (SELECT period_from FROM runs
      WHERE kind = 'regular' AND status IN ('completed', 'finalized')
      UNION ALL
      SELECT period_from FROM cost_snapshots) rated;

-- The run each billing period's rated cost of one resource is read from: the
-- newest regular run that completed or was finalized, per period, among the
-- periods that ended by now. The last condition leaves out a forecast run of
-- the running month, which bills every live resource to the month's end.
-- name: ListRegularRunPeriods :many
SELECT DISTINCT ON (period_from) id, period_from, period_to
FROM runs
WHERE kind = 'regular'
  AND status IN ('completed', 'finalized')
  AND period_to <= sqlc.arg('now')::timestamptz
ORDER BY period_from, started_at DESC, id;

-- The cost snapshots that hold per-resource rows of one resource type. The
-- engine keeps them on the newest snapshot of a period alone, which the order
-- puts last.
-- name: ListResourceSnapshotPeriods :many
SELECT s.period_from, s.as_of
FROM cost_snapshots s
WHERE EXISTS (SELECT 1
              FROM cost_snapshot_resources r
              WHERE r.period_from = s.period_from
                AND r.as_of = s.as_of
                AND r.resource_type = sqlc.arg('resource_type'))
ORDER BY s.period_from, s.as_of;

-- What the given runs rated of each state run since it began, per state run,
-- period and currency. The state runs arrive as parallel arrays, and ord is a
-- state run's position in them, counted from 1. ROWS FROM is the form the
-- multi-argument unnest expands to, which sqlc's catalog does not carry.
-- idx_usage_resource reaches the usage records of one resource per run, and
-- idx_rated_usage_record of engine migration 7 their rated records. A usage
-- record starts at a state change, so the records from since on are the run's.
-- name: SumStateRunRatedByPeriod :many
SELECT sr.ord::bigint AS ord, ru.period_from, r.currency, sum(r.amount)::numeric AS amount
FROM ROWS FROM (unnest(sqlc.arg('clouds')::text[]), unnest(sqlc.arg('resource_ids')::text[]),
                unnest(sqlc.arg('since')::timestamptz[]))
     WITH ORDINALITY AS sr(cloud, resource_id, since, ord)
JOIN usage_records u
  ON u.run_id = ANY(sqlc.arg('run_ids')::uuid[])
 AND u.cloud = sr.cloud
 AND u.resource_type = sqlc.arg('resource_type')
 AND u.resource_id = sr.resource_id
 AND u.from_ts >= sr.since
JOIN rated_records r ON r.usage_record_id = u.id
JOIN runs ru ON ru.id = u.run_id
GROUP BY sr.ord, ru.period_from, r.currency
ORDER BY sr.ord, ru.period_from, r.currency;

-- What the given cost snapshots stored of each state run, per state run and
-- period. A row counts only where the snapshot saw the resource in the same
-- state and the state's run began no earlier than since, so the row is the
-- state run's and not an older one's. The arrays are those of the query above,
-- with the states beside them.
-- name: ListStateRunSnapshotAmounts :many
SELECT sr.ord::bigint AS ord, c.period_from, c.amount, c.currency
FROM ROWS FROM (unnest(sqlc.arg('clouds')::text[]), unnest(sqlc.arg('resource_ids')::text[]),
                unnest(sqlc.arg('states')::text[]), unnest(sqlc.arg('since')::timestamptz[]))
     WITH ORDINALITY AS sr(cloud, resource_id, state, since, ord)
JOIN cost_snapshot_resources c
  ON (c.period_from, c.as_of) IN (SELECT unnest(sqlc.arg('snapshot_period_froms')::timestamptz[]),
                                         unnest(sqlc.arg('snapshot_as_ofs')::timestamptz[]))
 AND c.resource_type = sqlc.arg('resource_type')
 AND c.cloud = sr.cloud
 AND c.resource_id = sr.resource_id
 AND c.state = sr.state
 AND c.state_from >= sr.since
ORDER BY sr.ord, c.period_from;

-- The cost snapshots that hold per-draft rows of one resource type. The engine
-- keeps them on the newest snapshot of a period alone, which the order puts
-- last.
-- name: ListRecordSnapshotPeriods :many
SELECT s.period_from, s.as_of
FROM cost_snapshots s
WHERE EXISTS (SELECT 1
              FROM cost_snapshot_records r
              WHERE r.period_from = s.period_from
                AND r.as_of = s.as_of
                AND r.resource_type = sqlc.arg('resource_type'))
ORDER BY s.period_from, s.as_of;

-- The usage records of the given runs that overlap a window of their resource,
-- each with the sum of its rated amounts per currency. The windows arrive as
-- parallel arrays and ord is a window's position in them, the form
-- SumStateRunRatedByPeriod takes its state runs in, over the same two indexes.
-- name: ListWindowRatedRecords :many
SELECT w.ord::bigint AS ord, ru.period_from, u.from_ts, u.to_ts, r.currency, sum(r.amount)::numeric AS amount
FROM ROWS FROM (unnest(sqlc.arg('clouds')::text[]), unnest(sqlc.arg('resource_ids')::text[]),
                unnest(sqlc.arg('window_froms')::timestamptz[]), unnest(sqlc.arg('window_tos')::timestamptz[]))
     WITH ORDINALITY AS w(cloud, resource_id, window_from, window_to, ord)
JOIN usage_records u
  ON u.run_id = ANY(sqlc.arg('run_ids')::uuid[])
 AND u.cloud = w.cloud
 AND u.resource_type = sqlc.arg('resource_type')
 AND u.resource_id = w.resource_id
 AND u.from_ts < w.window_to
 AND u.to_ts > w.window_from
JOIN rated_records r ON r.usage_record_id = u.id
JOIN runs ru ON ru.id = u.run_id
GROUP BY w.ord, ru.period_from, u.id, u.from_ts, u.to_ts, r.currency
ORDER BY w.ord, u.from_ts, r.currency;

-- The per-draft rows of the given cost snapshots that overlap a window of their
-- resource. The arrays are those of the query above. The primary key reaches
-- the rows of one resource in one snapshot.
-- name: ListWindowSnapshotRecords :many
SELECT w.ord::bigint AS ord, c.period_from, c.from_ts, c.to_ts, c.currency, c.amount
FROM ROWS FROM (unnest(sqlc.arg('clouds')::text[]), unnest(sqlc.arg('resource_ids')::text[]),
                unnest(sqlc.arg('window_froms')::timestamptz[]), unnest(sqlc.arg('window_tos')::timestamptz[]))
     WITH ORDINALITY AS w(cloud, resource_id, window_from, window_to, ord)
JOIN cost_snapshot_records c
  ON (c.period_from, c.as_of) IN (SELECT unnest(sqlc.arg('snapshot_period_froms')::timestamptz[]),
                                         unnest(sqlc.arg('snapshot_as_ofs')::timestamptz[]))
 AND c.resource_type = sqlc.arg('resource_type')
 AND c.cloud = w.cloud
 AND c.resource_id = w.resource_id
 AND c.from_ts < w.window_to
 AND c.to_ts > w.window_from
ORDER BY w.ord, c.from_ts;

-- The egress the given runs billed of the OpenStack instances of one cloud,
-- per run: the egress_gb of their usage records, where the member is a JSON
-- number. A record without it, or with a value of another type, adds nothing.
-- A NULL project_id sums every project of the cloud. idx_usage_resource of
-- engine migration 1 leads with the run, the cloud and the resource type.
-- name: SumBilledEgress :many
SELECT run_id, sum((usage->>'egress_gb')::numeric)::numeric AS egress_gb
FROM usage_records
WHERE run_id = ANY(sqlc.arg('run_ids')::uuid[])
  AND cloud = sqlc.arg('cloud')
  AND platform = 'openstack'
  AND resource_type = 'instance'
  AND (sqlc.narg('project_id')::text IS NULL OR project_id = sqlc.narg('project_id')::text)
  AND jsonb_typeof(usage->'egress_gb') = 'number'
GROUP BY run_id;
