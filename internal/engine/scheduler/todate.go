package scheduler

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/engine/period"
	"github.com/b42labs/tally/internal/engine/store/sqlcgen"
)

// ToDateRater rates one billing period up to asOf and stores the totals as a
// cost snapshot. It is what the CLI wires runs.RateToDate into, for the reason
// Executor is injected: everything a rating needs beside the engine database is
// the caller's. It returns how many statements the snapshot holds, and false
// where another process had stored that snapshot already.
type ToDateRater func(ctx context.Context, periodFrom, periodTo, asOf time.Time) (statements int, stored bool, err error)

// ToDateOptions is how one tick rates the running month to date.
type ToDateOptions struct {
	// IntervalHours is how many hours lie between two instants the running
	// month is rated up to, counted from midnight UTC. 0 turns the rating off,
	// and the configuration holds every other value to a divisor of a day.
	IntervalHours int
	// Rate rates one instant. It is called at most once per instant per tick.
	Rate ToDateRater
}

// ToDateReport is what one call to TickToDate did.
type ToDateReport struct {
	// Steps holds one entry per instant that was rated, in the order they were
	// rated. An instant the pre-check finds stored carries no step.
	Steps []ToDateStep
	// Removed is how many snapshots were deleted because the interval is 0.
	Removed int64
}

// ToDateStep is one instant a tick rated.
type ToDateStep struct {
	// Month is the billing month, as YYYY-MM.
	Month string
	// AsOf is the instant the month was rated up to.
	AsOf time.Time
	// Statements is how many statements the snapshot holds.
	Statements int
	// Stored is false where another process had stored the snapshot already.
	Stored bool
	// Err is what went wrong rating this instant.
	Err error
}

// toDateInstant is one instant a tick rates a billing month up to: the period
// [PeriodFrom, PeriodTo) and the exclusive end AsOf of the rated interval.
type toDateInstant struct {
	PeriodFrom, PeriodTo, AsOf time.Time
}

// TickToDate rates the running month up to the instants that are due and
// stores each as a cost snapshot, which is what the budget and cost anomaly
// alerts of the Reporting API read. It runs after Tick on every tick of
// tally-engine tick, and now is the clock the way it is for Tick.
//
// Interval 0 deletes every stored snapshot, reports the count in Removed and
// rates nothing: a deployment that turned the rating off is left with no
// snapshot whose age the stale-cost alert would read forever.
//
// Otherwise the instants are the ones toDateDue names. An instant whose
// snapshot is stored already is skipped without a step, so a second tick
// within the same interval rates nothing. The first instant whose rating fails
// carries the error in its step, ends the walk, and is what TickToDate returns.
// There is no backoff: a rating that keeps failing fails every tick, and the
// failed Job is the signal.
func TickToDate(ctx context.Context, engine *pgxpool.Pool, now time.Time, opts ToDateOptions) (ToDateReport, error) {
	var report ToDateReport
	q := sqlcgen.New(engine)

	if opts.IntervalHours == 0 {
		removed, err := q.DeleteAllCostSnapshots(ctx)
		if err != nil {
			return report, fmt.Errorf("deleting the cost snapshots: %w", err)
		}
		report.Removed = removed
		return report, nil
	}

	firstModel, err := q.EarliestPricingValidFrom(ctx)
	if err != nil {
		return report, fmt.Errorf("reading the earliest pricing model: %w", err)
	}
	var priced *time.Time
	if firstModel.Valid {
		priced = &firstModel.Time
	}

	for _, due := range toDateDue(now, opts.IntervalHours, priced) {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		month := period.Format(due.PeriodFrom)
		stored, err := q.HasCostSnapshot(ctx, sqlcgen.HasCostSnapshotParams{
			PeriodFrom: timestamptz(due.PeriodFrom),
			AsOf:       timestamptz(due.AsOf),
		})
		if err != nil {
			return report, fmt.Errorf("reading the cost snapshot of %s as of %s: %w",
				month, due.AsOf.Format(time.RFC3339), err)
		}
		if stored {
			continue
		}

		step := ToDateStep{Month: month, AsOf: due.AsOf}
		step.Statements, step.Stored, step.Err = opts.Rate(ctx, due.PeriodFrom, due.PeriodTo, due.AsOf)
		report.Steps = append(report.Steps, step)
		if step.Err != nil {
			return report, fmt.Errorf("rating %s to date as of %s: %w",
				month, due.AsOf.Format(time.RFC3339), step.Err)
		}
	}
	return report, nil
}

// toDateDue names the instants a tick at now rates a month up to, at most two
// and in this order:
//
//  1. The start of today, UTC, in the month that contains the instant just
//     before it. On the 1st that is the previous month, rated to its end: the
//     snapshot that closes it.
//  2. now truncated to a multiple of intervalHours since 00:00 UTC, in the
//     running month, where that is later than the start of today.
//
// An instant whose month begins before the first month a stored model prices
// is dropped, and so is every instant where priced is nil: a deployment that
// has not imported a price list is told so by the month walk, not by a failing
// rating every hour.
func toDateDue(now time.Time, intervalHours int, priced *time.Time) []toDateInstant {
	if priced == nil {
		return nil
	}
	first := firstPricedMonth(*priced)

	utc := now.UTC()
	day := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	candidates := []toDateInstant{{PeriodFrom: monthStart(day.Add(-time.Nanosecond)), AsOf: day}}
	if hour := utc.Hour() / intervalHours * intervalHours; hour > 0 {
		candidates = append(candidates, toDateInstant{
			PeriodFrom: monthStart(utc),
			AsOf:       day.Add(time.Duration(hour) * time.Hour),
		})
	}

	var due []toDateInstant
	for _, instant := range candidates {
		if instant.PeriodFrom.Before(first) {
			continue
		}
		instant.PeriodTo = instant.PeriodFrom.AddDate(0, 1, 0)
		due = append(due, instant)
	}
	return due
}
