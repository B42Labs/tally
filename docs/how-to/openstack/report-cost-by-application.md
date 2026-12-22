---
title: Report cost by application
description: Name the metadata key that carries the application of an instance or a volume, check what a sync books for it, and read the cost of a project per application.
quadrant: how-to
audience: operator
---

# Report cost by application

This guide names one metadata key per OpenStack cloud. Tally records the value
of that key with every instance and volume, splits the usage where the value
changes, and reports it as `application`, with `untagged` for a resource that
carries no such key. Where the value is read is in
[the notification mapping](/reference/formats/notification-mapping#the-application),
and what a sync does with it is in
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud).

## Before you start

- A deployment whose databases and services are all at the release that records
  applications, rolled out in the order of
  [roll out the services after the chains](/how-to/engine/migrate-both-databases#roll-out-the-services-after-the-chains).
- A cloud whose collector reaches the Reporting API, and whose Reporting API
  reconciles it, as
  [connect the collector to an OpenStack cloud](/how-to/openstack/connect-the-collector)
  and [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) set up.
- Instances and volumes that carry the key in their metadata.
  `openstack server set --property` and `openstack volume set --property` write
  it.
- The shared internal token in `TALLY_REPORTING_INTERNAL_TOKEN`, and a
  `read_all` token in `TALLY_API_TOKEN`, issued as in
  [issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials).
- For the cost, a Reporting API that reads the engine database and a completed
  run, as
  [read rated cost through the API](/how-to/engine/read-rated-cost-through-the-api)
  asks for.
- `curl` and `jq` on the machine.

## Find the key

1. Start the collector's dump as in
   [verify a deployment with the dump](/how-to/openstack/verify-a-deployment-with-the-dump#start-the-dump),
   leave it running while the cloud is in use, and stop it with Ctrl-C. Then
   list the metadata keys the instances and volumes in `dump.jsonl` carry:

   ```sh
   jq -r 'select((.event_type // "") | test("^(compute\\.instance|volume)\\."))
     | .payload.metadata
     | if type == "object" then keys[] elif type == "array" then .[].key else empty end' \
     dump.jsonl | sort | uniq -c
   ```

   ```text
        41 application
        17 cost-center
   ```

   The key is matched exactly, case included, so `Application` and
   `application` are two keys. The value is taken as it stands, so `web` and
   `Web` are two applications.

2. Look at the metadata of both resource types. Nova prints an object, cinder a
   list of objects with a `key` and a `value`:

   ```sh
   jq -c 'select(.event_type == "compute.instance.create.end" or .event_type == "volume.create.end")
     | {event_type, metadata: .payload.metadata}' dump.jsonl
   ```

   ```json
   {"event_type":"compute.instance.create.end","metadata":{"application":"billing-api","cost-center":"4711"}}
   {"event_type":"volume.create.end","metadata":[{"key":"application","value":"billing-api"}]}
   ```

   `"metadata":null` is a release that publishes none. Its events leave the
   application as it was, and the syncs alone deliver it. `[redacted]` in place
   of a value is the dump's own doing, for a nova key whose name contains
   `password`, `token`, `secret` or `connection_info`; the collector records
   the value all the same.

3. Delete the file:

   ```sh
   rm dump.jsonl
   ```

## Set the key in both places

The collector and the Reporting API each read the key from their own
configuration, and the two have to name the same one.

1. Set `TALLY_OSC_APPLICATION_KEY` in the environment of the collector. That is
   `deploy/kubernetes/overlays/prod/collector.env` for the prod overlay and
   `/etc/default/tally-openstack-collector` for the Debian package:

   ```text
   TALLY_OSC_APPLICATION_KEY=application
   ```

2. Set `application_key` under `adapter_config` of the same cloud in the clouds
   file. That is
   `deploy/kubernetes/overlays/prod/reconciliation/clouds-config.yaml` for the
   prod overlay:

   ```yaml
   clouds:
     - cloud: os-prod-eu1
       platform: openstack
       adapter: openstack
       adapter_config:
         os_cloud: os-prod-eu1
         include_octavia: true
         application_key: application
   ```

   A cloud that records no application leaves the line out. An empty value is
   refused and fails every sync of the cloud.

3. Restart both. On the prod overlay, `make prod-up PROD_CONTEXT=<ctx>` rolls
   the two Deployments whose files changed. Elsewhere, restart the Reporting
   API and the collector:

   ```sh
   kubectl rollout restart deployment/reporting-api
   kubectl rollout status deployment/reporting-api
   sudo systemctl restart tally-openstack-collector
   ```

## Run the first sync

1. [Trigger a sync](/how-to/openstack/reconcile-a-cloud#trigger-a-sync) of the
   cloud, or let the schedule run it:

   ```sh
   curl -sS -X POST \
     -H "Authorization: Bearer $TALLY_REPORTING_INTERNAL_TOKEN" \
     https://tally-reporting.internal/internal/sync/os-prod-eu1
   ```

   ```json
   {"stats":{"created":0,"deleted":0,"refreshed":41,"updated":0},"sync_run_id":"6c1f0a94-3b52-4d7e-8f10-2a5b7c9d0e13"}
   ```

   `refreshed` counts one `sync.update` for every instance and volume that
   carries the key
   ([what a run counts as refreshed](/explanation/how-reconciliation-observes-a-cloud#what-a-run-counts-as-refreshed)).
   A resource the cloud is changing at that moment, or changed within the last
   `TALLY_REPORTING_SYNC_SETTLE_S` seconds, is left to a later run. Where the
   schedule ran first, its row in `sync_runs` holds the count, which
   [reconcile a cloud](/how-to/openstack/reconcile-a-cloud#check-the-result)
   reads back. A setting the adapter refuses shows here as well, as a 500 whose
   reason is in that row.

2. Read the intervals of one tagged instance. The application starts at the
   sync, and the time before it stays `untagged`:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_API_TOKEN" \
     https://tally-reporting.internal/api/v1/resources/os-prod-eu1/instance/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d/lifecycle \
     | jq -c '.intervals[] | {from, to, application}'
   ```

   ```json
   {"from":"2026-06-02T08:11:40Z","to":"2026-07-09T14:32:07.204581Z","application":"untagged"}
   {"from":"2026-07-09T14:32:07.204581Z","to":null,"application":"billing-api"}
   ```

## Read the cost per application

1. Read the cost of every project of a run. `applications` holds one amount per
   application, ordered by name, and adds up to `base`:

   ```sh
   run=3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4
   curl -sS -H "Authorization: Bearer $TALLY_API_TOKEN" \
     "https://tally-reporting.internal/api/v1/runs/$run/costs" \
     | jq -c '.items[] | {project_id, base, applications}'
   ```

   ```json
   {"project_id":"9c4a1b2d3e4f5061728394a5b6c7d8e9","base":197.04,"applications":[{"amount":107.50,"application":"billing-api"},{"amount":48.74,"application":"untagged"},{"amount":40.80,"application":"web-shop"}]}
   ```

   Discounts and surcharges apply to the statement as a whole, so `total` is
   not split by application. A page holds 100 projects unless `limit` asks for
   up to 200, and a `next_cursor` that is not null is passed back as `cursor`
   for the next page.

2. Read the line items of the project's statement. A resource whose application
   changed during the month has one line per application:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_API_TOKEN" \
     "https://tally-reporting.internal/api/v1/runs/$run/documents/os-prod-eu1/9c4a1b2d3e4f5061728394a5b6c7d8e9" \
     | jq -c '.line_items[] | {resource_id, application, total}'
   ```

   ```json
   {"resource_id":"1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d","application":"billing-api","total":107.50}
   {"resource_id":"1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d","application":"untagged","total":41.30}
   {"resource_id":"2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e","application":"web-shop","total":40.80}
   {"resource_id":"7f8e9d0c-1b2a-4c3d-9e4f-5a6b7c8d9e0f","application":"untagged","total":7.44}
   ```

3. Read the same from a CSV export, which
   [export a run](/how-to/engine/export-a-run) writes. `application` is the last
   column of `rated.csv`, so cutting from column 18 on keeps a value that holds
   a comma whole:

   ```sh
   grep -E '^run_id,|,1a2b3c4d-.*,vcpus,' ./2026-07/csv/rated.csv | cut -d, -f9,12,14,16,18-
   ```

   ```text
   resource_id,from_ts,dimension,amount,application
   1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,2026-07-01T00:00:00Z,vcpus,16.52,untagged
   1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d,2026-07-09T14:32:07.204581Z,vcpus,43.00,billing-api
   ```

   A value that starts with `=`, `+`, `-` or `@` stands in the file with an
   apostrophe in front, as on every text column of
   [the CSV tables](/reference/formats/exports#csv-tables).

## What to expect

- The month the key is set in starts as `untagged` for every resource that
  exists, and the usage of a tagged one splits once, at the first sync.
- A tag that is set, changed or removed later is dated at the next sync, which
  the prod overlay runs every 10 minutes, or at the next
  [notification the collector maps](/reference/formats/notification-mapping#the-table)
  for that resource, whichever comes first. A cloud without reconciliation has
  the notifications alone.
- Only instances and volumes take part. Snapshots, backups, images, floating
  IPs and load balancers are reported as `untagged`.
- Another key applies from the moment it is set. The next sync books one
  `refreshed` correction per resource whose value differs, and the usage
  before it keeps the old application.
- Removing the key from both places clears nothing. Every resource keeps its
  last application until it is deleted, and a resource created afterwards is
  `untagged`.
- Two different keys in the two places make events and syncs overwrite each
  other, and every overwrite splits the usage. It shows as a `refreshed` count
  that stays above zero from run to run on a cloud whose tags nobody changes. On
  a cloud that sets `include_rgw`, the volumes of the buckets
  [count there too](/explanation/how-reconciliation-observes-a-cloud#what-a-run-counts-as-refreshed).
  Set the same key in both places to end it.
- An event that arrives after the month was finalized can move usage from one
  application to another, which
  [a correction](/how-to/engine/correct-a-finalized-period#check-the-result)
  books as a credit note that can add up to 0.00.
- Every split is rounded on its own, so a tag that changes often can
  [shift a total](/explanation/money-and-rounding#what-a-split-does-to-a-total)
  by cents.

## Check the result

1. Count the fleet per application. `group_by` has to name `cloud` and
   `resource_type` beside `application`:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'https://tally-reporting.internal/api/v1/stats/resources?group_by=cloud,resource_type,application' \
     | jq -c '.items[]'
   ```

   ```json
   {"application":"untagged","cloud":"os-prod-eu1","count":18,"resource_type":"floating_ip"}
   {"application":"billing-api","cloud":"os-prod-eu1","count":12,"resource_type":"instance"}
   {"application":"untagged","cloud":"os-prod-eu1","count":4,"resource_type":"instance"}
   {"application":"web-shop","cloud":"os-prod-eu1","count":9,"resource_type":"instance"}
   {"application":"billing-api","cloud":"os-prod-eu1","count":14,"resource_type":"volume"}
   {"application":"untagged","cloud":"os-prod-eu1","count":11,"resource_type":"volume"}
   {"application":"web-shop","cloud":"os-prod-eu1","count":6,"resource_type":"volume"}
   ```

   Where every instance and volume still reads `untagged` after a completed
   sync, compare the `application_key` of the clouds file with what
   [find the key](#find-the-key) printed, case included.

2. [Run the sync](#run-the-first-sync) again. Once a run has booked every
   tagged resource and no tag changes, `refreshed` is back to 0, apart from
   what else it counts, such as a load balancer that gained a listener.

3. Hold the applications of every project against its `base`. The loop walks
   every page and prints one `true` per page of 200 projects when all of them
   add up:

   ```sh
   url="https://tally-reporting.internal/api/v1/runs/$run/costs?limit=200"
   next=
   while :; do
     page="$(curl -sS -H "Authorization: Bearer $TALLY_API_TOKEN" "$url${next:+&cursor=$next}")"
     echo "$page" | jq '[.items[] | ([.applications[].amount] | add // 0) - .base | fabs < 0.005] | all'
     next="$(echo "$page" | jq -r '.next_cursor // empty')"
     [ -n "$next" ] || break
   done
   ```

   ```text
   true
   ```
