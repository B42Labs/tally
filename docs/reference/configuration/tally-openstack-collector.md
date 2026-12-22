---
title: OpenStack collector settings
description: Every environment variable the OpenStack collector reads.
quadrant: reference
audience: operator
---

# OpenStack collector settings

`tally-openstack-collector` takes every setting from the environment, and every
variable Tally defines carries the prefix `TALLY_`. Section 8 of
[`roadmap/00-conventions.md`](https://github.com/B42Labs/tally/blob/main/roadmap/00-conventions.md)
states that rule.

A secret is given inline or as a path to a file. The File-backed column names
the companion variable: the companion is the variable's name plus the suffix
`_FILE`, and a companion that holds a path makes that file's content the value.
One trailing newline is trimmed, which is what Kubernetes writes into a Secret
volume. An empty file is refused, and so is setting a variable and its `_FILE`
companion at the same time. The collector applies the rule from a private copy,
`resolveFileSecret` in
[`internal/providers/openstack/config.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/config.go),
rather than from the shared
[`internal/core/envsecret`](https://github.com/B42Labs/tally/blob/main/internal/core/envsecret/envsecret.go)
the Reporting API and the engine use. Both spell the convention the same way.

`TALLY_LOG_LEVEL` takes `DEBUG`, `INFO`, `WARN` or `ERROR`. The match is exact,
so a lower-case `info` is refused.

## Settings

<!-- refdoc:begin settings -->
| Variable | Type | Default | File-backed | Governs |
| --- | --- | --- | --- | --- |
| `TALLY_LOG_LEVEL` | string | `INFO` | no | LogLevel is the slog threshold, one of DEBUG, INFO, WARN, or ERROR. |
| `TALLY_METRICS_ENABLED` | boolean | `true` | no | MetricsEnabled exposes the instrumentation: false makes GET /metrics answer 404. The variable has no OSC infix because roadmap section 8 lists it among the common variables every service reads. |
| `TALLY_OSC_HTTP_PORT` | integer | `8080` | no | HTTPPort is the port the probe and metrics endpoints listen on. The collector serves no API of its own. |
| `TALLY_OSC_AMQP_URL` | string | none | yes (`TALLY_OSC_AMQP_URL_FILE`) | AMQPURL is the broker the notifications are consumed from. It carries the broker password, so it supports the *_FILE convention. |
| `TALLY_OSC_EXCHANGES` | list, comma-separated | `nova,neutron,openstack,glance` | no | Exchanges are the service exchanges the collector binds its queue to. The default covers nova, neutron, cinder and glance: cinder sets no control_exchange of its own and publishes on oslo's default, openstack. A deployment that renamed an exchange through control_exchange lists its own. An exchange the broker does not carry is skipped with a warning and bound once it appears, which is what a fresh cloud needs: glance declares its exchange with its first notification. Octavia publishes on the exchange octavia, and the default leaves it out, because a deployment that runs none would report it missing for as long as the collector runs. A deployment with octavia lists nova,neutron,openstack,glance,octavia. |
| `TALLY_OSC_TOPICS` | list, comma-separated | `notifications.info` | no | Topics are the notification topics bound on each exchange, matching the notification_topics of the services being collected. |
| `TALLY_OSC_REQUIRE_EXCHANGES` | boolean | `false` | no | RequireExchanges makes a missing exchange fail the AMQP session instead of being skipped: the collector then consumes nothing until the broker carries every exchange it lists. It is for a deployment that would rather stop than collect from a part of the cloud, and for the simulator stack, whose wait for the collector reads a consumer on the queue as a queue that is bound. |
| `TALLY_OSC_QUEUE_TYPE` | string | `quorum` | no | QueueType is the type the queue tally-notifications is declared with, quorum or classic. quorum is the default: it declares a replicated queue with the delivery limit disabled, and needs RabbitMQ 4.0 or newer. classic sends no queue type and leaves the choice to the broker: a classic queue on one node, unless the virtual host's default_queue_type is quorum, which creates a quorum queue with the broker's own delivery limit. classic is the setting for a broker older than RabbitMQ 4.0 and for a queue that stays on one node. An existing queue keeps its type, so declaring it with the other one means deleting the queue first. |
| `TALLY_OSC_CLOUD` | string | none | no | Cloud is the cloud name every emitted event is attributed to. It has no default because a guessed cloud silently books usage to the wrong one. |
| `TALLY_OSC_REPORTING_URL` | string | none | no | ReportingURL is the base URL of the Reporting API the sender posts to. It must be an absolute https URL, because the ingest token travels on it; ReportingInsecure is what allows a plaintext one. |
| `TALLY_OSC_REPORTING_INSECURE` | boolean | `false` | no | ReportingInsecure allows an http Reporting API. It exists for a collector and an API on the same trusted network, and for development; anywhere else it puts the ingest token on the wire in cleartext. |
| `TALLY_OSC_TOKEN` | string | none | yes (`TALLY_OSC_TOKEN_FILE`) | Token authenticates the sender against the Reporting API. Supports the *_FILE convention. |
| `TALLY_OSC_BUFFER_PATH` | string | none | no | BufferPath is the SQLite file backing the outbox. It belongs on a volume that outlives the container: everything consumed but not yet delivered lives there and nowhere else. |
| `TALLY_OSC_BATCH_MAX` | integer | `500` | no | BatchMax is how many buffered events one POST carries, bounded by what the ingest API accepts. |
| `TALLY_OSC_FLUSH_INTERVAL_S` | integer | `5` | no | FlushIntervalSeconds is how long the sender waits before posting a batch that has not filled up. |
| `TALLY_OSC_BUFFER_MAX_EVENTS` | integer | `1000000` | no | BufferMaxEvents is the outbox depth at which the collector stops consuming. The events then wait on the bus instead of being dropped, which is what keeps an unreachable Reporting API from costing usage data. |
| `TALLY_OSC_PREFETCH` | integer | `100` | no | Prefetch is the AMQP QoS bound: how many unacknowledged messages the broker hands out. Acks follow the outbox insert, so this bounds how much work a crash replays. |
| `TALLY_OSC_UNHEALTHY_THRESHOLD_S` | integer | `600` | no | UnhealthyThresholdSeconds is how long readiness may keep failing before liveness fails too and the orchestrator restarts the pod. |
| `TALLY_OSC_SUMMARY_INTERVAL_S` | integer | `60` | no | SummaryIntervalSeconds is how often the collector logs its summary line: the notifications consumed, skipped and unparseable and the events delivered since the previous line, with the state of the session and of the outbox. The line is logged whether or not anything happened, so a collector at rest still reports itself. It cannot be turned off; TALLY_LOG_LEVEL=WARN hides it. |
| `TALLY_OSC_REFRESH_PROJECTS` | boolean | `false` | no | RefreshProjects has the collector pass keystone's project notifications on to the Reporting API, which then reads the project from keystone and registers it or updates its registry row. It needs the keystone exchange in TALLY_OSC_EXCHANGES and a clouds file entry that sets register_projects for TALLY_OSC_CLOUD; it is off unless set. |
| `TALLY_OSC_APPLICATION_KEY` | string | none | no | ApplicationKey is the metadata key whose value the collector records as the application of an instance or a volume. It is matched exactly, case included, and surrounding whitespace is trimmed. It has to be the application_key of the cloud's entry in the clouds file: with two different keys, events and syncs overwrite each other. Empty records no application. |
<!-- refdoc:end settings -->

## The application key

`TALLY_OSC_APPLICATION_KEY` and the `application_key` of the cloud's entry in the
[clouds file](/reference/configuration/clouds-file#the-openstack-adapter) have to
name the same key. The collector reads the key out of the notifications and the
sync reads it off the platform's API, and nothing compares the two settings.
With two different keys, the events and the syncs overwrite each other's value,
and every overwrite splits the usage of the resource. The symptom is a steady
`refreshed` count in the runs of that cloud, which
`tally_sync_resources_reconciled_total{action="refreshed"}` shows as well. On a
cloud that sets `include_rgw`, the volumes of the buckets
[count there too](/explanation/how-reconciliation-observes-a-cloud#what-a-run-counts-as-refreshed).

A new key applies from the moment it is configured, and usage recorded before
keeps its value. An empty one turns the feature off and clears nothing.
[The notification mapping](/reference/formats/notification-mapping#the-application)
states how the value is read, and
[Report cost by application](/how-to/openstack/report-cost-by-application) has
the steps for setting the key.

## What is checked

`Load` runs in both modes. It resolves the two file-backed secrets, trims a
trailing slash off `TALLY_OSC_REPORTING_URL` and the whitespace around
`TALLY_OSC_APPLICATION_KEY`, and then checks:

- `TALLY_LOG_LEVEL` is one of the four levels above.
- `TALLY_OSC_QUEUE_TYPE` is `classic` or `quorum`.
- `TALLY_OSC_BATCH_MAX` is between 1 and 1000. The upper bound is
  `maxBatchItems` in
  [`internal/providers/openstack/config.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/config.go),
  and it is the longest array `POST /api/v1/events` accepts.
- `TALLY_OSC_FLUSH_INTERVAL_S` is positive.
- `TALLY_OSC_BUFFER_MAX_EVENTS` is positive.
- `TALLY_OSC_PREFETCH` is positive.
- `TALLY_OSC_UNHEALTHY_THRESHOLD_S` is positive.
- `TALLY_OSC_SUMMARY_INTERVAL_S` is positive.

`ValidateServe` is the collecting mode's startup gate. It adds:

- `TALLY_OSC_AMQP_URL`, `TALLY_OSC_CLOUD`, `TALLY_OSC_REPORTING_URL`,
  `TALLY_OSC_TOKEN` and `TALLY_OSC_BUFFER_PATH` are set.
- `TALLY_OSC_REPORTING_URL` is an absolute `http` or `https` URL with a host
  and with no query and no fragment. The ingest path is appended to the value,
  and appending to a query or a fragment puts that path inside it.
- `TALLY_OSC_REPORTING_URL` uses `https`, unless
  `TALLY_OSC_REPORTING_INSECURE` is `true`. The ingest token travels on every
  flush.

`ValidateDump` is the gate of `--dump`. It asks for `TALLY_OSC_AMQP_URL` and
nothing else: the mode maps nothing and posts nothing.

## Example

[`cmd/tally-openstack-collector/.env.example`](https://github.com/B42Labs/tally/blob/main/cmd/tally-openstack-collector/.env.example)
lists every variable with its default and a comment.

The Debian package installs the same list as
`/etc/default/tally-openstack-collector`, which the systemd unit reads. There
the two secrets are left to their `_FILE` companions, which name
`/etc/tally/amqp-url` and `/etc/tally/ingest-token`;
[install the collector from the Debian package](/how-to/openstack/install-the-debian-package)
has the steps.
