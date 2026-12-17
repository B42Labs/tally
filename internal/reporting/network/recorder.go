package network

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// Recorder keeps the stored network of each cloud in step with its listing.
type Recorder struct {
	db *store.Store
	// idleNetworkBPS is the busiest hour of network traffic, in bytes per
	// second, at or above which an instance counts as active on a day. It is
	// TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS.
	idleNetworkBPS float64
}

// NewRecorder builds a Recorder that writes to db and counts an instance as
// active on a day whose busiest hour reached idleNetworkBPS.
func NewRecorder(db *store.Store, idleNetworkBPS float64) *Recorder {
	return &Recorder{db: db, idleNetworkBPS: idleNetworkBPS}
}

// resourceKey identifies one resource of a cloud.
type resourceKey struct {
	kind Kind
	id   string
}

// Record replaces the stored floating IPs and routers of cloud with resources,
// and records at as the instant the cloud was listed, in one transaction. An
// empty resources deletes the rows of the cloud.
//
// What a row carries over from the one it replaces:
//
//   - binding_since stays while the resource is bound or unbound as before and
//     its port is the same. It is at for a changed binding and for a resource
//     seen for the first time.
//   - last_active_day is the newest day, not before the UTC day of
//     binding_since, on which one of the instances had a busiest hour at or
//     above the threshold. It never moves back while the binding holds, so the
//     day an instance set stays after the listing dropped the instance.
//
// A resource without a kind, an id or a project, one of another kind, and one
// listed twice are refused before anything is written.
func (r *Recorder) Record(ctx context.Context, cloud string, resources []Resource, at time.Time) error {
	listed := map[resourceKey]bool{}
	var instanceIDs []string
	for _, res := range resources {
		if (res.Kind != FloatingIP && res.Kind != Router) || res.ResourceID == "" || res.ProjectID == "" {
			return fmt.Errorf("the listing names an incomplete network resource (kind %q, id %q, project %q)",
				res.Kind, res.ResourceID, res.ProjectID)
		}
		key := resourceKey{res.Kind, res.ResourceID}
		if listed[key] {
			return fmt.Errorf("the listing names the %s %s twice", res.Kind, res.ResourceID)
		}
		listed[key] = true
		instanceIDs = append(instanceIDs, res.InstanceIDs...)
	}
	slices.Sort(instanceIDs)
	instanceIDs = slices.Compact(instanceIDs)

	var threshold pgtype.Numeric
	// The shortest text that reads back as the float is what the operator wrote,
	// so a peak equal to it compares as equal.
	if err := threshold.Scan(strconv.FormatFloat(r.idleNetworkBPS, 'f', -1, 64)); err != nil {
		return fmt.Errorf("reading the threshold %v: %w", r.idleNetworkBPS, err)
	}

	return r.db.WithTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		stored, err := q.ListNetworkBindings(ctx, cloud)
		if err != nil {
			return fmt.Errorf("reading the stored network: %w", err)
		}
		before := make(map[resourceKey]sqlcgen.ListNetworkBindingsRow, len(stored))
		for _, row := range stored {
			before[resourceKey{Kind(row.Kind), row.ResourceID}] = row
		}

		days, err := q.ListNetworkActiveDays(ctx, sqlcgen.ListNetworkActiveDaysParams{
			Cloud: cloud, InstanceIds: instanceIDs, Threshold: threshold,
		})
		if err != nil {
			return fmt.Errorf("reading the active days of the instances: %w", err)
		}
		activeOn := make(map[string]time.Time, len(days))
		for _, d := range days {
			activeOn[d.ResourceID] = d.Day.Time
		}

		rows := make([]sqlcgen.InsertNetworkResourcesParams, len(resources))
		for i, res := range resources {
			rows[i] = rowOf(cloud, res, before[resourceKey{res.Kind, res.ResourceID}], activeOn, at)
		}
		// Sorted, so the rows go in in the order of the key.
		slices.SortFunc(rows, func(a, b sqlcgen.InsertNetworkResourcesParams) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ResourceID, b.ResourceID))
		})

		if err := q.DeleteNetworkResources(ctx, cloud); err != nil {
			return fmt.Errorf("deleting the stored network: %w", err)
		}
		if _, err := q.InsertNetworkResources(ctx, rows); err != nil {
			return fmt.Errorf("inserting the network: %w", err)
		}
		if err := q.UpsertNetworkObservedCloud(ctx, sqlcgen.UpsertNetworkObservedCloudParams{
			Cloud: cloud, ObservedAt: pgtype.Timestamptz{Time: at, Valid: true},
		}); err != nil {
			return fmt.Errorf("recording the listing: %w", err)
		}
		return nil
	})
}

// rowOf is the row of one listed resource. before is its stored row, the zero
// value for a resource seen for the first time.
func rowOf(cloud string, res Resource, before sqlcgen.ListNetworkBindingsRow, activeOn map[string]time.Time,
	at time.Time,
) sqlcgen.InsertNetworkResourcesParams {
	port := pgtype.Text{String: res.PortID, Valid: res.PortID != ""}
	since := pgtype.Timestamptz{Time: at, Valid: true}
	var lastActive pgtype.Date
	if held := before.BindingSince.Valid && before.Bound == res.Bound && before.PortID == port; held {
		since = before.BindingSince
		lastActive = before.LastActiveDay
	}

	// An active day before the day the binding began belongs to another binding.
	first := since.Time.UTC().Truncate(24 * time.Hour)
	for _, id := range res.InstanceIDs {
		day, ok := activeOn[id]
		if ok && !day.Before(first) && (!lastActive.Valid || day.After(lastActive.Time)) {
			lastActive = pgtype.Date{Time: day, Valid: true}
		}
	}

	instanceIDs := slices.Clone(res.InstanceIDs)
	if instanceIDs == nil {
		instanceIDs = []string{}
	}
	return sqlcgen.InsertNetworkResourcesParams{
		Cloud:           cloud,
		Kind:            string(res.Kind),
		ResourceID:      res.ResourceID,
		ProjectID:       res.ProjectID,
		Name:            res.Name,
		PortID:          port,
		Bound:           res.Bound,
		BindingSince:    since,
		InstanceIds:     instanceIDs,
		UnmeasuredPorts: int32(res.UnmeasuredPorts),
		LastActiveDay:   lastActive,
	}
}
