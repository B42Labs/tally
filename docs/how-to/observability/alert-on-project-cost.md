---
title: Alert on the cost of a project
description: Give a project a monthly budget with warning shares, an override for one month and a factor for its cost anomaly rule, and check the series and the rules that read them.
quadrant: how-to
audience: operator
---

# Alert on the cost of a project

This guide gives one project a monthly budget, so that an alert fires when its
rated cost for the running month crosses a share of the budget or the budget
itself, and sets how far a day's cost may rise above the project's trend before
the cost anomaly rule fires. At the end the Reporting API exports the project's
budget, its cost to date and its cost per day, and vmalert evaluates the four
cost rules over them. The member this guide writes is stated on
[cost alerts](/reference/formats/cost-alerts), and why the rules are built the
way they are is in [alerting design](/explanation/alerting-design).

## Before you start

- A deployment whose Reporting API names the engine database in
  `TALLY_REPORTING_ENGINE_DB_URL` and leaves `TALLY_METRICS_ENABLED` at `true`.
  Without the engine database the cost gauges carry no series.
- `tally-engine tick` running on its schedule with
  `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` above 0. The base CronJob runs it every
  hour with the default of 1, and every tick stores a cost snapshot of the
  running month. The [tally-engine](/reference/command-line/tally-engine#rating-the-running-month-to-date)
  page says what a tick rates.
- vmalert evaluating the repository's rules, as
  [deploy alerting](/how-to/observability/deploy-alerting) sets it up.
- The cloud and the external id of the project, which is registered in the
  Reporting API.
- An admin token for the Reporting API in `TALLY_TOKEN`, the API's address in
  `TALLY_API`, and `curl` and `jq` on the machine.
- `kubectl` against the cluster, for the check.

## Find the project

1. Read the project by its cloud and its external id. The answer holds its
   registry id and its current metadata:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" \
     "$TALLY_API/api/v1/projects?cloud=os-prod-eu1&external_id=4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e" \
     | jq '.items[0] | {id, metadata}'
   ```

   ```json
   {
     "id": "2a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d",
     "metadata": {
       "owner": "platform-team"
     }
   }
   ```

   Keep the id in a variable for the calls below:

   ```sh
   id=2a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d
   ```

## Set a budget

1. Write the budget into the metadata the project already holds. `PATCH`
   replaces `metadata` as a whole, so read it first and send it back with the
   `cost_alerts` member added:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" "$TALLY_API/api/v1/projects/$id" \
     | jq '{metadata: (.metadata + {cost_alerts: {budget: {amount: "5000.00", warn_at: [0.5, 0.8]}}})}' \
     > patch.json
   curl -sS -X PATCH -H "Authorization: Bearer $TALLY_TOKEN" \
     -H "Content-Type: application/json" --data @patch.json \
     "$TALLY_API/api/v1/projects/$id" | jq .metadata
   ```

   The amount is a decimal string with at most two places, in the currency the
   month is rated in. Each share of `warn_at` is above 0 and below 1, and a
   project carries at most eight. The answer is 200 with the stored metadata.

2. Read a 422 when one comes back. Each field error names the member to change,
   for example an amount of `"0"`:

   ```json
   {"loc": "body.metadata.cost_alerts.budget.amount", "msg": "must be greater than 0"}
   ```

   Nothing was stored. Correct the member and send the request again.

## Set an override and a factor

1. Give one month a budget of its own, and give the project its own anomaly
   factor. The member is replaced as a whole, so the request carries the budget
   again:

   ```sh
   curl -sS -H "Authorization: Bearer $TALLY_TOKEN" "$TALLY_API/api/v1/projects/$id" \
     | jq '{metadata: (.metadata + {cost_alerts: {
         budget: {amount: "5000.00", warn_at: [0.5, 0.8], overrides: {"2027-01": "8000.00"}},
         anomaly_factor: 3
       }})}' > patch.json
   curl -sS -X PATCH -H "Authorization: Bearer $TALLY_TOKEN" \
     -H "Content-Type: application/json" --data @patch.json \
     "$TALLY_API/api/v1/projects/$id" | jq .metadata.cost_alerts
   ```

   An override is keyed by the UTC month it applies to, `YYYY-MM`. The factor is
   above 1 and at most 100, and the rule fires when the last full day costs more
   than the factor times the trend. A project without a factor gets
   `TALLY_REPORTING_COST_ANOMALY_FACTOR`, 2 by default.

   A meta-project or a partner takes a budget, which is compared with the sum
   of what its members cost, but no factor: it bills nothing, so it has no cost
   per day, and the factor is answered 422.

## Check the result

1. Reach the Reporting API's `/metrics` inside the cluster. The route is not
   published, so forward the Service's port:

   ```sh
   kubectl -n tally port-forward svc/reporting-api 8082:80 &
   curl -s http://127.0.0.1:8082/metrics | grep -E '^tally_(project|cost)_' | grep -E 'project_id="4f6a|^tally_cost_'
   ```

   Within `TALLY_REPORTING_METRICS_REFRESH_S` of the update, 60 seconds by
   default, the project's series are there:

   ```text
   tally_cost_anomaly_min_daily_cost 1
   tally_cost_projects_dropped 0
   tally_cost_to_date_as_of_timestamp_seconds 1.7971632e+09
   tally_project_budget{cloud="os-prod-eu1",project_id="4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e"} 5000
   tally_project_budget_warn_share{cloud="os-prod-eu1",project_id="4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",share="0.5"} 0.5
   tally_project_budget_warn_share{cloud="os-prod-eu1",project_id="4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e",share="0.8"} 0.8
   tally_project_cost_to_date{cloud="os-prod-eu1",currency="EUR",project_id="4f6a8c0e2b4d4f6a8c0e2b4d4f6a8c0e"} 1234.56
   ```

   `tally_project_cost_per_day`, `tally_project_cost_per_day_trend` and
   `tally_project_cost_anomaly_factor` appear once the last full day is known
   and at least four of the seven days before it are known and cost more than
   zero. A day is known when the engine stored the snapshots of the two
   midnights that bound it, so a deployment that started rating to date less
   than five days ago exports none yet. Stop the port-forward with `kill %1`.

2. When no `tally_project_` series is there, read the Reporting API's log for
   `skipping cost alerts the schema refuses`, which names the first project
   whose stored member the schema refuses, and for
   `could not refresh the cost gauges`, which carries the error of a failed
   refresh. No `tally_cost_to_date_as_of_timestamp_seconds` at all means the
   engine stored no cost snapshot yet: check that the tick ran since the last
   full hour.

3. Read the four cost rules on vmalert, `TallyBudgetShareCrossed`,
   `TallyBudgetExceeded`, `TallyProjectCostAnomaly` and
   `TallyCostToDateStale`, under `/api/v1/rules` on the vmalert hostname. An
   empty `lastError` on each says the store answered the expression. A share
   the cost to date has crossed fires one `TallyBudgetShareCrossed` per share,
   and the [alert rules](/reference/observability/alert-rules) page states
   every expression.
