---
title: Watch the month in Grafana
description: Open the dev cluster's Grafana as an anonymous viewer, measure what the instances used, point its eight dashboards at the simulated cloud and the simulated month, and find the one alert the dev stack fires by design.
quadrant: tutorial
audience: all
---
<!-- Shown output captured on 2026-12-21 from commit f2da5ad with kind v0.33.0, kubectl v1.37.0, Docker Engine 29.10.2, Go 1.27.5 on Ubuntu 24.04.5 LTS. -->

# Watch the month in Grafana

In this lesson you measure what the simulated instances used of their size,
open the Grafana the cluster runs, point its eight dashboards at the simulated
cloud and at the simulated month, read what each of them shows, and find the
one alert the dev stack fires by design in vmalert and in Alertmanager.

At the end you have a name for what each dashboard and each alert component
reads, and the whole state of this track, written out, which the billing track
continues from.

This lesson takes about 10 minutes.

## Before you start

- The state lesson 3 leaves: the kind cluster with the dev overlay, the
  simulator stack holding its 97 notifications, the month of July 2026 in the
  reporting database, and one completed run of that month in the engine
  database.
- The shell lesson 3 leaves, at the repository root, with
  `TALLY_REPORTING_DB_URL` and the VictoriaMetrics port-forward on
  `127.0.0.1:8428`. A new shell gets both back with:

  ```sh
  export TALLY_REPORTING_DB_URL='postgres://tally:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_reporting?sslmode=disable'
  kubectl --context kind-tally -n tally port-forward svc/victoriametrics 8428:8428 &
  ```

- A browser.
- `tally-ca.crt` at the repository root, for the `curl` calls beside the
  browser. A new shell writes the file again with:

  ```sh
  make -s ca > tally-ca.crt
  ```

- Four of the dashboards read only what lesson 2 wrote, the events and the
  pushed series. The other four, `Tally / Instance Load`,
  `Tally / Instance Usage`, `Tally / Network Usage` and
  `Tally / Unattached Volumes`, read sums the Reporting API takes at its start
  and then on an interval, two of them priced from the engine's run of lesson 3.
  The first section below has it take them again.

## Measure what the instances used

1. Measure the 31 days of July:

   ```sh
   TALLY_REPORTING_VM_URL=http://127.0.0.1:8428 go run ./cmd/tally-reporting-admin measure-instance-usage --cloud os-sim --from 2026-07-01 --to 2026-08-01
   ```

   ```text
   measured 2026-07-01: 38 instances
   measured 2026-07-02: 34 instances
   measured 2026-07-03: 46 instances
   ...
   measured 2026-07-30: 61 instances
   measured 2026-07-31: 73 instances
   ```

   31 lines have to come, one per day, and the counts have to match. A day
   counts every instance that lived on it, so a weekday with many CI runners
   stands above a weekend. For each day the command reads the CPU, memory,
   network and disk samples and the bytes sent from VictoriaMetrics, counts how
   long each instance was above 90 % of its vCPUs and of its memory, and stores
   one row per instance. `skipped 2026-07-01: too few CPU samples` instead means that the
   store lacks samples of that day, so lesson 2 did not finish.

   The Reporting API does the same on its own once an hour for the last 14
   days. July lies further back than that, which is why this lesson measures it
   by hand.

2. Restart the Reporting API, which sums what the dashboards show at its start:

   ```sh
   kubectl --context kind-tally -n tally rollout restart deployment/reporting-api
   kubectl --context kind-tally -n tally rollout status deployment/reporting-api
   ```

   The second command ends with
   `deployment "reporting-api" successfully rolled out`. The sums reach the
   dashboards with the next scrapes, within about a minute. Without the restart
   they arrive within the hour.

## Open Grafana

1. Ask Grafana whether it is up:

   ```sh
   curl --cacert tally-ca.crt https://grafana.tally.127-0-0-1.nip.io:8443/api/health
   ```

   ```json
   {
     "database": "ok",
     "version": "13.1.3",
     "commit": "45a27d64b64a82d666b06aa5c5bb3521587edb0d"
   }
   ```

   `database` `ok` has to match. `version` 13.1.3 is the image the manifests
   pin, so it matches at this commit and moves with the manifests. `commit` is
   Grafana's own build.

2. Open `https://grafana.tally.127-0-0-1.nip.io:8443` in the browser. The
   browser stops on a certificate warning: the certificate is signed by the dev
   CA of lesson 1, which the browser does not know, and that CA is not
   installed on purpose, because cert-manager creates a new one after every
   `make up`. Proceed past the warning for this hostname, in Firefox under its
   Advanced button.

   No login follows. The dev overlay lets an anonymous viewer read every
   dashboard, which is what `GF_AUTH_ANONYMOUS_ENABLED` with the Viewer role in
   `deploy/kubernetes/overlays/dev/kustomization.yaml` sets, and
   [install the Grafana dashboards](/how-to/observability/install-the-grafana-dashboards)
   covers a deployment with logins.

   Go to the folder `Tally`. It carries eight dashboards, `Tally / Fleet
   Overview`, `Tally / Ingestion Health`, `Tally / Instance Load`,
   `Tally / Instance Usage`, `Tally / Network Usage`,
   `Tally / Project Drilldown`, `Tally / Reconciliation Drift` and
   `Tally / Unattached Volumes`, in the order the folder lists them, and
   [Grafana dashboards](/reference/observability/dashboards) names every panel
   and the expression it reads.

3. Read the same eight through the API:

   ```sh
   curl --cacert tally-ca.crt 'https://grafana.tally.127-0-0-1.nip.io:8443/api/search?type=dash-db' | jq '.[] | {folderTitle, title, uid}'
   ```

   ```json
   {"folderTitle":"Tally","title":"Tally / Fleet Overview","uid":"tally-fleet-overview"}
   {"folderTitle":"Tally","title":"Tally / Ingestion Health","uid":"tally-ingestion-health"}
   {"folderTitle":"Tally","title":"Tally / Instance Load","uid":"tally-instance-load"}
   {"folderTitle":"Tally","title":"Tally / Instance Usage","uid":"tally-instance-usage"}
   {"folderTitle":"Tally","title":"Tally / Network Usage","uid":"tally-network-usage"}
   {"folderTitle":"Tally","title":"Tally / Project Drilldown","uid":"tally-project-drilldown"}
   {"folderTitle":"Tally","title":"Tally / Reconciliation Drift","uid":"tally-reconciliation-drift"}
   {"folderTitle":"Tally","title":"Tally / Unattached Volumes","uid":"tally-unattached-volumes"}
   ```

   The call carries no credential, so this is the anonymous viewer again. The
   eight titles and the eight uids have to match. A 401 page in the browser or
   here means anonymous access is off, which is not the dev overlay.

## Set the cloud and the month

1. Set the `cloud` variable to `os-sim` on every dashboard and leave `platform`
   on All. Both variables read the clouds off `tally_current_resources`, so
   `os-sim` is offered once the projection holds the month.

2. Use two time ranges. A dashboard has one range at a time and its panels are
   split across the two, so you set one range, read the panels that fit it,
   then set the other.

   The absolute range `2026-07-01 00:00:00` to `2026-07-31 23:59:59` fits every
   panel that reads an `openstack_*` or a `ceilometer_*` series, because the
   simulator pushed those at simulated time, inside July 2026. It ends a second
   before August because the inventory is pushed every five minutes, so its
   last sample of the month is at 23:55:00, and an instant panel reads the last
   sample within the five minutes before the range's end, a window that for an
   end at 00:00:00 opens just after that sample. `Last 3 hours` fits every
   panel that reads a `tally_` series, because those were scraped off the
   Reporting API at the wall clock while the month went out, in the few minutes
   lesson 2 took. The dashboards open on `Last 6 hours` refreshing every
   minute. The next step names which panels are which per dashboard.

   Every dashboard file carries `"timezone": "utc"`, so both ranges are read in
   UTC and no time zone setting is needed.

## Read the eight dashboards

The eight read one store from eight angles, and each of them narrows to what the
`cloud` variable is set to. What you see on them:

- `Tally / Fleet Overview`, the fleet the events built. It counts the resources
  the projection holds that are not deleted, by type and state, draws the same
  counts as a trend, and says how many clouds report; two of its panels read
  the pushed inventory instead, the number of tenants and the ten with the
  most instances.
- `Tally / Ingestion Health`, the way in. It draws the events ingested per
  cloud and source, the duplicates dropped and the items rejected, the
  collector's buffer and its oldest buffered event, the projection replays, and
  whether each scrape target answers.
- `Tally / Instance Load`, the instances that use everything they reserve. It
  counts the instances above 90 % of their vCPUs or their memory for more than
  a day of the window, those at each of the two limits, and the days of the
  window counted, and lists the projects with the most of those instances and
  the projects whose instances read and write, or send and receive, the most
  bytes per second.
- `Tally / Instance Usage`, the instances that use less than they reserve. It
  counts the instances that were idle, that are larger than what they used, and
  that could not be judged, sums what the engine rated of the first two, lists
  the projects with the most of that cost, and draws what each project reserved
  against what it used.
- `Tally / Network Usage`, the floating IPs and routers nobody uses. It counts
  the ones each project holds, the ones that stay unbound or carry no traffic,
  and the ones the report cannot judge, lists the projects with the most idle
  addresses, and draws what the instances sent on the newest measured day.
- `Tally / Project Drilldown`, one tenant at a time. It counts that tenant's
  servers, volumes, floating IPs, routers, images and load balancers, sums the
  GB its volumes hold, and reads its usage of the three nova quotas. Its last
  panel is the cloud's ingest split by event type, the one panel here that does
  not narrow to the tenant.
- `Tally / Reconciliation Drift`, what a sync against the cloud's own API
  changed. It draws the resources reconciled by action, the sync errors, and
  the sync runs by status, beside a text panel on how to read the three.
- `Tally / Unattached Volumes`, the volumes nobody uses. It counts the
  volumes that are neither attached nor deleted and have stayed so for longer
  than a threshold, sums their capacity and what the engine rated of them
  since, lists the projects with the most of both, and draws the capacity over
  time.

Which panels carry a value in this lesson and which stay empty is what the
eight steps below say, and each of them names the time range its panels need.

1. `Tally / Fleet Overview`. With `Last 3 hours`, `Resources by type and state`
   shows 42 instances `active`, 11 volumes `available` and 17 `in-use`,
   9 floating IPs `active`, 6 images `active`, 4 load balancers `active`,
   4 shares `available`, 3 volume snapshots `available`, and 3 volume backups
   `available`.
   Deleted resources are left out.
   `Resource count trend` draws the same counts as lines that climb to them
   while the month went out, and `Clouds reporting` is 1.

   With the July range, `Projects (OpenStack)` is 6 and `Top 10 projects by
   instance count` lists the six tenant ids, four of them at 3 instances at the
   month's end and the CI tenant and the second Gardener tenant at 0. Over the
   month the CI tenant peaked at 10 and the large Gardener tenant at 11. The
   panel reads the simulated exporter, which leaves the bare-metal servers out,
   while `Resources by type and state` counts them as instances.

2. `Tally / Ingestion Health`. With `Last 3 hours`, `Event ingest rate` shows
   one spike for cloud `os-sim` and source `collector` over the minutes the
   month went out, 2152 events in all. How high the spike stands is your
   machine's, because it is those events over the span the collector took to
   drain its outbox: about five events per second where that took three
   minutes, and above 30 where it took half a minute.

   `Dedup rate` and `Rejected events` draw nothing, because the month carried
   no duplicate and no item was rejected, so those counters were never written.
   A panel over a counter that does not exist shows `No data`, which here reads
   as 0. `Collector buffer depth` and `Oldest buffered event age` read the
   collector of the compose stack, which the `openstack-collector` job scrapes
   by its alias on the `kind` network while the stack runs. Both carry the
   legend `os-sim tally-openstack-collector:8080`. They rose while the month
   went out, by 76 events and about five seconds on the run, and both read 0
   once the outbox has drained. `Projection replays` draws nothing.

   `Scrape health` lists six targets. `reporting-api`, `otel-collector`,
   `openstack-collector` and `console` are up (1), and `ceilometer` is down
   (0), which is the designed dev state, a placeholder target for an exporter
   that runs beside a real control plane. `openstack-db-exporter` is up (1), because the holding
   simulator still serves its inventory, which that job scrapes over the
   `kind` network. Between simulator runs it and `openstack-collector` read 0.

3. `Tally / Instance Load`. Set the `Reporting API` textbox to
   `https://api.tally.127-0-0-1.nip.io:8443`, the hostname and port the dev
   overlay publishes the API under. The dashboard ships with the base's
   placeholder `https://api.tally.example.com`, a host that answers nothing.
   Leave `project_id` on All.

   With `Last 3 hours`, `Instances at the limit` is 1, and so are `At the CPU
   limit` and `At the memory limit`: the one instance is at both. `Counted
   days` reads 14 for `os-sim`, the whole window, because the days were
   measured above under the thresholds the Reporting API has. `Newest measured
   day` shows `2026-08-01 00:00:00`, and `Projects left out` is 0.

   That instance is the one the simulator saturates, an `m1.small` that uses
   97 % of its vCPU and 95 % of its memory around the clock, so both of its
   sums are the 14 days whole. `Projects by instances at the limit` lists its
   project, `34e991db9fc6466f8ca69b43f70fce65`, with 1. The same project
   leads `Projects by disk I/O` at about 18 MB/s, ahead of
   `005be5adeef3d87e280d03d9d57c38b4` at about 8.4 MB/s, because the
   saturated instance reads and writes 8 MiB/s each way. `Projects by network
   I/O` is led by `005be5adeef3d87e280d03d9d57c38b4` at about 15.0 MB/s: the
   saturated instance sends no more than the others.

   A row of `Projects by instances at the limit` links to
   `https://api.tally.127-0-0-1.nip.io:8443/api/v1/reports/instance-load?cloud=os-sim&project_id=34e991db9fc6466f8ca69b43f70fce65`
   for its project, and the API answers it with the 401 problem document of
   lesson 1, because a link carries no bearer token. `curl` with the token of
   lesson 1 lists the saturated instance from the same URL, with
   `cpu_seconds_above` and `memory_seconds_above` at 1209600. The link of a
   row of `Projects by disk I/O` ranks the instances of its project by disk,
   the saturated one first at 16777216 bytes per second.

4. `Tally / Instance Usage`. Set its `Reporting API` textbox to
   `https://api.tally.127-0-0-1.nip.io:8443`, as on Instance Load. Leave
   `project_id` on All.

   With `Last 3 hours`, `Idle instances` is 3, `Oversized instances` 3 and
   `Unmeasured instances` 21. `Rated cost of idle and oversized instances`
   reads 324.38 for `idle` and 504.89 for `oversized`, both in EUR, `Newest
   measured day` shows `2026-08-01 00:00:00`, the instant the 31st of July
   ended, and `Projects left out` is 0. The window is the 14 days up to that
   instant, which is what the dev overlay sets, so the cost is what the run of
   lesson 3 rated of those instances from the 18th of July on.

   18 of the 21 unmeasured instances are ones the month deleted and whose
   delete notification is among the 97 the simulator holds back. Tally still
   counts them as active, and the store holds no sample of them after they were
   deleted, so the report names them apart instead of calling them idle. 11
   belong to the CI tenant, `10e287d5788957a2a331cabd1b5dccdf`, and 7 to
   `005be5adeef3d87e280d03d9d57c38b4`. The other three are the bare-metal
   servers that outlive the month, one per classic project. No hypervisor runs
   under them, so no exporter samples them.

   `Projects by cost of idle and oversized instances` lists the three classic
   projects, `d5a8024946ddf673277b9e2490643a2c` first at 500.53, then
   `018504a6cc10019a40e3f9eef4dae529` at 221.84 and
   `34e991db9fc6466f8ca69b43f70fce65` at 106.90. `Reserved and used vCPUs` and
   `Reserved and used memory` draw one pair of lines per project. For
   `d5a8024946ddf673277b9e2490643a2c` the pair is 88 vCPUs reserved and 1.6
   used, and 560 GB of memory reserved and 12.8 GB used. 64 of those vCPUs and
   512 GB of that memory are its bare-metal server.

   A row of the table links to
   `https://api.tally.127-0-0-1.nip.io:8443/api/v1/reports/instance-usage?cloud=os-sim&project_id=d5a8024946ddf673277b9e2490643a2c`
   for its project, which answers 401 for the reason the link of Instance Load
   does. `curl` with the token of lesson 1 lists the one idle and the two
   oversized instances of that project from the same URL.

5. `Tally / Network Usage`. With `Last 3 hours`, `Sent bytes per project` and
   `Sent bytes per cloud` draw what the instances sent on the 31st of July, and
   `Newest measured day` shows `2026-08-01 00:00:00`, as on Instance Usage.
   Only these three carry what the month did. `Floating IPs`, `Routers`,
   `Idle floating IPs`, `Idle routers` and `Unmeasured resources` read 0,
   `Floating IPs and routers held per cloud` draws two lines at 0,
   `Projects by idle floating IPs` lists nothing, and `Last network listing`
   shows `No data`. Those read the network listing a sync stores, and this
   track runs no sync.
   [Report network usage](/how-to/observability/report-network-usage) runs one
   against a simulated month.

6. `Tally / Project Drilldown`. Set its `Reporting API` textbox to
   `https://api.tally.127-0-0-1.nip.io:8443`, as on Instance Usage.
   Pick `005be5adeef3d87e280d03d9d57c38b4` in the `project_id` variable, one of
   the six ids and the larger of the two Gardener tenants.

   With the July range, at the end of July, `Resources by type` shows 3
   servers, 8 volumes, 4 floating IPs, 2 routers, 1 image and 4 load balancers,
   `Volume capacity` reads 480 GB, and the three `Quota usage` gauges read 3 %
   of the instance quota, 6 % of the vCPU quota and 6 % of the memory quota.
   With `Last 3 hours`, `Recent lifecycle activity` shows the ingest spike
   split by event type. Its link `Event content (Reporting API)` opens
   `https://api.tally.127-0-0-1.nip.io:8443/api/v1/events?project_id=005be5adeef3d87e280d03d9d57c38b4`
   in a new tab, which answers 401 for the reason the link of Instance Load
   does. `curl` with the token of lesson 1 reads the project's events from the
   same URL.

7. `Tally / Reconciliation Drift`. Every query panel is empty (`No data`),
   because no sync ran in this track, and the `Drift interpretation` text panel
   says how to read them once one does.
   [Reconcile the simulated cloud](/how-to/simulator/reconcile-the-simulated-cloud)
   runs that loop against this same stack.

8. `Tally / Unattached Volumes`. Set its `Reporting API` textbox to
   `https://api.tally.127-0-0-1.nip.io:8443`, as on Instance Usage.

   With `Last 3 hours`, `Unattached volumes` is 11, the 11 volumes `available`
   of Fleet Overview: each of them has held its state since a day in July,
   further back than the 30 days `Threshold in days` shows. `Unattached
   capacity` reads 800 GB, `Rated cost since unattached` 38.73, a sum in EUR,
   and `Projects left out` 0. `Projects by unattached capacity` lists four
   tenants, `005be5adeef3d87e280d03d9d57c38b4` first with 350 GB, and
   `Projects by rated cost` lists the same four,
   `34e991db9fc6466f8ca69b43f70fce65` first at 14.79.
   `Unattached capacity trend` draws one line, `os-sim`, that ends at 800 GB.

   The cost is what the run of lesson 3 rated of each volume from the instant
   its state began, and it ends with July: no run covers August, so the sum
   stops there. A row of either table links to
   `https://api.tally.127-0-0-1.nip.io:8443/api/v1/reports/unattached-volumes?cloud=os-sim&project_id=005be5adeef3d87e280d03d9d57c38b4`
   for its project, which answers 401 for the reason the link of Instance
   Load does. `curl` with the token of lesson 1 lists the 8 volumes of
   that tenant from the same URL, each with `cost_through`
   `2026-08-01T00:00:00Z`.

A panel reading `No data` where a value is named above has the wrong one of the
two time ranges, or the `cloud` variable is not on `os-sim`, or the July range
ends at `2026-08-01 00:00:00` instead of `2026-07-31 23:59:59`. That end empties
the five panels of the July range that read one instant, `Projects (OpenStack)`,
`Top 10 projects by instance count` and the three `Quota usage` gauges, because
their last sample lies five minutes before it.

## Read a panel without the browser

1. Ask Grafana for the value the `Projects (OpenStack)` panel shows over the
   July range:

   ```sh
   curl --cacert tally-ca.crt -H 'Content-Type: application/json' https://grafana.tally.127-0-0-1.nip.io:8443/api/ds/query -d '{"from":"1782864000000","to":"1785542399000","queries":[{"refId":"A","datasource":{"uid":"victoriametrics"},"expr":"sum(openstack_identity_projects{cloud=\"os-sim\"})","instant":true}]}' | jq '.results.A.frames[0].data.values'
   ```

   ```json
   [
     [
       1785542399000
     ],
     [
       6
     ]
   ]
   ```

   This is the route the dashboards' panels query through from the browser,
   with the query that panel sends, and the call carries no credential, so it
   is the anonymous viewer again. `from` and `to` are the July range of step 2
   of "Set the cloud and the month" in milliseconds, `2026-07-01T00:00:00Z`
   and `2026-07-31T23:59:59Z`. The first list is the instant the value was
   read at, the range's end, and the second is the value. The 6 has to match.

   The same call with `"to":"1785542400000"`, which is `2026-08-01T00:00:00Z`,
   prints `[]`: the frame carries no value, which is what the browser shows as
   `No data`, with the causes the end of the section above names. An
   expression the store refuses answers with a `.results.A.error` that names
   the store's error and a `.results.A.status` other than 200, 422 on the run
   for the expression `sum(`. Its frame is empty as well, so the filter above
   prints `[]` for it too, and `jq '.results.A'` in place of that filter tells
   the two apart.

2. Read the store through Grafana's datasource proxy instead:

   ```sh
   curl --cacert tally-ca.crt -w '%{http_code}\n' 'https://grafana.tally.127-0-0-1.nip.io:8443/api/datasources/proxy/uid/victoriametrics/api/v1/query?query=up'
   ```

   ```text
   The Grafana datasource proxy is not published.
   403
   ```

   The body and the `403` have to match. The Gateway answers before Grafana
   sees the request, and the dev and the prod overlay both carry that rule.
   [What the route publishes](/explanation/grafana-and-the-read-only-proxy#what-the-route-publishes)
   says why the prefix is refused while `/api/ds/query` is published.

## Find the alerts

1. Read what vmalert holds as firing:

   ```sh
   curl --cacert tally-ca.crt https://vmalert.tally.127-0-0-1.nip.io:8443/api/v1/alerts | jq '.data.alerts[] | {alertname: .labels.alertname, state, job: .labels.job}'
   ```

   ```json
   {
     "alertname": "TallyScrapeTargetDown",
     "state": "firing",
     "job": "ceilometer"
   }
   ```

   This one alert has to be there, and nothing else should be firing.
   `TallyScrapeTargetDown` fires about five minutes after `make up` for the
   `ceilometer` job, whose target is a placeholder for an exporter that runs
   beside a real control plane, and that is the designed dev state rather than
   a fault to chase:
   [TallyScrapeTargetDown](/how-to/alerts/TallyScrapeTargetDown) is its runbook
   and [alert rules](/reference/observability/alert-rules) states every rule.
   `openstack-db-exporter` and `openstack-collector` do not fire because the
   holding simulator serves its inventory and the collector keeps running
   beside it.

   `TallyCloudEventsSilent` fires for `os-sim` once no event has been ingested
   for over an hour from a cloud that reported in the last 24 hours, so a
   reader who comes to this step more than an hour after lesson 2 can see it
   beside the first. That one is the holding simulator publishing nothing
   rather than a fault. It resolves an hour after the restart at the top of
   this lesson, because the restarted Reporting API has counted no event of
   `os-sim` and the rule needs a count to compare.

2. Read the same alert as Alertmanager holds it:

   ```sh
   curl --cacert tally-ca.crt https://alertmanager.tally.127-0-0-1.nip.io:8443/api/v2/alerts | jq '.[] | {alertname: .labels.alertname, runbook: .annotations.runbook}'
   ```

   ```json
   {
     "alertname": "TallyScrapeTargetDown",
     "runbook": "https://b42labs.github.io/tally/how-to/alerts/TallyScrapeTargetDown"
   }
   ```

   The runbook annotation
   `https://b42labs.github.io/tally/how-to/alerts/TallyScrapeTargetDown` has to
   match. vmalert is what evaluates the rules against the store, and
   Alertmanager is what routes what fires.

3. The two UIs render the same in the browser:
   `https://vmalert.tally.127-0-0-1.nip.io:8443/vmalert/` shows the rules, their
   state and their last evaluation, and
   `https://alertmanager.tally.127-0-0-1.nip.io:8443` shows the firing alerts as
   routed. Both sit behind the same certificate warning as Grafana.

4. Read `/api/v1/rules` when an alert you expect is missing from the list:

   ```sh
   curl --cacert tally-ca.crt https://vmalert.tally.127-0-0-1.nip.io:8443/api/v1/rules | jq '.data.groups[].rules[] | {name, state, lastError}'
   ```

   ```json
   {"name":"TallyCloudEventsSilent","state":"inactive","lastError":""}
   {"name":"TallyEventsRejected","state":"inactive","lastError":""}
   {"name":"TallySyncErrors","state":"inactive","lastError":""}
   {"name":"TallySyncStale","state":"inactive","lastError":""}
   {"name":"TallyReconciliationDriftHigh","state":"inactive","lastError":""}
   {"name":"TallyCollectorBufferAging","state":"inactive","lastError":""}
   {"name":"tally:current_resources:sum","state":"","lastError":""}
   {"name":"TallyResourceCountAnomaly","state":"inactive","lastError":""}
   {"name":"TallyRecordedSeriesMissing","state":"inactive","lastError":""}
   {"name":"TallyScrapeTargetDown","state":"firing","lastError":""}
   {"name":"TallyExporterServiceSilent","state":"inactive","lastError":""}
   {"name":"TallyBudgetShareCrossed","state":"inactive","lastError":""}
   {"name":"TallyBudgetExceeded","state":"inactive","lastError":""}
   {"name":"TallyProjectCostAnomaly","state":"inactive","lastError":""}
   {"name":"TallyCostToDateStale","state":"inactive","lastError":""}
   {"name":"TallyScrapeJobMissing","state":"inactive","lastError":""}
   ```

   Every `lastError` is empty. A non-empty one names the query that failed, and
   `state` tells `firing` from `inactive`. `tally:current_resources:sum` is a
   recording rule and carries no state. `TallyScrapeJobMissing` comes last
   because it is the one rule of the second group, `tally-scrape`, which
   vmalert evaluates from `scrape-rules.yaml`.

## What you learned

- The Reporting API measures a whole day of every instance from the samples in
  the store and keeps one row per instance and day, which is what the idle and
  oversized instances are read from:
  [report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances).
- Grafana reads the store through a read-only proxy in its own pod rather than
  reaching the store directly:
  [the datasource and the proxy](/explanation/grafana-and-the-read-only-proxy#the-datasource-and-the-proxy).
- The dashboards query the store through `/api/ds/query`, and the Gateway
  refuses the datasource proxy prefix before Grafana sees the request:
  [what the route publishes](/explanation/grafana-and-the-read-only-proxy#what-the-route-publishes).
- The pushed series carry the simulated month's timestamps and the scraped ones
  the wall clock's, which is why the dashboards need two time ranges here:
  [two paths into one store](/explanation/the-openstack-metrics-pipeline#two-paths-into-one-store).
- vmalert evaluates the rules against the store and Alertmanager routes what
  fires: [two components](/explanation/alerting-design#two-components).
- `TallyScrapeTargetDown` asks whether a configured scrape target answered:
  [what the rules ask](/explanation/alerting-design#what-the-rules-ask).
- The drift dashboard reads a sync loop this track never ran, which is why its
  query panels are empty:
  [reconciliation](/explanation/dual-ingestion-and-reconciliation#reconciliation).

## Where to go next

[Discount a customer group](/tutorials/discount-a-customer-group) is the first
lesson of the billing track, which continues from the state this lesson leaves
behind.

[Tear down your local Tally](/tutorials/tear-down-your-local-tally) is the way
back to a clean machine, and it belongs to neither track: a reader going on to
the billing track runs it after that track's last lesson rather than here.

This is the state this track leaves behind:

- the kind cluster `tally` with the dev overlay;
- the compose stack with the simulator holding 97 notifications, so
  `GET /clock` on `http://127.0.0.1:8091/clock` answers `holding` true;
- the reporting database holding the month of seed 1 on `os-sim` minus the held
  share, with an empty project registry, and the 31 measured days of July;
- the engine database holding the pricing model `2026-03` and one completed,
  not finalized run of `2026-07`;
- the JSON export of that run under `~/tally-tutorial/2026-07`;
- `tally-ca.crt` at the repository root;
- the VictoriaMetrics port-forward on `127.0.0.1:8428`;
- in the shell: `TALLY_REPORTING_DB_URL`, `TALLY_API_TOKEN`,
  `TALLY_ENGINE_DB_URL`, `TALLY_ENGINE_REPORTING_DB_URL`,
  `TALLY_ENGINE_COUNTER_SOURCES`, `TALLY_ENGINE_VM_URL` and `RUN_ID`.

The cluster's hourly `tally-engine` scheduler keeps ticking meanwhile. It moves
the periods along and may bill `2026-08` on its own once that month's grace
window has passed, which leaves a run of `2026-08` beside the one of `2026-07`
and changes nothing above.
