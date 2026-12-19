package instanceusage

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// daySeconds is how many seconds a day has, the whole a share of time above a
// threshold is taken of.
const daySeconds = 86400

// LoadThresholds are the shares of its size an instance's CPU and memory have
// to be above for a five-minute step to count as time at the limit. They are
// set per deployment and counted when a day is measured, so a day counts only
// under the thresholds it was measured with.
type LoadThresholds struct{ CPUPercent, MemoryPercent float64 }

// LoadFilter selects the instances at the limit. A nil Cloud or ProjectID
// filters nothing. The window of a cloud is the last Days full UTC days that
// end with the newest day it is measured for, and an instance is at the limit
// when its time above one of the Thresholds over the counted days of the window
// is longer than MinSeconds.
type LoadFilter struct {
	Cloud, ProjectID *string
	Days             int
	MinSeconds       int64
	Thresholds       LoadThresholds
}

// LoadedInstance is one instance at the limit.
type LoadedInstance struct {
	Cloud, ProjectID, ResourceID, State string
	// Flavor, VCPUs and RAMGB are the members of the size the instance last
	// reported, nil where the member is missing or not a string and not a
	// number respectively.
	Flavor       *string
	VCPUs, RAMGB *decimal.Decimal
	// WindowFrom and WindowTo are the bounds of the window, the second
	// exclusive. CountedDays is how many of its days were measured under the
	// thresholds of the filter, and ActiveSeconds what the instance was active
	// on them.
	WindowFrom, WindowTo time.Time
	CountedDays          int
	ActiveSeconds        int64
	// The seconds above are summed over the counted days that hold a value, and
	// nil where none does. A share is the seconds above as a percentage of the
	// counted days, nil with the seconds.
	CPUSecondsAbove, MemorySecondsAbove *int64
	CPUSharePercent, MemorySharePercent *decimal.Decimal
	// The peaks are the busiest hour over the counted days as a share of the
	// size above, nil where no day holds one or the size names none.
	PeakCPUPercent, PeakMemoryPercent *decimal.Decimal
}

// LoadProjectSum is how many instances of one project are at the limit, each
// counted once: under Both when it is at the limit of CPU and memory, and
// otherwise under the one it is at the limit of.
type LoadProjectSum struct {
	Cloud, ProjectID  string
	CPU, Memory, Both int
}

// LoadWindow is the window of one cloud and how many of its days are counted.
type LoadWindow struct {
	Cloud string
	// From and To are the bounds of the window, the second exclusive.
	From, To    time.Time
	CountedDays int
}

// IOOrder is the rate IO ranks the instances of a project by.
type IOOrder string

// The two rates IO ranks by.
const (
	ByDisk    IOOrder = "disk"
	ByNetwork IOOrder = "network"
)

// IOInstance is one instance of the I/O ranking. The rates are bytes per
// second, the means over the measured days of the window that hold a value and
// the peaks the busiest hour of the window. Each is nil where no day holds a
// value.
type IOInstance struct {
	Cloud, ProjectID, ResourceID, State string
	Flavor                              *string
	// WindowFrom and WindowTo are the bounds of the window, the second
	// exclusive. MeasuredDays is how many of its days hold the mean the
	// ranking is ordered by.
	WindowFrom, WindowTo           time.Time
	MeasuredDays                   int
	MeanDiskBPS, PeakDiskBPS       *decimal.Decimal
	MeanNetworkBPS, PeakNetworkBPS *decimal.Decimal
}

// ProjectIO is the mean disk and network rate the instances of one project
// added up to on the newest measured day of its cloud, nil where no instance
// holds a value.
type ProjectIO struct {
	Cloud, ProjectID    string
	DiskBPS, NetworkBPS *decimal.Decimal
}

// Loaded returns at most limit instances at the limit after the key, ordered by
// cloud and resource id.
func (r *Report) Loaded(ctx context.Context, f LoadFilter, after *Key, limit int32) ([]LoadedInstance, error) {
	return r.load(ctx, f, after, pgtype.Int4{Int32: limit, Valid: true})
}

// LoadProjects counts the instances at the limit per cloud and project, ordered
// by cloud and project id. ErrTooManyInstances says that there are more than
// maxInstances of them. A maxInstances of zero or below bounds nothing.
func (r *Report) LoadProjects(ctx context.Context, f LoadFilter, maxInstances int) ([]LoadProjectSum, error) {
	var limit pgtype.Int4
	if maxInstances > 0 {
		limit = pgtype.Int4{Int32: int32(maxInstances) + 1, Valid: true}
	}
	loaded, err := r.load(ctx, f, nil, limit)
	if err != nil {
		return nil, err
	}
	if maxInstances > 0 && len(loaded) > maxInstances {
		return nil, ErrTooManyInstances
	}

	type project struct{ cloud, id string }
	sums := map[project]*LoadProjectSum{}
	for _, i := range loaded {
		key := project{i.Cloud, i.ProjectID}
		if sums[key] == nil {
			sums[key] = &LoadProjectSum{Cloud: i.Cloud, ProjectID: i.ProjectID}
		}
		cpu, memory := above(i.CPUSecondsAbove, f.MinSeconds), above(i.MemorySecondsAbove, f.MinSeconds)
		switch {
		case cpu && memory:
			sums[key].Both++
		case cpu:
			sums[key].CPU++
		default:
			sums[key].Memory++
		}
	}
	result := make([]LoadProjectSum, 0, len(sums))
	for _, sum := range sums {
		result = append(result, *sum)
	}
	slices.SortFunc(result, func(a, b LoadProjectSum) int {
		return cmp.Or(strings.Compare(a.Cloud, b.Cloud), strings.Compare(a.ProjectID, b.ProjectID))
	})
	return result, nil
}

// LoadWindows returns the window of every cloud that has a measured day,
// ordered by cloud, with the number of its days measured under the thresholds.
func (r *Report) LoadWindows(ctx context.Context, days int, t LoadThresholds) ([]LoadWindow, error) {
	params := sqlcgen.ListInstanceLoadWindowsParams{Days: int32(days)}
	if err := scanThresholds(t, &params.LoadCpuPercent, &params.LoadMemoryPercent); err != nil {
		return nil, fmt.Errorf("listing the counted days: %w", err)
	}
	rows, err := r.q.ListInstanceLoadWindows(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("listing the counted days: %w", err)
	}
	windows := make([]LoadWindow, len(rows))
	for i, row := range rows {
		windows[i] = LoadWindow{
			Cloud:       row.Cloud,
			From:        row.FromDay.Time,
			To:          row.ToDay.Time.AddDate(0, 0, 1),
			CountedDays: int(row.CountedDays),
		}
	}
	return windows, nil
}

// IO returns the first limit instances of one project ranked by the mean rate
// of by over the last days days up to the newest measured day of the cloud,
// busiest first and then by resource id. An instance without a day that holds
// that mean is left out.
func (r *Report) IO(
	ctx context.Context, cloud, projectID string, by IOOrder, days int, limit int32,
) ([]IOInstance, error) {
	if by != ByDisk && by != ByNetwork {
		return nil, fmt.Errorf("ranking the instances by I/O: unknown order %q", by)
	}
	rows, err := r.q.ListInstanceLoadIO(ctx, sqlcgen.ListInstanceLoadIOParams{
		Platform:     Platform,
		ResourceType: ResourceType,
		Cloud:        cloud,
		ProjectID:    projectID,
		By:           string(by),
		Days:         int32(days),
		PageSize:     limit,
	})
	if err != nil {
		return nil, fmt.Errorf("ranking the instances by I/O: %w", err)
	}
	instances := make([]IOInstance, len(rows))
	for i, row := range rows {
		instances[i] = IOInstance{
			Cloud:          row.Cloud,
			ProjectID:      row.ProjectID,
			ResourceID:     row.ResourceID,
			State:          row.State,
			Flavor:         flavorOf(row.Size),
			WindowFrom:     row.FromDay.Time,
			WindowTo:       row.ToDay.Time.AddDate(0, 0, 1),
			MeasuredDays:   int(row.MeasuredDays),
			MeanDiskBPS:    rounded(number(row.MeanDiskBps)),
			PeakDiskBPS:    number(row.PeakDiskBps),
			MeanNetworkBPS: rounded(number(row.MeanNetworkBps)),
			PeakNetworkBPS: number(row.PeakNetworkBps),
		}
	}
	return instances, nil
}

// NewestIO returns, for the newest measured day of every cloud, the mean disk
// and network rate of each project that had an instance on it, ordered by cloud
// and project id.
func (r *Report) NewestIO(ctx context.Context) ([]ProjectIO, error) {
	rows, err := r.q.ListInstanceLoadNewestDays(ctx)
	if err != nil {
		return nil, fmt.Errorf("summing the newest measured I/O: %w", err)
	}
	projects := make([]ProjectIO, len(rows))
	for i, row := range rows {
		projects[i] = ProjectIO{
			Cloud:      row.Cloud,
			ProjectID:  row.ProjectID,
			DiskBPS:    number(row.DiskBps),
			NetworkBPS: number(row.NetworkBps),
		}
	}
	return projects, nil
}

// load lists the instances at the limit after the key. A limit that is not
// valid returns all.
func (r *Report) load(ctx context.Context, f LoadFilter, after *Key, limit pgtype.Int4) ([]LoadedInstance, error) {
	params := sqlcgen.ListInstanceLoadParams{
		Platform:     Platform,
		ResourceType: ResourceType,
		Cloud:        optional(f.Cloud),
		ProjectID:    optional(f.ProjectID),
		Days:         int32(f.Days),
		MinSeconds:   f.MinSeconds,
		PageSize:     limit,
	}
	if err := scanThresholds(f.Thresholds, &params.LoadCpuPercent, &params.LoadMemoryPercent); err != nil {
		return nil, fmt.Errorf("listing the instance load: %w", err)
	}
	if after != nil {
		params.CursorCloud = pgtype.Text{String: after.Cloud, Valid: true}
		params.CursorResourceID = pgtype.Text{String: after.ResourceID, Valid: true}
	}
	rows, err := r.q.ListInstanceLoad(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("listing the instance load: %w", err)
	}

	instances := make([]LoadedInstance, len(rows))
	day := decimal.NewFromInt(daySeconds)
	for i, row := range rows {
		vcpus, ramGB := number(row.Vcpus), number(row.RamGb)
		cpu, memory := seconds(row.CpuSecondsAbove), seconds(row.MemorySecondsAbove)
		instances[i] = LoadedInstance{
			Cloud:              row.Cloud,
			ProjectID:          row.ProjectID,
			ResourceID:         row.ResourceID,
			State:              row.State,
			Flavor:             flavorOf(row.Size),
			VCPUs:              vcpus,
			RAMGB:              ramGB,
			WindowFrom:         row.FromDay.Time,
			WindowTo:           row.ToDay.Time.AddDate(0, 0, 1),
			CountedDays:        int(row.CountedDays),
			ActiveSeconds:      row.ActiveSeconds,
			CPUSecondsAbove:    cpu,
			MemorySecondsAbove: memory,
			CPUSharePercent:    percentOf(number(row.CpuSecondsAbove), int64(row.CountedDays), &day),
			MemorySharePercent: percentOf(number(row.MemorySecondsAbove), int64(row.CountedDays), &day),
			PeakCPUPercent:     percentOf(number(row.PeakVcpus), 1, vcpus),
			PeakMemoryPercent:  percentOf(number(row.PeakRamGb), 1, ramGB),
		}
	}
	return instances, nil
}

// scanThresholds sets the two thresholds as numerics. The shortest text that
// reads back as the float is what the operator wrote, so a stored threshold
// equal to it compares as equal.
func scanThresholds(t LoadThresholds, cpu, memory *pgtype.Numeric) error {
	for _, threshold := range []struct {
		into  *pgtype.Numeric
		value float64
	}{{cpu, t.CPUPercent}, {memory, t.MemoryPercent}} {
		if err := threshold.into.Scan(strconv.FormatFloat(threshold.value, 'f', -1, 64)); err != nil {
			return fmt.Errorf("reading the threshold %v: %w", threshold.value, err)
		}
	}
	return nil
}

// above reports whether seconds above a threshold are longer than the
// duration.
func above(seconds *int64, minSeconds int64) bool {
	return seconds != nil && *seconds > minSeconds
}

// seconds maps a stored sum of seconds to a number, nil for NULL.
func seconds(n pgtype.Numeric) *int64 {
	d := number(n)
	if d == nil {
		return nil
	}
	s := d.IntPart()
	return &s
}

// rounded rounds a rate as a usage quantity, nil for nil.
func rounded(d *decimal.Decimal) *decimal.Decimal {
	if d == nil {
		return nil
	}
	r := money.RoundQuantity(*d)
	return &r
}
