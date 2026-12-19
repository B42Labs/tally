---
title: Report instances at the limit
description: Apply reporting migration 18, set the load thresholds and the duration, list the OpenStack instances that run at the limit of their CPU or memory, sum them per project, rank the instances of a project by disk and network rate, and open the Tally / Instance Load dashboard.
quadrant: how-to
audience: operator
---

# Report instances at the limit

This guide takes a deployment that measures its instances to a filled
`Tally / Instance Load` dashboard. At the end the daily measurement counts how
long each OpenStack instance ran above a share of its vCPUs and of its memory,
the Reporting API lists the instances whose time above adds up to more than a
duration over the window, ranks the instances of a project by their disk and
network rate, and exports the sums per project to `/metrics`. Tally reports
the instances and leaves them as they are: resizing one or asking after its
work stays with the project that owns it. The operations are stated on the
[Reporting API endpoints](/reference/api/reporting-api) page, and the gauges on
the [metrics](/reference/observability/metrics#instance-load-gauges) page.

## Before you start

- A Reporting API that measures the instances, as
  [report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances)
  sets up, with `TALLY_REPORTING_VM_URL` set and `TALLY_METRICS_ENABLED` at
  `true`.
- The connection string of the reporting database in `TALLY_REPORTING_DB_URL`,
  and `tally-reporting-admin` at the version the services run.
- A `read_all` or `admin` token for the Reporting API in `TALLY_TOKEN`, the
  API's address in `TALLY_API`, and `curl` and `jq` on the machine.
  [Issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials)
  issues one.
- The Grafana dashboards installed, as
  [install the Grafana dashboards](/how-to/observability/install-the-grafana-dashboards)
  sets them up, and `kubectl` against the cluster.

## Apply the migration

1. Apply the reporting chain before the image that expects it:

   ```sh
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 18
   ```

   Reporting migration 18 adds to each measured day the time each instance
   spent above the two thresholds, the mean disk and network rate of the day,
   and the thresholds the day was measured under. The engine chain does not
   change. [Migrate both databases](/how-to/engine/migrate-both-databases)
   covers the order and a failed apply.

2. Expect no instance at the limit right after the upgrade. The days measured
   before the migration carry no thresholds, and so do the days a pod of the
   previous release measures during a rolling upgrade, so the report counts
   none of them. The pass measures each new day under the thresholds, and
   [change a threshold](#change-a-threshold) measures the earlier days again.

## Set the thresholds and the duration

1. Set the three values in the environment of the Reporting API. These are the
   defaults:

   ```sh
   TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT=90
   TALLY_REPORTING_INSTANCE_LOAD_MEMORY_PERCENT=90
   TALLY_REPORTING_INSTANCE_LOAD_MIN_S=86400
   ```

   When a day is measured, every five-minute step on which the CPU of an
   instance was above 90 % of its vCPUs counts 300 seconds, at most the time
   the instance was active that day. The memory counts the same way against
   its memory. The size is the smallest the instance had that day, so the day
   of a resize is held to the smaller flavor. An instance is at the limit when
   one of its two sums over the window is above the duration, more than a day
   by default.

2. Set the two thresholds in the environment of `tally-reporting-admin` as well,
   to the same values. `measure-instance-usage` counts under its own
   environment, and a day it measures under other values does not count.

3. Restart the Reporting API. The window is
   `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, the one the instance usage report
   judges over. The
   [Reporting API settings](/reference/configuration/tally-reporting) page
   states the bounds of each value.

## List the instances at the limit

1. List the instances. `days` and `min_seconds` default to the deployment's
   values, and the answer names what it applied:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-load?cloud=os-prod-eu1&limit=1" | jq .
   ```

   ```json
   {
     "days": 30,
     "items": [
       {
         "active_seconds": 2592000,
         "cloud": "os-prod-eu1",
         "counted_days": 30,
         "cpu_seconds_above": 2246400,
         "cpu_share_percent": 86.6667,
         "flavor": "c1.large",
         "memory_seconds_above": 0,
         "memory_share_percent": 0.0000,
         "peak_cpu_percent": 99.8120,
         "peak_memory_percent": 61.2044,
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "ram_gb": 8.0000,
         "resource_id": "2c7f1e9a-4b3d-4f8e-a6c1-0d9b8e7f6a5c",
         "state": "active",
         "vcpus": 4.0000,
         "window_from": "2026-11-16T00:00:00Z",
         "window_to": "2026-12-16T00:00:00Z"
       }
     ],
     "min_seconds": 86400,
     "next_cursor": "WyJvcy1wcm9kLWV1MSIsIjJjN2YxZTlhLTRiM2QtNGY4ZS1hNmMxLTBkOWI4ZTdmNmE1YyJd",
     "thresholds": {
       "cpu_percent": 90,
       "memory_percent": 90
     }
   }
   ```

   The window ends with the newest measured day of the cloud. `counted_days` is
   how many of its days were measured under the thresholds the deployment has
   now, and the seconds, the shares and the peaks are taken over those days
   alone. A share is the time above as a percentage of the counted days. Pass
   `next_cursor` back as `cursor` for the next page.

2. Read a `null` in `cpu_seconds_above` or `memory_seconds_above` as a series
   the metrics store did not hold for that instance on any counted day. The
   other sum still lists it.

3. Try another duration on a request before you set it, `min_seconds=0` for
   every instance that was above a threshold at all:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-load?cloud=os-prod-eu1&min_seconds=0&limit=1000" \
     | jq '.items | length'
   ```

   The thresholds take no query parameter. They are fixed when a day is
   measured, so a request cannot apply others.

## Sum them per project

1. Count the instances at the limit per project:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-load/projects?cloud=os-prod-eu1" | jq '.items[0]'
   ```

   ```json
   {
     "both": 1,
     "cloud": "os-prod-eu1",
     "cpu": 3,
     "memory": 0,
     "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e"
   }
   ```

   Each instance counts once: under `both` when both of its sums are above the
   duration, and otherwise under the one that is. The counts add up to the
   items of the list with the same parameters. A project with no instance at
   the limit has no item.

2. Name a `cloud` or a `project_id` when the answer is 422
   `urn:tally:error:result_too_large`. The sums read at most 10,000 instances.

## Rank the instances of a project by I/O

1. Rank the instances of one project by the mean rate of their disk:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/instance-load/io?cloud=os-prod-eu1&project_id=4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e&limit=1" \
     | jq .
   ```

   ```json
   {
     "by": "disk",
     "days": 30,
     "items": [
       {
         "cloud": "os-prod-eu1",
         "flavor": "c1.large",
         "mean_disk_bps": 14680064.0000,
         "mean_network_bps": 524288.0000,
         "measured_days": 30,
         "peak_disk_bps": 52428800.0000,
         "peak_network_bps": 2097152.0000,
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "resource_id": "2c7f1e9a-4b3d-4f8e-a6c1-0d9b8e7f6a5c",
         "state": "active",
         "window_from": "2026-11-16T00:00:00Z",
         "window_to": "2026-12-16T00:00:00Z"
       }
     ]
   }
   ```

   The disk rate is the bytes read and written together, and the network rate
   the bytes in and out together. A mean is taken over the days of the window
   that hold one, `measured_days` of them, and a peak is the busiest hour of
   the window. `by=network` ranks by the network rate instead. Both `cloud` and
   `project_id` are required, and `limit` cuts the answer at up to 1,000
   instances, 100 by default.

2. Read the ranking beside the list. It counts every measured day of the
   window, whatever thresholds the day was measured under, and leaves out an
   instance without a day that holds the mean it is ranked by. A project
   nothing is known of answers `items: []`.

## Change a threshold

1. Set the new value on the Reporting API and on `tally-reporting-admin`, and
   restart the Reporting API. From then on, the days measured under the old
   value add nothing: `counted_days` drops to 0 and grows by one with each day
   the pass measures. A changed duration applies at once, because it is
   applied when the report is read.

2. Measure the days of the window again under the new value, so that they
   count without waiting:

   ```sh
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 tally-reporting-admin measure-instance-usage \
     --cloud os-prod-eu1 --from 2026-11-16 --to 2026-12-16
   ```

   ```text
   measured 2026-11-16: 1186 instances
   measured 2026-11-17: 1191 instances
   ```

   A measured day replaces what was stored for it, the instance usage of the
   day included, and VictoriaMetrics must still hold its samples.
   [Report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances#measure-past-days)
   says how to reach the store and which days the command refuses. The same
   command counts the days measured before migration 18.

## Open the dashboard

1. Open `Tally / Instance Load` in the folder `Tally` and set the
   `Reporting API` textbox, the variable `api_base`, to the address the
   Reporting API is published under, for example
   `https://api.tally.127-0-0-1.nip.io:8443` on the dev overlay.

2. Read `Counted days` before the counts. A cloud with fewer counted days than
   the window has days measured under other thresholds, or days not measured
   yet, and its counts cover fewer days.

3. Follow the link of a row of a project table. `Projects by instances at the
   limit` opens the list of the project, and the two I/O tables open its
   ranking by disk and by network. The browser sends no token, so a link
   answers 401; send the same URL with `curl` and the token as above.

## Drill the report on a dev cluster

The simulator makes one instance of a month saturated: it uses 97 % of its
vCPUs around the clock, 95 % of its memory and 8 MiB/s of disk each way.
[The simulated OpenStack world](/explanation/the-simulated-openstack-world#the-usage)
says which instance takes which profile.

1. Run July 2026 against the dev cluster, as
   [run a simulated month](/how-to/simulator/run-a-month) does, and wait until
   it has gone out:

   ```sh
   make up
   make simulator-up SIM_PERIOD=2026-07
   ```

2. Measure the days of the month. The dev overlay sets no load threshold, so
   the defaults apply on both sides:

   ```sh
   kubectl --context kind-tally -n tally port-forward svc/victoriametrics 8428:8428 &
   export TALLY_REPORTING_DB_URL='postgres://tally:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_reporting?sslmode=disable'
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 go run ./cmd/tally-reporting-admin \
     measure-instance-usage --cloud os-sim --from 2026-07-01 --to 2026-08-01
   ```

3. List the instances at the limit over the 14 days that end with July, with a
   `read_all` token of the dev cluster:

   ```sh
   kubectl --context kind-tally -n tally port-forward svc/reporting-api 8082:80 &
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "http://127.0.0.1:8082/api/v1/reports/instance-load?cloud=os-sim&days=14" \
     | jq -c '.items[] | {resource_id, project_id, cpu_seconds_above, memory_seconds_above}'
   ```

   ```text
   {"resource_id":"c1d6b096-cfe8-4462-9742-f72c98a9f985","project_id":"34e991db9fc6466f8ca69b43f70fce65","cpu_seconds_above":1209600,"memory_seconds_above":1209600}
   ```

   The answer holds one instance, the saturated one, with both sums above
   86,400 seconds.

4. Rank the instances of its project by disk:

   ```sh
   PROJECT="$(curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "http://127.0.0.1:8082/api/v1/reports/instance-load?cloud=os-sim&days=14" | jq -r '.items[0].project_id')"
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "http://127.0.0.1:8082/api/v1/reports/instance-load/io?cloud=os-sim&project_id=$PROJECT&by=disk&limit=3" \
     | jq -c '.items[] | {resource_id, mean_disk_bps}'
   ```

   ```text
   {"resource_id":"c1d6b096-cfe8-4462-9742-f72c98a9f985","mean_disk_bps":16777216.0000}
   {"resource_id":"1ad9788b-fa5f-43fe-a5e1-f5dffd1d3a89","mean_disk_bps":958698.0571}
   {"resource_id":"c55adb69-564d-4b63-b534-5ad23393fd6b","mean_disk_bps":2048.0000}
   ```

   The saturated instance comes first. The instance usage list over the same
   days still holds three idle and three oversized instances, because the
   profiles of the other instances did not change. Stop both port-forwards with
   `kill %1 %2`.

## Check the result

1. Reach the Reporting API's `/metrics` inside the cluster and read the counted
   days of each cloud and the settings the gauges were counted under:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -s http://127.0.0.1:8082/metrics | grep -E '^tally_instance_load_(counted_days|threshold)'
   ```

   ```text
   tally_instance_load_counted_days{cloud="os-prod-eu1",platform="openstack"} 30
   tally_instance_load_threshold{name="cpu_percent"} 90
   tally_instance_load_threshold{name="memory_percent"} 90
   tally_instance_load_threshold{name="min_seconds"} 86400
   ```

   A counted day count below the window that does not grow is a pass that
   fails, or days measured under other thresholds: read the log for
   `could not measure instance usage` and measure the days again as above. The
   gauges follow a newly measured day within
   `TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S` seconds, 3,600 by default, and a
   refresh that fails logs `could not refresh the instance load gauges`. Stop
   the port-forward with `kill %1`.

2. Call the list without `days` and `min_seconds` and check that it answers 200
   with `days`, `min_seconds` and `thresholds` at the values you set.

3. Check that the stat panels of the dashboard carry values. `Projects left
   out` above 0 means more than 2,000 projects have an instance at the limit or
   an instance on the newest measured day: the other panels leave those
   projects out, and the Reporting API still lists their instances.
