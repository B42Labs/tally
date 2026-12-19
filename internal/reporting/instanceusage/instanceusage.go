// Package instanceusage reports the OpenStack instances that reserve more than
// they use: the ones that did nothing over a window of days, the ones a smaller
// flavor would have carried, and the ones the metrics store holds too little of
// to judge. Package measure, below it, stores what each instance consumed as
// one row per instance and day. This package loads the MetricsQL expressions
// the measurement runs, judges the stored days against the thresholds of a
// request, and joins the findings with what the engine rated of them. It is the
// one place that knows the platform, the resource type and the two states the
// report is built on.
//
// The same rows carry a second report, the instances at the limit of their
// size: the ones whose CPU or memory stayed above the load thresholds of the
// deployment for longer than a duration within the window, and the instances of
// a project ranked by their disk and network rate. It reads no cost.
//
// The report reads and does not act. Stopping or resizing an instance stays
// with the project that owns it.
package instanceusage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// The platform, the resource type and the two states the report is about. An
// instance consumes while it is active and nothing while it is shut off, and no
// other state makes it a candidate of the report.
const (
	Platform     = "openstack"
	ResourceType = "instance"
	ActiveState  = "active"
	ShutoffState = "shutoff"
)

// priceBatch is how many instances one call of costs.WindowCosts prices.
const priceBatch = 1000

// ErrTooManyInstances is what Projects returns once the report holds more
// instances than its bound.
var ErrTooManyInstances = errors.New("more instances than one sum reads")

// Finding is what the report says of an instance. It is one of the three names
// ListInstanceUsageFindings answers.
type Finding string

const (
	// Idle is an instance that was shut off over the whole window, or whose
	// busiest hour of CPU, network and disk stayed below the idle thresholds.
	Idle Finding = "idle"
	// Oversized is an instance that is not idle and whose busiest hour of CPU
	// and of memory stayed below the oversized thresholds.
	Oversized Finding = "oversized"
	// Unmeasured is an instance that might be either and that the metrics store
	// holds too little of to say so.
	Unmeasured Finding = "unmeasured"
)

// Report reads the instance usage.
type Report struct {
	q      *sqlcgen.Queries
	engine *costs.Store
}

// New builds the report over the reporting database q reads. engine is nil
// without an engine database, and every cost is then empty.
func New(q *sqlcgen.Queries, engine *costs.Store) *Report {
	return &Report{q: q, engine: engine}
}

// Thresholds are the values the busiest hour of an instance has to stay below.
// The percentages are shares of the size the instance has today, or of the size
// it had on a day of the window where that was smaller, and the rates are bytes
// per second in both directions together.
type Thresholds struct {
	IdleCPUPercent, IdleNetworkBPS, IdleDiskBPS float64
	OversizedCPUPercent, OversizedMemoryPercent float64
}

// Filter selects the instances of the report. A nil Cloud or ProjectID filters
// nothing, and a nil Finding selects the idle and the oversized ones. The
// window of a cloud is the last Days full UTC days that end with the newest day
// it is measured for. Now bounds the runs the cost is read from.
type Filter struct {
	Cloud, ProjectID *string
	Finding          *Finding
	Days             int
	Thresholds       Thresholds
	Now              time.Time
}

// Key is the last instance of the page before, which the next page starts
// after.
type Key struct{ Cloud, ResourceID string }

// Instance is one instance of the report.
type Instance struct {
	Cloud, ProjectID, ResourceID string
	Finding                      Finding
	State                        string
	// Flavor, VCPUs and RAMGB are the members of the size the instance last
	// reported, nil where the member is missing or not a string and not a
	// number respectively.
	Flavor       *string
	VCPUs, RAMGB *decimal.Decimal
	// WindowFrom and WindowTo are the bounds of the window, the second
	// exclusive. MeasuredDays is how many of its days are measured.
	WindowFrom, WindowTo          time.Time
	MeasuredDays                  int
	ActiveSeconds, ShutoffSeconds int64
	// The means are over the measured days that hold a value, where a day the
	// instance was shut off counts as zero. The peaks are the busiest hour of
	// the window. Both are shares of the size above. Each is nil where no day
	// holds a value or the size names none.
	MeanCPUPercent, PeakCPUPercent, MeanMemoryPercent, PeakMemoryPercent *decimal.Decimal
	PeakNetworkBPS, PeakDiskBPS                                          *decimal.Decimal
	// Cost is what the engine rated of the instance within the window.
	Cost costs.StateRunCost
}

// FindingSum is what the instances of one project with one finding add up to.
type FindingSum struct {
	Instances int
	// VCPUs and RAMGB are the sums of the sizes that carry the member.
	VCPUs, RAMGB decimal.Decimal
	// Costs holds one sum per currency, ordered by currency, and is never nil.
	Costs []costs.Amount
}

// ProjectSum is what the report finds in one project.
type ProjectSum struct {
	Cloud, ProjectID string
	Idle, Oversized  FindingSum
	// Unmeasured is how many instances of the project could not be judged.
	Unmeasured int
}

// DaySums is what the instances of one project reserved and used on one day, as
// means over the day. An instance that misses one of the two used values is
// counted in Unmeasured, its reserved capacity is in the sums, and the used
// value it does have is too.
type DaySums struct {
	Instances, Unmeasured    int
	ReservedVCPUs, UsedVCPUs decimal.Decimal
	ReservedRAMGB, UsedRAMGB decimal.Decimal
}

// TrendDay is one day of one project.
type TrendDay struct {
	// Day is the instant the day starts at.
	Day time.Time
	DaySums
}

// NewestDay is the newest day one cloud is measured for.
type NewestDay struct {
	Cloud string
	// Day is the instant the day starts at.
	Day time.Time
	// Projects holds the sums of every project with an instance on that day, by
	// project id.
	Projects map[string]DaySums
}

// Instances returns at most limit instances of the report after the key,
// ordered by cloud and resource id, each priced.
func (r *Report) Instances(ctx context.Context, f Filter, after *Key, limit int32) ([]Instance, error) {
	findings := []Finding{Idle, Oversized}
	if f.Finding != nil {
		findings = []Finding{*f.Finding}
	}
	instances, err := r.find(ctx, f, findings, after, pgtype.Int4{Int32: limit, Valid: true})
	if err != nil {
		return nil, err
	}
	if err := r.price(ctx, instances, f.Now); err != nil {
		return nil, err
	}
	return instances, nil
}

// Projects sums the report per cloud and project: the idle and the oversized
// instances with their sizes and their cost, and the number of unmeasured ones.
// It does not read f.Finding. The result is ordered by cloud and project id.
//
// The findings are judged by one query, whatever their number.
// ErrTooManyInstances says that there are more than maxInstances of them, and
// the engine database is then not read. A maxInstances of zero or below bounds
// nothing.
func (r *Report) Projects(ctx context.Context, f Filter, maxInstances int) ([]ProjectSum, error) {
	var limit pgtype.Int4
	if maxInstances > 0 {
		limit = pgtype.Int4{Int32: int32(maxInstances) + 1, Valid: true}
	}
	found, err := r.find(ctx, f, []Finding{Idle, Oversized, Unmeasured}, nil, limit)
	if err != nil {
		return nil, err
	}
	if maxInstances > 0 && len(found) > maxInstances {
		return nil, ErrTooManyInstances
	}

	type project struct{ cloud, id string }
	sums := map[project]*ProjectSum{}
	of := func(i Instance) *ProjectSum {
		key := project{i.Cloud, i.ProjectID}
		if sums[key] == nil {
			sums[key] = &ProjectSum{Cloud: i.Cloud, ProjectID: i.ProjectID}
		}
		return sums[key]
	}
	// What could not be judged is counted and not priced.
	var judged []Instance
	for _, i := range found {
		if i.Finding == Unmeasured {
			of(i).Unmeasured++
			continue
		}
		judged = append(judged, i)
	}
	if err := r.price(ctx, judged, f.Now); err != nil {
		return nil, err
	}

	type finding struct {
		project
		finding Finding
	}
	amounts := map[finding]map[string]decimal.Decimal{}
	for _, i := range judged {
		sum := &of(i).Idle
		if i.Finding == Oversized {
			sum = &of(i).Oversized
		}
		sum.Instances++
		if i.VCPUs != nil {
			sum.VCPUs = sum.VCPUs.Add(*i.VCPUs)
		}
		if i.RAMGB != nil {
			sum.RAMGB = sum.RAMGB.Add(*i.RAMGB)
		}
		key := finding{project{i.Cloud, i.ProjectID}, i.Finding}
		if amounts[key] == nil {
			amounts[key] = map[string]decimal.Decimal{}
		}
		for _, a := range i.Cost.Amounts {
			amounts[key][a.Currency] = amounts[key][a.Currency].Add(a.Amount)
		}
	}

	result := make([]ProjectSum, 0, len(sums))
	for key, sum := range sums {
		sum.Idle.Costs = costs.SortedAmounts(amounts[finding{key, Idle}])
		sum.Oversized.Costs = costs.SortedAmounts(amounts[finding{key, Oversized}])
		result = append(result, *sum)
	}
	slices.SortFunc(result, func(a, b ProjectSum) int {
		return cmp.Or(strings.Compare(a.Cloud, b.Cloud), strings.Compare(a.ProjectID, b.ProjectID))
	})
	return result, nil
}

// Trend returns what the instances of one project reserved and used on each
// measured day among the last days days up to the newest one its cloud is
// measured for, oldest first. A day on which the project had no instance is
// left out. It is empty, never nil, for a project the rows do not know.
func (r *Report) Trend(ctx context.Context, cloud, projectID string, days int) ([]TrendDay, error) {
	rows, err := r.q.ListInstanceUsageTrend(ctx, sqlcgen.ListInstanceUsageTrendParams{
		Cloud: cloud, ProjectID: projectID, Days: int32(days),
	})
	if err != nil {
		return nil, fmt.Errorf("listing the instance usage per day: %w", err)
	}
	trend := make([]TrendDay, len(rows))
	for i, row := range rows {
		trend[i] = TrendDay{Day: row.Day.Time, DaySums: DaySums{
			Instances:     int(row.Instances),
			Unmeasured:    int(row.UnmeasuredInstances),
			ReservedVCPUs: summed(row.ReservedVcpus),
			UsedVCPUs:     summed(row.UsedVcpus),
			ReservedRAMGB: summed(row.ReservedRamGb),
			UsedRAMGB:     summed(row.UsedRamGb),
		}}
	}
	return trend, nil
}

// NewestDays returns the newest measured day of every cloud, ordered by cloud,
// with the sums Trend gives of it for each of its projects.
func (r *Report) NewestDays(ctx context.Context) ([]NewestDay, error) {
	rows, err := r.q.ListInstanceUsageNewestDays(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the newest measured days: %w", err)
	}
	var newest []NewestDay
	for _, row := range rows {
		if len(newest) == 0 || newest[len(newest)-1].Cloud != row.Cloud {
			newest = append(newest, NewestDay{Cloud: row.Cloud, Day: row.Day.Time, Projects: map[string]DaySums{}})
		}
		// A cloud without an instance on the day has one row without a project.
		if !row.ProjectID.Valid {
			continue
		}
		newest[len(newest)-1].Projects[row.ProjectID.String] = DaySums{
			Instances:     int(row.Instances),
			Unmeasured:    int(row.UnmeasuredInstances),
			ReservedVCPUs: summed(row.ReservedVcpus),
			UsedVCPUs:     summed(row.UsedVcpus),
			ReservedRAMGB: summed(row.ReservedRamGb),
			UsedRAMGB:     summed(row.UsedRamGb),
		}
	}
	return newest, nil
}

// find judges the instances of the filter and returns the ones with one of the
// findings after the key, unpriced. A limit that is not valid returns all.
func (r *Report) find(
	ctx context.Context, f Filter, findings []Finding, after *Key, limit pgtype.Int4,
) ([]Instance, error) {
	names := make([]string, len(findings))
	for i, finding := range findings {
		names[i] = string(finding)
	}
	params := sqlcgen.ListInstanceUsageFindingsParams{
		Platform:     Platform,
		ResourceType: ResourceType,
		ActiveState:  ActiveState,
		ShutoffState: ShutoffState,
		Cloud:        optional(f.Cloud),
		ProjectID:    optional(f.ProjectID),
		Days:         int32(f.Days),
		Findings:     names,
		PageSize:     limit,
	}
	for _, threshold := range []struct {
		into  *pgtype.Numeric
		value float64
	}{
		{&params.IdleCpuPercent, f.Thresholds.IdleCPUPercent},
		{&params.IdleNetworkBps, f.Thresholds.IdleNetworkBPS},
		{&params.IdleDiskBps, f.Thresholds.IdleDiskBPS},
		{&params.OversizedCpuPercent, f.Thresholds.OversizedCPUPercent},
		{&params.OversizedMemoryPercent, f.Thresholds.OversizedMemoryPercent},
	} {
		// The shortest text that reads back as the float is what the operator
		// or the client wrote, so a peak equal to it compares as equal.
		if err := threshold.into.Scan(strconv.FormatFloat(threshold.value, 'f', -1, 64)); err != nil {
			return nil, fmt.Errorf("reading the threshold %v: %w", threshold.value, err)
		}
	}
	if after != nil {
		params.CursorCloud = pgtype.Text{String: after.Cloud, Valid: true}
		params.CursorResourceID = pgtype.Text{String: after.ResourceID, Valid: true}
	}
	rows, err := r.q.ListInstanceUsageFindings(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("listing the instance usage findings: %w", err)
	}

	instances := make([]Instance, len(rows))
	for i, row := range rows {
		vcpus, ramGB := number(row.Vcpus), number(row.RamGb)
		instances[i] = Instance{
			Cloud:             row.Cloud,
			ProjectID:         row.ProjectID,
			ResourceID:        row.ResourceID,
			Finding:           Finding(row.Finding),
			State:             row.State,
			Flavor:            flavorOf(row.Size),
			VCPUs:             vcpus,
			RAMGB:             ramGB,
			WindowFrom:        row.FromDay.Time,
			WindowTo:          row.ToDay.Time.AddDate(0, 0, 1),
			MeasuredDays:      int(row.MeasuredDays),
			ActiveSeconds:     row.ActiveSeconds,
			ShutoffSeconds:    row.ShutoffSeconds,
			MeanCPUPercent:    percentOf(number(row.UsedVcpus), row.UsedVcpusDays, vcpus),
			PeakCPUPercent:    percentOf(number(row.PeakVcpus), 1, vcpus),
			MeanMemoryPercent: percentOf(number(row.UsedRamGb), row.UsedRamGbDays, ramGB),
			PeakMemoryPercent: percentOf(number(row.PeakRamGb), 1, ramGB),
			PeakNetworkBPS:    number(row.PeakNetworkBps),
			PeakDiskBPS:       number(row.PeakDiskBps),
			Cost:              costs.StateRunCost{Amounts: []costs.Amount{}},
		}
	}
	return instances, nil
}

// price sets the cost of every instance over its window, priceBatch windows a
// call. Without an engine database every cost stays empty and nothing is read.
func (r *Report) price(ctx context.Context, instances []Instance, now time.Time) error {
	if r.engine == nil {
		return nil
	}
	for chunk := range slices.Chunk(instances, priceBatch) {
		windows := make([]costs.ResourceWindow, len(chunk))
		for i, v := range chunk {
			windows[i] = costs.ResourceWindow{
				Cloud: v.Cloud, ResourceID: v.ResourceID, From: v.WindowFrom, To: v.WindowTo,
			}
		}
		priced, err := r.engine.WindowCosts(ctx, ResourceType, windows, now)
		if err != nil {
			return fmt.Errorf("pricing the instances: %w", err)
		}
		for i := range chunk {
			chunk[i].Cost = priced[i]
		}
	}
	return nil
}

// percentOf is the mean of a sum over days as a percentage of a size, rounded
// as a usage quantity. It is nil where there is no value to share or nothing to
// share it by.
func percentOf(sum *decimal.Decimal, days int64, size *decimal.Decimal) *decimal.Decimal {
	if sum == nil || days == 0 || size == nil || size.Sign() <= 0 {
		return nil
	}
	whole := size.Mul(decimal.NewFromInt(days))
	percent := money.RoundQuantity(money.Div(sum.Mul(decimal.NewFromInt(100)), whole))
	return &percent
}

// flavorOf reads the flavor member of an instance's size, nil where it is
// missing or not a string.
func flavorOf(raw []byte) *string {
	var size map[string]any
	if err := json.Unmarshal(raw, &size); err != nil {
		return nil
	}
	if flavor, ok := size["flavor"].(string); ok {
		return &flavor
	}
	return nil
}

// number maps a stored numeric to a decimal, nil for NULL.
func number(n pgtype.Numeric) *decimal.Decimal {
	if !n.Valid || n.NaN || n.InfinityModifier != pgtype.Finite {
		return nil
	}
	d := decimal.NewFromBigInt(n.Int, n.Exp)
	return &d
}

// summed is a stored sum as a decimal. The queries coalesce it, so it is a
// number.
func summed(n pgtype.Numeric) decimal.Decimal {
	if d := number(n); d != nil {
		return *d
	}
	return decimal.Zero
}

// optional maps a filter to the query parameter: nil is NULL, which the query
// reads as every value.
func optional(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}
