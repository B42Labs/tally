---
title: Metering engine CLI (tally-engine)
description: Every subcommand and flag of the engine CLI, what each one needs from the environment and what it prints.
quadrant: reference
audience: operator
---

# Metering engine CLI (tally-engine)

`tally-engine` is the metering engine's operator tool and its scheduler
entrypoint. An operator drives a billing period through it: `run` meters and
rates a period, `finalize` closes it, `detect-late` and `correct` deal with what
arrived afterwards, `export` writes the result out, and `kickbacks` reports what
a run owes its partners. `tick` is the same tree run unattended by an hourly
CronJob.

It is also the only thing that runs DDL on the engine database. `migrate`
applies the embedded goose chain, `migrate-status` reports which of it a
database carries, and `migrate-down-to` runs the chain's down migrations.
Nothing else migrates as a side effect, so a schema change stays an operator's
decision rather than something a scheduled run brings along.
`ensure-console-role` creates `tally_console`, the login role the console reads
the engine database as, or sets its password, and `ensure-reporting-role` does
the same for `tally_reporting`, the login role the Reporting API reads it as.
The tree is built
in
[`cmd/tally-engine/main.go`](https://github.com/B42Labs/tally/blob/main/cmd/tally-engine/main.go)
and its subcommands in
[`cmd/tally-engine/commands.go`](https://github.com/B42Labs/tally/blob/main/cmd/tally-engine/commands.go).

## Environment

Every setting comes from the environment, under the names the
[metering engine settings](/reference/configuration/tally-engine) page lists. It
is read when a subcommand runs rather than when the tree is built, so `--help`
needs no configuration at all.

How much of it a subcommand needs differs, and each gate refuses a missing value
before the first query rather than at it.

`migrate`, `migrate-status`, `migrate-down-to`, `ensure-console-role`,
`ensure-reporting-role`, `periods list`, `finalize`, `pricing import`, `pricing list`, `kickbacks` and
`export` as json or csv without `--rollup` ask for the engine database alone, through
`TALLY_ENGINE_DB_URL`. A pool opens on a database carrying an older schema as
happily as on a migrated one, so every subcommand but the three migration ones
checks the schema before it works.

`ensure-console-role` also asks for `TALLY_ENGINE_CONSOLE_PASSWORD`, which has
to be printable ASCII without spaces. It refuses a database below the chain's
head with
`the database is on schema version <n>, this build needs <n>: run tally-engine migrate`
before it creates anything, because the role it grants is created by engine
migration 3. The connection has to be a superuser, or hold CREATEROLE and
ADMIN OPTION on `tally_console_reader` and `tally_console`; a role with
CREATEROLE holds that option on the roles it created itself. A `tally_console`
that is there already is refused before it gets a login or a password when it
holds an attribute such as SUPERUSER or CREATEDB, a membership other than
`tally_console_reader` or ADMIN OPTION on that one, when
`tally_console_reader` holds an attribute, a login or a membership, when a role
other than the connection's and `tally_console` is a member of either, with or
without ADMIN OPTION, or when either owns an object in any database on the
server.

`ensure-reporting-role` asks for `TALLY_ENGINE_REPORTING_ROLE_PASSWORD` under
the same rules, and refuses a database below the chain's head the same way,
because the role it grants is created by engine migration 4. It checks
`tally_reporting` and `tally_reporting_reader` as `ensure-console-role` checks
its two roles, and refuses with the same message under their names. Each login
role is a member of its own reader, so the two steps run on one server without
refusing each other.

`detect-late`, `export --rollup` and `export --format xlsx` ask for both
databases: the engine one and the reporting one, through
`TALLY_ENGINE_REPORTING_DB_URL`. The resources, the events and the project
relations come from the reporting database, and a rollup or a workbook reads
the membership it sums under when the export runs.

`run`, `correct` and `tick` ask for both databases and for the counter sources
file `TALLY_ENGINE_COUNTER_SOURCES` names. The file is read before either
database is dialed. Only a file that declares a metricsql source makes a
VictoriaMetrics client necessary, and that client is built from
`TALLY_ENGINE_VM_URL`; a deployment measuring no metricsql counter leaves the
endpoint unset.

## Output

Every subcommand writes its lines to stdout and its refusals to stderr.

`run` prints one line per stale run of the period it took over, as
`reclaimed stale run <run id>`, then
`run <run id> completed for <period> with pricing model <version>` and
`metered <n> candidates into <n> usage records, <n> rated records and <n> project statements`.
A run that applied adjustments adds `applied <n> pricing adjustments`, and a run
that superseded an earlier run of the same period adds
`superseded run <run id>` for each one. A warning the run recorded on its result
prints as `warning: <code>: <detail>`. The one code a run prints this way is
`period_not_ended`, for a period whose end has not passed. The findings held in
`runs.stats` are counted rather than named, on one line reading
`warnings recorded in runs.stats: <n> metering, <n> counter, <n> attribution, <n> adjustment, <n> unpriced resource types, <n> unpriced types, <n> unreadable fields, <n> unregistered projects`.

`export` prints
`run <run id> exported for <period> as <format> into <directory>` and then one
line per file the format left there. `--format json` writes
`wrote run.json and <n> statements`, with `credit notes` in place of
`statements` for a correction run, and
`wrote kickbacks.json with <n> kickbacks`, with `kickback deltas` in place of
`kickbacks` for a correction. `--format csv` writes
`wrote rated.csv with <n> rated records`, then
`wrote deltas.csv with <n> deltas` for a correction, then
`wrote kickbacks.csv with <n> kickbacks`. A `--rollup` export adds
`wrote <n> rollup documents over <relation type>` under json and
`wrote rollup.csv with <n> members over <relation type>` under csv.
`--format xlsx` writes
`wrote run.xlsx with <n> meta-project sheets and <n> statements`, with
`credit notes` in place of `statements` for a correction run.

`detect-late` prints `run <run id> read <period> at <instant>` first, so what
the events are held against is stated before them. A period nothing arrived for
prints `no events arrived later`. Every other resource prints as
`<cloud>/<platform>/<resource type>/<resource id>: <n> late events, last received <instant>`,
the resources past the report's cap are counted on
`and <n> more resources with late events`, and the last line is
`book them with tally-engine correct --period <period>`.

`correct` prints `reclaimed stale run <run id>` the way `run` does, then
`run <run id> completed as a correction of run <run id> for <period> with pricing model <version>`
and `metered <n> candidates into <n> usage records and <n> rated records`. What
it booked prints as `<n> deltas and <n> adjustment deltas in <n> credit notes`,
as `<n> deltas in <n> credit notes` where it moved no adjustment, and as
`no deltas: the finalized numbers of <period> stand` where it found none.
`superseded correction run <run id>`, the `warning:` lines and the
`runs.stats` count follow as they do for a run.

`pricing import` prints
`imported pricing model <version> valid from <instant>` for a version it stored,
and `pricing model <version> already imported` for a version the database
already holds under the same prices.

`tick` prints one line per step a month took, in the order the lifecycle takes
them: `<month> <transition>` for a period that changed status,
`<month> run <run id> completed` or `<month> run <run id> finalized` for the run
it executed, `<month> warning: <message>`,
`<month> not metered after <n> failed runs, retried from <instant>` for a month
the backoff holds back, and `<month> failed: <message>` for a month that broke.
A month the walk's cap left out prints
`<n> months before <month> were skipped, and are billed with tally-engine run --period`.
The rating of the running month follows the month lines:
`<month> rated to date as of <instant>: <n> statements` for an instant it rated,
`<month> to date as of <instant> failed: <message>` for one that broke, and
`removed <n> cost snapshots: TALLY_ENGINE_TO_DATE_INTERVAL_HOURS is 0` where the
interval is 0 and snapshots were stored. A tick where neither the month walk
nor the rating of the running month printed a line prints `nothing due`.

`ensure-console-role` prints `created the login role tally_console` when it
created the role and `updated the login role tally_console` when the role was
there already. Either way it has set the password and granted
`tally_console_reader`, and the password appears on neither line.
`ensure-reporting-role` prints `created the login role tally_reporting` or
`updated the login role tally_reporting` the same way, having granted
`tally_reporting_reader`.

`kickbacks` writes the settlement document alone. Nothing else reaches stdout,
so the report pipes into a file or a partner mailer as it is.

## Exit status and signals

A subcommand that did what it was asked exits 0, and every error exits 1 with
the reason on stderr. `tick` is the one that prints before it fails: a walk that
broke on one month still moved the others, so what it did goes to stdout and the
exit status carries the failure. A rating of the running month to date that
fails does the same: its `failed:` line follows the lines of the walk, and the
tick exits 1 whether or not the walk failed as well.

`pricing import` exits 0 both for a version it stored and for one the database
already holds under the same prices, so importing on every rollout is safe. It
exits 1 with
`this version is already imported and prices something else, and a corrected price belongs in a new version`
for a stored version under other prices, and with
`another version already starts at valid_from <instant>, and one instant is priced by one version`
for a new version that claims the `valid_from` of a stored one. The same prices
means the same model after parsing, as `Model.Equal` in
[`internal/engine/pricing/pricing.go`](https://github.com/B42Labs/tally/blob/main/internal/engine/pricing/pricing.go)
compares them: a price respelled as `0.50` for `0.5` is the same model, a
reordered dimension list is not.

`ensure-console-role` and `ensure-reporting-role` exit 0 both when they created
the role and when they updated it, so running them on every deploy is safe. A
run that failed halfway leaves a role a second run completes.

SIGINT and SIGTERM cancel the context the tree runs on, which reaches the
database calls a run spends its minutes in. The bookkeeping of an interrupted
run writes the failed run and gives the period lock back on a context of its
own, so the next run finds the period rather than a lock nothing holds.

## The scheduler

[`deploy/kubernetes/base/tally-engine/tally-engine.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/tally-engine/tally-engine.yaml)
runs `tick` as a CronJob on the schedule `0 * * * *`, with
`concurrencyPolicy: Forbid`. A run takes an advisory lock on the period it
meters and fails rather than waits when another process holds it, so a tick that
outlasted its hour would make the next one fail on the month it is still working
through.

### Which months a tick walks

A tick walks the months that have ended, from the earliest stored billing
period through the month before now, and at most the 36 most recent of them.
With no stored period it walks the month before now.

It never walks a month that begins before the earliest `valid_from` of the
imported pricing models. A model valid from inside a month prices the following
month first. A month left out this way prints nothing and fails nothing, a
period row it already has stays listed by `periods list` as `open` or `grace`,
and the month is billed once a model valid at its first instant is imported.

A database with no pricing model bounds nothing: the first month whose grace
window has passed fails every hour with
`no pricing model is valid for this period` until a model is imported.

The running month is never in the walk. A deployment that enables the engine on
the 1st has its first rated month after that month has ended and
`TALLY_ENGINE_GRACE_HOURS` have passed.

`tally-engine run --period <running month>` meters the running month early. It
prints `warning: period_not_ended: <detail>`, bills every resource that is still
alive to the end of the month, and its numbers are a forecast. The completed run
counts as the month's run: a tick after the month has ended does not meter it
again, and finalizes it where `TALLY_ENGINE_AUTO_FINALIZE` is on. Run
`tally-engine run --period` again once the month has ended, which supersedes the
forecast. A finalized period refuses a run, so under
`TALLY_ENGINE_AUTO_FINALIZE` that rerun belongs inside the grace window.

### Rating the running month to date

After the walk, a tick rates the running month up to an instant and stores
what each statement totals as a cost snapshot. The budget and cost anomaly
alerts of the Reporting API read these snapshots. A tick rates at most two
instants, in this order:

1. The start of today, UTC, in the month that contains the instant before it.
   On the 1st that is the previous month, rated to its end.
2. The current hour, rounded down to a multiple of
   `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` since midnight UTC, in the running
   month, where it is later than the start of today.

An instant whose snapshot is stored already is skipped, so a second tick within
the same interval rates nothing. An instant in a month that begins before the
first imported pricing model is left out, and so is every instant while no
model is imported. A rating that fails prints its `failed:` line, ends the
rating, and fails the tick. Nothing backs it off: the next tick tries again.

A cost snapshot is not a run. It writes no `runs` row and no usage, rated or
statement record, so it is never finalized, exported, superseded or listed by
`periods list`. It stores no stats and no warnings: unpriced resource types and
unregistered projects are reported by the month's regular run. A snapshot is
kept until a newer one of its month replaces it, except the snapshots at a UTC
midnight, which are kept for 40 days because the trend of a project's cost per
day is read from them.

Beside the totals, a snapshot stores one row per live resource of the types
`TALLY_ENGINE_TO_DATE_RESOURCE_TYPES` names, `volume` by default: the state the
resource is in at the instant, the instant that state began within the month,
and the sum of its rated amounts from then on. The unattached-volume report of
the Reporting API reads them. Only the newest snapshot of a month keeps its
rows, so storing a snapshot deletes the rows of the older ones of its month,
and the snapshot that rates last month to its end keeps them. The empty string
stores no rows.

For the types `TALLY_ENGINE_TO_DATE_RECORD_TYPES` names, `instance` by default,
a snapshot stores every rated record of each live resource: its interval and the
sum of its rated amounts. The records of one resource add up to what a run over
the same interval rates for it. The instance usage report of the Reporting API
reads them. They are kept and deleted like the rows above, and the empty string
stores none.

Each instant costs a metering pass the size of a run of the running month, so a
tick runs at most two passes more than the walk does. A larger
`TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` rates fewer instants a day.
`TALLY_ENGINE_TO_DATE_INTERVAL_HOURS=0` turns the rating off and deletes every
stored snapshot, so the alert on stale cost data stays quiet.

## Commands

<!-- refdoc:begin commands -->
### `tally-engine`

Meter, rate, and finalize the billing periods

```text
tally-engine
```

| Subcommand | Purpose |
| --- | --- |
| `correct` | Meter a finalized billing period again as a correction |
| `detect-late` | Report the events that reached a metered period late |
| `ensure-console-role` | Create the login role the console reads the engine database as, or set its password |
| `ensure-reporting-role` | Create the login role the Reporting API reads the engine database as, or set its password |
| `export` | Export the project statements of a run |
| `finalize` | Finalize a completed run and close its billing period |
| `kickbacks` | Report the kickbacks a run owes its partners |
| `migrate` | Apply the pending migrations of the engine database |
| `migrate-down-to` | Roll the engine database back to a migration version |
| `migrate-status` | Report which migrations the engine database carries |
| `periods` | Work with the billing periods |
| `pricing` | Work with the pricing catalogs |
| `run` | Meter and rate one billing period |
| `tick` | Run the scheduler tick the hourly CronJob invokes |

This command takes no flags.

### `tally-engine correct`

Meter a finalized billing period again as a correction

Meter a finalized billing period again as a correction.

The correction meters the month again from the full event history with the pricing version the finalized run used, stores every non-zero difference against the latest finalized run as a credit or debit delta, and renders one credit note per affected project. The finalized run stays as it is, because its numbers may already have reached an ERP; a completed correction is finalized with finalize, and the next correction diffs against it.

```text
tally-engine correct [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--period` | string | none | yes | billing month to correct, YYYY-MM |

### `tally-engine detect-late`

Report the events that reached a metered period late

Report the events that reached a metered period late.

It names what the reporting database received after the run that bills the period read it. Nothing is changed: booking those events is what correct does.

```text
tally-engine detect-late [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--period` | string | none | yes | billing month to check, YYYY-MM |

### `tally-engine ensure-console-role`

Create the login role the console reads the engine database as, or set its password

Create the login role the console reads the engine database as, or set its password.

The role is tally_console, a member of tally_console_reader, which engine migration 3 grants SELECT on the engine tables and nothing else. The password comes from TALLY_ENGINE_CONSOLE_PASSWORD and reaches the server as a SCRAM-SHA-256 verifier. Every run sets it, so running this on every deploy is safe and a new value rotates the password.

```text
tally-engine ensure-console-role
```

This command takes no flags.

### `tally-engine ensure-reporting-role`

Create the login role the Reporting API reads the engine database as, or set its password

Create the login role the Reporting API reads the engine database as, or set its password.

The role is tally_reporting, a member of tally_reporting_reader, which engine migrations 4, 6, 7, 8 and 9 grant SELECT on the tables the Reporting API reads (a run's rated cost, the cost snapshots and the pricing model) and nothing else. The password comes from TALLY_ENGINE_REPORTING_ROLE_PASSWORD and reaches the server as a SCRAM-SHA-256 verifier. Every run sets it, so running this on every deploy is safe and a new value rotates the password.

```text
tally-engine ensure-reporting-role
```

This command takes no flags.

### `tally-engine export`

Export the project statements of a run

Export the project statements of a run.

json writes run.json and one statement document per project, or one credit note per project for a correction run. csv writes the rated records into rated.csv, and the deltas of a correction into deltas.csv. Both formats write the run's partner settlement beside them, kickbacks.json or kickbacks.csv, empty when the run owes nobody. --rollup member_of or --rollup managed_by writes one rollup document per meta-project or partner beside the statements, `rollup-<key>.json` or rollup.csv, summing the statements of its members; it reads the membership from the reporting database when the export runs, so TALLY_ENGINE_REPORTING_DB_URL has to be set for it. --out has to be empty or absent, so what it holds afterwards is one run's artifacts and nothing an earlier export of another run left there. Exporting a finalized run twice into a clean directory yields the same files, because a finalized run's records no longer change. A --rollup export is the exception: the membership is read from the registry when the export runs, so two exports differ where a relation was created or closed between them. xlsx writes run.xlsx, one workbook with a summary sheet, one sheet per meta-project and one for the projects in none. It reads the membership from the reporting database the way a --rollup export does, so TALLY_ENGINE_REPORTING_DB_URL has to be set for it and two exports differ where a relation was created or closed between them.

```text
tally-engine export [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--format` | string | none | yes | output format: json, csv or xlsx |
| `--out` | string | none | yes | directory the exported files are written to |
| `--rollup` | string | none | no | relation type to sum the statements under, member_of or managed_by: one document per meta-project or partner; no rollup when absent, except under --format xlsx, which always sums under member_of |
| `--run` | string | none | yes | id of the run to export |

### `tally-engine finalize`

Finalize a completed run and close its billing period

Finalize a completed run and close its billing period.

The run's records become immutable and the period stops taking new ones. What arrives afterwards is booked by a correction, which records the difference between the finalized run and a fresh metering as credit and debit deltas; the finalized run stays as it is. A completed correction is finalized through this same command, which makes its deltas and credit notes immutable and leaves the period naming the run that closed it.

```text
tally-engine finalize [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--period` | string | none | yes | billing month the run bills, YYYY-MM |
| `--run` | string | none | yes | id of the run to finalize |

### `tally-engine kickbacks`

Report the kickbacks a run owes its partners

Report the kickbacks a run owes its partners.

The document lists, per partner and currency, the kickback total, the number of projects it came from and one entry per kickback record. json prints the settlement document, csv one row per record. A month alone reports the regular run that bills it; a correction named with --run reports the differences to the run it corrects, negative where usage was corrected down. Only a completed or finalized run is reported. A partner named with --beneficiary is reported alone, which is what that partner receives, and a partner the run settles nothing for is refused; without it the document holds every partner the run owes.

```text
tally-engine kickbacks [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--beneficiary` | string | none | no | report only this partner's kickbacks; every partner the run owes when absent |
| `--format` | string | `json` | no | output format: json or csv |
| `--period` | string | none | yes | billing month to report, YYYY-MM |
| `--run` | string | none | no | id of the run to report; the month's regular run when absent |

### `tally-engine migrate`

Apply the pending migrations of the engine database

Apply the pending migrations of the engine database.

No other subcommand changes the schema, so this is what brings a database to the schema the engine expects.

```text
tally-engine migrate
```

This command takes no flags.

### `tally-engine migrate-down-to <version>`

Roll the engine database back to a migration version

Roll the engine database back to a migration version.

Every migration above the given version is undone, which drops the data its tables hold. Passing 0 leaves an empty schema. The chain ships these down migrations, so this is what runs them.

```text
tally-engine migrate-down-to <version> [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--yes` | boolean | `false` | no | confirm that the data of the rolled-back migrations may be dropped |

### `tally-engine migrate-status`

Report which migrations the engine database carries

Report which migrations the engine database carries.

It answers which schema a database is on before code that assumes a newer one is run against it.

```text
tally-engine migrate-status
```

This command takes no flags.

### `tally-engine periods`

Work with the billing periods

```text
tally-engine periods
```

| Subcommand | Purpose |
| --- | --- |
| `list` | List the billing periods and their status |

This command takes no flags.

### `tally-engine periods list`

List the billing periods and their status

List the billing periods and their status.

A line is a period's YYYY-MM month and the status it carries: open, grace, or finalized. A finalized period also names the run that closed it and when that happened.

```text
tally-engine periods list
```

This command takes no flags.

### `tally-engine pricing`

Work with the pricing catalogs

```text
tally-engine pricing
```

| Subcommand | Purpose |
| --- | --- |
| `import` | Import a pricing catalog from a YAML file |
| `list` | List the imported pricing catalogs |

This command takes no flags.

### `tally-engine pricing import <file>`

Import a pricing catalog from a YAML file

Import a pricing catalog from a YAML file.

A catalog is imported once and then referred to by its version, which every rated record carries, so a price change never rewrites what an earlier run billed. The import only ever inserts. A version the database does not hold is stored. A file that carries a stored version and the same prices stores nothing, says that the version is already imported and exits 0, so a deployment may import its catalogs on every rollout. A file that carries a stored version and prices something else is refused as a version conflict, and a new version whose valid_from is that of a stored one is refused too, because one instant is priced by one version. Both refusals exit 1 and leave the stored catalogs as they were.

```text
tally-engine pricing import <file>
```

This command takes no flags.

### `tally-engine pricing list`

List the imported pricing catalogs

List the imported pricing catalogs.

A line is a catalog's version and when it was imported, which is what a run's pricing version refers back to.

```text
tally-engine pricing list
```

This command takes no flags.

### `tally-engine run`

Meter and rate one billing period

Meter and rate one billing period.

The run reads the period's resources and events from the reporting database, derives the usage records of every project, and rates them against the imported pricing catalog. It leaves a run row the other subcommands work on. A period that has not ended is metered as if it had: every resource that is still alive is billed to the end of the month, the run carries the warning period_not_ended, and its numbers are a forecast of the month rather than its invoice.

```text
tally-engine run [flags]
```

| Flag | Type | Default | Required | Description |
| --- | --- | --- | --- | --- |
| `--clouds` | list, comma-separated | none | no | comma-separated clouds to meter; empty meters every configured cloud |
| `--period` | string | none | yes | billing month to meter, YYYY-MM |

### `tally-engine tick`

Run the scheduler tick the hourly CronJob invokes

Run the scheduler tick the hourly CronJob invokes.

It advances every billing period whose next step is due: a period whose grace window has passed gets its run, and a completed run is finalized where TALLY_ENGINE_AUTO_FINALIZE allows it. It walks the months that have ended and never the running one, so a month is metered TALLY_ENGINE_GRACE_HOURS after its end at the earliest. The walk starts at the earliest stored billing period, or at the month before now where none is stored. It never reaches a month that begins before the first pricing catalog becomes valid: nothing prices such a month, so the tick leaves it alone, and it is billed once a catalog valid at its first instant is imported. A database that holds no catalog bounds nothing, and the first month that falls due fails there, because no pricing model is valid for it.

After the walk it rates the running month to date and stores what each statement totals as a cost snapshot, which the budget and cost anomaly alerts of the Reporting API read. It rates up to the start of today, UTC, which on the 1st closes the previous month, and up to the last multiple of TALLY_ENGINE_TO_DATE_INTERVAL_HOURS since midnight. An instant whose snapshot is stored already is skipped. A cost snapshot is not a run: it writes no run and no record, and is never finalized or exported. TALLY_ENGINE_TO_DATE_INTERVAL_HOURS=0 turns this off and deletes every stored snapshot.

Beside the totals, a snapshot stores every live resource of the types TALLY_ENGINE_TO_DATE_RESOURCE_TYPES names (volume by default) with its state, the instant that state began in the month, and what its usage was rated since. Only the newest snapshot of a month keeps these rows, and the unattached-volume report of the Reporting API reads them.

For the types TALLY_ENGINE_TO_DATE_RECORD_TYPES names (instance by default) it stores every rated record of each live resource with its interval and its amount. Only the newest snapshot of a month keeps them, and the instance usage report of the Reporting API prices the running month from them.

```text
tally-engine tick
```

This command takes no flags.
<!-- refdoc:end commands -->
