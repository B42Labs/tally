package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

// unattachedVolumesDetail answers every failure of the two report routes a
// caller can do nothing about.
const unattachedVolumesDetail = "the unattached volumes could not be read"

// maxUnattachedVolumeSum is how many volumes the per-project sums read at most.
// The answer is not paginated, and every volume is priced before it is added,
// so without a bound one request costs as much as the fleet has volumes. A
// request above it is refused rather than answered short, the way the
// statistics refuse a grouping above theirs.
const maxUnattachedVolumeSum = 10000

// tooManyUnattachedVolumesDetail answers a sum above the bound, and names what
// the caller changes to get through.
const tooManyUnattachedVolumesDetail = "more unattached volumes match than one sum reads; " +
	"narrow the request by cloud or project_id"

// unattachedVolumeCursorKeys is how many parts the list's cursor holds: the
// cloud and the resource id it is ordered by.
const unattachedVolumeCursorKeys = 2

// ListUnattachedVolumes answers one page of the volumes that stay unattached,
// each with what the engine rated of it since its state began.
func (s *server) ListUnattachedVolumes(w http.ResponseWriter, r *http.Request, params ListUnattachedVolumesParams) {
	ctx := r.Context()

	var after *unattached.Key
	if params.Cursor != nil {
		keys, err := decodeCursor(*params.Cursor, unattachedVolumeCursorKeys)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &unattached.Key{Cloud: keys[0], ResourceID: keys[1]}
	}

	f := s.unattachedFilter(params.Cloud, params.ProjectId, params.MinDays)
	limit := pageLimit(params.Limit)
	volumes, err := s.unattached.Volumes(ctx, f, after, int32(limit)+1)
	if err != nil {
		writeInternal(ctx, w, "listing the unattached volumes", err, unattachedVolumesDetail)
		return
	}

	volumes, more := trimPage(volumes, limit)
	items := make([]UnattachedVolume, len(volumes))
	for i, v := range volumes {
		item := UnattachedVolume{
			Cloud:             v.Cloud,
			ProjectId:         v.ProjectID,
			ResourceId:        v.ResourceID,
			State:             v.State,
			StateSince:        v.StateSince,
			UnattachedSeconds: int(f.Now.Sub(v.StateSince) / time.Second),
			VolumeType:        v.VolumeType,
			Costs:             stateRunAmounts(v.Cost.Amounts),
			CostThrough:       v.Cost.Through,
		}
		if v.SizeGB != nil {
			size := money.NewQuantity(*v.SizeGB)
			item.SizeGb = &size
		}
		items[i] = item
	}

	list := UnattachedVolumeList{Items: items, MinDays: f.MinDays, AsOf: f.Now}
	if more {
		last := volumes[len(volumes)-1]
		cursor := encodeCursor([]string{last.Cloud, last.ResourceID})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// ListUnattachedVolumeProjects answers what the volumes that stay unattached
// add up to per cloud and project.
func (s *server) ListUnattachedVolumeProjects(
	w http.ResponseWriter, r *http.Request, params ListUnattachedVolumeProjectsParams,
) {
	ctx := r.Context()

	f := s.unattachedFilter(params.Cloud, params.ProjectId, params.MinDays)
	sums, err := s.unattached.Projects(ctx, f, maxUnattachedVolumeSum)
	if errors.Is(err, unattached.ErrTooManyVolumes) {
		// The bound being hit at all is an operational signal, and the
		// response says nothing about the request that hit it.
		Logger(ctx).Warn("refusing an unattached-volume sum above the bound",
			"cloud", params.Cloud, "project_id", params.ProjectId, "min_days", f.MinDays,
			"bound", maxUnattachedVolumeSum)
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeResultTooLarge,
			"Result too large", tooManyUnattachedVolumesDetail)
		return
	}
	if err != nil {
		writeInternal(ctx, w, "summing the unattached volumes", err, unattachedVolumesDetail)
		return
	}

	items := make([]UnattachedVolumeProject, len(sums))
	for i, sum := range sums {
		items[i] = UnattachedVolumeProject{
			Cloud:     sum.Cloud,
			ProjectId: sum.ProjectID,
			Volumes:   sum.Volumes,
			SizeGb:    money.NewQuantity(sum.SizeGB),
			Costs:     stateRunAmounts(sum.Costs),
		}
	}
	writeJSON(w, UnattachedVolumeProjectList{Items: items, MinDays: f.MinDays, AsOf: f.Now})
}

// unattachedFilter maps the parameters both routes share onto the report's
// filter. A request naming no min_days gets the deployment's threshold, which
// the contract cannot state as a default because each deployment chooses it.
func (s *server) unattachedFilter(cloud, projectID *string, minDays *int) unattached.Filter {
	days := s.unattachedMinDays
	if minDays != nil {
		days = *minDays
	}
	return unattached.Filter{Cloud: cloud, ProjectID: projectID, MinDays: days, Now: s.now().UTC()}
}

// stateRunAmounts renders sums of rated amounts. The slice is never nil, so
// nothing rated is answered as the empty array.
func stateRunAmounts(amounts []costs.Amount) []StateRunAmount {
	out := make([]StateRunAmount, len(amounts))
	for i, a := range amounts {
		out[i] = StateRunAmount{Currency: a.Currency, Amount: money.NewAmount(a.Amount)}
	}
	return out
}
