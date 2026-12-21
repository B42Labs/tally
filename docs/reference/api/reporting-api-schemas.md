---
title: Reporting API schemas
description: Every component schema of the Reporting API, property by property, rendered from the OpenAPI document.
quadrant: reference
audience: integrator
---

# Reporting API schemas

These are the component schemas of
[`api/reporting/openapi.yaml`](https://github.com/B42Labs/tally/blob/main/api/reporting/openapi.yaml),
the document [Reporting API endpoints](/reference/api/reporting-api) is
rendered from. An operation there names the schema of each body it reads and
each body it answers with, and links it here.

## Schemas

<!-- refdoc:begin schemas -->
### `AdjustmentLine`

One adjustment applied to a statement.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | The adjustment, negative for a discount. |
| `base` | number | yes | The amount the rate was applied to. |
| `description` | string | no | What the relation says about the adjustment, where it says anything. |
| `rate` | number | yes | The rate applied. |
| `relation_id` | string | yes | The relation the adjustment came from. |
| `relation_target` | string | yes | The external id of the relation's target, which is the beneficiary of a kickback. |
| `relation_type` | string | yes | The type of the relation the adjustment came from. |
| `scope` | string | yes | What the adjustment applies to. |
| `type` | string | yes | What kind of adjustment it is: `discount`, `surcharge`, `kickback` or `project_discount`. |

### `ApplicationCost`

What the resources of one application add up to on one document.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | The sum of its line item totals. |
| `application` | string | yes | The application the line items are billed under. |

### `BillingPeriod`

One calendar month the engine bills.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `finalized_at` | string or null, `date-time` | yes | When the period was finalized, null before that. |
| `finalized_run_id` | string or null, `uuid` | yes | The run the period was finalized with, null before that. |
| `period_from` | string, `date-time` | yes | The inclusive start of the period. |
| `period_to` | string, `date-time` | yes | The exclusive end of the period. |
| `status` | `open`, `grace`, `finalized` | yes | `open` while the month runs, `grace` after it ended and before it is finalized, and `finalized` once a run's numbers are the ones billed. |

### `BillingPeriodList`

Every billing period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [BillingPeriod](#billingperiod) | yes | The periods, newest first. |
| `next_cursor` | string or null | yes | Always null, because the list is not paged. |

### `CostDelta`

One key on which a correction disagrees with the run it corrects.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | yes | The application the amounts are billed under. |
| `cloud` | string | yes | The installation the resource lives in. |
| `currency` | string | yes | The currency of the three amounts. |
| `delta` | number | yes | The difference, negative for a credit. |
| `dimension` | string | yes | What was measured, vcpus or disk_gb for example. |
| `new_amount` | number | yes | What the correction rated. |
| `old_amount` | number | yes | What the corrected run billed. |
| `platform` | string | yes | The platform the resource lives on. |
| `project_id` | string | yes | The project the amounts are billed to. |
| `resource_id` | string | yes | The resource as its platform names it. |
| `resource_type` | string | yes | The type of the resource. |

### `CostDeltaList`

One page of deltas.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [CostDelta](#costdelta) | yes | The deltas of this page, ordered by cloud, platform, resource type, resource id, project id, dimension and application. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `CreateProject`

The project to register. Its `(cloud, external_id)` pair has to be one the registry does not hold yet.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in, os-prod-eu1 for example. A virtual project carries its platform here, and no real project carries `meta` or `partner`. |
| `external_id` | string | yes | The project as its cloud names it. |
| `metadata` | object | no | Whatever else is worth keeping about the project. A registration that leaves it out stores the empty object. The stored document is bounded at 65536 bytes as the database normalizes it: a number a body spells as an exponent is stored, and answered, spelled out. A write whose document is past the bound is answered 422 and stores nothing. The member `cost_alerts`, when present, holds the project's monthly `budget` (a decimal string `amount`, the shares `warn_at` above 0 and below 1 that warn, in any order and none twice, and the `overrides` of named `YYYY-MM` months) and its `anomaly_factor` (a number above 1 and at most 100), and no other members. It is held to the schema `internal/core/costalert/cost_alerts_schema.json`, and an amount of zero is refused. A member the schema refuses is answered 422 with one field error per violation at `body.metadata.cost_alerts.<member>`, and so is an `anomaly_factor` on a project of platform `meta` or `partner`, which bills nothing. [Cost alerts](https://b42labs.github.io/tally/reference/formats/cost-alerts) states the member. |
| `name` | string | no | What the project is called. |
| `platform` | string | yes | The platform the project lives on, openstack for example. `meta` and `partner` are reserved for the two kinds of virtual project that own no resources: the meta-project and the partner. |

### `CreateRelation`

The relation to create. It leaves the project the path names, so only the other end is given here.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `metadata` | object | no | Whatever else is worth keeping about the relation. A creation that leaves it out stores the empty object. The member `pricing_adjustments` is accepted as a non-empty array of at most 64 objects with `type` (one of `discount`, `kickback`, `surcharge`, `project_discount`), `rate` (a decimal string from `0` to `1` with at most six fractional digits, never a number), `scope` (`all`, a platform, or `platform.resource_type`, in lower-case letters, digits and underscores) and an optional `description` of at most 500 characters, and no other members. The rule enforced is the schema `internal/core/adjustment/adjustments_schema.json`, which the rating engine reads the array by. An array the schema refuses is answered 422 with one field error per violation, located as `body.metadata.pricing_adjustments.<index>.<member>`. The stored document is bounded at 65536 bytes as the database normalizes it: a number a body spells as an exponent is stored, and answered, spelled out. A write whose document is past the bound is answered 422 and stores nothing. |
| `relation_type` | string | yes | What the relation means. `infrastructure_tenant` attributes the cost of the target to the source and is the default attributing type. `member_of` groups the source under a meta-project (platform `meta`), and `managed_by` places the source under a partner (platform `partner`); neither of the two ever attributes cost. The field is a free string, so any other type is stored as it arrives. |
| `target_id` | string, `uuid`, `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$` | yes | The project the relation reaches. It has to be registered, and it cannot be the project the relation leaves. |
| `valid_from` | string, `date-time` | no | When the relation starts being valid. It defaults to the instant the relation is written. |

### `CreditNote`

One project's credit note for a correction run, the document `tally-engine export` writes as `credit-note-<key>.json`. Every amount is a difference to the run it corrects. The four members `base_delta`, `adjustments`, `net_delta` and `kickback_delta` are there only on a note an adjustment delta reached.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `adjustments` | array of [CreditNoteAdjustment](#creditnoteadjustment) | no | Every adjustment the correction changed. |
| `base_delta` | number | no | What the line items and the related costs add up to before the adjustments. |
| `billing_period` | [DocumentPeriod](#documentperiod) | yes | The billing period a document bills, both ends in UTC. |
| `corrects_run_id` | string, `uuid` | yes | The run the correction corrects. |
| `currency` | string | yes | The currency of every amount on the note. |
| `kickback_delta` | number | no | What a partner's kickback changed by, beside the net delta rather than as part of it. |
| `line_items` | array of [CreditNoteLineItem](#creditnotelineitem) or null | yes | One entry per resource of the project and application with a delta. It is null on the note of a project that carries related costs alone. |
| `net_delta` | number | no | What the base delta comes to after the adjustments. |
| `platform` | string | yes | The platform the project lives on. |
| `project_id` | string | yes | The project as its cloud names it. |
| `related_costs` | array of [CreditNoteRelatedCost](#creditnoterelatedcost) | yes | The deltas of the projects attributed to this one, one entry per attributed project. |
| `total` | number | yes | What the correction settles, the net delta where there is one. |

### `CreditNoteAdjustment`

One adjustment on a credit note, before and after the correction.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `delta` | number | yes | The difference. |
| `new` | number | yes | What the correction applied. |
| `old` | number | yes | What the corrected run applied. |
| `rate` | number | yes | The rate applied. |
| `relation_id` | string | yes | The relation the adjustment came from. |
| `relation_target` | string | yes | The external id of the relation's target, which is the beneficiary of a kickback. |
| `relation_type` | string | yes | The type of the relation the adjustment came from. |
| `scope` | string | yes | What the adjustment applies to. |
| `type` | string | yes | What kind of adjustment it is: `discount`, `surcharge`, `kickback` or `project_discount`. |

### `CreditNoteChange`

One dimension of one resource on a credit note.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `delta` | number | yes | The difference, negative for a credit. |
| `new` | number | yes | What the correction rated. |
| `old` | number | yes | What the corrected run billed. |

### `CreditNoteLineItem`

One resource's deltas under one application as a project is credited or debited for them.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | no | The application the line is billed under, `untagged` for a resource that names none. A document stored before its lines named one has no such member. |
| `dimensions` | object | yes | One entry per dimension the two runs disagree on. |
| `platform` | string | yes | The platform the resource lives on. |
| `resource_id` | string | yes | The resource as its platform names it. |
| `resource_type` | string | yes | The type of the resource. |
| `total` | number | yes | What the deltas add up to. |

### `CreditNoteRelatedCost`

One attributed project's deltas on the credit note of the project they are billed under.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `line_items` | array of [CreditNoteLineItem](#creditnotelineitem) | yes | The line items it would carry on a note of its own. |
| `platform` | string | yes | The platform the attributed project lives on. |
| `project_id` | string | yes | The attributed project as its cloud names it. |
| `relation_type` | string | yes | The type of the relation that attributed the project. |
| `total` | number | yes | What its line items add up to. |

### `DeadLetterList`

One page of dead-lettered events.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [DeadLetteredEvent](#deadletteredevent) | yes | The refused items of this page, ordered by received_at and id. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `DeadLetteredEvent`

One ingest item this API refused, as the dead-letter table holds it.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | string, `uuid` | yes | The dead-letter row. A refused item has no event id this API can trust, so the row's own id is what names it. |
| `raw` | any | yes | The item as it was submitted, with NUL characters scrubbed at ingest. Nothing is constrained here: what a collector sent need not be a JSON object, and this member carries whatever it was. |
| `reason` | string | yes | Why ingestion refused the item, a schema violation for example, prefixed the way the ingest response reports it. |
| `received_at` | string, `date-time` | yes | When this API refused the item. |

### `DocumentPeriod`

The billing period a document bills, both ends in UTC.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `from` | string, `date-time` | yes | The inclusive start of the period. |
| `to` | string, `date-time` | yes | The exclusive end of the period. |

### `Estimate`

What one resource costs over one billing period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `currency` | string | yes | The currency of every amount. |
| `dimensions` | array of [EstimateDimension](#estimatedimension) | yes | One amount per priced metric, in the order the model lists them. |
| `period_from` | string, `date-time` | yes | The inclusive start of the billing period priced. |
| `period_to` | string, `date-time` | yes | The exclusive end of that period. |
| `platform` | string | yes | The platform of the request. |
| `pricing_version` | string | yes | The version of the model the estimate was rated with. |
| `resource_type` | string | yes | The resource type of the request. |
| `state` | string | no | The state of the request, absent where it named none. |
| `state_modifier` | number | yes | The factor the state was rated at, 1.0000 where the model names none for it. |
| `total` | number | yes | The sum of the amounts of `dimensions`. |

### `EstimateDimension`

What one priced metric costs over the period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | What the metric costs, rounded to two places. |
| `metric` | string | yes | The metric, vcpus for example. |
| `quantity` | number | yes | The quantity the amount was rated from, 0.0000 where the usage carries none. |

### `EstimateRequest`

The resource to price over one billing period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `at` | string, `date-time` | no | An instant of the billing month to price. Leaving it out prices the month the server clock is in. |
| `platform` | string | yes | The platform the resource lives on, openstack for example. |
| `resource_type` | string | yes | The resource type, instance for example. |
| `state` | string | no | The state the resource holds over the period, active for example. Leaving it out rates the resource unmodified by any state. |
| `usage` | object | no | The quantities the resource holds over the period, under the metric names of the pricing model, and its `type` where the model sets type modifiers or prices a dimension by type. A dimension priced by type needs a `type` it names a price for. Leaving `usage` out is the empty object. |

### `EventInput`

One canonical event. The members below are described rather than constrained; the normative schema is roadmap/00-conventions.md section 4.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | any | no | The installation the resource lives in, os-prod-eu1 for example. `meta` and `partner` are the clouds of the virtual projects, so an item carrying either refuses the item as well. |
| `event_id` | any | no | Globally unique idempotency key of 1 to 256 characters. An event id resubmitted with the same timestamp counts as a duplicate. |
| `event_type` | any | no | What happened, written resource.action with an optional phase, for example compute.instance.create.end. |
| `payload` | any | no | The normalized payload envelope: the state at or after the event, the full replacement size when it changed, the application when the event names one, with the empty string for a resource without the tag, and optional raw provider data. |
| `platform` | any | no | The platform the resource lives on, openstack for example. `meta` and `partner` name the two kinds of virtual project, which own no resources; an item carrying either refuses the item. |
| `project_id` | any | no | The project owning the resource at or after this event. |
| `resource_id` | any | no | The resource this event is about. |
| `resource_type` | any | no | The kind of resource, instance or volume for example. On a cloud with stored type rules, a collector event can be stored under another type: an `instance` whose flavor is a bare-metal one is stored as `baremetal_server`. |
| `source` | any | no | Where the event came from. The stored event always reports the pipeline that ingested it, so a collector cannot mark its events as reconciliation output. The member may be left out; a value outside `collector` and `reconciliation` refuses the item. |
| `timestamp` | any | no | When the event happened, ISO 8601 with a timezone. |

### `EventList`

One page of stored events.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [StoredEvent](#storedevent) | yes | The events of this page, ordered by timestamp and event id. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `EventStatsItem`

One group of the event counts: the bucket it falls in, the values its dimensions carry, and how many events carry all of them.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `bucket` | string, `date-time` | yes | When the bucket starts, in UTC. A bucket covers `interval` from there on, the start inclusive and the end exclusive. |
| `cloud` | string | yes | The installation the counted events came from. |
| `count` | integer, `int64` | yes | How many events the group holds. |
| `event_type` | string | yes | The type the counted events carry. |
| `source` | string | no | Which pipeline produced the counted events, collector or reconciliation. The member is there exactly when `group_by` names `source`. |

### `EventStatsList`

The event counts of one window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [EventStatsItem](#eventstatsitem) | yes | The groups, ordered by bucket, cloud, event type, and source. It is the empty array when the window holds no event. |

### `ImageUsage`

What the instances of one image did inside one window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the instances ran in. |
| `core_hours` | number | yes | The vCPU-hours the instances ran the image while active, rendered with four decimal places. |
| `image_id` | string or null | yes | The image the instances ran, as glance names it. It is null for the instances whose image was never recorded. |
| `instances` | integer | yes | How many instances ran the image for any part of the window, in any state. |
| `memory_hours` | number | yes | The gibibyte-hours of memory the instances ran the image while active, rendered with four decimal places. |
| `name` | string or null | yes | The image's name as the projection holds it now, or null where it holds none. |
| `os_distro` | string or null | yes | The image's `os_distro` property as the projection holds it now, or null where it holds none. |
| `os_version` | string or null | yes | The image's `os_version` property as the projection holds it now, or null where it holds none. |

### `IngestResult`

What one ingest call did with the batch it was given.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `accepted` | integer | yes | How many events the call stored. |
| `duplicates` | integer | yes | How many items the database already held. |
| `rejected` | array of [RejectedEvent](#rejectedevent) | yes | The items the call refused, one entry each. |

### `InstanceLoad`

One instance at the limit and how long it was there over the counted days of the window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `active_seconds` | integer, `int64` | yes | How long the instance was active on the counted days, in seconds. |
| `cloud` | string | yes | The installation the instance lives in. |
| `counted_days` | integer | yes | How many days of the window were measured under the thresholds of the deployment. The other days of the window add nothing. |
| `cpu_seconds_above` | integer or null, `int64` | yes | How long the CPU of the instance was above the CPU threshold over the counted days, in seconds. It is null when no counted day holds a value: the metrics store held none, or the size of the day named no vCPUs. |
| `cpu_share_percent` | number or null | yes | `cpu_seconds_above` times 100, divided by `counted_days` times 86400. It is null with `cpu_seconds_above`. |
| `flavor` | string or null | yes | The `flavor` the instance last reported. It is null when its size carries no string under that member. |
| `memory_seconds_above` | integer or null, `int64` | yes | How long the memory of the instance was above the memory threshold over the counted days, in seconds, null when no counted day holds a value. |
| `memory_share_percent` | number or null | yes | `memory_seconds_above` times 100, divided by `counted_days` times 86400. It is null with `memory_seconds_above`. |
| `peak_cpu_percent` | number or null | yes | The busiest hour over the counted days as a percentage of `vcpus`. It is null when no day holds a value or the size names no vCPUs. |
| `peak_memory_percent` | number or null | yes | The busiest hour over the counted days as a percentage of `ram_gb`. It is null when no day holds a value or the size names no memory. |
| `project_id` | string | yes | The project that owns the instance today. |
| `ram_gb` | number or null | yes | The `ram_gb` the instance last reported. It is null when its size carries no number under that member. |
| `resource_id` | string | yes | The instance as its cloud names it. |
| `state` | string | yes | The state the instance is in today. |
| `vcpus` | number or null | yes | The `vcpus` the instance last reported. It is null when its size carries no number under that member. |
| `window_from` | string, `date-time` | yes | The midnight UTC the window starts at. |
| `window_to` | string, `date-time` | yes | The midnight UTC the window ends at, exclusive. It is the end of the newest day the cloud is measured for. |

### `InstanceLoadIO`

One instance of the I/O ranking and its rates over the window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the instance lives in. |
| `flavor` | string or null | yes | The `flavor` the instance last reported. It is null when its size carries no string under that member. |
| `mean_disk_bps` | number or null | yes | The bytes per second read and written together, the mean over the measured days that hold a value. It is null when no day does. |
| `mean_network_bps` | number or null | yes | The bytes per second in and out together, the mean over the measured days that hold a value. It is null when no day does. |
| `measured_days` | integer | yes | How many days of the window hold the mean the ranking is ordered by. |
| `peak_disk_bps` | number or null | yes | The bytes per second read and written together in the busiest hour of the window, null when no day holds a value. |
| `peak_network_bps` | number or null | yes | The bytes per second in and out together in the busiest hour of the window, null when no day holds a value. |
| `project_id` | string | yes | The project that owns the instance today. |
| `resource_id` | string | yes | The instance as its cloud names it. |
| `state` | string | yes | The state the instance is in today. |
| `window_from` | string, `date-time` | yes | The midnight UTC the window starts at. |
| `window_to` | string, `date-time` | yes | The midnight UTC the window ends at, exclusive. It is the end of the newest day the cloud is measured for. |

### `InstanceLoadIOList`

The first instances of the I/O ranking of one project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `by` | `disk`, `network` | yes | The rate the instances are ranked by. |
| `days` | integer | yes | The length of the window applied: the request's `days`, or the deployment's setting when the request names none. |
| `items` | array of [InstanceLoadIO](#instanceloadio) | yes | The instances, highest mean first and then by resource id. |

### `InstanceLoadList`

One page of instances at the limit.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `days` | integer | yes | The length of the window applied: the request's `days`, or the deployment's setting when the request names none. |
| `items` | array of [InstanceLoad](#instanceload) | yes | The instances of this page, ordered by cloud and resource id. |
| `min_seconds` | integer, `int64` | yes | The duration applied: the request's `min_seconds`, or the deployment's setting when the request names none. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |
| `thresholds` | [InstanceLoadThresholds](#instanceloadthresholds) | yes | The two load thresholds of the deployment, which a day counts under only when it was measured with them. |

### `InstanceLoadProject`

How many instances of one project are at the limit, each counted once.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `both` | integer | yes | How many instances are at the limit of both. |
| `cloud` | string | yes | The installation the project lives in. |
| `cpu` | integer | yes | How many instances are at the limit of their CPU alone. |
| `memory` | integer | yes | How many instances are at the limit of their memory alone. |
| `project_id` | string | yes | The project that owns the instances today. |

### `InstanceLoadProjectList`

The instances at the limit counted per project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `days` | integer | yes | The length of the window applied: the request's `days`, or the deployment's setting when the request names none. |
| `items` | array of [InstanceLoadProject](#instanceloadproject) | yes | The counts, ordered by cloud and project id. |
| `min_seconds` | integer, `int64` | yes | The duration applied: the request's `min_seconds`, or the deployment's setting when the request names none. |
| `thresholds` | [InstanceLoadThresholds](#instanceloadthresholds) | yes | The two load thresholds of the deployment, which a day counts under only when it was measured with them. |

### `InstanceLoadThresholds`

The two load thresholds of the deployment, which a day counts under only when it was measured with them.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cpu_percent` | number, `double` | yes | The percentage of its vCPUs the CPU of an instance is above. |
| `memory_percent` | number, `double` | yes | The percentage of its memory the memory of an instance is above. |

### `InstanceUsage`

One instance and what it used over the window it was judged over, with what the engine rated of it in that window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `active_seconds` | integer, `int64` | yes | How long the instance was active on the measured days, in seconds. |
| `cloud` | string | yes | The installation the instance lives in. |
| `cost_through` | string or null, `date-time` | yes | The exclusive end of what `costs` covers, `window_to` at the latest. It is null when not even the month the window starts in is covered, or when no engine database is configured. |
| `costs` | array of [StateRunAmount](#staterunamount) | yes | The base rated amounts of the instance within the window, one per currency and ordered by currency. It is the empty array when nothing was rated or no engine database is configured. |
| `finding` | `idle`, `oversized`, `unmeasured` | yes | What the report says of the instance. |
| `flavor` | string or null | yes | The `flavor` the instance last reported. It is null when its size carries no string under that member. |
| `mean_cpu_percent` | number or null | yes | The mean over the measured days that hold a value, as a percentage of `vcpus`. A day the instance was shut off counts as 0. It is null when no day holds a value or the size names no vCPUs. |
| `mean_memory_percent` | number or null | yes | The mean over the measured days that hold a value, as a percentage of `ram_gb`. A day the instance was shut off counts as 0. It is null when no day holds a value or the size names no memory. |
| `measured_days` | integer | yes | How many days of the window are measured. |
| `peak_cpu_percent` | number or null | yes | The busiest hour of the window as a percentage of `vcpus`. It is null when no day holds a value or the size names no vCPUs. |
| `peak_disk_bps` | number or null | yes | The bytes per second read and written together in the busiest hour of the window, null when no day holds a value. |
| `peak_memory_percent` | number or null | yes | The busiest hour of the window as a percentage of `ram_gb`. It is null when no day holds a value or the size names no memory. |
| `peak_network_bps` | number or null | yes | The bytes per second in and out together in the busiest hour of the window, null when no day holds a value. |
| `project_id` | string | yes | The project that owns the instance today. |
| `ram_gb` | number or null | yes | The `ram_gb` the instance last reported. It is null when its size carries no number under that member. |
| `resource_id` | string | yes | The instance as its cloud names it. |
| `shutoff_seconds` | integer, `int64` | yes | How long the instance was shut off on the measured days, in seconds. |
| `state` | string | yes | The state the instance is in today, `active` or `shutoff`. |
| `vcpus` | number or null | yes | The `vcpus` the instance last reported. It is null when its size carries no number under that member. |
| `window_from` | string, `date-time` | yes | The midnight UTC the window starts at. |
| `window_to` | string, `date-time` | yes | The midnight UTC the window ends at, exclusive. It is the end of the newest day the cloud is measured for. |

### `InstanceUsageFindingSum`

What the instances of one project with one finding add up to.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `costs` | array of [StateRunAmount](#staterunamount) | yes | The sum of their `costs`, one per currency and ordered by currency. |
| `instances` | integer | yes | How many instances of the project have the finding. |
| `ram_gb` | number | yes | The sum of their `ram_gb`. An instance without one adds nothing. |
| `vcpus` | number | yes | The sum of their `vcpus`. An instance without one adds nothing. |

### `InstanceUsageList`

One page of instances.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant this page was read at. |
| `days` | integer | yes | The length of the window applied: the request's `days`, or the deployment's setting when the request names none. |
| `items` | array of [InstanceUsage](#instanceusage) | yes | The instances of this page, ordered by cloud and resource id. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |
| `thresholds` | [InstanceUsageThresholds](#instanceusagethresholds) | yes | The five thresholds applied, each from the request or from the deployment's setting when the request names none. |

### `InstanceUsageProject`

What the report finds in one project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in. |
| `idle` | [InstanceUsageFindingSum](#instanceusagefindingsum) | yes | What the instances of one project with one finding add up to. |
| `oversized` | [InstanceUsageFindingSum](#instanceusagefindingsum) | yes | What the instances of one project with one finding add up to. |
| `project_id` | string | yes | The project as its cloud names it. |
| `unmeasured` | integer | yes | How many instances of the project could not be judged. |

### `InstanceUsageProjectList`

The findings summed per project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant the sums were read at. |
| `days` | integer | yes | The length of the window applied: the request's `days`, or the deployment's setting when the request names none. |
| `items` | array of [InstanceUsageProject](#instanceusageproject) | yes | The sums, ordered by cloud and project id. |
| `thresholds` | [InstanceUsageThresholds](#instanceusagethresholds) | yes | The five thresholds applied, each from the request or from the deployment's setting when the request names none. |

### `InstanceUsageThresholds`

The five thresholds applied, each from the request or from the deployment's setting when the request names none.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `idle_cpu_percent` | number, `double` | yes | The percentage of its vCPUs an idle instance stays below. |
| `idle_disk_bps` | number, `double` | yes | The disk bytes per second an idle instance stays below. |
| `idle_network_bps` | number, `double` | yes | The network bytes per second an idle instance stays below. |
| `oversized_cpu_percent` | number, `double` | yes | The percentage of its vCPUs an oversized instance stays below. |
| `oversized_memory_percent` | number, `double` | yes | The percentage of its memory an oversized instance stays below. |

### `InstanceUsageTrend`

The measured days of one project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [InstanceUsageTrendDay](#instanceusagetrendday) | yes | One item per measured day, oldest first. |

### `InstanceUsageTrendDay`

What the instances of one project reserved and used on one day.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `day` | string, `date` | yes | The UTC day. |
| `instances` | integer | yes | How many instances the project had at some time of the day. |
| `reserved_ram_gb` | number | yes | The memory the instances reserved, as a mean over the day. |
| `reserved_vcpus` | number | yes | The vCPUs the instances reserved, as a mean over the day. |
| `unmeasured_instances` | integer | yes | How many of them lack a used value, so that `used_vcpus` or `used_ram_gb` is lower than what was used. |
| `used_ram_gb` | number | yes | The memory the instances used, as a mean over the day. |
| `used_vcpus` | number | yes | The vCPUs the instances used, as a mean over the day. |

### `Lifecycle`

One resource, its event history, and the billable intervals that history folds into. `resource` is always there: a resource this API holds no projection row for is answered 404 rather than with an empty lifecycle.

The two halves are derived from two different event sets. `events` and `intervals` carry the history this token may read, while `resource` is the projection row, folded from every event the resource has under no scope. On a resource that changed projects the row therefore reports a `created_at` from before the reader owned it, and the first interval starts at the transfer.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `events` | array of [StoredEvent](#storedevent) | yes | The full history the fold ran on, ordered by `(timestamp, received_at, event_id)`. |
| `intervals` | array of [LifecycleInterval](#lifecycleinterval) | yes | The billable intervals the history implies, oldest first. Two billable changes at the same instant leave no interval between them, so a resource created and deleted at one instant has none at all. |
| `resource` | [Resource](#resource) | yes | One resource as the projection holds it: what its event history says it is right now. |
| `warnings` | array of string | yes | What the fold could not trust, one entry each. A history whose first event is not a create carries history_starts_without_create. |

### `LifecycleInterval`

One half-open span `[from, to)` over which nothing billable about a resource changed, the application it is billed under included.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | yes | The application the resource is reported under over the interval, `untagged` where its history names none. |
| `from` | string, `date-time` | yes | When the interval starts, the inclusive bound. |
| `project_id` | string | yes | The project owning the resource over the interval. |
| `size` | object | yes | The size the resource had over the interval. |
| `state` | string | yes | The state the resource was in over the interval. |
| `to` | string or null, `date-time` | yes | When the interval ends, the exclusive bound. It is null while the interval is open, which the last interval of a living resource is. |

### `NetworkBilledMonth`

What the engine billed for the egress of the instances in one period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `egress_gb` | number | yes | The sum of the `egress_gb` member of the instances' usage records in the run, for the whole period. |
| `period_from` | string, `date-time` | yes | The inclusive start of the billing period. |
| `period_to` | string, `date-time` | yes | The exclusive end of the billing period. |
| `run_id` | string, `uuid` | yes | The regular run the sum is read from. |

### `NetworkTraffic`

The measured days and the billed periods of one cloud or project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `billed_months` | array of [NetworkBilledMonth](#networkbilledmonth) | yes | One item per finished billing period, oldest first. |
| `days` | array of [NetworkTrafficDay](#networktrafficday) | yes | One item per measured day with at least one instance, oldest first. |

### `NetworkTrafficDay`

What the instances sent on one measured day.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `day` | string, `date` | yes | The UTC day. |
| `instances` | integer | yes | How many instances the day was measured for. |
| `sent_bytes` | integer or null, `int64` | yes | The bytes the instances sent on the day, summed over those that have a value. It is null where none has one. |
| `unmeasured_instances` | integer | yes | How many of them have no value, so that `sent_bytes` is lower than what was sent. |

### `NetworkUsage`

One floating IP or router and what the report finds of it.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `binding_since` | string, `date-time` | yes | The instant of the first listing that named the resource bound or unbound as it is now. A floating IP moved to another port starts again. |
| `bound` | boolean | yes | Whether the floating IP has a port or the router has at least one interface. |
| `cloud` | string | yes | The installation the resource lives in. |
| `finding` | `unbound`, `silent`, `unmeasured`, `used` | yes | What the report finds of the resource. |
| `idle_since` | string or null, `date-time` | yes | `binding_since` for `unbound`, and for `silent` the later of `binding_since` and the end of `last_active_day`. It is null for the other findings. |
| `instances` | integer | yes | How many instances the resource is judged by. |
| `kind` | `floating_ip`, `router` | yes | What the resource is. |
| `last_active_day` | string or null, `date` | yes | The newest UTC day since the binding began on which one of the instances behind the resource reached the idle network threshold. It is null where there is none. |
| `name` | string | yes | The address of a floating IP and the name of a router. It is empty where neutron names none. |
| `project_id` | string | yes | The project that owns the resource. |
| `resource_id` | string | yes | The resource as its cloud names it. |
| `unmeasured_ports` | integer | yes | How many ports behind the resource belong to no instance, so that nothing measures their traffic. |

### `NetworkUsageCloud`

What the entries of one cloud add up to.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation. |
| `floating_ips` | [NetworkUsageFindings](#networkusagefindings) | yes | How many resources of one kind have each finding. |
| `last_day` | string or null, `date` | yes | The cloud's newest measured day. It is null where the cloud has none or the deployment measures nothing. |
| `observed_at` | string or null, `date-time` | yes | The instant of the cloud's newest network listing. It is null for a cloud that is measured and was never listed. |
| `routers` | [NetworkUsageFindings](#networkusagefindings) | yes | How many resources of one kind have each finding. |
| `sent_bytes` | integer or null, `int64` | yes | The sum of the entries' `sent_bytes`. It is null where every one of them is. |

### `NetworkUsageFindings`

How many resources of one kind have each finding.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `silent` | integer | yes | How many are `silent`. |
| `unbound` | integer | yes | How many are `unbound`. |
| `unmeasured` | integer | yes | How many are `unmeasured`. |
| `used` | integer | yes | How many are `used`. |

### `NetworkUsageList`

One page of floating IPs and routers.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant the resources were judged at. |
| `items` | array of [NetworkUsage](#networkusage) | yes | The resources of this page, ordered by cloud, kind and resource id. |
| `min_days` | integer | yes | The threshold applied: the request's `min_days`, or the deployment's setting when the request names none. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `NetworkUsageProject`

What the network of one project in one cloud adds up to.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in. |
| `floating_ips` | [NetworkUsageFindings](#networkusagefindings) | yes | How many resources of one kind have each finding. |
| `project_id` | string | yes | The project as its cloud names it. |
| `routers` | [NetworkUsageFindings](#networkusagefindings) | yes | How many resources of one kind have each finding. |
| `sent_bytes` | integer or null, `int64` | yes | What the instances of the project sent on the cloud's newest measured day, in bytes. It is null where none of them has a value. |

### `NetworkUsageProjectList`

The floating IPs and routers summed per project and per cloud.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant the resources were judged at. |
| `clouds` | array of [NetworkUsageCloud](#networkusagecloud) | yes | The sums per cloud, ordered by cloud. |
| `items` | array of [NetworkUsageProject](#networkusageproject) | yes | The sums per project, ordered by cloud and project id. |
| `min_days` | integer | yes | The threshold applied: the request's `min_days`, or the deployment's setting when the request names none. |

### `PriceModifier`

The factor one state or one type is rated at.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `factor` | number | yes | The factor: a state modifier at the four places it is billed at, a type modifier at every digit the model carries. |
| `name` | string | yes | The state or the type, shutoff or hdd for example. |

### `PricedDimension`

One priced metric of a resource type. A `time_gauge` dimension carries `price_per_unit_hour`, or `price_per_unit_hour_by_type` in its place when the `type` a usage carries selects the price. A `counter` dimension carries `price_per_unit`.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `metric` | string | yes | The usage member the dimension is rated from. |
| `price_per_unit` | number | no | What one unit costs, at every digit the model carries. |
| `price_per_unit_hour` | number | no | What one unit costs per hour, at every digit the model carries. |
| `price_per_unit_hour_by_type` | array of [TypePrice](#typeprice) | no | What one unit costs per hour for each `type` a usage carries, ordered by name. A type the list does not name has no price: a run bills it at 0.00 and an estimate refuses it. |
| `type` | `time_gauge`, `counter` | yes | `time_gauge` is rated per unit and hour held, `counter` per unit measured. |

### `PricedResourceType`

What one resource type of one platform costs.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `dimensions` | array of [PricedDimension](#priceddimension) | yes | The priced metrics, in the order the model lists them, which is the order an estimate and a statement list their amounts in. |
| `platform` | string | yes | The platform, openstack for example. |
| `resource_type` | string | yes | The resource type, instance for example. |
| `state_modifiers` | array of [PriceModifier](#pricemodifier) | yes | The factors a `time_gauge` amount is multiplied by in a named state, ordered by name, each at the four places a state is billed at. A state the list does not name is rated unmodified. It is the empty array when the model sets none. |
| `type_modifiers` | array of [PriceModifier](#pricemodifier) | yes | The factors a `time_gauge` amount is multiplied by for the `type` a usage carries, ordered by name. A type the list does not name is rated unmodified. It is the empty array when the model sets none. |

### `PricingRates`

The rates of the pricing model that rates one billing period.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `currency` | string | yes | The currency every price of the model is quoted in. |
| `period_from` | string, `date-time` | yes | The inclusive start of the billing period the rates price. |
| `period_to` | string, `date-time` | yes | The exclusive end of that period. |
| `pricing_version` | string | yes | The version of the model, 2026-03 for example. |
| `resource_types` | array of [PricedResourceType](#pricedresourcetype) | yes | One entry per platform and resource type the model prices, ordered by platform and then by resource type. It is the empty array when the filters match none. |
| `valid_from` | string, `date-time` | yes | The instant the version became valid. |

### `Problem`

RFC 9457 problem detail. Every error response in this API uses this shape, served as application/problem+json.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `detail` | string | no | Human-readable explanation specific to this occurrence. |
| `errors` | array of object | no | Per-field details, set when the problem is a validation failure. |
| `status` | integer | yes | The HTTP status code of this response. |
| `title` | string | yes | Short human-readable summary of the problem type. |
| `type` | string | yes | URI reference identifying the problem type. |

### `Project`

One registered project. The registry is keyed by `(cloud, external_id)`, and `id` is what the other operations address the project by.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in, os-prod-eu1 for example. A virtual project carries its platform here, and no real project carries `meta` or `partner`. |
| `created_at` | string, `date-time` | yes | When the project was registered. |
| `external_id` | string | yes | The project as its cloud names it, which is the id an event carries. |
| `id` | string, `uuid` | yes | The project, as this API names it. |
| `metadata` | object | yes | Whatever else was stored about the project. It is the empty object for a project registered without any. The member `cost_alerts`, when present, holds the project's monthly `budget` and its `anomaly_factor`. The schema `internal/core/costalert/cost_alerts_schema.json` decided the member at the write, and the cost gauges of `/metrics` read it by that same schema. [Cost alerts](https://b42labs.github.io/tally/reference/formats/cost-alerts) states it. |
| `name` | string or null | yes | What the project is called, null for a project registered without a name. |
| `platform` | string | yes | The platform the project lives on, openstack for example. `meta` and `partner` are reserved for the two kinds of virtual project that own no resources: the meta-project and the partner. |

### `ProjectActivity`

What one resource type of a project did inside the window of a summary.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `active_now` | integer | yes | How many resources of the type the project holds right now, counted off the projection rows that are not deleted. It describes the present rather than the window, so a type the window saw nothing of still reports what the project runs of it today. |
| `created` | integer | yes | How many resources of the type began their life inside the window. |
| `deleted` | integer | yes | How many resources of the type ended their life inside the window. |
| `resource_type` | string | yes | The kind of resource this row is about. |
| `total_minutes` | integer, `int64` | yes | How long the resources of the type ran inside the window, in whole minutes, truncated. An interval still open is counted up to the instant of the request, so a window reaching into the future carries no time that has not been served yet. |

### `ProjectCost`

What one run billed one project, and the amounts per resource type and per application it was summed from.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `applications` | array of [ApplicationCost](#applicationcost) | yes | The amounts per application, ordered by name. Line items without an application, which a document stored before they named one holds, count as `untagged`. It is the empty array for a document without line items. |
| `base` | number | yes | What the line items and the related costs of the document add up to before adjustments: the sum of `resource_types`, and the sum of `applications`. |
| `cloud` | string | yes | The installation the project lives in. |
| `currency` | string | yes | The currency of every amount of the item. |
| `project_id` | string | yes | The project as its cloud names it. |
| `resource_types` | array of [ResourceTypeCost](#resourcetypecost) | yes | The amounts per platform and resource type, ordered by both. It is the empty array for a document without line items. |
| `total` | number | yes | What the document bills, after adjustments. |

### `ProjectCostList`

One page of project costs.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [ProjectCost](#projectcost) | yes | The items of this page, ordered by statement key. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `ProjectImageUsage`

One project or meta-project and the usage per image of its instances inside one window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `images` | array of [ImageUsage](#imageusage) | yes | One row per cloud and image the instances ran inside the window, ordered by cloud and then by image id, with the row of the instances without a recorded image last in its cloud. It is the empty array when no instance ran inside the window. |
| `members` | array of [ProjectRef](#projectref) | yes | The projects a meta-project's report covers, ordered by cloud and then by external id: every project that was a `member_of` source of it at any instant of the window. It is the empty array for any other project, and for a meta-project with no membership in the window. |
| `project` | [ProjectRef](#projectref) | yes | Which project an answer is about, as much of it as a project-scoped read carries. The registry row itself — the name, the operator-set metadata, the platform, and when it was registered — is what `getProject` serves, and reading that takes `read_all`. |

### `ProjectList`

One page of registered projects.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [Project](#project) | yes | The projects of this page, ordered by cloud and external id. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `ProjectRef`

Which project an answer is about, as much of it as a project-scoped read carries. The registry row itself — the name, the operator-set metadata, the platform, and when it was registered — is what `getProject` serves, and reading that takes `read_all`.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in, os-prod-eu1 for example. |
| `external_id` | string | yes | The project as its cloud names it, which is the id an event carries. |
| `id` | string, `uuid` | yes | The project, as this API names it. |

### `ProjectRefreshRequest`

The one project of a cloud to read from its platform.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The cloud the project lives in, as the clouds file names it. |
| `external_id` | string, `^[0-9A-Za-z_-]+$` | yes | The project as its cloud names it. It becomes part of the path the platform is asked at, so it carries no `/` and no `.`. |

### `ProjectRefreshResult`

What one project refresh did to the registry.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `outcome` | `registered`, `updated`, `unchanged` | yes | `registered` for a project the registry did not hold, `updated` for one whose name or facts changed, and `unchanged` for one that already read as observed. |
| `project` | [Project](#project) | yes | One registered project. The registry is keyed by `(cloud, external_id)`, and `id` is what the other operations address the project by. |

### `ProjectSummary`

One project and what its resource types did inside one window.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `project` | [ProjectRef](#projectref) | yes | Which project an answer is about, as much of it as a project-scoped read carries. The registry row itself — the name, the operator-set metadata, the platform, and when it was registered — is what `getProject` serves, and reading that takes `read_all`. |
| `resource_types` | array of [ProjectActivity](#projectactivity) | yes | One row per resource type the project has events or resources of, ordered by resource type. It is the empty array for a project with neither. |

### `RatedRecord`

One dimension of one usage period of one resource, and what it was rated at.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | What the dimension was rated at. |
| `application` | string | yes | The application the resource was billed under over the period. |
| `cloud` | string | yes | The installation the resource lives in. |
| `currency` | string | yes | The currency of `amount`. |
| `dimension` | string | yes | What was measured, vcpus or disk_gb for example. |
| `from_ts` | string, `date-time` | yes | The inclusive start of the usage period. |
| `platform` | string | yes | The platform the resource lives on. |
| `project_id` | string | yes | The project that owned the resource over the period. |
| `quantity` | number | yes | The quantity the dimension was rated from. |
| `resource_id` | string | yes | The resource as its platform names it. |
| `resource_type` | string | yes | The type of the resource. |
| `state` | string | yes | The state the resource was in over the period. |
| `to_ts` | string, `date-time` | yes | The exclusive end of the usage period. |

### `RatedRecordList`

One page of rated records.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [RatedRecord](#ratedrecord) | yes | The records of this page, ordered by cloud, platform, resource type, resource id, start and dimension. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `RebuildRequest`

Which resources to replay. A member left out filters nothing, so an empty object rebuilds every resource the events table knows.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | no | Replay only the resources of this cloud. |
| `resource_type` | string | no | Replay only the resources of this type. |

### `RebuildResult`

What one rebuild replayed.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `rebuilt` | integer | yes | How many resources were replayed. |

### `RegisterResourceType`

The size schema to register for a resource type.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `size_schema` | object | yes | A JSON Schema draft 2020-12 document. It is compiled before it is stored, so the document a registration accepts is exactly the one ingestion can apply later. |

### `RejectedEvent`

One refused item and the reason it was refused.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `event_id` | string | yes | The event id the item carried. It is the empty string for an item that carried none, which is why the index is what identifies the item. |
| `index` | integer | yes | The item's position in the submitted batch, counted from zero. |
| `reason` | string | yes | Why the item was refused, for example "size_schema: 'vcpus' is a required property" or 'schema: platform: "meta" is a virtual platform, which never carries resources'. |

### `RelatedProject`

One project a traversal reached.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `depth` | integer | yes | How many relations lie between the project the walk started from and this one. |
| `path` | array of string, `uuid` | yes | The relation ids from the start to this project in walk order, so it holds `depth` of them. |
| `project` | [Project](#project) | yes | One registered project. The registry is keyed by `(cloud, external_id)`, and `id` is what the other operations address the project by. |
| `relation_type` | string | yes | The type of the relation the walk arrived on. |

### `RelatedProjectList`

The projects one traversal reached.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [RelatedProject](#relatedproject) | yes | The projects the walk reached, in the order it visited them. |

### `Relation`

One relation between two projects. It is valid at `t` iff `valid_from <= t AND (valid_to IS NULL OR valid_to > t)`, and it is closed rather than deleted, so a read at an earlier instant still finds it.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `created_at` | string, `date-time` | yes | When the relation was written. |
| `id` | string, `uuid` | yes | The relation, as this API names it. |
| `metadata` | object | yes | Whatever else was stored about the relation. It is the empty object for a relation created without any. The member `pricing_adjustments`, when present, holds a non-empty array of at most 64 objects with `type` (one of `discount`, `kickback`, `surcharge`, `project_discount`), `rate` (a decimal string from `0` to `1` with at most six fractional digits, never a number), `scope` (`all`, a platform, or `platform.resource_type`, in lower-case letters, digits and underscores) and an optional `description` of at most 500 characters, and no other members. The schema `internal/core/adjustment/adjustments_schema.json` decided the array at the write, and the rating engine reads it by that same schema. |
| `relation_type` | string | yes | What the relation means. `infrastructure_tenant` attributes the cost of the target to the source and is the default attributing type. `member_of` groups the source under a meta-project (platform `meta`), and `managed_by` places the source under a partner (platform `partner`); neither of the two ever attributes cost. The field is a free string, so any other type is stored as it arrives. |
| `source_id` | string, `uuid` | yes | The project the relation leaves. |
| `target_id` | string, `uuid` | yes | The project the relation reaches. |
| `valid_from` | string, `date-time` | yes | When the relation starts being valid, the inclusive bound. |
| `valid_to` | string or null, `date-time` | yes | When the relation stops being valid, the exclusive bound. It is null while the relation is open. |

### `RelationList`

The relations of one project at one instant.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [Relation](#relation) | yes | The relations valid at that instant, ordered by created_at and id. |

### `Resource`

One resource as the projection holds it: what its event history says it is right now.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | yes | The application the resource is reported under now: the value of the metadata key configured for its cloud, and `untagged` for a resource that names none. |
| `cloud` | string | yes | The installation the resource lives in. |
| `created_at` | string or null, `date-time` | yes | When the resource was created, as the projection folded it from the resource's whole history. It is null for a history that never showed a create. The projection is not scoped to the reading token, so on a resource that changed projects this is the create of the project it came from and predates the reader's ownership: what a project is billed for is the lifecycle's `intervals`, never `created_at` paired with `deleted_at`. |
| `deleted_at` | string or null, `date-time` | yes | When the resource was deleted, null while it lives. |
| `first_event_at` | string, `date-time` | yes | When the earliest event folded into this row happened. Every row carries it, so it answers for a resource whose history opens with something other than a create and leaves `created_at` null; where the history does open with a create the two hold the same instant. It is unscoped the way `created_at` is, so on a resource that changed projects it is the first event of the project it came from and predates the reader's ownership. It says when the resource entered the record, not what anyone owes: what a project is billed for is the lifecycle's `intervals`. |
| `last_event_at` | string, `date-time` | yes | When that event happened. |
| `last_event_type` | string | yes | The type of the newest event folded into this row. It is a `sync.create`, `sync.update`, or `sync.delete` when the newest thing that happened to the resource was a correction by the reconciliation framework rather than a report by a collector. |
| `last_payload` | object or null | yes | The payload envelope of that event, member for member as it was stored, and null for a row that holds none. |
| `platform` | string | yes | The platform the resource lives on. |
| `project_id` | string | yes | The project owning the resource now. |
| `resource_id` | string | yes | The resource itself, as its cloud names it. |
| `resource_type` | string | yes | The kind of resource. |
| `size` | object | yes | The size the resource has now, member for member as its events reported it. It is the empty object for a history that reported no size. |
| `state` | string | yes | The state the resource is in now. A deleted resource carries deleted, which the server sets itself rather than reading it off the delete event. |

### `ResourceList`

One page of current resources.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [Resource](#resource) | yes | The resources of this page, ordered by cloud, resource type, and resource id. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `ResourceStatsItem`

One group of the resource counts: the values its dimensions carry, and how many resources carry all of them.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | no | The application the counted resources are reported under, `untagged` for those that name none. The member is there exactly when `group_by` names `application`. |
| `cloud` | string | yes | The installation the counted resources live in. |
| `count` | integer, `int64` | yes | How many resources the group holds. |
| `platform` | string | no | The platform the counted resources live on. The member is there exactly when `group_by` names `platform`. |
| `project_id` | string | no | The project owning the counted resources, named the way its cloud names it. The member is there exactly when `group_by` names `project_id`. |
| `resource_type` | string | yes | The kind of resource that was counted. |
| `state` | string | no | The state the counted resources are in. The member is there exactly when `group_by` names `state`. |

### `ResourceStatsList`

The resource counts of one grouping.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [ResourceStatsItem](#resourcestatsitem) | yes | The groups, ordered by cloud, resource type, state, platform, project id, and application. It is the empty array when the grouping counts no resource at all. |

### `ResourceType`

One registered resource type and the size schema the sizes reported for it are validated against.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `platform` | string | yes | The platform the resource type belongs to. |
| `resource_type` | string | yes | The resource type within that platform. |
| `size_schema` | object | yes | The registered JSON Schema draft 2020-12 document. |
| `updated_at` | string, `date-time` | yes | When the schema was last written. |

### `ResourceTypeCost`

What the resources of one type add up to on one document.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | The sum of their line item totals. |
| `platform` | string | yes | The platform the resources live on. |
| `resource_type` | string | yes | The type of the resources. |

### `ResourceTypeList`

The registered resource types.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [ResourceType](#resourcetype) | yes | The resource types, ordered by platform and resource type. |
| `next_cursor` | string or null | yes | Where the next page starts. It is always null today: the registry holds one row per resource type, so every registration fits into one answer. The registry list stays a single page, while the query lists page with cursors. |

### `Rollup`

What a run bills under the virtual projects of one relation type.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `groups` | array of [RollupGroup](#rollupgroup) | yes | One entry per virtual project at least one billed project points at, ordered by cloud and project id. It is the empty array when no billed project points at one. |
| `relation_type` | `member_of`, `managed_by` | yes | The relation the groups follow. |

### `RollupGroup`

One meta-project or partner and what the run billed under it.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The cloud the registry holds the virtual project under, which is its platform. |
| `currency` | string | yes | The currency every member was billed in. |
| `members` | array of [RollupMember](#rollupmember) | yes | The billed projects of the group, ordered by statement key. It holds at least one entry. |
| `platform` | `meta`, `partner` | yes | The platform of the virtual project. |
| `project_id` | string | yes | The virtual project as the registry names it. |
| `total` | number | yes | The sum of the member totals. |

### `RollupMember`

One billed project of a group.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in. |
| `currency` | string | yes | The currency of `total`. |
| `project_id` | string | yes | The project as its cloud names it. |
| `total` | number | yes | What the run billed the project. |

### `Run`

One completed or finalized billing run.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `clouds` | array of string | yes | The clouds the run rated. |
| `completed_at` | string or null, `date-time` | yes | When the run completed, null where the run recorded none. |
| `corrects_run_id` | string or null, `uuid` | yes | The run a correction corrects, null for a regular run. |
| `id` | string, `uuid` | yes | The run. |
| `kind` | `regular`, `correction` | yes | `regular` for a run that bills a period, `correction` for one that bills the difference to an earlier run of the period. |
| `period_from` | string, `date-time` | yes | The inclusive start of the billed period. |
| `period_to` | string, `date-time` | yes | The exclusive end of the billed period. |
| `pricing_version` | string or null | yes | The version of the pricing model the run rated with, null where the run recorded none. |
| `started_at` | string, `date-time` | yes | When the run started. |
| `stats` | object | yes | The counters the run recorded, served as the run stored them. |
| `status` | `completed`, `finalized` | yes | `finalized` for the run the period is billed with, `completed` for a run a later one may still supersede. |

### `RunList`

The completed and finalized runs.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `items` | array of [Run](#run) | yes | The runs, ordered by period, newest first, and inside a period by start, newest first. |
| `next_cursor` | string or null | yes | Always null, because the list is not paged. |

### `Settlement`

What a run owes each partner in kickbacks, the document `tally-engine export` writes as `kickbacks.json`. For a correction run every amount is a difference to the run it corrects.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `beneficiaries` | array of [SettlementBeneficiary](#settlementbeneficiary) | yes | One entry per partner and currency, ordered by both. It is the empty array for a run that owes nobody. |
| `corrects_run_id` | string or null, `uuid` | yes | The run a correction corrects, null for a regular run. |
| `kind` | `regular`, `correction` | yes | The kind of the run. |
| `period_from` | string, `date-time` | yes | The inclusive start of the billed period. |
| `period_to` | string, `date-time` | yes | The exclusive end of the billed period. |
| `run_id` | string, `uuid` | yes | The run. |

### `SettlementBeneficiary`

What one partner is settled with in one currency.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `beneficiary` | string | yes | The partner as the registry names it. |
| `breakdown` | array of [SettlementKickback](#settlementkickback) | yes | The kickbacks the total was summed from. |
| `currency` | string | yes | The currency of every amount of the entry. |
| `kickback_total` | number | yes | What the partner is paid. |
| `projects` | integer | yes | How many projects the total came off. |

### `SettlementKickback`

One kickback a partner is settled with.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | What the partner is paid off this project. |
| `base` | number | yes | The amount the rate was applied to. |
| `cloud` | string | yes | The installation of the project the kickback came off. |
| `project_id` | string | yes | The project as its cloud names it. |
| `rate` | number | yes | The rate applied. |
| `relation_id` | string | yes | The relation the kickback was computed from. |
| `scope` | string | yes | What the kickback applies to. |

### `StateRunAmount`

A sum of base rated amounts in one currency.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `amount` | number | yes | The sum. |
| `currency` | string | yes | The currency of `amount`. |

### `Statement`

One project's statement for a regular run, the document `tally-engine export` writes as `statement-<key>.json`. The four members `base_cost`, `adjustments`, `net_cost` and `kickback_total` are there only on a statement an adjustment reached.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `adjustments` | array of [AdjustmentLine](#adjustmentline) | no | Every adjustment that reached the statement. |
| `base_cost` | number | no | What the line items and the related costs add up to before the adjustments. |
| `billing_period` | [DocumentPeriod](#documentperiod) | yes | The billing period a document bills, both ends in UTC. |
| `currency` | string | yes | The currency of every amount in the document. |
| `kickback_total` | number | no | What a partner is owed beside the net cost rather than as part of it. |
| `line_items` | array of [StatementLineItem](#statementlineitem) or null | yes | One entry per resource the project owned and application it was billed under. It is null on the statement of a project that owned nothing and carries related costs alone. |
| `net_cost` | number | no | What the base comes to after the adjustments. |
| `platform` | string | yes | The platform the project lives on. |
| `project_id` | string | yes | The project as its cloud names it. |
| `related_costs` | array of [StatementRelatedCost](#statementrelatedcost) | yes | The costs of the projects attributed to this one, one entry per attributed project. |
| `total` | number | yes | What the project pays, the net cost where there is one. |

### `StatementLineItem`

One resource as a project is billed for it under one application.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `application` | string | no | The application the line is billed under, `untagged` for a resource that names none. A document stored before its lines named one has no such member. |
| `description` | string | yes | What the resource is, as the statement prints it. |
| `periods` | array of [StatementPeriod](#statementperiod) | yes | Every usage period the project owned the resource for under this application. |
| `platform` | string | yes | The platform the resource lives on. |
| `resource_id` | string | yes | The resource as its platform names it. |
| `resource_type` | string | yes | The type of the resource. |
| `total` | number | yes | What the periods add up to. |

### `StatementPeriod`

One usage period of a resource: its state, its hours, what each dimension measured and cost, and what the state was billed at.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cost` | object | yes | What every dimension cost, keyed by dimension, and their sum under `total`. |
| `hours` | number | yes | How many hours the period lasted. |
| `state` | string | yes | The state the resource was in. |
| `state_modifier` | number | yes | The factor the state was billed at. |
| `usage` | object | yes | The quantity of every dimension, keyed by dimension. |

### `StatementRelatedCost`

One attributed project's costs on the statement of the project they are billed under.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `line_items` | array of [StatementLineItem](#statementlineitem) | yes | The line items it would carry on a statement of its own. |
| `platform` | string | yes | The platform the attributed project lives on. |
| `project_id` | string | yes | The attributed project as its cloud names it. |
| `relation_type` | string | yes | The type of the relation that attributed the project. |
| `total` | number | yes | What its line items add up to. |

### `StoredEvent`

One event as the events table holds it: what was submitted, with the resource type and the size names the server resolved, plus the instant this API stored it.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the resource lives in. |
| `event_id` | string | yes | The idempotency key the event was submitted under. |
| `event_type` | string | yes | What happened, written resource.action with an optional phase, for example compute.instance.create.end. The reconciliation framework writes the second family, `sync.create`, `sync.update`, and `sync.delete`: a correction is about no one service, so it names none. `source` is the member to branch on rather than the prefix — it is `reconciliation` for exactly those events. |
| `payload` | object or null | yes | The normalized payload envelope, member for member as it was stored. It is null for an event stored without one, which a delete event may be. The members are not constrained here: an envelope keeps the fields a provider sent beyond the ones this API names. |
| `platform` | string | yes | The platform the resource lives on. |
| `project_id` | string | yes | The project owning the resource at or after this event. |
| `received_at` | string, `date-time` | yes | When this API stored the event. |
| `resource_id` | string | yes | The resource the event is about. |
| `resource_type` | string | yes | The kind of resource the event is about. An event the server moved to another type carries the one it arrived under in `payload.provider.resource_type_as_reported`. |
| `source` | string | yes | Which pipeline produced the event, collector or reconciliation. It is what the server recorded rather than what the submitter claimed. |
| `timestamp` | string, `date-time` | yes | When the event happened. |

### `SyncRequest`

When the run happens. The member is optional, and a request that leaves it out, like one that carries no body at all, syncs at wall time.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `at` | string, `date-time` | no | Run the sync at this instant instead of at wall time: the run's `sync_runs` row starts here, and every correction the run books carries this timestamp. The deployment has to set `TALLY_REPORTING_SYNC_ALLOW_AT` for the member to be accepted. It exists for a development deployment reconciling a simulated cloud, whose clock is not the wall clock. |

### `SyncResult`

What one sync run did.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `stats` | [SyncStats](#syncstats) | yes | The tally of one sync run, which is one that finished clean. |
| `sync_run_id` | string | yes | The id of the `sync_runs` row this run wrote. It is what an operator reads the run back by, and what the synthetic event ids of the run are derived from. |

### `SyncStats`

The tally of one sync run, which is one that finished clean.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `created` | integer | yes | How many resources the run reported to the projection as new, one synthetic event each. |
| `deleted` | integer | yes | How many it reported as gone. |
| `refreshed` | integer | yes | How many it corrected only in what no platform event reports, such as the listener and pool counts of a load balancer or the name of an image, only by size members an older collector did not book that the stored size did not hold, such as the image of an instance, or only in the application, whose change no platform event announces. Such a correction is no sign of a lost event. |
| `updated` | integer | yes | How many it corrected the state, size, or owner of, where a platform event could have reported the difference. |

### `TypePrice`

What one unit of one type costs per hour.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | The type, the server model bm1.gpu for example. |
| `price_per_unit_hour` | number | yes | What one unit costs per hour, at every digit the model carries. |

### `UnattachedVolume`

One volume whose state is not the attached one and has held for at least the threshold, with what the engine rated of it since.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the volume lives in. |
| `cost_through` | string or null, `date-time` | yes | The exclusive end of what `costs` covers. It is null when not even the month the sum starts at is covered, or when no engine database is configured. |
| `costs` | array of [StateRunAmount](#staterunamount) | yes | The base rated amounts of the volume since `state_since`, one per currency and ordered by currency. It is the empty array when nothing was rated or no engine database is configured. |
| `project_id` | string | yes | The project that owns the volume. |
| `resource_id` | string | yes | The volume as its cloud names it. |
| `size_gb` | number or null | yes | The `size_gb` the volume last reported. It is null when its size carries no number under that member. |
| `state` | string | yes | The current state of the volume, available for example. |
| `state_since` | string, `date-time` | yes | The instant the current state began. |
| `unattached_seconds` | integer | yes | How long the current state has held, in whole seconds: `as_of` minus `state_since`. |
| `volume_type` | string or null | yes | The `type` the volume last reported. It is null when its size carries no string under that member. |

### `UnattachedVolumeList`

One page of unattached volumes.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant the ages of this page are measured at. |
| `items` | array of [UnattachedVolume](#unattachedvolume) | yes | The volumes of this page, ordered by cloud and resource id. |
| `min_days` | integer | yes | The threshold applied: the request's `min_days`, or the deployment's setting when the request names none. |
| `next_cursor` | string or null | yes | Where the next page starts, passed back as `cursor`. It is null on the last page. |

### `UnattachedVolumeProject`

What the unattached volumes of one project add up to.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `cloud` | string | yes | The installation the project lives in. |
| `costs` | array of [StateRunAmount](#staterunamount) | yes | The sum of their `costs`, one per currency and ordered by currency. |
| `project_id` | string | yes | The project as its cloud names it. |
| `size_gb` | number | yes | The sum of their `size_gb`. A volume without one adds nothing. |
| `volumes` | integer | yes | How many unattached volumes the project holds. |

### `UnattachedVolumeProjectList`

The unattached volumes summed per project.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `as_of` | string, `date-time` | yes | The instant the ages are measured at. |
| `items` | array of [UnattachedVolumeProject](#unattachedvolumeproject) | yes | The sums, ordered by cloud and project id. |
| `min_days` | integer | yes | The threshold applied: the request's `min_days`, or the deployment's setting when the request names none. |

### `UpdateProject`

What to change about a project. A member the request leaves out stays as it is, so at least one of them has to be present.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `metadata` | object | no | The metadata the project carries from now on. It replaces the stored object wholesale rather than being merged into it, so a request carrying it carries every member the project keeps. The stored document is bounded at 65536 bytes as the database normalizes it: a number a body spells as an exponent is stored, and answered, spelled out. A write whose document is past the bound is answered 422 and stores nothing. The member `cost_alerts` is held to the schema `internal/core/costalert/cost_alerts_schema.json` as on registration, and a member it refuses is answered 422 with one field error per violation at `body.metadata.cost_alerts.<member>`. An `anomaly_factor` on a project of platform `meta` or `partner` is refused the same way. A request without `metadata` leaves the stored member unchecked. [Cost alerts](https://b42labs.github.io/tally/reference/formats/cost-alerts) states the member. |
| `name` | string | no | What the project is called from now on. |

### `UpdateRelation`

What to change about a relation. A member the request leaves out stays as it is, so at least one of them has to be present.

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `metadata` | object | no | The metadata the relation carries from now on. It replaces the stored object wholesale rather than being merged into it, so a request carrying it carries every member the relation keeps. The `pricing_adjustments` of a relation are fixed for its lifetime. A document whose member differs from the stored one, by being added, dropped, reordered or changed in any value, is answered 409. To change the other members, send the member back exactly as the relation answers it; to change the adjustments, close the relation and create a successor. The stored document is bounded at 65536 bytes as the database normalizes it: a number a body spells as an exponent is stored, and answered, spelled out. A write whose document is past the bound is answered 422 and stores nothing. |
| `valid_to` | string, `date-time` | no | When the relation stops being valid. It has to be after `valid_from`. The member is not nullable: an open relation is closed here and a closed one gets its close instant corrected, while reopening a closed relation is not supported. |

### `Uuid`

A string, format `uuid`, matching `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`.
<!-- refdoc:end schemas -->
