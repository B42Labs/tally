---
title: Meter file shares
description: Upgrade a deployment to the release that books manila's file shares, have a sync book the ones a cloud already holds, and price them by share type.
quadrant: how-to
audience: operator
---

# Meter file shares

This guide upgrades a deployment to the release that meters manila's file
shares as the resource type `share`, prices it by size, time and share type,
and has a sync book the shares the cloud already holds. What a share is booked
from and with which size is in
[the shares of a project](/reference/formats/notification-mapping#the-shares-of-a-project),
and how a sync lists them is in
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud).

## Before you start

- A cloud that runs manila, whose collectors reach the Reporting API, and
  whose Reporting API reconciles it as
  [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) sets up.
- Access to `manila.conf` on the hosts that run `manila-share`, and
  permission to restart it, or the Kolla configuration as in
  [enable notifications on a Kolla deployment](/how-to/openstack/connect-the-collector#enable-notifications-on-a-kolla-deployment).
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

## Switch manila's notifications on

1. Set the notification driver in `manila.conf`, and restart `manila-share`,
   which sends the notifications of a share:

   ```ini
   [oslo_messaging_notifications]
   driver = messagingv2
   ```

   ```sh
   systemctl restart manila-share
   systemctl is-active manila-share
   ```

   ```text
   active
   ```

   Manila sets no `control_exchange`, so it publishes on oslo's default,
   `openstack`, the exchange cinder publishes on and the collector binds by
   default.

2. Create a share, or wait for a user to, and read the collector's counters
   for manila's types:

   ```sh
   curl -sS http://127.0.0.1:8080/metrics | grep -E '^tally_collector_(consumed|skipped)_total\{.*event_type="share\.'
   ```

   ```text
   tally_collector_skipped_total{cloud="os-prod-eu1",event_type="share.create.end",platform="openstack"} 1
   tally_collector_skipped_total{cloud="os-prod-eu1",event_type="share.create.start",platform="openstack"} 1
   ```

   A collector of an earlier release skips both, and a counter for each says
   the exchange it reads carries manila's notifications. A cloud whose
   `TALLY_OSC_EXCHANGES` leaves `openstack` out shows no line, and lists it as
   in [bind the exchanges and topics](/how-to/openstack/connect-the-collector#bind-the-exchanges-and-topics).

## Replace the sync's credential

Skip this section for a sync that reads with the account's password, or with
a credential that carries no access rules.

1. Set `service_type = sharev2` under `[keystone_authtoken]` in `manila.conf`,
   the catalog type the sync reaches manila by, as step 1 of
   [restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests)
   does for every API the sync reads. Kolla sets it to `share`, the type of
   manila's version 1 entry, so a Kolla deployment overrides it in
   `/etc/kolla/config/manila.conf` and runs
   `kolla-ansible reconfigure -i multinode --tags manila`.

2. Create a new credential as in step 2 of that section, with the rules the
   current one carries and this one beside them:

   ```json
   {"service": "sharev2", "method": "GET", "path": "/**/shares/detail"}
   ```

   The rule also lets whoever holds the credential read the export locations
   of every project's shares, which a sync never reads: a rule cannot pin
   manila's microversion, and manila lists them below 2.9
   ([a credential that only reads](/explanation/how-reconciliation-observes-a-cloud#a-credential-that-only-reads)).
   Keystone cannot add a rule to an existing credential.

3. Replace the entry the Secret carries with the new credential, as in step 3
   of that section.

## Register the share type

1. Apply the reporting chain of the release. Its migration 19 registers the
   size schema of `share`:

   ```sh
   export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 19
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

## Have a sync list the shares

1. Set `include_manila: true` in the cloud's entry of the clouds file. On the
   prod overlay that is `reconciliation/clouds-config.yaml`:

   ```yaml
   clouds:
     - cloud: os-prod-eu1
       platform: openstack
       adapter: openstack
       adapter_config:
         os_cloud: os-prod-eu1
         include_octavia: true
         include_manila: true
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

## Price the shares

1. Copy the catalog you bill with to a file of a new version, set `version` and
   `valid_from` to the first month that bills shares, and add the entry under
   `openstack`. The prices below are those of
   [`pricing/2026-03.yaml`](https://github.com/B42Labs/tally/blob/main/pricing/2026-03.yaml),
   and each `type_modifiers` key is the name of a manila share type:

   ```yaml
   version: "2026-08"
   valid_from: "2026-08-01T00:00:00Z"
   currency: "EUR"

   pricing:
     openstack:
       # every entry of the catalog you bill with, and then:
       share:
         dimensions:
           - metric: "size_gb"
             type: "time_gauge"
             price_per_unit_hour: "0.00012"
         type_modifiers:
           default: "1.0"
           replicated: "2.0"
   ```

   A database that bills with the `2026-03` of an earlier release can take the
   edited `pricing/2026-03.yaml` of this release only after a reset, because it
   refuses a version it already imported with
   `this version is already imported and prices something else, and a corrected price belongs in a new version`.
   Dropping the database deletes every run, finalized period, statement,
   correction and cost snapshot it holds, so a reset fits only a database whose
   billing history nobody needs, such as one a demo filled. A database that
   holds billing history keeps its `2026-03` and takes shares through the new
   version above. Reset a database without billing history by dropping and
   creating it, and apply its chain as in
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
   {"sync_run_id": "...", "stats": {"created": 9, "updated": 0, "refreshed": 0, "deleted": 0}}
   ```

   `created` counts a `sync.create` for every share the cloud holds, beside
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
            started_at         |  status   | errors
   ----------------------------+-----------+--------
    2026-08-03 09:12:00.418+00 | completed |
   ```

The upgrade has five consequences:

- The first sync books a `sync.create` for every existing share, dated at its
  `created_at`, so
  [`tally-engine detect-late`](/how-to/engine/detect-late-events) lists them
  in finalized periods.
- A share a user deleted into manila's recycle bin is billed until manila
  removes it for good, because it still holds its storage there.
- A host-assisted migration ends with a `share.delete.end` of the share's own
  id, so the share goes unbilled from the migration's end until the next sync
  books it again.
- A manila older than 2023.2 announces no share type, so a share it created
  gets its type at the first sync, and an extend or a shrink there drops the
  type again until the sync after it.
- A manila that cannot speak microversion 2.69 ends every sync of the cloud
  `failed` with `enumerating share: ...` in `stats.errors`, while the
  corrections of the other types still land.

## Check the result

1. List the shares the Reporting API holds for the cloud:

   ```sh
   curl -sS \
     -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'https://tally-reporting.internal/api/v1/resources?cloud=os-prod-eu1&resource_type=share'
   ```

   ```json
   {"items":[{"application":"untagged","cloud":"os-prod-eu1","created_at":"2026-05-14T02:10:33Z","deleted_at":null,"first_event_at":"2026-05-14T02:10:33Z","last_event_at":"2026-05-14T02:10:33Z","last_event_type":"sync.create","last_payload":{"size":{"size_gb":100,"type":"default"},"state":"available"},"platform":"openstack","project_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","resource_id":"3f2a1b0c-9d8e-4f7a-b6c5-d4e3f2a1b0c9","resource_type":"share","size":{"size_gb":100,"type":"default"},"state":"available"}],"next_cursor":null}
   ```

   Every share carries its `size_gb`, and the name of its share type as
   `type` where manila names one.
