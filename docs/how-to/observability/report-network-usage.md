---
title: Report network usage
description: Have the sync list each cloud's floating IPs and routers, read which of them stay unbound or carry no traffic, read what the instances sent per day beside what was billed, and open the Tally / Network Usage dashboard.
quadrant: how-to
audience: operator
---

# Report network usage

This guide takes a deployment from the reporting migration to a filled
`Tally / Network Usage` dashboard. At the end every sync of a cloud lists its
floating IPs and routers, the Reporting API names the ones that stay unbound or
whose instances send nothing, reads what the instances of a project sent per
day beside what the engine billed for their egress, and exports the sums per
project to `/metrics`. Tally reports the addresses and routers and leaves them
as they are: releasing an address or deleting a router stays with the project
that owns it. The operations are stated on the
[Reporting API endpoints](/reference/api/reporting-api) page, and the gauges on
the [metrics](/reference/observability/metrics#network-usage-gauges) page.

## Before you start

- The connection string of the reporting database in `TALLY_REPORTING_DB_URL`,
  and `tally-reporting-admin` at the version the services run.
- A cloud the Reporting API reconciles, as
  [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) sets up, with an
  account that may list the cloud's floating IPs, routers and ports.
- For the traffic, a Reporting API that measures the instances, as
  [report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances)
  sets up, and Ceilometer's `network.outgoing.bytes` in VictoriaMetrics as
  `ceilometer_network_outgoing_bytes_total`. Without the measurement the
  report still lists the unbound addresses and routers, and calls every bound
  one `unmeasured`.
- For the billed months, `TALLY_REPORTING_ENGINE_DB_URL` on the Reporting API
  and completed runs of a counter source that bills `egress_gb`, the name every
  shipped counter source uses.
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
   applied migration 17
   ```

   Reporting migration 17 adds the two tables the network listing is kept in,
   and the column of the bytes an instance sends per day. The engine chain does
   not change. [Migrate both databases](/how-to/engine/migrate-both-databases)
   covers the order and a failed apply.

## Have the sync list the network

1. Give the cloud's account the `routers` and `ports` rules, set
   `observe_network` on the cloud's entry and restart the Reporting API, as
   [observe the cloud's network](/how-to/openstack/reconcile-a-cloud#observe-the-cloud-s-network)
   shows. The switch is off unless set, because the listing of every port costs
   neutron work on each sync.

2. Trigger a sync, or wait for the next one, and read the instant of the
   cloud's newest network listing:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/network-usage/projects?cloud=os-prod-eu1" \
     | jq '.clouds[] | {cloud, observed_at}'
   ```

   ```json
   {
     "cloud": "os-prod-eu1",
     "observed_at": "2026-12-16T09:00:41.522Z"
   }
   ```

   `null`, or no entry for the cloud, means that no sync of the cloud has
   listed the network yet. A sync whose listing failed ends `failed`, with
   `listing the network of os-prod-eu1:` and the reason in `stats.errors`, and
   keeps what the last listing stored.

3. Wait `TALLY_REPORTING_NETWORK_IDLE_DAYS` days, 30 by default, after the
   first listing before you act on a finding. An address or router is judged
   from the instant the listing first saw it bound or unbound as it is, so in
   those first days every resource reads `used`: the report calls nothing idle
   that it has not watched for that long. A request takes a shorter wait as
   `min_days`, which the answer names back, and `min_days=7` judges after a
   week.

## Read the findings

1. List the idle floating IPs and routers. A request that names no `finding`
   serves the `unbound` and the `silent` ones:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/network-usage?cloud=os-prod-eu1&limit=2" | jq .
   ```

   ```json
   {
     "as_of": "2026-12-16T09:30:00.117352094Z",
     "items": [
       {
         "binding_since": "2026-10-02T06:00:12.204Z",
         "bound": false,
         "cloud": "os-prod-eu1",
         "finding": "unbound",
         "idle_since": "2026-10-02T06:00:12.204Z",
         "instances": 0,
         "kind": "floating_ip",
         "last_active_day": null,
         "name": "203.0.113.24",
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "resource_id": "1c9e4b2a-7d3f-4a6e-8b5c-0f2d1e3a4b5c",
         "unmeasured_ports": 0
       },
       {
         "binding_since": "2026-09-14T11:20:03.871Z",
         "bound": true,
         "cloud": "os-prod-eu1",
         "finding": "silent",
         "idle_since": "2026-10-21T00:00:00Z",
         "instances": 2,
         "kind": "router",
         "last_active_day": "2026-10-20",
         "name": "router-legacy",
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "resource_id": "6a2f0d8e-3b1c-4e5a-9d7f-2c4b6e8a0d1f",
         "unmeasured_ports": 0
       }
     ],
     "min_days": 30,
     "next_cursor": "WyJvcy1wcm9kLWV1MSIsInJvdXRlciIsIjZhMmYwZDhlLTNiMWMtNGU1YS05ZDdmLTJjNGI2ZThhMGQxZiJd"
   }
   ```

   Pass `next_cursor` back as `cursor` for the next page. `binding_since` is
   the instant of the listing that first saw the resource bound or unbound as
   it is, and `idle_since` is the instant from which the finding holds.

2. Read each finding. The report judges a resource by the instances behind it:
   the one on the port of a floating IP, and every one with a port on a network
   the router is connected to. Their traffic between each other counts as use,
   so the report misses an idle resource rather than naming a used one.

   - `unbound` is a floating IP without a port, or a router without an
     interface, that has stayed so for at least `min_days`. It holds an address
     or a router and carries nothing.
   - `silent` is a resource bound for at least `min_days` whose instances
     reached `TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS` in no busiest hour of
     the window. A router with nothing behind it is `silent` too.
     `last_active_day` is the newest day one of its instances reached the
     threshold, and `null` when none did since the binding began.
   - `unmeasured` is a resource that would be `silent` but whose traffic is not
     fully known. `unmeasured_ports` above 0 is a port behind it that belongs to
     no instance, such as the address of a load balancer, whose traffic nothing
     measures. Otherwise an instance behind it was active on a day of the window
     without a busiest hour of network traffic, or fewer than half of the days
     of the window are measured. List them with `finding=unmeasured`.
   - `used` is every other resource, among them one whose binding is younger
     than `min_days`. List them with `finding=used`.

   The window is the `min_days` days that end with the newest day the cloud is
   measured for. The threshold is the one the instance report reads, 10,240
   bytes per second by default, and it is a setting of the Reporting API, not
   of the request.

3. Expect activity to reach a finding with the next sync. The sync records the
   newest day on which an instance it lists behind a resource reached the
   threshold, and a day is measured two hours after it ends, so a busy day
   moves a resource to `used` with the first sync after that day was measured.
   An instance that is gone before its day is measured is never listed beside
   that day. A router whose instances each live less than about a day, such as
   the router of short CI runners, therefore reads `silent` while it carries
   traffic.

4. Read a metrics outage in the findings. The window ends with the newest
   measured day, so it stays where the outage began, and a day of it counts as
   measured only while it is not older than `min_days` before the request. Once
   fewer than half of the window's days count, every resource that read
   `silent` reads `unmeasured`, and it reads `silent` again once the
   measurement has caught up. `unbound` and `used` stay as they were.

5. Expect 403 for a `project` token. The three operations take a `read_all`
   token, as the other reports do.

## Sum the resources per project

1. Read what each project holds, by kind and finding, and what its instances
   sent on the newest measured day:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/network-usage/projects?cloud=os-prod-eu1" | jq '.items[0], .clouds[0]'
   ```

   ```json
   {
     "cloud": "os-prod-eu1",
     "floating_ips": {
       "silent": 1,
       "unbound": 3,
       "unmeasured": 2,
       "used": 11
     },
     "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
     "routers": {
       "silent": 1,
       "unbound": 0,
       "unmeasured": 0,
       "used": 2
     },
     "sent_bytes": 48211305472
   }
   {
     "cloud": "os-prod-eu1",
     "floating_ips": {
       "silent": 4,
       "unbound": 9,
       "unmeasured": 13,
       "used": 186
     },
     "last_day": "2026-12-15",
     "observed_at": "2026-12-16T09:00:41.522Z",
     "routers": {
       "silent": 2,
       "unbound": 1,
       "unmeasured": 0,
       "used": 31
     },
     "sent_bytes": 913774209024
   }
   ```

   `items` has one entry per project that holds a floating IP or a router, or
   had an instance on the newest measured day, and `clouds` adds them up per
   cloud. `sent_bytes` is `null` where nothing was measured. With `project_id`
   set, `clouds` sums that project alone.

## Read the traffic

1. Read what the instances of one project sent per day, beside what the engine
   billed for their egress:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/network-usage/traffic?cloud=os-prod-eu1&project_id=4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e&days=45" \
     | jq -c '.billed_months[], .days[-2:][]'
   ```

   ```json
   {"egress_gb":1402.7713,"period_from":"2026-11-01T00:00:00Z","period_to":"2026-12-01T00:00:00Z","run_id":"8d4e2a6c-1f3b-4c5d-9e7a-0b2c4d6e8f1a"}
   {"day":"2026-12-14","instances":9,"sent_bytes":47903218688,"unmeasured_instances":0}
   {"day":"2026-12-15","instances":9,"sent_bytes":48211305472,"unmeasured_instances":1}
   ```

   A day without an item was not measured, or the project had no instance on
   it. `unmeasured_instances` above 0 says that `sent_bytes` is lower than what
   the project sent. `billed_months` has one item for every finished billing
   period that overlaps the days, summed whole over the newest completed or
   finalized regular run of the period. Leave out `project_id` to read the
   whole cloud.

2. Read the two figures as two measurements that do not check each other.
   `sent_bytes` is sampled every five minutes from VictoriaMetrics, counts
   bytes, and ends with each UTC day. `egress_gb` is the increase of a counter
   over each usage interval of a billing period, in the unit of the
   deployment's counter source, before any correction run. A sample the
   metrics store missed, a counter reset and the unit all move one figure and
   leave the other. A deployment that bills traffic under a name other than
   `egress_gb` has no billed months.

## Measure the sent bytes of past days

1. Measure the days again that carry no sent bytes. Days measured before
   migration 17, by a pod of the previous release during the rollout, or with a
   queries file without `egress` keep `sent_bytes` empty until they are
   measured again:

   ```sh
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 tally-reporting-admin measure-instance-usage \
     --cloud os-prod-eu1 --from 2026-11-01 --to 2026-12-01
   ```

   A measured day replaces what was stored for it. VictoriaMetrics must still
   hold the samples, and
   [measure past days](/how-to/observability/report-idle-and-oversized-instances#measure-past-days)
   covers the range and a skipped day.

2. Add `egress` to a usage queries file of your own. A deployment that names a
   file in `TALLY_REPORTING_USAGE_QUERIES` written for an earlier release keeps
   it working with four keys, measures no sent bytes, and logs once at start:

   ```sh
   kubectl -n tally logs deploy/reporting-api | grep 'bytes instances send'
   ```

   ```json
   {"time":"2026-12-16T09:00:02.311Z","level":"WARN","msg":"the bytes instances send are not measured: the usage queries file has no egress expression","service":"tally-reporting","file":"/etc/tally/usage-queries.yaml"}
   ```

   Copy the `egress` key from the embedded file on the
   [usage queries file](/reference/configuration/usage-queries-file#the-embedded-file)
   page into yours, with the series name your Ceilometer writes, restart the
   Reporting API, and measure the days again as in the first step. The findings
   read the busiest hour of the `network` expression and are judged without
   `egress`; the sent bytes, the traffic and two panels of the dashboard need
   it.

   A release before `egress` refuses a file that holds the key and exits at
   start. Remove the key from your file before you roll the Reporting API or
   `tally-reporting-admin` back to such a release.

## Open the dashboard

1. Open `Tally / Network Usage` in the folder `Tally` and set the
   `Reporting API` textbox, the variable `api_base`, to the address the
   Reporting API is published under, for example
   `https://api.tally.127-0-0-1.nip.io:8443` on the dev overlay.

2. Follow the link of a row of `Projects by idle floating IPs` to the unbound
   and silent resources of that project. The browser sends no token, so the
   link answers 401; send the same URL with `curl` and the token as above.

## Drill the report on a dev cluster

A simulated month lets you watch every finding without a cloud. The sync loop
of [reconcile the simulated cloud](/how-to/simulator/reconcile-the-simulated-cloud)
ends when the month does, because the fake API goes away with the run, and the
month's days can only be measured once its samples are in the store. The
held-back fault switch keeps the run, and with it the fake API, at the month's
end until you release it, which leaves room for both.

1. Start the month with the held-back switch on, as
   [run a simulated month](/how-to/simulator/run-a-month) does:

   ```sh
   make up
   make simulator-up SIM_PERIOD=2026-07 SIM_FAULTS=held-back
   ```

2. Run [the sync loop](/how-to/simulator/reconcile-the-simulated-cloud#run-the-sync-loop)
   in a second shell from the moment the stack's URLs print. The dev overlay's
   clouds file sets `observe_network`, so every iteration also lists the
   simulated network.

3. Read the clock until it reports `holding` true, after about an hour at the
   default factor:

   ```sh
   curl -sS http://127.0.0.1:8091/clock | jq .holding
   ```

   Then stop the loop with Ctrl-C and leave its port-forward running.

4. Measure the days of the month, in the same shell:

   ```sh
   kubectl --context kind-tally -n tally port-forward svc/victoriametrics 8428:8428 &
   export TALLY_REPORTING_DB_URL='postgres://tally:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_reporting?sslmode=disable'
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 go run ./cmd/tally-reporting-admin \
     measure-instance-usage --cloud os-sim --from 2026-07-01 --to 2026-08-01
   ```

5. Post one more sync, at the month's `period_to`. It lists the network once
   the days are measured, so it is the sync that records the days the routers'
   instances were busy:

   ```sh
   at="$(curl -sS http://127.0.0.1:8091/clock | jq -r .period_to)"
   curl -sS -X POST \
     -H "Authorization: Bearer tally-dev-internal-token" \
     -H 'Content-Type: application/json' -d "$(jq -nc --arg at "$at" '{at: $at}')" \
     http://127.0.0.1:8082/internal/sync/os-sim
   ```

6. Read the report through the same port-forward, with a `read_all` token of
   the dev cluster:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "http://127.0.0.1:8082/api/v1/reports/network-usage?cloud=os-sim&limit=1000" \
     | jq -c '.items[] | {kind, name, finding}'
   ```

   Add `&finding=used` and `&finding=unmeasured` for the other two lists.
   [The simulated OpenStack world](/explanation/the-simulated-openstack-world#the-network-a-sync-lists)
   says which resource reads which finding, and why.

7. Release the held notifications, which ends the run and with it the fake API,
   and stop both port-forwards:

   ```sh
   curl -X POST http://127.0.0.1:8091/release
   kill %1 %2
   ```

## Check the result

1. Reach the Reporting API's `/metrics` inside the cluster and read the instant
   of each cloud's newest network listing:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -s http://127.0.0.1:8082/metrics | grep '^tally_network_observed_timestamp_seconds'
   ```

   ```text
   tally_network_observed_timestamp_seconds{cloud="os-prod-eu1",platform="openstack"} 1.797411641e+09
   ```

   The value lies behind the clock by at most the interval of the syncs and
   `TALLY_REPORTING_NETWORK_REFRESH_S`, 900 seconds by default. A value that
   stays behind is a sync that fails or no longer runs: read `stats.errors` of
   its runs for `listing the network of`. Stop the port-forward with `kill %1`.

2. Check that the stat panels of the dashboard carry values. `Unmeasured
   resources` above 0 is a load balancer address or an instance without
   samples, and `Last network listing` names the same instant as the gauge
   above.
