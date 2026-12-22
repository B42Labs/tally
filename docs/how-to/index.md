---
title: How-to guides
description: The shortest correct steps for a task, for a reader who knows what they want.
quadrant: how-to
audience: operator
---

# How-to guides

A how-to guide is a recipe. It gives the shortest correct path to one goal for
a reader who already knows what they want and only needs the steps in the right
order.

A guide does not teach you what the parts are; that is the job of a
[tutorial](/tutorials/). It opens with what it assumes is already running and
what you need at hand, and it closes with how to check that the result is what
you wanted. Between those two there are steps and nothing else.

The sidebar lists the guides by area, so the tasks that belong to one part of
Tally sit together.

## Guides by area

### Cluster

- [Deploy the stack to a cluster](/how-to/cluster/deploy-the-collecting-stack)
  puts the Reporting API, the OTLP endpoint, Grafana and the OpenStack
  collector on a dedicated cluster behind Let's Encrypt certificates, with the
  secrets kept out of the repository. The cluster migrates both databases,
  rates every month and reconciles the cloud by itself.
- [Use another Gateway API implementation](/how-to/cluster/use-another-gateway-api-implementation)
  deploys the prod overlay behind Traefik or another Gateway API
  implementation, without the component that holds the Envoy Gateway objects.

### OpenStack provider

- [Install the collector from the Debian package](/how-to/openstack/install-the-debian-package)
  puts one collector on a control node as a systemd service, with its
  credentials in files only it may read, and upgrades, removes or purges it
  again.
- [Connect the collector to an OpenStack cloud](/how-to/openstack/connect-the-collector)
  points one collector at one cloud, so its services publish the notifications
  the collector reads and that cloud's events arrive at the Reporting API.
- [Issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials)
  issues the ingest credential a collector reports under and the query token a
  reader holds, and revokes either one.
- [Verify a deployment with the dump](/how-to/openstack/verify-a-deployment-with-the-dump)
  prints what one deployment publishes, before a collector is pointed at it,
  and compares that against the notification mapping.
- [Reconcile a cloud](/how-to/openstack/reconcile-a-cloud) gives the Reporting
  API the clouds file, the account and the entry a sync of one cloud needs, and
  runs that sync.
- [Zero-rate a service project](/how-to/openstack/zero-rate-a-service-project)
  registers the project an OpenStack service keeps its own resources in, and
  bills it at zero or under a project of the operator.
- [Meter volume backups and snapshots](/how-to/openstack/meter-volume-backups-and-snapshots)
  upgrades a deployment to the release that books cinder's volume snapshots
  and backups, and has a sync book the ones a cloud already holds.
- [Meter file shares](/how-to/openstack/meter-file-shares) upgrades a
  deployment to the release that books manila's file shares, has a sync book
  the ones a cloud already holds, and prices them by share type.
- [Meter bare-metal servers](/how-to/openstack/meter-bare-metal-servers) prices
  the servers ironic runs by the name of their flavor, and has a sync move them
  from the resource type `instance` to `baremetal_server`.
- [Meter object storage](/how-to/openstack/meter-object-storage) gives the sync a
  read-only user of the Ceph Object Gateway, has it book every bucket under the
  project that owns it, and prices the stored volume.
- [Report cost by application](/how-to/openstack/report-cost-by-application)
  names the metadata key that carries the application of an instance or a
  volume, and reads the cost of every project per application.

### Engine

- [Migrate both databases](/how-to/engine/migrate-both-databases) brings the
  reporting and the engine schema to what their binaries expect, and rolls one
  chain back again.
- [Import a pricing model](/how-to/engine/import-a-pricing-model) loads one
  pricing model file into the engine database, where a run resolves the prices
  of the period it rates.
- [Run a period](/how-to/engine/run-a-period) meters and rates one billing
  month into the run that finalization, correction and export work on.
- [Finalize a period](/how-to/engine/finalize-a-period) closes one billing
  month, so its records turn immutable and the period stops taking new ones.
- [Detect late events](/how-to/engine/detect-late-events) reports the events
  that arrived after the run that bills a month read it.
- [Correct a finalized period](/how-to/engine/correct-a-finalized-period) meters
  a finalized month again, stores every non-zero difference as a delta and
  renders one credit note per affected project.
- [Export a run](/how-to/engine/export-a-run) writes one run's result into a
  directory, once as JSON documents and once as a CSV table.
- [Model a customer group with a discount](/how-to/engine/model-a-customer-group)
  registers a meta-project, relates the customer's projects to it and puts the
  group discount on those relations.
- [Export a rollup per customer group](/how-to/engine/export-a-rollup) sums one
  run's statements under the groups its projects belong to and writes one
  document per group beside the statements.
- [Export a run as a workbook](/how-to/engine/export-a-workbook) writes one run
  into an XLSX workbook with a summary sheet, one sheet per meta-project and one
  for the projects in none.
- [Read rated cost through the API](/how-to/engine/read-rated-cost-through-the-api)
  lists the billing periods, finds a month's run and reads the cost of every
  project, one statement, the settlement, a rollup and the rated records it
  billed through the Reporting API.
- [Read the rates and estimate a monthly price](/how-to/engine/read-the-rates-and-estimate-a-price)
  reads the rates of the pricing model that prices a month and estimates what
  a flavor, a volume or a floating IP costs over that month.

### Observability

- [Publish metrics over OTLP](/how-to/observability/publish-metrics-over-otlp)
  puts one cloud's Ceilometer samples into the metrics store on the push path,
  with the labels and the credential the receivers ask for.
- [Scrape the OpenStack exporters](/how-to/observability/scrape-the-openstack-exporters)
  points the store's two OpenStack scrape jobs at the exporters of one
  deployment, and takes Ceilometer to the store through a Pushgateway.
- [Install the Grafana dashboards](/how-to/observability/install-the-grafana-dashboards)
  publishes Grafana and the eight provisioned dashboards on a cluster, and
  checks that the hostname answers and the dashboards render.
- [Fill the dashboards on a dev cluster](/how-to/observability/fill-the-dashboards)
  pushes real events and synthetic exporter series into a dev cluster until
  every panel of the four dashboards it names carries a value. The other four
  are filled by the last four guides below.
- [Deploy alerting and route notifications](/how-to/observability/deploy-alerting)
  brings up vmalert and Alertmanager with a deployment's own external URLs, and
  names the receiver an alert is handed to.
- [Alert on the cost of a project](/how-to/observability/alert-on-project-cost)
  gives a project a monthly budget with warning shares and a factor for its
  cost anomaly rule, and checks the series and the rules that read them.
- [Report unattached volumes](/how-to/observability/report-unattached-volumes)
  lists the OpenStack volumes that stay unattached for longer than a threshold,
  with what they were rated since, sums them per project and fills the
  `Tally / Unattached Volumes` dashboard.
- [Report idle and oversized instances](/how-to/observability/report-idle-and-oversized-instances)
  measures what each OpenStack instance uses of its size per day, lists the
  instances below the thresholds with what they were rated, and fills the
  `Tally / Instance Usage` dashboard.
- [Report instances at the limit](/how-to/observability/report-instances-at-the-limit)
  counts how long each OpenStack instance runs above a share of its CPU and
  memory, lists the instances at the limit, ranks the instances of a project by
  disk and network rate, and fills the `Tally / Instance Load` dashboard.
- [Report network usage](/how-to/observability/report-network-usage)
  lists the floating IPs and routers of each OpenStack project that stay
  unbound or carry no traffic, reads what the instances sent per day beside
  what was billed, and fills the `Tally / Network Usage` dashboard.

### Simulator

- [Run a simulated month against the dev cluster](/how-to/simulator/run-a-month)
  publishes one generated OpenStack month onto the broker the dev cluster's
  collector consumes from, paces it, and reads the month back through the
  Reporting API.
- [Replay a recorded month](/how-to/simulator/replay-a-recorded-month) writes a
  month to files with `run --out` and puts one of those files back on a broker,
  without the generator or the seed the month came from.
- [Compare an export against the oracle](/how-to/simulator/compare-an-export)
  holds the CSV export of a metered simulated month against `oracle.json`, the
  generator's own statement of that month.
- [Switch on fault switches](/how-to/simulator/switch-on-faults) runs a
  simulated month with fault switches on and reads what each one changes on the
  bus, in the counters and in the comparison.
- [Reconcile the simulated cloud](/how-to/simulator/reconcile-the-simulated-cloud)
  syncs the dev cluster's Reporting API against the OpenStack API a running
  month serves, at the instant the month stands at.
- [Register simulated projects](/how-to/simulator/register-simulated-projects)
  registers the tenants and the Gardener projects of a simulated month with the
  dev registry, and bills the month through the relations it wrote.

### Respond to an alert

- [TallyCloudEventsSilent](/how-to/alerts/TallyCloudEventsSilent) fires when a
  cloud that ingested collector events at some point in the last 24 hours has
  ingested none for more than an hour.
- [TallySyncStale](/how-to/alerts/TallySyncStale) fires when no reconciliation
  run of a cloud reached `completed` in the last 30 minutes.
- [TallyScrapeTargetDown](/how-to/alerts/TallyScrapeTargetDown) fires when a
  configured scrape target has answered nothing for five minutes.
- [TallyScrapeJobMissing](/how-to/alerts/TallyScrapeJobMissing) fires when a
  discovered scrape job resolves to no target at all, so the job leaves the
  target page instead of turning red.
- [TallyExporterServiceSilent](/how-to/alerts/TallyExporterServiceSilent) fires
  when the database exporter target is up while one of the five billed services
  emits no series for a cloud.
