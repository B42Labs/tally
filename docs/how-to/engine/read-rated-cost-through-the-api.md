---
title: Read rated cost through the API
description: List the billing periods, find a month's run, and read its cost per project, one statement, its settlement, a rollup and its rated records through the Reporting API.
quadrant: how-to
audience: integrator
---

# Read rated cost through the API

This guide reads what one billing run rated out of the Reporting API, the way a
BI or FinOps tool does: the periods, the run of one month, the cost of every
project it billed, the statement of one of them, the settlement and a rollup,
and the rated records walked page by page. Every operation and every member of its answer is on the
[Reporting API](/reference/api/reporting-api) and the
[schemas](/reference/api/reporting-api-schemas) pages.

The amounts are the ones `tally-engine export` writes for the same run: a
statement is the same bytes as its `statement-*.json`, and a rated record holds
the values of a row of `rated.csv`.

## Before you start

- A Reporting API that reads the engine database: its
  `TALLY_REPORTING_ENGINE_DB_URL` names the engine database as
  `tally_reporting`, the role `tally-engine ensure-reporting-role` sets up. The
  migration Job of a cluster deployment and `make migrate` on a dev cluster run
  that step. A deployment without the variable answers every operation below
  404 with the detail `this deployment serves no rated cost`.
- A token of the role `read_all` or `admin`. A `project` token is answered 403,
  because a statement shows adjustment rates and the line items of the
  projects attributed to it. Issue one as
  [Issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials)
  shows, and keep it in `TALLY_API_TOKEN`.
- At least one completed or finalized run, as
  [Run a period](/how-to/engine/run-a-period) leaves it.
- `curl` and `jq` on the machine.

## List the periods and find the run

1. Name the API and the header every call below sends:

   ```sh
   export TALLY_API=https://api.tally.example.com
   auth="Authorization: Bearer $TALLY_API_TOKEN"
   ```

2. List the billing periods, newest first. A finalized one names the run it
   was finalized with:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/billing-periods" \
     | jq -c '.items[] | {period_from, status, finalized_run_id}'
   ```

   ```json
   {"period_from":"2026-04-01T00:00:00Z","status":"open","finalized_run_id":null}
   {"period_from":"2026-03-01T00:00:00Z","status":"finalized","finalized_run_id":"3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4"}
   ```

3. List the runs of one month. Only completed and finalized runs are listed,
   a correction beside the run it corrects:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs?period_from=2026-03-01T00:00:00Z" \
     | jq -c '.items[] | {id, kind, status, corrects_run_id}'
   ```

   ```json
   {"id":"4b9d2c17-6e85-4f3a-8a01-c5d4e6f7a8b9","kind":"correction","status":"finalized","corrects_run_id":"3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4"}
   {"id":"3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4","kind":"regular","status":"finalized","corrects_run_id":null}
   ```

   Keep the id of the run to read:

   ```sh
   run=3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4
   ```

## Read the costs and one statement

1. Read what the run billed every project. `base` is the sum of the line items
   and the related costs before adjustments, and `total` what the statement
   bills. `resource_types` and `applications` split `base`, and each of the two
   adds up to it:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/costs" \
     | jq -c '.items[] | {cloud, project_id, base, total, currency, applications}'
   ```

   ```json
   {"cloud":"os-dr","project_id":"proj-789","base":22.32,"total":22.32,"currency":"EUR","applications":[{"amount":22.32,"application":"untagged"}]}
   {"cloud":"os-prod","project_id":"proj-456","base":128.45,"total":128.45,"currency":"EUR","applications":[{"amount":128.45,"application":"untagged"}]}
   ```

   `untagged` holds every resource that names no application, and the line items
   of a run that finished before the engine recorded applications. Naming them
   is in [report cost by application](/how-to/openstack/report-cost-by-application).

   A page holds 100 items unless `limit` asks for up to 200. A
   `next_cursor` that is not null is passed back as `cursor` for the next
   page, as the rated records below show.

2. Read the statement of one project, addressed by its cloud and its project
   id. A project id that holds a slash is sent with the slash as `%2F`:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/documents/os-prod/proj-456" \
     | jq '{project_id, total, currency, line_items: [.line_items[] | {resource_id, application, total}]}'
   ```

   ```json
   {
     "project_id": "proj-456",
     "total": 128.45,
     "currency": "EUR",
     "line_items": [
       {
         "resource_id": "abc-123",
         "application": "untagged",
         "total": 128.45
       }
     ]
   }
   ```

   A resource whose application changed during the month has one line item per
   application. A statement stored before the engine recorded applications has
   no `application` member, and the same command prints `null` for it.

   For a correction run the same path answers the project's credit note.

## Read the settlement and a rollup

1. Read what the run owes each partner in kickbacks. The body is the
   settlement `tally-engine kickbacks` writes for the run:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/kickbacks" \
     | jq -c '.beneficiaries[] | {beneficiary, kickback_total, currency, projects}'
   ```

   ```json
   {"beneficiary":"partner-corp","kickback_total":172.00,"currency":"EUR","projects":3}
   {"beneficiary":"partner-two","kickback_total":10.00,"currency":"EUR","projects":1}
   ```

2. Sum the statements per customer group. `relation_type` is `member_of` or
   `managed_by`, and `target_id` narrows the answer to the group of one
   virtual project:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/rollup?relation_type=member_of" \
     | jq -c '.groups[] | {project_id, total, currency, members: [.members[].project_id]}'
   ```

   ```json
   {"project_id":"customer-alpha","total":128.45,"currency":"EUR","members":["proj-456"]}
   {"project_id":"customer-beta","total":150.77,"currency":"EUR","members":["proj-789","proj-456"]}
   ```

   A registry that relates the projects of the run in a way no rollup sums,
   a group holding statements in two currencies for example, is answered 422
   with the problem type `urn:tally:error:rollup_refused`.

## Walk the rated records

1. Read the first page of the rated records, two at a time:

   ```sh
   page="$(curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/rated-records?limit=2")"
   echo "$page" | jq -c '.items[] | {resource_id, application, from_ts, dimension, quantity, amount}'
   ```

   ```json
   {"resource_id":"abc-123","application":"untagged","from_ts":"2026-03-01T00:00:00Z","dimension":"disk_gb","quantity":80.0000,"amount":19.20}
   {"resource_id":"abc-123","application":"untagged","from_ts":"2026-03-01T00:00:00Z","dimension":"egress_gb","quantity":18.0000,"amount":1.62}
   ```

2. Pass `next_cursor` back as `cursor` until it is null. The loop prints every
   record once, in the order of `rated.csv`:

   ```sh
   url="$TALLY_API/api/v1/runs/$run/rated-records?limit=1000"
   next=
   while :; do
     page="$(curl -sS -H "$auth" "$url${next:+&cursor=$next}")"
     echo "$page" | jq -c '.items[]'
     next="$(echo "$page" | jq -r '.next_cursor // empty')"
     [ -n "$next" ] || break
   done > rated.jsonl
   ```

   A correction run's deltas are walked the same way under
   `/api/v1/runs/$run/deltas`. Each names its `application` as well: usage that a
   late event moved to another application is a credit under the one and a debit
   under the other.

## Check the result

1. The records add up to what the export's `rated.csv` holds for the run. The
   count is the number of rows of that file without its header:

   ```sh
   wc -l < rated.jsonl
   ```

   ```text
   12
   ```

2. The statement is the export's file byte for byte. With an export of the
   same run in `./2026-03/json`, `cmp` prints nothing:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/runs/$run/documents/os-prod/proj-456" \
     | cmp - './2026-03/json/statement-os-prod%2Fproj-456.json'
   ```

3. A request of the same finalized run answers the same bytes every time. The
   rollup is the one exception: it reads the registry when the request runs,
   so a membership closed after the month was finalized changes it.
