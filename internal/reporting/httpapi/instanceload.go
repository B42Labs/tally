package httpapi

import (
	"errors"
	"net/http"

	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
)

// instanceLoadDetail answers every failure of the three instance load
// operations a caller can do nothing about.
const instanceLoadDetail = "the instance load could not be read"

// ListInstanceLoad answers one page of the instances that run at the limit of
// their size.
func (s *server) ListInstanceLoad(w http.ResponseWriter, r *http.Request, params ListInstanceLoadParams) {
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
	f := s.loadFilter(params.Cloud, params.ProjectId, params.Days, params.MinSeconds)

	limit := pageLimit(params.Limit)
	instances, err := s.instanceUsage.Loaded(ctx, f, after, int32(limit)+1)
	if err != nil {
		writeInternal(ctx, w, "listing the instance load", err, instanceLoadDetail)
		return
	}

	instances, more := trimPage(instances, limit)
	items := make([]InstanceLoad, len(instances))
	for i, v := range instances {
		items[i] = InstanceLoad{
			Cloud:              v.Cloud,
			ProjectId:          v.ProjectID,
			ResourceId:         v.ResourceID,
			State:              v.State,
			Flavor:             v.Flavor,
			Vcpus:              optionalQuantity(v.VCPUs),
			RamGb:              optionalQuantity(v.RAMGB),
			WindowFrom:         v.WindowFrom,
			WindowTo:           v.WindowTo,
			CountedDays:        v.CountedDays,
			ActiveSeconds:      v.ActiveSeconds,
			CpuSecondsAbove:    v.CPUSecondsAbove,
			MemorySecondsAbove: v.MemorySecondsAbove,
			CpuSharePercent:    optionalQuantity(v.CPUSharePercent),
			MemorySharePercent: optionalQuantity(v.MemorySharePercent),
			PeakCpuPercent:     optionalQuantity(v.PeakCPUPercent),
			PeakMemoryPercent:  optionalQuantity(v.PeakMemoryPercent),
		}
	}

	list := InstanceLoadList{
		Items: items, Days: f.Days, MinSeconds: f.MinSeconds, Thresholds: loadThresholdsOf(f.Thresholds),
	}
	if more {
		last := instances[len(instances)-1]
		cursor := encodeCursor([]string{last.Cloud, last.ResourceID})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// ListInstanceLoadProjects answers how many instances of each cloud and project
// run at the limit of their size.
func (s *server) ListInstanceLoadProjects(
	w http.ResponseWriter, r *http.Request, params ListInstanceLoadProjectsParams,
) {
	if !s.servesInstanceUsage(w) {
		return
	}
	ctx := r.Context()

	f := s.loadFilter(params.Cloud, params.ProjectId, params.Days, params.MinSeconds)
	sums, err := s.instanceUsage.LoadProjects(ctx, f, maxInstanceUsageSum)
	if errors.Is(err, instanceusage.ErrTooManyInstances) {
		// The bound being hit at all is an operational signal, and the
		// response says nothing about the request that hit it.
		Logger(ctx).Warn("refusing an instance load sum above the bound",
			"cloud", params.Cloud, "project_id", params.ProjectId, "days", f.Days,
			"bound", maxInstanceUsageSum)
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeResultTooLarge,
			"Result too large", tooManyInstancesDetail)
		return
	}
	if err != nil {
		writeInternal(ctx, w, "counting the instance load", err, instanceLoadDetail)
		return
	}

	items := make([]InstanceLoadProject, len(sums))
	for i, sum := range sums {
		items[i] = InstanceLoadProject{
			Cloud: sum.Cloud, ProjectId: sum.ProjectID, Cpu: sum.CPU, Memory: sum.Memory, Both: sum.Both,
		}
	}
	writeJSON(w, InstanceLoadProjectList{
		Items: items, Days: f.Days, MinSeconds: f.MinSeconds, Thresholds: loadThresholdsOf(f.Thresholds),
	})
}

// ListInstanceLoadIO answers the first instances of one project ranked by their
// mean disk or network rate.
func (s *server) ListInstanceLoadIO(w http.ResponseWriter, r *http.Request, params ListInstanceLoadIOParams) {
	if !s.servesInstanceUsage(w) {
		return
	}
	ctx := r.Context()

	by := instanceusage.ByDisk
	if params.By != nil {
		by = instanceusage.IOOrder(*params.By)
	}
	days := s.instanceUsageDays
	if params.Days != nil {
		days = *params.Days
	}
	instances, err := s.instanceUsage.IO(ctx, params.Cloud, params.ProjectId, by, days, int32(pageLimit(params.Limit)))
	if err != nil {
		writeInternal(ctx, w, "ranking the instances by I/O", err, instanceLoadDetail)
		return
	}

	items := make([]InstanceLoadIO, len(instances))
	for i, v := range instances {
		items[i] = InstanceLoadIO{
			Cloud:          v.Cloud,
			ProjectId:      v.ProjectID,
			ResourceId:     v.ResourceID,
			State:          v.State,
			Flavor:         v.Flavor,
			WindowFrom:     v.WindowFrom,
			WindowTo:       v.WindowTo,
			MeasuredDays:   v.MeasuredDays,
			MeanDiskBps:    optionalQuantity(v.MeanDiskBPS),
			PeakDiskBps:    optionalQuantity(v.PeakDiskBPS),
			MeanNetworkBps: optionalQuantity(v.MeanNetworkBPS),
			PeakNetworkBps: optionalQuantity(v.PeakNetworkBPS),
		}
	}
	writeJSON(w, InstanceLoadIOList{Items: items, By: InstanceLoadIOListBy(by), Days: days})
}

// loadFilter maps a request onto the report's filter. A request naming no
// window or no duration gets the deployment's, which the contract cannot state
// as defaults because each deployment chooses them. The thresholds are always
// the deployment's: they are counted when a day is measured.
func (s *server) loadFilter(cloud, projectID *string, days *int, minSeconds *int64) instanceusage.LoadFilter {
	f := instanceusage.LoadFilter{
		Cloud: cloud, ProjectID: projectID,
		Days: s.instanceUsageDays, MinSeconds: int64(s.instanceLoadMinSeconds), Thresholds: s.instanceLoadThresholds,
	}
	if days != nil {
		f.Days = *days
	}
	if minSeconds != nil {
		f.MinSeconds = *minSeconds
	}
	return f
}

// loadThresholdsOf renders the thresholds the instance load was counted under.
func loadThresholdsOf(t instanceusage.LoadThresholds) InstanceLoadThresholds {
	return InstanceLoadThresholds{CpuPercent: t.CPUPercent, MemoryPercent: t.MemoryPercent}
}
