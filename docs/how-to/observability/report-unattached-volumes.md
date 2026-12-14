---
title: Report unattached volumes
description: Apply both schema chains, wait for the state_since pass, read the OpenStack volumes that stay unattached and their sums per project from the Reporting API, set the threshold, and open the Tally / Unattached Volumes dashboard.
quadrant: how-to
audience: operator
---

# Report unattached volumes

This guide takes a deployment from the two schema chains to a filled
`Tally / Unattached Volumes` dashboard. At the end the Reporting API lists
every OpenStack volume whose state is neither `in-use` nor deleted and has held
for longer than a threshold, with what the engine rated of it since, and
`/metrics` exports the sums per project that the dashboard reads. Tally reports
the volumes and leaves them as they are: deleting one stays with the project
that owns it. The operations are stated on the
[Reporting API endpoints](/reference/api/reporting-api) page, and the gauges on
the [metrics](/reference/observability/metrics#unattached-volume-gauges) page.

## Before you start

- The connection strings of both databases, in `TALLY_REPORTING_DB_URL` and
  `TALLY_ENGINE_DB_URL`, and `tally-reporting-admin` and `tally-engine` at the
  version the services run.
- A Reporting API that names the engine database in
  `TALLY_REPORTING_ENGINE_DB_URL` and leaves `TALLY_METRICS_ENABLED` at `true`.
  Without the engine database the report lists the volumes with no cost.
- `tally-engine tick` running on its schedule with
  `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` above 0 and
  `TALLY_ENGINE_TO_DATE_RESOURCE_TYPES` at its default `volume`, so that every
  tick stores what each volume cost in the running month.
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
   applied migration 14
   applied migration 7
   ```

   Reporting migration 14 adds `state_since` to the projection, the instant the
   current state of a resource began. Engine migration 7 adds the table a cost
   snapshot stores what each volume's current state cost in. A chain further
   behind prints the migrations before these as well, and
   [migrate both databases](/how-to/engine/migrate-both-databases) covers the
   order, the roles and a failed apply.

## Wait for state_since

1. Read the log of the Reporting API for the pass that fills `state_since` on
   the rows written before migration 14. It runs at the start of every pod and
   then once an hour:

   ```sh
   kubectl -n tally logs deploy/reporting-api | grep 'state_since'
   ```

   ```json
   {"time":"2026-12-11T09:02:41.512Z","level":"INFO","msg":"filled state_since","service":"tally-reporting","replayed":18432,"left":0}
   ```

   `replayed` counts the rows the pass folded again from their history, and
   `left` the rows that still have no `state_since`. A pass over a large
   projection takes as long as a rebuild, and the volumes it has not reached
   yet are left out of the report until it does.
   `tally_projection_replays_total` rises while it runs.

2. Read a `left` above 0 as rows whose history the pass could not replay, the
   events of a resource that are gone for example. The next pass tries them
   again an hour later. A pass where a row's replay failed logs
   `could not fill state_since` in place of `filled state_since`, with
   `left` as well. The line names the first 20 rows whose replay failed, each
   with its error, and counts the rest, and the pass still fills the rows
   after them. A `could not fill state_since` line without `left` is a pass
   that ended early: it could not list or count the rows, or every row of one
   of its batches of up to 100 rows failed on its own with an error of the
   database rather than of its history, which is the database refusing the
   writes (a read-only database or a revoked grant).

## Read the volumes and the sums

1. List the volumes. `min_days` is how long the state has held at least, and
   leaving it out applies the deployment's threshold:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/unattached-volumes?cloud=os-prod-eu1&min_days=90&limit=1" | jq .
   ```

   ```json
   {
     "items": [
       {
         "cloud": "os-prod-eu1",
         "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
         "resource_id": "0b8e2c1a-5d3f-4e7a-9c6b-2f1d0e8a7b6c",
         "state": "available",
         "state_since": "2026-09-02T14:21:07Z",
         "unattached_seconds": 8636933,
         "size_gb": 500.0000,
         "volume_type": "ssd",
         "costs": [
           {
             "currency": "EUR",
             "amount": 119.75
           }
         ],
         "cost_through": "2026-12-11T13:00:00Z"
       }
     ],
     "next_cursor": "WyJvcy1wcm9kLWV1MSIsIjBiOGUyYzFhLTVkM2YtNGU3YS05YzZiLTJmMWQwZThhN2I2YyJd",
     "min_days": 90,
     "as_of": "2026-12-11T13:30:00.231791283Z"
   }
   ```

   `costs` holds the base rated amounts since
   `state_since`, before the discounts and kickbacks a statement applies, and
   `cost_through` is how far they reach: the newest cost snapshot, or the end
   of the last month a completed run or a snapshot covers. Pass `next_cursor`
   back as `cursor` for the next page.

2. Sum the volumes per project:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/reports/unattached-volumes/projects?cloud=os-prod-eu1&min_days=90" | jq '.items[0]'
   ```

   ```json
   {
     "cloud": "os-prod-eu1",
     "project_id": "4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",
     "volumes": 3,
     "size_gb": 1200.0000,
     "costs": [
       {
         "currency": "EUR",
         "amount": 287.40
       }
     ]
   }
   ```

   The sums read at most 10,000 volumes. Above that the answer is 422
   `urn:tally:error:result_too_large`: name a `cloud` or a `project_id` to
   narrow the request.

3. Expect 403 for a `project` token. The answer carries rated cost, which has
   no project-scoped view.

## Set the threshold

1. Set the threshold and the refresh interval of the gauges in the
   environment of the Reporting API:

   ```sh
   TALLY_REPORTING_UNATTACHED_VOLUME_DAYS=30
   TALLY_REPORTING_UNATTACHED_VOLUME_REFRESH_S=900
   ```

   The days apply to a request that names no `min_days` and to the gauges, and
   take a value from 0 to 3650. The interval is in seconds and must be
   positive. The [Reporting API settings](/reference/configuration/tally-reporting)
   page states both.

2. Leave `TALLY_ENGINE_TO_DATE_RESOURCE_TYPES` at `volume` on the engine. Set
   to the empty string, the engine stores no amount per volume, and the cost of
   a volume reaches only to the end of the last month a completed run covers.

## Open the dashboard

1. Open `Tally / Unattached Volumes` in the folder `Tally` and set the
   `Reporting API` textbox, the variable `api_base`, to the address the
   Reporting API is published under, for example
   `https://api.tally.127-0-0-1.nip.io:8443` on the dev overlay.

2. Follow the link of a row of either project table to the volumes of that
   project. The browser sends no token, so the link answers 401; send the same
   URL with `curl` and the token as above.

## Check the result

1. Reach the Reporting API's `/metrics` inside the cluster and read the
   threshold:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -s http://127.0.0.1:8082/metrics | grep '^tally_unattached_volume_min_days'
   ```

   ```text
   tally_unattached_volume_min_days 30
   ```

   The gauge is there once the first refresh after the start has run. When it
   is missing, read the log for `could not refresh the unattached-volume gauges`,
   which carries the error. Stop the port-forward with `kill %1`.

2. Call the list without `min_days` and check that it answers 200 with
   `min_days` at the threshold you set.

3. Check that the five stat panels of the dashboard carry values. `Projects
   left out` above 0 means more than 2,000 projects hold unattached volumes;
   the other panels leave those projects out, and the Reporting API still
   lists their volumes.
