package metrics

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/b42labs/tally/internal/core/cardinality"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
)

// InstanceUsageOptions are the deployment's settings of the instance usage
// gauges.
type InstanceUsageOptions struct {
	// Days is the length in days of the window the gauges judge an instance
	// over, and Thresholds the values they judge it by.
	Days       int
	Thresholds instanceusage.Thresholds
	// Now is the clock the cost of the window is read at; time.Now when nil.
	Now func() time.Time
}

// instanceUsageRefreshBudget bounds one refresh, which judges and prices every
// instance of the fleet, for the reason unattachedRefreshBudget gives.
const instanceUsageRefreshBudget = 5 * time.Minute

// maxInstanceUsageProjects bounds how many projects the labelled gauges carry.
// Above it the projects with the most reserved vCPUs are kept and the rest
// counted in tally_instance_usage_projects_dropped.
const maxInstanceUsageProjects = 2000

// InstanceUsageRefresher keeps the instance usage gauges in step with the
// instance usage report. The values are sums over rows a pass writes once a
// day, so each refresh reads them again, the way UnattachedRefresher does. It
// reads the databases alone: the metrics store is the pass's business.
type InstanceUsageRefresher struct {
	report *instanceusage.Report
	m      *Metrics
	logger *slog.Logger
	opts   InstanceUsageOptions

	// written is what the last refresh left on the gauges. A label set that is
	// gone is deleted against it after the fresh values are in, for the reason
	// Refresher.written gives.
	written map[costSample]float64
}

// NewInstanceUsageRefresher builds an InstanceUsageRefresher over report. m and
// logger must both be non-nil: a service that runs without instrumentation
// builds none.
func NewInstanceUsageRefresher(report *instanceusage.Report, m *Metrics, logger *slog.Logger,
	opts InstanceUsageOptions,
) *InstanceUsageRefresher {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &InstanceUsageRefresher{report: report, m: m, logger: logger, opts: opts}
}

// Refresh sums the report of every project and writes the gauges, within
// instanceUsageRefreshBudget:
//
//   - Every project with a finding, or with an instance on the newest measured
//     day of its cloud, gets one tally_instance_usage_candidates per finding,
//     zeros included, and the four capacity gauges of that day.
//     tally_instance_usage_cost has one series per finding and currency that
//     was rated, and none without an engine database.
//   - Every measured cloud gets
//     tally_instance_usage_last_day_timestamp_seconds, the end of its newest
//     measured day.
//   - A project id longer than cardinality.ValueMax is summed under
//     cardinality.Overflow, with the others of its cloud that are.
//   - Above maxInstanceUsageProjects projects, those with the most reserved
//     vCPUs are kept, ties broken by cloud and project id, and the rest counted
//     in tally_instance_usage_projects_dropped.
//   - tally_instance_usage_days and tally_instance_usage_threshold are set to
//     the window and the thresholds, the latter under the names of the query
//     parameters.
//
// Every read happens before any gauge is written, so a refresh that fails
// returns its error and touches no gauge. The values are written first and the
// label sets the last refresh wrote and this one did not are removed after.
func (r *InstanceUsageRefresher) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, instanceUsageRefreshBudget)
	defer cancel()

	sums, err := r.report.Projects(ctx, instanceusage.Filter{
		Days: r.opts.Days, Thresholds: r.opts.Thresholds, Now: r.opts.Now().UTC(),
	}, 0)
	if err != nil {
		return fmt.Errorf("summing the instance usage: %w", err)
	}
	days, err := r.report.NewestDays(ctx)
	if err != nil {
		return fmt.Errorf("summing the newest measured days: %w", err)
	}
	kept, dropped := keepMostReserved(projectUsages(sums, days), maxInstanceUsageProjects)

	next := map[costSample]float64{}
	for _, p := range kept {
		labels := []string{instanceusage.Platform, p.cloud, p.id}
		for _, of := range []struct {
			finding instanceusage.Finding
			sum     instanceusage.FindingSum
		}{
			{instanceusage.Idle, p.found.Idle},
			{instanceusage.Oversized, p.found.Oversized},
			{instanceusage.Unmeasured, instanceusage.FindingSum{Instances: p.found.Unmeasured}},
		} {
			withFinding := append(slices.Clone(labels), string(of.finding))
			next[sample(r.m.instanceUsageCandidates, withFinding...)] = float64(of.sum.Instances)
			for _, c := range of.sum.Costs {
				next[sample(r.m.instanceUsageCost, append(slices.Clone(withFinding), c.Currency)...)] = money.Sample(c.Amount)
			}
		}
		next[sample(r.m.instanceUsageReservedVCPUs, labels...)] = money.Sample(p.day.ReservedVCPUs)
		next[sample(r.m.instanceUsageUsedVCPUs, labels...)] = money.Sample(p.day.UsedVCPUs)
		next[sample(r.m.instanceUsageReservedRAM, labels...)] = money.Sample(p.day.ReservedRAMGB)
		next[sample(r.m.instanceUsageUsedRAM, labels...)] = money.Sample(p.day.UsedRAMGB)
	}
	for _, d := range days {
		next[sample(r.m.instanceUsageLastDay, instanceusage.Platform, d.Cloud)] = float64(d.Day.AddDate(0, 0, 1).Unix())
	}
	next[sample(r.m.instanceUsageDays)] = float64(r.opts.Days)
	for name, value := range map[string]float64{
		"idle_cpu_percent":         r.opts.Thresholds.IdleCPUPercent,
		"idle_network_bps":         r.opts.Thresholds.IdleNetworkBPS,
		"idle_disk_bps":            r.opts.Thresholds.IdleDiskBPS,
		"oversized_cpu_percent":    r.opts.Thresholds.OversizedCPUPercent,
		"oversized_memory_percent": r.opts.Thresholds.OversizedMemoryPercent,
	} {
		next[sample(r.m.instanceUsageThreshold, name)] = value
	}
	next[sample(r.m.instanceUsageProjectsDropped)] = float64(dropped)

	writeSamples(r.written, next)
	r.written = next
	return nil
}

// Run refreshes once and then on every tick of interval, until ctx is done,
// the way Refresher.Run does. A refresh that fails is logged at warn level and
// the gauges keep what the last successful one wrote.
func (r *InstanceUsageRefresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.Refresh(ctx); err != nil {
			r.logger.Warn("could not refresh the instance usage gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// projectUsage is what the gauges say of one project: the findings of the
// window and the capacity of the newest measured day. Either half is zero where
// the report holds nothing of it.
type projectUsage struct {
	cloud, id string
	found     instanceusage.ProjectSum
	day       instanceusage.DaySums
}

// projectUsages joins the findings and the newest days per cloud and project. A
// project whose id is longer than cardinality.ValueMax is summed into
// cardinality.Overflow of its cloud, so that no label value of the gauges comes
// off the wire unbounded.
func projectUsages(sums []instanceusage.ProjectSum, days []instanceusage.NewestDay) []projectUsage {
	type key struct{ cloud, id string }
	at := map[key]*projectUsage{}
	of := func(cloud, id string) *projectUsage {
		if len(id) > cardinality.ValueMax {
			id = cardinality.Overflow
		}
		k := key{cloud, id}
		if at[k] == nil {
			at[k] = &projectUsage{cloud: cloud, id: id}
		}
		return at[k]
	}

	for _, sum := range sums {
		found := &of(sum.Cloud, sum.ProjectID).found
		found.Idle.Instances += sum.Idle.Instances
		found.Idle.Costs = addAmounts(found.Idle.Costs, sum.Idle.Costs)
		found.Oversized.Instances += sum.Oversized.Instances
		found.Oversized.Costs = addAmounts(found.Oversized.Costs, sum.Oversized.Costs)
		found.Unmeasured += sum.Unmeasured
	}
	for _, d := range days {
		for id, sum := range d.Projects {
			day := &of(d.Cloud, id).day
			day.ReservedVCPUs = day.ReservedVCPUs.Add(sum.ReservedVCPUs)
			day.UsedVCPUs = day.UsedVCPUs.Add(sum.UsedVCPUs)
			day.ReservedRAMGB = day.ReservedRAMGB.Add(sum.ReservedRAMGB)
			day.UsedRAMGB = day.UsedRAMGB.Add(sum.UsedRAMGB)
		}
	}

	usages := make([]projectUsage, 0, len(at))
	for _, usage := range at {
		usages = append(usages, *usage)
	}
	return usages
}

// keepMostReserved keeps the limit projects with the most reserved vCPUs and
// returns how many it left out. Ties are broken by cloud and then project id,
// so the same input keeps the same projects. It sorts usages in place.
func keepMostReserved(usages []projectUsage, limit int) ([]projectUsage, int) {
	if len(usages) <= limit {
		return usages, 0
	}
	slices.SortFunc(usages, func(a, b projectUsage) int {
		return cmp.Or(
			b.day.ReservedVCPUs.Cmp(a.day.ReservedVCPUs),
			cmp.Compare(a.cloud, b.cloud),
			cmp.Compare(a.id, b.id),
		)
	})
	return usages[:limit], len(usages) - limit
}
