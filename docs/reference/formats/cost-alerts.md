---
title: Cost alerts
description: The cost_alerts member of a project's metadata, the budget and the trend factor it sets, and its schema.
quadrant: reference
audience: operator
---

# Cost alerts

The budget of a project and the factor of its cost anomaly rule are the
`cost_alerts` member of the project's `metadata`. The member is written with
`POST /api/v1/projects` and `PATCH /api/v1/projects/{id}`, both on the
[Reporting API](/reference/api/reporting-api) and both for an admin token only.
`PATCH` replaces `metadata` as a whole, so an update that changes the member
sends every other member of the metadata along with it. A project whose metadata
does not hold the member has no budget, and its cost anomaly rule applies the
deployment's default factor.

A member the schema refuses is answered 422 with one field error per violation,
located at `body.metadata.cost_alerts` followed by the JSON pointer of the
violation with its slashes written as dots, for example
`body.metadata.cost_alerts.budget.amount`. A refusal of the member as a whole is
reported at `body.metadata.cost_alerts`. Nothing is stored and no audit row is
written for a refused request.

An `anomaly_factor` on a meta-project or a partner is refused the same way, at
`body.metadata.cost_alerts.anomaly_factor`: such a project bills nothing, so it
has no cost per day.

A request that carries no `metadata` does not validate the member. A project
whose stored member the schema refuses can still be renamed, and the cost gauges
skip that project until its member is corrected.

## Schema

The member is held to
[`internal/core/costalert/cost_alerts_schema.json`](https://github.com/B42Labs/tally/blob/main/internal/core/costalert/cost_alerts_schema.json),
which is embedded in the binary and is the one place the API reads the member
from. Beside the schema, an amount of zero is refused with the message
`must be greater than 0`. The schema compares a number as written, and the
alerts read it as a 64-bit float: a share that rounds to 0 or 1 is refused with
`must be above 0 and below 1`, a factor that rounds to 1 with
`must be above 1 and at most 100`, and two shares that round to one float are
read as one share.

### The objects

<!-- refdoc:begin schema -->
`Tally cost alerts`, an object.

#### `root`

| Property | Type | Required | Constraints |
| --- | --- | --- | --- |
| `budget` | [budget](#budget) | no | none |
| `anomaly_factor` | number | no | exclusiveMinimum 1; maximum 100 |

An object with at least 1 property.

No other property is allowed.

#### `budget`

| Property | Type | Required | Constraints |
| --- | --- | --- | --- |
| `amount` | [amount](#amount) | yes | none |
| `warn_at` | array of [share](#share) | no | maxItems 8; uniqueItems |
| `overrides` | object | no | maxProperties 36; propertyNames `^[0-9]{4}-(0[1-9]\|1[0-2])$`; values [amount](#amount) |

No other property is allowed.

#### `share`

A number above 0, below 1.

#### `amount`

A string matching `^(0|[1-9][0-9]{0,11})(\.[0-9]{1,2})?$`.
<!-- refdoc:end schema -->

An example with every member:

```json
{
  "cost_alerts": {
    "budget": {"amount": "5000.00", "warn_at": [0.5, 0.8], "overrides": {"2026-12": "8000.00"}},
    "anomaly_factor": 3
  }
}
```

## The budget

`amount` is the budget of every billing month, in the currency the month is
rated in. A budget carries no currency of its own, because a pricing model
version carries one.

`overrides` names months by their UTC calendar month, as `YYYY-MM`, and the
amount of a named month replaces `amount` for that month only. A month
without an override is held to `amount`.

`warn_at` lists the shares of the budget that warn, each above 0 and below 1.
`TallyBudgetShareCrossed` fires once per share the cost of the running month
has reached, and `TallyBudgetExceeded` fires once more when the cost passes the
budget. A budget without `warn_at` raises the second alert alone.

The cost a budget is compared with is the rated cost of the running billing
month so far, which `tally-engine tick` stores every
`TALLY_ENGINE_TO_DATE_INTERVAL_HOURS`. It is the total of the project's
statement. A project whose usage is attributed to another project's statement,
over a relation type `TALLY_ENGINE_ATTRIBUTING_RELATION_TYPES` names, has no
statement of its own, so its cost to date reads 0.

A budget on a meta-project or a partner covers the projects related to it by
`member_of` or `managed_by`: one relation hop, over the relations valid at the
time the gauges are refreshed. Its cost to date is the sum over the statements
of those projects, and a member without a statement adds nothing. The rollup
export of a run groups by the relations that overlap the month instead, so a
project that left the group during the month counts in the rollup and not in
the cost to date.

## The anomaly factor

`anomaly_factor` replaces `TALLY_REPORTING_COST_ANOMALY_FACTOR` for the
project's own cost anomaly rule. `TallyProjectCostAnomaly` fires for a project
whose cost on the last full UTC day is above its factor times the mean cost per
day of the recent days, and at least `TALLY_REPORTING_COST_ANOMALY_MIN_DAILY_COST`.
The rule fires on a rise only.

The [metrics reference](/reference/observability/metrics) lists the series the
member becomes, and the [alert rules reference](/reference/observability/alert-rules)
lists the four rules that read them.
[Alert on the cost of a project](/how-to/observability/alert-on-project-cost)
writes the member with `curl` and checks the series it becomes.
