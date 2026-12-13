package scheduler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/engine/period"
	"github.com/b42labs/tally/internal/engine/scheduler"
)

// errRating stands for whatever makes the rating of an instant fail.
var errRating = errors.New("the reporting database did not answer")

// The clock of the cases: the 13th of a running month at 09:20, when the
// instants due are that day's midnight and 09:00.
var (
	toDateNow      = time.Date(2026, 12, 13, 9, 20, 0, 0, time.UTC)
	toDateMidnight = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	toDateNine     = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	decemberFrom   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

// toDateCall is one call a rater received.
type toDateCall struct {
	month string
	asOf  time.Time
}

// resetSnapshots empties the cost snapshots and the pricing models, the
// tables TickToDate reads.
func (f fixture) resetSnapshots(t *testing.T) {
	t.Helper()

	if _, err := f.db.Store.Pool().Exec(t.Context(), `TRUNCATE cost_snapshots, pricing_models CASCADE`); err != nil {
		t.Fatalf("emptying the cost snapshots and the pricing models: %v", err)
	}
}

// seedSnapshot stores the cost snapshot of a period as of an instant, the row
// runs.RateToDate opens.
func (f fixture) seedSnapshot(t *testing.T, from, asOf time.Time) {
	t.Helper()

	if _, err := f.db.Store.Pool().Exec(t.Context(),
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`,
		from, asOf); err != nil {
		t.Fatalf("seeding the cost snapshot of %s as of %s: %v", period.Format(from), asOf, err)
	}
}

// snapshotRater is a ToDateRater that records the instants it was called for
// and stores the snapshot a real rating would, with one statement.
func (f fixture) snapshotRater(t *testing.T, calls *[]toDateCall) scheduler.ToDateRater {
	t.Helper()

	return func(_ context.Context, from, _, asOf time.Time) (int, bool, error) {
		*calls = append(*calls, toDateCall{month: period.Format(from), asOf: asOf})
		f.seedSnapshot(t, from, asOf)
		return 1, true, nil
	}
}

// TestTickToDate is the to-date half of a tick against a database: which
// instants it hands the rater, what it skips because it is stored already,
// what interval 0 removes, and how a failing rating ends it.
func TestTickToDate(t *testing.T) {
	f := newFixture(t)

	t.Run("rates the missing instants once", func(t *testing.T) {
		f.resetSnapshots(t)
		f.seedModel(t, "v1", marchFrom)
		var calls []toDateCall
		opts := scheduler.ToDateOptions{IntervalHours: 1, Rate: f.snapshotRater(t, &calls)}

		report, err := scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow, opts)
		if err != nil {
			t.Fatalf("TickToDate() error = %v, want nil", err)
		}
		want := []toDateCall{{"2026-12", toDateMidnight}, {"2026-12", toDateNine}}
		if !equalCalls(calls, want) {
			t.Errorf("the rater was called for %v, want %v", calls, want)
		}
		if len(report.Steps) != 2 || report.Steps[1].Month != "2026-12" ||
			!report.Steps[1].AsOf.Equal(toDateNine) || report.Steps[1].Statements != 1 || !report.Steps[1].Stored {
			t.Errorf("TickToDate() steps = %+v, want one per rated instant", report.Steps)
		}

		// A second tick within the same hour finds both snapshots stored.
		calls = nil
		report, err = scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow.Add(30*time.Minute), opts)
		if err != nil {
			t.Fatalf("TickToDate() again error = %v, want nil", err)
		}
		if len(calls) != 0 || len(report.Steps) != 0 {
			t.Errorf("the second tick rated %v with steps %+v, want nothing", calls, report.Steps)
		}
	})

	t.Run("skips an instant stored already", func(t *testing.T) {
		f.resetSnapshots(t)
		f.seedModel(t, "v1", marchFrom)
		f.seedSnapshot(t, decemberFrom, toDateMidnight)
		var calls []toDateCall

		report, err := scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow,
			scheduler.ToDateOptions{IntervalHours: 1, Rate: f.snapshotRater(t, &calls)})
		if err != nil {
			t.Fatalf("TickToDate() error = %v, want nil", err)
		}
		if want := []toDateCall{{"2026-12", toDateNine}}; !equalCalls(calls, want) {
			t.Errorf("the rater was called for %v, want %v", calls, want)
		}
		if len(report.Steps) != 1 {
			t.Errorf("TickToDate() steps = %+v, want the one rated instant", report.Steps)
		}
	})

	t.Run("interval 0 deletes every snapshot and rates nothing", func(t *testing.T) {
		f.resetSnapshots(t)
		f.seedModel(t, "v1", marchFrom)
		f.seedSnapshot(t, decemberFrom, toDateMidnight)
		f.seedSnapshot(t, decemberFrom, toDateNine)
		f.seedSnapshot(t, februaryFrom, februaryTo)
		var calls []toDateCall
		opts := scheduler.ToDateOptions{IntervalHours: 0, Rate: f.snapshotRater(t, &calls)}

		report, err := scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow, opts)
		if err != nil {
			t.Fatalf("TickToDate() error = %v, want nil", err)
		}
		if report.Removed != 3 || len(report.Steps) != 0 || len(calls) != 0 {
			t.Errorf("TickToDate() = %+v with calls %v, want 3 removed and nothing rated", report, calls)
		}
		if left := f.countSnapshots(t); left != 0 {
			t.Errorf("%d cost snapshots are left, want none", left)
		}

		// On an empty table there is nothing to remove, and that is no error.
		report, err = scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow, opts)
		if err != nil || report.Removed != 0 {
			t.Errorf("TickToDate() over no snapshots = %+v, %v, want 0 removed and nil", report, err)
		}
	})

	t.Run("a failed rating ends the walk and is returned", func(t *testing.T) {
		f.resetSnapshots(t)
		f.seedModel(t, "v1", marchFrom)
		var calls []toDateCall
		failing := func(_ context.Context, from, _, asOf time.Time) (int, bool, error) {
			calls = append(calls, toDateCall{month: period.Format(from), asOf: asOf})
			return 0, false, errRating
		}
		// The 1st at 05:00, where two instants are due: November's end, then
		// 05:00 of December.
		now := time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC)

		report, err := scheduler.TickToDate(t.Context(), f.db.Store.Pool(), now,
			scheduler.ToDateOptions{IntervalHours: 1, Rate: failing})
		if !errors.Is(err, errRating) {
			t.Fatalf("TickToDate() error = %v, want one matching the rater's", err)
		}
		if want := []toDateCall{{"2026-11", decemberFrom}}; !equalCalls(calls, want) {
			t.Errorf("the rater was called for %v, want the first instant alone", calls)
		}
		if len(report.Steps) != 1 || !errors.Is(report.Steps[0].Err, errRating) || report.Steps[0].Month != "2026-11" {
			t.Errorf("TickToDate() steps = %+v, want the failed one carrying its error", report.Steps)
		}
	})

	t.Run("no stored model rates nothing", func(t *testing.T) {
		f.resetSnapshots(t)
		var calls []toDateCall

		report, err := scheduler.TickToDate(t.Context(), f.db.Store.Pool(), toDateNow,
			scheduler.ToDateOptions{IntervalHours: 1, Rate: f.snapshotRater(t, &calls)})
		if err != nil {
			t.Fatalf("TickToDate() error = %v, want nil", err)
		}
		if len(calls) != 0 || len(report.Steps) != 0 {
			t.Errorf("TickToDate() rated %v with steps %+v, want nothing", calls, report.Steps)
		}
	})

	t.Run("a canceled context rates nothing", func(t *testing.T) {
		f.resetSnapshots(t)
		f.seedModel(t, "v1", marchFrom)
		var calls []toDateCall
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := scheduler.TickToDate(ctx, f.db.Store.Pool(), toDateNow,
			scheduler.ToDateOptions{IntervalHours: 1, Rate: f.snapshotRater(t, &calls)})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("TickToDate() error = %v, want one matching context.Canceled", err)
		}
		if len(calls) != 0 {
			t.Errorf("the rater was called for %v, want nothing", calls)
		}
	})
}

// countSnapshots is how many cost snapshots the database holds.
func (f fixture) countSnapshots(t *testing.T) int {
	t.Helper()

	var count int
	if err := f.db.Store.Pool().QueryRow(t.Context(), `SELECT count(*) FROM cost_snapshots`).Scan(&count); err != nil {
		t.Fatalf("counting the cost snapshots: %v", err)
	}
	return count
}

// equalCalls reports whether two lists of rater calls name the same instants
// of the same months, in the same order.
func equalCalls(got, want []toDateCall) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].month != want[i].month || !got[i].asOf.Equal(want[i].asOf) {
			return false
		}
	}
	return true
}
