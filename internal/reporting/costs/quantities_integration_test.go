// This file pins what the Reporting API reads of the egress the engine billed,
// from a real engine database as tally_reporting: which run a period is read
// from, which records add to its sum, and the periods it leaves out.
package costs_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/reporting/costs"
)

func TestBilledQuantities(t *testing.T) {
	f := newEngineFixture(t)
	first := func(month time.Month) time.Time { return time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC) }
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// usage writes one record of os-prod under project, with the usage given.
	usage := func(t *testing.T, runID uuid.UUID, resourceType, resourceID, project, document string) {
		t.Helper()
		f.exec(t, `INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
		                                      state, from_ts, to_ts, seconds, usage)
		           SELECT $1, 'os-prod', 'openstack', $2, $3, $4, 'active', period_from, period_to,
		                  extract(epoch FROM period_to - period_from)::bigint, $5::jsonb
		           FROM runs WHERE id = $1`, runID, resourceType, resourceID, project, document)
	}

	// March is read from its one run. April has an older completed run, the
	// newer one that is read, a failed one newer still and a correction. May
	// has a superseded run alone, and June has not ended, so its completed run
	// is a forecast.
	march := f.seedRun(t, first(time.March), first(time.April), runs.KindRegular, "completed", uuid.Nil)
	aprilOld := f.seedRun(t, first(time.April), first(time.May), runs.KindRegular, "completed", uuid.Nil)
	april := f.seedRun(t, first(time.April), first(time.May), runs.KindRegular, "completed", uuid.Nil)
	aprilFailed := f.seedRun(t, first(time.April), first(time.May), runs.KindRegular, "failed", uuid.Nil)
	aprilCorrection := f.seedRun(t, first(time.April), first(time.May), runs.KindCorrection, "completed", april)
	maySuperseded := f.seedRun(t, first(time.May), first(time.June), runs.KindRegular, "superseded", uuid.Nil)
	juneForecast := f.seedRun(t, first(time.June), first(time.July), runs.KindRegular, "completed", uuid.Nil)

	usage(t, march, "instance", "vm-1", "proj-1", `{"egress_gb": 1.5}`)
	usage(t, march, "instance", "vm-2", "proj-2", `{"egress_gb": 2.25}`)
	usage(t, april, "instance", "vm-1", "proj-1", `{"egress_gb": 10, "vcpus": 2}`)
	usage(t, april, "instance", "vm-1", "proj-1", `{"egress_gb": 0.125}`)
	usage(t, april, "instance", "vm-2", "proj-2", `{"egress_gb": 4}`)
	// A member that is no number, and a record without it, add nothing.
	usage(t, april, "instance", "vm-3", "proj-1", `{"egress_gb": "7"}`)
	usage(t, april, "instance", "vm-4", "proj-1", `{"vcpus": 2}`)
	// Another resource type and another cloud add nothing either.
	usage(t, april, "volume", "vol-1", "proj-1", `{"egress_gb": 100}`)
	f.exec(t, `INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
	                                      state, from_ts, to_ts, seconds, usage)
	           VALUES ($1, 'os-dev', 'openstack', 'instance', 'vm-9', 'proj-1', 'active', $2, $3, 60,
	                   '{"egress_gb": 1000}')`, april, first(time.April), first(time.April).Add(time.Minute))
	for _, other := range []uuid.UUID{aprilOld, aprilFailed, aprilCorrection, maySuperseded, juneForecast} {
		usage(t, other, "instance", "vm-1", "proj-1", `{"egress_gb": 500}`)
	}

	filter := func(project *string, from, to time.Time) costs.QuantityFilter {
		return costs.QuantityFilter{
			Cloud: "os-prod", ProjectID: project,
			From: from, To: to, Now: now,
		}
	}
	proj1 := "proj-1"
	unknown := "proj-unknown"

	for _, tc := range []struct {
		name   string
		filter costs.QuantityFilter
		want   string
	}{
		{
			name:   "sums every project of the cloud from the newest completed regular run",
			filter: filter(nil, first(time.January), first(time.July)),
			want:   fmt.Sprintf("2026-03 %s 3.75; 2026-04 %s 14.125", march, april),
		},
		{
			name:   "sums one project",
			filter: filter(&proj1, first(time.January), first(time.July)),
			want:   fmt.Sprintf("2026-03 %s 1.5; 2026-04 %s 10.125", march, april),
		},
		{
			name:   "sums a period the window overlaps by a day whole",
			filter: filter(nil, first(time.May).AddDate(0, 0, -1), first(time.May).AddDate(0, 0, 1)),
			want:   fmt.Sprintf("2026-04 %s 14.125", april),
		},
		{
			name:   "leaves out the periods the window touches at their edges",
			filter: filter(nil, first(time.April), first(time.May)),
			want:   fmt.Sprintf("2026-04 %s 14.125", april),
		},
		{
			name:   "leaves out a period whose run billed nothing of the project",
			filter: filter(&unknown, first(time.March), first(time.May)),
			want:   "",
		},
		{
			name:   "covers no period outside the window",
			filter: filter(nil, first(time.January), first(time.March)),
			want:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.store.BilledQuantities(t.Context(), tc.filter)
			if err != nil {
				t.Fatalf("BilledQuantities() error = %v, want nil", err)
			}
			if got == nil {
				t.Fatal("BilledQuantities() = nil, want an empty slice at least")
			}
			if rendered := renderQuantities(got); rendered != tc.want {
				t.Errorf("BilledQuantities() = %q, want %q", rendered, tc.want)
			}
		})
	}

	t.Run("wraps a failed read", func(t *testing.T) {
		closed, err := costs.New(t.Context(), f.db.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()

		_, err = closed.BilledQuantities(t.Context(), filter(nil, first(time.March), first(time.July)))
		if err == nil || !strings.HasPrefix(err.Error(), "reading the billed quantities: ") {
			t.Errorf("BilledQuantities() error = %v, want it wrapped as reading the billed quantities", err)
		}
	})
}

// renderQuantities spells quantities as one "<month> <run> <egress>" each,
// separated by semicolons.
func renderQuantities(quantities []costs.BilledQuantity) string {
	parts := make([]string, len(quantities))
	for i, q := range quantities {
		if !q.PeriodTo.Equal(q.PeriodFrom.AddDate(0, 1, 0)) {
			return fmt.Sprintf("a period from %s to %s", q.PeriodFrom, q.PeriodTo)
		}
		parts[i] = fmt.Sprintf("%s %s %s", q.PeriodFrom.Format("2006-01"), q.RunID, q.EgressGB)
	}
	return strings.Join(parts, "; ")
}
