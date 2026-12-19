---
title: Grafana dashboards
description: The eight provisioned Grafana dashboards, their uids, variables and every panel with the expression it reads.
quadrant: reference
audience: operator
---

# Grafana dashboards

Grafana provisions eight dashboard files from
[`deploy/kubernetes/base/grafana/dashboards`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/grafana/dashboards),
which reach the pod through a generated ConfigMap. The provider in
[`provisioning/dashboards/tally.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/grafana/provisioning/dashboards/tally.yaml)
loads them into the folder `Tally` with `disableDeletion: true` and
`allowUiUpdates: false`, so an edit or a delete in the UI is refused and the
files in the repository are what a cluster serves.

Every panel target names the datasource uid `victoriametrics`, which is fixed in
[`provisioning/datasources/vm.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/grafana/provisioning/datasources/vm.yaml)
rather than generated. That datasource points at the vmauth container in the
Grafana pod, on this pod's loopback, which carries the Prometheus read paths on
to the store and refuses everything else.

[`dashboards_test.go`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/grafana/dashboards_test.go)
pins the file set the ConfigMap ships, that every file parses, the uids and the
titles, the datasource uid on every query target, the variables the expressions
read, the refresh of the `project_id` list, the `unlimited` reading of the quota
gauges, the `state!="deleted"` filter of the two Fleet Overview count panels,
the drift note of the reconciliation dashboard, the link of the two Unattached
Volumes tables, the `project_id` query, the pairs of reserved and used
capacity and the table link of Instance Usage, the idle filter and the table
link of Network Usage, and the limit filters, the `project_id` query and the
three table links of Instance Load.

## Dashboards

A panel with no query target is listed with `none` as its expression.

<!-- refdoc:begin dashboards -->
### `fleet-overview.json`

Title `Tally / Fleet Overview`, uid `tally-fleet-overview`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |

| Panel | Type | Expression |
| --- | --- | --- |
| Resources by type and state | `barchart` | `sum by (resource_type, state) (tally_current_resources{platform=~"$platform", cloud=~"$cloud", state!="deleted"})` |
| Resource count trend | `timeseries` | `sum by (resource_type, state) (tally_current_resources{platform=~"$platform", cloud=~"$cloud", state!="deleted"})` |
| Clouds reporting | `stat` | `count(count by (cloud) (tally_current_resources))` |
| Projects (OpenStack) | `stat` | `sum(openstack_identity_projects{cloud=~"$cloud"})` |
| Top 10 projects by instance count | `table` | `topk(10, sum by (tenant_id) (openstack_nova_limits_instances_used{cloud=~"$cloud"}))` |

### `ingestion-health.json`

Title `Tally / Ingestion Health`, uid `tally-ingestion-health`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |

| Panel | Type | Expression |
| --- | --- | --- |
| Event ingest rate | `timeseries` | `sum by (cloud, source) (rate(tally_events_ingested_total{platform=~"$platform", cloud=~"$cloud"}[5m]))` |
| Dedup rate | `timeseries` | `sum by (cloud) (rate(tally_events_deduplicated_total{cloud=~"$cloud"}[5m]))` |
| Rejected events | `timeseries` | `sum by (cloud, reason) (increase(tally_events_rejected_total{cloud=~"$cloud"}[1h]))` |
| Collector buffer depth | `timeseries` | `tally_collector_buffer_depth{platform=~"$platform", cloud=~"$cloud"}` |
| Oldest buffered event age | `stat` | `tally_collector_oldest_buffered_seconds{platform=~"$platform", cloud=~"$cloud"}` |
| Projection replays | `timeseries` | `sum by (cloud) (rate(tally_projection_replays_total{cloud=~"$cloud"}[15m]))` |
| Scrape health | `stat` | `up` |

### `instance-load.json`

Title `Tally / Instance Load`, uid `tally-instance-load`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |
| `project_id` | yes | `label_values(tally_instance_load_instances, project_id)` |
| `api_base` | no | `https://api.tally.example.com` |

| Panel | Type | Expression |
| --- | --- | --- |
| Instances at the limit | `stat` | `sum(tally_instance_load_instances{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| At the CPU limit | `stat` | `sum(tally_instance_load_instances{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", reason=~"cpu\|both"})` |
| At the memory limit | `stat` | `sum(tally_instance_load_instances{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", reason=~"memory\|both"})` |
| Counted days | `stat` | `min by (cloud) (tally_instance_load_counted_days{platform=~"$platform", cloud=~"$cloud"})` |
| Newest measured day | `stat` | `min by (cloud) (tally_instance_usage_last_day_timestamp_seconds{platform=~"$platform", cloud=~"$cloud"}) * 1000` |
| Projects left out | `stat` | `tally_instance_load_projects_dropped` |
| Projects by instances at the limit | `table` | `topk(25, sum by (cloud, project_id) (tally_instance_load_instances{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"}) > 0)` |
| Projects by disk I/O | `table` | `topk(25, sum by (cloud, project_id) (tally_instance_load_disk_bps{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"}))` |
| Projects by network I/O | `table` | `topk(25, sum by (cloud, project_id) (tally_instance_load_network_bps{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"}))` |

### `instance-usage.json`

Title `Tally / Instance Usage`, uid `tally-instance-usage`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |
| `project_id` | yes | `label_values(tally_instance_usage_candidates, project_id)` |
| `api_base` | no | `https://api.tally.example.com` |

| Panel | Type | Expression |
| --- | --- | --- |
| Idle instances | `stat` | `sum(tally_instance_usage_candidates{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", finding="idle"})` |
| Oversized instances | `stat` | `sum(tally_instance_usage_candidates{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", finding="oversized"})` |
| Unmeasured instances | `stat` | `sum(tally_instance_usage_candidates{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", finding="unmeasured"})` |
| Rated cost of idle and oversized instances | `stat` | `sum by (finding, currency) (tally_instance_usage_cost{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| Newest measured day | `stat` | `min by (cloud) (tally_instance_usage_last_day_timestamp_seconds{platform=~"$platform", cloud=~"$cloud"}) * 1000` |
| Projects left out | `stat` | `tally_instance_usage_projects_dropped` |
| Projects by cost of idle and oversized instances | `table` | `topk(25, sum by (cloud, project_id, currency) (tally_instance_usage_cost{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"}))` |
| Reserved and used vCPUs | `timeseries` | `sum by (cloud, project_id) (tally_instance_usage_reserved_vcpus{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| Reserved and used vCPUs | `timeseries` | `sum by (cloud, project_id) (tally_instance_usage_used_vcpus{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| Reserved and used memory | `timeseries` | `sum by (cloud, project_id) (tally_instance_usage_reserved_ram_gb{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| Reserved and used memory | `timeseries` | `sum by (cloud, project_id) (tally_instance_usage_used_ram_gb{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |

### `network-usage.json`

Title `Tally / Network Usage`, uid `tally-network-usage`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |
| `project_id` | yes | `label_values(tally_network_resources, project_id)` |
| `api_base` | no | `https://api.tally.example.com` |

| Panel | Type | Expression |
| --- | --- | --- |
| Floating IPs | `stat` | `sum(tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", kind="floating_ip"})` |
| Routers | `stat` | `sum(tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", kind="router"})` |
| Idle floating IPs | `stat` | `sum(tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", kind="floating_ip", finding=~"unbound\|silent"})` |
| Idle routers | `stat` | `sum(tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", kind="router", finding=~"unbound\|silent"})` |
| Unmeasured resources | `stat` | `sum(tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", finding="unmeasured"})` |
| Newest measured day | `stat` | `min by (cloud) (tally_network_last_day_timestamp_seconds{platform=~"$platform", cloud=~"$cloud"}) * 1000` |
| Last network listing | `stat` | `min by (cloud) (tally_network_observed_timestamp_seconds{platform=~"$platform", cloud=~"$cloud"}) * 1000` |
| Projects by idle floating IPs | `table` | `topk(25, sum by (cloud, project_id) (tally_network_resources{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id", kind="floating_ip", finding=~"unbound\|silent"}) > 0)` |
| Sent bytes per project | `timeseries` | `sum by (cloud, project_id) (tally_network_sent_bytes{platform=~"$platform", cloud=~"$cloud", project_id=~"$project_id"})` |
| Sent bytes per cloud | `timeseries` | `sum by (cloud) (tally_network_sent_bytes{platform=~"$platform", cloud=~"$cloud"})` |
| Floating IPs and routers held per cloud | `timeseries` | `sum by (cloud) (tally_network_resources{platform=~"$platform", cloud=~"$cloud", kind="floating_ip"})` |
| Floating IPs and routers held per cloud | `timeseries` | `sum by (cloud) (tally_network_resources{platform=~"$platform", cloud=~"$cloud", kind="router"})` |

### `project-drilldown.json`

Title `Tally / Project Drilldown`, uid `tally-project-drilldown`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |
| `project_id` | no | `label_values(openstack_nova_limits_instances_used, tenant_id)` |
| `api_base` | no | `https://api.tally.example.com` |

| Panel | Type | Expression |
| --- | --- | --- |
| Resources by type | `timeseries` | `count(openstack_nova_server_status{cloud=~"$cloud", tenant_id=~"$project_id"})` |
| Resources by type | `timeseries` | `count(openstack_cinder_volume_status{cloud=~"$cloud", tenant_id=~"$project_id"})` |
| Resources by type | `timeseries` | `count(openstack_neutron_floating_ip{cloud=~"$cloud", project_id=~"$project_id"})` |
| Resources by type | `timeseries` | `count(openstack_neutron_router{cloud=~"$cloud", project_id=~"$project_id"})` |
| Resources by type | `timeseries` | `count(openstack_glance_image_bytes{cloud=~"$cloud", tenant_id=~"$project_id"})` |
| Resources by type | `timeseries` | `count(openstack_loadbalancer_loadbalancer_status{cloud=~"$cloud", project_id=~"$project_id"})` |
| Volume capacity | `timeseries` | `sum(openstack_cinder_volume_gb{cloud=~"$cloud", tenant_id=~"$project_id"})` |
| Quota usage | `gauge` | `sum(openstack_nova_limits_instances_used{cloud=~"$cloud", tenant_id=~"$project_id"} and (openstack_nova_limits_instances_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0)) / (sum(openstack_nova_limits_instances_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0) > 0) or (max(openstack_nova_limits_instances_max{cloud=~"$cloud", tenant_id=~"$project_id"}) == -1)` |
| Quota usage | `gauge` | `sum(openstack_nova_limits_vcpus_used{cloud=~"$cloud", tenant_id=~"$project_id"} and (openstack_nova_limits_vcpus_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0)) / (sum(openstack_nova_limits_vcpus_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0) > 0) or (max(openstack_nova_limits_vcpus_max{cloud=~"$cloud", tenant_id=~"$project_id"}) == -1)` |
| Quota usage | `gauge` | `sum(openstack_nova_limits_memory_used{cloud=~"$cloud", tenant_id=~"$project_id"} and (openstack_nova_limits_memory_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0)) / (sum(openstack_nova_limits_memory_max{cloud=~"$cloud", tenant_id=~"$project_id"} >= 0) > 0) or (max(openstack_nova_limits_memory_max{cloud=~"$cloud", tenant_id=~"$project_id"}) == -1)` |
| Recent lifecycle activity | `timeseries` | `sum by (event_type) (rate(tally_events_ingested_total{cloud=~"$cloud"}[5m]))` |

### `reconciliation-drift.json`

Title `Tally / Reconciliation Drift`, uid `tally-reconciliation-drift`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |

| Panel | Type | Expression |
| --- | --- | --- |
| Reconciled resources by action | `timeseries` | `sum by (cloud, action) (increase(tally_sync_resources_reconciled_total{cloud=~"$cloud"}[1h]))` |
| Sync errors | `timeseries` | `sum by (cloud) (increase(tally_sync_errors_total{cloud=~"$cloud"}[1h]))` |
| Sync runs by status | `stat` | `sum by (cloud, status) (increase(tally_sync_runs_total{cloud=~"$cloud"}[6h]))` |
| Drift interpretation | `text` | none |

### `unattached-volumes.json`

Title `Tally / Unattached Volumes`, uid `tally-unattached-volumes`.

| Variable | Multi | Query |
| --- | --- | --- |
| `platform` | yes | `label_values(tally_current_resources, platform)` |
| `cloud` | yes | `label_values(tally_current_resources{platform=~"$platform"}, cloud)` |
| `api_base` | no | `https://api.tally.example.com` |

| Panel | Type | Expression |
| --- | --- | --- |
| Unattached volumes | `stat` | `sum(tally_unattached_volumes{platform=~"$platform", cloud=~"$cloud"})` |
| Unattached capacity | `stat` | `sum(tally_unattached_volume_size_gb{platform=~"$platform", cloud=~"$cloud"})` |
| Rated cost since unattached | `stat` | `sum by (currency) (tally_unattached_volume_cost{platform=~"$platform", cloud=~"$cloud"})` |
| Threshold in days | `stat` | `tally_unattached_volume_min_days` |
| Projects left out | `stat` | `tally_unattached_volume_projects_dropped` |
| Projects by unattached capacity | `table` | `topk(25, sum by (cloud, project_id) (tally_unattached_volume_size_gb{platform=~"$platform", cloud=~"$cloud"}))` |
| Projects by rated cost | `table` | `topk(25, sum by (cloud, project_id, currency) (tally_unattached_volume_cost{platform=~"$platform", cloud=~"$cloud"}))` |
| Unattached capacity trend | `timeseries` | `sum by (cloud) (tally_unattached_volume_size_gb{platform=~"$platform", cloud=~"$cloud"})` |
<!-- refdoc:end dashboards -->

## What each panel needs

Each panel reads the series of one source, and a source reaches the store
through one scrape job or push.

| Source | Scrape job or push | Panels |
| --- | --- | --- |
| The Reporting API's `tally_` series | `reporting-api` | Fleet Overview: Resources by type and state, Resource count trend, Clouds reporting. Ingestion Health: Event ingest rate, Dedup rate, Rejected events, Projection replays. Project Drilldown: Recent lifecycle activity. Reconciliation Drift: Reconciled resources by action, Sync errors, Sync runs by status, and Drift interpretation, a text panel that reads no series. The `platform` and `cloud` variables of every dashboard. |
| The OpenStack collector's `tally_collector_*` series | `openstack-collector` | Ingestion Health: Collector buffer depth, Oldest buffered event age. |
| The database exporter's `openstack_*` series | `openstack-db-exporter`, or the simulator on a dev cluster | Fleet Overview: Projects (OpenStack), Top 10 projects by instance count. Project Drilldown: Resources by type, Volume capacity, Quota usage, and its `project_id` variable. |
| The store's own `up` series | every scrape job | Ingestion Health: Scrape health. |
| The Reporting API's `tally_unattached_volume*` series | `reporting-api` | Unattached Volumes: every panel. Rated cost since unattached and Projects by rated cost need `TALLY_REPORTING_ENGINE_DB_URL` as well, and stay empty without it. |
| The Reporting API's `tally_instance_usage_*` series | `reporting-api` | Instance Usage: every panel, and its `project_id` variable. The Reporting API exports them with `TALLY_REPORTING_VM_URL` set, from the first refresh after a day was measured. Rated cost of idle and oversized instances and Projects by cost of idle and oversized instances need `TALLY_REPORTING_ENGINE_DB_URL` as well, and stay empty without it. |
| The Reporting API's `tally_instance_load_*` series | `reporting-api` | Instance Load: every panel but Newest measured day, which reads `tally_instance_usage_last_day_timestamp_seconds`, and its `project_id` variable. The Reporting API exports them with `TALLY_REPORTING_VM_URL` set, from the first refresh after a day was measured. An instance counts only on the days measured under the load thresholds the deployment has now. |
| The Reporting API's `tally_network_*` series | `reporting-api` | Network Usage: every panel, and its `project_id` variable. The counts and Last network listing follow from the first sync of a cloud that sets `observe_network`. Newest measured day needs `TALLY_REPORTING_VM_URL` as well, and Sent bytes per project and Sent bytes per cloud need it and the `egress` expression of the [usage queries file](/reference/configuration/usage-queries-file); each stays empty without them. |

A deployment that runs notifications and reconciliation without the database
exporter has every panel of the third row empty, and an empty `project_id` list
on Project Drilldown.
On a dev cluster,
[fill the dashboards](/how-to/observability/fill-the-dashboards) pushes those
series.

## Variables

Every dashboard carries `platform` and `cloud`. Both are read off
`tally_current_resources`, `cloud` narrowed by whatever `platform` is set to,
and both are multi-select with an `All` option whose value is `.*`.

`project-drilldown.json` carries two more. `project_id` is read off the
`tenant_id` label of `openstack_nova_limits_instances_used`, which the exporter
reports once per project, and it is read again on every change of the time
range (`refresh: 2`). `api_base` is a textbox rather than a query, and the panel
link of `Recent lifecycle activity` is built from it: it opens
`GET /api/v1/events` for the selected project. Its default is
`https://api.tally.example.com`, the base's placeholder hostname. A reader sets
it to the hostname the overlay publishes the Reporting API under, with the port
where the Gateway is not on 443; on the dev overlay that is
`https://api.tally.127-0-0-1.nip.io:8443`.

`unattached-volumes.json` carries `api_base` too, with the same default. The
data link of each row of `Projects by unattached capacity` and
`Projects by rated cost` is built from it and opens
`GET /api/v1/reports/unattached-volumes` for the row's cloud and project. That
route takes a `read_all` token, so a browser that follows the link without one
is answered 401.

`instance-usage.json` carries `project_id` and `api_base`. Its `project_id` is
multi-select with an `All` option, like `cloud`, and is read off
`tally_instance_usage_candidates`, so it lists the projects the gauges carry.
The data link of each row of `Projects by cost of idle and oversized instances`
opens `GET /api/v1/reports/instance-usage` for the row's cloud and project,
under the same `read_all` token.

`network-usage.json` carries `project_id` and `api_base` as well. Its
`project_id` is multi-select with an `All` option and is read off
`tally_network_resources`. The data link of each row of
`Projects by idle floating IPs` opens `GET /api/v1/reports/network-usage` for
the row's cloud and project, which lists the project's unbound and silent
floating IPs and routers, under the same `read_all` token. The panels that
count idle resources match `finding=~"unbound|silent"`, the two findings that
list serves when it names none. `Sent bytes per cloud` and
`Floating IPs and routers held per cloud` leave `project_id` out and sum every
project of the cloud.

`instance-load.json` carries `project_id` and `api_base` as well. Its
`project_id` is multi-select with an `All` option and is read off
`tally_instance_load_instances`, which every project with an instance at the
limit or an instance on the newest measured day carries. The data link of each
row of `Projects by instances at the limit` opens
`GET /api/v1/reports/instance-load` for the row's cloud and project. Those of
`Projects by disk I/O` and `Projects by network I/O` open
`GET /api/v1/reports/instance-load/io` for the row's cloud and project with
`by=disk` and `by=network`, which ranks the project's instances by that rate.
All three take a `read_all` token. `At the CPU limit` matches
`reason=~"cpu|both"` and `At the memory limit` matches `reason=~"memory|both"`,
because the gauge counts an instance at the limit of both under `both` alone.
`Counted days` and `Newest measured day` leave `project_id` out.

## See also

The [metrics](/reference/observability/metrics) page states every `tally_`
series these panels read. The
[alert rules](/reference/observability/alert-rules) page states what fires on
them.
