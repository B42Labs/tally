package runs_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
			Counters:            counters.Config{Sources: []counters.Source{egressSource}},
			VM:                  cancelingQuerier{cancel: cancel},
			ToDateResourceTypes: []string{resourceType},
		}, to)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RateToDate() error = %v, want one matching context.Canceled", err)
		}
		if got := f.snapshotInstants(t, from); len(got) != 0 {
			t.Errorf("the period holds snapshots as of %v, want none", got)
		}
		if got := f.readSnapshotResources(t, from); len(got) != 0 {
			t.Errorf("the period holds per-resource rows %v, want none", got)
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

// volumePricingDocument is pricingDocument with a price for volumes, which the
// per-resource rows of a cost snapshot are about: a tenth of a cent per GB and
// hour.
const volumePricingDocument = pricingDocument + `    volume:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.001"
`

// TestRateToDateStoresStateRuns is the per-resource half of a cost snapshot:
// what the current state run of every live volume has been rated in the
// month, which the unattached-volume report of the Reporting API reads.
func TestRateToDateStoresStateRuns(t *testing.T) {
	f := newFixtureWith(t, volumePricingDocument)
	volumes := []string{"volume"}

	t.Run("stores the run of every live volume and nothing else", func(t *testing.T) {
		from, to := month(-3)
		const cloud = "os-todate-volumes"
		f.seedProject(t, cloud, "proj-volumes")
		f.seedResource(t, wholeMonth(cloud, "i-volumes", "proj-volumes", from, to, standardSize))
		// Available, attached on the second day, detached on the fourth: the run
		// it is in at the instant began at the detach.
		detach := from.Add(3 * 24 * time.Hour)
		f.seedVolume(t, cloud, "vol-live", "proj-volumes",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":100}}`},
			volumeEvent{"volume.attach.end", from.Add(24 * time.Hour), `{"state":"in-use"}`},
			volumeEvent{"volume.detach.end", detach, `{"state":"available"}`})
		f.seedVolume(t, cloud, "vol-gone", "proj-volumes",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":10}}`},
			volumeEvent{"volume.delete.end", from.Add(48 * time.Hour), ""})
		asOf := from.Add(5 * 24 * time.Hour)

		plain := runs.Options{PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}}
		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, plain, asOf); err != nil {
			t.Fatalf("RateToDate() without resource types error = %v, want nil", err)
		}
		if got := f.readSnapshotResources(t, from); len(got) != 0 {
			t.Errorf("the snapshot without resource types holds per-resource rows %v, want none", got)
		}
		want := f.readSnapshotTotals(t, from, asOf)
		f.deleteSnapshot(t, from, asOf)

		withVolumes := plain
		withVolumes.ToDateResourceTypes = volumes
		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, withVolumes, asOf)
		if err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		if !result.Stored {
			t.Errorf("RateToDate() = %+v, want the snapshot stored", result)
		}
		if got := f.readSnapshotTotals(t, from, asOf); !maps.Equal(got, want) {
			t.Errorf("the snapshot totals are %v, want the %v of a snapshot without resource types", got, want)
		}
		// 48 hours of 100 GB at 0.001 an hour since the detach.
		wantRows := []snapshotResource{{
			asOf: asOf, resourceID: "vol-live", state: "available",
			stateFrom: detach, amount: "4.80", currency: "EUR",
		}}
		if got := f.readSnapshotResources(t, from); !slices.EqualFunc(got, wantRows, snapshotResource.equal) {
			t.Errorf("the snapshot holds per-resource rows %v, want %v", got, wantRows)
		}
	})

	t.Run("keeps the rows of the newest snapshot of a period", func(t *testing.T) {
		from, to := month(-4)
		const cloud = "os-todate-newest"
		f.seedProject(t, cloud, "proj-newest")
		f.seedVolume(t, cloud, "vol-newest", "proj-newest",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":10}}`})
		opts := runs.Options{PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateResourceTypes: volumes}
		// A midnight first: it keeps its snapshot, but not its rows.
		first, second := from.Add(2*24*time.Hour), from.Add(2*24*time.Hour+5*time.Hour)

		for _, asOf := range []time.Time{first, second} {
			if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, asOf); err != nil {
				t.Fatalf("RateToDate(%s) error = %v, want nil", asOf, err)
			}
		}

		if got := f.snapshotInstants(t, from); !slices.EqualFunc(got, []time.Time{first, second}, time.Time.Equal) {
			t.Errorf("the period holds snapshots as of %v, want the midnight and the newest", got)
		}
		// 53 hours of 10 GB since the period start, where the create lies before.
		wantRows := []snapshotResource{{
			asOf: second, resourceID: "vol-newest", state: "available",
			stateFrom: from, amount: "0.53", currency: "EUR",
		}}
		if got := f.readSnapshotResources(t, from); !slices.EqualFunc(got, wantRows, snapshotResource.equal) {
			t.Errorf("the period holds per-resource rows %v, want only the newest snapshot's %v", got, wantRows)
		}
	})

	t.Run("leaves the rows of the closing snapshot to the next period", func(t *testing.T) {
		from, to := month(-6)
		const cloud = "os-todate-closing"
		f.seedProject(t, cloud, "proj-closing")
		f.seedVolume(t, cloud, "vol-closing", "proj-closing",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":10}}`})

		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateResourceTypes: volumes,
		}, to); err != nil {
			t.Fatalf("RateToDate(%s) error = %v, want nil", to, err)
		}
		next := to.AddDate(0, 1, 0)
		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: to, PeriodTo: next, Clouds: []string{cloud}, ToDateResourceTypes: volumes,
		}, to.Add(24*time.Hour)); err != nil {
			t.Fatalf("RateToDate(%s) error = %v, want nil", to.Add(24*time.Hour), err)
		}

		got := f.readSnapshotResources(t, from)
		if len(got) != 1 || !got[0].asOf.Equal(to) {
			t.Errorf("the closed period holds per-resource rows %v, want the one of its closing snapshot", got)
		}
		if got := f.readSnapshotResources(t, to); len(got) != 1 {
			t.Errorf("the next period holds per-resource rows %v, want one", got)
		}
	})

	t.Run("writes no row for an instant another process stored", func(t *testing.T) {
		from, to := month(-8)
		const cloud = "os-todate-stored"
		f.seedProject(t, cloud, "proj-stored")
		f.seedVolume(t, cloud, "vol-stored", "proj-stored",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":10}}`})
		asOf := from.Add(24 * time.Hour)
		if _, err := f.engine.Store.Pool().Exec(t.Context(),
			`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`,
			from, asOf); err != nil {
			t.Fatalf("storing the snapshot as another process would: %v", err)
		}

		result, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateResourceTypes: volumes,
		}, asOf)
		if err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}
		if result.Stored {
			t.Error("RateToDate() reported the snapshot stored, want it left to the other process")
		}
		if got := f.readSnapshotResources(t, from); len(got) != 0 {
			t.Errorf("the period holds per-resource rows %v, want none", got)
		}
	})
}

// TestRateToDateStoresLiveRecords is the per-draft half of a cost snapshot:
// what every usage draft of a live instance was rated in the month, which the
// instance usage report of the Reporting API prices the running month from.
func TestRateToDateStoresLiveRecords(t *testing.T) {
	f := newFixtureWith(t, volumePricingDocument)
	instances := []string{resourceType}
	const doubled = `{"state":"active","size":{"vcpus":8,"ram_gb":8,"disk_gb":80,"flavor":"m1.xlarge"}}`

	t.Run("stores a row per draft of a live instance and nothing else", func(t *testing.T) {
		from, to := month(-3)
		const cloud = "os-todate-records"
		f.seedProject(t, cloud, "proj-records")
		live := wholeMonth(cloud, "i-live", "proj-records", from, to, standardSize)
		f.seedResource(t, live)
		resize := from.Add(48 * time.Hour)
		f.seedEvent(t, live, "ev-resize-i-live", "compute.instance.resize.end", resize, doubled)
		f.seedResource(t, instance(cloud, "i-gone", "proj-records", from, standardSize))
		f.seedVolume(t, cloud, "vol-live", "proj-records",
			volumeEvent{"volume.create.end", from.Add(-24 * time.Hour), `{"state":"available","size":{"size_gb":100}}`})
		asOf := from.Add(5 * 24 * time.Hour)

		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
			PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateRecordTypes: instances,
		}, asOf); err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}

		// 48 hours of 4 vCPUs at 0.02 and 8 GB at 0.005, then 72 hours at twice
		// the vCPUs.
		want := []string{
			"i-live " + stamp(from) + " " + stamp(resize) + " 5.76 EUR",
			"i-live " + stamp(resize) + " " + stamp(asOf) + " 14.40 EUR",
		}
		if got := f.readSnapshotRecords(t, from); !slices.Equal(got, want) {
			t.Errorf("the snapshot holds the records %q, want %q", got, want)
		}
		if got := f.readSnapshotResources(t, from); len(got) != 0 {
			t.Errorf("the snapshot holds per-resource rows %v, want none without resource types", got)
		}
	})

	t.Run("keeps the rows of the newest snapshot of a period", func(t *testing.T) {
		from, to := month(-4)
		const cloud = "os-todate-records-newest"
		f.seedProject(t, cloud, "proj-newest")
		f.seedResource(t, wholeMonth(cloud, "i-newest", "proj-newest", from, to, standardSize))
		// A midnight first: it keeps its snapshot, but not its rows.
		first, second := from.Add(2*24*time.Hour), from.Add(2*24*time.Hour+5*time.Hour)

		for _, asOf := range []time.Time{first, second} {
			if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, runs.Options{
				PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateRecordTypes: instances,
			}, asOf); err != nil {
				t.Fatalf("RateToDate(%s) error = %v, want nil", asOf, err)
			}
		}

		if got := f.snapshotInstants(t, from); !slices.EqualFunc(got, []time.Time{first, second}, time.Time.Equal) {
			t.Errorf("the period holds snapshots as of %v, want the midnight and the newest", got)
		}
		want := []string{"i-newest " + stamp(from) + " " + stamp(second) + " 6.36 EUR"}
		if got := f.readSnapshotRecords(t, from); !slices.Equal(got, want) {
			t.Errorf("the period holds the records %q, want only the newest snapshot's %q", got, want)
		}
	})

	t.Run("the rows of an instance add up to what a run rates for it", func(t *testing.T) {
		from, to := month(-5)
		const cloud = "os-todate-records-run"
		f.seedProject(t, cloud, "proj-run")
		live := wholeMonth(cloud, "i-run", "proj-run", from, to, standardSize)
		f.seedResource(t, live)
		// Instants off the hour, so that every record rounds.
		for i, event := range []struct {
			after   time.Duration
			payload string
		}{
			{50*time.Hour + 7*time.Minute + 13*time.Second, `{"state":"shutoff"}`},
			{91*time.Hour + 41*time.Minute + 2*time.Second, `{"state":"active"}`},
			{213*time.Hour + 11*time.Minute + 59*time.Second, doubled},
		} {
			f.seedEvent(t, live, fmt.Sprintf("ev-run-%d", i), "compute.instance.update", from.Add(event.after), event.payload)
		}
		opts := runs.Options{PeriodFrom: from, PeriodTo: to, Clouds: []string{cloud}, ToDateRecordTypes: instances}

		run, err := f.execute(t, opts)
		if err != nil {
			t.Fatalf("Execute() error = %v, want nil", err)
		}
		if _, err := runs.RateToDate(t.Context(), f.engine.Store.Pool(), f.source, opts, to); err != nil {
			t.Fatalf("RateToDate() error = %v, want nil", err)
		}

		rows, err := f.engine.Store.Pool().Query(t.Context(),
			`SELECT u.resource_id, u.from_ts, u.to_ts, sum(r.amount)::text, max(r.currency)
			 FROM usage_records u JOIN rated_records r ON r.usage_record_id = u.id
			 WHERE u.run_id = $1 GROUP BY u.id ORDER BY u.resource_id, u.from_ts`, run.RunID)
		if err != nil {
			t.Fatalf("reading the rated records of the run: %v", err)
		}
		want := recordLines(t, rows)
		if len(want) != 4 {
			t.Fatalf("the run rated the records %q, want the four the events make", want)
		}
		if got := f.readSnapshotRecords(t, from); !slices.Equal(got, want) {
			t.Errorf("the snapshot holds the records %q, want the run's %q", got, want)
		}
	})
}

// stamp renders an instant the way recordLines does.
func stamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339)
}

// recordLines renders rows of a resource, the bounds of an interval, an amount
// as text and a currency.
func recordLines(t *testing.T, rows pgx.Rows) []string {
	t.Helper()

	lines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var id, amount, currency string
		var from, to time.Time
		if err := row.Scan(&id, &from, &to, &amount, &currency); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s %s %s %s", id, stamp(from), stamp(to), amount, currency), nil
	})
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	return lines
}

// readSnapshotRecords is every per-draft row the snapshots of the period hold,
// ordered by instant, resource and interval.
func (f fixture) readSnapshotRecords(t *testing.T, from time.Time) []string {
	t.Helper()

	rows, err := f.engine.Store.Pool().Query(t.Context(),
		`SELECT resource_id, from_ts, to_ts, amount::text, currency
		 FROM cost_snapshot_records WHERE period_from = $1 ORDER BY as_of, resource_id, from_ts`, from)
	if err != nil {
		t.Fatalf("reading the per-draft rows of %s: %v", from, err)
	}
	return recordLines(t, rows)
}

// volumeEvent is one event of a volume a case seeds. An empty payload is
// stored as NULL.
type volumeEvent struct {
	eventType string
	ts        time.Time
	payload   string
}

// seedVolume writes the projection row and the events of one volume. The row
// is created at the first event and deleted at a delete event, which is what
// the candidate query selects on.
func (f fixture) seedVolume(t *testing.T, cloud, id, project string, events ...volumeEvent) {
	t.Helper()

	var deleted *time.Time
	for _, e := range events {
		if strings.HasPrefix(e.eventType, "volume.delete") {
			deleted = &e.ts
		}
	}
	last := events[len(events)-1]
	if _, err := f.reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
		                                state, created_at, deleted_at, last_event_type, last_event_at,
		                                first_event_at)
		 VALUES ($1, $2, 'volume', $3, $4, 'available', $5, $6, $7, $8, $5)`,
		cloud, platform, id, project, events[0].ts, deleted, last.eventType, last.ts); err != nil {
		t.Fatalf("seeding the projection row of %s: %v", id, err)
	}
	for i, e := range events {
		var body any
		if e.payload != "" {
			body = e.payload
		}
		if _, err := f.reporting.Store.Pool().Exec(t.Context(),
			`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
			                     resource_type, resource_id, project_id, payload)
			 VALUES ($1, $2, $3, $4, $5, 'volume', $6, $7, $8::jsonb)`,
			fmt.Sprintf("ev-%s-%d", id, i), e.ts, e.eventType, platform, cloud, id, project, body); err != nil {
			t.Fatalf("seeding event %d of %s: %v", i, id, err)
		}
	}
}

// deleteSnapshot removes one cost snapshot, its totals and its rows with it.
func (f fixture) deleteSnapshot(t *testing.T, from, asOf time.Time) {
	t.Helper()

	if _, err := f.engine.Store.Pool().Exec(t.Context(),
		`DELETE FROM cost_snapshots WHERE period_from = $1 AND as_of = $2`, from, asOf); err != nil {
		t.Fatalf("deleting the snapshot as of %s: %v", asOf, err)
	}
}

// snapshotResource is one per-resource row of a cost snapshot, with the amount
// as the text the column holds.
type snapshotResource struct {
	asOf       time.Time
	resourceID string
	state      string
	stateFrom  time.Time
	amount     string
	currency   string
}

// equal compares two rows with their instants compared as instants.
func (r snapshotResource) equal(o snapshotResource) bool {
	return r.asOf.Equal(o.asOf) && r.resourceID == o.resourceID && r.state == o.state &&
		r.stateFrom.Equal(o.stateFrom) && r.amount == o.amount && r.currency == o.currency
}

// readSnapshotResources is every per-resource row the snapshots of the period
// hold, ordered by instant and resource.
func (f fixture) readSnapshotResources(t *testing.T, from time.Time) []snapshotResource {
	t.Helper()

	rows, err := f.engine.Store.Pool().Query(t.Context(),
		`SELECT as_of, resource_id, state, state_from, amount::text, currency
		 FROM cost_snapshot_resources WHERE period_from = $1 ORDER BY as_of, resource_id`, from)
	if err != nil {
		t.Fatalf("reading the per-resource rows of %s: %v", from, err)
	}
	defer rows.Close()

	var found []snapshotResource
	for rows.Next() {
		var r snapshotResource
		if err := rows.Scan(&r.asOf, &r.resourceID, &r.state, &r.stateFrom, &r.amount, &r.currency); err != nil {
			t.Fatalf("scanning a per-resource row of %s: %v", from, err)
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the per-resource rows of %s: %v", from, err)
	}
	return found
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
