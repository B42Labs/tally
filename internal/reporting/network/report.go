package network

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// trafficBudget bounds both reads of Traffic, below the 60 s the server takes
// to write an answer.
const trafficBudget = 30 * time.Second

// day is the length of one UTC day.
const day = 24 * time.Hour

// Report judges the floating IPs and routers of the reporting database and
// reads the traffic of the instances behind them.
type Report struct {
	q        *sqlcgen.Queries
	engine   *costs.Store
	measured bool
}

// New builds the report over the reporting database q reads. engine is nil
// without an engine database, and the billed months are then empty. measured
// says whether the deployment measures the instances' traffic: without it,
// every bound resource older than the minimum is unmeasured, the daily series
// is empty, and no sent bytes or newest day are read, even where day rows of
// an earlier measurement remain.
func New(q *sqlcgen.Queries, engine *costs.Store, measured bool) *Report {
	return &Report{q: q, engine: engine, measured: measured}
}

// Filter selects the resources of the report. A nil Cloud, ProjectID, Kind or
// Finding filters nothing. A resource is judged against MinDays days that end
// at Now.
type Filter struct {
	Cloud, ProjectID *string
	Kind             *Kind
	// Finding selects one finding. Resources reads unbound and silent ones
	// without it, and Summary counts every finding whatever it holds.
	Finding *Finding
	MinDays int
	Now     time.Time
}

// Key is the last resource of the page before, which the next page starts
// after.
type Key struct {
	Cloud      string
	Kind       Kind
	ResourceID string
}

// Usage is one floating IP or router with its finding.
type Usage struct {
	Cloud      string
	Kind       Kind
	ResourceID string
	ProjectID  string
	Name       string
	Finding    Finding
	Bound      bool
	// BindingSince is the instant the resource was first listed bound or
	// unbound as it is.
	BindingSince time.Time
	// IdleSince is BindingSince for an unbound resource and, for a silent
	// one, the later of BindingSince and the end of LastActiveDay. It is nil
	// for the other findings.
	IdleSince *time.Time
	// LastActiveDay is the newest day since the binding on which one of the
	// instances behind the resource reached the idle network threshold, nil
	// where there is none.
	LastActiveDay *time.Time
	// Instances counts the instances the resource is judged by.
	Instances int
	// UnmeasuredPorts counts the ports behind the resource whose traffic
	// nothing measures.
	UnmeasuredPorts int
}

// Findings counts the resources of one kind by finding.
type Findings struct {
	Unbound, Silent, Unmeasured, Used int
}

// ProjectUsage is what the network of one project in one cloud adds up to.
type ProjectUsage struct {
	Cloud, ProjectID     string
	FloatingIPs, Routers Findings
	// SentBytes is what the instances of the project sent on the newest
	// measured day of the cloud, nil where none of them has a value.
	SentBytes *int64
}

// CloudUsage is what the projects of one cloud add up to.
type CloudUsage struct {
	Cloud                string
	FloatingIPs, Routers Findings
	// SentBytes is the sum of the projects' sent bytes, nil where every one
	// is nil.
	SentBytes *int64
	// ObservedAt is the instant of the cloud's last network listing, nil for
	// a cloud never listed.
	ObservedAt *time.Time
	// LastDay is the cloud's newest measured day, nil for a cloud without
	// one.
	LastDay *time.Time
}

// Summary holds the sums of the report per project and per cloud, each
// ordered by cloud and project id. Neither is nil.
type Summary struct {
	Projects []ProjectUsage
	Clouds   []CloudUsage
}

// TrafficDay is what the instances sent on one measured day on which there
// were any.
type TrafficDay struct {
	Day time.Time
	// SentBytes is the sum of the instances that have a value, nil where none
	// has one.
	SentBytes *int64
	// Instances counts the instances measured for the day, and
	// UnmeasuredInstances those of them without a value.
	Instances, UnmeasuredInstances int
}

// Resources returns at most limit resources of the report after the key,
// ordered by cloud, kind and resource id. Without a Finding in the filter it
// returns the unbound and silent ones.
func (r *Report) Resources(ctx context.Context, f Filter, after *Key, limit int32) ([]Usage, error) {
	findings := []string{string(Unbound), string(Silent)}
	if f.Finding != nil {
		findings = []string{string(*f.Finding)}
	}
	w := windowOf(f)
	params := sqlcgen.ListNetworkResourcesParams{
		Findings:     findings,
		PageSize:     limit,
		MinDays:      int32(f.MinDays),
		RecentFrom:   w.recentFrom,
		DefaultToDay: w.defaultToDay,
		Measured:     r.measured,
		Cloud:        optional(f.Cloud),
		JudgedBefore: w.judgedBefore,
		ProjectID:    optional(f.ProjectID),
		Kind:         optional((*string)(f.Kind)),
	}
	if after != nil {
		params.CursorCloud = pgtype.Text{String: after.Cloud, Valid: true}
		params.CursorKind = pgtype.Text{String: string(after.Kind), Valid: true}
		params.CursorResourceID = pgtype.Text{String: after.ResourceID, Valid: true}
	}
	rows, err := r.q.ListNetworkResources(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("listing the network usage: %w", err)
	}

	usages := make([]Usage, len(rows))
	for i, row := range rows {
		usages[i] = Usage{
			Cloud:           row.Cloud,
			Kind:            Kind(row.Kind),
			ResourceID:      row.ResourceID,
			ProjectID:       row.ProjectID,
			Name:            row.Name,
			Finding:         Finding(row.Finding),
			Bound:           row.Bound,
			BindingSince:    row.BindingSince.Time,
			IdleSince:       instant(row.IdleSince),
			LastActiveDay:   date(row.LastActiveDay),
			Instances:       int(row.Instances),
			UnmeasuredPorts: int(row.UnmeasuredPorts),
		}
	}
	return usages, nil
}

// Summary counts the resources of every project by kind and finding, beside
// what its instances sent on the cloud's newest measured day, and adds the
// projects up per cloud. Kind and Finding of the filter are not read.
//
// Without a ProjectID, Clouds lists every observed or measured cloud the
// filter admits, one without a project with zeros. With one, Clouds lists the
// clouds in which that project has an entry, summed over it alone.
func (r *Report) Summary(ctx context.Context, f Filter) (Summary, error) {
	w := windowOf(f)
	rows, err := r.q.SummarizeNetworkUsage(ctx, sqlcgen.SummarizeNetworkUsageParams{
		Measured:     r.measured,
		Cloud:        optional(f.Cloud),
		DefaultToDay: w.defaultToDay,
		MinDays:      int32(f.MinDays),
		RecentFrom:   w.recentFrom,
		JudgedBefore: w.judgedBefore,
		ProjectID:    optional(f.ProjectID),
	})
	if err != nil {
		return Summary{}, fmt.Errorf("summing the network usage: %w", err)
	}

	sum := Summary{Projects: []ProjectUsage{}, Clouds: []CloudUsage{}}
	for _, row := range rows {
		if !row.HasEntry && f.ProjectID != nil {
			continue
		}
		// The rows come ordered by cloud, so a cloud's entries follow each
		// other.
		if n := len(sum.Clouds); n == 0 || sum.Clouds[n-1].Cloud != row.Cloud {
			sum.Clouds = append(sum.Clouds, CloudUsage{
				Cloud:      row.Cloud,
				ObservedAt: instant(row.ObservedAt),
				LastDay:    date(row.LastDay),
			})
		}
		if !row.HasEntry {
			continue
		}
		sent, err := bytesOf(row.SentBytes)
		if err != nil {
			return Summary{}, fmt.Errorf("summing the network usage: the sent bytes of %s in %s: %w",
				row.ProjectID, row.Cloud, err)
		}
		project := ProjectUsage{
			Cloud:     row.Cloud,
			ProjectID: row.ProjectID,
			FloatingIPs: Findings{
				Unbound:    int(row.FloatingIpsUnbound),
				Silent:     int(row.FloatingIpsSilent),
				Unmeasured: int(row.FloatingIpsUnmeasured),
				Used:       int(row.FloatingIpsUsed),
			},
			Routers: Findings{
				Unbound:    int(row.RoutersUnbound),
				Silent:     int(row.RoutersSilent),
				Unmeasured: int(row.RoutersUnmeasured),
				Used:       int(row.RoutersUsed),
			},
			SentBytes: sent,
		}
		sum.Projects = append(sum.Projects, project)

		cloud := &sum.Clouds[len(sum.Clouds)-1]
		cloud.FloatingIPs = cloud.FloatingIPs.Add(project.FloatingIPs)
		cloud.Routers = cloud.Routers.Add(project.Routers)
		cloud.SentBytes = AddBytes(cloud.SentBytes, sent)
	}
	return sum, nil
}

// Traffic returns what the instances of cloud, or of one project of it, sent
// on each day of a range, oldest first, and what the engine billed for their
// egress in every finished period that overlaps the range. A nil projectID
// reads the whole cloud. A day that is not measured, or on which there was no
// instance, has no entry.
//
// The range is the days days that end with the cloud's newest measured day,
// or with the UTC day before now where the cloud has none. A billed period is
// summed whole, also where it begins before the range or ends after it.
// Neither result is nil.
func (r *Report) Traffic(ctx context.Context, cloud string, projectID *string, days int,
	now time.Time,
) ([]TrafficDay, []costs.BilledQuantity, error) {
	ctx, cancel := context.WithTimeout(ctx, trafficBudget)
	defer cancel()

	toDay := utcDay(now).Add(-day)
	if r.measured {
		newest, err := r.q.GetNewestMeasuredDay(ctx, cloud)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the newest measured day of %s: %w", cloud, err)
		}
		if newest.Valid {
			toDay = newest.Time
		}
	}
	fromDay := toDay.AddDate(0, 0, 1-days)

	series := []TrafficDay{}
	if r.measured {
		rows, err := r.q.ListNetworkTraffic(ctx, sqlcgen.ListNetworkTrafficParams{
			ProjectID: optional(projectID),
			Cloud:     cloud,
			FromDay:   pgtype.Date{Time: fromDay, Valid: true},
			ToDay:     pgtype.Date{Time: toDay, Valid: true},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("listing the traffic of %s: %w", cloud, err)
		}
		for _, row := range rows {
			sent, err := bytesOf(row.SentBytes)
			if err != nil {
				return nil, nil, fmt.Errorf("listing the traffic of %s: the sent bytes of %s: %w",
					cloud, row.Day.Time.Format(time.DateOnly), err)
			}
			series = append(series, TrafficDay{
				Day:                 row.Day.Time,
				SentBytes:           sent,
				Instances:           int(row.Instances),
				UnmeasuredInstances: int(row.UnmeasuredInstances),
			})
		}
	}

	billed := []costs.BilledQuantity{}
	if r.engine != nil {
		var err error
		billed, err = r.engine.BilledQuantities(ctx, costs.QuantityFilter{
			Cloud:     cloud,
			ProjectID: projectID,
			From:      fromDay,
			To:        toDay.Add(day),
			Now:       now,
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return series, billed, nil
}

// window holds the instants a judgement is made against.
type window struct {
	// judgedBefore is Now minus MinDays days: a binding younger than it is
	// used.
	judgedBefore pgtype.Timestamptz
	// recentFrom is the UTC day of judgedBefore, the first day a window day
	// counts as measured on.
	recentFrom pgtype.Date
	// defaultToDay is the UTC day before Now, the last day of the window of a
	// cloud without a measured day.
	defaultToDay pgtype.Date
}

// windowOf derives the window instants of a filter.
func windowOf(f Filter) window {
	judgedBefore := f.Now.Add(-time.Duration(f.MinDays) * day)
	return window{
		judgedBefore: pgtype.Timestamptz{Time: judgedBefore, Valid: true},
		recentFrom:   pgtype.Date{Time: utcDay(judgedBefore), Valid: true},
		defaultToDay: pgtype.Date{Time: utcDay(f.Now).Add(-day), Valid: true},
	}
}

// Add returns the sum of two counts.
func (f Findings) Add(o Findings) Findings {
	return Findings{
		Unbound:    f.Unbound + o.Unbound,
		Silent:     f.Silent + o.Silent,
		Unmeasured: f.Unmeasured + o.Unmeasured,
		Used:       f.Used + o.Used,
	}
}

// AddBytes returns the sum of two optional byte counts, nil where both are
// nil. A nil count adds nothing to the other.
func AddBytes(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	var total int64
	if a != nil {
		total = *a
	}
	if b != nil {
		total += *b
	}
	return &total
}

// utcDay is the midnight that begins the UTC day of t.
func utcDay(t time.Time) time.Time {
	return t.UTC().Truncate(day)
}

// bytesOf reads a whole number of bytes, nil for NULL.
func bytesOf(n pgtype.Numeric) (*int64, error) {
	if !n.Valid {
		return nil, nil
	}
	v, err := n.Int64Value()
	if err != nil {
		return nil, err
	}
	return &v.Int64, nil
}

// instant maps a nullable timestamp to a pointer, nil for NULL.
func instant(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

// date maps a nullable date to a pointer, nil for NULL.
func date(d pgtype.Date) *time.Time {
	if !d.Valid {
		return nil
	}
	return &d.Time
}

// optional maps a filter to the query parameter: nil is NULL, which the query
// reads as every value.
func optional(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}
