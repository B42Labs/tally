package metrics

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/cardinality"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

// UnattachedOptions are the deployment's settings of the unattached-volume
// gauges.
type UnattachedOptions struct {
	// MinDays is the threshold in days the gauges count a volume under.
	MinDays int
	// Now is the clock the ages are measured at; time.Now when nil.
	Now func() time.Time
}

// unattachedRefreshBudget bounds one refresh. A refresh reads and prices every
// unattached volume of the fleet, a page of volumes at a time, which takes
// longer than the one count refreshBudget bounds.
const unattachedRefreshBudget = 5 * time.Minute

// maxUnattachedProjects bounds how many projects the three labelled gauges
// carry. Above it the projects with the most volumes are kept and the rest
// counted in tally_unattached_volume_projects_dropped.
const maxUnattachedProjects = 2000

// UnattachedRefresher keeps the unattached-volume gauges in step with the
// unattached-volume report. The values are sums the projection and the engine
// hold, so each refresh reads them again, the way CostRefresher does.
type UnattachedRefresher struct {
	report *unattached.Report
	m      *Metrics
	logger *slog.Logger
	opts   UnattachedOptions

	// written is what the last refresh left on the gauges. A label set that is
	// gone is deleted against it after the fresh values are in, for the reason
	// Refresher.written gives.
	written map[costSample]float64
}

// NewUnattachedRefresher builds an UnattachedRefresher over report. m and
// logger must both be non-nil: a service that runs without instrumentation
// builds none.
func NewUnattachedRefresher(report *unattached.Report, m *Metrics, logger *slog.Logger,
	opts UnattachedOptions,
) *UnattachedRefresher {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &UnattachedRefresher{report: report, m: m, logger: logger, opts: opts}
}

// Refresh sums the unattached volumes of every project and writes the gauges,
// within unattachedRefreshBudget:
//
//   - Every project with a volume past the threshold gets
//     tally_unattached_volumes, tally_unattached_volume_size_gb and one
//     tally_unattached_volume_cost per currency, under platform openstack.
//     Without an engine database the report prices nothing, and the cost
//     gauge has no series.
//   - A project id longer than cardinality.ValueMax is summed under
//     cardinality.Overflow, with the others of its cloud that are.
//   - Above maxUnattachedProjects projects, those with the most volumes are
//     kept, ties broken by cloud and project id, and the rest counted in
//     tally_unattached_volume_projects_dropped.
//   - tally_unattached_volume_min_days is set to the threshold.
//
// Every read happens before any gauge is written, so a refresh that fails
// returns its error and touches no gauge. The values are written first and the
// label sets the last refresh wrote and this one did not are removed after.
func (r *UnattachedRefresher) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, unattachedRefreshBudget)
	defer cancel()

	sums, err := r.report.Projects(ctx, unattached.Filter{MinDays: r.opts.MinDays, Now: r.opts.Now().UTC()}, 0)
	if err != nil {
		return fmt.Errorf("summing the unattached volumes: %w", err)
	}
	kept, dropped := keepMostVolumes(foldLongProjectIDs(sums), maxUnattachedProjects)

	next := map[costSample]float64{}
	for _, p := range kept {
		next[sample(r.m.unattachedVolumes, unattached.Platform, p.Cloud, p.ProjectID)] = float64(p.Volumes)
		next[sample(r.m.unattachedVolumeSize, unattached.Platform, p.Cloud, p.ProjectID)] = money.Sample(p.SizeGB)
		for _, c := range p.Costs {
			next[sample(r.m.unattachedVolumeCost, unattached.Platform, p.Cloud, p.ProjectID, c.Currency)] = money.Sample(c.Amount)
		}
	}
	next[sample(r.m.unattachedMinDays)] = float64(r.opts.MinDays)
	next[sample(r.m.unattachedProjectsDropped)] = float64(dropped)

	writeSamples(r.written, next)
	r.written = next
	return nil
}

// Run refreshes once and then on every tick of interval, until ctx is done,
// the way Refresher.Run does. A refresh that fails is logged at warn level and
// the gauges keep what the last successful one wrote.
func (r *UnattachedRefresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.Refresh(ctx); err != nil {
			r.logger.Warn("could not refresh the unattached-volume gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// foldLongProjectIDs sums every project whose id is longer than
// cardinality.ValueMax into cardinality.Overflow of its cloud, so that no label
// value of the gauges comes off the wire unbounded. A project that already
// carries the overflow name is summed in with them.
func foldLongProjectIDs(sums []unattached.ProjectSum) []unattached.ProjectSum {
	type key struct{ cloud, project string }
	folded := make([]unattached.ProjectSum, 0, len(sums))
	at := map[key]int{}
	for _, sum := range sums {
		if len(sum.ProjectID) > cardinality.ValueMax {
			sum.ProjectID = cardinality.Overflow
		}
		k := key{sum.Cloud, sum.ProjectID}
		i, ok := at[k]
		if !ok {
			at[k] = len(folded)
			folded = append(folded, sum)
			continue
		}
		folded[i].Volumes += sum.Volumes
		folded[i].SizeGB = folded[i].SizeGB.Add(sum.SizeGB)
		folded[i].Costs = addAmounts(folded[i].Costs, sum.Costs)
	}
	return folded
}

// addAmounts adds two lists of sums per currency into one, ordered by
// currency.
func addAmounts(a, b []costs.Amount) []costs.Amount {
	totals := map[string]decimal.Decimal{}
	for _, amount := range slices.Concat(a, b) {
		totals[amount.Currency] = totals[amount.Currency].Add(amount.Amount)
	}
	return costs.SortedAmounts(totals)
}

// keepMostVolumes keeps the limit projects with the most volumes and returns
// how many it left out. Ties are broken by cloud and then project id, so the
// same input keeps the same projects. It sorts sums in place.
func keepMostVolumes(sums []unattached.ProjectSum, limit int) ([]unattached.ProjectSum, int) {
	if len(sums) <= limit {
		return sums, 0
	}
	slices.SortFunc(sums, func(a, b unattached.ProjectSum) int {
		if c := cmp.Compare(b.Volumes, a.Volumes); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Cloud, b.Cloud); c != 0 {
			return c
		}
		return cmp.Compare(a.ProjectID, b.ProjectID)
	})
	return sums[:limit], len(sums) - limit
}
