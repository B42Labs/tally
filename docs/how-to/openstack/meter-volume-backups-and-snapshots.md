---
title: Meter volume backups and snapshots
description: Upgrade a deployment to the release that books cinder's volume snapshots and backups, and have a sync book the ones a cloud already holds.
quadrant: how-to
audience: operator
---

# Meter volume backups and snapshots

This guide upgrades a deployment to the release that meters cinder's volume
snapshots and backups as the resource types `volume_snapshot` and
`volume_backup`, prices both, and has a sync book the ones the cloud already
holds. What each is booked from and with which size is in
[the snapshots and the backups of a volume](/reference/formats/notification-mapping#the-snapshots-and-the-backups-of-a-volume).

## Before you start

- A cloud whose collectors reach the Reporting API, and whose Reporting API
  reconciles it as [reconcile a cloud](/how-to/openstack/reconcile-a-cloud)
  sets up.
- `tally-reporting-admin` and `tally-engine` of the release, with their
  subcommands on the
  [reporting admin CLI](/reference/command-line/tally-reporting-admin) and the
  [engine CLI](/reference/command-line/tally-engine) pages.
- Both databases reachable from the machine you run the CLIs on. The
  [Reporting API settings](/reference/configuration/tally-reporting) page
  names `TALLY_REPORTING_DB_URL`, and the
  [engine settings](/reference/configuration/tally-engine) page names
  `TALLY_ENGINE_DB_URL`.
- For a sync that reads with an application credential restricted by access
  rules, the `openstack` client and the entry that authenticates the same
  account with its password, `os-prod-eu1-password` in
  [restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests).
- `kubectl` against the cluster that runs the Reporting API.
- The shared internal token in `TALLY_REPORTING_INTERNAL_TOKEN`, and a
  `read_all` token in `TALLY_API_TOKEN`, issued as in
  [issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials).

## Replace the sync's credential

Skip this section for a sync that reads with the account's password, or with
a credential that carries no access rules.

1. Create a new credential as in step 2 of
   [restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests),
   with the rules the current one carries and these two beside them:

   ```json
   {"service": "block-storage", "method": "GET", "path": "/**/snapshots/detail"},
   {"service": "block-storage", "method": "GET", "path": "/**/backups/detail"}
   ```

   Keystone cannot add a rule to an existing credential.

2. Replace the entry the Secret carries with the new credential, as in step 3
   of that section.

## Register the two resource types

1. Apply the reporting chain of the release. Its migration 13 registers the
   size schemas of both types:

   ```sh
   export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 13
   ```

   The chain goes before a collector of the release runs, because the Reporting
   API refuses an event of a pair no row registers and keeps it in
   `rejected_events`.

2. Roll the Reporting API to the release, and the collectors after it. On the
   prod overlay, set the `newTag` values to the release and run
   `make prod-up PROD_CONTEXT=<ctx>` as in
   [deploy the overlay](/how-to/cluster/deploy-the-collecting-stack#deploy-the-overlay).
   Its Job `tally-migrate` answers `nothing to apply` for the reporting chain,
   and it waits for the Reporting API. Then wait for the collector:

   ```sh
   kubectl --context <ctx> -n tally rollout status deployment/openstack-collector
   ```

   ```text
   deployment "openstack-collector" successfully rolled out
   ```

   A collector installed from the Debian package is upgraded after the
   Reporting API as in
   [upgrade, remove and purge](/how-to/openstack/install-the-debian-package#upgrade-remove-and-purge).

## Price the two types

1. Copy the catalog you bill with to a file of a new version, set `version` and
   `valid_from` to the first month that bills the two types, and add their
   entries under `openstack`. The prices below are those of
   [`pricing/2026-03.yaml`](https://github.com/B42Labs/tally/blob/main/pricing/2026-03.yaml):

   ```yaml
   version: "2026-08"
   valid_from: "2026-08-01T00:00:00Z"
   currency: "EUR"

   pricing:
     openstack:
       # every entry of the catalog you bill with, and then:
       volume_snapshot:
         dimensions:
           - metric: "size_gb"
             type: "time_gauge"
             price_per_unit_hour: "0.00008"
       volume_backup:
         dimensions:
           - metric: "size_gb"
             type: "time_gauge"
             price_per_unit_hour: "0.00006"
         type_modifiers:
           full: "1.0"
           incremental: "0.5"
   ```

   A database that bills with the `2026-03` of an earlier release can take the
   edited `pricing/2026-03.yaml` of this release only after a reset, because it
   refuses a version it already imported with
   `this version is already imported and prices something else, and a corrected price belongs in a new version`.
   Dropping the database deletes every run, finalized period, statement,
   correction and cost snapshot it holds, so a reset fits only a database whose
   billing history nobody needs, such as one a demo filled. A database that
   holds billing history keeps its `2026-03` and takes the two types through
   the new version above. Reset a database without billing history by dropping
   and creating it, and apply its chain as in
   [migrate both databases](/how-to/engine/migrate-both-databases) before the
   import below.

2. Import the file:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   tally-engine pricing import pricing/2026-08.yaml
   ```

   ```text
   imported pricing model 2026-08 valid from 2026-08-01T00:00:00Z
   ```

## Run a sync

1. Run one sync of the cloud:

   ```sh
   curl -sS -X POST \
     -H "Authorization: Bearer $TALLY_REPORTING_INTERNAL_TOKEN" \
     https://tally-reporting.internal/internal/sync/os-prod-eu1
   ```

   ```json
   {"sync_run_id": "...", "stats": {"created": 14, "updated": 0, "refreshed": 0, "deleted": 0}}
   ```

   `created` counts a `sync.create` for every snapshot and every backup the
   cloud holds, beside whatever else the run corrected.

2. Read the run back:

   ```sql
   SELECT started_at, status, stats->'errors' AS errors
   FROM sync_runs
   WHERE cloud = 'os-prod-eu1'
   ORDER BY started_at DESC
   LIMIT 1;
   ```

   ```text
            started_at         |  status   | errors
   ----------------------------+-----------+--------
    2026-08-03 09:12:00.418+00 | completed |
   ```

The upgrade has three consequences:

- The first sync books a `sync.create` for every existing snapshot and backup,
  dated at its `created_at`, so
  [`tally-engine detect-late`](/how-to/engine/detect-late-events) lists them
  in finalized periods and
  [`tally-engine correct`](/how-to/engine/correct-a-finalized-period) bills
  them there at the prices of the version the finalized run used, which bills
  nothing for a type that version does not price.
- A backup a sync finds is billed from the instant cinder accepted it, and one
  the bus announced from the instant cinder finished it, which differ by the
  time the backup took.
- A credential without the two rules of
  [replace the sync's credential](#replace-the-sync-s-credential) ends every
  sync `failed` with `enumerating volume_snapshot: ...` and
  `enumerating volume_backup: ...` in `stats.errors`, while the corrections of
  the other types still land.

## Check the result

1. List the backups the Reporting API holds for the cloud:

   ```sh
   curl -sS \
     -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'https://tally-reporting.internal/api/v1/resources?cloud=os-prod-eu1&resource_type=volume_backup'
   ```

   ```json
   {"items":[{"application":"untagged","cloud":"os-prod-eu1","created_at":"2026-05-14T02:10:33Z","deleted_at":null,"first_event_at":"2026-05-14T02:10:33Z","last_event_at":"2026-05-14T02:10:33Z","last_event_type":"sync.create","last_payload":{"size":{"size_gb":100,"type":"incremental"},"state":"available"},"platform":"openstack","project_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","resource_id":"6d4a2f18-3b9c-4e71-a5d0-8f2e6c1b9d47","resource_type":"volume_backup","size":{"size_gb":100,"type":"incremental"},"state":"available"}],"next_cursor":null}
   ```

   Every backup carries its `size_gb` and whether it is `full` or
   `incremental`. The same call with `resource_type=volume_snapshot` lists the
   snapshots, each with its `size_gb`.
