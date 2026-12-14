// This file pins what the Reporting API reads of the cost of a state run from a
// real engine database as tally_reporting: a billed month's run, the running
// month's per-resource snapshot rows, the walk that stops at a month nothing
// covers and starts no earlier than the first month the engine rated, and the
// error of an engine database below migration 7. The reads run under the
// grants of engine migration 7; the seeding writes as the owner.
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

func TestStateRunCosts(t *testing.T) {
	f := newEngineFixture(t)
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
	}
	first := func(month time.Month) time.Time { return at(month, 1, 0) }
	now := at(time.June, 15, 12)
	asOf := at(time.June, 15, 10)

	// March is the first billing period and finalized, May is billed, April is
	// not, and June runs with a snapshot. The completed run of June is a
	// forecast, a correction of May and a newer May run that failed are not
	// May's regular run, and the read leaves all three out.
	march := f.seedRun(t, first(time.March), first(time.April), runs.KindRegular, "completed", uuid.Nil)
	may := f.seedRun(t, first(time.May), first(time.June), runs.KindRegular, "completed", uuid.Nil)
	forecast := f.seedRun(t, first(time.June), first(time.July), runs.KindRegular, "completed", uuid.Nil)
	correction := f.seedRun(t, first(time.May), first(time.June), runs.KindCorrection, "completed", may)
	failed := f.seedRun(t, first(time.May), first(time.June), runs.KindRegular, "failed", uuid.Nil)
	f.exec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, '2026-06')`,
		first(time.June), asOf)

	// vol-billed is in use until the 10th of May and available since. May's
	// run rated both, June's snapshot the run since the 1st.
	f.seedVolumeRated(t, may, "vol-billed", "in-use", first(time.May), at(time.May, 10, 0), "5.00")
	f.seedVolumeRated(t, may, "vol-billed", "available", at(time.May, 10, 0), first(time.June), "2.10", "0.10")
	f.seedVolumeRated(t, forecast, "vol-billed", "available", first(time.June), first(time.July), "99.00")
	f.seedVolumeRated(t, correction, "vol-billed", "available", at(time.May, 10, 0), first(time.June), "50.00")
	f.seedVolumeRated(t, failed, "vol-billed", "available", at(time.May, 10, 0), first(time.June), "70.00")
	f.seedSnapshotResource(t, first(time.June), asOf, "vol-billed", "available", first(time.June), "1.40")

	// vol-gap is available since the 10th of March. April has neither a run
	// nor a snapshot, so May and June add nothing.
	f.seedVolumeRated(t, march, "vol-gap", "available", at(time.March, 10, 0), first(time.April), "3.00")
	f.seedVolumeRated(t, may, "vol-gap", "available", first(time.May), first(time.June), "4.00")
	f.seedSnapshotResource(t, first(time.June), asOf, "vol-gap", "available", first(time.June), "1.00")

	// The snapshot saw vol-other in another state, and vol-older in a state
	// that began before the state run the report asks about.
	f.seedSnapshotResource(t, first(time.June), asOf, "vol-other", "in-use", first(time.June), "1.00")
	f.seedSnapshotResource(t, first(time.June), asOf, "vol-older", "available", first(time.June), "1.00")

	// vol-before is available since a February before March, the first month
	// the engine rated. The January before it is a billing period a mistyped
	// tally-engine run --period recorded and no model priced, so it has no run.
	// The December and January before March hold a run that failed and one a
	// killed process left running, which rated nothing either.
	f.seedVolumeRated(t, march, "vol-before", "available", first(time.March), first(time.April), "2.50")
	f.exec(t, `INSERT INTO billing_periods (period_from, period_to) VALUES ($1, $2)`,
		time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC))
	f.seedRun(t, time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC), first(time.January),
		runs.KindRegular, "failed", uuid.Nil)
	f.seedRun(t, first(time.January), first(time.February), runs.KindRegular, "running", uuid.Nil)

	// The two finalized runs close once their rows are in.
	f.finalize(t, march)
	f.finalize(t, correction)
	f.exec(t, `INSERT INTO billing_periods (period_from, period_to, status, finalized_run_id, finalized_at)
	           VALUES ($1, $2, 'finalized', $3, $4)`, first(time.March), first(time.April), march, first(time.April))

	stateRuns := []costs.StateRun{
		{Cloud: "os-prod", ResourceID: "vol-billed", State: "available", Since: at(time.May, 10, 0)},
		{Cloud: "os-prod", ResourceID: "vol-gap", State: "available", Since: at(time.March, 10, 0)},
		{Cloud: "os-prod", ResourceID: "vol-other", State: "available", Since: at(time.June, 5, 0)},
		{Cloud: "os-prod", ResourceID: "vol-older", State: "available", Since: at(time.June, 5, 0)},
		{Cloud: "os-prod", ResourceID: "vol-new", State: "available", Since: at(time.June, 15, 11)},
		{
			Cloud: "os-prod", ResourceID: "vol-before", State: "available",
			Since: time.Date(2025, time.February, 10, 0, 0, 0, 0, time.UTC),
		},
	}
	got, err := f.store.StateRunCosts(t.Context(), "volume", stateRuns, now)
	if err != nil {
		t.Fatalf("StateRunCosts() error = %v, want nil", err)
	}
	if len(got) != len(stateRuns) {
		t.Fatalf("StateRunCosts() = %d costs, want one per state run, %d", len(got), len(stateRuns))
	}

	for i, tc := range []struct {
		name string
		want string
	}{
		{
			"adds the billed month from the state's start and the running month's snapshot",
			"EUR 3.6 through 2026-06-15T10:00:00Z",
		},
		{"stops at a month neither a run nor a snapshot covers", "EUR 3 through 2026-04-01T00:00:00Z"},
		{"adds nothing for a row in another state", "nothing through 2026-06-15T10:00:00Z"},
		{"adds nothing for a row of a state that began earlier", "nothing through 2026-06-15T10:00:00Z"},
		{"covers nothing of a state run after the newest snapshot", "nothing through nil"},
		{"walks a state run older than the first rated month from it", "EUR 2.5 through 2026-04-01T00:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rendered := renderStateRunCost(got[i]); rendered != tc.want {
				t.Errorf("StateRunCosts()[%d] = %s, want %s", i, rendered, tc.want)
			}
		})
	}

	t.Run("reads nothing for no state runs", func(t *testing.T) {
		closed, err := costs.New(t.Context(), f.db.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()

		for _, empty := range [][]costs.StateRun{nil, {}} {
			got, err := closed.StateRunCosts(t.Context(), "volume", empty, now)
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("StateRunCosts(%#v) = %#v, %v, want an empty slice and no query", empty, got, err)
			}
		}
	})
}

// TestStateRunCostsBeforeTheFirstRun holds the walk of a deployment whose first
// month has ended and has no run yet, inside its grace window, to starting at
// the first month a cost snapshot rated: May's closing snapshot and June's
// latest are all the engine has rated.
func TestStateRunCostsBeforeTheFirstRun(t *testing.T) {
	f := newEngineFixture(t)
	may := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	june := may.AddDate(0, 1, 0)
	asOf := time.Date(2026, time.June, 15, 10, 0, 0, 0, time.UTC)
	f.exec(t, `INSERT INTO billing_periods (period_from, period_to, status) VALUES ($1, $2, 'grace')`, may, june)
	f.exec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version)
	           VALUES ($1, $2, '2026-05'), ($2, $3, '2026-05')`, may, june, asOf)
	f.seedSnapshotResource(t, may, june, "vol-1", "available", may, "3.00")
	f.seedSnapshotResource(t, june, asOf, "vol-1", "available", june, "1.00")

	got, err := f.store.StateRunCosts(t.Context(), "volume", []costs.StateRun{{
		Cloud: "os-prod", ResourceID: "vol-1", State: "available",
		Since: time.Date(2026, time.April, 10, 0, 0, 0, 0, time.UTC),
	}}, time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("StateRunCosts() error = %v, want nil", err)
	}
	if rendered, want := renderStateRunCost(got[0]), "EUR 4 through 2026-06-15T10:00:00Z"; rendered != want {
		t.Errorf("StateRunCosts()[0] = %s, want %s", rendered, want)
	}
}

func TestStateRunCostsBelowMigration7(t *testing.T) {
	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	if _, err := enginestore.MigrateDownTo(t.Context(), db.URL, 6); err != nil {
		t.Fatalf("MigrateDownTo(6) error = %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, db.URL, enginestore.ReportingRole, reportingPassword), 1)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)

	_, err = s.StateRunCosts(t.Context(), "volume", []costs.StateRun{
		{Cloud: "os-prod", ResourceID: "vol-1", State: "available", Since: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)},
	}, time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC))
	const prefix = "reading the cost of the state runs: "
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("StateRunCosts() error = %v, want one starting with %q", err, prefix)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Errorf("StateRunCosts() error = %v, want the PgError 42P01 of a missing table", err)
	}
}

// newEngineFixture is a migrated engine database without seeded runs and the
// store opened on it as tally_reporting.
func newEngineFixture(t *testing.T) fixture {
	t.Helper()

	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, db.URL, enginestore.ReportingRole, reportingPassword), 4)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)
	return fixture{db: db, store: s}
}

// seedVolumeRated writes one usage record of a volume of os-prod and one EUR
// rated amount over it per amount given.
func (f fixture) seedVolumeRated(t *testing.T, runID uuid.UUID, resourceID, state string, from, to time.Time,
	amounts ...string,
) {
	t.Helper()

	var usageID uuid.UUID
	if err := f.db.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
		                            state, from_ts, to_ts, seconds, usage)
		 VALUES ($1, 'os-prod', 'openstack', 'volume', $2, 'proj-1', $3, $4, $5, $6, '{"size_gb": 10}')
		 RETURNING id`,
		runID, resourceID, state, from, to, int64(to.Sub(from)/time.Second)).Scan(&usageID); err != nil {
		t.Fatalf("seeding the usage record of %s: %v", resourceID, err)
	}
	for _, amount := range amounts {
		f.seedRated(t, runID, usageID, "size_gb", amount)
	}
}

// seedSnapshotResource writes one per-resource EUR row of a cost snapshot of
// a volume of os-prod.
func (f fixture) seedSnapshotResource(t *testing.T, periodFrom, asOf time.Time, resourceID, state string,
	stateFrom time.Time, amount string,
) {
	t.Helper()

	f.exec(t, `INSERT INTO cost_snapshot_resources (period_from, as_of, resource_type, cloud, resource_id,
	                                                state, state_from, amount, currency)
	           VALUES ($1, $2, 'volume', 'os-prod', $3, $4, $5, $6, 'EUR')`,
		periodFrom, asOf, resourceID, state, stateFrom, numeric(t, amount))
}

// renderStateRunCost spells a cost as its amounts and the instant they run
// through.
func renderStateRunCost(c costs.StateRunCost) string {
	amounts := make([]string, 0, len(c.Amounts))
	for _, a := range c.Amounts {
		amounts = append(amounts, a.Currency+" "+a.Amount.String())
	}
	if len(amounts) == 0 {
		amounts = append(amounts, "nothing")
	}
	through := "nil"
	if c.Through != nil {
		through = c.Through.UTC().Format(time.RFC3339)
	}
	return strings.Join(amounts, ", ") + " through " + through
}
