---
title: Alerting design
description: Why vmalert and Alertmanager are deployed the way they are, what each rule asks, and why the repository names no receiver.
quadrant: explanation
audience: all
---

# Alerting design

The rules themselves, with their expressions, severities and annotations, are on
[the alert rules page](/reference/observability/alert-rules), and the steps to
deploy the two components are in
[deploy alerting](/how-to/observability/deploy-alerting). This page is the
reasoning behind both.

## Two components

Two components turn the metrics store into notifications. vmalert evaluates the
rules of this repository against VictoriaMetrics once a minute and posts what
fires to Alertmanager, which groups it, deduplicates it, and hands it to a
receiver. No Prometheus server is involved: VictoriaMetrics is the only store,
and vmalert queries it over the Prometheus API the store answers. What the two
are asked for is set out in
[the Phase 2 roadmap](https://github.com/B42Labs/tally/blob/main/roadmap/02-phase-2-reporting-dashboards.md).

## What vmalert runs with

[`vmalert.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/vmalert/vmalert.yaml)
runs one replica of `victoriametrics/vmalert` behind the Service `vmalert` on
port 8880. Every flag it takes:

| Flag | Why it is set |
| --- | --- |
| `-rule=/etc/vmalert/rules.yaml` | The rules, mounted from the generated `vmalert-rules` ConfigMap. |
| `-rule=/etc/vmalert/scrape-rules.yaml` | The rule over the discovered scrape jobs, mounted from the generated `vmalert-scrape-rules` ConfigMap. Both ConfigMaps are projected into the one directory `/etc/vmalert`. |
| `-datasource.url=http://victoriametrics:8428` | The store every expression is evaluated against, reached in-cluster by Service name. |
| `-notifier.url=http://alertmanager:9093` | Where a firing alert is posted, again in-cluster. |
| `-remoteWrite.url=http://victoriametrics:8428` | vmalert writes the `ALERTS` and `ALERTS_FOR_STATE` series for every pending and firing alert back into the store. |
| `-remoteRead.url=http://victoriametrics:8428` | At startup it reads `ALERTS_FOR_STATE` back and restores the pending timers from it. |
| `-external.url=$(VMALERT_EXTERNAL_URL)` | The value goes into the `generatorURL` of every alert vmalert sends, which is the "Source" link the Alertmanager UI offers. |

The remote pair is what keeps a `for` from restarting on every pod roll. An
alert that has been pending for ten of its fifteen minutes resumes at ten
minutes rather than at zero, and that matters here because editing either rules
file rolls the pod through the generated ConfigMap name. Without the pair, every
edit to a file would silently reset every timer in it.

`-external.url` reads its value from the argument, and Kubernetes expands
`$(VAR)` in an argument from the container's own environment. The base sets
`VMALERT_EXTERNAL_URL` to the placeholder `https://vmalert.tally.example.com`,
and each overlay patches that variable rather than the argument. An unpatched
value sends a reader who follows a Source link to a host that answers nothing.

## Alertmanager and its state

[`alertmanager.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/alertmanager/alertmanager.yaml)
runs one replica of `prom/alertmanager` behind the Service `alertmanager` on
port 9093. Its flags:

| Flag | Why it is set |
| --- | --- |
| `--config.file=/etc/alertmanager/config.yaml` | The routing tree, mounted from the generated `alertmanager-config` ConfigMap. |
| `--storage.path=/alertmanager` | Where silences and the notification log are kept. |
| `--web.external-url=$(ALERTMANAGER_EXTERNAL_URL)` | Alertmanager builds the links it renders and the ones it puts into a notification from this value, so it is patched per overlay for the same reason `-external.url` is. |
| `--cluster.listen-address=` | The empty value turns the gossip cluster off. There is one replica and therefore no peer to settle with, and at its default Alertmanager opens the port and logs "gossip not settled" at every start while it waits for members that never arrive. |

The storage path is backed by a 1 GiB volume claim, which is why Alertmanager is
a StatefulSet rather than a Deployment, as VictoriaMetrics and TimescaleDB are.
What it holds is state: the notification log, which keeps a receiver from being
told a second time about a group it was already told about, and the silences an
on-call engineer set. Editing `config.yaml` rolls the pod by design, and on
scratch storage that roll would deliver every firing group again at the next
`group_wait` and drop every silence. One replica with
`--cluster.listen-address=` has no peer to replicate either back from, so the
loss would be total rather than partial.

The claim is also why the pod carries a `securityContext` where nothing else in
the base does. `prom/alertmanager` runs as `nobody`, UID and GID 65534, and
Kubernetes chowns a mounted volume to the pod's `fsGroup` or not at all. Most
CSI drivers hand a freshly provisioned volume back owned `root:root` 0755, so
without `fsGroup: 65534` Alertmanager cannot create the notification log or a
silence under `--storage.path` and the pod crash-loops. kind's `local-path`
provisioner happens to create its directory 0777, so this would pass in the dev
overlay and fail wherever the base is deployed for real.

## What the rules ask

A rule without a `for` fires at the first evaluation whose expression returns a
series, so at most a minute after the condition holds. A `for` is on the rules
where one evaluation is not evidence. `TallyScrapeTargetDown` waits out a single
failed scrape, and `TallyExporterServiceSilent` waits three of the exporter's
300-second scrapes, so it reports a database connection cap that is too low
rather than one slow scrape.

The five critical rules carry a `runbook` annotation naming the guide a reader
opens when the alert arrives, such as
[`TallyScrapeTargetDown`](/how-to/alerts/TallyScrapeTargetDown).

`TallyScrapeTargetDown` is `up == 0` and names no job. Every target in the
store's scrape config is one the deployment chose to scrape, and a target that
answers nothing is down whatever its job is called. A job list in the expression
would only repeat the scrape config, and a job added there without being named
in the rule would be a target nobody hears about once it stops answering. The
`ceilometer` job is one such target: the recorded Ceilometer default pushes to a
gateway that job scrapes
([the metrics pipeline](/explanation/the-openstack-metrics-pipeline)), so on
that path the job carries metering data.

`TallyResourceCountAnomaly` reads a recorded series, `tally:current_resources:sum`,
which the same group writes one rule earlier. Aggregating
`tally_current_resources` inside the baseline instead would make the store repeat
that aggregation once per step of the seven-day window on every minute
evaluation, and that store is the single replica Grafana and the Reporting API's
query path also read. vmalert writes the recorded series through
`-remoteWrite.url` and reads it back through `-datasource.url`, the same pair
that carries `ALERTS_FOR_STATE`. The record leaves out rows whose state is
`deleted`: the projection keeps one per deleted resource, so a sum over every
state counts each deletion since the cloud was first reported, a number that
only grows and that the baseline never catches on a cloud with churn.

`TallyRecordedSeriesMissing` is what watches that pair, because reading the
recorded series put both sides of the anomaly rule's comparison behind the
write path. A remote-write queue that overflows, or a store that was briefly
unavailable, leaves a hole in `tally:current_resources:sum`: past the store's
lookbehind the instant selector goes absent, the expression returns nothing on
every evaluation, and the anomaly rule stops watching with no `for` timer, no
notification and no log line to say so. The second clause,
`count(tally_current_resources{state!="deleted"}) > 0`, is what keeps the rule
quiet where the absence is expected: on a cluster that has not reconciled yet,
dev clusters included, where `absent()` alone fires, and on a store that holds
only deleted resources, where the record rightly writes nothing. It reports the
one case that is a fault: the scrape path filling while the write path does
not.

`TallyExporterServiceSilent` matches `up` against the exporter's series on
`(cloud, instance)` and selects `job="openstack-db-exporter"` on both sides. On
`(cloud)` alone, a deployment running a second exporter target for one cloud
would have the healthy target's series answer for the silent one, and any other
producer of a series by one of those names would suppress the alert for good.

`TallyScrapeJobMissing` covers what `TallyScrapeTargetDown` cannot see. The four
discovered jobs of the base, `reporting-api`, `otel-collector`,
`openstack-collector` and `console`, find their targets through the
endpointslices of the namespace, so a job that resolves to no targets emits no
`up` series at all and the `up == 0` rule stays silent. A Deployment scaled to
zero, a renamed Service or port, a removed RoleBinding, and an unreachable API
server all land in the `absent()` rule. The rule is the one piece of the rules
whose content is a property of the scrape config, one clause per discovered job,
so it lives in
[`scrape-rules.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/base/vmalert/scrape-rules.yaml)
rather than in `rules.yaml`. An overlay that replaces the scrape config replaces
that file with it, and a clause for a job the overlay does not scrape would fire
for as long as the cluster runs.

The four cost rules, `TallyBudgetShareCrossed`, `TallyBudgetExceeded`,
`TallyProjectCostAnomaly` and `TallyCostToDateStale`, ask about money rather
than about the pipeline. They read the
[cost gauges](/reference/observability/metrics#cost-gauges) the Reporting API
writes from the cost snapshots the engine's tick stores every hour, and the
budgets and factors an operator sets as
[cost alerts](/reference/formats/cost-alerts) in project metadata.

The trend `TallyProjectCostAnomaly` compares against is computed by the
Reporting API and exported as `tally_project_cost_per_day_trend`, not derived
in the rule. The cost of a day is the difference between the snapshots at the
two midnights that bound it, and the gauge that carries the cost to date moves
every hour, so an average over its history in PromQL would mix the hours of a
day with the days. The Reporting API reads the midnight snapshots, which the
engine keeps for 40 days, and leaves out the days that cost nothing: a project
created in the middle of last week would otherwise get a baseline of almost
nothing and fire on its first full week.

Every selector of the four rules is wrapped in `max`, the per-project gauges in
`max by (cloud, project_id)`. A deployment that runs
two Reporting API replicas scrapes the same series twice under two instances,
and a one-to-one match such as cost against budget is then many-to-many. The
store answers that with an error, so the rule fires nothing and reports the
error as its `lastError`. `max` folds the replicas
into one series without changing its value, since both replicas read the same
snapshot.

None of the four is critical, so none carries a runbook and none pages anyone.
A crossed share or an overrun is a question about spending that someone
answers during the day; the pipeline rules above are the ones where a delay
loses data. None carries a `for` either: the gauges move once per snapshot, so
a condition that holds at one evaluation holds until the next snapshot, and a
`for` would only delay the notification.

`TallyCostToDateStale` watches the snapshots themselves, because the other
three compare amounts that stop moving when the tick stops rating the running
month. A deployment that sets `TALLY_ENGINE_TO_DATE_INTERVAL_HOURS` to 0 has
turned the rating off on purpose, and the engine then deletes every stored
snapshot. With no snapshot the Reporting API exports no cost series, so the
stale rule has nothing to report and the budget rules have nothing to compare,
rather than reading the last snapshot as the cost of a month that goes on.

## Where an alert is delivered

The single receiver, `default`, names no integration, and it does so on purpose.
Where an alert is delivered is a property of a deployment and not of this
repository, so until one says otherwise an alert is grouped and held in
Alertmanager, where the UI and `amtool` show it.

## What the dev route publishes

Both components are published on the dev overlay's hostnames,
`https://vmalert.tally.127-0-0-1.nip.io:8443/vmalert/` and
`https://alertmanager.tally.127-0-0-1.nip.io:8443`.

The vmalert URL carries the `/vmalert/` path because the route publishes three
prefixes rather than the host: `/vmalert` for the UI and the JSON its pages
read, plus the two read endpoints `/api/v1/rules` and `/api/v1/alerts`. What is
left is `/-/reload`, `/flags`, `/metrics` and `/debug/pprof`, which vmalert
serves at the root alone, and the route does not carry the root, so each of them
gets the Gateway's 404. `/-/reload` stays reachable from inside the cluster,
where it re-reads the mounted files and therefore changes nothing on its own.

Alertmanager answers reads and writes on one API and one port, so its route
names what it publishes rather than carrying the host: `GET` on
`/api/v2/alerts`, `/api/v2/silences`, `/api/v2/silence/<id>` and
`/api/v2/receivers`, plus the index, its bundle under `/assets` and the icon.
Everything else gets the Gateway's 404, which includes the two reads that would
otherwise come with the host: `/api/v2/status` answers with the loaded config,
and therefore with whatever `webhook_configs` or `email_configs` a deployment
put into it, and `/metrics` names the delivery integrations it is configured
with. The UI's Status page reads the first of those and reports an error; that
is the endpoint the route withholds.

Where an overlay lists the `envoy-gateway` component, a second rule answers
`POST`, `PUT` and `DELETE` under `/api/v2`, plus `/-/reload` and `/debug`, with
a 403. None of those is published either, so what this rule adds is an answer
that says why: the "New Silence" form the UI offers is told it was refused
rather than left with a 404. The read matches name `GET` for that to work,
because the Gateway API ranks a longer path prefix above a method match and
`/api/v2/silences` is longer than `/api/v2`. The rule answers through a filter
of Envoy Gateway, which is why it is in the component and not in the base.
Without the component those paths get the Gateway's 404 like everything else
the route does not name.

## When an expected alert does not appear

`TallyCloudEventsSilent` never fires for a cloud that has never reported. Its
second clause,
`sum by (cloud) (increase(tally_events_ingested_total{source="collector"}[24h])) > 0`,
is empty for such a cloud, and an `and` with an empty side returns nothing. That
is what keeps a cloud that is idle by design or decommissioned from firing
forever, and it is also why the drill for the rule seeds an event first. The
scripted run is in
[the Phase 2 acceptance drill record](/contributing/drills/phase2).
