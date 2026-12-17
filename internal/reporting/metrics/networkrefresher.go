package metrics

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/b42labs/tally/internal/core/cardinality"
	"github.com/b42labs/tally/internal/reporting/network"
)

// NetworkOptions are the deployment's settings of the network usage gauges.
type NetworkOptions struct {
	// MinDays is the threshold in days the gauges judge a floating IP or
	// router by.
	MinDays int
	// Now is the clock the resources are judged at; time.Now when nil.
	Now func() time.Time
}

// networkRefreshBudget bounds one refresh, which is one query the database
// aggregates.
const networkRefreshBudget = time.Minute

// maxNetworkProjects bounds how many projects keep a label of their own on the
// labelled gauges. The rest are summed per cloud under cardinality.Overflow.
const maxNetworkProjects = 2000

// NetworkRefresher keeps the network usage gauges in step with the network
// usage report. The values are sums over rows each sync and each measured day
// change, so each refresh reads them again, the way UnattachedRefresher does.
type NetworkRefresher struct {
	report *network.Report
	m      *Metrics
	logger *slog.Logger
	opts   NetworkOptions

	// written is what the last refresh left on the gauges. A label set that is
	// gone is deleted against it after the fresh values are in, for the reason
	// Refresher.written gives.
	written map[costSample]float64
}

// NewNetworkRefresher builds a NetworkRefresher over report. m and logger must
// both be non-nil: a service that runs without instrumentation builds none.
func NewNetworkRefresher(report *network.Report, m *Metrics, logger *slog.Logger, opts NetworkOptions,
) *NetworkRefresher {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &NetworkRefresher{report: report, m: m, logger: logger, opts: opts}
}

// Refresh reads the sums of the report once and writes the gauges, within
// networkRefreshBudget:
//
//   - Every project with a floating IP or a router, or with an instance on the
//     newest measured day of its cloud, gets one tally_network_resources per
//     kind and finding, zeros included, and tally_network_sent_bytes where its
//     instances have a value for that day.
//   - Every cloud gets tally_network_observed_timestamp_seconds once its
//     network was listed, and tally_network_last_day_timestamp_seconds, the
//     end of its newest measured day, once it is measured.
//   - A project whose id is longer than cardinality.ValueMax, or is
//     cardinality.Overflow, is set aside first. Of the others, the
//     maxNetworkProjects with the most floating IPs and routers keep their
//     label, ties broken by cloud and project id. Every project without a
//     label of its own is summed per cloud under cardinality.Overflow, so a
//     sum over a cloud stays whole, and tally_network_projects_folded counts
//     them.
//   - tally_network_idle_min_days is set to the threshold.
//
// The read happens before any gauge is written, so a refresh that fails
// returns its error and touches no gauge. The values are written first and the
// label sets the last refresh wrote and this one did not are removed after.
func (r *NetworkRefresher) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, networkRefreshBudget)
	defer cancel()

	// The report's error names the read already.
	sum, err := r.report.Summary(ctx, network.Filter{MinDays: r.opts.MinDays, Now: r.opts.Now().UTC()})
	if err != nil {
		return err
	}
	projects, folded := foldNetworkProjects(sum.Projects, maxNetworkProjects)

	next := map[costSample]float64{}
	for _, p := range projects {
		for _, held := range []struct {
			kind     network.Kind
			findings network.Findings
		}{
			{network.FloatingIP, p.FloatingIPs},
			{network.Router, p.Routers},
		} {
			for finding, count := range map[network.Finding]int{
				network.Unbound:    held.findings.Unbound,
				network.Silent:     held.findings.Silent,
				network.Unmeasured: held.findings.Unmeasured,
				network.Used:       held.findings.Used,
			} {
				next[sample(r.m.networkResources, network.Platform, p.Cloud, p.ProjectID, string(held.kind),
					string(finding))] = float64(count)
			}
		}
		if p.SentBytes != nil {
			next[sample(r.m.networkSentBytes, network.Platform, p.Cloud, p.ProjectID)] = float64(*p.SentBytes)
		}
	}
	for _, c := range sum.Clouds {
		if c.ObservedAt != nil {
			next[sample(r.m.networkObserved, network.Platform, c.Cloud)] = float64(c.ObservedAt.Unix())
		}
		if c.LastDay != nil {
			next[sample(r.m.networkLastDay, network.Platform, c.Cloud)] = float64(c.LastDay.AddDate(0, 0, 1).Unix())
		}
	}
	next[sample(r.m.networkIdleMinDays)] = float64(r.opts.MinDays)
	next[sample(r.m.networkProjectsFolded)] = float64(folded)

	writeSamples(r.written, next)
	r.written = next
	return nil
}

// Run refreshes once and then on every tick of interval, until ctx is done,
// the way Refresher.Run does. A refresh that fails is logged at warn level and
// the gauges keep what the last successful one wrote.
func (r *NetworkRefresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.Refresh(ctx); err != nil {
			r.logger.Warn("could not refresh the network usage gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// foldNetworkProjects keeps at most limit projects under their own label and
// sums every other one into cardinality.Overflow of its cloud. A project whose
// id is longer than cardinality.ValueMax, or is cardinality.Overflow, takes
// none of the places. Of the rest, those with the most floating IPs and routers
// are kept, ties broken by cloud and project id, so the same input keeps the
// same projects. It returns the projects with their label, the summed ones
// after them in the order of their clouds, and how many projects were summed.
func foldNetworkProjects(projects []network.ProjectUsage, limit int) ([]network.ProjectUsage, int) {
	own := make([]network.ProjectUsage, 0, len(projects))
	var aside []network.ProjectUsage
	for _, p := range projects {
		if len(p.ProjectID) > cardinality.ValueMax || p.ProjectID == cardinality.Overflow {
			aside = append(aside, p)
			continue
		}
		own = append(own, p)
	}
	if len(own) > limit {
		slices.SortFunc(own, func(a, b network.ProjectUsage) int {
			return cmp.Or(
				cmp.Compare(heldBy(b), heldBy(a)),
				cmp.Compare(a.Cloud, b.Cloud),
				cmp.Compare(a.ProjectID, b.ProjectID),
			)
		})
		aside = append(aside, own[limit:]...)
		own = own[:limit]
	}

	overflow := map[string]*network.ProjectUsage{}
	var clouds []string
	for _, p := range aside {
		sum, ok := overflow[p.Cloud]
		if !ok {
			sum = &network.ProjectUsage{Cloud: p.Cloud, ProjectID: cardinality.Overflow}
			overflow[p.Cloud] = sum
			clouds = append(clouds, p.Cloud)
		}
		sum.FloatingIPs = sum.FloatingIPs.Add(p.FloatingIPs)
		sum.Routers = sum.Routers.Add(p.Routers)
		sum.SentBytes = network.AddBytes(sum.SentBytes, p.SentBytes)
	}
	slices.Sort(clouds)
	for _, cloud := range clouds {
		own = append(own, *overflow[cloud])
	}
	return own, len(aside)
}

// heldBy is how many floating IPs and routers a project holds, whatever their
// finding.
func heldBy(p network.ProjectUsage) int {
	total := 0
	for _, f := range []network.Findings{p.FloatingIPs, p.Routers} {
		total += f.Unbound + f.Silent + f.Unmeasured + f.Used
	}
	return total
}
