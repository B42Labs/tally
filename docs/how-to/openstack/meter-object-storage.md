---
title: Meter object storage
description: Give the sync a read-only user of the Ceph Object Gateway, price the stored volume, and have a sync book every bucket under the project that owns it.
quadrant: how-to
audience: operator
---

# Meter object storage

This guide has a sync book the buckets of a Ceph Object Gateway as the resource
type `bucket`, and prices the volume they store. The gateway sends no
notification, so the sync is the only source of a bucket. How a sync reads the
gateway is in
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud),
and why it books a changed volume at most once a day is in
[the daily volume of a bucket](/explanation/how-reconciliation-observes-a-cloud#the-daily-volume-of-a-bucket).

## Before you start

- A cloud whose object storage is a Ceph Object Gateway that authenticates its
  users against Keystone, and whose Reporting API reconciles the cloud as
  [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) sets up.
- Ceph 19.2.5, 20.2.2 or 21.1.0 or later, if the gateway holds buckets without
  an index or buckets of another zonegroup. An earlier Ceph answers such a
  bucket with an empty body, and one of them fails the buckets of every sync.
- `radosgw-admin` on a host with an admin keyring of the Ceph cluster.
- The admin API of the gateway reachable from the Reporting API's pod. Address it
  by a host name the gateway is configured with, or by IP address. A proxy in
  front of it has to pass the `Host` header and the path on unchanged, because
  the signature of a request covers both. The clocks of the two hosts may differ
  by 15 minutes at most.
- `OS_CLIENT_CONFIG_FILE` set on the Reporting API, as the `reconciliation`
  component sets it.
- `tally-reporting-admin` and `tally-engine` of the release, with their
  subcommands on the
  [reporting admin CLI](/reference/command-line/tally-reporting-admin) and the
  [engine CLI](/reference/command-line/tally-engine) pages.
- Both databases reachable from the machine you run the CLIs on. The
  [Reporting API settings](/reference/configuration/tally-reporting) page
  names `TALLY_REPORTING_DB_URL`, and the
  [engine settings](/reference/configuration/tally-engine) page names
  `TALLY_ENGINE_DB_URL`.
- `kubectl` against the cluster that runs the Reporting API, and `curl` and `jq`
  on the machine.
- The shared internal token in `TALLY_REPORTING_INTERNAL_TOKEN`, and a
  `read_all` token in `TALLY_API_TOKEN`, issued as in
  [issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials).

## Create the gateway user

1. Create a gateway user that may read buckets and nothing else:

   ```sh
   radosgw-admin user create --uid=tally --display-name=Tally --caps="buckets=read"
   ```

   The output below follows Ceph's documentation and was not captured from a
   run. It is cut to the members this guide needs:

   ```json
   {
       "user_id": "tally",
       "display_name": "Tally",
       "keys": [
           {
               "user": "tally",
               "access_key": "EXAMPLEACCESSKEY",
               "secret_key": "example-secret-key"
           }
       ],
       "caps": [
           {
               "type": "buckets",
               "perm": "read"
           }
       ]
   }
   ```

   Grant the user no other capability. `metadata=read` and `users=read` let
   whoever holds its keys read the secret keys of other gateway users
   ([a credential that only reads](/explanation/how-reconciliation-observes-a-cloud#a-credential-that-only-reads)).

2. Keep `access_key` and `secret_key` for the next step.

## Give the sync the key pair

1. Add `rgw_admin` to the cloud's entry in the `clouds.yaml` the Reporting API's
   Secret carries. On the prod overlay that is `secrets/clouds.yaml`:

   ```yaml
   clouds:
     os-prod-eu1:
       # auth, region_name and interface stay as they are
       rgw_admin:
         endpoint: https://rgw.example.com/admin
         access_key: EXAMPLEACCESSKEY
         secret_key: example-secret-key
   ```

   `endpoint` includes the admin path of the gateway, `/admin` unless
   `rgw_admin_entry` names another one. The `cacert` of the entry applies to the
   gateway as well.
   [The gateway credential](/reference/configuration/clouds-file#the-gateway-credential)
   describes the members, and how a `secure.yaml` overrides them.

   An earlier release ignores the member, so it can go in before the upgrade and
   stay after a rollback.

2. Update the Secret, as in
   [mount the clouds file](/how-to/openstack/reconcile-a-cloud#mount-the-clouds-file).
   The prod overlay generates it from the file when you deploy the release below.

## Register the resource type

1. Apply the reporting chain of the release. Its migration 22 registers the size
   schema of `bucket`:

   ```sh
   export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 22
   ```

2. Roll the Reporting API to the release. On the prod overlay, set the `newTag`
   values to the release and run `make prod-up PROD_CONTEXT=<ctx>` as in
   [deploy the overlay](/how-to/cluster/deploy-the-collecting-stack#deploy-the-overlay).
   The collectors need no new release for this, because they never see a bucket.

## Price the buckets

1. Copy the catalog you bill with to a file of a new version, set `version` and
   `valid_from` to the first month that bills buckets, and add the entry under
   `openstack`. The price below is the one of
   [`pricing/2026-03.yaml`](https://github.com/B42Labs/tally/blob/main/pricing/2026-03.yaml),
   per GiB and hour:

   ```yaml
   version: "2026-07"
   valid_from: "2026-07-01T00:00:00Z"
   currency: "EUR"

   pricing:
     openstack:
       # every entry of the catalog you bill with, and then:
       bucket:
         dimensions:
           - metric: "size_gb"
             type: "time_gauge"
             price_per_unit_hour: "0.0001"
   ```

   A database that bills with the `2026-03` of an earlier release refuses the
   edited `pricing/2026-03.yaml` of this release with
   `this version is already imported and prices something else, and a corrected price belongs in a new version`.
   It keeps its `2026-03` and takes buckets through the new version above.

2. Import the file:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   tally-engine pricing import pricing/2026-07.yaml
   ```

   ```text
   imported pricing model 2026-07 valid from 2026-07-01T00:00:00Z
   ```

   A run over a month this version does not price lists the buckets under
   `unpriced` and bills nothing for them.

## Have a sync list the buckets

1. Set `include_rgw: true` in the cloud's entry of the clouds file. On the prod
   overlay that is `reconciliation/clouds-config.yaml`:

   ```yaml
   clouds:
     - cloud: os-prod-eu1
       platform: openstack
       adapter: openstack
       adapter_config:
         os_cloud: os-prod-eu1
         include_octavia: true
         include_rgw: true
   ```

   A Reporting API of an earlier release refuses the key and fails every sync
   of the cloud, so the key goes in after the rollout above, and comes out
   before a rollback below this release.

2. Restart the Reporting API, which reads its clouds once, at startup. On the
   prod overlay, `make prod-up PROD_CONTEXT=<ctx>` generates the ConfigMap
   anew and rolls the Reporting API with it; elsewhere:

   ```sh
   kubectl rollout restart deployment/reporting-api
   kubectl rollout status deployment/reporting-api
   ```

   ```text
   deployment "reporting-api" successfully rolled out
   ```

## Run a sync

The outputs below come from the development cluster, whose simulated cloud
`os-sim` holds six buckets.

1. Run one sync of the cloud:

   ```sh
   curl -sS -X POST \
     -H "Authorization: Bearer $TALLY_REPORTING_INTERNAL_TOKEN" \
     https://tally-reporting.internal/internal/sync/os-prod-eu1
   ```

   ```json
   {"stats":{"created":6,"deleted":0,"refreshed":0,"updated":0},"sync_run_id":"11671be7-e71c-4ebb-862b-8072944320a4"}
   ```

   `created` counts a `sync.create` for every bucket the gateway holds, beside
   whatever else the run corrected.

2. Read the run back:

   ```sql
   SELECT started_at, status, stats->'errors' AS errors
   FROM sync_runs
   WHERE cloud = 'os-prod-eu1'
   ORDER BY started_at DESC
   LIMIT 1;
   ```

   ```text
          started_at       |  status   | errors
   ------------------------+-----------+--------
    2026-07-10 09:46:32+00 | completed | []
   ```

   A gateway that cannot be read ends the run `failed` with
   `enumerating bucket: ...` in `errors`, while the corrections of the other
   types still land.

The switch has nine consequences:

- Metering starts at the first sync that sees a bucket. The gateway keeps no
  history of the volume, so nothing is billed for the time before it.
- A changed volume is booked by the first sync that sees it on a UTC day that
  holds no event of the bucket yet, and stands for the rest of that day. On the
  day a bucket is first booked, the volume of that first sync stands. A bucket
  filled and emptied between two bookings is not billed for it.
- A bucket whose volume changes every day has one usage record per day, each
  rounded to cents on its own. At 0.0001 EUR per GiB and hour, such a bucket is
  billed 0.00 below about 2.08 GiB, so 500 buckets of 1 GiB cost nothing instead
  of about 37 EUR a month. Between about 2.08 and 4.17 GiB, a day is worth between
  half a cent and a cent and is billed as a whole cent
  ([what a split does to a total](/explanation/money-and-rounding#what-a-split-does-to-a-total)).
- `created` and `deleted` buckets count toward
  [`TallyReconciliationDriftHigh`](/reference/observability/alert-rules#tallyreconciliationdrifthigh),
  so more than 50 of them within six hours fire it. The first sync after the
  restart does not, because the counter of the new pod starts with what that sync
  books. A changed volume counts under `refreshed`, which the alert leaves out.
- A sync sends the gateway one request per bucket and spends at most half of the
  time it has left on them. A run whose errors hold `enumerating bucket: ` with
  `context deadline exceeded` needs
  [a longer budget](/how-to/openstack/reconcile-a-cloud#give-a-large-cloud-a-longer-budget).
- One bucket the gateway cannot answer ends every run `failed` until it can. The
  other buckets and types are still booked, and no bucket is booked as deleted in
  that time. [`TallySyncErrors`](/reference/observability/alert-rules#tallysyncerrors)
  fires as long as that lasts, and
  [`TallySyncStale`](/how-to/alerts/TallySyncStale) as well if the Reporting API
  completed a run of the cloud since it started.
- The noncurrent versions of a versioned bucket count toward its volume.
- A bucket without an index, or one of another zonegroup, is not measured. The
  Reporting API logs
  `leaving out the buckets the gateway reports no usage of, because they have no index or belong to another zonegroup`
  once per run, with their number and the name of the first.
- With `include_rgw` switched off again, a sync lists no bucket and ends none.
  The ones already booked stay live and are billed at their last volume.

## Check the result

1. List the buckets the Reporting API holds for the cloud:

   ```sh
   curl -sS \
     -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'https://tally-reporting.internal/api/v1/resources?cloud=os-prod-eu1&resource_type=bucket&limit=1'
   ```

   ```json
   {"items":[{"application":"untagged","cloud":"os-sim","created_at":"2026-07-10T09:46:32Z","deleted_at":null,"first_event_at":"2026-07-10T09:46:32Z","last_event_at":"2026-07-10T09:46:32Z","last_event_type":"sync.create","last_payload":{"size":{"size_gb":86.75},"state":"active"},"platform":"openstack","project_id":"018504a6cc10019a40e3f9eef4dae529","resource_id":"018504a6cc10019a40e3f9eef4dae529/assets","resource_type":"bucket","size":{"size_gb":86.75},"state":"active"}],"next_cursor":"WyJvcy1zaW0iLCJidWNrZXQiLCIwMTg1MDRhNmNjMTAwMTlhNDBlM2Y5ZWVmNGRhZTUyOS9hc3NldHMiXQ"}
   ```

   `resource_id` is the name the gateway lists the bucket under, its tenant and
   its own name, and `size_gb` is the volume in GiB.

2. Read the events of one bucket. The slash in its id is written as `%2F`, and
   the request goes to the Service. Envoy Gateway redirects an encoded slash to a
   plain one, so the hostname it publishes answers this request with a 307, and
   the path it names with a 404:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -sS \
     -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'http://127.0.0.1:8082/api/v1/resources/os-prod-eu1/bucket/018504a6cc10019a40e3f9eef4dae529%2Fexports/lifecycle' \
     | jq -c '.events[] | {timestamp, event_type, size: .payload.size}'
   kill %1
   ```

   ```json
   {"timestamp":"2026-07-10T09:46:32Z","event_type":"sync.create","size":{"size_gb":34.75}}
   {"timestamp":"2026-07-16T13:43:36Z","event_type":"sync.update","size":{"size_gb":0}}
   {"timestamp":"2026-07-23T20:35:58Z","event_type":"sync.delete","size":null}
   ```

   The bucket of this example was emptied and later deleted. Each event is dated
   at the sync that booked it.
