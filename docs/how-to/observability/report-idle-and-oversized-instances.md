---
title: Report idle and oversized instances
description: Apply both schema chains, point the Reporting API at VictoriaMetrics, read the OpenStack instances that use less than they reserve with what they were rated, choose the thresholds, measure past days, and open the Tally / Instance Usage dashboard.
quadrant: how-to
audience: operator
---

# Report idle and oversized instances

This guide takes a deployment from the two schema chains to a filled
`Tally / Instance Usage` dashboard. At the end the Reporting API measures once
a day what each OpenStack instance used of the size it reserves, lists the
instances that were idle or are larger than their consumption with what the
engine rated of them, and exports the sums per project to `/metrics`. Tally
reports the instances and leaves them as they are: stopping or resizing one
stays with the project that owns it. The operations are stated on the
[Reporting API endpoints](/reference/api/reporting-api) page, and the gauges on
the [metrics](/reference/observability/metrics#instance-usage-gauges) page.

## Before you start

- The connection strings of both databases, in `TALLY_REPORTING_DB_URL` and
  `TALLY_ENGINE_DB_URL`, and `tally-reporting-admin` and `tally-engine` at the
  version the services run.
- Ceilometer samples of the instances in VictoriaMetrics, with the labels
  `cloud` and `resource_id`, as
  [publish metrics over OTLP](/how-to/observability/publish-metrics-over-otlp)
  or
  [scrape the OpenStack exporters](/how-to/observability/scrape-the-openstack-exporters)
  brings them there: CPU, memory, network and disk.
- A Reporting API that names the engine database in
  `TALLY_REPORTING_ENGINE_DB_URL` and leaves `TALLY_METRICS_ENABLED` at `true`.
  Without the engine database the report lists the instances with no cost.
- `tally-engine tick` running on its schedule with
  `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` above 0 and
  `TALLY_ENGINE_TO_DATE_RECORD_TYPES` at its default `instance`, so that every
  tick stores what each instance cost in the running month.
- A `read_all` or `admin` token for the Reporting API in `TALLY_TOKEN`, the
  API's address in `TALLY_API`, and `curl` and `jq` on the machine.
  [Issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials)
  issues one.
- The Grafana dashboards installed, as
  [install the Grafana dashboards](/how-to/observability/install-the-grafana-dashboards)
  sets them up, and `kubectl` against the cluster.

## Apply both chains

1. Apply the reporting chain, then the engine chain, before the images that
   expect them:

   ```sh
   tally-reporting-admin migrate
   tally-engine migrate
   ```

   ```text
   applied migration 15
   applied migration 9
   ```

   Reporting migration 15 adds the tables of the daily measurement. Engine
   migration 9 adds the table a cost snapshot stores the rated records of the
   live instances in. A chain further behind prints the migrations before these
   as well, and [migrate both databases](/how-to/engine/migrate-both-databases)
   covers the order, the roles and a failed apply.

   Migration 9 fills nothing in for the snapshots that are stored already. Where
   last month has no completed run yet, an instance whose window starts in last
   month is listed with `costs` empty and `cost_through` null until that run
   completes.

## Turn the measurement on

1. Point the Reporting API at VictoriaMetrics. The base manifests carry this
   value:

   ```sh
   TALLY_REPORTING_VM_URL=http://victoriametrics:8428
   ```

   Without the variable nothing is measured, the gauges have no series, and the
   three operations answer 404.

2. Check that the store holds the CPU series under the name the queries read,
   and note the `resource_id` it carries:

   ```sh
   kubectl -n tally port-forward svc/victoriametrics 8428:8428 &
   curl -sS 'http://127.0.0.1:8428/api/v1/query' \
     --data-urlencode 'query=topk(1, ceilometer_cpu_total{cloud="os-prod-eu1"})' \
     | jq '.data.result[0].metric'
   ```

   ```json
   {
     "__name__": "ceilometer_cpu_total",
     "cloud": "os-prod-eu1",
     "platform": "openstack",
     "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
     "resource_id": "0b8e2c1a-5d3f-4e7a-9c6b-2f1d0e8a7b6c",
     "resource_type": "instance"
   }
   ```

   `null` means that the store holds no such series. Where Ceilometer names its
   meters otherwise, `cpu` and `memory_usage` for example, copy the file on the
   [usage queries file](/reference/configuration/usage-queries-file) page,
   change the names in it, mount it, and name it:

   ```sh
   TALLY_REPORTING_USAGE_QUERIES=/etc/tally/usage-queries.yaml
   ```

   Do the same for network series that are named by a Neutron port id. The
   embedded query finds no instance in those, and
   [the OpenStack metrics pipeline](/explanation/the-openstack-metrics-pipeline#what-the-resource-id-names)
   says why.

3. Restart the Reporting API and read its log. A pass runs at start and then
   once an hour. It measures the days of the report window that are missing,
   the oldest first, and leaves a day alone until two hours after it ended. The
   days before the first instance event of a cloud are not measured, so on a
   cloud you connected just now, run the sync of
   [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) first: it books the
   instances that are older than the connection, with the day each was created.
   The pass after the sync measures a day again that an earlier one recorded
   without them. Each measured day is one line of the log:

   ```sh
   kubectl -n tally logs deploy/reporting-api | grep 'instance usage'
   ```

   ```json
   {"time":"2026-12-16T09:02:44.108Z","level":"INFO","msg":"measured instance usage","service":"tally-reporting","cloud":"os-prod-eu1","day":"2026-11-16","instances":1184}
   {"time":"2026-12-16T09:02:51.730Z","level":"INFO","msg":"measured instance usage","service":"tally-reporting","cloud":"os-prod-eu1","day":"2026-11-17","instances":1191}
   ```

4. Read `too few CPU samples for days with active instances` as a gap in the
   metrics rather than in the instances. The store held CPU samples for less
   than half of each of those days, so the report knows nothing of them and
   judges the instances without them. The next pass tries them again.

## Read the instances and the sums

1. List the instances. `days` is the length of the window, and leaving it out
   applies the deployment's:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-usage?cloud=os-prod-eu1&days=30&limit=1" | jq .
   ```

   ```json
   {
     "as_of": "2026-12-16T09:30:00.117352094Z",
     "days": 30,
     "items": [
       {
         "active_seconds": 2592000,
         "cloud": "os-prod-eu1",
         "cost_through": "2026-12-16T00:00:00Z",
         "costs": [
           {
             "amount": 172.80,
             "currency": "EUR"
           }
         ],
         "finding": "idle",
         "flavor": "m1.xlarge",
         "mean_cpu_percent": 1.8342,
         "mean_memory_percent": 19.7713,
         "measured_days": 30,
         "peak_cpu_percent": 3.2610,
         "peak_disk_bps": 1874.0933,
         "peak_memory_percent": 21.0045,
         "peak_network_bps": 2210.4187,
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "ram_gb": 16.0000,
         "resource_id": "0b8e2c1a-5d3f-4e7a-9c6b-2f1d0e8a7b6c",
         "shutoff_seconds": 0,
         "state": "active",
         "vcpus": 8.0000,
         "window_from": "2026-11-16T00:00:00Z",
         "window_to": "2026-12-16T00:00:00Z"
       }
     ],
     "next_cursor": "WyJvcy1wcm9kLWV1MSIsIjBiOGUyYzFhLTVkM2YtNGU3YS05YzZiLTJmMWQwZThhN2I2YyJd",
     "thresholds": {
       "idle_cpu_percent": 5,
       "idle_disk_bps": 10240,
       "idle_network_bps": 10240,
       "oversized_cpu_percent": 30,
       "oversized_memory_percent": 50
     }
   }
   ```

   The window ends with the newest measured day of the cloud, and the `peak_`
   members are the busiest hour inside it. `costs` holds the base rated amounts
   of that window, before the discounts and kickbacks a statement applies, and
   `cost_through` is how far they reach. Pass `next_cursor` back as `cursor` for
   the next page.

2. List the instances the report could not judge with `finding=unmeasured`.
   Those are left out of a request that names no finding. A `null` in a `peak_`
   member names the series that is missing.

3. Expect no item for an instance that was created, shelved or in `error`
   inside the window. It is judged once it was active or shut off on every
   measured day of the window. A cloud with fewer than half of the days of the
   window measured has no item either.

4. Sum the instances per project:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-usage/projects?cloud=os-prod-eu1&days=30" | jq '.items[0]'
   ```

   ```json
   {
     "cloud": "os-prod-eu1",
     "idle": {
       "costs": [
         {
           "amount": 259.20,
           "currency": "EUR"
         }
       ],
       "instances": 2,
       "ram_gb": 24.0000,
       "vcpus": 12.0000
     },
     "oversized": {
       "costs": [],
       "instances": 0,
       "ram_gb": 0.0000,
       "vcpus": 0.0000
     },
     "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
     "unmeasured": 1
   }
   ```

   The sums read at most 10,000 instances. Above that the answer is 422
   `urn:tally:error:result_too_large`: name a `cloud` or a `project_id` to
   narrow the request.

5. Read what one project reserved and used per day, for a project that says it
   needs its capacity on some days:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-usage/trend?cloud=os-prod-eu1&project_id=4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e&days=90" | jq -c '.items[]'
   ```

   ```json
   {"day":"2026-12-14","instances":9,"reserved_ram_gb":104.0000,"reserved_vcpus":44.0000,"unmeasured_instances":1,"used_ram_gb":51.3367,"used_vcpus":6.1208}
   {"day":"2026-12-15","instances":9,"reserved_ram_gb":104.0000,"reserved_vcpus":44.0000,"unmeasured_instances":1,"used_ram_gb":52.0021,"used_vcpus":7.9415}
   ```

   A day without an item was not measured. `unmeasured_instances` above 0 says
   that the used values are lower than what the project used.

6. Expect 403 for a `project` token. The answers carry rated cost, which has no
   project-scoped view.

## Choose the thresholds

1. Try a threshold on a request before you set it. Every one has a query
   parameter of the same name, and the answer names what it applied:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-usage/projects?idle_cpu_percent=10&idle_network_bps=51200" \
     | jq '[.items[].idle.instances] | add'
   ```

   An instance is idle when its busiest hour stays below the CPU, the network
   and the disk threshold alike, and oversized when its busiest hour of CPU and
   of memory stays below the other two. A value equal to a threshold is not
   below it. One busy hour in the window takes an instance off the report, so
   a longer window finds fewer instances and finds them with more certainty. A
   day before an instance was enlarged is held to the size it had then, and the
   day of a resize to the smaller of the two, so one that was full before is not
   called oversized.

2. Set the values you settled on in the environment of the Reporting API. They
   apply to a request that names none and to the gauges:

   ```sh
   TALLY_REPORTING_INSTANCE_USAGE_DAYS=30
   TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT=5
   TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS=10240
   TALLY_REPORTING_INSTANCE_IDLE_DISK_BPS=10240
   TALLY_REPORTING_INSTANCE_OVERSIZED_CPU_PERCENT=30
   TALLY_REPORTING_INSTANCE_OVERSIZED_MEMORY_PERCENT=50
   ```

   These are the defaults. The
   [Reporting API settings](/reference/configuration/tally-reporting) page
   states the bounds of each, and `TALLY_REPORTING_INSTANCE_USAGE_RETENTION_DAYS`,
   which is how long the measured days are kept for the trend.

3. Leave `TALLY_ENGINE_TO_DATE_RECORD_TYPES` at `instance` on the engine. Set
   to the empty string, the engine stores no rated record of the running month,
   and `cost_through` ends with the last month a completed run covers.

## Measure past days

1. Measure the days before the window when you want a trend that reaches
   further back, and measure a day again after its samples or its events were
   corrected. The pass does neither. The one day it measures again is a day the
   sync has since booked an older instance for:

   ```sh
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 tally-reporting-admin measure-instance-usage \
     --cloud os-prod-eu1 --from 2026-10-01 --to 2026-10-04
   ```

   ```text
   measured 2026-10-01: 1102 instances
   measured 2026-10-02: 1107 instances
   skipped 2026-10-03: too few CPU samples
   ```

   `--from` must not be before the day of the first instance event of the cloud,
   so run the sync first here too. `--to` is exclusive. A measured day replaces
   what was stored for it, and a skipped one leaves it. VictoriaMetrics must
   still hold the samples, and the base keeps 13 months of them. The next pass
   deletes a day that is older than
   `TALLY_REPORTING_INSTANCE_USAGE_RETENTION_DAYS`, 400 by default.

2. On a dev cluster, measure the simulated month by hand. Its instances were
   active in July 2026 and the pass looks at the last 14 days, so it warns
   `too few CPU samples for days with active instances` for `os-sim` once an
   hour. The samples of July are in the store once
   [a simulated month](/how-to/simulator/run-a-month) has gone out:

   ```sh
   kubectl --context kind-tally -n tally port-forward svc/victoriametrics 8428:8428 &
   export TALLY_REPORTING_DB_URL='postgres://tally:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_reporting?sslmode=disable'
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 go run ./cmd/tally-reporting-admin \
     measure-instance-usage --cloud os-sim --from 2026-07-01 --to 2026-08-01
   ```

   The report over the 14 days that end with July then lists three idle and
   three oversized instances. With the simulator's held-back switch on, it
   counts 15 unmeasured ones beside them: instances whose delete notification is
   held back, so they stay `active` without samples.

## Open the dashboard

1. Open `Tally / Instance Usage` in the folder `Tally` and set the
   `Reporting API` textbox, the variable `api_base`, to the address the
   Reporting API is published under, for example
   `https://api.tally.127-0-0-1.nip.io:8443` on the dev overlay.

2. Follow the link of a row of the project table to the instances of that
   project. The browser sends no token, so the link answers 401; send the same
   URL with `curl` and the token as above.

## Check the result

1. Reach the Reporting API's `/metrics` inside the cluster and read the end of
   the newest measured day per cloud:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -s http://127.0.0.1:8082/metrics | grep '^tally_instance_usage_last_day_timestamp_seconds'
   ```

   ```text
   tally_instance_usage_last_day_timestamp_seconds{cloud="os-prod-eu1",platform="openstack"} 1.7973792e+09
   ```

   The value is the midnight after that day, so it lies less than 26 hours and
   the time to the next pass and refresh behind the clock. A value that stays
   behind is a pass that fails or finds too few samples: read the log for
   `could not measure instance usage` and for `too few CPU samples for days with
   active instances`. The gauges follow a newly measured day within
   `TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S` seconds, 3,600 by default. Stop the
   port-forwards with `kill %1 %2`.

2. Call the list without `days` and check that it answers 200 with `days` and
   `thresholds` at the values you set.

3. Check that the stat panels of the dashboard carry values. `Unmeasured
   instances` above 0 is an instance whose samples are missing, and `Projects
   left out` above 0 means more than 2,000 projects hold instances: the other
   panels leave those projects out, and the Reporting API still lists their
   instances.
