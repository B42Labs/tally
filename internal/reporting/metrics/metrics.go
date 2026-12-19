// Package metrics instruments the Reporting API. One Metrics value owns the
// nine series WP 1.11 defines: eight counters over the ingest, projection, and
// reconciliation paths, and the tally_current_resources gauge that reports the
// fleet the projection holds. A tenth series is this package's own:
// tally_sync_resources_deferred_total counts the corrections a reconciliation
// run left to a later one. Nine gauges more report the rated cost of the
// running month, the budgets and the trend of the cost per day that the cost
// alert rules compare; CostRefresher writes them from the engine's cost
// snapshots and the registry's cost_alerts members. Five gauges more report the
// OpenStack volumes that stay unattached, per project:
// tally_unattached_volumes, tally_unattached_volume_size_gb and
// tally_unattached_volume_cost, with the threshold they were counted under in
// tally_unattached_volume_min_days and the projects the series limit left out
// in tally_unattached_volume_projects_dropped; UnattachedRefresher writes them
// from the unattached-volume report. Ten more report the OpenStack instances
// that reserve more than they use, per project: tally_instance_usage_candidates
// and tally_instance_usage_cost hold the findings,
// tally_instance_usage_reserved_vcpus, tally_instance_usage_used_vcpus,
// tally_instance_usage_reserved_ram_gb and tally_instance_usage_used_ram_gb the
// capacity on the newest measured day, whose end is
// tally_instance_usage_last_day_timestamp_seconds, with the window and the
// thresholds in tally_instance_usage_days and tally_instance_usage_threshold
// and the projects the series limit left out in
// tally_instance_usage_projects_dropped; InstanceUsageRefresher writes them
// from the instance usage report. Six more report the floating IPs and routers
// of the clouds that observe their network: tally_network_resources counts them
// per project by kind and finding, tally_network_sent_bytes holds what the
// instances of a project sent on the newest measured day,
// tally_network_last_day_timestamp_seconds and
// tally_network_observed_timestamp_seconds the end of that day and the instant
// of the newest network listing per cloud, tally_network_idle_min_days the
// threshold, and tally_network_projects_folded the projects summed under the
// overflow value; NetworkRefresher writes them from the network usage report.
// Six more report the OpenStack instances that run at the limit of their size:
// tally_instance_load_instances counts them per project by reason,
// tally_instance_load_disk_bps and tally_instance_load_network_bps hold the
// mean rates of the instances of a project on the newest measured day,
// tally_instance_load_counted_days the counted days of the window per cloud,
// tally_instance_load_threshold the settings applied, and
// tally_instance_load_projects_dropped the projects the series limit left out;
// InstanceLoadRefresher writes them from the instance load report.
// It registers them together with the Go
// runtime and process collectors on a registry of its own, which Handler then
// serves.
//
// Every recording method tolerates a nil receiver, so a component built without
// metrics records nothing instead of panicking. Passing a nil *Metrics is the
// supported way to turn the instrumentation off.
//
// One imprecision is accepted. A Prometheus counter cannot be rolled back, so
// every code path counts on its success return: a database transaction that
// fails to commit after the instrumented call returned leaves the counters high
// by that one batch.
//
// What an event contributes to a label is bounded here rather than trusted. A
// vector keeps every child it is ever asked for for the life of the process,
// and event_type, resource_type, and state reach this package from the ingest
// request body, so without a bound of their own a credential holder turns them
// into unbounded process memory and an unbounded scrape response.
//
// The normative specification is roadmap/01-phase-1-core-platform-openstack.md,
// WP 1.11.
package metrics

import (
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/b42labs/tally/internal/core/cardinality"
)

// Metrics holds the instruments of the Reporting API and the registry they are
// registered on. The zero value is not usable; call New. A nil *Metrics is, and
// records nothing.
type Metrics struct {
	reg     *prometheus.Registry
	handler http.Handler

	// limiter bounds the label values that come off an ingested event. The
	// refresher shares it, so a resource type the counters admitted is the one
	// the gauge reports too.
	limiter *cardinality.Limiter

	eventsIngested      *prometheus.CounterVec
	eventsDeduplicated  *prometheus.CounterVec
	eventsRejected      *prometheus.CounterVec
	sizeUnvalidated     *prometheus.CounterVec
	projectionReplays   *prometheus.CounterVec
	syncRuns            *prometheus.CounterVec
	resourcesReconciled *prometheus.CounterVec
	resourcesDeferred   *prometheus.CounterVec
	syncErrors          *prometheus.CounterVec

	// currentResources is written by the refresher, which reads the counts off the
	// projection, not by any of the recording methods.
	currentResources *prometheus.GaugeVec

	// The cost gauges are written by the cost refresher alone. The last three
	// carry no label; they are vectors all the same, so that a refresh that
	// finds no snapshot deletes them the way it deletes the others.
	projectCostToDate    *prometheus.GaugeVec
	projectBudget        *prometheus.GaugeVec
	projectBudgetShare   *prometheus.GaugeVec
	projectCostPerDay    *prometheus.GaugeVec
	projectCostTrend     *prometheus.GaugeVec
	projectAnomalyFactor *prometheus.GaugeVec
	anomalyMinDailyCost  *prometheus.GaugeVec
	costToDateAsOf       *prometheus.GaugeVec
	costProjectsDropped  *prometheus.GaugeVec

	// The unattached-volume gauges are written by the unattached refresher
	// alone. The last two carry no label, and are vectors for the reason the
	// last three cost gauges are.
	unattachedVolumes         *prometheus.GaugeVec
	unattachedVolumeSize      *prometheus.GaugeVec
	unattachedVolumeCost      *prometheus.GaugeVec
	unattachedMinDays         *prometheus.GaugeVec
	unattachedProjectsDropped *prometheus.GaugeVec

	// The instance usage gauges are written by the instance usage refresher
	// alone. The days and the dropped projects carry no label, and are vectors
	// for the reason the last three cost gauges are: a deployment that measures
	// nothing has no series of any of the ten.
	instanceUsageCandidates      *prometheus.GaugeVec
	instanceUsageCost            *prometheus.GaugeVec
	instanceUsageReservedVCPUs   *prometheus.GaugeVec
	instanceUsageUsedVCPUs       *prometheus.GaugeVec
	instanceUsageReservedRAM     *prometheus.GaugeVec
	instanceUsageUsedRAM         *prometheus.GaugeVec
	instanceUsageLastDay         *prometheus.GaugeVec
	instanceUsageDays            *prometheus.GaugeVec
	instanceUsageThreshold       *prometheus.GaugeVec
	instanceUsageProjectsDropped *prometheus.GaugeVec

	// The network usage gauges are written by the network refresher alone.
	// The threshold and the folded projects carry no label, and are vectors
	// for the reason the last three cost gauges are: nothing is exported
	// before the first refresh.
	networkResources      *prometheus.GaugeVec
	networkSentBytes      *prometheus.GaugeVec
	networkLastDay        *prometheus.GaugeVec
	networkObserved       *prometheus.GaugeVec
	networkIdleMinDays    *prometheus.GaugeVec
	networkProjectsFolded *prometheus.GaugeVec

	// The instance load gauges are written by the instance load refresher
	// alone. The dropped projects carry no label, and are a vector for the
	// reason the last three cost gauges are: a deployment that measures nothing
	// has no series of any of the six.
	instanceLoadInstances       *prometheus.GaugeVec
	instanceLoadDiskBPS         *prometheus.GaugeVec
	instanceLoadNetworkBPS      *prometheus.GaugeVec
	instanceLoadCountedDays     *prometheus.GaugeVec
	instanceLoadThreshold       *prometheus.GaugeVec
	instanceLoadProjectsDropped *prometheus.GaugeVec
}

// New builds the instruments and registers them on reg, along with the Go
// runtime and process collectors. reg is also what Handler gathers from. It
// panics if reg already carries one of these collectors, which makes a second
// New over the same registry a programming error rather than a silent
// half-registration.
func New(reg *prometheus.Registry) *Metrics {
	m := &Metrics{
		reg:     reg,
		limiter: cardinality.New(labelValueLimit),
		eventsIngested: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_events_ingested_total",
			Help: "Events stored by the ingest pipeline.",
		}, []string{"platform", "cloud", "resource_type", "event_type", "source"}),
		eventsDeduplicated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_events_deduplicated_total",
			Help: "Events dropped because the same event was already stored.",
		}, []string{"cloud"}),
		eventsRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_events_rejected_total",
			Help: "Events refused by the ingest pipeline, by the kind of check that refused them.",
		}, []string{"cloud", "reason"}),
		sizeUnvalidated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_ingest_unvalidated_size_total",
			Help: "Events stored with a size no registered schema validated.",
		}, []string{"platform", "resource_type"}),
		projectionReplays: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_projection_replays_total",
			Help: "Projection rows folded again from a resource's whole event history.",
		}, []string{"cloud"}),
		syncRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_sync_runs_total",
			Help: "Reconciliation runs that finished, by status.",
		}, []string{"cloud", "status"}),
		resourcesReconciled: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_sync_resources_reconciled_total",
			Help: "Resources a reconciliation run created, updated, refreshed, or deleted.",
		}, []string{"cloud", "action"}),
		resourcesDeferred: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_sync_resources_deferred_total",
			Help: "Corrections a reconciliation run deferred to a later run, by reason.",
		}, []string{"cloud", "reason"}),
		syncErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tally_sync_errors_total",
			Help: "Errors reconciliation runs reported.",
		}, []string{"cloud"}),
		currentResources: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_current_resources",
			Help: "Resources the projection holds, by state.",
		}, []string{"platform", "cloud", "resource_type", "state"}),
		projectCostToDate: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_cost_to_date",
			Help: "Rated cost of the running billing period so far, for each project with a budget.",
		}, []string{"cloud", "project_id", "currency"}),
		projectBudget: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_budget",
			Help: "Budget of the running billing period, for each project with a budget.",
		}, []string{"cloud", "project_id"}),
		projectBudgetShare: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_budget_warn_share",
			Help: "Share of its budget a project warns at, one series per share, valued at the share.",
		}, []string{"cloud", "project_id", "share"}),
		projectCostPerDay: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_cost_per_day",
			Help: "Rated cost of the last full UTC day.",
		}, []string{"cloud", "project_id", "currency"}),
		projectCostTrend: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_cost_per_day_trend",
			Help: "Mean rated cost per day of the seven days before the last full one, over the days above zero.",
		}, []string{"cloud", "project_id", "currency"}),
		projectAnomalyFactor: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_project_cost_anomaly_factor",
			Help: "Factor of its trend the last full day of a project has to cost more than for the anomaly rule.",
		}, []string{"cloud", "project_id"}),
		anomalyMinDailyCost: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_cost_anomaly_min_daily_cost",
			Help: "Cost of the last full day below which the cost anomaly rule stays quiet.",
		}, nil),
		costToDateAsOf: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_cost_to_date_as_of_timestamp_seconds",
			Help: "Unix time the newest cost snapshot rates the running billing period up to.",
		}, nil),
		costProjectsDropped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_cost_projects_dropped",
			Help: "Projects with a trend that the series limit left out of the per-day series.",
		}, nil),
		unattachedVolumes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_unattached_volumes",
			Help: "OpenStack volumes of a project that have not been attached for longer than the threshold.",
		}, []string{"platform", "cloud", "project_id"}),
		unattachedVolumeSize: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_unattached_volume_size_gb",
			Help: "Summed size_gb of the unattached volumes of a project.",
		}, []string{"platform", "cloud", "project_id"}),
		unattachedVolumeCost: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_unattached_volume_cost",
			Help: "Base rated cost of the unattached volumes of a project since the state of each began.",
		}, []string{"platform", "cloud", "project_id", "currency"}),
		unattachedMinDays: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_unattached_volume_min_days",
			Help: "Days a volume has to stay unattached to count in the unattached-volume gauges.",
		}, nil),
		unattachedProjectsDropped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_unattached_volume_projects_dropped",
			Help: "Projects with unattached volumes that the series limit left out.",
		}, nil),
		instanceUsageCandidates: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_candidates",
			Help: "OpenStack instances of a project with one finding of the instance usage report.",
		}, []string{"platform", "cloud", "project_id", "finding"}),
		instanceUsageCost: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_cost",
			Help: "Base rated cost of the idle or the oversized instances of a project within the window.",
		}, []string{"platform", "cloud", "project_id", "finding", "currency"}),
		instanceUsageReservedVCPUs: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_reserved_vcpus",
			Help: "Mean vCPUs the instances of a project reserved on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceUsageUsedVCPUs: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_used_vcpus",
			Help: "Mean vCPUs the instances of a project used on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceUsageReservedRAM: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_reserved_ram_gb",
			Help: "Mean memory in GB the instances of a project reserved on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceUsageUsedRAM: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_used_ram_gb",
			Help: "Mean memory in GB the instances of a project used on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceUsageLastDay: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_last_day_timestamp_seconds",
			Help: "End of the newest day the instances of a cloud are measured for.",
		}, []string{"platform", "cloud"}),
		instanceUsageDays: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_days",
			Help: "Days the instance usage gauges judge an instance over.",
		}, nil),
		instanceUsageThreshold: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_threshold",
			Help: "Threshold the instance usage gauges were judged by, by the name of its query parameter.",
		}, []string{"name"}),
		instanceUsageProjectsDropped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_usage_projects_dropped",
			Help: "Projects with instances that the series limit left out of the instance usage gauges.",
		}, nil),
		networkResources: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_resources",
			Help: "Floating IPs or routers of a project with one finding of the network usage report.",
		}, []string{"platform", "cloud", "project_id", "kind", "finding"}),
		networkSentBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_sent_bytes",
			Help: "Bytes the instances of a project sent on the newest measured day of its cloud.",
		}, []string{"platform", "cloud", "project_id"}),
		networkLastDay: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_last_day_timestamp_seconds",
			Help: "End of the newest day the instances of a cloud are measured for, as the network usage report reads it.",
		}, []string{"platform", "cloud"}),
		networkObserved: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_observed_timestamp_seconds",
			Help: "Instant of the newest network listing of a cloud.",
		}, []string{"platform", "cloud"}),
		networkIdleMinDays: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_idle_min_days",
			Help: "Days a floating IP or router has to be unbound or without traffic to count as idle in the network usage gauges.",
		}, nil),
		networkProjectsFolded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_network_projects_folded",
			Help: "Projects summed per cloud under the overflow value rather than exported under their own label.",
		}, nil),
		instanceLoadInstances: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_instances",
			Help: "OpenStack instances of a project at the limit of their CPU, their memory or both, each counted once.",
		}, []string{"platform", "cloud", "project_id", "reason"}),
		instanceLoadDiskBPS: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_disk_bps",
			Help: "Mean disk bytes per second the instances of a project read and wrote on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceLoadNetworkBPS: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_network_bps",
			Help: "Mean network bytes per second the instances of a project received and sent on the newest measured day.",
		}, []string{"platform", "cloud", "project_id"}),
		instanceLoadCountedDays: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_counted_days",
			Help: "Days of the window of a cloud measured under the load thresholds the deployment has now.",
		}, []string{"platform", "cloud"}),
		instanceLoadThreshold: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_threshold",
			Help: "Setting the instance load gauges were counted under, by name.",
		}, []string{"name"}),
		instanceLoadProjectsDropped: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tally_instance_load_projects_dropped",
			Help: "Projects that the series limit left out of the instance load gauges.",
		}, nil),
	}
	// The alert rules and the Fleet Overview select state!="deleted", so the
	// state deleted rows carry is admitted before any an event sends and is
	// never folded into cardinality.Overflow.
	m.limiter.Bound(labelState, "deleted")

	reg.MustRegister(
		m.eventsIngested,
		m.eventsDeduplicated,
		m.eventsRejected,
		m.sizeUnvalidated,
		m.projectionReplays,
		m.syncRuns,
		m.resourcesReconciled,
		m.resourcesDeferred,
		m.syncErrors,
		m.currentResources,
		m.projectCostToDate,
		m.projectBudget,
		m.projectBudgetShare,
		m.projectCostPerDay,
		m.projectCostTrend,
		m.projectAnomalyFactor,
		m.anomalyMinDailyCost,
		m.costToDateAsOf,
		m.costProjectsDropped,
		m.unattachedVolumes,
		m.unattachedVolumeSize,
		m.unattachedVolumeCost,
		m.unattachedMinDays,
		m.unattachedProjectsDropped,
		m.instanceUsageCandidates,
		m.instanceUsageCost,
		m.instanceUsageReservedVCPUs,
		m.instanceUsageUsedVCPUs,
		m.instanceUsageReservedRAM,
		m.instanceUsageUsedRAM,
		m.instanceUsageLastDay,
		m.instanceUsageDays,
		m.instanceUsageThreshold,
		m.instanceUsageProjectsDropped,
		m.networkResources,
		m.networkSentBytes,
		m.networkLastDay,
		m.networkObserved,
		m.networkIdleMinDays,
		m.networkProjectsFolded,
		m.instanceLoadInstances,
		m.instanceLoadDiskBPS,
		m.instanceLoadNetworkBPS,
		m.instanceLoadCountedDays,
		m.instanceLoadThreshold,
		m.instanceLoadProjectsDropped,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m.handler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		MaxRequestsInFlight: maxScrapesInFlight,
		Timeout:             scrapeBudget,
	})
	return m
}

// The bounds one scrape is served under. A gather walks every child of every
// collector while holding its lock and serializes the lot, so an unbounded
// number of concurrent scrapes turns a 200-byte GET into as much work as the
// registry is large. The route carries no credential, which is what makes that
// worth bounding rather than trusting: a scrape past the limit is answered 503,
// and one that outlives the budget is cut off.
const (
	maxScrapesInFlight = 3
	scrapeBudget       = 10 * time.Second
)

// Handler serves the registry in the Prometheus exposition format. It is what
// /metrics is mounted on. Every scrape is answered by the one handler built in
// New, because the in-flight bound above is a bound only while the scrapes
// share it.
func (m *Metrics) Handler() http.Handler {
	return m.handler
}

// EventIngested counts one stored event. The resource type and the event type
// are bounded before they become label values; the platform, the cloud, and the
// source are not, because the scope check pins the first two to the credential
// and the pipeline states the third itself.
func (m *Metrics) EventIngested(platform, cloud, resourceType, eventType, source string) {
	if m == nil {
		return
	}
	m.eventsIngested.WithLabelValues(
		platform,
		cloud,
		m.limiter.Bound(labelResourceType, resourceType),
		m.limiter.Bound(labelEventType, eventType),
		source,
	).Inc()
}

// EventDeduplicated counts one event that was already stored.
func (m *Metrics) EventDeduplicated(cloud string) {
	if m == nil {
		return
	}
	m.eventsDeduplicated.WithLabelValues(cloud).Inc()
}

// EventRejected counts one refused event under the kind of check that refused
// it, which normalize reduces the pipeline's reason to.
func (m *Metrics) EventRejected(cloud, reason string) {
	if m == nil {
		return
	}
	m.eventsRejected.WithLabelValues(cloud, normalizeReason(reason)).Inc()
}

// SizeUnvalidated counts one event stored with a size no schema validated. An
// unregistered pair is what mints a series here, so the resource type this
// counter is handed is arbitrary by construction and bounded like every other.
func (m *Metrics) SizeUnvalidated(platform, resourceType string) {
	if m == nil {
		return
	}
	m.sizeUnvalidated.WithLabelValues(platform, m.limiter.Bound(labelResourceType, resourceType)).Inc()
}

// ProjectionReplayed counts one projection row folded again from its history.
func (m *Metrics) ProjectionReplayed(cloud string) {
	if m == nil {
		return
	}
	m.projectionReplays.WithLabelValues(cloud).Inc()
}

// SyncRunFinished counts one finished reconciliation run under its status.
func (m *Metrics) SyncRunFinished(cloud, status string) {
	if m == nil {
		return
	}
	m.syncRuns.WithLabelValues(cloud, status).Inc()
}

// ResourcesReconciled counts n resources a reconciliation run acted on. action
// is created, updated, refreshed, or deleted. refreshed is an update whose
// whole difference lay in what no platform event reports, in members an older
// collector did not book that the projection row did not hold yet, or in the
// application, whose change no notification announces, so it is no sign of a
// lost event.
func (m *Metrics) ResourcesReconciled(cloud, action string, n int) {
	if m == nil {
		return
	}
	m.resourcesReconciled.WithLabelValues(cloud, action).Add(float64(n))
}

// ResourcesDeferred counts n corrections a reconciliation run left to a later
// run. reason is transitional or recent.
func (m *Metrics) ResourcesDeferred(cloud, reason string, n int) {
	if m == nil {
		return
	}
	m.resourcesDeferred.WithLabelValues(cloud, reason).Add(float64(n))
}

// SyncErrorsRecorded counts the n errors a reconciliation run reported.
func (m *Metrics) SyncErrorsRecorded(cloud string, n int) {
	if m == nil {
		return
	}
	m.syncErrors.WithLabelValues(cloud).Add(float64(n))
}

// normalizeReason reduces a rejection reason to the text before its first colon.
// The pipeline spells its reasons "<check>: <detail>", and the detail carries
// decoder and validator output, which would put an unbounded number of label
// values into the series. What is left is the check that refused the event:
// schema, size_schema, or scope.
func normalizeReason(reason string) string {
	check, _, _ := strings.Cut(reason, ":")
	return check
}

// The labels whose values an event decides. event.Validate bounds each of them
// to 512 characters, which is far past what a series can carry, and checks none
// of them against a set of known values.
const (
	labelResourceType = "resource_type"
	labelEventType    = "event_type"
	labelState        = "state"
)

// labelValueLimit is how many distinct values each of those labels may put into
// the series, on the terms internal/core/cardinality bounds them with.
const labelValueLimit = 128
