package httpapi

import (
	"net/http"
	"time"

	"github.com/oapi-codegen/runtime/types"

	"github.com/b42labs/tally/internal/reporting/network"
)

// networkUsageDetail answers every failure of the three report routes a caller
// can do nothing about.
const networkUsageDetail = "the network usage could not be read"

// networkTrafficDays is how many days the traffic reaches back when a request
// names none. The contract states it as the parameter's default.
const networkTrafficDays = 30

// networkUsageCursorKeys is how many parts the list's cursor holds: the cloud,
// the kind and the resource id it is ordered by.
const networkUsageCursorKeys = 3

// ListNetworkUsage answers one page of the floating IPs and routers with their
// finding.
func (s *server) ListNetworkUsage(w http.ResponseWriter, r *http.Request, params ListNetworkUsageParams) {
	ctx := r.Context()

	var after *network.Key
	if params.Cursor != nil {
		keys, err := decodeCursor(*params.Cursor, networkUsageCursorKeys)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &network.Key{Cloud: keys[0], Kind: network.Kind(keys[1]), ResourceID: keys[2]}
	}

	f := s.networkFilter(params.Cloud, params.ProjectId, params.MinDays)
	if params.Kind != nil {
		kind := network.Kind(*params.Kind)
		f.Kind = &kind
	}
	if params.Finding != nil {
		finding := network.Finding(*params.Finding)
		f.Finding = &finding
	}
	limit := pageLimit(params.Limit)
	usages, err := s.network.Resources(ctx, f, after, int32(limit)+1)
	if err != nil {
		writeInternal(ctx, w, "listing the network usage", err, networkUsageDetail)
		return
	}

	usages, more := trimPage(usages, limit)
	items := make([]NetworkUsage, len(usages))
	for i, u := range usages {
		items[i] = NetworkUsage{
			Cloud:           u.Cloud,
			ProjectId:       u.ProjectID,
			Kind:            NetworkUsageKind(u.Kind),
			ResourceId:      u.ResourceID,
			Name:            u.Name,
			Finding:         NetworkUsageFinding(u.Finding),
			Bound:           u.Bound,
			BindingSince:    u.BindingSince,
			IdleSince:       u.IdleSince,
			LastActiveDay:   optionalDate(u.LastActiveDay),
			Instances:       u.Instances,
			UnmeasuredPorts: u.UnmeasuredPorts,
		}
	}

	list := NetworkUsageList{Items: items, MinDays: f.MinDays, AsOf: f.Now}
	if more {
		last := usages[len(usages)-1]
		cursor := encodeCursor([]string{last.Cloud, string(last.Kind), last.ResourceID})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// ListNetworkUsageProjects answers what the floating IPs and routers add up to
// per project and per cloud.
func (s *server) ListNetworkUsageProjects(
	w http.ResponseWriter, r *http.Request, params ListNetworkUsageProjectsParams,
) {
	ctx := r.Context()

	f := s.networkFilter(params.Cloud, params.ProjectId, params.MinDays)
	sum, err := s.network.Summary(ctx, f)
	if err != nil {
		writeInternal(ctx, w, "summing the network usage", err, networkUsageDetail)
		return
	}

	items := make([]NetworkUsageProject, len(sum.Projects))
	for i, p := range sum.Projects {
		items[i] = NetworkUsageProject{
			Cloud:       p.Cloud,
			ProjectId:   p.ProjectID,
			FloatingIps: networkFindings(p.FloatingIPs),
			Routers:     networkFindings(p.Routers),
			SentBytes:   p.SentBytes,
		}
	}
	clouds := make([]NetworkUsageCloud, len(sum.Clouds))
	for i, c := range sum.Clouds {
		clouds[i] = NetworkUsageCloud{
			Cloud:       c.Cloud,
			FloatingIps: networkFindings(c.FloatingIPs),
			Routers:     networkFindings(c.Routers),
			SentBytes:   c.SentBytes,
			ObservedAt:  c.ObservedAt,
			LastDay:     optionalDate(c.LastDay),
		}
	}
	writeJSON(w, NetworkUsageProjectList{Items: items, Clouds: clouds, MinDays: f.MinDays, AsOf: f.Now})
}

// GetNetworkTraffic answers what the instances of a cloud or project sent per
// measured day, beside what the engine billed for their egress.
func (s *server) GetNetworkTraffic(w http.ResponseWriter, r *http.Request, params GetNetworkTrafficParams) {
	ctx := r.Context()

	days := networkTrafficDays
	if params.Days != nil {
		days = *params.Days
	}
	series, billed, err := s.network.Traffic(ctx, params.Cloud, params.ProjectId, days, s.now().UTC())
	if err != nil {
		writeInternal(ctx, w, "reading the network traffic", err, networkUsageDetail)
		return
	}

	items := make([]NetworkTrafficDay, len(series))
	for i, d := range series {
		items[i] = NetworkTrafficDay{
			Day:                 types.Date{Time: d.Day},
			SentBytes:           d.SentBytes,
			Instances:           d.Instances,
			UnmeasuredInstances: d.UnmeasuredInstances,
		}
	}
	months := make([]NetworkBilledMonth, len(billed))
	for i, b := range billed {
		months[i] = NetworkBilledMonth{
			PeriodFrom: b.PeriodFrom,
			PeriodTo:   b.PeriodTo,
			RunId:      b.RunID,
			EgressGb:   quantity(b.EgressGB),
		}
	}
	writeJSON(w, NetworkTraffic{Days: items, BilledMonths: months})
}

// networkFilter maps the parameters the list and the sums share onto the
// report's filter. A request naming no min_days gets the deployment's
// threshold, which the contract cannot state as a default because each
// deployment chooses it.
func (s *server) networkFilter(cloud, projectID *string, minDays *int) network.Filter {
	days := s.networkIdleDays
	if minDays != nil {
		days = *minDays
	}
	return network.Filter{Cloud: cloud, ProjectID: projectID, MinDays: days, Now: s.now().UTC()}
}

// networkFindings renders the counts of one kind.
func networkFindings(f network.Findings) NetworkUsageFindings {
	return NetworkUsageFindings{Unbound: f.Unbound, Silent: f.Silent, Unmeasured: f.Unmeasured, Used: f.Used}
}

// optionalDate renders a day that may be missing, nil for none.
func optionalDate(t *time.Time) *types.Date {
	if t == nil {
		return nil
	}
	return &types.Date{Time: *t}
}
