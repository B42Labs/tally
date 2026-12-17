---
title: How the tests are organised
description: "The unit tests, the container-backed integration tests, the golden suites and the tests that pin manifests and pages, and how to run them on your machine."
quadrant: contributing
audience: contributor
---

# How the tests are organised

`make test` is `go test ./...` over every package of the module. One command
runs everything, and the four kinds of test below are told apart by what each
needs from the machine: nothing at all, Docker, Docker plus the golden
fixtures, or the files on disk. The standard they are written to is section 9
of
[`roadmap/00-conventions.md`](https://github.com/B42Labs/tally/blob/main/roadmap/00-conventions.md).

## Unit tests

A unit test covers pure logic and does no I/O. It sits beside the code it
tests, in the same package or in that package's `_test` package, and it needs
nothing installed on the machine.

Most of `internal/core/` is of this kind: `event` with the validation rules of
the canonical event, `timeline` with the interval folding, `money`, `ids`,
`adjustment`, `application`, `project`, `cardinality` and `health`. Beside them
sit the OpenStack notification mapping
(`internal/providers/openstack/mapping_test.go`), the renderers of
`internal/refdoc` that produce the generated blocks of the reference pages,
and the generators of `internal/providers/openstack/simulator`, which draw a
month of instances, volumes, load balancers and noise from a seed. These run
in milliseconds.

## Integration tests

Every file named `*_integration_test.go`, and every test that imports one of
the two `storetest` packages, starts a database container of its own.

`internal/reporting/store/storetest` runs TimescaleDB on the image the base's
`timescaledb.yaml` deploys, so a test meets the release a cluster created from
that manifest runs. A cluster with an older volume runs the same image on the
extension version the volume was created with.
`TestImageIsTheOneTheBaseDeploys` in that package reads the manifest and fails
when the two tags differ.
`internal/engine/store/storetest` runs plain PostgreSQL 16 on `postgres:16`,
without the TimescaleDB extension the reporting side needs. Both wait until
the server answers a query rather than until it logs a line, apply the real
migration chain to it, open a pool on the result, and tear the container down
when the test ends.

The two AMQP tests, `internal/providers/openstack/amqp_integration_test.go`
and `internal/providers/openstack/simulator/publish_integration_test.go`,
start a RabbitMQ container the same way, `rabbitmq:4-alpine` through
testcontainers. Each of them starts a broker of its own, because the
collector's queue name is fixed and two tests on one broker would consume each
other's notifications. One test of the collector's file,
`TestConsumerRefusesAQuorumQueueOnAnOlderBroker`, runs `rabbitmq:3.13.7-alpine`
instead, pinned by digest, which is the broker the quorum gate refuses.

None of these carries a build tag, and there is no `-short` mode: a plain
`go test ./...` runs them all. Without a reachable Docker daemon every one of
them fails at `starting the database container`, so Docker Desktop has to be
running before `make test`, and the first run pulls the two database images.

Section 9 asks for real databases rather than mocks. What these tests are
about is the SQL and the schema: ingestion, deduplication, projection replay,
reconciliation diffing and metering runs. A faked store answers whatever the
test taught it, which proves the test and not the query, and it never meets
the migration chain at all.

## The golden suites

### What a case holds

`internal/engine/testdata/golden/` holds 18 case directories. Every one of
them carries `events.json`, the history the case is metered from, and
`registry.json`, the projects, the relations and the adjustments it is rated
under. Fourteen carry `expected.json`, the figures the run is held against.
`correction_credit`, `estimate_matches_run`, `invariant_violation` and
`scheduler_drill` keep their expectations in Go instead, because none of them
holds one run against a table of numbers. The first and the last assert a
sequence of runs, `invariant_violation` a run that has to fail, and
`estimate_matches_run` that the price estimate of the Reporting API agrees with
the amounts of a run.

Three more kinds of fixture appear where a case needs them. `instance_resize`,
`harbor_counters` and `e2e_power_cycle` carry `counters.yaml` with
`metrics.json`, the metricsql counter sources the case meters and the answers
the stubbed querier gives them. `correction_credit`, `reseller` and
`scheduler_drill` carry `late.json`, the events that arrive after the period
was closed. `temporal` carries `expected_april.json`, the second month that
case bills.

### The cases and the gates they belong to

`TestGolden` runs 23 subtests. Thirteen of them are seeded and read back by one
loop, which meters one period once. The ten after the loop carry a month
further than that first pass.

Nine subtests are the Phase 3 gate of
[WP 3.11](https://github.com/B42Labs/tally/blob/main/roadmap/03-phase-3-metering-rating.md):
`instance_resize`, `hetzner_upgrade`, `volume_resize_retype`,
`shoot_scale_hibernate`, `harbor_counters`, `e2e_power_cycle`,
`related_costs`, `correction_credit` and `reproducibility`.

Six are the Phase 5 gate of
[WP 5.6](https://github.com/B42Labs/tally/blob/main/roadmap/05-phase-5-commercial-pricing.md):
`reseller`, `scoped_discount`, `inherited_member_discount`,
`order_and_stacking`, `temporal` and `phase3_regression`.

Eight were added beside the two gates: `virtual_relations`,
`invariant_violation`, `scheduler_drill`, `adjusted_reproducibility`,
`auditability_drill`, `adjusted_correction`, `estimate_matches_run` and
`application_tag`.

Five of the 23 have no directory of their own and run on the fixtures of other
cases: `reproducibility`, `phase3_regression`, `adjusted_reproducibility`,
`auditability_drill` and `adjusted_correction`.

### How a case runs

One run of the suite starts two containers, and every case gets a pair of
databases of its own inside them, so the cases share the containers without
sharing anything they bill, and the images and the migration chains are paid
for once rather than once per case.

A case's events are inserted into the events table and folded into the
candidate index by `projection.Replay`, the writer the ingest path folds
through, so a case is metered from the index production derives. The metricsql
querier is the only seam the suite substitutes, because VictoriaMetrics is
another process. Everything else a case runs through is the engine's own code,
down to the Reporting API the auditability drill walks, which is built in
process over the case's reporting database through the real router.

### Why the suite allows no tolerance

Every expected value in the suite was derived by hand, from
[Worked examples](/explanation/worked-examples), from the WP 5.6 table of the
Phase 5 document and from `pricing/2026-03.yaml`. None of them is written back
from a run: a number the engine produced says nothing about whether the engine
is right, and a suite that regenerates its expectations records the last change
instead of judging it.

Money is decimal from end to end and rounded at one entry point
([Money and rounding](/explanation/money-and-rounding)), so two correct
implementations of the same rule agree to the cent. A tolerance would admit
nothing but a wrong one.
[`roadmap/README.md`](https://github.com/B42Labs/tally/blob/main/roadmap/README.md)
states the rule for the whole project: a work package is done when its
acceptance criteria and its tests pass, and "roughly matching" numbers are a
failure.

### The golden fixtures outside the engine

- `cmd/tally-vertical-slice/slice_integration_test.go` rates the Phase 1
  golden numbers over one project of one cloud, whose instances carry the
  history of the concept's section 3.4 example.
- `internal/providers/openstack/testdata/golden/` holds the mapping fixtures,
  `notifications` in and `events` out. Every captured notification is run
  through the mapping and held against the event it is expected to become,
  byte for byte, and a fixture with no expected event is one the table is
  meant to skip. The test checks the other direction as well, so an expected
  event that no notification produces fails.
- `internal/core/testkit` is the conformance kit every provider collector
  passes: schema validity, deterministic event ids and the envelope rules,
  written once rather than once per provider.
- `internal/reporting/httpapi/costs_integration_test.go` seeds the runs the
  export's golden files were written from into an engine database and reads
  them through the Reporting API as `tally_reporting`. A statement, a credit
  note or a settlement the API serves is held against the golden file byte
  for byte, and the rated records and deltas against the golden CSV rows.
  Every 200 it receives goes through `assertMatchesContract`, which validates
  the body against the response `api/reporting/openapi.yaml` declares for the
  operation with `openapi3filter.ValidateResponse`, so a field the handler
  adds or a type it changes fails there rather than in a client.

## Tests that pin manifests and pages

Each of these reads a file the build never compiles, and each catches a
mismatch that would otherwise fail quietly.

- `deploy/compose/compose_test.go` pins the compose stack to what the two
  binaries in it read. A variable no binary reads leaves the container
  starting on the default it was meant to replace, a buffer path outside the
  outbox volume puts the undelivered events in the writable layer that
  `docker compose down` drops, and a missing `extra_hosts` entry sends every
  flush to a name the container's resolver does not know.
- `deploy/kubernetes/base/manifest_test.go` pins the base to plain Gateway
  API. An object in the API group of one implementation, a reference to such a
  group, a GatewayClass or an `ExtensionRef` filter renders in both overlays,
  and the apply fails only on a cluster that runs another implementation.
- `deploy/kubernetes/base/alertmanager/manifest_test.go` pins who may change
  Alertmanager's state and where a firing alert ends up. A route whose match
  names no method forwards `POST /api/v2/silences` and renders exactly like one
  that names `GET`, and a critical alert that repeats no sooner than the rest
  is noticeable only once an incident is four hours old.
- `deploy/kubernetes/base/grafana/manifest_test.go` pins how far an anonymous
  request reaches. A pod that mounts the wrong Secret key still passes its
  readiness probe, a datasource that names the store still renders every
  panel, and a session cookie without `Secure` looks the same in the browser.
- `deploy/kubernetes/base/tally-engine/manifest_test.go` pins the scheduler
  CronJob's contract with the engine binary and with the secret it reads its
  two databases from. A manifest that lost the tick argument runs the engine's
  help text and the Job succeeds; none of it stalls a rollout or fails a
  probe, and it ends in a Job history nobody reads.
- `deploy/kubernetes/base/timescaledb/manifest_test.go` pins the wiring that
  creates the engine's database on a fresh cluster. A StatefulSet that lost an
  initdb mount starts a Postgres which passes both probes and answers every
  reporting query, and what is missing surfaces one step later in
  `make migrate`. It holds the image to a release tag as well, because a tag
  without a release is whatever the registry points it at when a node pulls
  it.
- `deploy/kubernetes/base/vmalert/manifest_test.go` pins whether an evaluated
  rule reaches anyone. A vmalert that has lost `-notifier.url` still starts,
  still evaluates every rule and still answers its probes while nothing is
  ever posted to Alertmanager.
- `deploy/kubernetes/components/envoy-gateway/manifest_test.go` pins what the
  stack takes from Envoy Gateway: the GatewayClass, the rate limits on the OTLP
  routes and on the console route, each a bucket per client address, and the
  two rules that answer a request with a 403. A policy whose target names no
  route leaves both OTLP hostnames or the console's sign-in unlimited, and a
  deny rule that references a filter no file declares still renders.
- `deploy/kubernetes/components/openstack-collector/manifest_test.go` pins the
  collector Deployment's contract with the binary, with its two Secrets, with
  the claim its outbox lies on, with the Service of the Reporting API it posts
  to and with the Service the store's `openstack-collector` scrape job keeps. A
  second replica or a rolling update puts two writers on one outbox file, a
  volume without `fsGroup` ends the pod on its first start, a `*_FILE` path
  that matches no mount leaves the collector restarting on a file it cannot
  read, a URL naming a Service the base no longer declares leaves every event
  in the outbox, and a Service the scrape job does not keep leaves the outbox
  gauges unread. kustomize renders all five.
- `deploy/kubernetes/components/console/manifest_test.go` pins the console
  Deployment's contract with the binary, with its three Secrets, with the
  Service of the Reporting API it reads, with the Gateway its route attaches
  to and with the Service the store's `console` scrape job keeps. A pod not
  confined to its user and a read-only root filesystem widens what a bug in
  the binary reaches. A `*_FILE` path that matches no mount, a listen address
  of `127.0.0.1` or a probe on the page port leaves the pod restarting, a URL
  naming a Service the base no longer declares leaves every page on an error,
  a route that reaches the `ops` port publishes the metrics without a
  credential, and a Service the scrape job does not keep resolves the job to
  no target. kustomize renders and applies all of them. An object of Envoy
  Gateway's own group renders as well, and fails the apply on a cluster behind
  another Gateway API implementation.
- `deploy/kubernetes/overlays/dev/manifest_test.go` pins the three files this
  overlay adds to the metrics pipeline. A scrape config that dropped or
  renamed a job of the base leaves `TallyExporterServiceSilent` selecting a
  job the cluster no longer scrapes, and a `scrape-rules.yaml` whose `absent`
  clauses are not the discovered jobs of the overlay's scrape config leaves
  `TallyScrapeJobMissing` firing for a job nobody configured or silent on one
  that resolves to nothing. Neither the scrape nor the rules fail on their
  own. It asserts that the overlay lists the `envoy-gateway` and the `console`
  components too: without an entry the overlay renders, and the cluster has no
  GatewayClass or no console. It signs in with the development credential
  `make up` and `make demo` print against the generated `tally-console-auth`
  literal, which the console refuses under bcrypt cost 10, checks that the
  `up` and `demo` recipes print that credential and the console's address,
  and holds the `db-url` literal of `tally-console-db` to the role and the
  password `make migrate` sets, without which every page that reads the
  engine database answers 503. It holds the `db-url` literal of
  `tally-reporting-engine-db` to `tally_reporting` the same way, and the
  Reporting API's variable, mount and volume to that Secret, without which
  every operation that reads rated cost answers 500.
- `deploy/kubernetes/overlays/prod/manifest_test.go` pins where the prod
  overlay's names come from and what it keeps off the internet. A replacement
  aimed at the wrong field, a delete patch lost in an edit, or a listener index
  that no longer names `postgres` still renders a valid overlay, and the first
  sign is a wrong hostname or an unauthenticated service on a public address.
  The same goes for a `components` entry lost in an edit, which leaves the
  cluster without a GatewayClass and without the OTLP rate limit, without a
  collector, without migrations, without a sync or without the console. It holds
  the five images to one release tag and to the names the containers carry,
  every mounted Secret key to an example, the example `db-url` of the console
  and the one of the Reporting API's engine connection to the role, host and
  database each connects to, the two token Secrets of the
  collector and the console out of every generator, `collector.env` to one
  `TALLY_OSC_CLOUD` line and to no variable the component fixes, and
  `reconciliation/clouds-config.yaml` to empty names on the lines `make prod-up`
  reads.
- `deploy/kubernetes/overlays/prod/makefile_test.go` runs `make prod-up` up to
  the refusal of each guard, in a throwaway Git repository and against a
  kubeconfig that names no cluster. Without the guards an empty secret value
  or a missing key applies, a console `db-url` without the console's
  `password` leaves every page that reads the engine database on a 503, a
  Reporting API engine `db-url` without its `password` leaves every
  operation that reads rated cost on a 500, an
  empty `TALLY_OSC_CLOUD` ends the collector in a pod nothing waits on, a
  clouds config naming another cloud syncs nothing,
  and two images at two tags deploy two releases. A shell script it writes
  stands in for kubectl and answers the state of the migration Job, which pins
  that a Job still running is never deleted, that a finished one is deleted
  before the apply, and that a failed one stops the run with its log.
- `deploy/kubernetes/components/migrations/manifest_test.go` pins the
  migration Job's contract with the two binaries, with Secret `tally-db`, with
  Secret `tally-reporting-engine-db`, which the `reporting-role` init
  container reads the Reporting API's password from after both chains, and
  with Secret `tally-console-db`, which the `console-role` container reads the
  console's password from after that. The engine chain applied before the
  reporting chain, a role step run before the engine chain, a `*_FILE` path
  that stopped matching its mount, or a deadline that kills migration 9
  inside its index build all render and apply.
- `deploy/kubernetes/components/reconciliation/manifest_test.go` pins the sync
  CronJob's contract with the Reporting API, with the collector's settings and
  with the internal token, and the patch's contract with the clouds files. A
  schedule past 30 minutes keeps `TallySyncStale` firing, a URL naming a route
  or a Service that is not there fails every run in a Job history nobody
  reads, and a cloud named apart from the collector's books a second set of
  resources.
- `deploy/kubernetes/base/grafana/dashboards_test.go` pins the JSON contract
  of the provisioned dashboards. Grafana loads these files at startup and
  reports a broken one only in its own log, so a truncated file or a renamed
  datasource reaches a cluster before anyone sees it.
- `deploy/kubernetes/base/vmalert/rules_test.go` pins what turns a metric into
  a page. A rule dropped in an edit leaves the condition it watched unwatched,
  and a runbook annotation naming a page that was renamed hands whoever is
  woken at 03:00 a dead link.
- `migrations/reporting/embed_test.go` runs `TestVersionMatchesTheChain` over
  the reporting chain. A migration added without raising the constant
  readiness compares against would let a pod serve traffic on a schema its
  code is newer than.
- `migrations/engine/embed_test.go` runs the same test over the engine chain,
  where the constant names the schema the code expects.
- `docs/docs_test.go` pins every page of this site to the rules
  [Authoring conventions](/contributing/authoring-conventions) states. A page
  no sidebar links is published and never opened, a heading style drifts
  across six parallel pull requests before anyone compares two of them, and a
  sidebar entry pointing at nothing renders as a dead link. It holds every
  how-to guide outside `how-to/alerts/` to opening with `## Before you start`
  and closing with `## Check the result`; three guides that follow the check
  with sections for later carry an exemption from the closing rule only.
- `docs/reference_test.go` pins the generated blocks of the reference pages to
  the sources they are rendered from. Nothing about a stale operation table
  looks stale, so each subtest renders one page's blocks and hands them to
  `refdoc.Verify`.
- `docs/contributing_test.go` does the same for the handbook, whose
  make-target table is rendered from the `## target:` comments of the
  `Makefile`.

They read from disk and start nothing.

## Running the tests

`make test` runs the whole suite. While working on one thing, narrow the run
to a package and a subtest:

```sh
go test ./internal/engine/ -run 'TestGolden/reseller' -count=1
go test ./docs/ -run 'TestHeadingsAreSentenceCaseWithOneH1/how-to'
```

`go vet ./...` and `make lint` are the other two checks CI applies to the Go
code; [The toolchain](/contributing/toolchain) says which linter version they
pin. `make check-alerting` loads `rules.yaml` and `scrape-rules.yaml` into the
vmalert image the cluster runs and the Alertmanager config into `amtool` from
the Alertmanager image, so an expression or a routing field the pinned version rejects fails
here rather than in the cluster. It needs Docker and no cluster.

Every integration test pays for a container start of its own, so the
integration packages dominate the wall clock of a full run and narrowing to a
package is how to get an answer while a change is still in progress.

## What CI runs

The `ci` job of `.github/workflows/ci.yaml` runs the tests, and
[Continuous integration](/contributing/toolchain#continuous-integration) lists
its steps.

What it leaves out are the acceptance drills and the tutorials. They run on a
contributor's machine against the dev stack, which is why each drill record
names the commit it ran at: [Phase 2](/contributing/drills/phase2) and
[Phase 3](/contributing/drills/phase3).
