---
title: Meter bare-metal servers
description: Create a bare-metal flavor Tally can tell apart, price it by name, and have a sync move the servers that run on such a flavor from the resource type instance to baremetal_server.
quadrant: how-to
audience: operator
---

# Meter bare-metal servers

This guide upgrades a deployment to the release that meters the servers ironic
runs as the resource type `baremetal_server`, prices them by the name of their
flavor, and has a sync move the ones the projection holds as instances. How a
sync tells the two apart is in
[how a run tells a bare-metal server from an instance](/explanation/how-reconciliation-observes-a-cloud#how-a-run-tells-a-bare-metal-server-from-an-instance),
and how a collector's event reaches the type is in
[type rules](/reference/formats/canonical-event#type-rules).

## Before you start

- A cloud whose nova runs servers through ironic and speaks compute
  microversion 2.61, whose collector reaches the Reporting API, and whose
  Reporting API reconciles it as
  [reconcile a cloud](/how-to/openstack/reconcile-a-cloud) sets up.
- The `openstack` client with an entry that authenticates an admin of the cloud,
  `os-prod-eu1-password` in
  [restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests).
- The account the sync reads with, `os-prod-eu1` in the same guide, and `curl`
  and `jq` on the machine.
- `tally-reporting-admin` and `tally-engine` of the release, with their
  subcommands on the
  [reporting admin CLI](/reference/command-line/tally-reporting-admin) and the
  [engine CLI](/reference/command-line/tally-engine) pages.
- Both databases reachable from the machine you run the CLIs on. The
  [Reporting API settings](/reference/configuration/tally-reporting) page
  names `TALLY_REPORTING_DB_URL`, and the
  [engine settings](/reference/configuration/tally-engine) page names
  `TALLY_ENGINE_DB_URL`.
- `kubectl` against the cluster that runs the Reporting API.
- The shared internal token in `TALLY_REPORTING_INTERNAL_TOKEN`, and a
  `read_all` token in `TALLY_API_TOKEN`, issued as in
  [issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials).

## Create the flavor

1. Create a flavor per server model, as
   [the ironic guide](https://docs.openstack.org/ironic/latest/install/configure-nova-flavors.html)
   describes. `resources:CUSTOM_BAREMETAL_GPU` requests a node whose ironic
   resource class is `baremetal-gpu`, and the three zeros say that the server
   takes nothing of a hypervisor:

   ```sh
   openstack --os-cloud os-prod-eu1-password flavor create \
     --ram 524288 --vcpus 64 --disk 960 bm1.gpu
   openstack --os-cloud os-prod-eu1-password flavor set \
     --property resources:CUSTOM_BAREMETAL_GPU=1 \
     --property resources:VCPU=0 \
     --property resources:MEMORY_MB=0 \
     --property resources:DISK_GB=0 \
     bm1.gpu
   ```

   A sync takes a flavor for a bare-metal one when `resources:VCPU` is `0` and a
   property that starts with `resources:CUSTOM_` is a positive integer. Give
   every model a flavor name of its own, because the name is what the pricing
   model prices.

2. Read the properties of a flavor the cloud already has:

   ```sh
   openstack --os-cloud os-prod-eu1-password flavor show bm1.gpu -f value -c properties
   ```

   ```text
   resources:CUSTOM_BAREMETAL_GPU='1', resources:DISK_GB='0', resources:MEMORY_MB='0', resources:VCPU='0'
   ```

   Set the properties before the first server boots from the flavor. Nova copies
   the flavor into a server when it creates or resizes it, and a sync reads that
   copy, so a server that booted before the properties were set stays an
   `instance` to a sync. Its events stay under `instance` as well, although they
   name the flavor.

## Let the sync read the extra specs

Nova shows the properties of a flavor, its extra specs, only to a credential its
policy admits. Two rules decide it, and the stock policy admits the `admin` role
to both:

- `os_compute_api:os-flavor-extra-specs:index` for the listing of the flavors.
- `os_compute_api:servers:show:flavor-extra-specs` for the listing of the
  servers. A nova before 25 decides that by the first rule as well.

1. Read both listings with the account the sync uses. Set `NOVA` to the URL of
   the `compute` service in the output of `openstack catalog list`:

   ```sh
   export NOVA=https://nova.example.com:8774/v2.1
   token="$(openstack --os-cloud os-prod-eu1 token issue -f value -c id)"
   curl -sS -H "X-Auth-Token: $token" -H 'X-OpenStack-Nova-API-Version: 2.61' \
     "$NOVA/flavors/detail?is_public=None" \
     | jq -c '[.flavors[] | has("extra_specs")] | unique'
   curl -sS -H "X-Auth-Token: $token" -H 'X-OpenStack-Nova-API-Version: 2.61' \
     "$NOVA/servers/detail?all_tenants=True" \
     | jq -c '[.servers[].flavor | has("extra_specs")] | unique'
   ```

   ```json
   [true]
   [true]
   ```

2. A `false` in either line says that nova hides the extra specs from the
   account. Admit its role to the rule in nova's `policy.yaml`, and read the
   listing again.

A credential restricted by access rules needs no new rule. The
`servers/detail`, `flavors/detail` and `/**/` rules of
[restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests)
cover both listings.

## Register the resource type

1. Apply the reporting chain of the release. Its migration 20 creates the table
   of the type rules, and migration 21 registers the size schema of
   `baremetal_server`:

   ```sh
   export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 20
   applied migration 21
   ```

2. Roll the engine, the Reporting API and the console to the release. On the
   prod overlay, set the `newTag` values to the release and run
   `make prod-up PROD_CONTEXT=<ctx>` as in
   [deploy the overlay](/how-to/cluster/deploy-the-collecting-stack#deploy-the-overlay).
   Its Job `tally-migrate` answers `nothing to apply` for the reporting chain.

   All three read the pricing model, and an earlier release of any of them
   fails on a model that prices by type. The collectors need no new release for
   this, because nothing changes in what they send.

## Price the flavors

1. Copy the catalog you bill with to a file of a new version, set `version` and
   `valid_from` to the first month that bills bare-metal servers, and add the
   entry under `openstack`, with every flavor name of the cloud's bare-metal
   servers. The price below is the one of
   [`pricing/2026-03.yaml`](https://github.com/B42Labs/tally/blob/main/pricing/2026-03.yaml):

   ```yaml
   version: "2026-08"
   valid_from: "2026-08-01T00:00:00Z"
   currency: "EUR"

   pricing:
     openstack:
       # every entry of the catalog you bill with, and then:
       baremetal_server:
         dimensions:
           - metric: "count"
             type: "time_gauge"
             price_per_unit_hour_by_type:
               bm1.gpu: "12.50"
   ```

   The names are compared as they are spelled. The entry carries no
   `state_modifiers`, so a server that is powered off costs what a running one
   costs. Add them as an instance has them to price a state differently
   ([the pricing model file](/reference/formats/pricing-model)).

   A database that bills with the `2026-03` of an earlier release refuses the
   edited `pricing/2026-03.yaml` of this release with
   `this version is already imported and prices something else, and a corrected price belongs in a new version`.
   It keeps its `2026-03` and takes bare-metal servers through the new version
   above.

2. Import the file:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   tally-engine pricing import pricing/2026-08.yaml
   ```

   ```text
   imported pricing model 2026-08 valid from 2026-08-01T00:00:00Z
   ```

   From this import on, an earlier release of the engine, the Reporting API or
   the console fails on every month this version prices.
   [Roll back to an earlier release](#roll-back-to-an-earlier-release) takes the
   version out again.

## Have a sync observe the servers

Take these steps once the month the new version is valid from has begun. A run
prices a month by the version valid at its start, so a server moved in the month
before is billed nothing for the rest of that month.

1. Set `include_baremetal: true` in the cloud's entry of the clouds file. On the
   prod overlay that is `reconciliation/clouds-config.yaml`:

   ```yaml
   clouds:
     - cloud: os-prod-eu1
       platform: openstack
       adapter: openstack
       adapter_config:
         os_cloud: os-prod-eu1
         include_octavia: true
         include_baremetal: true
   ```

   A Reporting API of an earlier release refuses the key and fails every sync
   of the cloud, so the key goes in after the rollout above.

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

3. Run one sync of the cloud:

   ```sh
   curl -sS -X POST \
     -H "Authorization: Bearer $TALLY_REPORTING_INTERNAL_TOKEN" \
     https://tally-reporting.internal/internal/sync/os-prod-eu1
   ```

   ```json
   {"sync_run_id": "...", "stats": {"created": 2, "updated": 0, "refreshed": 0, "deleted": 2}}
   ```

   Every server that moves counts once under `created` and once under
   `deleted`, beside whatever else the run corrected. A server that changed
   within `TALLY_REPORTING_SYNC_SETTLE_S` before the run moves with a later one.

   More than 25 moved servers are more than 50 corrections, at which
   [`TallyReconciliationDriftHigh`](/reference/observability/alert-rules#tallyreconciliationdrifthigh)
   fires. The alert sums six hours, so it clears six hours after the run.

4. Read the run back:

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

   A nova that cannot speak microversion 2.61, or that hides the extra specs
   from the account, ends every sync of the cloud `failed`, with the reason in
   `errors`. Such a run observes no server and moves none, while the
   corrections of the other types still land.

The switch has six consequences:

- A server the cloud already runs is an instance up to the first sync and a
  bare-metal server from it on, at one instant. Usage booked before the sync
  keeps the price of an instance, and a finalized period does not change.
- A server on a flavor the model names no price for is billed at 0.00, and the
  run counts it under `unpriced_types`. Give a new flavor its price in a new
  version before a server boots from it.
- A server on a flavor nova gained after the last sync is booked as an instance
  until the next one, because the sync is what tells the Reporting API which
  flavors are bare-metal ones.
- The image report, the reports on idle and oversized instances and on
  instances at the limit, and the network usage report read instances alone, so
  a moved server is in none of them. A counter source for `instance`, such as
  the one of `egress_gb`, bills none of its traffic.
- `TALLY_ENGINE_TO_DATE_RECORD_TYPES` is `instance` by default, so a cost
  snapshot stores no rated record of a bare-metal server in the running month.
  Set it to `instance,baremetal_server` on the engine to have them.
- Switched off again, the setting has the next sync move the bare-metal servers
  back to `instance` and delete the rules of the cloud. A server the run defers
  follows with a later one, and the rules stay until then. A server created on a
  bare-metal flavor in that time is booked as a `baremetal_server` and moved back
  as well.

## Roll back to an earlier release

An earlier release of the Reporting API refuses the key `include_baremetal` and
ends no `baremetal_server` it finds, and an earlier release of the engine, the
Reporting API or the console fails on a pricing model that prices by type. Take
both out while this release still runs. A deployment that stays on this release
skips these steps.

1. Set `include_baremetal: false` in the cloud's entry, restart the Reporting
   API and run one sync, as in
   [have a sync observe the servers](#have-a-sync-observe-the-servers).

2. Count the servers the reporting database still holds as bare-metal ones:

   ```sql
   SELECT count(*)
   FROM current_resources
   WHERE cloud = 'os-prod-eu1' AND resource_type = 'baremetal_server' AND state <> 'deleted';
   ```

   A server that changed within `TALLY_REPORTING_SYNC_SETTLE_S` before the run,
   or that is in transition, moves with a later one. Repeat the sync until the
   query answers 0, and then take the key out of the entry.

3. Suspend the engine's CronJob, and repeat the second command until it prints
   nothing, which says that no Job of it runs:

   ```sh
   kubectl -n tally patch cronjob tally-engine -p '{"spec":{"suspend":true}}'
   kubectl -n tally get cronjob tally-engine -o jsonpath='{.status.active[*].name}'
   ```

4. Dump the pricing models of the engine database:

   ```sh
   (umask 077; pg_dump -Fc --table=pricing_models \
     'postgres://tally@db.internal:5432/tally_engine?sslmode=require' \
     > pricing-models.dump)
   ```

5. Delete the version that prices by type. `tally-engine` has no command for it:

   ```sql
   DELETE FROM pricing_models WHERE version = '2026-08';
   ```

   A correction prices a month by the version its finalized run recorded, so a
   month finalized with the deleted version cannot be corrected on the earlier
   release.

6. Import the catalog under a version name of its own, `2026-08-r1` for example,
   with the same `valid_from` and without `price_per_unit_hour_by_type`. An
   earlier release reads a `baremetal_server` entry that has one
   `price_per_unit_hour`. Without an entry, the hours a server was held as a
   bare-metal one are not billed, and the run counts them under `unpriced`.

7. Roll the engine, the Reporting API and the console to the earlier release,
   and set `suspend` back to `false`.

## Check the result

1. List the bare-metal servers the Reporting API holds for the cloud:

   ```sh
   curl -sS \
     -H "Authorization: Bearer $TALLY_API_TOKEN" \
     'https://tally-reporting.internal/api/v1/resources?cloud=os-prod-eu1&resource_type=baremetal_server'
   ```

   ```json
   {"items":[{"application":"untagged","cloud":"os-prod-eu1","created_at":"2026-08-03T09:12:00.418Z","deleted_at":null,"first_event_at":"2026-08-03T09:12:00.418Z","last_event_at":"2026-08-03T09:12:00.418Z","last_event_type":"sync.create","last_payload":{"size":{"disk_gb":960,"flavor":"bm1.gpu","image_id":"5e6f7a8b-9c0d-4e1f-8a2b-3c4d5e6f7a8b","ram_gb":512,"type":"bm1.gpu","vcpus":64},"state":"active"},"platform":"openstack","project_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","resource_id":"4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f7a","resource_type":"baremetal_server","size":{"disk_gb":960,"flavor":"bm1.gpu","image_id":"5e6f7a8b-9c0d-4e1f-8a2b-3c4d5e6f7a8b","ram_gb":512,"type":"bm1.gpu","vcpus":64},"state":"active"}],"next_cursor":null}
   ```

   `type` is the name the model prices, and `created_at` of a moved server is
   the instant of the sync.

2. Read the flavors the run stored in the reporting database:

   ```sql
   SELECT resource_type, member, value, becomes
   FROM type_rules
   WHERE cloud = 'os-prod-eu1'
   ORDER BY value;
   ```

   ```text
    resource_type | member |  value  |     becomes
   ---------------+--------+---------+------------------
    instance      | flavor | bm1.gpu | baremetal_server
   ```

3. Read the types the last run of the engine found no price for, in the engine
   database:

   ```sql
   SELECT id, pricing_version, stats->'unpriced_types' AS unpriced_types
   FROM runs
   WHERE status = 'completed'
   ORDER BY completed_at DESC
   LIMIT 1;
   ```

   ```text
                     id                  | pricing_version | unpriced_types
   --------------------------------------+-----------------+----------------
    3b2a1c0d-4e5f-4a6b-8c7d-9e0f1a2b3c4d | 2026-08         |
   ```

   An empty column says that every type has a price. A flavor without one is
   named there as
   `[{"type": "bm1.hpc", "count": 1, "platform": "openstack", "resource_type": "baremetal_server"}]`.
