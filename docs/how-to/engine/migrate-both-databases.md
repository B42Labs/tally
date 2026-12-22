---
title: Migrate both databases
description: Apply the reporting and the engine migration chains with their own CLIs, roll one chain back, and read which migrations each database carries.
quadrant: how-to
audience: operator
---

# Migrate both databases

This guide brings both databases to the schema their binaries expect and rolls
one chain back again. `tally-reporting-admin` owns the reporting chain,
`tally-engine` owns the engine chain, and no other subcommand of either binary
changes a schema.

The prod overlay applies both chains on every deploy with Job `tally-migrate`
of the `migrations` kustomize component: one init container runs
`tally-reporting-admin migrate`, the next `tally-engine migrate`, a third
`tally-engine ensure-reporting-role`, and the Job's container
`tally-engine ensure-console-role` after them, as
[deploy the stack to a cluster](/how-to/cluster/deploy-the-collecting-stack#deploy-the-overlay)
shows. The two role steps create `tally_reporting` and `tally_console`, the
login roles the Reporting API and the console read the engine database as, or
set their passwords. The commands below are what the four steps run, and what
an operator runs by hand for a rollback or a repair.

## Before you start

- Both databases reachable from the machine you run the CLIs on, with a
  connection string for a role that may run DDL on each. For
  `ensure-console-role`, the role on the engine database also has to be a
  superuser, or hold CREATEROLE and ADMIN OPTION on `tally_console_reader` and
  `tally_console`, and for `ensure-reporting-role` the same on
  `tally_reporting_reader` and `tally_reporting`. A role with CREATEROLE holds
  that option on the roles it created itself, so it needs a grant only for a
  role another one created.
- `tally-reporting-admin` and `tally-engine` at the version the deployment
  runs, with their subcommands on the
  [reporting admin CLI](/reference/command-line/tally-reporting-admin) and the
  [engine CLI](/reference/command-line/tally-engine) pages.
- `kubectl` against the cluster that runs the hourly `tally-engine` CronJob,
  for the rollback below.
- The [engine settings](/reference/configuration/tally-engine) page, which
  names `TALLY_ENGINE_DB_URL`, beside the
  [Reporting API settings](/reference/configuration/tally-reporting) page,
  which names `TALLY_REPORTING_DB_URL`.
- `pg_dump`, `pg_restore` and `psql` at the version of the server, and
  somewhere to put a dump, for the rollback below. Neither CLI copies anything
  before it drops, and a rollback drops what every migration above the target
  created.
- `curl`, and the shared internal token of the Reporting API in
  `TALLY_REPORTING_INTERNAL_TOKEN`, for the projection rebuild below.
- A `~/.pgpass` at mode `0600` with one line per database:
  `db.internal:5432:tally_engine:tally:<password>` and the same for
  `tally_reporting`. The `psql`, `pg_dump` and `pg_restore` calls below
  connect with a URI that carries no password and read it from there: a
  password in the URI is an argument, and arguments stand in `ps` output and in
  the world-readable `/proc/<pid>/cmdline` for the life of the process, which
  for a dump of a billing database is minutes. The CLIs of this repository are
  unaffected — they read their URL from the environment.

## Apply both chains

1. Point the admin CLI at the reporting database and apply the reporting
   chain:

   ```sh
   export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
   tally-reporting-admin migrate
   ```

   ```text
   applied migration 9
   applied migration 10
   applied migration 11
   applied migration 12
   applied migration 13
   applied migration 14
   applied migration 15
   applied migration 16
   applied migration 17
   applied migration 18
   applied migration 19
   applied migration 20
   applied migration 21
   applied migration 22
   ```

   A chain already at its head answers `nothing to apply`.

   The chain goes before the image that expects it. Reporting migration 22
   takes the reporting database to the version a Reporting API built from this
   tree requires, and that build's readiness check refuses a database below it,
   so rolling the image first leaves the new pods out of rotation until this
   command has run.

   Two of the migrations add what the Reporting API fills after the upgrade.
   Reporting migration 14 adds `state_since` to the projection empty, and the
   first start fills it, as
   [report unattached volumes](/how-to/observability/report-unattached-volumes#wait-for-state-since)
   shows. Reporting migration 15 creates the two tables of the daily instance
   measurement, and a Reporting API with `TALLY_REPORTING_VM_URL` set measures
   the days of its report window into them, as
   [report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances)
   shows.

   Reporting migration 16 adds `application` to the projection. Every row reads
   `untagged`, which holds until a metadata key is set for its cloud, as
   [report cost by application](/how-to/openstack/report-cost-by-application)
   shows.

   Reporting migration 17 creates `network_resources` and
   `network_observed_clouds`, which the reconciliation sync of a cloud fills
   once its entry sets `observe_network`, and adds `sent_bytes` to
   `instance_usage_days`. A day measured before the upgrade has no `sent_bytes`.

   Reporting migration 18 adds the time each instance ran above the load
   thresholds and the mean disk and network rate to `instance_usage_days`, and
   the thresholds a day was counted under to `instance_usage_measured_days`. A
   day measured before the upgrade is not counted by the instance load report
   until `tally-reporting-admin measure-instance-usage` measures it again, as
   [report instances at the limit](/how-to/observability/report-instances-at-the-limit#change-a-threshold)
   does.

   Reporting migration 19 registers the size schema of `openstack/share`, the
   file shares of manila, unless an operator registered the pair before. A
   collector of this release books shares once it has run, as
   [meter file shares](/how-to/openstack/meter-file-shares) shows.

   Reporting migration 20 creates `type_rules`, which the reconciliation sync of
   a cloud fills once its entry sets `include_baremetal`, and migration 21
   registers the size schema of `openstack/baremetal_server`, unless an operator
   registered the pair before.
   [Meter bare-metal servers](/how-to/openstack/meter-bare-metal-servers) shows
   what they are for.

   Reporting migration 22 registers the size schema of `openstack/bucket`, the
   buckets of a Ceph Object Gateway, unless an operator registered the pair
   before. The reconciliation sync of a cloud books them once its entry sets
   `include_rgw`, as
   [meter object storage](/how-to/openstack/meter-object-storage) shows.

2. Point the engine at its own database and apply the engine chain:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   tally-engine migrate
   ```

   ```text
   applied migration 3
   applied migration 4
   applied migration 5
   applied migration 6
   applied migration 7
   applied migration 8
   applied migration 9
   applied migration 10
   ```

   Engine migration 10 adds `application` to the usage records and the
   correction deltas. The rows stored before it read `untagged`, those of
   finalized runs included.

3. Create or update the console's login role. Write a password into a file only
   you can read, and pass the file to `ensure-console-role`:

   ```sh
   (umask 077; openssl rand -hex 32 > console-db-password)
   TALLY_ENGINE_CONSOLE_PASSWORD_FILE=console-db-password tally-engine ensure-console-role
   ```

   ```text
   created the login role tally_console
   ```

   Every later run prints `updated the login role tally_console` and sets the
   password from the file again, so a new value in the file rotates it. The
   password has to be printable ASCII without spaces, which is what
   `openssl rand -hex 32` prints. Keep the file: the console's connection
   string carries the same password.

   The role is a member of `tally_console_reader`, which engine migration 3
   creates. The subcommand refuses a database below the chain's head before it
   creates anything, with
   `the database is on schema version 3, this build needs 10: run tally-engine migrate`
   on a database at version 3.

4. Create or update the Reporting API's login role the same way, with a
   password of its own:

   ```sh
   (umask 077; openssl rand -hex 32 > reporting-engine-db-password)
   TALLY_ENGINE_REPORTING_ROLE_PASSWORD_FILE=reporting-engine-db-password tally-engine ensure-reporting-role
   ```

   ```text
   created the login role tally_reporting
   ```

   Later runs print `updated the login role tally_reporting`, and the password
   follows the rules of the console's. The role is a member of
   `tally_reporting_reader`, which engine migration 4 creates and grants
   `SELECT` on the seven tables a run's rated cost is read from. Engine
   migration 6 grants it `SELECT` on the two tables the cost of the running
   month is read from, `cost_snapshots` and `cost_snapshot_totals`, engine
   migration 7 on `cost_snapshot_resources`, which the unattached-volume report
   reads, engine migration 8 on `pricing_models`, which the rates and the price
   estimate of the Reporting API read, and engine migration 9 on
   `cost_snapshot_records`, which the instance usage report reads. Keep the
   file: the Reporting API's `TALLY_REPORTING_ENGINE_DB_URL` carries the same
   password, as the
   [Reporting API settings](/reference/configuration/tally-reporting) page
   describes.

## Roll out the services after the chains

The order below belongs to the release that brings reporting migration 16 and
engine migration 10. Every document its engine writes names an application on
each line, `untagged` included, and the previous release refuses to read such a
document.

1. Apply both chains, as above. The services of the previous release go on
   working on the newer schema.

2. Roll out the Reporting API and the console. For a run of the new engine, the
   previous Reporting API answers the costs and every document 500 with
   `the rated cost could not be read`. The previous console answers the JSON
   file of a statement, `run.json` and `kickbacks.json` 503, and its run page
   shows `the export refuses this run` in place of the files and the settlement.

3. Roll out the engine, and update every `tally-engine` that runs outside the
   cluster. An `export` of the previous release refuses the documents as well.

4. Set the metadata key last, as
   [report cost by application](/how-to/openstack/report-cost-by-application)
   shows. A Reporting API of the previous release refuses the setting with
   `unknown setting "application_key"`, which fails every sync of the cloud.
   A month the previous engine finalized while events already named
   applications holds its amounts under `untagged`, so its next correction
   credits them there and debits them under the applications.

The prod overlay rolls the services of one release in one apply, so
`make prod-up` covers steps 1 to 3. Start it once the hourly `tally-engine` tick
has finished, so the next tick finds the new Reporting API and console, and set
the key in a `make prod-up` of its own afterwards.

## When an apply fails

1. Reporting migration 9 builds `idx_events_received` one chunk at a time and
   therefore outside a transaction, so a build that is interrupted leaves the
   chunks it finished indexed with the migration unrecorded, and the rerun
   fails on the index that is already there. Drop it and apply the chain again:

   ```sh
   psql 'postgres://tally@db.internal:5432/tally_reporting?sslmode=require' \
     -c 'DROP INDEX IF EXISTS idx_events_received;'
   tally-reporting-admin migrate
   ```

2. Reporting migration 10 aborts by design in two ways. It counts the rows
   under the reserved `meta` and `partner` platforms first and refuses a
   database that holds any, naming them; which real cloud such a row belonged
   to is the operator's to decide, so the chain waits until they are corrected.
   It then adds its constraints under `SET LOCAL lock_timeout = '3s'`, and a
   failure naming the lock is a run that queued behind a reader of `projects`
   or `current_resources`: a metering run holds one for its whole length. That
   one is rerun once the reader is gone, off the hour the CronJob fires on.

3. Reporting migrations 11, 14 and 16 change `current_resources` under the same
   three seconds, and reporting migrations 17 and 18 change
   `instance_usage_days`. A failure naming the lock is rerun the same way.

4. Engine migration 10 sets no such limit. It waits for a run that is writing
   its records, so apply the engine chain off the hour as well.

## Roll a chain back

A rollback runs the `Down` direction of every migration above the target, and
those directions drop what their `Up` created.

`tally-engine migrate-down-to 1` first runs the down of
`migrations/engine/0010_application.sql`, which drops `application` from
`usage_records` and `correction_deltas`. The `migrate` that follows adds both
columns back with `untagged` in every row, and the block in step 2 does not
restore what they held. The amounts and the stored documents keep their
content, so a statement of such a run names its applications while its rated
records, its deltas and the CSV files read `untagged`. The next correction of a
month finalized before the rollback credits the amounts of the tagged resources
under `untagged` and debits them under their applications. The rows of a
finalized run cannot be written again, so only a restore of the whole dump
brings the column back; an open month gets it from a new run.

It then runs the down of `migrations/engine/0009_cost_snapshot_records.sql`,
which drops `cost_snapshot_records`: what each stretch of usage of the live
instances cost in its month so far. It then runs the down of
`migrations/engine/0008_reporting_reader_pricing_models.sql`, which revokes
the Reporting API's read of `pricing_models`, and drops nothing. It then runs
the down of `migrations/engine/0007_cost_snapshot_resources.sql`, which drops
`cost_snapshot_resources` and `idx_rated_usage_record`: what the current
state of each volume cost in its month so far, and the index the Reporting API
reaches the rated records of one volume through. The block in step 2 restores
the rows from the dump. The next tick would store them again
for the running month only: last month's closing snapshot is not rated again,
and without its rows the cost of an unattached volume stops at the end of the
month before until last month's run exists, and the cost of an instance in the
instance usage report leaves last month out. It then runs the down of
`migrations/engine/0006_cost_snapshots.sql`, which is
`DROP TABLE` of `cost_snapshot_totals` and `cost_snapshots`: the cost of the
running month so far and the snapshots of the last 40 UTC midnights. The
`migrate` that follows re-creates both empty, and a tick rates only today's
midnight and the current interval, so the past midnights are never rated
again and `TallyProjectCostAnomaly` has no trend until five days of midnights
have accrued. The block in step 2 restores `cost_snapshots` and then
`cost_snapshot_totals`, `cost_snapshot_resources` and `cost_snapshot_records`
from the dump taken first: in that order because the totals, the per-resource
rows and the records reference the snapshots, and before the CronJob resumes,
so no tick has stored a snapshot that collides with a dumped one. The archive
puts the rows of the other three first, and the foreign key would refuse every
one of them, so the four `grep` calls write a list file that names the snapshots
first, and `pg_restore -L` loads the tables in the order of that file.
`--single-transaction` commits the four tables at once. The Reporting API
reads them while the block runs and keeps what it read of the newest snapshot
until a tick stores a newer one, so a snapshot it read before its totals
arrived would report no cost for any project until then. A restore that fails
rolls the four tables back to empty, and a dump that lacks one of them makes
its `grep` exit 1, which stops the block before the restore. The rollback then
runs the down of
`migrations/engine/0005_correction_deltas_page_index.sql`,
which drops the index the Reporting API pages a correction's deltas through, and
then the downs of `migrations/engine/0004_reporting_reader_role.sql` and
`migrations/engine/0003_console_reader_role.sql`, which revoke the grants of
the Reporting API and of the console and keep their four roles. A Reporting API
or a console reading as its login role is refused with `permission denied`
until the `migrate` after the rollback grants again, and that needs no second
role step. It then runs the down of
`migrations/engine/0002_adjustment_records.sql`, which is
`DROP TABLE adjustment_records`: the applied pricing adjustments of every run,
one row per adjustment with its rate, the base it was applied to, the signed
amount it produced and the partner a kickback is paid to. The trigger that
keeps a finalized run immutable is a row trigger and does not fire on DDL, so
the drop goes through. The `migrate` that follows re-creates the table empty and
`migrate-status` then reports the chain healthy, so nothing after the rollback
says the rows are gone. The dump taken first is what they come back from.

1. Take a restorable copy of the database first. `-Fc` writes the custom
   format `pg_restore` reads:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   (umask 077; pg_dump -Fc \
     'postgres://tally@db.internal:5432/tally_engine?sslmode=require' \
     > engine-pre-rollback.dump)
   ```

   A bare redirection creates the file under the umask the shell carries,
   `0022` on a stock installation, which is mode `0644` on a complete copy of a
   billing database: every adjustment with its rate and the partner a kickback
   is paid to, and on the reporting side every ingested event. The `umask 077`
   makes it `0600` instead, and the subshell keeps that umask off the shell you
   ran the command in. Nothing below removes the file.

2. Suspend the hourly `tally-engine` CronJob, wait out a tick that is already
   running, roll the chain back, apply it again, restore the cost snapshots and
   put the schedule back.
   `suspend` keeps the controller from creating Jobs and does nothing to a Job
   it already created, and `.status.active` names the Jobs the controller still
   counts as running:

   ```sh
   (
     set -e
     export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
     kubectl -n tally patch cronjob tally-engine -p '{"spec":{"suspend":true}}'
     empty=0
     while [ "$empty" -lt 2 ]; do
       active="$(kubectl -n tally get cronjob tally-engine \
         -o jsonpath='{.status.active[*].name}')" \
         || { echo "cluster read failed; not rolling back" >&2; exit 1; }
       if [ -n "$active" ]; then
         empty=0
         echo "a tick is still there ($active); waiting at $(date -u +%FT%TZ)"
       else
         empty=$((empty + 1))
       fi
       sleep 10
     done
     tally-engine migrate-down-to 1 --yes
     tally-engine migrate
     pg_restore -l engine-pre-rollback.dump \
       | grep ' TABLE DATA public cost_snapshots ' > cost-snapshots.list
     pg_restore -l engine-pre-rollback.dump \
       | grep ' TABLE DATA public cost_snapshot_totals ' >> cost-snapshots.list
     pg_restore -l engine-pre-rollback.dump \
       | grep ' TABLE DATA public cost_snapshot_resources ' >> cost-snapshots.list
     pg_restore -l engine-pre-rollback.dump \
       | grep ' TABLE DATA public cost_snapshot_records ' >> cost-snapshots.list
     pg_restore --data-only --single-transaction -L cost-snapshots.list \
       -d 'postgres://tally@db.internal:5432/tally_engine?sslmode=require' \
       engine-pre-rollback.dump
     kubectl -n tally patch cronjob tally-engine -p '{"spec":{"suspend":false}}'
   )
   ```

   ```text
   cronjob.batch/tally-engine patched
   a tick is still there (tally-engine-29354280); waiting at 2026-07-09T14:22:00Z
   rolled back migration 10
   rolled back migration 9
   rolled back migration 8
   rolled back migration 7
   rolled back migration 6
   rolled back migration 5
   rolled back migration 4
   rolled back migration 3
   rolled back migration 2
   applied migration 2
   applied migration 3
   applied migration 4
   applied migration 5
   applied migration 6
   applied migration 7
   applied migration 8
   applied migration 9
   applied migration 10
   cronjob.batch/tally-engine patched
   ```

   The subshell exports the database it works on rather than taking it from the
   shell it runs in, and it runs under `set -e`, so a `patch` that did not land
   stops it before the first `migrate-down-to`. The read inside the loop
   carries an `||` with an `exit 1` of its own, which `set -e` does not give
   the commands of a `while` condition. `suspend:false` is the last step in the
   chain, so a block that stopped leaves the CronJob suspended and the schedule
   goes back by hand.

   The loop wants two empty reads rather than one, because the controller
   writes `.status.active` after it has created the Job rather than together
   with it: a tick that fires in the same second as the `patch` has a pod
   starting while its status update has not landed yet, and a single empty read
   would send the rollback into a run that is writing.

3. The reporting chain takes the same argument and the same flag, and it needs
   a different set of writers stopped. Its writer is not a CronJob: the
   Reporting API serves the collectors' ingest path and
   `POST /internal/sync/{cloud}` continuously, and its readiness check takes
   the pod out of the Service only after the schema has already gone backwards,
   so the writes in flight until then fail against objects that are being
   dropped. An event acknowledged on that path is gone from the collector's
   outbox, which was the only other copy it had. Suspend the engine's CronJob
   as well: the down of `migrations/reporting/0008_engine_reader_role.sql`
   revokes the `SELECT` the engine reads this database through, so any target
   below 8 leaves an unsuspended tick failing with `permission denied for table
   events` until the chain is applied again.

   ```sh
   (
     set -e
     export TALLY_REPORTING_DB_URL='postgres://tally:password@db.internal:5432/tally_reporting?sslmode=require'
     migrations="$(tally-reporting-admin migrate-status)"
     printf '%s\n' "$migrations" | tail -1 | grep -q ' applied$' \
       || { echo "the chain is not at its head; finish the stopped rollback instead" >&2; exit 1; }
     (umask 077; pg_dump -Fc \
       'postgres://tally@db.internal:5432/tally_reporting?sslmode=require' \
       > reporting-pre-rollback.dump)
     replicas="$(kubectl -n tally get deployment/reporting-api \
       -o jsonpath='{.spec.replicas}')"
     restore() {
       kubectl -n tally scale deployment/reporting-api --replicas="$replicas" \
         || echo "scaling back to $replicas failed; do it by hand" >&2
       kubectl -n tally patch cronjob tally-engine -p '{"spec":{"suspend":false}}' \
         || echo "unsuspending the CronJob failed; do it by hand" >&2
     }
     trap restore EXIT
     kubectl -n tally patch cronjob tally-engine -p '{"spec":{"suspend":true}}'
     empty=0
     while [ "$empty" -lt 2 ]; do
       active="$(kubectl -n tally get cronjob tally-engine \
         -o jsonpath='{.status.active[*].name}')" \
         || { echo "cluster read failed; not rolling back" >&2; exit 1; }
       if [ -n "$active" ]; then
         empty=0
         echo "a tick is still there ($active); waiting at $(date -u +%FT%TZ)"
       else
         empty=$((empty + 1))
       fi
       sleep 10
     done
     kubectl -n tally scale deployment/reporting-api --replicas=0
     kubectl -n tally wait --for=delete pod \
       -l app.kubernetes.io/name=reporting-api --timeout=2m
     (umask 077; pg_dump -Fc --table=size_names --table=type_rules \
       'postgres://tally@db.internal:5432/tally_reporting?sslmode=require' \
       > names-and-rules.dump)
     tally-reporting-admin migrate-down-to 9 --yes
     tally-reporting-admin migrate
     pg_restore --data-only --strict-names --table=size_names --table=type_rules \
       -d 'postgres://tally@db.internal:5432/tally_reporting?sslmode=require' \
       names-and-rules.dump
   )
   ```

   ```text
   cronjob.batch/tally-engine patched
   deployment.apps/reporting-api scaled
   pod/reporting-api-7d9f4c8b5c-2xk9v condition met
   rolled back migration 22
   rolled back migration 21
   rolled back migration 20
   rolled back migration 19
   rolled back migration 18
   rolled back migration 17
   rolled back migration 16
   rolled back migration 15
   rolled back migration 14
   rolled back migration 13
   rolled back migration 12
   rolled back migration 11
   rolled back migration 10
   applied migration 10
   applied migration 11
   applied migration 12
   applied migration 13
   applied migration 14
   applied migration 15
   applied migration 16
   applied migration 17
   applied migration 18
   applied migration 19
   applied migration 20
   applied migration 21
   applied migration 22
   deployment.apps/reporting-api scaled
   cronjob.batch/tally-engine patched
   ```

   The replica count is read before the scale to zero rather than written into
   the block, so the Deployment comes back at the count it ran at, and the
   `trap` is what puts it and the schedule back. Every path out of the block
   runs it, including the one that matters most: the down of reporting migration
   10 drops its constraints under the same three-second `lock_timeout`
   [when an apply fails](#when-an-apply-fails) describes, so an abort there is
   routine rather than exceptional, and without the trap it would leave ingest
   refused, the query API down and metering stopped until somebody noticed.
   Each restoring command carries its own message, because a `set -e` that
   fired once would otherwise stop the second one from being tried.

   The block waits for the pod to be gone rather than for `rollout status`,
   which reads a Deployment's replica counts: the ReplicaSet controller stops
   counting a pod the moment it carries a deletion timestamp, so a pod that has
   been sent `SIGTERM` and is finishing an ingest batch is already uncounted
   and `rollout status` returns while it still writes. The Deployment sets no
   `terminationGracePeriodSeconds`, so it has the default 30 seconds to finish,
   and the DDL below would run into the transaction the scale to zero exists to
   let end. `wait --for=delete` returns once the pod object is gone, which is
   after the process has exited.

   Ingest is refused for the length of the block: a collector holds its events
   in its own outbox and delivers them when the API answers again.

   The down of `migrations/reporting/0012_size_names.sql` drops `size_names`,
   the volume type names the last reconciliation run of each cloud stored, and
   the `migrate` after it re-creates the table empty. The `pg_restore` puts the
   rows back before the `trap` scales the Deployment up, because ingest
   replaces the type id of a volume event with its name through them. Without
   them, the backlog the collectors deliver first is stored under the id,
   stored events are never rewritten, and the intervals those events open stay
   billed under the id until the next run of their cloud, as
   [Size names](/reference/formats/canonical-event#size-names) describes. The
   rows come from `names-and-rules.dump`, taken once the pod is gone, rather than
   from the full dump: the API serves `POST /internal/sync/{cloud}` until then,
   and a run that stored names while the block waited would be put back to the
   ones before it. `--strict-names` makes a dump that lacks a table it names an
   error; without it, `pg_restore` restores nothing of that table and exits 0.

   The down of `migrations/reporting/0020_type_rules.sql` drops `type_rules`,
   the bare-metal flavors the last reconciliation run of each cloud stored. The
   dump and the `pg_restore` carry its rows for the same reason: ingest moves the
   events of a bare-metal server to `baremetal_server` by them, and without them
   the first backlog is booked under `instance` until the next run of the cloud
   moves the server, as
   [Type rules](/reference/formats/canonical-event#type-rules) describes.

   The down of `migrations/reporting/0013_seed_volume_copy_types.sql` deletes
   the size schemas of `openstack/volume_snapshot` and `openstack/volume_backup`
   where they still hold the document the migration seeded, and keeps one an
   operator registered or edited. The `migrate` after it seeds the deleted ones
   again, so the block needs no step of its own for them. The down of
   `migrations/reporting/0019_seed_share_type.sql` does the same for the size
   schema of `openstack/share`: it deletes the seeded document, keeps one an
   operator registered or edited, and the `migrate` after it seeds it again. So
   do the downs of `migrations/reporting/0021_seed_baremetal_server_type.sql`
   for `openstack/baremetal_server` and of
   `migrations/reporting/0022_seed_bucket_type.sql` for `openstack/bucket`.

   The down of `migrations/reporting/0014_current_resources_state_since.sql`
   drops `state_since` and the trigger that keeps it from going stale. The
   `migrate` after it adds the column back empty, and the Reporting API fills
   it again when the `trap` scales the Deployment up: the pass that runs at
   start replays every row, and the unattached-volume report leaves a volume
   out until the pass has reached it.

   The down of `migrations/reporting/0015_instance_usage_days.sql` drops
   `instance_usage_days` and `instance_usage_measured_days`, and the `migrate`
   after it creates both empty. The days of the report window are measured again
   once the `trap` has scaled the Deployment up, by the pass that runs at start.
   Older days, which the trend of a project reads, come back with
   `tally-reporting-admin measure-instance-usage` over the range, while
   VictoriaMetrics still holds their samples.

   The down of `migrations/reporting/0016_current_resources_application.sql`
   drops `application` from the projection, and the `migrate` after it adds it
   back with `untagged` in every row. After the block above, the pass that fills
   `state_since` reads the applications from the events again. A rollback to 14
   or 15 keeps `state_since`, so that pass skips every row, and
   [rebuild the projection](#rebuild-the-projection) is what names the
   applications.

   The down of `migrations/reporting/0017_network_resources.sql` drops
   `network_resources`, `network_observed_clouds` and the `sent_bytes` of every
   measured day. The next sync of a cloud with `observe_network` fills the two
   tables again, but nothing else records since when a floating IP or a router
   was bound or idle, so that time starts again with this sync. After the block
   above, the days are measured again with their `sent_bytes`. A rollback to 15
   or 16 keeps the days, and `tally-reporting-admin measure-instance-usage` over
   the range is what fills the column, while VictoriaMetrics still holds their
   samples.

   The down of `migrations/reporting/0018_instance_load.sql` drops the time
   above the load thresholds, the mean disk and network rate of every measured
   day, and the thresholds each day was counted under. After the block above,
   the days are measured again with them. A rollback to 15, 16 or 17 keeps the
   days without them, and the instance load report counts none of those days
   until `tally-reporting-admin measure-instance-usage` measures the range
   again, while VictoriaMetrics still holds their samples.

   The `migrate-status` check refuses a chain that is not at its head, because
   a rerun of a block that stopped would lose the names and the rules. Each down
   commits on its own, so a down of reporting migration 10 that aborts leaves 22
   to 11 rolled back, and `migrate-down-to` reports a `partial migration error`
   without a `rolled back migration` line. `names-and-rules.dump` is then the
   only copy of the names and the rules, and a rerun would write both dumps over
   from the rolled-back database. Finish a block that stopped in
   `migrate-down-to` or after it by running it again without the check and the
   two `pg_dump` commands, so the
   `pg_restore` reads the dump the stopped run wrote. That includes a stop in
   the `pg_restore` itself, which leaves the chain at its head and passes the
   check. The status is read into a variable before the `grep` because a
   pipeline's status is that of its last command: piped straight into it, a
   `migrate-status` that cannot reach the database would read as a chain below
   its head and send you to finish a rollback that never started. The
   assignment fails with the command's own error instead, and `set -e` stops
   the block there.

4. `migrate-down-to` without `--yes` is refused before the database is opened,
   and nothing is dropped. The refusal goes to stderr and the command exits 1:

   ```sh
   tally-engine migrate-down-to 1
   ```

   ```text
   --yes: rolling back drops the data of every migration above the target
   ```

## Roll the services back

The steps below take a deployment from the release that records applications
back to the one before it. Both chains stay at their heads, because the services
of the previous release work on the newer schema.

1. Remove `application_key` from every entry of the clouds file and restart the
   Reporting API before you roll it back. The previous release refuses the
   setting, and every sync of that cloud fails until the line is gone. The
   collector's `TALLY_OSC_APPLICATION_KEY` can stay: the previous collector
   ignores it, and the previous Reporting API stores the applications with the
   events and reports none.

2. Roll back the engine, and the Reporting API and the console after it.

3. Run every open month again with the engine you rolled back to, as in
   [run a period](/how-to/engine/run-a-period). The previous release refuses the
   documents of a run the newer engine wrote, and the new run replaces them. The
   documents of a finalized month are immutable, so they stay unreadable for the
   costs and the documents of the Reporting API, for the console's JSON files
   and the settlement on its run page, and for `tally-engine export` until the
   services are upgraded again.

4. After that upgrade, [rebuild the projection](#rebuild-the-projection). The
   previous Reporting API does not write `application`: a resource it saw first
   reads `untagged`, and one that changed its tag keeps the old name, until the
   next event or sync names the application.

## Rebuild the projection

A rebuild replays the events of every resource it selects into the projection,
which names the applications of rows that lost or missed them. Bills do not
depend on it: the engine reads the events.

1. With every Reporting API pod at the release that records applications, and
   before the next sync runs, rebuild the two resource types that carry one:

   ```sh
   for type in instance volume; do
     curl -sS -X POST \
       -H "Authorization: Bearer $TALLY_REPORTING_INTERNAL_TOKEN" \
       -H 'Content-Type: application/json' \
       -d "{\"resource_type\": \"$type\"}" \
       https://tally-reporting.internal/internal/projection/rebuild
   done
   ```

   ```json
   {"rebuilt":1250}
   {"rebuilt":842}
   ```

   A sync that runs first books one `refreshed` correction for every tagged
   resource instead.

2. A rebuild that does not finish within 45 seconds is answered 500 with
   `the projection could not be rebuilt` and keeps the rows it got to. Add the
   member `cloud` to the body and rebuild one cloud at a time:

   ```json
   {"cloud": "os-prod-eu1", "resource_type": "instance"}
   ```

## Check the result

1. Ask each chain what its database carries. Every migration of the chain gets
   a line, `applied` or `pending`:

   ```sh
   tally-reporting-admin migrate-status | tail -2
   tally-engine migrate-status
   ```

   ```text
   migration 21 applied
   migration 22 applied
   migration 1 applied
   migration 2 applied
   migration 3 applied
   migration 4 applied
   migration 5 applied
   migration 6 applied
   migration 7 applied
   migration 8 applied
   migration 9 applied
   migration 10 applied
   ```

2. A rollback prints one `rolled back migration <n>` line per migration it
   undid, and `nothing to roll back` where the chain already sits at the
   target.

3. A Reporting API left running across a reporting rollback goes unready
   rather than serving the older schema: its readiness check refuses a database
   below the version its build expects. That is the state the scale to zero and
   the wait above avoid, because readiness takes the pod out of the Service
   only after the DDL has run. Once the chain is back and the Deployment is
   scaled up again, the pod is ready:

   ```sh
   kubectl -n tally get pods -l app.kubernetes.io/name=reporting-api
   ```

   ```text
   NAME                             READY   STATUS    RESTARTS   AGE
   reporting-api-7d9f4c8b5c-2xk9v   1/1     Running   0          3h12m
   ```
