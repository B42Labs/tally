package httpapi

import (
	"errors"
	"math"
	"net/http"

	"github.com/oapi-codegen/runtime/types"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
)

// The details the three instance usage operations answer with.
const (
	// noInstanceUsageDetail answers every operation of a deployment that sets
	// no TALLY_REPORTING_VM_URL.
	noInstanceUsageDetail = "this deployment measures no instance usage"
	// instanceUsageDetail answers every failure a caller can do nothing about.
	instanceUsageDetail = "the instance usage could not be read"
	// tooManyInstancesDetail answers a sum above the bound, and names what the
	// caller changes to get through.
	tooManyInstancesDetail = "more instances match than one sum reads; " +
		"narrow the request by cloud or project_id"
)

// maxInstanceUsageSum is how many instances the per-project sums read at most,
// for the reason maxUnattachedVolumeSum names.
const maxInstanceUsageSum = 10000

// instanceUsageCursorKeys is how many parts the list's cursor holds: the cloud
// and the resource id it is ordered by.
const instanceUsageCursorKeys = 2

// instanceUsageTrendDays is how many days the trend reaches back when a request
// names none, the default the contract states.
const instanceUsageTrendDays = 30

// ListInstanceUsage answers one page of the instances that reserve more than
// they use, each with what the engine rated of it within its window.
func (s *server) ListInstanceUsage(w http.ResponseWriter, r *http.Request, params ListInstanceUsageParams) {
	if !s.servesInstanceUsage(w) {
		return
	}
	ctx := r.Context()

	var after *instanceusage.Key
	if params.Cursor != nil {
		keys, err := decodeCursor(*params.Cursor, instanceUsageCursorKeys)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &instanceusage.Key{Cloud: keys[0], ResourceID: keys[1]}
	}
	f, ok := s.instanceUsageFilter(w, ListInstanceUsageProjectsParams{
		Cloud: params.Cloud, ProjectId: params.ProjectId, Days: params.Days,
		IdleCpuPercent: params.IdleCpuPercent, IdleNetworkBps: params.IdleNetworkBps,
		IdleDiskBps: params.IdleDiskBps, OversizedCpuPercent: params.OversizedCpuPercent,
		OversizedMemoryPercent: params.OversizedMemoryPercent,
	})
	if !ok {
		return
	}
	if params.Finding != nil {
		finding := instanceusage.Finding(*params.Finding)
		f.Finding = &finding
	}

	limit := pageLimit(params.Limit)
	instances, err := s.instanceUsage.Instances(ctx, f, after, int32(limit)+1)
	if err != nil {
		writeInternal(ctx, w, "listing the instance usage", err, instanceUsageDetail)
		return
	}

	instances, more := trimPage(instances, limit)
	items := make([]InstanceUsage, len(instances))
	for i, v := range instances {
		items[i] = InstanceUsage{
			Cloud:             v.Cloud,
			ProjectId:         v.ProjectID,
			ResourceId:        v.ResourceID,
			Finding:           InstanceUsageFinding(v.Finding),
			State:             v.State,
			Flavor:            v.Flavor,
			Vcpus:             optionalQuantity(v.VCPUs),
			RamGb:             optionalQuantity(v.RAMGB),
			WindowFrom:        v.WindowFrom,
			WindowTo:          v.WindowTo,
			MeasuredDays:      v.MeasuredDays,
			ActiveSeconds:     v.ActiveSeconds,
			ShutoffSeconds:    v.ShutoffSeconds,
			MeanCpuPercent:    optionalQuantity(v.MeanCPUPercent),
			PeakCpuPercent:    optionalQuantity(v.PeakCPUPercent),
			MeanMemoryPercent: optionalQuantity(v.MeanMemoryPercent),
			PeakMemoryPercent: optionalQuantity(v.PeakMemoryPercent),
			PeakNetworkBps:    optionalQuantity(v.PeakNetworkBPS),
			PeakDiskBps:       optionalQuantity(v.PeakDiskBPS),
			Costs:             stateRunAmounts(v.Cost.Amounts),
			CostThrough:       v.Cost.Through,
		}
	}

	list := InstanceUsageList{Items: items, Days: f.Days, Thresholds: thresholdsOf(f.Thresholds), AsOf: f.Now}
	if more {
		last := instances[len(instances)-1]
		cursor := encodeCursor([]string{last.Cloud, last.ResourceID})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// ListInstanceUsageProjects answers what the instances that reserve more than
// they use add up to per cloud and project.
func (s *server) ListInstanceUsageProjects(
	w http.ResponseWriter, r *http.Request, params ListInstanceUsageProjectsParams,
) {
	if !s.servesInstanceUsage(w) {
		return
	}
	ctx := r.Context()

	f, ok := s.instanceUsageFilter(w, params)
	if !ok {
		return
	}
	sums, err := s.instanceUsage.Projects(ctx, f, maxInstanceUsageSum)
	if errors.Is(err, instanceusage.ErrTooManyInstances) {
		// The bound being hit at all is an operational signal, and the
		// response says nothing about the request that hit it.
		Logger(ctx).Warn("refusing an instance usage sum above the bound",
			"cloud", params.Cloud, "project_id", params.ProjectId, "days", f.Days,
			"bound", maxInstanceUsageSum)
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeResultTooLarge,
			"Result too large", tooManyInstancesDetail)
		return
	}
	if err != nil {
		writeInternal(ctx, w, "summing the instance usage", err, instanceUsageDetail)
		return
	}

	items := make([]InstanceUsageProject, len(sums))
	for i, sum := range sums {
		items[i] = InstanceUsageProject{
			Cloud:      sum.Cloud,
			ProjectId:  sum.ProjectID,
			Idle:       findingSumOf(sum.Idle),
			Oversized:  findingSumOf(sum.Oversized),
			Unmeasured: sum.Unmeasured,
		}
	}
	writeJSON(w, InstanceUsageProjectList{
		Items: items, Days: f.Days, Thresholds: thresholdsOf(f.Thresholds), AsOf: f.Now,
	})
}

// GetInstanceUsageTrend answers what the instances of one project reserved and
// used on each measured day.
func (s *server) GetInstanceUsageTrend(w http.ResponseWriter, r *http.Request, params GetInstanceUsageTrendParams) {
	if !s.servesInstanceUsage(w) {
		return
	}
	ctx := r.Context()

	days := instanceUsageTrendDays
	if params.Days != nil {
		days = *params.Days
	}
	trend, err := s.instanceUsage.Trend(ctx, params.Cloud, params.ProjectId, days)
	if err != nil {
		writeInternal(ctx, w, "reading the instance usage per day", err, instanceUsageDetail)
		return
	}

	items := make([]InstanceUsageTrendDay, len(trend))
	for i, day := range trend {
		items[i] = InstanceUsageTrendDay{
			Day:                 types.Date{Time: day.Day},
			Instances:           day.Instances,
			UnmeasuredInstances: day.Unmeasured,
			ReservedVcpus:       quantity(day.ReservedVCPUs),
			UsedVcpus:           quantity(day.UsedVCPUs),
			ReservedRamGb:       quantity(day.ReservedRAMGB),
			UsedRamGb:           quantity(day.UsedRAMGB),
		}
	}
	writeJSON(w, InstanceUsageTrend{Items: items})
}

// servesInstanceUsage reports whether this deployment measures the instance
// usage, and answers the request 404 when it does not.
func (s *server) servesInstanceUsage(w http.ResponseWriter) bool {
	if s.instanceUsage == nil {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", noInstanceUsageDetail)
		return false
	}
	return true
}

// instanceUsageFilter maps a request onto the report's filter. A request naming
// no window or no threshold gets the deployment's, which the contract cannot
// state as defaults because each deployment chooses them. The parameters are
// those of the sums, which the list shares.
//
// It answers 400 and reports false for a threshold that is not a finite number:
// the bounds of the contract compare, and nothing compares with NaN.
func (s *server) instanceUsageFilter(
	w http.ResponseWriter, params ListInstanceUsageProjectsParams,
) (instanceusage.Filter, bool) {
	f := instanceusage.Filter{
		Cloud: params.Cloud, ProjectID: params.ProjectId,
		Days: s.instanceUsageDays, Thresholds: s.instanceUsageThresholds, Now: s.now().UTC(),
	}
	if params.Days != nil {
		f.Days = *params.Days
	}
	for _, threshold := range []struct {
		name  string
		given *float64
		into  *float64
	}{
		{"idle_cpu_percent", params.IdleCpuPercent, &f.Thresholds.IdleCPUPercent},
		{"idle_network_bps", params.IdleNetworkBps, &f.Thresholds.IdleNetworkBPS},
		{"idle_disk_bps", params.IdleDiskBps, &f.Thresholds.IdleDiskBPS},
		{"oversized_cpu_percent", params.OversizedCpuPercent, &f.Thresholds.OversizedCPUPercent},
		{"oversized_memory_percent", params.OversizedMemoryPercent, &f.Thresholds.OversizedMemoryPercent},
	} {
		if threshold.given == nil {
			continue
		}
		if math.IsNaN(*threshold.given) || math.IsInf(*threshold.given, 0) {
			problem.Write(w, http.StatusBadRequest, problem.TypeValidation, "Validation failed", contractDetail,
				problem.FieldError{Loc: "query." + threshold.name, Msg: "must be a finite number"})
			return instanceusage.Filter{}, false
		}
		*threshold.into = *threshold.given
	}
	return f, true
}

// thresholdsOf renders the thresholds a report was judged by.
func thresholdsOf(t instanceusage.Thresholds) InstanceUsageThresholds {
	return InstanceUsageThresholds{
		IdleCpuPercent:         t.IdleCPUPercent,
		IdleNetworkBps:         t.IdleNetworkBPS,
		IdleDiskBps:            t.IdleDiskBPS,
		OversizedCpuPercent:    t.OversizedCPUPercent,
		OversizedMemoryPercent: t.OversizedMemoryPercent,
	}
}

// findingSumOf renders what the instances with one finding add up to.
func findingSumOf(sum instanceusage.FindingSum) InstanceUsageFindingSum {
	return InstanceUsageFindingSum{
		Instances: sum.Instances,
		Vcpus:     quantity(sum.VCPUs),
		RamGb:     quantity(sum.RAMGB),
		Costs:     stateRunAmounts(sum.Costs),
	}
}

// quantity renders a measured value at the scale every usage quantity has.
func quantity(d decimal.Decimal) money.Quantity {
	return money.NewQuantity(money.RoundQuantity(d))
}

// optionalQuantity is quantity for a value that may be missing.
func optionalQuantity(d *decimal.Decimal) *money.Quantity {
	if d == nil {
		return nil
	}
	q := quantity(*d)
	return &q
}
