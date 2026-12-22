---
title: Metrics
description: Every Prometheus series the Reporting API, the OpenStack collector and the console expose, by name, type, labels and meaning, and the scrape jobs that read them.
quadrant: reference
audience: operator
---

# Metrics

The Reporting API, the OpenStack collector and the console each serve their
instruments in the Prometheus exposition format at `GET /metrics`, without a
credential. The Reporting API and the collector serve the route on the port
the service listens on. The console serves it on the port
`TALLY_CONSOLE_OPS_PORT` names rather than on its page port. Every series any
of them owns is named `tally_`. The Go runtime and the process collectors are
registered beside them, so a scrape carries the `go_` and `process_` series as
well. Those report the process rather than the product and are not listed
below.

`TALLY_METRICS_ENABLED=false` makes the route answer 404 instead of an
exposition. On the Reporting API it also stops the gauge refreshers. The three
settings pages,
[Reporting API settings](/reference/configuration/tally-reporting),
[OpenStack collector settings](/reference/configuration/tally-openstack-collector)
and the
[console's environment](/reference/command-line/tally-console#environment),
carry the variable with its default.

All three services bound one scrape the same way, in
[`internal/reporting/metrics/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/reporting/metrics/metrics.go),
[`internal/providers/openstack/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/metrics.go)
and
[`internal/console/metrics/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/console/metrics/metrics.go).
Three scrapes are served at once, and a fourth arriving while those three run
is answered 503. A scrape that outlives the budget of 10 seconds is cut off.

## Reporting API

<!-- refdoc:begin reporting-api -->
| Metric | Type | Labels | Help |
| --- | --- | --- | --- |
| `tally_cost_anomaly_min_daily_cost` | gauge | none | Cost of the last full day below which the cost anomaly rule stays quiet. |
| `tally_cost_projects_dropped` | gauge | none | Projects with a trend that the series limit left out of the per-day series. |
| `tally_cost_to_date_as_of_timestamp_seconds` | gauge | none | Unix time the newest cost snapshot rates the running billing period up to. |
| `tally_current_resources` | gauge | `platform`, `cloud`, `resource_type`, `state` | Resources the projection holds, by state. |
| `tally_events_deduplicated_total` | counter | `cloud` | Events dropped because the same event was already stored. |
| `tally_events_ingested_total` | counter | `platform`, `cloud`, `resource_type`, `event_type`, `source` | Events stored by the ingest pipeline. |
| `tally_events_rejected_total` | counter | `cloud`, `reason` | Events refused by the ingest pipeline, by the kind of check that refused them. |
| `tally_ingest_unvalidated_size_total` | counter | `platform`, `resource_type` | Events stored with a size no registered schema validated. |
| `tally_instance_load_counted_days` | gauge | `platform`, `cloud` | Days of the window of a cloud measured under the load thresholds the deployment has now. |
| `tally_instance_load_disk_bps` | gauge | `platform`, `cloud`, `project_id` | Mean disk bytes per second the instances of a project read and wrote on the newest measured day. |
| `tally_instance_load_instances` | gauge | `platform`, `cloud`, `project_id`, `reason` | OpenStack instances of a project at the limit of their CPU, their memory or both, each counted once. |
| `tally_instance_load_network_bps` | gauge | `platform`, `cloud`, `project_id` | Mean network bytes per second the instances of a project received and sent on the newest measured day. |
| `tally_instance_load_projects_dropped` | gauge | none | Projects that the series limit left out of the instance load gauges. |
| `tally_instance_load_threshold` | gauge | `name` | Setting the instance load gauges were counted under, by name. |
| `tally_instance_usage_candidates` | gauge | `platform`, `cloud`, `project_id`, `finding` | OpenStack instances of a project with one finding of the instance usage report. |
| `tally_instance_usage_cost` | gauge | `platform`, `cloud`, `project_id`, `finding`, `currency` | Base rated cost of the idle or the oversized instances of a project within the window. |
| `tally_instance_usage_days` | gauge | none | Days the instance usage gauges judge an instance over. |
| `tally_instance_usage_last_day_timestamp_seconds` | gauge | `platform`, `cloud` | End of the newest day the instances of a cloud are measured for. |
| `tally_instance_usage_projects_dropped` | gauge | none | Projects with instances that the series limit left out of the instance usage gauges. |
| `tally_instance_usage_reserved_ram_gb` | gauge | `platform`, `cloud`, `project_id` | Mean memory in GB the instances of a project reserved on the newest measured day. |
| `tally_instance_usage_reserved_vcpus` | gauge | `platform`, `cloud`, `project_id` | Mean vCPUs the instances of a project reserved on the newest measured day. |
| `tally_instance_usage_threshold` | gauge | `name` | Threshold the instance usage gauges were judged by, by the name of its query parameter. |
| `tally_instance_usage_used_ram_gb` | gauge | `platform`, `cloud`, `project_id` | Mean memory in GB the instances of a project used on the newest measured day. |
| `tally_instance_usage_used_vcpus` | gauge | `platform`, `cloud`, `project_id` | Mean vCPUs the instances of a project used on the newest measured day. |
| `tally_network_idle_min_days` | gauge | none | Days a floating IP or router has to be unbound or without traffic to count as idle in the network usage gauges. |
| `tally_network_last_day_timestamp_seconds` | gauge | `platform`, `cloud` | End of the newest day the instances of a cloud are measured for, as the network usage report reads it. |
| `tally_network_observed_timestamp_seconds` | gauge | `platform`, `cloud` | Instant of the newest network listing of a cloud. |
| `tally_network_projects_folded` | gauge | none | Projects summed per cloud under the overflow value rather than exported under their own label. |
| `tally_network_resources` | gauge | `platform`, `cloud`, `project_id`, `kind`, `finding` | Floating IPs or routers of a project with one finding of the network usage report. |
| `tally_network_sent_bytes` | gauge | `platform`, `cloud`, `project_id` | Bytes the instances of a project sent on the newest measured day of its cloud. |
| `tally_project_budget_warn_share` | gauge | `cloud`, `project_id`, `share` | Share of its budget a project warns at, one series per share, valued at the share. |
| `tally_project_budget` | gauge | `cloud`, `project_id` | Budget of the running billing period, for each project with a budget. |
| `tally_project_cost_anomaly_factor` | gauge | `cloud`, `project_id` | Factor of its trend the last full day of a project has to cost more than for the anomaly rule. |
| `tally_project_cost_per_day_trend` | gauge | `cloud`, `project_id`, `currency` | Mean rated cost per day of the seven days before the last full one, over the days above zero. |
| `tally_project_cost_per_day` | gauge | `cloud`, `project_id`, `currency` | Rated cost of the last full UTC day. |
| `tally_project_cost_to_date` | gauge | `cloud`, `project_id`, `currency` | Rated cost of the running billing period so far, for each project with a budget. |
| `tally_projection_replays_total` | counter | `cloud` | Projection rows folded again from a resource's whole event history. |
| `tally_sync_errors_total` | counter | `cloud` | Errors reconciliation runs reported. |
| `tally_sync_resources_deferred_total` | counter | `cloud`, `reason` | Corrections a reconciliation run deferred to a later run, by reason. |
| `tally_sync_resources_reconciled_total` | counter | `cloud`, `action` | Resources a reconciliation run created, updated, refreshed, or deleted. |
| `tally_sync_runs_total` | counter | `cloud`, `status` | Reconciliation runs that finished, by status. |
| `tally_unattached_volume_cost` | gauge | `platform`, `cloud`, `project_id`, `currency` | Base rated cost of the unattached volumes of a project since the state of each began. |
| `tally_unattached_volume_min_days` | gauge | none | Days a volume has to stay unattached to count in the unattached-volume gauges. |
| `tally_unattached_volume_projects_dropped` | gauge | none | Projects with unattached volumes that the series limit left out. |
| `tally_unattached_volume_size_gb` | gauge | `platform`, `cloud`, `project_id` | Summed size_gb of the unattached volumes of a project. |
| `tally_unattached_volumes` | gauge | `platform`, `cloud`, `project_id` | OpenStack volumes of a project that have not been attached for longer than the threshold. |
<!-- refdoc:end reporting-api -->

The instruments are declared in
[`internal/reporting/metrics/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/reporting/metrics/metrics.go).

`resource_type`, `event_type` and `state` carry values an ingested event
decides. Each of the three admits 128 distinct values, on a first-seen basis,
and records everything past that under `other`. A value longer than 128
characters is recorded under `other` too. `state` admits `deleted` before any
value an event sends, so a deleted resource is never recorded under `other`.

`reason` on `tally_events_rejected_total` is the check that refused the event,
which is the text of the pipeline's reason before its first colon: `schema`,
`size_schema` or `scope`.

`reason` on `tally_sync_resources_deferred_total` is `transitional` or
`recent`.

`action` on `tally_sync_resources_reconciled_total` is `created`, `updated`,
`refreshed` or `deleted`. Every finished run adds to all four, zeros included.
`refreshed` counts the updates whose whole difference lay in size members no
platform event carries, in members an older collector did not book that the
stored size did not hold, or in the application, so the correction is no sign of
a lost event. The members no event carries are the listener and pool counts of a
load balancer, the name and the release of an image, the image of an instance
booted from a volume, and the volume of a bucket, and a sync is their only
source. The member an
older collector did not book is the image of an instance, which the first sync
after the upgrade books. The application is the tag of an instance or a volume,
whose change no notification the collector books announces. The first sync after
an `application_key` is set counts the tagged resources here, and a count that
stays steady from then on is the symptom of a collector and a
[clouds file](/reference/configuration/clouds-file#the-openstack-adapter) that
name two different keys. The volume of a bucket counts at most once per UTC day.
`updated` counts every other update. `TallyReconciliationDriftHigh` sums every
action but `refreshed`.

`tally_current_resources` is written by the refresher rather than by the ingest
path. The refresher counts the projection rows per platform, cloud, resource
type and state, and it runs on the interval
`TALLY_REPORTING_METRICS_REFRESH_S` names. A deleted resource keeps its row
under state `deleted`, so the gauge carries every deletion since the cloud was
first reported, and a query for the live fleet size selects
`tally_current_resources{state!="deleted"}`. A group the projection no longer
holds is deleted from the gauge on the next run, and an empty projection leaves
the gauge without series.

### Cost gauges

The nine `tally_project_` and `tally_cost_` gauges are what the budget and cost
anomaly rules in [Alert rules](/reference/observability/alert-rules) compare.
A second refresher writes them on the same interval, and only while
`TALLY_REPORTING_ENGINE_DB_URL` is set: it reads the newest cost snapshot the
engine stored and the projects whose metadata carries
[cost alerts](/reference/formats/cost-alerts). Without the engine database the
gauges carry no series.

- `tally_project_budget` and one `tally_project_budget_warn_share` per share
  are exported for every project with a budget. The budget is the one of the
  UTC month that contains the refresh, the month's override where one is set.
  `share` is the share as the metadata spells it, such as `0.8`.
- `tally_project_cost_to_date` is exported for the same projects while the
  newest snapshot belongs to that month. It is the total of the project's
  statement, 0 for a project the snapshot holds no statement for. A
  meta-project or a partner sums the statements of the projects that are its
  members at the refresh. `currency` is the currency the snapshot is rated in.
- `tally_project_cost_per_day` is what the last full UTC day cost, and
  `tally_project_cost_per_day_trend` the mean of those of the seven days
  before it that cost more than zero. Both are exported for a project the
  snapshot of the last midnight holds a statement for, once the last full day
  is known and at least four of the seven days before it are known and cost
  more than zero. A day is known when the engine stored the snapshots of the
  midnights it starts and ends at. `tally_project_cost_anomaly_factor` is
  exported beside them: the project's own `anomaly_factor`, or
  `TALLY_REPORTING_COST_ANOMALY_FACTOR`.
- `tally_cost_anomaly_min_daily_cost` is
  `TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST`, and
  `tally_cost_to_date_as_of_timestamp_seconds` the instant the newest snapshot
  rates up to.

`project_id` is the project's external id. A meta-project or a partner carries
its platform, `meta` or `partner`, as `cloud`, as the registry stores it.

The per-day, trend and factor series are bounded by
`TALLY_REPORTING_COST_ALERT_MAX_PROJECTS`. Above it, the projects whose last
day cost the most are kept, and `tally_cost_projects_dropped` counts the
others. The budget series are bounded by the registry rows an admin wrote,
and a project carries at most eight shares.

A refresh reads one row of the engine database while the newest snapshot is
the one it read before, and scans `projects` once for the member. A project
whose member the schema refuses is skipped, and one warn line per refresh,
`skipping cost alerts the schema refuses`, gives the count and the id of the
first. A refresh that fails is logged as `could not refresh the cost gauges`
and leaves every gauge as the last successful refresh wrote it. With no
snapshot stored, which is what `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS=0` leads
to, the gauges carry no series.

The route carries no credential, so the cost and the budget of every project
with a budget, and the cost per day of the projects with the highest cost,
are readable by whatever can reach `/metrics` or query the metrics store. A
deployment that keeps these amounts from the network scrapes the route from
inside the cluster only, which the base manifests do: their `HTTPRoute`
publishes `/api/v1` alone.

### Unattached-volume gauges

The five `tally_unattached_` gauges sum the OpenStack volumes whose state is
neither `in-use` nor deleted and has held for at least the threshold, per
project. A third refresher writes them while `TALLY_METRICS_ENABLED` is `true`,
on the interval `TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S` names, 900
seconds by default, and it reads the same report as
`GET /api/v1/reports/unattached-volumes`.

- `tally_unattached_volumes` is how many such volumes a project holds, and
  `tally_unattached_volume_size_gb` their summed `size_gb`. A volume whose
  size carries no `size_gb` adds nothing to the size.
- `tally_unattached_volume_cost` is the sum of their base rated amounts since
  the state of each began, one series per currency, before the discounts and
  kickbacks a statement applies. Without `TALLY_REPORTING_ENGINE_DB_URL` it
  has no series.
- `tally_unattached_volume_min_days` is
  `TALLY_REPORTING_UNATTACHED_VOLUME_DAYS`, the threshold the three above are
  counted under, 30 by default.
- `tally_unattached_volume_projects_dropped` counts the projects the series
  limit left out.

`platform` is `openstack`. The labelled series carry at most 2,000 projects:
above that, the projects with the most volumes are kept, ties broken by cloud
and project id, and the rest are counted in
`tally_unattached_volume_projects_dropped`. A `project_id` longer than 128
characters is summed under `other`. A project whose last unattached volume is
attached again or deleted loses its series on the next refresh.

A refresh that fails, on either database, is logged as
`could not refresh the unattached-volume gauges` and leaves every gauge as the
last successful refresh wrote it.

The route carries no credential, so the unattached capacity and its rated cost
per project are readable by whatever can reach `/metrics`, as the cost gauges
are.

### Instance usage gauges

The ten `tally_instance_usage_` gauges sum what the instance usage report says
of the OpenStack instances, per project. A fourth refresher writes them while
`TALLY_METRICS_ENABLED` is `true` and `TALLY_REPORTING_VM_URL` is set, on the
interval `TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S` names, 3,600 seconds by
default. It reads the databases and never the metrics store: the values come
from the day rows the measuring pass wrote. Without `TALLY_REPORTING_VM_URL`
the gauges carry no series.

- `tally_instance_usage_candidates` is how many instances of a project have a
  finding. `finding` is `idle`, `oversized` or `unmeasured`, and a project has
  all three series, zeros included.
- `tally_instance_usage_cost` is the base rated cost of its idle and of its
  oversized instances within the window, one series per finding and currency,
  before the discounts and kickbacks a statement applies. Without
  `TALLY_REPORTING_ENGINE_DB_URL` it has no series.
- `tally_instance_usage_reserved_vcpus`, `tally_instance_usage_used_vcpus`,
  `tally_instance_usage_reserved_ram_gb` and `tally_instance_usage_used_ram_gb`
  are what all instances of a project reserved and used on the newest measured
  day of its cloud, as means over that day. An instance without a measured
  value adds its size to the reserved gauges and nothing to the used ones.
- `tally_instance_usage_last_day_timestamp_seconds` is the Unix time at which
  the newest measured day of a cloud ended.
- `tally_instance_usage_days` is `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and
  `tally_instance_usage_threshold` the five thresholds the findings are judged
  by. `name` is the query parameter of
  [`GET /api/v1/reports/instance-usage`](/reference/api/reporting-api) the
  threshold answers to: `idle_cpu_percent`, `idle_network_bps`,
  `idle_disk_bps`, `oversized_cpu_percent` or `oversized_memory_percent`.
- `tally_instance_usage_projects_dropped` counts the projects the series limit
  left out.

`platform` is `openstack`. The series with a `project_id` carry at most 2,000
projects: above that, the projects with the most reserved vCPUs are kept, ties
broken by cloud and project id, and the rest are counted in
`tally_instance_usage_projects_dropped`. A `project_id` longer than 128
characters is summed under `other`. A project with no finding and no instance
on the newest measured day loses its series on the next refresh.

A refresh that fails, on either database, is logged as
`could not refresh the instance usage gauges` and leaves every gauge as the
last successful refresh wrote it.

The route carries no credential, so the capacity, the use and the rated cost
of these instances per project are readable by whatever can reach `/metrics`,
as the cost gauges are.

### Network usage gauges

The six `tally_network_` gauges sum what the network usage report says of the
floating IPs and routers of the clouds that set `observe_network`, per project.
A fifth refresher writes them while `TALLY_METRICS_ENABLED` is `true`, with or
without `TALLY_REPORTING_VM_URL`, on the interval
`TALLY_REPORTING_NETWORK_REFRESH_S` names, 900 seconds by default. One refresh
reads the same sums as `GET /api/v1/reports/network-usage/projects`. A server
that starts ahead of its migration logs
`network usage waits for the reporting schema` and refreshes once the
migration has run.

- `tally_network_resources` is how many floating IPs or routers of a project
  have a finding. `kind` is `floating_ip` or `router`, `finding` is `unbound`,
  `silent`, `unmeasured` or `used`, and a project has all eight series, zeros
  included. Without `TALLY_REPORTING_VM_URL` every bound resource older than
  the threshold is `unmeasured`.
- `tally_network_sent_bytes` is what the instances of a project sent on the
  newest measured day of its cloud. A project none of whose instances has a
  value for that day has no series.
- `tally_network_last_day_timestamp_seconds` is the Unix time at which the
  newest measured day of a cloud ended, and
  `tally_network_observed_timestamp_seconds` the Unix time of the cloud's
  newest network listing.
- `tally_network_idle_min_days` is `TALLY_REPORTING_NETWORK_IDLE_DAYS`, the
  threshold the findings are judged by, 30 by default.
- `tally_network_projects_folded` counts the projects without a label of
  their own.

`platform` is `openstack`. The series with a `project_id` carry at most 2,000
projects under their own label: the ones with the most floating IPs and
routers, ties broken by cloud and project id. A `project_id` longer than 128
characters, or one that is `other` already, takes none of those places. Every
project without a label of its own is summed per cloud under `other` rather
than left out, so a sum over a cloud stays whole, and
`tally_network_projects_folded` counts them for either reason. A project with
no floating IP, no router and no instance on the newest measured day loses
its series on the next refresh.

A refresh that fails is logged as `could not refresh the network usage gauges`
and leaves every gauge as the last successful refresh wrote it.

The route carries no credential, so the idle floating IPs and routers and the
traffic per project are readable by whatever can reach `/metrics`, as the
other gauges are.

### Instance load gauges

The six `tally_instance_load_` gauges sum what the instance load report says of
the OpenStack instances, per project. A sixth refresher writes them while
`TALLY_METRICS_ENABLED` is `true` and `TALLY_REPORTING_VM_URL` is set, on the
interval `TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S` names, 3,600 seconds by
default. It reads the database and never the metrics store: the values come
from the day rows the measuring pass wrote, over the window
`TALLY_REPORTING_INSTANCE_USAGE_DAYS` names and under the settings of the
deployment. A server that starts ahead of its migration logs
`instance load waits for the reporting schema` and refreshes once the migration
has run. Without `TALLY_REPORTING_VM_URL` the gauges carry no series.

- `tally_instance_load_instances` is how many instances of a project are at
  the limit. `reason` is `cpu`, `memory` or `both`, an instance at the limit of
  both counts under `both` alone, and a project has all three series, zeros
  included.
- `tally_instance_load_disk_bps` and `tally_instance_load_network_bps` are the
  mean disk and network rate the instances of a project added up to on the
  newest measured day of its cloud, in bytes per second, read and written or in
  and out together. A project none of whose instances has a value for that day
  has no series.
- `tally_instance_load_counted_days` is how many days of the window of a cloud
  were measured under the thresholds the deployment has now, 0 where every one
  was measured under others.
- `tally_instance_load_threshold` is the settings the instances were counted
  under. `name` is the member of the report's `thresholds` or the query
  parameter the value answers to: `cpu_percent`, `memory_percent` or
  `min_seconds`.
- `tally_instance_load_projects_dropped` counts the projects the series limit
  left out.

`platform` is `openstack`. Every project with an instance at the limit or an
instance on the newest measured day of its cloud has series. They carry at
most 2,000 projects: above that, the projects with the most instances at the
limit are kept, ties broken by the higher disk rate, then by cloud and project
id, and the rest are counted in `tally_instance_load_projects_dropped`. A
`project_id` longer than 128 characters is summed under `other`. A project
with no instance at the limit and no instance on the newest measured day loses
its series on the next refresh.

A refresh that fails is logged as `could not refresh the instance load gauges`
and leaves every gauge as the last successful refresh wrote it.

The route carries no credential, so how many instances of each project run at
the limit and how much I/O they cause are readable by whatever can reach
`/metrics`, as the other gauges are.

## OpenStack collector

<!-- refdoc:begin collector -->
| Metric | Type | Labels | Help |
| --- | --- | --- | --- |
| `tally_collector_buffer_depth` | gauge | `cloud`, `platform` | Events waiting in the outbox. |
| `tally_collector_consumed_total` | counter | `cloud`, `platform`, `event_type` | Notifications mapped to an event and buffered. |
| `tally_collector_delivered_total` | counter | `cloud`, `platform` | Events the Reporting API accepted. |
| `tally_collector_delivery_errors_total` | counter | `cloud`, `platform` | Delivery attempts the Reporting API did not accept. |
| `tally_collector_oldest_buffered_seconds` | gauge | `cloud`, `platform` | Age of the oldest event waiting in the outbox, 0 when it is empty, and NaN when the buffer cannot be read. |
| `tally_collector_project_refreshes_total` | counter | `cloud`, `platform`, `outcome` | Project notifications passed on to the Reporting API, by outcome. |
| `tally_collector_skipped_total` | counter | `cloud`, `platform`, `event_type` | Notifications the mapping table produced no event for. |
| `tally_collector_unparseable_total` | counter | `cloud`, `platform` | AMQP deliveries whose body could not be parsed. |
<!-- refdoc:end collector -->

The instruments are declared in
[`internal/providers/openstack/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/metrics.go).

`cloud` and `platform` are constant labels on every series the collector owns.
`cloud` is the cloud `TALLY_OSC_CLOUD` names and `platform` is `openstack`.

`event_type` carries the oslo type off the wire. It admits 128 distinct values
and records everything past that under `other`. The bound is the collector's
own. It equals the 128 the Reporting API bounds its labels at, and the two do
not track each other.

`tally_collector_delivered_total` counts the events one answer says the
Reporting API accepted, not the events a batch carried. A resent batch is
answered as duplicates and an item the API dead-lettered was refused, so
neither counts here.

`tally_collector_oldest_buffered_seconds` is 0 while the outbox is empty and
NaN while the buffer cannot be read.

`tally_collector_project_refreshes_total` counts the project notifications a
collector with `TALLY_OSC_REFRESH_PROJECTS=true` passed on. `outcome` is one of
three values: `refreshed` for a request the Reporting API answered 200,
`refused` for one it answered with a 4xx, and `failed` for one that got no
answer or any other status. The series stays empty while the switch is off.

## Console

<!-- refdoc:begin console -->
| Metric | Type | Labels | Help |
| --- | --- | --- | --- |
| `tally_console_requests_total` | counter | `route`, `status` | Requests that passed the sign-in, by route and status code. |
| `tally_console_sign_in_refusals_total` | counter | `reason` | Requests the sign-in refused, by reason. |
<!-- refdoc:end console -->

The instruments are declared in
[`internal/console/metrics/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/console/metrics/metrics.go).

A request counts once: in `tally_console_sign_in_refusals_total` when the
sign-in refused it, and in `tally_console_requests_total` when it passed. A
refused request is not in `tally_console_requests_total`.

`route` is the route pattern of the table under
[What it serves](/reference/command-line/tally-console#what-it-serves) on the
console page, or `unmatched` for a path or method the console does not serve.
It carries no identifier, because every identifier travels in the query.

`status` is the status code. 502 is a failed Reporting API call, and 503 a
failed engine read or a stored document that does not decode.

`reason` is one of four values, each exposed at 0 from the first scrape:

- `no_credential` counts a request that carried no HTTP Basic credential.
- `cancelled` counts a request whose context ended while it waited for a bcrypt
  comparison.
- `wrong_credential` counts a credential that was compared and did not match.
- `busy` counts a request answered 503 because no comparison was free.

## OpenStack simulator

The simulator serves `GET /metrics` on its control listener while a run
publishes. What it exposes is the inventory of the simulated month, in the
shape of the OpenStack database exporter a real cloud runs beside its services,
and none of it is a `tally_` series. The
[inventory endpoint](/reference/command-line/tally-openstack-simulator#the-inventory-endpoint)
section of its page states every one of those.

## Scrape jobs

The store reads these six jobs, from
[`deploy/kubernetes/base/victoriametrics/scrape.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/victoriametrics/scrape.yaml).

<!-- refdoc:begin scrape-jobs -->
| Job | Interval | Timeout | Targets | Static labels |
| --- | --- | --- | --- | --- |
| `reporting-api` | `30s` | none | discovered, role `endpointslice`, kept by `reporting-api;http` | none |
| `openstack-db-exporter` | `300s` | `60s` | `os-db-exporter:9180` | `cloud=os-prod-eu1`, `platform=openstack` |
| `ceilometer` | `60s` | none | `ceilometer-exporter:9101` | `cloud=os-prod-eu1`, `platform=openstack` |
| `otel-collector` | `15s` | none | discovered, role `endpointslice`, kept by `otel-collector;metrics` | none |
| `openstack-collector` | `30s` | none | discovered, role `endpointslice`, kept by `openstack-collector;http` | none |
| `console` | `30s` | none | discovered, role `endpointslice`, kept by `console;ops` | none |
<!-- refdoc:end scrape-jobs -->

The static `platform` and `cloud` labels on the two OpenStack jobs put a
third-party exporter's samples in the coordinate system the
[label convention](/reference/formats/label-convention) page states. The four
in-cluster jobs set no static labels. The Reporting API's, the OTel Collector's
and the console's series are service metrics, and the OpenStack collector's
series carry `platform` and `cloud` from the process itself.

The targets and the cloud name of the two OpenStack jobs are placeholders: those
exporters run beside an OpenStack control plane rather than in this cluster. A
deployment replaces the whole file rather than patching it. Its overlay declares
a `configMapGenerator` of its own for `victoriametrics-scrape`, marked
`behavior: replace`, carrying the overlay's `scrape.yaml` with that deployment's
addresses and cloud. The dev overlay's
[`victoriametrics/scrape.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/overlays/dev/victoriametrics/scrape.yaml)
is such a file.

`up` is a series per target, so a job that discovers no target emits no `up`
series at all rather than `up == 0`. A Deployment scaled to zero, a renamed
Service, a renamed port, a removed RoleBinding and an unreachable API server all
take a discovering job off the target list instead of turning it red.

## See also

The [alert rules](/reference/observability/alert-rules) page states which of
these series are watched and what fires on them. The
[Grafana dashboards](/reference/observability/dashboards) page states which
panel reads which of them.
