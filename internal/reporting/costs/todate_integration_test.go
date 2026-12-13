// This file pins what the Reporting API reads of the cost snapshots of a real
// engine database as tally_reporting: the newest snapshot and its totals, the
// snapshots of the nine midnights before it, the empty snapshot, the cache of
// the newest one, and the error of an engine database below migration 6. The
// reads run under the grants of engine migration 6; the seeding writes as the
// owner.
package costs_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	enginestore "github.com/b42labs/tally/internal/engine/store"
	"github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
)

func TestToDate(t *testing.T) {
	f := newFixture(t)
	day := func(d int, hour int) time.Time { return time.Date(2026, 6, d, hour, 0, 0, 0, time.UTC) }
	mayFrom := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	computed := time.Date(2026, 6, 10, 11, 4, 0, 0, time.UTC)

	t.Run("returns false without a snapshot", func(t *testing.T) {
		view, ok, err := f.store.ToDate(t.Context())
		if err != nil || ok {
			t.Fatalf("ToDate() = %+v, %v, %v, want false and a nil error", view, ok, err)
		}
	})

	// The midnights m0 to m8 are the 10th to the 2nd of June. The 1st is m9,
	// and May's closing snapshot there is past the window; the 9th at 11:00
	// is no midnight. Neither is read.
	f.seedSnapshot(t, mayFrom, day(1, 0), "2026-05", computed, "os-prod/proj-1=300.00")
	f.seedSnapshot(t, juneFrom, day(2, 0), "2026-06", computed, "os-prod/proj-1=10.00")
	f.seedSnapshot(t, juneFrom, day(7, 0), "2026-06", computed)
	f.seedSnapshot(t, juneFrom, day(9, 0), "2026-06", computed, "os-prod/proj-1=70.00", "os-dr/proj%20two=7.50")
	f.seedSnapshot(t, juneFrom, day(9, 11), "2026-06", computed, "os-prod/proj-1=75.00")
	f.seedSnapshot(t, juneFrom, day(10, 0), "2026-06", computed, "os-prod/proj-1=80.00", "os-dr/proj%20two=8.00")
	f.seedSnapshot(t, juneFrom, day(10, 11), "2026-06", computed, "os-prod/proj-1=84.25", "os-dr/proj%20two=8.40")
	want := "newest 2026-06-01T00:00:00Z 2026-06-10T11:00:00Z 2026-06 computed 2026-06-10T11:04:00Z:" +
		" os-dr/proj%20two=os-dr|proj two|8.40 EUR, os-prod/proj-1=os-prod|proj-1|84.25 EUR\n" +
		"day start 2026-06-01T00:00:00Z 2026-06-10T00:00:00Z 2026-06 computed 2026-06-10T11:04:00Z:" +
		" os-dr/proj%20two=os-dr|proj two|8.00 EUR, os-prod/proj-1=os-prod|proj-1|80.00 EUR\n" +
		"day start 2026-06-01T00:00:00Z 2026-06-09T00:00:00Z 2026-06 computed 2026-06-10T11:04:00Z:" +
		" os-dr/proj%20two=os-dr|proj two|7.50 EUR, os-prod/proj-1=os-prod|proj-1|70.00 EUR\n" +
		"day start 2026-06-01T00:00:00Z 2026-06-07T00:00:00Z 2026-06 computed 2026-06-10T11:04:00Z:\n" +
		"day start 2026-06-01T00:00:00Z 2026-06-02T00:00:00Z 2026-06 computed 2026-06-10T11:04:00Z:" +
		" os-prod/proj-1=os-prod|proj-1|10.00 EUR\n"

	t.Run("reads the newest snapshot, its totals and the stored day starts", func(t *testing.T) {
		view, ok, err := f.store.ToDate(t.Context())
		if err != nil || !ok {
			t.Fatalf("ToDate() = %v, %v, want true and a nil error", ok, err)
		}
		if got := renderToDate(view); got != want {
			t.Errorf("ToDate() =\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("reads a snapshot stored without totals as an empty map", func(t *testing.T) {
		view, _, err := f.store.ToDate(t.Context())
		if err != nil {
			t.Fatalf("ToDate() error = %v, want nil", err)
		}
		if len(view.DayStarts) != 4 || view.DayStarts[2].Totals == nil || len(view.DayStarts[2].Totals) != 0 {
			t.Errorf("ToDate() day starts = %+v, want the 7th as the third with an empty map", view.DayStarts)
		}
	})

	t.Run("serves the newest snapshot it read last without reading its totals again", func(t *testing.T) {
		if _, _, err := f.store.ToDate(t.Context()); err != nil {
			t.Fatalf("ToDate() error = %v, want nil", err)
		}
		// The engine never changes a stored snapshot; deleting its totals is
		// how this test tells a read of them from the cache.
		f.exec(t, `DELETE FROM cost_snapshot_totals WHERE as_of = $1`, day(10, 11))
		view, ok, err := f.store.ToDate(t.Context())
		if err != nil || !ok {
			t.Fatalf("ToDate() = %v, %v, want true and a nil error", ok, err)
		}
		if got := renderToDate(view); got != want {
			t.Errorf("ToDate() over an unchanged newest snapshot =\n%s\nwant the cached\n%s", got, want)
		}

		// A snapshot computed again is another snapshot, and its totals are
		// read: there are none now.
		f.exec(t, `UPDATE cost_snapshots SET computed_at = computed_at + interval '1 minute' WHERE as_of = $1`,
			day(10, 11))
		view, _, err = f.store.ToDate(t.Context())
		if err != nil {
			t.Fatalf("ToDate() error = %v, want nil", err)
		}
		if view.Newest.Totals == nil || len(view.Newest.Totals) != 0 ||
			!view.Newest.ComputedAt.Equal(computed.Add(time.Minute)) {
			t.Errorf("ToDate() newest = %+v, want the one computed a minute later, with an empty map", view.Newest)
		}
	})

	t.Run("forgets the view once no snapshot is stored", func(t *testing.T) {
		f.exec(t, `DELETE FROM cost_snapshot_totals`)
		f.exec(t, `DELETE FROM cost_snapshots`)
		if _, ok, err := f.store.ToDate(t.Context()); err != nil || ok {
			t.Fatalf("ToDate() = %v, %v, want false and a nil error", ok, err)
		}

		// The same row stored again is read again, totals and all.
		f.seedSnapshot(t, juneFrom, day(10, 11), "2026-06", computed, "os-prod/proj-1=84.25")
		view, ok, err := f.store.ToDate(t.Context())
		if err != nil || !ok {
			t.Fatalf("ToDate() = %v, %v, want true and a nil error", ok, err)
		}
		if got := view.Newest.Totals["os-prod/proj-1"].Amount.StringFixed(2); got != "84.25" {
			t.Errorf("ToDate() newest totals = %+v, want os-prod/proj-1 at 84.25", view.Newest.Totals)
		}
	})

	t.Run("refuses a total that is no number and a key it cannot read", func(t *testing.T) {
		for i, tc := range []struct{ name, key, total string }{
			{name: "a total that is no number", key: "os-prod/proj-nan", total: "NaN"},
			{name: "a key without a slash", key: "proj-no-cloud", total: "1.00"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.seedSnapshot(t, juneFrom, day(11, i), "2026-06", computed, tc.key+"="+tc.total)
				view, ok, err := f.store.ToDate(t.Context())
				if err == nil || !strings.Contains(err.Error(), tc.key) {
					t.Errorf("ToDate() = %+v, %v, %v, want an error naming %s", view, ok, err, tc.key)
				}
				f.exec(t, `DELETE FROM cost_snapshot_totals WHERE as_of = $1`, day(11, i))
				f.exec(t, `DELETE FROM cost_snapshots WHERE as_of = $1`, day(11, i))
			})
		}
	})
}

func TestToDateBelowMigration6(t *testing.T) {
	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	if _, err := enginestore.MigrateDownTo(t.Context(), db.URL, 5); err != nil {
		t.Fatalf("MigrateDownTo(5) error = %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, db.URL, enginestore.ReportingRole, reportingPassword), 1)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)

	view, ok, err := s.ToDate(t.Context())
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Errorf("ToDate() = %+v, %v, %v, want the PgError 42P01 of a missing table", view, ok, err)
	}
}

// seedSnapshot stores one cost snapshot as the owner, with one EUR total per
// "key=amount".
func (f fixture) seedSnapshot(t *testing.T, periodFrom, asOf time.Time, version string,
	computedAt time.Time, totals ...string,
) {
	t.Helper()

	f.exec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version, computed_at)
	           VALUES ($1, $2, $3, $4)`, periodFrom, asOf, version, computedAt)
	for _, total := range totals {
		key, amount, _ := strings.Cut(total, "=")
		f.exec(t, `INSERT INTO cost_snapshot_totals (period_from, as_of, project_id, total, currency)
		           VALUES ($1, $2, $3, $4, 'EUR')`, periodFrom, asOf, key, numeric(t, amount))
	}
}

// renderToDate spells a view one snapshot per line, the newest first.
func renderToDate(view costs.ToDate) string {
	var b strings.Builder
	b.WriteString("newest " + renderSnapshot(view.Newest))
	for _, snap := range view.DayStarts {
		b.WriteString("day start " + renderSnapshot(snap))
	}
	return b.String()
}

// renderSnapshot spells one snapshot and its totals, sorted by key.
func renderSnapshot(snap costs.Snapshot) string {
	totals := make([]string, 0, len(snap.Totals))
	for _, key := range slices.Sorted(maps.Keys(snap.Totals)) {
		total := snap.Totals[key]
		totals = append(totals, fmt.Sprintf("%s=%s|%s|%s %s",
			key, total.Cloud, total.ProjectID, total.Amount.StringFixed(2), total.Currency))
	}
	line := fmt.Sprintf("%s %s %s computed %s:", snap.PeriodFrom.Format(time.RFC3339),
		snap.AsOf.Format(time.RFC3339), snap.PricingVersion, snap.ComputedAt.Format(time.RFC3339))
	if len(totals) > 0 {
		line += " " + strings.Join(totals, ", ")
	}
	return line + "\n"
}
