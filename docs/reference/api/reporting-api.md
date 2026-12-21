---
title: Reporting API endpoints
description: Every route of the Reporting API with its parameters, bodies, responses, credential and error format, rendered from the OpenAPI document.
quadrant: reference
audience: integrator
---

# Reporting API endpoints

The Reporting API is specified by
[`api/reporting/openapi.yaml`](https://github.com/B42Labs/tally/blob/main/api/reporting/openapi.yaml).
`make generate` produces the server's routing and its models from that
document, and the service validates every request against it before a handler
sees it. The tables and sections below are rendered from the same document.

The document is OpenAPI 3.0.3 and carries no `servers` block, so a client sets
the base URL of the deployment it talks to.

## Conventions

The four conventions below are fixed by section 7 of
[`roadmap/00-conventions.md`](https://github.com/B42Labs/tally/blob/main/roadmap/00-conventions.md).
Each paragraph states what the document declares for one of them.

Every timestamp the document declares is a `string` with `format: date-time`,
in a query parameter as in a body. Section 7 asks for ISO 8601 in UTC, in and
out.

Seven lists page: `GET /api/v1/events`, `GET /api/v1/resources`,
`GET /api/v1/projects`, `GET /api/v1/rejected-events`,
`GET /api/v1/runs/{run_id}/costs`, `GET /api/v1/runs/{run_id}/rated-records`
and `GET /api/v1/runs/{run_id}/deltas`. Each takes `limit`, whose bounds and
default stand on the row of the operation below, and `cursor`, an opaque
string a caller passes back as it received it. A page is answered as
`{"items": [...], "next_cursor": ...}`, where `next_cursor` is a string or
null and null is the last page. Three lists answer those two members and take
neither parameter, and their `next_cursor` is always null:
`GET /api/v1/resource-types`, `GET /api/v1/billing-periods` and
`GET /api/v1/runs`.

Every response of every operation declares the header `X-Request-ID`. The
server adopts the id a caller sends and generates one otherwise. The Headers
column of an operation lists what a status carries beyond it.

Every error status of every operation references one shared response, which
carries a problem document as `application/problem+json`.

## Authentication

<!-- refdoc:begin security -->
| Scheme | Type | Description |
| --- | --- | --- |
| `apiToken` | `http bearer` | An API token passed as `Authorization: Bearer <token>`. Each operation names the role it needs; a token below it is answered 403. |
| `ingestToken` | `http bearer` | An ingest credential, issued per (platform, cloud) and passed as `Authorization: Bearer <token>`. It may report events for that pair alone, and ask for the refresh of one project of that cloud. |
| `internalToken` | `http bearer` | The shared secret the other Tally components call the internal routes with, passed as `Authorization: Bearer <token>`. It is not issued to public callers. |
<!-- refdoc:end security -->

Each operation below names the scheme it takes. `GET /healthz`, `GET /readyz`
and `GET /metrics` take none. A token is issued under one scheme and refused by
the operations of the other two.

An API token carries a role and a project scope. A request above the token's
role, and a request for a project outside its scope, are both answered 403. An
operation that needs more than the lowest role says so in its description.

## Errors

Every error is one RFC 9457 problem document. It always carries `type`,
`title` and `status`; it carries `detail` where there is more to say, and
`errors`, a list of `loc` and `msg` pairs, when a request failed validation.
The members are listed under
[`Problem`](/reference/api/reporting-api-schemas#problem).

A client branches on `type`. The values are the constants of
[`internal/reporting/httpapi/problem`](https://github.com/B42Labs/tally/blob/main/internal/reporting/httpapi/problem/problem.go).

<!-- refdoc:begin problem-types -->
| Name | Value | Meaning |
| --- | --- | --- |
| `TypeValidation` | `urn:tally:error:validation` | TypeValidation marks a request the OpenAPI contract rejects. |
| `TypeUnauthorized` | `urn:tally:error:unauthorized` | TypeUnauthorized marks a request that carries no usable credential. |
| `TypeForbidden` | `urn:tally:error:forbidden` | TypeForbidden marks an authenticated caller that may not do this. |
| `TypeNotFound` | `urn:tally:error:not_found` | TypeNotFound marks a path or resource that does not exist. |
| `TypeMethodNotAllowed` | `urn:tally:error:method_not_allowed` | TypeMethodNotAllowed marks a known path addressed with the wrong method. |
| `TypeConflict` | `urn:tally:error:conflict` | TypeConflict marks a write that collides with existing state, such as a project whose (cloud, external_id) is already registered or a relation triple that is already active. |
| `TypePayloadTooLarge` | `urn:tally:error:payload_too_large` | TypePayloadTooLarge marks a request that carries more than the endpoint takes at once, such as an event batch above the item limit. |
| `TypeHistoryTooLong` | `urn:tally:error:history_too_long` | TypeHistoryTooLong marks a resource or project whose stored history is longer than the unpaginated per-resource reads answer at once. |
| `TypeResultTooLarge` | `urn:tally:error:result_too_large` | TypeResultTooLarge marks a query whose answer would be larger than this API serves unpaginated, such as an event grouping over too wide a window. |
| `TypeNotImplemented` | `urn:tally:error:not_implemented` | TypeNotImplemented marks a parameter or a capability a later phase delivers, such as counting resources at a historic instant. |
| `TypeRelationCycle` | `urn:tally:error:relation_cycle` | TypeRelationCycle marks a relation creation that would close a cycle over the relation types that attribute cost. |
| `TypeRollupRefused` | `urn:tally:error:rollup_refused` | TypeRollupRefused marks a rollup the registry relates the projects of a run for in a way no sum covers, such as one group over two currencies. |
| `TypeInternal` | `urn:tally:error:internal` | TypeInternal marks a failure the caller cannot do anything about. |
| `TypeUnavailable` | `urn:tally:error:unavailable` | TypeUnavailable marks a dependency the service needs and cannot reach. |
<!-- refdoc:end problem-types -->

## Operations

One section per operation, in the order the router matches the paths. A
section names the credential the operation takes, the parameters it reads off
the request, the body it accepts and every status it answers with.

<!-- refdoc:begin operations -->
### `GET /readyz`

Readiness probe

Reports whether the service can serve traffic. It fails while the database is unreachable, which takes the pod out of rotation without restarting it.

No credential.

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The service is ready to serve traffic. | `text/plain` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |
| `503` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /metrics`

Service metrics

Serves the instruments of this service in the Prometheus exposition format: the nine `tally_` series over the ingest, projection, and reconciliation paths, together with the Go runtime and process collectors.

The route carries no credential, which is what roadmap/00-conventions.md section 7 asks of every service, and the Gateway publishes `/api/v1` alone, so it stays reachable from inside the cluster only. A deployment whose configuration turns the instrumentation off is answered 404 here.

No credential.

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The current values of this service's instruments. | `text/plain` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /internal/projection/rebuild`

Rebuild the projection

Replays the event history of every resource the filter selects into the projection and answers once it is done. It is the operational guarantee behind the derived rows: whatever a projection row holds, the history it comes from can produce it again.

Security: `internalToken`

The request body is `application/json`, a [RebuildRequest](/reference/api/reporting-api-schemas#rebuildrequest).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The rebuild finished. | [RebuildResult](/reference/api/reporting-api-schemas#rebuildresult) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `413` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /healthz`

Liveness probe

Reports whether the process should keep running. It fails only after the service has been unhealthy for longer than the configured threshold, so that a transient database outage restarts nothing.

No credential.

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The service is alive. | `text/plain` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |
| `503` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/stats/resources`

Count the current resources per group

Returns the projection counted along the dimensions `group_by` names, one item per combination of values that carries at least one resource. A combination no resource carries is left out rather than served as a zero. The order is `(cloud, resource_type, state, platform, project_id, application)` ascending, where a dimension outside the grouping compares as the empty string.

The answer is never paginated: one item stands for however many resources the group holds, so the answer grows with the number of combinations the fleet shows rather than with the fleet. Four of the six dimensions carry a handful of values each; `project_id` carries one per tenant and `application` whatever names the tenants chose, so a fleet showing more combinations than one answer holds is refused 422 (`urn:tally:error:result_too_large`) rather than served truncated. The counts are taken along the five dimensions other than `application` whatever `group_by` names, and along all six when it names `application`. Of the coarser groupings, only one that leaves `application` out therefore lowers the number of combinations; a narrower `status` always does.

Naming `application` counts the table rather than an index, so such a request costs more the larger the fleet is.

A project token counts the resources whose (cloud, project_id) pair one of its projects names, which is the pair the resource list narrows its rows by.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `group_by` | `query` | yes | array of `cloud`, `resource_type`, `state`, `platform`, `project_id`, `application` | Which dimensions the counts are grouped by, as a comma-separated list. The parameter is given once: a request that repeats it, such as `group_by=cloud&group_by=resource_type`, is answered 400. `cloud` and `resource_type` have to be among them, because they are what an item is read by; a grouping that leaves either out is answered 400. The rule spans the members of one list, which this schema cannot express, so the handler is what enforces it. |
| `status` | `query` | no | `active`, `deleted`, `all`, default `active` | Which part of the fleet to count. `active` counts the rows whose state is not deleted, `deleted` counts those alone, and `all` counts both. |
| `at` | `query` | no | string, `date-time` | The instant the counts describe. Leaving it out asks for the current counts, which is what the projection holds. Any value at all is answered 501 (`urn:tally:error:not_implemented`): counting a past instant means replaying the histories, and the Phase 3 usage records are what answer that. A value meaning "now" cannot be told from a historic one, because the two differ by however long the request took, so omitting the parameter rather than sending a timestamp is how the current counts are asked for. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The counts, one item per group. | [ResourceStatsList](/reference/api/reporting-api-schemas#resourcestatslist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |
| `501` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/stats/events`

Count the stored events per time bucket

Returns the stored events of the window counted per time bucket and per combination of the dimensions `group_by` names. `from` and `to` select the half-open window `[from, to)` on the event timestamp: an event at exactly `from` is counted, one at exactly `to` is not, and a `from` at or past `to` holds nothing. The buckets are aligned on UTC hours and days rather than on `from`, so the first one can start before the window; every bucket counts the events inside the window alone.

The order is `(bucket, cloud, event_type, source)` ascending, and a bucket no event falls into is left out rather than served as a zero. The answer is never paginated: a request that groups into more rows than one answer carries is refused 422 (`urn:tally:error:result_too_large`) rather than answered with a truncated count. The bound counts the finest grouping there is, which is what the read returns, so a narrower window or a coarser interval is what gets such a request through; leaving `source` out of `group_by` does not lower it.

A second bound is read on the window itself, `to - from`, and it is decided before anything is counted: the aggregate behind the count walks every event of the window before its row limit discards anything, so what a request costs is set by the events the window holds rather than by the buckets it names. A window wider than a year and a month is refused 422 whatever the interval, rather than aggregated across the archive and then thrown away.

The counts are event-scoped the way the event list is: a project token counts every event whose `project_id` names one of its projects, including the events a resource carried before it was transferred away.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `group_by` | `query` | yes | array of `cloud`, `event_type`, `source` | Which dimensions the counts are grouped by, as a comma-separated list. The parameter is given once: a request that repeats it, such as `group_by=cloud&group_by=event_type`, is answered 400. `cloud` and `event_type` have to be among them, because they are what an item is read by; a grouping that leaves either out is answered 400. The rule spans the members of one list, which this schema cannot express, so the handler is what enforces it. |
| `from` | `query` | yes | string, `date-time` | Count only the events at or after this instant, the inclusive bound of the window. |
| `to` | `query` | yes | string, `date-time` | Count only the events before this instant, the exclusive bound of the window. |
| `interval` | `query` | yes | `1h`, `1d` | How wide one bucket is. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The counts, one item per bucket and group. | [EventStatsList](/reference/api/reporting-api-schemas#eventstatslist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs`

List the completed and finalized runs

Serves the billing runs whose status is `completed` or `finalized`, ordered by period, newest first, and inside a period by start, newest first. A superseded, a failed and a running run are not listed: they hold nothing a caller can bill from. `status` is what tells a finalized run from one a later run may still supersede.

A period holds one regular run and its corrections, so the list is not paged: it answers `items` and a `next_cursor` that is always null.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `period_from` | `query` | no | string, `date-time` | Serve only the runs of the billing period that starts at this instant. A period without runs is answered the empty list. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The runs. | [RunList](/reference/api/reporting-api-schemas#runlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/resources`

List the current resources

Returns the projection rows, one per resource, narrowed by whichever filters the request carries. The order is `(cloud, resource_type, resource_id)` ascending.

One call answers one page. `items` carries the rows, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. The cursor holds a position and nothing else, so presenting it together with other filters is well defined: the filters of that call apply from that position onwards.

A deleted resource keeps its row, with `state` deleted and `deleted_at` set. Rows are never removed, so a resource that is gone stays readable here and through its history.

A project token reads the rows whose (cloud, project_id) pair one of its projects names. The pair is what decides, so a project id another cloud uses for something else stays out of the answer.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the resources of this cloud. |
| `platform` | `query` | no | string | Serve only the resources of this platform. |
| `project_id` | `query` | no | string | Serve only the resources of this project, named the way its cloud names it. A token asking for a project outside its scope is answered 403. |
| `resource_type` | `query` | no | string | Serve only the resources of this type. |
| `state` | `query` | no | string | Serve only the resources whose current state is exactly this, shutoff for example. |
| `status` | `query` | no | `active`, `deleted`, `all`, default `active` | Which part of the fleet to serve. `active` serves the rows whose state is not deleted, `deleted` serves those alone, and `all` serves both. `state` and `status` are independent filters, so a contradictory pair such as `state=active&status=deleted` yields the empty page. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many resources one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of current resources. | [ResourceList](/reference/api/reporting-api-schemas#resourcelist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/resource-types`

List the registered resource types

Returns every registered (platform, resource_type) pair together with the size schema its events are checked against.

Security: `apiToken`

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The registered resource types. | [ResourceTypeList](/reference/api/reporting-api-schemas#resourcetypelist) | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/unattached-volumes/projects`

Sum the volumes that stay unattached per project

Serves what the volumes of `listUnattachedVolumes` add up to, one item per cloud and project: how many there are, their summed `size_gb`, and their costs per currency. A volume without a `size_gb` adds nothing to the size. The order is `(cloud, project_id)` ascending.

The answer is not paginated, and it sums at most 10,000 volumes. A request that more volumes match is answered 422 (`urn:tally:error:result_too_large`) rather than with a short sum, and naming a cloud or a project is what narrows it.

The answer carries rated cost, which has no project-scoped view, so this operation takes a `read_all` token and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Sum only the volumes of this cloud. |
| `project_id` | `query` | no | string | Sum only the volumes of this project, named the way its cloud names it. |
| `min_days` | `query` | no | integer, 0 to 3650 | How many days the state of a volume has held at least. Leaving it out applies the deployment's `TALLY_REPORTING_UNATTACHED_VOLUME_DAYS`, and the answer names the value applied either way. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The sums, one item per project. | [UnattachedVolumeProjectList](/reference/api/reporting-api-schemas#unattachedvolumeprojectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/unattached-volumes`

List the volumes that stay unattached

Serves the OpenStack volumes whose state is neither `in-use` nor deleted and has held since `as_of` minus `min_days` days or earlier, one item per volume. `state_since` is the instant the current state began, so a change between two unattached states, `available` to `error` for example, starts the count again. A volume whose `state_since` is not known yet, which is a row the background pass of `tally-reporting` has not reached since an upgrade, is left out until it is. The order is `(cloud, resource_id)` ascending.

One call answers one page. `items` carries the volumes, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk.

`costs` holds the base rated amounts of the volume since `state_since`, one per currency, before the discounts and kickbacks a statement applies, and `cost_through` is the instant they reach. The months are read from the engine's completed or finalized regular runs and, for a month without one, from the newest cost snapshot of that month: last month's closing snapshot or the running month's latest. The sum starts at the month of `state_since`, or at the first month the engine rated, by a run or a cost snapshot, when that is later, and the first month with neither a run nor a snapshot ends the sum. A billing period the engine recorded and no pricing model priced has no run, so it moves no start. A deployment without `TALLY_REPORTING_ENGINE_DB_URL` answers every volume with `costs: []` and `cost_through: null`.

The answer carries rated cost, which has no project-scoped view, so this operation takes a `read_all` token and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the volumes of this cloud. |
| `project_id` | `query` | no | string | Serve only the volumes of this project, named the way its cloud names it. |
| `min_days` | `query` | no | integer, 0 to 3650 | How many days the state of a volume has held at least. Leaving it out applies the deployment's `TALLY_REPORTING_UNATTACHED_VOLUME_DAYS`, and the answer names the value applied either way. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of unattached volumes. | [UnattachedVolumeList](/reference/api/reporting-api-schemas#unattachedvolumelist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/network-usage/traffic`

Report what the instances sent per day and what was billed

Serves what the OpenStack instances of one cloud, or of one project of it, sent on each measured day, oldest first, beside what the engine billed for their egress. The days are the last `days` days that end with the newest day the cloud is measured for, or with the UTC day before the request when none is. A day that is not measured, or on which the cloud or the project had no instance, has no item, so a gap stays visible. An instance the metrics store held no value for is counted in `unmeasured_instances` and adds nothing to `sent_bytes`.

`billed_months` has one item for every finished billing period that overlaps those days. It sums the `egress_gb` of the instances over the newest completed or finalized regular run of the period, and a correction run adds nothing. A period is summed whole, also where it begins before the first day or ends after the last. `egress_gb` is the name every shipped counter source uses, and a deployment that bills traffic under another name has no billed months.

The two figures differ, and neither checks the other. `sent_bytes` is sampled every five minutes from the metrics store and counts bytes. `egress_gb` is the increase of a counter over each usage interval, in the unit of the deployment's counter source, before any correction.

A deployment without `TALLY_REPORTING_VM_URL` answers `days: []`, and one without `TALLY_REPORTING_ENGINE_DB_URL` answers `billed_months: []`. A cloud or project nothing is known of is answered with two empty arrays. The operation takes a `read_all` token, as the other reports do, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | yes | string | The cloud the instances live in. |
| `project_id` | `query` | no | string | Read only the instances of this project, named the way its cloud names it. Leaving it out reads the whole cloud. |
| `days` | `query` | no | integer, 1 to 400, default `30` | How many days the answer reaches back. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The measured days and the billed periods. | [NetworkTraffic](/reference/api/reporting-api-schemas#networktraffic) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/network-usage/projects`

Sum the floating IPs and routers per project and cloud

Serves what the resources of `listNetworkUsage` add up to. `items` has one entry per cloud and project that holds a floating IP or a router, or had an instance on the cloud's newest measured day. It counts each kind by finding, every finding included, and carries what the project's instances sent on that day. `clouds` has one entry per cloud, which adds up the cloud's entries in `items` and names the instant of its newest network listing and its newest measured day. Both are ordered by cloud, then project id, ascending, and the window and the rules are those of `listNetworkUsage`.

Without `project_id`, `clouds` lists every cloud that is observed or measured, one without a resource with zeros. With `project_id`, it lists exactly the clouds in which that project has an entry, summed over the project alone. A cloud or project nothing is known of is answered with two empty arrays.

The answer is not paginated. The database adds the resources up, so its size grows with the number of projects and not with the number of resources.

A deployment without `TALLY_REPORTING_VM_URL` counts every bound resource older than `min_days` as `unmeasured` and answers `sent_bytes` and `last_day` with null. The operation takes a `read_all` token, as the other reports do, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Sum only the resources of this cloud. |
| `project_id` | `query` | no | string | Sum only the resources of this project, named the way its cloud names it. |
| `min_days` | `query` | no | integer, 1 to 3650 | How many days a floating IP or router has to be unbound, or bound without traffic, to be idle, and how many days the window of a cloud holds. Leaving it out applies the deployment's `TALLY_REPORTING_NETWORK_IDLE_DAYS`, and the answer names the value applied either way. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The sums, one item per project and one per cloud. | [NetworkUsageProjectList](/reference/api/reporting-api-schemas#networkusageprojectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/network-usage`

List the idle floating IPs and routers

Serves the floating IPs and routers of the OpenStack clouds that set `observe_network`, as the newest network listing of the sync named them, one item per resource. The order is `(cloud, kind, resource_id)` ascending.

Nothing a deployment reads measures the traffic of a floating IP or a router, so a resource is judged by the instances behind it: the one on the port of a floating IP, and every one with a port on a network a router is connected to. The window of a cloud is the `min_days` days that end with the newest day its instances are measured for, however old that day is, or with the UTC day before `as_of` when none is. A window day counts as measured only when it is not before the UTC day of `as_of` minus `min_days` days, so a window counts fewer days the longer the measurement stays away.

The first rule that holds names the finding. A resource whose current binding began later than `as_of` minus `min_days` days is `used`. A floating IP without a port and a router without an interface are `unbound`. A bound resource is `used` when one of its instances reached `TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS` in its busiest hour on a window day since the binding began. It is `unmeasured` when its traffic is not fully known: fewer than half of the window's days count as measured, a port behind it belongs to no instance, such as the address of a load balancer, or an instance behind it was active on a window day without a busiest hour of network traffic. Every other bound resource is `silent`, a router with nothing behind it included. The sync records the newest active day of the instances it lists, so a day measured after the last sync reaches the finding with the next one.

One call answers one page. `items` carries the resources, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk.

A deployment without `TALLY_REPORTING_VM_URL` measures nothing: it still serves `unbound`, and every bound resource older than `min_days` is `unmeasured`. The operation takes a `read_all` token, as the other reports do, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the resources of this cloud. |
| `project_id` | `query` | no | string | Serve only the resources of this project, named the way its cloud names it. |
| `kind` | `query` | no | `floating_ip`, `router` | Serve only the resources of this kind. |
| `finding` | `query` | no | `unbound`, `silent`, `unmeasured`, `used` | Serve only the resources with this finding. Leaving it out serves the unbound and the silent ones. |
| `min_days` | `query` | no | integer, 1 to 3650 | How many days a floating IP or router has to be unbound, or bound without traffic, to be idle, and how many days the window of a cloud holds. Leaving it out applies the deployment's `TALLY_REPORTING_NETWORK_IDLE_DAYS`, and the answer names the value applied either way. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of floating IPs and routers. | [NetworkUsageList](/reference/api/reporting-api-schemas#networkusagelist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-usage/trend`

Report what one project reserved and used per day

Serves what the OpenStack instances of one project reserved and used on each measured day, oldest first. The days are the last `days` days that end with the newest day the cloud is measured for. A day that is not measured, or on which the project had no instance, has no item, so a gap stays visible. A project nothing is known of is answered with `items: []`.

Every value is a mean over the 24 hours of the day, summed over the instances. An instance whose CPU or memory the metrics store held too few samples of is counted in `unmeasured_instances`: its reserved capacity is in the sums and its used capacity is incomplete.

A deployment without `TALLY_REPORTING_VM_URL` answers 404. The operation takes a `read_all` token, as the two beside it do, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | yes | string | The cloud the project lives in. |
| `project_id` | `query` | yes | string | The project, named the way its cloud names it. |
| `days` | `query` | no | integer, 1 to 400, default `30` | How many days the answer reaches back. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The measured days of the project. | [InstanceUsageTrend](/reference/api/reporting-api-schemas#instanceusagetrend) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-usage/projects`

Sum the idle and the oversized instances per project

Serves what the instances of `listInstanceUsage` add up to, one item per cloud and project: how many are idle and how many oversized, their summed vCPUs and memory, their costs per currency, and how many could not be judged. A project without any of the three has no item. The order is `(cloud, project_id)` ascending.

The answer is not paginated, and it sums at most 10,000 instances, the unmeasured ones included. A request that more instances match is answered 422 (`urn:tally:error:result_too_large`) rather than with a short sum, and naming a cloud or a project is what narrows it.

A deployment without `TALLY_REPORTING_VM_URL` answers 404. The answer carries rated cost, which has no project-scoped view, so this operation takes a `read_all` token and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Sum only the instances of this cloud. |
| `project_id` | `query` | no | string | Sum only the instances this project owns today, named the way its cloud names it. |
| `days` | `query` | no | integer, 1 to 90 | How many full UTC days an instance is judged over. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and the answer names the value applied either way. |
| `idle_cpu_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its vCPUs an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT`. |
| `idle_network_bps` | `query` | no | number, `double`, at least 0 | The network traffic, in bytes per second in and out together, an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS`. |
| `idle_disk_bps` | `query` | no | number, `double`, at least 0 | The disk traffic, in bytes per second read and written together, an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_DISK_BPS`. |
| `oversized_cpu_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its vCPUs an instance that is not idle has to stay below in its busiest hour to be oversized. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_OVERSIZED_CPU_PERCENT`. |
| `oversized_memory_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its memory an instance that is not idle has to stay below in its busiest hour to be oversized. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_OVERSIZED_MEMORY_PERCENT`. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The sums, one item per project. | [InstanceUsageProjectList](/reference/api/reporting-api-schemas#instanceusageprojectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-usage`

List the idle and the oversized instances

Serves the OpenStack instances that reserve more than they use, one item per instance. The order is `(cloud, resource_id)` ascending.

An instance is judged over a window: the last `days` full UTC days that end with the newest day its cloud is measured for. It is judged only when it is `active` or `shutoff` today and was in one of the two states for the whole of every measured day of the window. A cloud with fewer than half of those days measured has no item.

`idle` is an instance that was shut off over the whole window, or whose busiest hour of CPU, network and disk stayed below the three idle thresholds. `oversized` is an instance that is not idle and whose busiest hour of CPU and of memory stayed below the two oversized thresholds. `unmeasured` is an instance that might be either and that the metrics store holds too few samples of. An instance has one finding at most, and a value equal to a threshold is not below it. Every share in the answer is of the size the instance has today. A day before the instance was enlarged is held to the size it had then, so one that was full before has no finding.

One call answers one page. `items` carries the instances, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. `thresholds` names the values the page was judged by.

`costs` holds the base rated amounts of the instance within its window, one per currency, before the discounts and kickbacks a statement applies, and `cost_through` is the instant they reach. The months are read from the engine's completed or finalized regular runs and, for a month without one, from the newest cost snapshot of that month. A rated interval the window cuts counts by the share of it that lies inside. A deployment without `TALLY_REPORTING_ENGINE_DB_URL` answers every instance with `costs: []` and `cost_through: null`.

A deployment without `TALLY_REPORTING_VM_URL` measures nothing and answers 404. The answer carries rated cost, which has no project-scoped view, so this operation takes a `read_all` token and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the instances of this cloud. |
| `project_id` | `query` | no | string | Serve only the instances this project owns today, named the way its cloud names it. |
| `finding` | `query` | no | `idle`, `oversized`, `unmeasured` | Serve only the instances with this finding. Leaving it out serves the idle and the oversized ones. |
| `days` | `query` | no | integer, 1 to 90 | How many full UTC days an instance is judged over. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and the answer names the value applied either way. |
| `idle_cpu_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its vCPUs an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT`. |
| `idle_network_bps` | `query` | no | number, `double`, at least 0 | The network traffic, in bytes per second in and out together, an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS`. |
| `idle_disk_bps` | `query` | no | number, `double`, at least 0 | The disk traffic, in bytes per second read and written together, an instance has to stay below in its busiest hour to be idle. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_IDLE_DISK_BPS`. |
| `oversized_cpu_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its vCPUs an instance that is not idle has to stay below in its busiest hour to be oversized. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_OVERSIZED_CPU_PERCENT`. |
| `oversized_memory_percent` | `query` | no | number, `double`, 0 to 100 | The percentage of its memory an instance that is not idle has to stay below in its busiest hour to be oversized. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_OVERSIZED_MEMORY_PERCENT`. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of instances. | [InstanceUsageList](/reference/api/reporting-api-schemas#instanceusagelist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-load/projects`

Count the instances at the limit per project

Serves how many instances of `listInstanceLoad` each cloud and project has, each instance counted once: under `both` when its CPU and its memory are both above `min_seconds`, and otherwise under `cpu` or `memory`. A project without an instance at the limit has no item. The order is `(cloud, project_id)` ascending.

The answer is not paginated, and it sums at most 10,000 instances. A request that more instances match is answered 422 (`urn:tally:error:result_too_large`) rather than with a short sum, and naming a cloud or a project is what narrows it.

The thresholds are those of the deployment, and a day measured under other thresholds is not counted, as `listInstanceLoad` explains. A deployment without `TALLY_REPORTING_VM_URL` answers 404. The operation takes a `read_all` token, as the list does, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Count only the instances of this cloud. |
| `project_id` | `query` | no | string | Count only the instances this project owns today, named the way its cloud names it. |
| `days` | `query` | no | integer, 1 to 90 | How many full UTC days an instance is judged over. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and the answer names the value applied either way. |
| `min_seconds` | `query` | no | integer, `int64`, 0 to 7776000 | How long, in seconds, the time above one of the two load thresholds has to add up to over the counted days of the window for an instance to be at the limit. A time equal to it is not longer. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_LOAD_MIN_S`, and the answer names the value applied either way. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The counts, one item per project. | [InstanceLoadProjectList](/reference/api/reporting-api-schemas#instanceloadprojectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-load/io`

Rank the instances of one project by disk or network I/O

Serves the OpenStack instances of one project ranked by the mean disk rate (`by=disk`) or the mean network rate (`by=network`) over the window, highest first and then by `resource_id`. The window is the last `days` full UTC days that end with the newest day the cloud is measured for.

A mean is over the measured days of the window that hold a value, whatever thresholds a day was measured under, and the busiest hour of the window stands beside it. An instance without a day that holds the mean the ranking is ordered by has no item, and a project nothing is known of is answered with `items: []`. The answer has no cursor: it carries the first `limit` instances of the ranking.

A deployment without `TALLY_REPORTING_VM_URL` answers 404. The operation takes a `read_all` token, as the list does, and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | yes | string | The cloud the project lives in. |
| `project_id` | `query` | yes | string | The project, named the way its cloud names it. |
| `by` | `query` | no | `disk`, `network`, default `disk` | The rate the instances are ranked by. |
| `days` | `query` | no | integer, 1 to 90 | How many full UTC days an instance is judged over. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and the answer names the value applied either way. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many instances the answer carries at most. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The first instances of the ranking. | [InstanceLoadIOList](/reference/api/reporting-api-schemas#instanceloadiolist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/reports/instance-load`

List the instances that run at the limit of their size

Serves the OpenStack instances whose CPU or memory stayed above a share of their size for longer than `min_seconds` within the window, one item per instance. The order is `(cloud, resource_id)` ascending.

The window of a cloud is the last `days` full UTC days that end with the newest day the cloud is measured for. Every instance that is not deleted is a candidate, in any state. A five-minute step of a day is above when the CPU or the memory of the instance was greater than the threshold times the smallest size the instance had on that day, divided by 100. The seconds above of a day are the steps above times 300, at most the seconds the instance was active that day. An instance is at the limit when `cpu_seconds_above` or `memory_seconds_above`, the sums over the counted days, is greater than `min_seconds`. A value equal to a threshold is not above it, and a time equal to `min_seconds` is not longer than it.

The two thresholds are those of the deployment, `TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT` and `TALLY_REPORTING_INSTANCE_LOAD_MEMORY_PERCENT`, and are counted when a day is measured. A counted day is a measured day of the window that was measured under the thresholds the deployment has now. A day measured under other thresholds, or before the deployment counted them, adds nothing and is not in `counted_days` until `tally-reporting-admin measure-instance-usage` measures it again. A cloud without a counted day has no item.

One call answers one page. `items` carries the instances, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. The answer names the `days`, the `min_seconds` and the `thresholds` applied.

A deployment without `TALLY_REPORTING_VM_URL` measures nothing and answers 404. The answer names the projects of every cloud, so this operation takes a `read_all` token and a project token is answered 403.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the instances of this cloud. |
| `project_id` | `query` | no | string | Serve only the instances this project owns today, named the way its cloud names it. |
| `days` | `query` | no | integer, 1 to 90 | How many full UTC days an instance is judged over. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_USAGE_DAYS`, and the answer names the value applied either way. |
| `min_seconds` | `query` | no | integer, `int64`, 0 to 7776000 | How long, in seconds, the time above one of the two load thresholds has to add up to over the counted days of the window for an instance to be at the limit. A time equal to it is not longer. Leaving it out applies the deployment's `TALLY_REPORTING_INSTANCE_LOAD_MIN_S`, and the answer names the value applied either way. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of instances. | [InstanceLoadList](/reference/api/reporting-api-schemas#instanceloadlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/rejected-events`

List the dead-lettered events

Returns every ingest item this API refused server-side, with the reason it was refused and the raw body as it was submitted. The order is `(received_at, id)` ascending. `from` and `to` select the half-open window `[from, to)` on `received_at`, which is when the item was refused rather than when its event claims to have happened: an item received at exactly `from` is served, one received at exactly `to` is not.

One call answers one page. `items` carries the items, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. The cursor holds a position and nothing else, so presenting it together with other filters is well defined: the filters of that call apply from that position onwards.

The operation takes `read_all`: a `project` token is answered 403. No project scope applies, because the raw JSON of a refused item carries no reliable project attribution, so a token that reads this list reads what every collector submitted.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `from` | `query` | no | string, `date-time` | Serve only the items refused at or after this instant, the inclusive bound of the window. |
| `to` | `query` | no | string, `date-time` | Serve only the items refused before this instant, the exclusive bound of the window. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of dead-lettered events. | [DeadLetterList](/reference/api/reporting-api-schemas#deadletterlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects`

List the registered projects

Returns the registered projects, narrowed by whichever filters the request carries. The order is `(cloud, external_id)` ascending.

One call answers one page. `items` carries the projects, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. The cursor holds a position and nothing else, so presenting it together with other filters is well defined: the filters of that call apply from that position onwards.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `platform` | `query` | no | string | Serve only the projects of this platform. |
| `cloud` | `query` | no | string | Serve only the projects of this cloud. |
| `external_id` | `query` | no | string | Serve only the projects their cloud names this way. It is not a key on its own, so two clouds using the same external id are both served unless `cloud` narrows the answer. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many projects one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of registered projects. | [ProjectList](/reference/api/reporting-api-schemas#projectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/projects`

Register a project

Registers one project. The registry is keyed by `(cloud, external_id)`: a pair it already holds is answered 409 rather than replaced, so a repeated registration never overwrites what an operator entered before.

A registration whose `platform` is `meta` or `partner` has to carry that same literal as its `cloud`, and no other platform may carry `meta` or `partner` as its `cloud`. A registration breaking that rule is answered 422 without being written.

The `id` the answer carries is how the other operations address the project. An external id alone does not, because two clouds may name different projects the same way.

Security: `apiToken`

The request body is `application/json`, a [CreateProject](/reference/api/reporting-api-schemas#createproject).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `201` | The project as it is now registered. | [Project](/reference/api/reporting-api-schemas#project) | `Location` |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `409` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/project-refreshes`

Refresh one project from its platform

Reads one project of a cloud from the platform's identity service and registers it, or brings its registry row in line with what the platform reports: the platform's name replaces the stored one, and the platform's facts replace their metadata member while every other member stays. The request names the project and nothing else about it; what is stored is read from the platform, never taken from the request. A row that already reads as observed is left alone and answered `unchanged`.

The answer is 404 for a cloud the clouds file does not name, for one whose entry does not set `register_projects`, and for an id the cloud does not hold as a project. An ingest credential may ask for a project of its own cloud alone, and is answered 403 for any other.

Security: `ingestToken`

The request body is `application/json`, a [ProjectRefreshRequest](/reference/api/reporting-api-schemas#projectrefreshrequest).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The project was read and its registry row is current. | [ProjectRefreshResult](/reference/api/reporting-api-schemas#projectrefreshresult) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/pricing/rates`

Read the rates of the pricing model

Serves the rates of the pricing model that rates one billing period: per platform and resource type, the price of every dimension and the state and type modifiers. Platforms are ordered by name, resource types by name inside a platform, dimensions in the order the model lists them, and modifiers by name. `platform` and `resource_type` narrow the answer by equality, and a filter nothing matches is answered `resource_types: []`.

A billing period is a UTC calendar month. `at`, or the server clock when the request leaves it out, is resolved to the month it falls in, in UTC, and the version whose `valid_from` is at or before the start of that month rates it, so a version valid from an instant inside a month prices the month after. A month no stored version prices is answered 404 with the detail `no pricing model is valid for this period`.

Any API token reads this operation: it takes the `project` role, because a price list has no project to scope it by, and every token reads every platform the model prices. The model is read from the engine database, through a role that may only select. A deployment that does not set `TALLY_REPORTING_ENGINE_DB_URL` answers 404 with the detail `this deployment serves no pricing model`, and an engine database below engine migration 8 is answered 500.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `at` | `query` | no | string, `date-time` | An instant of the billing month whose rates to serve. Leaving it out serves the month the server clock is in. |
| `platform` | `query` | no | string | Serve only the resource types of this platform. |
| `resource_type` | `query` | no | string | Serve only the resource types of this name. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The rates of the period. | [PricingRates](/reference/api/reporting-api-schemas#pricingrates) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/pricing/estimates`

Estimate the monthly price of one resource

Prices one resource held in `state` and at the quantities of `usage` over the whole of one billing period, 672 to 744 hours, at the rates `getPricingRates` serves for that period. The answer names the period in `period_from` and `period_to`. The engine's own metering and rating code computes it, so the estimate is the amount a billing run rates for the same resource held over the same month. It is a list price: the base rated amount, before the discounts, surcharges and kickbacks a statement applies.

`usage` carries the quantities the model prices, under their metric names: `vcpus`, `ram_gb` and `disk_gb` for a flavor, `size_gb` and `type` for a volume, `type` for a bare-metal server, nothing for a floating IP. A member no dimension prices is ignored, a priced metric the usage leaves out is rated at 0.00 and still listed, and a counter dimension is rated from the quantity the usage carries under its metric. `type` selects a type modifier and `state` a state modifier, and a state or a type the model names no modifier for is rated unmodified. The usage is not held to the size schema registered for the resource type. Every amount is rounded to two places, and `total` is the sum of the rounded amounts.

A resource type the model does not price on the platform is answered 422 with an error at `body.resource_type`. A dimension priced by type needs a `type` it names a price for, and a usage with another one or with none is answered 422 with an error at `body.usage.type`. A usage that carries `minutes` or `count`, which the engine derives, a member a dimension or the type modifier reads no value from, and a negative quantity are answered 422 with an error at `body.usage.<member>`.

A billing period is a UTC calendar month. `at`, or the server clock when the request leaves it out, is resolved to the month it falls in, in UTC, and the version whose `valid_from` is at or before the start of that month rates it. A month no stored version prices is answered 404 with the detail `no pricing model is valid for this period`.

Any API token reads this operation: it takes the `project` role, because a price list has no project to scope it by. A deployment that does not set `TALLY_REPORTING_ENGINE_DB_URL` answers 404 with the detail `this deployment serves no pricing model`, and an engine database below engine migration 8 is answered 500.

Security: `apiToken`

The request body is `application/json`, an [EstimateRequest](/reference/api/reporting-api-schemas#estimaterequest).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The price of the resource over the period. | [Estimate](/reference/api/reporting-api-schemas#estimate) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `413` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/events`

List stored events

Returns every stored event, narrowed by whichever filters the request carries. The order is `(timestamp, event_id)` ascending. `from` and `to` select the half-open window `[from, to)` on the event timestamp: an event at exactly `from` is served, one at exactly `to` is not.

One call answers one page. `items` carries the events, and `next_cursor` is what the next call passes as `cursor`; a null `next_cursor` is the end of the walk. The cursor holds a position and nothing else, so presenting it together with other filters is well defined: the filters of that call apply from that position onwards.

This list is event-scoped rather than resource-scoped. A project token reads every event whose `project_id` names one of its projects, including the events a resource carried before it was transferred away. The per-resource reads scope every event the same way, so a transfer moves the resource to its new project without handing that project the history the resource carried under the old one.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `query` | no | string | Serve only the events of this cloud. |
| `platform` | `query` | no | string | Serve only the events of this platform. |
| `project_id` | `query` | no | string | Serve only the events of this project, named the way its cloud names it. A token asking for a project outside its scope is answered 403. |
| `resource_type` | `query` | no | string | Serve only the events about resources of this type. |
| `event_type` | `query` | no | string | Serve only the events of this type, volume.create for example. |
| `source` | `query` | no | `collector`, `reconciliation` | Serve only the events the named pipeline produced. |
| `from` | `query` | no | string, `date-time` | Serve only the events at or after this instant, the inclusive bound of the window. |
| `to` | `query` | no | string, `date-time` | Serve only the events before this instant, the exclusive bound of the window. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many events one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of stored events. | [EventList](/reference/api/reporting-api-schemas#eventlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/events`

Ingest events

Stores a batch of canonical events. The body is either one event or an array of at most 1000 of them.

The answer is 200 whenever the request itself was authorized and readable, whatever the individual items did: an item this API refuses is kept server-side with the reason it was refused and reported in `rejected`. A collector may therefore drop the whole batch from its buffer once the call returns, and must not retry a rejected item.

Security: `ingestToken`

The request body is `application/json`, an [EventInput](/reference/api/reporting-api-schemas#eventinput) or an array of [EventInput](/reference/api/reporting-api-schemas#eventinput).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The batch was processed. The body says what happened to it. | [IngestResult](/reference/api/reporting-api-schemas#ingestresult) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `413` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/billing-periods`

List the billing periods

Serves every billing period the engine database holds, newest first. A deployment holds twelve periods a year, so the list is not paged: it answers `items` and a `next_cursor` that is always null.

This operation and the eight under `/api/v1/runs` read the engine database, through a role that may only select. A deployment that does not set `TALLY_REPORTING_ENGINE_DB_URL` serves no rated cost and answers each of them 404. Each takes `read_all`: a `project` token is answered 403, because a statement shows adjustment rates, kickbacks and the line items of attributed projects.

Security: `apiToken`

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | Every billing period. | [BillingPeriodList](/reference/api/reporting-api-schemas#billingperiodlist) | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /internal/sync/{cloud}`

Reconcile one cloud

Runs one sync of the cloud. A sync asks the platform's adapter what the cloud currently holds, diffs that observation against the projection, and feeds the difference back as synthetic events through the ordinary ingest path, so a resource a run corrected ends up with the same kind of history as one that was never missed.

The run is synchronous: the answer carries the stats of the run that just happened rather than a handle to poll. A cloud the configuration does not name is answered 404, and a cloud another run is holding is answered 409, because two syncs of one cloud would diff the same projection rows against two overlapping observations.

The request may carry a body naming the instant the run is at. Only a deployment that sets `TALLY_REPORTING_SYNC_ALLOW_AT` accepts it; anywhere else such a body is answered 400 and no run starts.

Security: `internalToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation to reconcile, os-prod-eu1 for example. |

The request body is `application/json`, a [SyncRequest](/reference/api/reporting-api-schemas#syncrequest).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The sync run finished. | [SyncResult](/reference/api/reporting-api-schemas#syncresult) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `409` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/rollup`

Sum a run under its meta-projects or partners

Groups the projects the run billed under the virtual projects they point at through one relation type, and sums each group: the meta-projects they are members of, or the partners that manage them. A project counts towards a group when a relation of that type between the two was valid at any instant of the run's period. A virtual project none of whose members the run billed is no group.

The relations are read from the registry when the request runs, the rule `tally-engine export` follows. This is the one answer of a finalized run that can change between two requests: a relation created or closed retroactively changes it.

A registry that relates the projects of a group in a way no sum covers, members billed in two currencies for example, is answered 422.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |
| `relation_type` | `query` | yes | `member_of`, `managed_by` | The relation the groups follow: `member_of` for meta-projects, `managed_by` for partners. |
| `target_id` | `query` | no | [Uuid](/reference/api/reporting-api-schemas#uuid) | Serve only the group of this virtual project, as this API names it. An id the registry does not hold is answered 404, and one none of whose members the run billed is answered an empty `groups`. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The groups of the run. | [Rollup](/reference/api/reporting-api-schemas#rollup) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/rated-records`

List the rated records of a run

Serves one item per dimension of every rated usage period of the run, in the order and with the values of the rows of the `rated.csv` that `tally-engine export --format csv` writes: by cloud, platform, resource type, resource id, start and dimension. It is the owner view of the run's cost, before any project is billed for what another one owns.

Each page sorts the rows of the run again, so a walk of a large run costs the engine database one sort per page.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of rated records. | [RatedRecordList](/reference/api/reporting-api-schemas#ratedrecordlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/kickbacks`

Read the partner settlement of a run

Serves what the run owes each partner in kickbacks, per partner and currency, with the rows each total was summed from. The body holds the bytes of the `kickbacks.json` that `tally-engine export` writes for the same run. A run that owes nobody answers an empty `beneficiaries`.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The settlement. | [Settlement](/reference/api/reporting-api-schemas#settlement) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/deltas`

List the deltas of a correction run

Serves one item per key on which a correction run disagrees with the run it corrects, in the order and with the values of the rows of the `deltas.csv` that `tally-engine export --format csv` writes. A regular run holds no deltas and answers an empty `items`.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of deltas. | [CostDeltaList](/reference/api/reporting-api-schemas#costdeltalist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/costs`

List the cost of every project a run billed

Serves one item per statement or credit note the run stored, ordered by the statement key, which is the cloud and the project id joined by a slash. An item carries what the project was billed, the amounts per platform and resource type that add up to it, and the amounts per application that do.

The amounts per resource type and per application are summed from the line items of the stored document, the related costs included, so each of the two arrays adds up to `base`, what the document shows before adjustments. `total` is what the document bills after them. For a correction run every amount is a difference to the run it corrects, negative for a credit.

A page holds at most 200 items, because every item decodes one stored document.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |
| `limit` | `query` | no | integer, 1 to 200, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it and reads nothing out of it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of project costs. | [ProjectCostList](/reference/api/reporting-api-schemas#projectcostlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}`

Read one run

Serves one completed or finalized run. Any other id, a superseded, a failed or a running run included, is answered 404 with the same body as an id no run carries.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The run. | [Run](/reference/api/reporting-api-schemas#run) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects/{id}/summary`

Summarize what one project ran inside a window

Returns the project together with what each of its resource types did inside the half-open window `[from, to)`: how many resources of the type began or ended their life in it, how many minutes they ran within it, and how many of the type the project holds right now.

The three window numbers come from folding the histories of the project's resources with the fold every other read of a history runs, clipped to the window, and an interval still open is counted up to the instant of the request. A resource that changed hands counts here over the part of the window this project held it: the transfer ends its minutes here and begins the new owner's, so a resource is billed to one project at a time. `created` and `deleted` are read off the project's own events, so a transfer moves neither. `active_now` is counted off the projection instead, so it describes the present whatever the window covers. A `from` at or past `to` is an empty window: created, deleted, and the minutes come out zero, while `active_now` stays what it is.

A project this registry does not hold and a project outside the token's scope are answered the same 404, body for body, so a caller cannot tell the projects another token holds from ids that name nothing.

The embedded `project` names the project and nothing more. This route is reachable with a `project` token, and the registry row it hangs off is not: the name and the operator-set metadata are served by `getProject`, which takes `read_all`.

A project whose history is longer than one summary folds at once is answered 422 (`urn:tally:error:history_too_long`) rather than a summary folded from part of it. The Phase 3 usage records are what answer a history that long.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the summary is about. |
| `from` | `query` | yes | string, `date-time` | When the window starts, the inclusive bound. |
| `to` | `query` | yes | string, `date-time` | When the window ends, the exclusive bound. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The project and what its resource types did in the window. | [ProjectSummary](/reference/api/reporting-api-schemas#projectsummary) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects/{id}/relations`

List the relations of one project

Returns the relations of the project that are valid at `at`, ordered by `(created_at, id)`. A relation is valid at `t` iff `valid_from <= t AND (valid_to IS NULL OR valid_to > t)`, so the answer is the point-in-time view of the neighborhood and history is read by passing a past `at`.

The answer is never paginated. A project this registry does not hold is answered 404, which is what tells an empty neighborhood from an unknown project.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the relations are addressed under. |
| `direction` | `query` | no | `outgoing`, `incoming`, `both`, default `both` | Which relations to serve: `outgoing` the ones leaving the project, `incoming` the ones reaching it, `both` either. |
| `relation_type` | `query` | no | string | Serve only the relations of this type. |
| `at` | `query` | no | string, `date-time` | The instant the answer describes. It defaults to now. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The relations valid at that instant. | [RelationList](/reference/api/reporting-api-schemas#relationlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/projects/{id}/relations`

Relate one project to another

Creates one relation leaving the project the path names. A relation is valid at `t` iff `valid_from <= t AND (valid_to IS NULL OR valid_to > t)`, and `valid_from` defaults to the instant the relation is written.

One triple of source, target and `relation_type` carries a single open relation at a time. A triple that is already active is answered 409; the same triple after a close is created again.

A source project this registry does not hold is answered 404. A target it does not hold, and a target that is the source itself, are answered 422.

A relation of one of the configured attributing types keeps attribution a forest. Its creation walks the active attributing relations out of `target_id` first, and a relation that reaches the source again is answered 422 (`urn:tally:error:relation_cycle`) without being written. A type outside that list is created without the walk.

A `metadata.pricing_adjustments` array the adjustments schema refuses is answered 422 (`urn:tally:error:validation`) with one field error per violation, located as `body.metadata.pricing_adjustments.<index>.<member>`.

A relation to or from a virtual project is created, listed, updated and closed like any other.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the relations are addressed under. |

The request body is `application/json`, a [CreateRelation](/reference/api/reporting-api-schemas#createrelation).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `201` | The relation as it is now stored. | [Relation](/reference/api/reporting-api-schemas#relation) | `Location` |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `409` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects/{id}/related`

List the projects one project reaches

Walks the outgoing relations that are valid at `at`, up to `depth` relations out, and returns every project the walk reaches. A relation is valid at `t` iff `valid_from <= t AND (valid_to IS NULL OR valid_to > t)`, so the answer is the point-in-time view of the graph and history is read by passing a past `at`.

The walk is breadth-first and visits a project once, which terminates a cycle and keeps the project of the path out of the answer. The items come in the order they were visited, and `path` names the relations the walk took to reach each of them.

The answer is never paginated. A project this registry does not hold is answered 404.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the traversal starts from. |
| `depth` | `query` | no | integer, 1 to 10, default `1` | How many relations out the walk goes. |
| `relation_type` | `query` | no | string | Walk only the relations of this type. |
| `at` | `query` | no | string, `date-time` | The instant the answer describes. It defaults to now. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The projects the walk reached. | [RelatedProjectList](/reference/api/reporting-api-schemas#relatedprojectlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects/{id}/images`

Report which images the instances of a project ran inside a window

Returns, per image, how many instances of the project ran it inside the half-open window `[from, to)` and how many core-hours and memory-hours they ran it while active.

The rows come from folding the histories of the project's instances with the fold every other read of a history runs, clipped to the window, and an interval still open is counted up to the instant of the request. An instance counts in `instances` when any of its intervals under an image overlaps the window, whatever state it was in. `core_hours` and `memory_hours` accrue only over the intervals in which the instance was `active`, as its vCPUs and its memory in gibibytes times the hours the interval overlaps the window. A rebuild to another image opens a new interval, so an instance rebuilt inside the window counts under both images. An instance whose image was never recorded, an instance booted from a volume before a sync booked its image for example, is counted under the row whose `image_id` is null. An interval whose size names no image after an earlier interval of the instance named one, the resize of an instance booted from a volume for example, is counted under the image named before. The rebuild of an instance booted from a volume names no image either, and may have put it on another image, so the intervals from the rebuild on are counted under the row whose `image_id` is null until a sync books the image. Nova sends the evacuation of such an instance as a rebuild, so it is counted the same way.

For a meta-project the report covers the projects that were a `member_of` source of it at any instant of the window, one hop deep and not prorated inside the window; `members` names them. A meta-project with no membership in the window is answered with no member and no row. For any other project the report covers the project itself and `members` is the empty array.

`name`, `os_distro` and `os_version` describe each image the way the projection holds it now, and are null for an image the projection holds no row of or whose size names no such member. The image of a row can be one another project owns, a public image for example; its description is served to a caller whose instances ran it.

A `from` at or past `to` is an empty window and is answered with no member and no row.

A project this registry does not hold and a project outside the token's scope are answered the same 404, body for body. A meta-project is answered that 404 for every token whose scope is filtered, because its members are projects that scope need not reach.

A project whose instances, with those of its members, have more stored events than one report folds at once is answered 422 (`urn:tally:error:history_too_long`) rather than a report folded from part of them.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project or the meta-project the report is about. |
| `from` | `query` | yes | string, `date-time` | When the window starts, the inclusive bound. |
| `to` | `query` | yes | string, `date-time` | When the window ends, the exclusive bound. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The project, its members, and the usage per image in the window. | [ProjectImageUsage](/reference/api/reporting-api-schemas#projectimageusage) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/projects/{id}`

Read one registered project

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project, as this API names it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The registered project. | [Project](/reference/api/reporting-api-schemas#project) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `PATCH /api/v1/projects/{id}`

Update one registered project

Changes the name or the metadata of one project. A member the request leaves out stays as it is, and `metadata` is replaced wholesale rather than merged, so a request carrying it carries every member the project keeps.

Neither the platform nor the `(cloud, external_id)` key is writable here. They are what the registry is keyed by, and a project that moves to another cloud is a different project.

A `metadata` document past the stored bound, one whose `cost_alerts` member the schema refuses, and one carrying an `anomaly_factor` for a project of platform `meta` or `partner` are answered 422, and nothing is written.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project, as this API names it. |

The request body is `application/json`, an [UpdateProject](/reference/api/reporting-api-schemas#updateproject).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The project as it now stands. | [Project](/reference/api/reporting-api-schemas#project) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/resource-types/{platform}/{resource_type}`

Read one registered resource type

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `platform` | `path` | yes | string | The platform the resource type belongs to, openstack for example. |
| `resource_type` | `path` | yes | string | The resource type within that platform, instance for example. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The registered resource type. | [ResourceType](/reference/api/reporting-api-schemas#resourcetype) | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `PUT /api/v1/resource-types/{platform}/{resource_type}`

Register a resource type

Registers the size schema of one (platform, resource_type) pair, or replaces the schema already registered for it. The document is compiled before it is stored, so a schema that does not compile is refused and nothing changes.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `platform` | `path` | yes | string | The platform the resource type belongs to, openstack for example. |
| `resource_type` | `path` | yes | string | The resource type within that platform, instance for example. |

The request body is `application/json`, a [RegisterResourceType](/reference/api/reporting-api-schemas#registerresourcetype).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The resource type as it is now registered. | [ResourceType](/reference/api/reporting-api-schemas#resourcetype) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `413` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `PATCH /api/v1/projects/{id}/relations/{relation_id}`

Update one relation

Changes the metadata or the end of one relation. A member the request leaves out stays as it is, and `metadata` is replaced wholesale rather than merged.

`valid_to` has to be after `valid_from`, which is 422 otherwise. It is also where a closed relation gets its close instant corrected; the member is not nullable, so reopening a closed relation is not supported.

A relation the path does not name, and a relation that does not leave the project of the path, are both answered 404.

A `metadata.pricing_adjustments` array the adjustments schema refuses is answered 422, and a document whose `pricing_adjustments` differs from the stored one is answered 409 (`urn:tally:error:conflict`).

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the relation leaves. |
| `relation_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The relation itself, as this API names it. |

The request body is `application/json`, an [UpdateRelation](/reference/api/reporting-api-schemas#updaterelation).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The relation as it now stands. | [Relation](/reference/api/reporting-api-schemas#relation) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `409` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `DELETE /api/v1/projects/{id}/relations/{relation_id}`

Close one relation

Closes the relation by setting `valid_to` to now. The row is never deleted, so a read at an earlier `at` still finds the relation.

A relation that is already closed is answered 204 as well, and the stored `valid_to` does not move: the close instant a relation was given is the one it keeps. A relation this API does not hold, and one that does not leave the project of the path, are answered 404.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The project the relation leaves. |
| `relation_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The relation itself, as this API names it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `204` | The relation is closed. | none | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/runs/{run_id}/documents/{cloud}/{project_id}`

Read the statement or credit note of one project

Serves the document the run stored for one project: a statement for a regular run, a credit note for a correction. The body holds the bytes `tally-engine export` writes for the same run and project, so the two are identical.

A pair the run billed nothing under is answered 404.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `run_id` | `path` | yes | [Uuid](/reference/api/reporting-api-schemas#uuid) | The run, a completed or a finalized one. Any other id is answered 404. |
| `cloud` | `path` | yes | string | The installation the project lives in, os-prod for example. |
| `project_id` | `path` | yes | string | The project as its cloud names it. A project id that holds a slash is sent with the slash percent-encoded. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The statement or the credit note. | [Statement](/reference/api/reporting-api-schemas#statement) or [CreditNote](/reference/api/reporting-api-schemas#creditnote) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `403` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/resources/{cloud}/{resource_type}/{resource_id}/lifecycle`

Read the folded lifecycle of one resource

Returns the resource's history folded into the half-open billable intervals of roadmap/00-conventions.md section 5, next to the projection row and the events the fold ran on. It is the fold the projection replay runs, so the intervals here are the ones every derived row comes from.

`warnings` names what the fold could not trust, a history that starts without a create for example.

The read is gated and scoped the way the per-resource history is: a resource this API holds no projection row for and a resource outside the token's scope are answered the same 404, the events a project token folds are its own projects' events, and a resource with more than 10000 stored events is answered 422 (`urn:tally:error:history_too_long`). Folding a scoped history is what keeps the intervals a project reads the spans it is billed for: a transferred resource is folded from the transfer onwards, which `warnings` reports as a history that starts without a create.

The embedded `resource` is the projection row and is not scoped, so its `created_at` can predate the reader's ownership while the intervals start at the transfer. Bill from `intervals`.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation the resource lives in, os-prod-eu1 for example. |
| `resource_type` | `path` | yes | string | The kind of resource, instance or volume for example. |
| `resource_id` | `path` | yes | string | The resource itself, as its cloud names it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The resource, its history, and the intervals it folds into. | [Lifecycle](/reference/api/reporting-api-schemas#lifecycle) | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/resources/{cloud}/{resource_type}/{resource_id}/events`

Read the event history of one resource

Returns the history of one resource, ordered by `(timestamp, received_at, event_id)`. The answer is never paginated: one call carries every event the request may see, and `next_cursor` is always null. A resource with more than 10000 stored events is answered 422 (`urn:tally:error:history_too_long`) rather than a truncated history; `GET /api/v1/events` pages such a history.

The read is gated on the project the resource's projection row names today. A project token whose scope does not hold that (cloud, project_id) pair is answered the 404 an unknown resource gets, so a resource outside the scope cannot be told from one that does not exist. Every served event is scoped the same way, so a project reads the part of the history its own projects carried and no more: after a transfer the old project stops reading the resource here, and the new one reads the events stored since the transfer rather than the whole history. `GET /api/v1/events` is where the old project keeps reading the events it carried.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation the resource lives in, os-prod-eu1 for example. |
| `resource_type` | `path` | yes | string | The kind of resource, instance or volume for example. |
| `resource_id` | `path` | yes | string | The resource itself, as its cloud names it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The ordered history of the resource, with `next_cursor` null. | [EventList](/reference/api/reporting-api-schemas#eventlist) | none |
| `401` | The request failed. The body says how. | `application/problem+json` | none |
| `404` | The request failed. The body says how. | `application/problem+json` | none |
| `422` | The request failed. The body says how. | `application/problem+json` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |
<!-- refdoc:end operations -->
