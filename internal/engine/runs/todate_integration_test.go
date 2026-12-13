package runs_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/engine/counters"
	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/engine/source"
)

// TestRateToDate is the cost of a billing period so far: a pass that rates the
// period up to an instant with the chain a run uses and stores the totals of
// its statements as a cost snapshot, which no run, record or period row ever
// sees. The cases share one pair of databases and keep to their own period and
// their own cloud.
func TestRateToDate(t *testing.T) {
	f := newFixture(t)

	t.Run("at the period end the totals are the ones the run stores", func(t *testing.T) {
		from, to := month(-3)
		const cloud = "os-todate-whole"
		f.seedProject(t, cloud, "proj-root")
		f.seedProject(t, cloud, "proj-tenant")
		f.seedResource(t, instance(cloud, "i-root", "proj-root", from, standardSize))
		f.seedResource(t, instance(cloud, "i-tenant", "proj-tenant", from, standardSize))
		root := f.projectIDOf(t, cloud, "proj-root")
		// The tenant is billed on the root's statement, and the root is managed
		// by a reseller whose relation discounts it, so the totals carry both
		// attribution and adjustments.
		f.seedRelation(t, root, f.projectIDOf(t, cloud, "proj-tenant"),
			"infrastructure_tenant", "", from.AddDate(0, -1, 0), nil)
		f.seedRelation(t, root, f.seedVirtualProject(t, "partner", "partner-todate"),
			"managed_by", resellerAdjustments, from.AddDate(0, -1, 0), nil)
		opts := runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud},
			AttributingRelationTypes: []string{"infrastructure_tenant"},
			AdjustmentRelationTypes:  adjustmentRelationTypes, AdjustmentDepth: adjustmentDepth,
		}

		run, err := f.execute(t, opts)
		if err != nil {
			t.Fatalf("Execute() error = %v, want nil", err)
		}
		want := f.readStatementTotals(t, run.RunID)

		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, to)
		if err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		got := f.readSnapshotTotals(t, from, to)
		if !maps.Equal(got, want) {
			t.Errorf("the snapshot totals are %v, want the run's %v", got, want)
		}
		// 11.52 rated over both instances, less the reseller's 15 percent.
		if total := got[cloud+"/proj-root"]; total != "9.79" {
			t.Errorf("the root's total is %s, want the 9.79 its tenant and its discount make", total)
		}
		if result.Statements != len(want) || !result.Stored || result.PricingVersion != "v1" ||
			!result.AsOf.Equal(to) {
			t.Errorf("RateToDate() = %+v, want %d statements stored as of %s under v1", result, len(want), to)
		}
	})

	t.Run("an instance alive since the period start is billed up to the instant", func(t *testing.T) {
		from, to := month(-4)
		const cloud = "os-todate-ten-days"
		f.seedProject(t, cloud, "proj-ten-days")
		f.seedResource(t, wholeMonth(cloud, "i-ten-days", "proj-ten-days", from, to, standardSize))
		asOf := from.Add(10 * 24 * time.Hour)

		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud},
		}, asOf); err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		// 240 hours at 0.12 an hour, where the month would be 0.12 times every
		// hour of it.
		if got := f.readSnapshotTotals(t, from, asOf)[cloud+"/proj-ten-days"]; got != "28.80" {
			t.Errorf("the total ten days in is %s, want the 28.80 of ten days", got)
		}
	})

	t.Run("writes the snapshot and nothing a run writes", func(t *testing.T) {
		from, to := month(-5)
		const cloud = "os-todate-tables"
		f.seedProject(t, cloud, "proj-tables")
		f.seedResource(t, instance(cloud, "i-tables", "proj-tables", from, standardSize))
		before := f.countRunTables(t)
		asOf := from.Add(5 * 24 * time.Hour)

		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud},
		}, asOf)
		if err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}

		if got := f.snapshotInstants(t, from); !slices.EqualFunc(got, []time.Time{asOf}, time.Time.Equal) {
			t.Errorf("the period holds snapshots as of %v, want the one as of %s", got, asOf)
		}
		if got := f.readSnapshotTotals(t, from, asOf); len(got) != 1 || result.Statements != 1 {
			t.Errorf("the snapshot holds totals %v for %d statements, want one total per statement",
				got, result.Statements)
		}
		if after := f.countRunTables(t); !maps.Equal(after, before) {
			t.Errorf("the run tables hold %v rows, want the %v they held before", after, before)
		}
	})

	t.Run("a period without usage stores a snapshot without totals", func(t *testing.T) {
		from, to := month(-6)
		asOf := from.Add(24 * time.Hour)

		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{"os-todate-empty"},
		}, asOf)
		if err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		if result.Statements != 0 || !result.Stored {
			t.Errorf("RateToDate() = %+v, want no statements and the snapshot stored", result)
		}
		if got := f.snapshotInstants(t, from); len(got) != 1 {
			t.Errorf("the period holds snapshots as of %v, want one", got)
		}
		if got := f.readSnapshotTotals(t, from, asOf); len(got) != 0 {
			t.Errorf("the snapshot holds totals %v, want none", got)
		}
	})

	t.Run("refuses an instant outside the period", func(t *testing.T) {
		from, to := month(-7)
		for _, asOf := range []time.Time{from, from.Add(-time.Hour), to.Add(time.Second)} {
			_, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
				PeriodFrom: from, PeriodTo: to,
			}, asOf)
			want := "as of " + asOf.UTC().Format(time.RFC3339) + " lies outside the period "
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("RateToDate(%s) error = %v, want it to start with %q", asOf, err, want)
			}
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
	})

	t.Run("refuses a period no model prices", func(t *testing.T) {
		from, to := month(-40)

		_, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{"os-todate-unpriced"},
		}, to)
		if !errors.Is(err, pricing.ErrNoModel) {
			t.Fatalf("RateToDate() error = %v, want one matching pricing.ErrNoModel", err)
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
	})

	t.Run("reports an invariant violation and stores nothing", func(t *testing.T) {
		from, to := month(-8)
		const cloud = "os-todate-violation"
		f.seedProject(t, cloud, "proj-violation")
		// An update after the delete reopens the timeline, which bills time the
		// resource's events do not describe a life for.
		broken := instance(cloud, "i-broken", "proj-violation", from, standardSize)
		f.seedResource(t, broken)
		f.seedEvent(t, broken, "ev-late-i-broken-todate", "compute.instance.update",
			broken.deleted.Add(24*time.Hour), `{"state":"active"}`)

		_, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud},
		}, to)
		var violation *metering.ViolationError
		if !errors.As(err, &violation) {
			t.Fatalf("RateToDate() error = %v, want a *metering.ViolationError", err)
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
	})

	t.Run("reports a canceled pass and stores nothing", func(t *testing.T) {
		from, to := month(-9)
		const cloud = "os-todate-canceled"
		f.seedProject(t, cloud, "proj-canceled")
		f.seedResource(t, instance(cloud, "i-canceled", "proj-canceled", from, standardSize))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		_, err := runs.RateToDate(ctx, f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud},
			Counters: counters.Config{Sources: []counters.Source{egressSource}},
			VM:       cancelingQuerier{cancel: cancel},
		}, to)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RateToDate() error = %v, want one matching context.Canceled", err)
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
	})

	t.Run("returns the error of a refused reporting snapshot unchanged", func(t *testing.T) {
		from, to := month(-10)

		// A source whose pool is closed refuses every snapshot the same way.
		refusing, err := source.New(t.Context(), f.reporting.URL)
		if err != nil {
			t.Fatalf("opening the reporting source: %v", err)
		}
		refusing.Close()
		_, want := refusing.Snapshot(t.Context())
		if want == nil {
			t.Fatal("Snapshot() of a closed source error = nil, want it refused")
		}

		_, err = runs.RateToDate(t.Context(), f.engine.Store.Pool(), refusing, runs.Options{
			PeriodFrom: from, PeriodTo: to,
		}, to)
		if err == nil || err.Error() != want.Error() {
			t.Errorf("RateToDate() error = %v, want the snapshot's %v unchanged", err, want)
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
	})

	t.Run("a second call for a stored instant writes nothing", func(t *testing.T) {
		from, to := month(-11)
		const cloud = "os-todate-again"
		f.seedProject(t, cloud, "proj-again")
		f.seedResource(t, instance(cloud, "i-again", "proj-again", from, standardSize))
		opts := runs.Options{PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}}
		asOf := from.Add(5 * 24 * time.Hour)

		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, asOf); err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		want := f.readSnapshotTotals(t, from, asOf)

		// A second instance the second pass would add to the total if it wrote.
		f.seedResource(t, instance(cloud, "i-again-later", "proj-again", from, standardSize))
		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, asOf)
		if err != nil {
			t.Fatalf("RateToDate() again error = %v, want nil", err)
		}
		if result.Stored {
			t.Error("RateToDate() again reported the snapshot stored, want it left to the first call")
		}
		if got := f.readSnapshotTotals(t, from, asOf); !maps.Equal(got, want) {
			t.Errorf("the snapshot totals are %v after the second call, want the first call's %v", got, want)
		}
	})

	t.Run("keeps the newest snapshot and the midnights, and deletes the expired ones", func(t *testing.T) {
		from, to := month(-12)
		opts := runs.Options{PeriodFrom: from, PeriodTo: to, Clouds: []string{"os-todate-retention"}}
		midnight := from.Add(5 * 24 * time.Hour)
		latest := midnight.Add(11 * time.Hour)

		for _, asOf := range []time.Time{midnight, midnight.Add(10 * time.Hour)} {
			if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, asOf); err != nil {
				t.Fatalf("RateToDate(%s) error = %v, want nil", asOf, err)
			}
		}
		// An instant 41 days before the newest one, in an older period, stored
		// just ahead of the call that is to delete it.
		expired := latest.Add(-41 * 24 * time.Hour)
		expiredFrom := time.Date(expired.Year(), expired.Month(), 1, 0, 0, 0, 0, time.UTC)
		if _, err := f.engine.Store.Pool().Exec(t.Context(),
			`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`,
			expiredFrom, expired); err != nil {
			t.Fatalf("seeding the expired snapshot: %v", err)
		}
		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, latest); err != nil {
			t.Fatalf("RateToDate(%s) error = %v, want nil", latest, err)
		}

		want := []time.Time{midnight, latest}
		if got := f.snapshotInstants(t, from); !slices.EqualFunc(got, want, time.Time.Equal) {
			t.Errorf("the period holds snapshots as of %v, want %v", got, want)
		}
		if got := f.snapshotInstants(t, expiredFrom); len(got) != 0 {
			t.Errorf("the older period holds snapshots as of %v, want the expired one deleted", got)
		}
	})
}

// readSnapshotTotals is what one cost snapshot totals, per statement key, as
// the text the column holds.
func (f fixture) readSnapshotTotals(t *testing.T, from, asOf time.Time) map[string]string {
	t.Helper()

	rows, err := f.engine.Store.Pool().Query(t.Context(),
		`SELECT project_id, total::text FROM cost_snapshot_totals WHERE period_from = $1 AND as_of = $2`,
		from, asOf)
	if err != nil {
		t.Fatalf("reading the totals of the snapshot as of %s: %v", asOf, err)
	}
	defer rows.Close()

	totals := make(map[string]string)
	for rows.Next() {
		var key, total string
		if err := rows.Scan(&key, &total); err != nil {
			t.Fatalf("scanning a total of the snapshot as of %s: %v", asOf, err)
		}
		totals[key] = total
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the totals of the snapshot as of %s: %v", asOf, err)
	}
	return totals
}

// snapshotInstants is every instant a cost snapshot of the period is stored
// as of, oldest first.
func (f fixture) snapshotInstants(t *testing.T, from time.Time) []time.Time {
	t.Helper()

	rows, err := f.engine.Store.Pool().Query(t.Context(),
		`SELECT as_of FROM cost_snapshots WHERE period_from = $1 ORDER BY as_of`, from)
	if err != nil {
		t.Fatalf("reading the cost snapshots of %s: %v", from, err)
	}
	defer rows.Close()

	var instants []time.Time
	for rows.Next() {
		var asOf time.Time
		if err := rows.Scan(&asOf); err != nil {
			t.Fatalf("scanning a cost snapshot of %s: %v", from, err)
		}
		instants = append(instants, asOf)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the cost snapshots of %s: %v", from, err)
	}
	return instants
}

// countRunTables is how many rows each table a run or a period writes holds.
func (f fixture) countRunTables(t *testing.T) map[string]int {
	t.Helper()

	counts := make(map[string]int)
	for _, table := range []string{"runs", "usage_records", "rated_records", "project_statements", "billing_periods"} {
		var count int
		if err := f.engine.Store.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+table).Scan(&count); err != nil {
			t.Fatalf("counting the rows of %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}
