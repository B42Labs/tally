package metrics

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/cardinality"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
)

// InstanceLoadOptions are the deployment's settings of the instance load
// gauges.
type InstanceLoadOptions struct {
	// Days is the length in days of the window the gauges count over,
	// MinSeconds the time above a threshold an instance has to exceed to be at
	// the limit, and Thresholds the shares of its size the time above is
	// counted at.
	Days       int
	MinSeconds int64
	Thresholds instanceusage.LoadThresholds
}

// instanceLoadRefreshBudget bounds one refresh, which reads every instance at
// the limit of the fleet, for the reason instanceUsageRefreshBudget gives.
const instanceLoadRefreshBudget = 5 * time.Minute

// maxInstanceLoadProjects bounds how many projects the labelled gauges carry.
// Above it the projects with the most instances at the limit are kept and the
// rest counted in tally_instance_load_projects_dropped.
const maxInstanceLoadProjects = 2000

// InstanceLoadRefresher keeps the instance load gauges in step with the
// instance load report. The values are sums over rows a pass writes once a day,
// so each refresh reads them again, the way InstanceUsageRefresher does.
type InstanceLoadRefresher struct {
	report *instanceusage.Report
	m      *Metrics
	logger *slog.Logger
	opts   InstanceLoadOptions

	// written is what the last refresh left on the gauges. A label set that is
	// gone is deleted against it after the fresh values are in, for the reason
	// Refresher.written gives.
	written map[costSample]float64
}

// NewInstanceLoadRefresher builds an InstanceLoadRefresher over report. m and
// logger must both be non-nil: a service that runs without instrumentation
// builds none.
func NewInstanceLoadRefresher(report *instanceusage.Report, m *Metrics, logger *slog.Logger,
	opts InstanceLoadOptions,
) *InstanceLoadRefresher {
	return &InstanceLoadRefresher{report: report, m: m, logger: logger, opts: opts}
}

// Refresh counts the instances at the limit of every project and writes the
// gauges, within instanceLoadRefreshBudget:
//
//   - Every project with an instance at the limit, or with an instance on the
//     newest measured day of its cloud, gets one tally_instance_load_instances
//     per reason, zeros included. tally_instance_load_disk_bps and
//     tally_instance_load_network_bps hold the rates of that day where an
//     instance of the project has one.
//   - Every measured cloud gets tally_instance_load_counted_days, the days of
//     its window measured under the thresholds, 0 where none was.
//   - A project id longer than cardinality.ValueMax is summed under
//     cardinality.Overflow, with the others of its cloud that are.
//   - Above maxInstanceLoadProjects projects, those with the most instances at
//     the limit are kept, ties broken by the higher disk rate, then by cloud
//     and project id, and the rest counted in
//     tally_instance_load_projects_dropped.
//   - tally_instance_load_threshold is set to the two thresholds and the
//     duration, under the names of the response fields.
//
// Every read happens before any gauge is written, so a refresh that fails
// returns its error and touches no gauge. The values are written first and the
// label sets the last refresh wrote and this one did not are removed after.
func (r *InstanceLoadRefresher) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, instanceLoadRefreshBudget)
	defer cancel()

	// The report's errors name the read already.
	sums, err := r.report.LoadProjects(ctx, instanceusage.LoadFilter{
		Days: r.opts.Days, MinSeconds: r.opts.MinSeconds, Thresholds: r.opts.Thresholds,
	}, 0)
	if err != nil {
		return err
	}
	io, err := r.report.NewestIO(ctx)
	if err != nil {
		return err
	}
	windows, err := r.report.LoadWindows(ctx, r.opts.Days, r.opts.Thresholds)
	if err != nil {
		return err
	}
	kept, dropped := keepMostLoaded(projectLoads(sums, io), maxInstanceLoadProjects)

	next := map[costSample]float64{}
	for _, p := range kept {
		labels := []string{instanceusage.Platform, p.cloud, p.id}
		for reason, count := range map[string]int{"cpu": p.cpu, "memory": p.memory, "both": p.both} {
			next[sample(r.m.instanceLoadInstances, append(slices.Clone(labels), reason)...)] = float64(count)
		}
		if p.disk != nil {
			next[sample(r.m.instanceLoadDiskBPS, labels...)] = money.Sample(*p.disk)
		}
		if p.network != nil {
			next[sample(r.m.instanceLoadNetworkBPS, labels...)] = money.Sample(*p.network)
		}
	}
	for _, w := range windows {
		next[sample(r.m.instanceLoadCountedDays, instanceusage.Platform, w.Cloud)] = float64(w.CountedDays)
	}
	for name, value := range map[string]float64{
		"cpu_percent":    r.opts.Thresholds.CPUPercent,
		"memory_percent": r.opts.Thresholds.MemoryPercent,
		"min_seconds":    float64(r.opts.MinSeconds),
	} {
		next[sample(r.m.instanceLoadThreshold, name)] = value
	}
	next[sample(r.m.instanceLoadProjectsDropped)] = float64(dropped)

	writeSamples(r.written, next)
	r.written = next
	return nil
}

// Run refreshes once and then on every tick of interval, until ctx is done,
// the way Refresher.Run does. A refresh that fails is logged at warn level and
// the gauges keep what the last successful one wrote.
func (r *InstanceLoadRefresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.Refresh(ctx); err != nil {
			r.logger.Warn("could not refresh the instance load gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// projectLoad is what the gauges say of one project: its instances at the limit
// per reason and the rates of the newest measured day, nil where no instance
// holds one.
type projectLoad struct {
	cloud, id         string
	cpu, memory, both int
	disk, network     *decimal.Decimal
}

// projectLoads joins the instances at the limit and the newest rates per cloud
// and project. A project whose id is longer than cardinality.ValueMax is summed
// into cardinality.Overflow of its cloud, the way projectUsages sums it.
func projectLoads(sums []instanceusage.LoadProjectSum, io []instanceusage.ProjectIO) []projectLoad {
	type key struct{ cloud, id string }
	at := map[key]*projectLoad{}
	of := func(cloud, id string) *projectLoad {
		if len(id) > cardinality.ValueMax {
			id = cardinality.Overflow
		}
		k := key{cloud, id}
		if at[k] == nil {
			at[k] = &projectLoad{cloud: cloud, id: id}
		}
		return at[k]
	}

	for _, sum := range sums {
		p := of(sum.Cloud, sum.ProjectID)
		p.cpu += sum.CPU
		p.memory += sum.Memory
		p.both += sum.Both
	}
	for _, rates := range io {
		p := of(rates.Cloud, rates.ProjectID)
		p.disk = addRate(p.disk, rates.DiskBPS)
		p.network = addRate(p.network, rates.NetworkBPS)
	}

	loads := make([]projectLoad, 0, len(at))
	for _, load := range at {
		loads = append(loads, *load)
	}
	return loads
}

// addRate adds two rates, either of which may be unknown. The sum is unknown
// only when both are.
func addRate(a, b *decimal.Decimal) *decimal.Decimal {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	sum := a.Add(*b)
	return &sum
}

// keepMostLoaded keeps the limit projects with the most instances at the limit
// and returns how many it left out. Ties are broken by the higher disk rate,
// an unknown one lowest, and then by cloud and project id, so the same input
// keeps the same projects. It sorts loads in place.
func keepMostLoaded(loads []projectLoad, limit int) ([]projectLoad, int) {
	if len(loads) <= limit {
		return loads, 0
	}
	slices.SortFunc(loads, func(a, b projectLoad) int {
		return cmp.Or(
			cmp.Compare(b.cpu+b.memory+b.both, a.cpu+a.memory+a.both),
			compareRates(b.disk, a.disk),
			cmp.Compare(a.cloud, b.cloud),
			cmp.Compare(a.id, b.id),
		)
	})
	return loads[:limit], len(loads) - limit
}

// compareRates orders two rates, an unknown one before every known one.
func compareRates(a, b *decimal.Decimal) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return a.Cmp(*b)
}
