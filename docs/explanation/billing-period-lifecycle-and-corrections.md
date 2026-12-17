---
title: Billing period lifecycle and corrections
description: "Why a finalized period is never edited and a late event becomes a credit note instead."
quadrant: explanation
audience: all
---

# Billing period lifecycle and corrections

A billing period is billed once and then closed. What arrives after it was
closed is not folded back into it: the closed numbers stay as they were, and the
difference is settled as a document of its own. This page says why, and what the
engine does at each step.

## The lifecycle

```text
open ──(period ends)──▶ grace ──(metering and rating run)──▶ finalized
```

A correction is a further run over a finalized period rather than a fourth
stored status. The status a period is stored with is `open`, `grace` or
`finalized`
([migration 0001](https://github.com/B42Labs/tally/blob/main/migrations/engine/0001_init.sql)).

`tally-engine tick` runs hourly as a CronJob
([the engine manifest](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/tally-engine/tally-engine.yaml)).
It walks the months that have ended, moves a month that has just ended from open
into grace, and has a month metered once its grace window has passed. The window
is `TALLY_ENGINE_GRACE_HOURS`, 72 hours by default
([`internal/engine/scheduler`](https://github.com/B42Labs/tally/blob/main/internal/engine/scheduler/scheduler.go)).
The walk never reaches a month that begins before the first pricing model is
valid, and such a month is metered once a model valid at its first instant is
imported.

The window exists because the last events of a month do not all arrive inside
it. A collector that was buffering to disk drains afterwards, and a
reconciliation sync writes synthetic events for what the collector lost. Metering
the month at midnight on the first would bill the gap.

## Why finalization is a human gate

Finalized usage and rating records are immutable, because they may already have
been handed to an external billing or ERP system. Editing them would leave two
versions of one invoice in circulation.

`tick` finalizes a completed run only where `TALLY_ENGINE_AUTO_FINALIZE` allows
it. Otherwise closing the month is `tally-engine finalize`, a person's decision
(decision D5 of
[the metering and rating roadmap](https://github.com/B42Labs/tally/blob/main/roadmap/03-phase-3-metering-rating.md)).

## Runs before finalization

Runs are versioned by `run_id`. Re-running a period before it is finalized
supersedes the previous run's records in the same transaction, so a reader of
the period never sees two completed runs
([`internal/engine/runs`](https://github.com/B42Labs/tally/blob/main/internal/engine/runs/runs.go)).
Every rated record references its run and the pricing model version rating used,
so re-processing a past period with the same inputs yields identical results.

## Why a finalized run is immutable

The immutability is enforced by database triggers rather than by application
code alone (decision D8). An `UPDATE` or a `DELETE` against the records of a
finalized run is refused by the database, so a script run by hand against the
engine database cannot quietly rewrite a closed month.

## Corrections

Two commands handle what arrives late. `tally-engine detect-late` reports the
resources whose events reached the reporting database after the finalized run
read it, so an operator sees what a correction would move before running one.

`tally-engine correct` meters the period again in full, then diffs its amounts
against those of the finalized run per resource, project, dimension and
application. Only the non-zero deltas are stored, in `correction_deltas`, and
each affected project is handed one credit note rendered from them. A full
re-meter is deterministic and reproducible; incremental diffing would be an
optimisation with no gain in correctness (decision D6,
[`internal/engine/corrections`](https://github.com/B42Labs/tally/blob/main/internal/engine/corrections/corrections.go)).
The finalized records are never modified in place. The credit note of the
`correction_credit` golden case, three deltas that add up to 24.00 EUR, is in
[worked examples](/explanation/worked-examples).

The application is part of that key because a late event can move usage from one
application to another without changing what the project owes. The correction
books the move as two deltas that offset each other, a credit under the
application the usage left and a debit under the one it belongs to. Without the
application in the key both would fall under one key, their difference would be
zero, and the amounts per application of the closed month would stay wrong with
nothing on record to say so. The project is therefore handed a credit note whose
lines offset each other and whose total can come to 0.00. Such a note asks for no
payment. It is issued because the cost of an application in a corrected month is
read from the statement and its credit notes together.

The two deltas do not always offset each other to the cent. A late event that
splits a usage record leaves two records, and each is cut to whole seconds and
rounded on its own, so the two can come to a cent more or less per dimension than
the one did. The note then carries that cent in its total.
[What a split does to a total](/explanation/money-and-rounding#what-a-split-does-to-a-total)
has the arithmetic.

A run finalized before the engine recorded applications reads as `untagged`
throughout. Correcting it yields no delta for a resource whose events name no
application, and an offsetting pair for one whose events already did.

## The cost of a month so far

The hourly tick also rates the running month up to the hour and stores what
each statement totals as a cost snapshot, so the budget and cost anomaly alerts
of the Reporting API have an amount to compare while the month is still open.
A snapshot is rated the way a run is, with the same metering and the same
pricing model, over the month cut short at its instant.

A cost snapshot is not a run. It writes no `runs` row and none of the usage,
rated or statement records a run writes, so nothing in the lifecycle above
reaches it: it is never finalized, exported, corrected or superseded, and it is
not listed beside the runs of its period. A third kind of run would have taken
the running month through finalization, the exports and the console, none of
which has anything to do with an amount that is out of date an hour later. The
engine keeps a snapshot until a newer one of its month replaces it, and keeps
the snapshots taken at a UTC midnight for 40 days, because the cost per day is
read from them.

The cost of a day is the difference between the snapshots at the two midnights
that bound it, so an event that arrives late moves its cost into the day it was
booked rather than the day the usage happened. A collector that drains a
buffer of yesterday's events in the morning raises today's cost, and the
anomaly rule sees today's cost rise. The month's run is not affected: it reads
every event once the grace window has passed, each in its place, and it is the
run and not a snapshot that a month is billed by. The snapshot that rates a
month to its end, taken at midnight on the first of the next one, can
therefore total less than the month's run by what arrived during the grace
window.

A snapshot also stores, for each live volume, what its current state has cost
in the month so far: the state, the instant it began, and the sum of the rated
amounts from then on. The unattached-volume report of the Reporting API reads
these rows, because the rated cost of one resource otherwise exists only in a
finished run. Only the newest snapshot of a month keeps them, so the closing
snapshot of last month keeps its rows until it expires after 40 days; once the
month's run exists, the report reads that month from the run instead.
`TALLY_ENGINE_TO_DATE_RESOURCE_TYPES` names the resource types that get rows,
`volume` by default.

For each live instance a snapshot stores every rated record of the month so far:
the interval it was rated over and the sum of its rated amounts. The instance
usage report prices a window that ends yesterday, and the part of that window in
the running month has no run to read. The sum since the current state began does
not answer it, because an instance that is idle has usually been active for
months. These rows follow the same rule: the newest snapshot of a month keeps
them, and a finished month is read from its run.
`TALLY_ENGINE_TO_DATE_RECORD_TYPES` names the resource types that get them,
`instance` by default.

## Exports

An export reads a completed or a finalized run and nothing else: the superseded,
failed and running rows a period accumulates stay in the database for audit. An
export is a function of the run it reads, with every ordering fixed by the
queries and no artifact recording when it was written, so exporting the same
finalized run twice yields byte-identical files
([`internal/engine/export`](https://github.com/B42Labs/tally/blob/main/internal/engine/export/export.go)).

The Reporting API is the second reader of the same rows. It serves the
statements, credit notes and settlement of a run as the bytes the export would
write, and lists the costs, rated records and deltas of a run from the same
rows, under the same rule: a superseded, failed or running run is answered as
an id no run carries. It reads the engine database through a role that may
only `SELECT`, so serving a run changes nothing about it, as
[Read rated cost through the API](/how-to/engine/read-rated-cost-through-the-api)
shows.

## The commands

`tally-engine` drives the lifecycle from the command line. These are the
subcommands that belong to it; the tree carries others, and the flags of each
one are documented on the
[tally-engine reference page](/reference/command-line/tally-engine).

- `run` meters and rates one billing period.
- `finalize` finalizes a completed run and closes its billing period.
- `detect-late` reports the events that reached a metered period late.
- `correct` meters a finalized billing period again as a correction.
- `export` exports the project statements of a run.
- `kickbacks` reports the kickbacks a run owes its partners.
- `tick` runs the scheduler tick the hourly CronJob invokes.
- `periods list` lists the billing periods and their status.
- `pricing import` imports a pricing catalog from a YAML file.
- `pricing list` lists the imported pricing catalogs.
