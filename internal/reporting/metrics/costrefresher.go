package metrics

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/costalert"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/core/project"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// CostOptions are the deployment's settings of the cost gauges.
type CostOptions struct {
	// AnomalyFactor is the factor of a project whose cost_alerts set none, and
	// MinDailyCost the cost of the last full day below which the anomaly rule
	// stays quiet.
	AnomalyFactor, MinDailyCost float64
	// MaxProjects bounds how many projects the per-day, trend and factor
	// gauges carry.
	MaxProjects int
	// Now is the clock that decides the running month; time.Now when nil.
	Now func() time.Time
}

// CostRefresher keeps the cost gauges in step with the engine's newest cost
// snapshot and the cost_alerts members of the registry. The values are states
// the engine and the registry hold, so each refresh derives them again, the
// way Refresher derives tally_current_resources.
//
// The budget gauges come from the registry alone, the cost to date from the
// newest snapshot, and the per-day and trend gauges from the snapshots of the
// recent midnights that costs.Trends reads. project_id is the project's
// external id, the second half of a statement key, and a meta-project or a
// partner carries its platform as cloud, as the registry stores it.
type CostRefresher struct {
	db     *store.Store
	engine *costs.Store
	m      *Metrics
	logger *slog.Logger
	opts   CostOptions

	// written is what the last refresh left on the gauges. A label set that is
	// gone is deleted against it after the fresh values are in, for the reason
	// Refresher.written gives.
	written map[costSample]float64
}

// costSample is one series a refresh of CostRefresher, UnattachedRefresher or
// InstanceUsageRefresher writes: the vector it belongs to and its label values,
// n of the five used.
type costSample struct {
	vec    *prometheus.GaugeVec
	labels [5]string
	n      int
}

// NewCostRefresher builds a CostRefresher over the registry db and the engine
// database engine. m and logger must both be non-nil: a service that runs
// without instrumentation, or without the engine database, builds none.
func NewCostRefresher(db *store.Store, engine *costs.Store, m *Metrics, logger *slog.Logger,
	opts CostOptions,
) *CostRefresher {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &CostRefresher{db: db, engine: engine, m: m, logger: logger, opts: opts}
}

// Refresh reads the newest cost snapshot and the projects with cost alerts and
// writes the cost gauges, within refreshBudget:
//
//   - With no snapshot stored, every series this refresher wrote is deleted,
//     the label-free ones included, and the refresh returns nil.
//   - Every project with a budget gets tally_project_budget, the budget of the
//     month that contains now, and one tally_project_budget_warn_share per
//     share.
//   - When the newest snapshot belongs to the month that contains now, the
//     same projects get tally_project_cost_to_date: the total of the project's
//     statement, 0 without one, or for a meta-project or a partner the sum
//     over the members it has now.
//   - Every key costs.Trends returns gets the per-day, trend and factor
//     series, the factor being the project's own anomaly_factor where a
//     registry row of that key carries one. Above MaxProjects keys, those with
//     the highest last day are kept and the rest counted in
//     tally_cost_projects_dropped.
//   - The as-of and the minimum gauges are set.
//
// A cost_alerts member the schema refuses is skipped, and one warn line per
// refresh gives the count of the projects skipped and the id of the first.
//
// Every read happens before any gauge is written, so a refresh that fails, on
// the engine database or on the registry, returns its error and touches no
// gauge. The values are written first and the vanished label sets removed
// after.
func (r *CostRefresher) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshBudget)
	defer cancel()

	view, stored, err := r.engine.ToDate(ctx)
	if err != nil {
		return fmt.Errorf("reading the cost snapshots: %w", err)
	}
	if !stored {
		r.apply(map[costSample]float64{})
		return nil
	}

	q := sqlcgen.New(r.db.Pool())
	rows, err := q.ListProjectsWithCostAlerts(ctx)
	if err != nil {
		return fmt.Errorf("listing the projects with cost alerts: %w", err)
	}
	alerted, skipped, firstSkipped := parseCostAlerts(rows)

	now := r.opts.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	toDate := view.Newest.PeriodFrom.Equal(month)

	var members map[uuid.UUID][]string
	if toDate {
		if members, err = r.virtualMembers(ctx, q, alerted, now); err != nil {
			return err
		}
	}

	next := map[costSample]float64{}
	currency := snapshotCurrency(view.Newest)
	for _, p := range alerted {
		if p.config.Budget == nil {
			continue
		}
		budget := p.config.Budget
		next[sample(r.m.projectBudget, p.row.Cloud, p.row.ExternalID)] = money.Sample(budget.For(month))
		for _, share := range budget.WarnAt {
			next[sample(r.m.projectBudgetShare, p.row.Cloud, p.row.ExternalID,
				strconv.FormatFloat(share, 'f', -1, 64))] = share
		}
		if !toDate {
			continue
		}
		keys := []string{statements.Key(p.row.Cloud, p.row.ExternalID)}
		if project.IsVirtualPlatform(p.row.Platform) {
			keys = members[p.row.ID]
		}
		total := decimal.Zero
		for _, key := range keys {
			total = total.Add(view.Newest.Totals[key].Amount)
		}
		next[sample(r.m.projectCostToDate, p.row.Cloud, p.row.ExternalID, currency)] = money.Sample(total)
	}

	factors := make(map[string]float64, len(alerted))
	for _, p := range alerted {
		if p.config.AnomalyFactor != nil {
			factors[statements.Key(p.row.Cloud, p.row.ExternalID)] = *p.config.AnomalyFactor
		}
	}
	trends, dropped := keepHighest(costs.Trends(view), r.opts.MaxProjects)
	for _, trend := range trends {
		next[sample(r.m.projectCostPerDay, trend.Cloud, trend.ProjectID, trend.Currency)] = money.Sample(trend.LastDay)
		next[sample(r.m.projectCostTrend, trend.Cloud, trend.ProjectID, trend.Currency)] = money.Sample(trend.Mean)
		factor, ok := factors[trend.Key]
		if !ok {
			factor = r.opts.AnomalyFactor
		}
		next[sample(r.m.projectAnomalyFactor, trend.Cloud, trend.ProjectID)] = factor
	}
	next[sample(r.m.costProjectsDropped)] = float64(dropped)
	next[sample(r.m.costToDateAsOf)] = float64(view.Newest.AsOf.Unix())
	next[sample(r.m.anomalyMinDailyCost)] = r.opts.MinDailyCost

	if skipped > 0 {
		r.logger.Warn("skipping cost alerts the schema refuses",
			"projects", skipped, "first_project", firstSkipped.String())
	}
	r.apply(next)
	return nil
}

// Run refreshes once and then on every tick of interval, until ctx is done,
// the way Refresher.Run does. A refresh that fails is logged at warn level and
// the gauges keep what the last successful one wrote.
func (r *CostRefresher) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.Refresh(ctx); err != nil {
			r.logger.Warn("could not refresh the cost gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// alertedProject is one registry row with the cost alerts it carries.
type alertedProject struct {
	row    sqlcgen.ListProjectsWithCostAlertsRow
	config costalert.Config
}

// parseCostAlerts reads the member of every row, and counts the rows whose
// member the schema refuses, naming the first.
func parseCostAlerts(rows []sqlcgen.ListProjectsWithCostAlertsRow) ([]alertedProject, int, uuid.UUID) {
	alerted := make([]alertedProject, 0, len(rows))
	skipped, first := 0, uuid.Nil
	for _, row := range rows {
		config, _, err := costalert.FromMetadata(row.Metadata)
		if err != nil {
			if skipped == 0 {
				first = row.ID
			}
			skipped++
			continue
		}
		alerted = append(alerted, alertedProject{row: row, config: config})
	}
	return alerted, skipped, first
}

// virtualMembers reads the statement keys of the members each meta-project and
// partner with a budget has at now.
func (r *CostRefresher) virtualMembers(ctx context.Context, q *sqlcgen.Queries, alerted []alertedProject,
	now time.Time,
) (map[uuid.UUID][]string, error) {
	var targets []uuid.UUID
	for _, p := range alerted {
		if p.config.Budget != nil && project.IsVirtualPlatform(p.row.Platform) {
			targets = append(targets, p.row.ID)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	rows, err := q.ListMembersOfTargetsValidAt(ctx, sqlcgen.ListMembersOfTargetsValidAtParams{
		TargetIds: targets,
		At:        pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("listing the members of the virtual projects with a budget: %w", err)
	}
	members := make(map[uuid.UUID][]string, len(targets))
	for _, row := range rows {
		members[row.TargetID] = append(members[row.TargetID], statements.Key(row.Cloud, row.ExternalID))
	}
	return members, nil
}

// snapshotCurrency is the currency the totals of a snapshot are in. One
// pricing model rates a period, so they share one; a snapshot without totals
// has none, and the label is then empty.
func snapshotCurrency(snap costs.Snapshot) string {
	for _, total := range snap.Totals {
		return total.Currency
	}
	return ""
}

// keepHighest keeps the limit trends with the highest last day and returns how
// many it left out. Ties are broken by key, so the same input keeps the same
// projects. It sorts trends in place.
func keepHighest(trends []costs.Trend, limit int) ([]costs.Trend, int) {
	if len(trends) <= limit {
		return trends, 0
	}
	slices.SortFunc(trends, func(a, b costs.Trend) int {
		if c := b.LastDay.Cmp(a.LastDay); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return trends[:limit], len(trends) - limit
}

// sample names one series of vec.
func sample(vec *prometheus.GaugeVec, labels ...string) costSample {
	s := costSample{vec: vec, n: len(labels)}
	copy(s.labels[:], labels)
	return s
}

// apply writes next over what the last refresh wrote, and keeps it as what
// the next refresh writes over.
func (r *CostRefresher) apply(next map[costSample]float64) {
	writeSamples(r.written, next)
	r.written = next
}

// writeSamples writes next and then deletes every series of written that next
// does not hold. CostRefresher and UnattachedRefresher write their gauges
// through it.
func writeSamples(written, next map[costSample]float64) {
	for s, value := range next {
		s.vec.WithLabelValues(s.labels[:s.n]...).Set(value)
	}
	for s := range written {
		if _, ok := next[s]; !ok {
			s.vec.DeleteLabelValues(s.labels[:s.n]...)
		}
	}
}
