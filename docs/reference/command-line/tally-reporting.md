---
title: Reporting API server (tally-reporting)
description: What the Reporting API server process takes, serves and does on a signal.
quadrant: reference
audience: operator
---

# Reporting API server (tally-reporting)

`tally-reporting` is the process that serves the Reporting API. It reads its
configuration from the environment, refuses a configuration it cannot honor,
and then serves the routes of the OpenAPI contract on the configured port. The
process is assembled in
[`cmd/tally-reporting/main.go`](https://github.com/B42Labs/tally/blob/main/cmd/tally-reporting/main.go).

## Invocation

The process takes no flags and reads no arguments. Every setting comes from the
environment, under the names the
[Reporting API settings](/reference/configuration/tally-reporting) page lists.

## What it serves

The API routes are the operations of
[Reporting API endpoints](/reference/api/reporting-api), and their bodies are
the schemas of
[Reporting API schemas](/reference/api/reporting-api-schemas). The router is
built from the same OpenAPI document, which validates every request before a
handler sees it.

`GET /healthz` and `GET /readyz` are served without a credential. `/readyz`
fails while the database is unreachable, which takes the pod out of rotation
without restarting it.

`GET /metrics` serves the Prometheus exposition, also without a credential.
A deployment that sets `TALLY_METRICS_ENABLED` to `false` is answered 404 there,
and none of the six gauge refreshers runs: the one that keeps the projection
counts current, the one that writes the cost gauges, the one that sums the
unattached volumes, the one that sums the instance usage, the one that sums
the floating IPs and routers, and the one that counts the instances at the
limit.

## Startup

The database pool connects lazily. The process therefore comes up while
TimescaleDB is unavailable and reports that state through the probes rather
than through a failed start. It runs no DDL: bringing a database to the schema
the server expects is
[`tally-reporting-admin migrate`](/reference/command-line/tally-reporting-admin),
so a schema change stays an operator's decision rather than a side effect of a
pod restart.

At start and then once an hour, a background pass fills `state_since` on the
projection rows that carry none, the rows written before reporting migration
14, by replaying their history. It runs whatever `TALLY_METRICS_ENABLED` says,
and a pass that replayed a row logs `filled state_since` with the count it
replayed and the count it left. A pass that fails logs
`could not fill state_since` with its error and the count it replayed, and
with the count it left when it got to count the rows.

With `TALLY_REPORTING_VM_URL` set, a second background pass measures what each
OpenStack instance used on the finished UTC days the report window holds and no
row covers yet. It runs at start and then once an hour, whatever
`TALLY_METRICS_ENABLED` says. After 30 minutes a pass finishes the days it is
on, at most 31 of one cloud, and leaves the others to the next one, which
starts with the cloud after that one. A day is measured two hours after it
ended, so that late samples and late events count, and the days before the
first instance event of a cloud are not measured. A sync that books older
instances moves that first event back. The next pass measures the days from
there on, and it measures a recorded day again when more instances are known
that began by the end of it than when the day was recorded.

Each day is measured under `TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT` and
`TALLY_REPORTING_INSTANCE_LOAD_MEMORY_PERCENT`: the time each instance spent
above them is counted and the two values are stored with the day, which the
instance load report counts only while they equal the server's. Each recorded
day logs `measured instance usage` with the cloud, the day and the number of
instances. A day with active instances whose CPU samples cover
less than half of it stores nothing and is tried again by the next pass: the
metrics pipeline was down, and a window with that day in it would judge no
instance. `too few CPU samples for days with active instances` warns of those
days once per cloud and pass, with their number. If such a day was recorded
before a sync booked older instances, its record is deleted, because the report
would leave those instances out. The record stays if it holds samples and
VictoriaMetrics has none of that day left. A pass that fails logs
`could not measure instance usage` with the error of each cloud that failed. A
server that starts ahead of its migration logs
`instance usage waits for the reporting schema` and measures as soon as the
migration has run. The instance load gauges wait the same way and log
`instance load waits for the reporting schema`, and so do the network usage
gauges, which log `network usage waits for the reporting schema`. A
[usage queries file](/reference/configuration/usage-queries-file) without the
`egress` key logs
`the bytes instances send are not measured: the usage queries file has no egress expression`
once at start, with the file, and the other four values are measured as before.
Without the variable the server logs
`instance usage is not measured: TALLY_REPORTING_VM_URL is unset` once.

The clouds file `TALLY_REPORTING_CLOUDS_CONFIG` names is read once at startup
rather than per sync run. Every configured cloud's adapter name and platform is
checked against the registered adapters there, so a cloud that names an
unregistered adapter, or one that observes a different platform than the cloud
declares, stops the process before it listens. The
[clouds file](/reference/configuration/clouds-file) page states the file's
shape.

Authentication turned off with `TALLY_REPORTING_AUTH_MODE=disabled` is logged as
a warning at startup: every request is then served without a credential.

A configuration the server cannot honor exits 1 before the port is bound, with
the message naming the variable. `TALLY_REPORTING_DB_URL` has to be set;
`TALLY_REPORTING_INTERNAL_TOKEN` has to be set unless authentication is
disabled; `TALLY_REPORTING_OIDC_JWKS_URL` is refused, because OIDC
authentication is not implemented. With `TALLY_REPORTING_VM_URL` set, that URL
and the file `TALLY_REPORTING_USAGE_QUERIES` names are checked here too.

## Signals and exit status

SIGINT and SIGTERM begin a graceful shutdown. The server stops accepting
connections and in-flight requests get 10 seconds to finish, which stays under
the grace period Kubernetes gives a terminating pod. The process then exits 0.

Every other failure exits 1: a configuration that was refused, a database pool
that could not be opened, a clouds file that could not be loaded, a router that
could not be built, and a listener that ended with anything but a closed
server.

## Logging

The process writes JSON lines to stdout. Every line carries
`service=tally-reporting`, and the level is the one `TALLY_LOG_LEVEL` names:
`DEBUG`, `INFO`, `WARN` or `ERROR`.
