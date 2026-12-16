// This file pins what the Reporting API reads of the cost of a window from a
// real engine database as tally_reporting: a billed month's records, the running
// month's per-draft snapshot rows, the share of a record the window cuts, and
// the error of an engine database below migration 9. The reads run under the
// grants of engine migrations 4 and 9; the seeding writes as the owner.
package costs_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/b42labs/tally/internal/engine/runs"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	"github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
)

func TestWindowCosts(t *testing.T) {
	f := newEngineFixture(t)
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
	}
	first := func(month time.Month) time.Time { return at(month, 1, 0) }
	now := at(time.June, 15, 12)
	asOf := at(time.June, 15, 10)

	// May is billed and June runs with a snapshot. The completed run of June is
	// a forecast, and the newer May run failed, so the read leaves both out.
	may := f.seedRun(t, first(time.May), first(time.June), runs.KindRegular, "completed", uuid.Nil)
	forecast := f.seedRun(t, first(time.June), first(time.July), runs.KindRegular, "completed", uuid.Nil)
	failed := f.seedRun(t, first(time.May), first(time.June), runs.KindRegular, "failed", uuid.Nil)
	f.exec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, '2026-06')`,
		first(time.June), asOf)
	// An older snapshot of June still holds a row of vm-both. The newest one
	// prices the month.
	older := at(time.June, 10, 0)
	f.exec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, '2026-06')`,
		first(time.June), older)
	f.seedSnapshotRecord(t, first(time.June), older, "vm-both", first(time.June), older, "50.00")

	// vm-inside has two records inside the window of May, of two dimensions
	// each, and one before it.
	f.seedInstanceRated(t, may, "vm-inside", first(time.May), at(time.May, 10, 0), "40.00", "9.00")
	f.seedInstanceRated(t, may, "vm-inside", at(time.May, 10, 0), at(time.May, 12, 0), "1.01", "0.10")
	f.seedInstanceRated(t, may, "vm-inside", at(time.May, 12, 0), at(time.May, 20, 0), "2.02", "0.20")
	f.seedInstanceRated(t, failed, "vm-inside", at(time.May, 10, 0), at(time.May, 20, 0), "70.00")

	// vm-cut has one record over the whole of May: the window holds half of it.
	f.seedInstanceRated(t, may, "vm-cut", first(time.May), first(time.June), "31.00", "3.10")

	// vm-both is rated by May's run and June's snapshot. The window starts at
	// the 17th of May and takes half of the last 30 days of May.
	f.seedInstanceRated(t, may, "vm-both", at(time.May, 2, 0), first(time.June), "30.00")
	f.seedInstanceRated(t, forecast, "vm-both", first(time.June), first(time.July), "99.00")
	f.seedSnapshotRecord(t, first(time.June), asOf, "vm-both", first(time.June), at(time.June, 3, 0), "2.00")
	f.seedSnapshotRecord(t, first(time.June), asOf, "vm-both", at(time.June, 3, 0), asOf, "5.00")

	windows := []costs.ResourceWindow{
		{Cloud: "os-prod", ResourceID: "vm-inside", From: at(time.May, 10, 0), To: at(time.May, 20, 0)},
		{Cloud: "os-prod", ResourceID: "vm-cut", From: at(time.May, 1, 0), To: at(time.May, 16, 12)},
		{Cloud: "os-prod", ResourceID: "vm-both", From: at(time.May, 17, 0), To: at(time.June, 20, 0)},
		{Cloud: "os-prod", ResourceID: "vm-both", From: at(time.May, 17, 0), To: at(time.June, 3, 0)},
		{Cloud: "os-dev", ResourceID: "vm-both", From: at(time.May, 17, 0), To: at(time.June, 3, 0)},
		{Cloud: "os-prod", ResourceID: "vm-both", From: at(time.June, 16, 0), To: at(time.June, 20, 0)},
		{Cloud: "os-prod", ResourceID: "vm-both", From: at(time.March, 1, 0), To: at(time.April, 15, 0)},
	}
	got, err := f.store.WindowCosts(t.Context(), "instance", windows, now)
	if err != nil {
		t.Fatalf("WindowCosts() error = %v, want nil", err)
	}
	if len(got) != len(windows) {
		t.Fatalf("WindowCosts() = %d costs, want one per window, %d", len(got), len(windows))
	}

	for i, tc := range []struct {
		name string
		want string
	}{
		{"adds the records inside the window exactly", "EUR 3.33 through 2026-05-20T00:00:00Z"},
		{"takes half of a record the window cuts in the middle", "EUR 17.05 through 2026-05-16T12:00:00Z"},
		{"adds the billed month and the running one up to the snapshot", "EUR 22 through 2026-06-15T10:00:00Z"},
		{"ends at the window before the snapshot does", "EUR 17 through 2026-06-03T00:00:00Z"},
		{"rates the instance of another cloud on its own", "nothing through 2026-06-03T00:00:00Z"},
		{"covers nothing of a window after the snapshot", "nothing through nil"},
		{"covers nothing of a window before the first rated month", "nothing through nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rendered := renderStateRunCost(got[i]); rendered != tc.want {
				t.Errorf("WindowCosts()[%d] = %s, want %s", i, rendered, tc.want)
			}
		})
	}

	t.Run("a snapshot of another type covers nothing", func(t *testing.T) {
		got, err := f.store.WindowCosts(t.Context(), "volume", []costs.ResourceWindow{
			{Cloud: "os-prod", ResourceID: "vol-1", From: at(time.June, 1, 0), To: at(time.June, 10, 0)},
		}, now)
		if err != nil {
			t.Fatalf("WindowCosts() error = %v, want nil", err)
		}
		if rendered, want := renderStateRunCost(got[0]), "nothing through nil"; rendered != want {
			t.Errorf("WindowCosts()[0] = %s, want %s", rendered, want)
		}
	})

	t.Run("reads nothing for no windows", func(t *testing.T) {
		closed, err := costs.New(t.Context(), f.db.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()

		for _, empty := range [][]costs.ResourceWindow{nil, {}} {
			got, err := closed.WindowCosts(t.Context(), "instance", empty, now)
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("WindowCosts(%#v) = %#v, %v, want an empty slice and no query", empty, got, err)
			}
		}
	})
}

func TestWindowCostsBelowMigration9(t *testing.T) {
	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	if _, err := enginestore.MigrateDownTo(t.Context(), db.URL, 8); err != nil {
		t.Fatalf("MigrateDownTo(8) error = %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, db.URL, enginestore.ReportingRole, reportingPassword), 1)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)

	_, err = s.WindowCosts(t.Context(), "instance", []costs.ResourceWindow{{
		Cloud: "os-prod", ResourceID: "vm-1",
		From: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
	}}, time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC))
	const prefix = "reading the cost of the windows: "
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("WindowCosts() error = %v, want one starting with %q", err, prefix)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Errorf("WindowCosts() error = %v, want the PgError 42P01 of a missing table", err)
	}
}

// seedInstanceRated writes one usage record of an instance of os-prod and one
// EUR rated amount over it per amount given, each of a dimension of its own.
func (f fixture) seedInstanceRated(t *testing.T, runID uuid.UUID, resourceID string, from, to time.Time,
	amounts ...string,
) {
	t.Helper()

	var usageID uuid.UUID
	if err := f.db.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
		                            state, from_ts, to_ts, seconds, usage)
		 VALUES ($1, 'os-prod', 'openstack', 'instance', $2, 'proj-1', 'active', $3, $4, $5, '{"vcpus": 2}')
		 RETURNING id`,
		runID, resourceID, from, to, int64(to.Sub(from)/time.Second)).Scan(&usageID); err != nil {
		t.Fatalf("seeding the usage record of %s: %v", resourceID, err)
	}
	for i, amount := range amounts {
		f.seedRated(t, runID, usageID, []string{"vcpus", "ram_gb"}[i], amount)
	}
}

// seedSnapshotRecord writes one per-draft EUR row of a cost snapshot of an
// instance of os-prod.
func (f fixture) seedSnapshotRecord(t *testing.T, periodFrom, asOf time.Time, resourceID string, from, to time.Time,
	amount string,
) {
	t.Helper()

	f.exec(t, `INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
	                                              from_ts, to_ts, amount, currency)
	           VALUES ($1, $2, 'instance', 'os-prod', $3, $4, $5, $6, 'EUR')`,
		periodFrom, asOf, resourceID, from, to, numeric(t, amount))
}
