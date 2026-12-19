---
title: Export a run as a workbook
description: Write one run out as an XLSX workbook with a sheet per meta-project, and hold its run total against the rated records.
quadrant: how-to
audience: operator
---

# Export a run as a workbook

This guide writes one run into a single XLSX workbook: a summary sheet, one
sheet per meta-project with its projects and their costs per resource type, and
one sheet for the projects that are members of none. What every sheet holds is
in [workbook](/reference/formats/exports#workbook).

The workbook lists the projects, the costs and the discounts of every
meta-project of the run. It is for the finance team: do not send it to one
customer.

## Before you start

- Both databases reachable from the machine you run the CLI on: the engine's
  own and the Reporting API's. A workbook sums under the meta-projects, and it
  reads the membership from the registry when the export runs.
- The id of the run to export, completed or finalized. The meta-projects are
  the ones its projects are members of
  ([model a customer group](/how-to/engine/model-a-customer-group)).
- One empty directory for the workbook, or a path that does not exist yet.
- A CSV export of the same run in `./2026-07/csv`
  ([export a run](/how-to/engine/export-a-run)) and `awk`, for the check at
  the end.
- `tally-engine` at the version the deployment runs, with its subcommands on
  the [engine CLI](/reference/command-line/tally-engine) page.
- The [engine settings](/reference/configuration/tally-engine) page, which
  names the two variables this guide sets.

## Write the workbook

1. Point the engine at both databases. A workbook always reads the membership
   from the reporting database, so `TALLY_ENGINE_REPORTING_DB_URL` is set
   beside the engine's own:

   ```sh
   export TALLY_ENGINE_DB_URL='postgres://tally:password@db.internal:5432/tally_engine?sslmode=require'
   export TALLY_ENGINE_REPORTING_DB_URL='postgres://tally_engine:password@db.internal:5432/tally_reporting?sslmode=require'
   ```

2. Export the run as a workbook. The first line names the run, the period and
   the directory, and the second counts the sheets of the meta-projects and the
   statements:

   ```sh
   tally-engine export --run <run id> --format xlsx --out ./2026-07/xlsx
   ```

   ```text
   run <run id> exported for 2026-07 as xlsx into ./2026-07/xlsx
   wrote run.xlsx with <k> meta-project sheets and <n> statements
   ```

   A correction run prints `credit notes` in place of `statements`.
   `--rollup member_of` writes the same workbook, and `--rollup managed_by` is
   refused before anything is read.

## Check the result

1. The directory holds the workbook alone:

   ```sh
   ls ./2026-07/xlsx
   ```

   ```text
   run.xlsx
   ```

2. Open `run.xlsx` and read the `Run total` row of the `Summary` sheet. Its
   `Base cost` is what the run rated, and it equals the sum of the `amount`
   column of `rated.csv` of the same run:

   ```sh
   awk -F, 'NR>1 {s+=$16} END {printf "%.2f\n", s}' ./2026-07/csv/rated.csv
   ```

   ```text
   2418.30
   ```

   `awk` splits the table on every comma, so the sum holds while no free-text
   column of `rated.csv` carries one.

3. A project that is a member of several meta-projects is listed on each of
   their sheets, and the `Run total` row counts it once. Where meta-projects
   share a member, the rows above `Run total` add up to more than it.
