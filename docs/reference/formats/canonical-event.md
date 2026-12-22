---
title: Canonical event
description: The wire shape of a Tally event, its payload envelope, the bounds and rules ingestion applies, and what an ingest call answers.
quadrant: reference
audience: integrator
---

# Canonical event

Every event reaches Tally through `POST /api/v1/events` in the shape below,
whether a collector pushed it or a reconciliation run produced it. The
normative text is section 4 of
[`roadmap/00-conventions.md`](https://github.com/B42Labs/tally/blob/main/roadmap/00-conventions.md),
and the types here are rendered from
[`internal/core/event/event.go`](https://github.com/B42Labs/tally/blob/main/internal/core/event/event.go),
which implements it.

## Members

An event carries ten members. `payload` is the normalized envelope every
platform is mapped into, so the projection, the timeline and the metering pass
read one shape whatever produced it. A member the envelope does not name
survives a decode and an encode untouched, which keeps an event byte-faithful
to what the provider sent.

### The event

<!-- refdoc:begin event -->
#### `Event`

Event is an immutable lifecycle fact. The events table is the system's single source of truth; everything else is derived from it and rebuildable.

| Member | Type | Presence | Description |
| --- | --- | --- | --- |
| `event_id` | string | always |  |
| `timestamp` | string, RFC 3339 UTC | always |  |
| `event_type` | string | always |  |
| `platform` | string | always |  |
| `cloud` | string | always |  |
| `resource_type` | string | always |  |
| `resource_id` | string | always |  |
| `project_id` | string | always |  |
| `source` | `Source` | always |  |
| `payload` | [PayloadEnvelope](#payloadenvelope) | always |  |

#### `PayloadEnvelope`

PayloadEnvelope is the normalized payload every event carries. Collectors map provider data into it so that projection, timeline, and metering never need provider-specific code. Unknown fields survive a decode/encode round-trip untouched, which keeps an event byte-faithful to what the provider sent even as this struct grows.

| Member | Type | Presence | Description |
| --- | --- | --- | --- |
| `state` | string or null | omitted when empty | State is the resource state at or after the event. It is required on every event except a delete, where the core sets "deleted" itself. |
| `size` | object | omitted when empty | Size is the full replacement size object, required on create and on any size-changing event. Absent means the size did not change. |
| `application` | string or null | omitted when empty | Application is the value of the metadata key the operator configured for the cloud. Absent means the application did not change, and the empty string means the resource carries no such tag. |
| `provider` | object | omitted when empty | Provider is free-form raw provider data, kept for debugging and audit. Core logic never reads it. The Reporting API writes two members into it: size_as_reported, holding the value each size member arrived with that it replaced with a stored name, and resource_type_as_reported, holding the resource type an event arrived under that it moved to another one. |
<!-- refdoc:end event -->

## Bounds

`Validate` reports every rule an event breaks at once rather than the first one.
The five lengths it holds an event to are declared in `event.go`.

<!-- refdoc:begin bounds -->
| Name | Value | Meaning |
| --- | --- | --- |
| `eventIDMaxLen` | `256` | eventIDMaxLen bounds event_id so it fits the database column and stays a usable idempotency key. |
| `eventTypeMaxLen` | `512` | eventTypeMaxLen bounds event_type for the same reason as identifierMaxLen below: idx_events_type indexes it next to timestamp. The pattern alone lets a value of any length through, and one past the btree limit fails the insert rather than the event, which would take down whatever batch it travelled in. |
| `identifierMaxLen` | `512` | identifierMaxLen bounds the fields that identify a resource. They are indexed columns, and a value past the btree limit fails the insert rather than the event, which would take down whatever batch the event travelled in. |
| `stateMaxLen` | `512` | stateMaxLen bounds payload.state for the same reason. The projection writes it to current_resources.state, which idx_current_resources_type indexes next to resource_type and idx_current_resources_stats next to platform, cloud, resource_type and project_id. Those four are bounded above, so a state within this bound keeps the widest of the tuples under the btree limit. |
| `applicationMaxLen` | `1024` | applicationMaxLen bounds payload.application, which a tenant chooses. It is in no index, so the bound is not the btree limit of the others: it leaves room for the 255 characters nova and cinder allow a metadata value, at most 1020 bytes in UTF-8, and refuses what neither of them can have sent. |
<!-- refdoc:end bounds -->

`identifierMaxLen` bounds `platform`, `cloud`, `resource_type`, `resource_id`
and `project_id`. All five are required, and an empty one is refused.

`event_type` has to match the regular expression `^[a-z0-9_]+(\.[a-z0-9_]+)+$`,
which `event.go` declares as `eventTypePattern`: two or more parts of lower-case
letters, digits and underscores, separated by dots. The length is checked before
the pattern, so an over-long type is refused for its length and the refusal does
not quote the value back.

## Sources and categories

`source` names the pipeline an event came from. The category is the effect the
event has on a resource. Both sets of values are declared in `event.go`.

<!-- refdoc:begin sources -->
| Name | Value | Meaning |
| --- | --- | --- |
| `SourceCollector` | `collector` | SourceCollector marks an event pushed by a provider-side collector. It is the default: an event that names no source is treated as a collector event. |
| `SourceReconciliation` | `reconciliation` | SourceReconciliation marks a synthetic event emitted by a server-side sync run to correct drift between a platform and the projection. |
| `CategoryCreate` | `create` | CategoryCreate starts a resource's life: it sets created_at and requires a full payload (state and size). |
| `CategoryUpdate` | `update` | CategoryUpdate changes a resource's state, size, application, or owner. |
| `CategoryDelete` | `delete` | CategoryDelete ends a resource's life: it sets deleted_at and forces the state to "deleted". |
<!-- refdoc:end sources -->

`Categorize` derives the category from `event_type` alone, which is what keeps
the core free of per-platform code. It splits the type on dots: a part `create`
makes the event a create, a part `delete` makes it a delete, and every other
type is an update. Section 4.2 of the conventions states the same rule.

A create sets `created_at` to the event's timestamp and requires `payload.size`
beside `payload.state`. A delete sets `deleted_at` and forces the state to
`deleted`. An update applies `payload.state`, `payload.size`,
`payload.application` and the top-level `project_id` as the event carries them.

The synthetic events a reconciliation run emits are typed `sync.create`,
`sync.update` and `sync.delete`, which categorize under the same rule.

## Rules

- A duplicate is the same `(event_id, timestamp)` pair. Ingestion is idempotent,
  so replaying a batch stores nothing twice. Reusing an `event_id` with another
  timestamp is a provider bug the API does not detect: the primary key holds the
  hypertable partition column.
- `event_id` is the provider's own event or action id where one exists, such as
  the oslo `message_id`. Where none exists it is the deterministic hash
  `sha256("{cloud}:{resource_id}:{event_type}:{timestamp_iso}")`, hex and
  prefixed with the platform name.
  `internal/core/ids.DeterministicEventID` is the single implementation of it,
  and the timestamp in it is rendered RFC 3339 UTC.
- `platform` and `cloud` are neither `meta` nor `partner`. The two literals name
  the virtual projects, which own no resources and carry their platform as their
  cloud, so an item holding either literal in either field is refused.
- `payload.state` is the resource state at or after the event. It is required on
  every event except a delete, where the core sets `deleted` itself.
- `payload.size` is the full replacement size object. It is required on a create
  and on any event that changes the size; absent means the size did not change.
- `payload.application` is the value the resource carries under the metadata key
  the operator configured for its cloud. It is never required. Absent means the
  application did not change, and the empty string means the resource carries no
  such tag. A resource that names no application is reported under `untagged`,
  and a resource whose tag is that word belongs to the same group. The value on
  a delete is ignored.
- `source` may be left out, and it defaults to `collector`. A stored event
  reports the pipeline that ingested it rather than the value the item claimed,
  so an item submitted to `POST /api/v1/events` is stored as `collector`
  whatever it says. A value outside `collector` and `reconciliation` refuses the
  item.
- `project_id` is the project owning the resource at or after the event. On an
  ownership transfer the event names the new owner, and the previous one stays
  implicit in the earlier history.

## Size schemas

`payload.size` is validated against the JSON Schema the resource type registry
holds for the pair `(platform, resource_type)`, whenever the payload carries a
size. Ten pairs ride the migration chain, so every database the chain reaches
knows them without an operator registering anything: four in
[`migrations/reporting/0002_seed_resource_types.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0002_seed_resource_types.sql),
the load balancer in
[`migrations/reporting/0006_seed_loadbalancer_type.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0006_seed_loadbalancer_type.sql),
the snapshots and the backups of a volume in
[`migrations/reporting/0013_seed_volume_copy_types.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0013_seed_volume_copy_types.sql),
the file share in
[`migrations/reporting/0019_seed_share_type.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0019_seed_share_type.sql),
the bare-metal server in
[`migrations/reporting/0021_seed_baremetal_server_type.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0021_seed_baremetal_server_type.sql),
and the bucket in
[`migrations/reporting/0022_seed_bucket_type.sql`](https://github.com/B42Labs/tally/blob/main/migrations/reporting/0022_seed_bucket_type.sql).

| Resource type | Required members | Optional members |
| --- | --- | --- |
| `instance` | `vcpus`, `ram_gb`, `disk_gb`, `flavor` | `image_id` |
| `volume` | `size_gb`, `type` | none |
| `floating_ip` | `ip_version` | none |
| `image` | `size_gb` | `name`, `os_distro`, `os_version` |
| `loadbalancer` | `listeners`, `pools` | none |
| `volume_snapshot` | `size_gb` | none |
| `volume_backup` | `size_gb`, `type` | none |
| `share` | `size_gb` | `type` |
| `baremetal_server` | `type` | `vcpus`, `ram_gb`, `disk_gb`, `flavor`, `image_id` |
| `bucket` | `size_gb` | none |

All ten are registered under the platform `openstack`, and all ten admit
further members, so a size that carries more than the schema names is accepted.
The optional members are the ones the schemas do not require and the OpenStack
side books when it can read them, each a non-empty string but for the three
quantities of a bare-metal server. The share's schema names `type` and holds it
to a string, and the others name none of theirs. `image_id` is the image an
instance runs, which the collector reads out of `image_ref_url` and a sync reads
off the server or off its root volume. `name` is the name of an image, and
`os_distro` and `os_version` are the glance properties that name its release.
`type` is the name of a share's share type, which a manila before 2023.2 does
not announce. The size of a bare-metal server is the size of an instance and
`type`, the name of its flavor. The schema requires `type` alone, because that
is the member such a server is priced by. The `size_gb` of a bucket is the volume
it stores, and 0 for an empty one. The [notification
mapping](/reference/formats/notification-mapping#size-builders)
states where the collector reads each of them, apart from the bucket, which no
notification names, and
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud)
where a sync does.

The registry is listed, read and written through the resource type operations of
the [Reporting API](/reference/api/reporting-api). A size for a pair no row
registers is accepted unvalidated by default and counted; setting
`TALLY_INGEST_REQUIRE_SIZE_SCHEMA` to `true` refuses it instead. The
[Reporting API settings](/reference/configuration/tally-reporting) page states
the variable.

## Size names

A size member can arrive under an id where the platform's listing reports a
name. Cinder sends the volume type's id in every volume notification, and its
volume listing reports the type's name. The Reporting API replaces such an id
with the name before it validates the size, so a collector event and a
reconciliation correction carry the same `type`.

The names are rows of the `size_names` table in the reporting database:

| Column | Holds |
| --- | --- |
| `cloud` | the cloud the row applies to |
| `resource_type` | the resource type whose size carries the member |
| `member` | the size member, `type` for a volume |
| `value` | the value an event carries, the volume type's id for a volume |
| `name` | the name that replaces the value, the volume type's name for a volume |

The primary key is `(cloud, resource_type, member, value)`. A reconciliation run
writes the rows: every run of a cloud whose adapter lists names replaces that
cloud's rows with the list in one transaction. The OpenStack adapter lists the
cloud's volume types, as
[How reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud)
explains. No route of the Reporting API reads or writes the table.

The rule applies to every item that carries `payload.size`, whatever its
`source`, after the scope check and before the size schema:

- The pipeline reads the rows of the event's `(cloud, resource_type)`, once per
  pair and batch.
- A size member that holds a string equal to a row's `value` under that row's
  `member` is replaced by the row's `name`. The rows alone decide, so the rule
  names no platform.
- A member that is absent, is not a string, or matches no row stays as it
  arrived, and so does every member of an event whose pair has no rows.
- The size schema validates the size after the replacement, so the size it
  accepts is the size that is stored and folded. An item it refuses is
  dead-lettered as it arrived.

An event with at least one replaced member carries
`payload.provider.size_as_reported`, an object holding each replaced member with
the value it arrived with. The pipeline owns that member: an item that brings
one of its own and is resolved is stored with the pipeline's value. A volume
create stored under a resolved type reads:

```json
{
  "state": "available",
  "size": {"size_gb": 100, "type": "ssd"},
  "provider": {
    "oslo_event_type": "volume.create.end",
    "size_as_reported": {"type": "7a8b9c0d-1e2f-4a3b-8c4d-5e6f70819203"}
  }
}
```

Two limits follow from where the names come from:

- An event that arrives before the first run of its cloud stored names, or that
  names a type created after the last run, is stored with the id. The next run
  observes the volume under the name and writes a `sync.update` dated at poll
  time, and the interval before that correction stays billed under the id.
- A cloud nothing reconciles has no rows. Its volume events keep the id, and a
  price list for it keys `type_modifiers` by id.

Stored events are never rewritten, so an event stored before its names existed
keeps the id.

## Type rules

A platform can announce two kinds of resource through one event type. Nova
announces a bare-metal server with the notifications of an instance, and only
the extra specs of its flavor, which no notification carries, tell the two
apart. The Reporting API moves such an event to the resource type it belongs to
before it validates, stores and folds it.

The rules are rows of the `type_rules` table in the reporting database:

| Column | Holds |
| --- | --- |
| `cloud` | the cloud the row applies to |
| `resource_type` | the resource type the event arrives under, `instance` for a bare-metal server |
| `member` | the size member the row compares, `flavor` for a bare-metal server |
| `value` | the value the member holds, the name of a bare-metal flavor |
| `becomes` | the resource type the event is moved to, `baremetal_server` |

The primary key is `(cloud, resource_type, member, value)`. A reconciliation run
writes the rows: every run of a cloud whose adapter lists rules replaces that
cloud's rows in one transaction with the rules the adapter lists and the ones
the live resources it observed carry. A row that leads to a type the run did not
reach the end of stays. A run that finds no rule deletes the rows after it booked
its corrections, and keeps those that lead to a type the cloud still holds a live
resource under. The OpenStack adapter lists one rule per bare-metal
flavor of a cloud whose entry sets `include_baremetal`, and none for any other
cloud. A bare-metal server carries the rule of the flavor it was created with,
as
[How reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud#how-a-run-tells-a-bare-metal-server-from-an-instance)
explains. No route of the Reporting API reads or writes the table.

The rules apply to events of the source `collector` alone, because a
reconciliation run names the type it observed. The pipeline applies them after
the scope check and before the size names:

- It reads the rows of the event's `(cloud, resource_type)`, once per pair and
  batch. An event whose pair has no rows stays as it arrived.
- An event dated inside the last life its resource had under the type it arrives
  under, before the delete that ended it, stays as it arrived. Such an event
  happened before a run moved the resource.
- An event of a resource that is live under the type the event arrives under, and
  under no type a row leads to, stays as it arrived, whatever its size names,
  unless it is dated inside a life that ended under such a type. The run that
  moves the resource ends its row and opens the other one at one instant.
- An event whose size holds a row's `value` as a string under that row's
  `member` is moved to the row's `becomes`.
- An event no row matches so follows its resource. It is moved to the type
  under which an earlier event of the batch or a live row of the projection
  holds the resource, if that is one a row leads to, or under which the resource
  had the life the event is dated inside. This moves a delete or a power-off,
  which carry no size, a power-off that arrives after the delete, and a sized
  event that names a flavor nova has since deleted. An earlier event of the batch
  that is dated before the end of the life its resource had under that type moves
  no other event with it.
- The size of a moved event gains the member `type`, with the value of the size
  member the row names. A size without that member as a string gains none, and
  the size schema of the new type refuses it.
- The size names and the size schema of the new type apply after the move. An
  item they refuse is dead-lettered as it arrived.

A moved event carries `payload.provider.resource_type_as_reported`, the resource
type it arrived under. The pipeline owns that member the way it owns
`size_as_reported`. The create of a bare-metal server is stored under
`baremetal_server` with this payload:

```json
{
  "state": "active",
  "size": {"vcpus": 64, "ram_gb": 512, "disk_gb": 960, "flavor": "bm1.gpu", "type": "bm1.gpu"},
  "provider": {
    "oslo_event_type": "compute.instance.create.end",
    "resource_type_as_reported": "instance"
  }
}
```

An event that arrives before a run stored the rule of its flavor is booked under
the type it names. The next run observes the server under the other type and
moves it at its own instant. An event without a size about a resource that has
no live row stays as it arrived as well, unless it is dated inside a life that
ended. A run that moves a resource waits for the batches in flight, and a batch
that arrives meanwhile waits for the move. Stored events are never rewritten.

## Delivery

The body of `POST /api/v1/events` is one event or an array of at most 1000 of
them. A longer array is answered 413 and none of it is stored.

The answer is 200 whenever the request itself was authorized and readable,
whatever the individual items did. It carries `accepted`, `duplicates` and
`rejected` as
[`IngestResult`](/reference/api/reporting-api-schemas#ingestresult) declares
them. A batch lands whole or not at all, and a batch of nothing but refused
items still commits.

An item this API refuses is kept server-side with the reason it was refused and
named in `rejected` with its index and its event id. A collector may drop the
whole batch from its buffer once the call returns, and must not retry a refused
item. What was kept is read back through `GET /api/v1/rejected-events`.

An item outside the credential's scope is the exception. It leaves an audit row
of action `events.scope_violation` and no dead-letter row, so it is found in the
audit log rather than in that view.

`tally_ingest_unvalidated_size_total` counts the events whose size was taken
unvalidated, labelled by `platform` and `resource_type`.

## See also

The [Reporting API endpoints](/reference/api/reporting-api) page states the
route, its credential and its errors. The
[label convention](/reference/formats/label-convention) page states the
vocabulary the members above are named in.
