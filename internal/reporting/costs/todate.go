package costs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/costs/sqlcgen"
)

// trendMidnights is how many UTC midnights ToDate reads the snapshots of: the
// one at or before the newest snapshot and the ones before it that bound the
// last full day and the trendDays days before it.
const trendMidnights = trendDays + 2

// Snapshot is one cost snapshot the engine stored: what each statement of the
// billing period beginning at PeriodFrom totals over [PeriodFrom, AsOf).
type Snapshot struct {
	PeriodFrom, AsOf, ComputedAt time.Time
	PricingVersion               string
	// Totals holds one entry per statement, by statement key. It is empty,
	// never nil, for a snapshot whose rating found no statement.
	Totals map[string]Total
}

// Total is what one statement of a snapshot totals.
type Total struct {
	// Cloud and ProjectID are statements.ParseKey of the statement key.
	Cloud, ProjectID string
	Amount           decimal.Decimal
	Currency         string
}

// ToDate is what the engine stored about the cost of the running month: the
// newest snapshot, and the snapshots of the UTC midnights the cost per day of
// the recent days is read from.
type ToDate struct {
	Newest Snapshot
	// DayStarts are those stored of the nine UTC midnights ending at the
	// midnight at or before Newest.AsOf, newest first.
	DayStarts []Snapshot
}

// ToDate reads the newest cost snapshot and the snapshots of the nine UTC
// midnights ending at the one at or before it, in one REPEATABLE READ,
// read-only transaction. It returns false and a nil error when the engine
// stored no snapshot.
//
// The view is cached. A call whose newest snapshot is the one the last
// successful call read, the same period, instant and time of computation,
// returns that view and reads no totals, so a refresh costs one row while the
// engine has stored nothing new. The view returned is shared between calls and
// is read, never written.
//
// A total that is not a number, and a statement key ParseKey does not read,
// are errors naming the key. An engine database below migration 6 has no
// cost_snapshots table, and the error wraps the *pgconn.PgError of that.
func (s *Store) ToDate(ctx context.Context) (ToDate, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ToDate{}, false, fmt.Errorf("reading the cost snapshots: %w", err)
	}
	// The rollback that ends the snapshot, as inRun ends its own.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	latest, err := q.GetLatestCostSnapshot(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		s.cacheToDate(nil)
		return ToDate{}, false, nil
	}
	if err != nil {
		return ToDate{}, false, fmt.Errorf("reading the newest cost snapshot: %w", err)
	}
	newest := Snapshot{
		PeriodFrom:     latest.PeriodFrom.Time.UTC(),
		AsOf:           latest.AsOf.Time.UTC(),
		ComputedAt:     latest.ComputedAt.Time.UTC(),
		PricingVersion: latest.PricingVersion,
	}
	if cached := s.cachedToDate(); cached != nil && sameSnapshot(cached.Newest, newest) {
		return *cached, true, nil
	}

	rows, err := q.ListCostSnapshotTotals(ctx, sqlcgen.ListCostSnapshotTotalsParams{
		PeriodFrom: latest.PeriodFrom,
		AsOf:       latest.AsOf,
	})
	if err != nil {
		return ToDate{}, false, fmt.Errorf("reading the totals of the newest cost snapshot: %w", err)
	}
	newest.Totals = make(map[string]Total, len(rows))
	for _, row := range rows {
		if err := addTotal(newest.Totals, row.ProjectID, row.Total, row.Currency); err != nil {
			return ToDate{}, false, err
		}
	}

	m0 := midnightAtOrBefore(newest.AsOf)
	instants := make([]pgtype.Timestamptz, trendMidnights)
	for k := range instants {
		instants[k] = pgtype.Timestamptz{Time: m0.AddDate(0, 0, -k), Valid: true}
	}
	dayRows, err := q.ListCostSnapshotsAt(ctx, instants)
	if err != nil {
		return ToDate{}, false, fmt.Errorf("reading the cost snapshots of the recent midnights: %w", err)
	}
	view := ToDate{Newest: newest}
	for _, row := range dayRows {
		// The rows come snapshot by snapshot, each with its totals in a row of
		// its own, so a row of another snapshot opens the next one.
		if n := len(view.DayStarts); n == 0 || !view.DayStarts[n-1].AsOf.Equal(row.AsOf.Time) ||
			!view.DayStarts[n-1].PeriodFrom.Equal(row.PeriodFrom.Time) {
			view.DayStarts = append(view.DayStarts, Snapshot{
				PeriodFrom:     row.PeriodFrom.Time.UTC(),
				AsOf:           row.AsOf.Time.UTC(),
				ComputedAt:     row.ComputedAt.Time.UTC(),
				PricingVersion: row.PricingVersion,
				Totals:         map[string]Total{},
			})
		}
		// A snapshot without totals is one row whose total columns are NULL.
		if !row.ProjectID.Valid {
			continue
		}
		if err := addTotal(view.DayStarts[len(view.DayStarts)-1].Totals,
			row.ProjectID.String, row.Total, row.Currency.String); err != nil {
			return ToDate{}, false, err
		}
	}

	s.cacheToDate(&view)
	return view, true, nil
}

// addTotal reads one stored total into the totals of its snapshot.
func addTotal(totals map[string]Total, key string, total pgtype.Numeric, currency string) error {
	amount, number := export.Amount(total)
	if !number {
		return fmt.Errorf("the cost snapshot total of %s is not a number", key)
	}
	cloud, projectID, err := statements.ParseKey(key)
	if err != nil {
		return fmt.Errorf("reading the cost snapshot total of %s: %w", key, err)
	}
	totals[key] = Total{Cloud: cloud, ProjectID: projectID, Amount: amount, Currency: currency}
	return nil
}

// sameSnapshot reports whether two snapshots are the same stored row.
func sameSnapshot(a, b Snapshot) bool {
	return a.PeriodFrom.Equal(b.PeriodFrom) && a.AsOf.Equal(b.AsOf) && a.ComputedAt.Equal(b.ComputedAt)
}

// cachedToDate is the view of the last successful read, nil where there is
// none.
func (s *Store) cachedToDate() *ToDate {
	s.toDateMu.Lock()
	defer s.toDateMu.Unlock()
	return s.toDate
}

// cacheToDate keeps the view of a successful read, or forgets it.
func (s *Store) cacheToDate(view *ToDate) {
	s.toDateMu.Lock()
	defer s.toDateMu.Unlock()
	s.toDate = view
}

// midnightAtOrBefore is the UTC midnight at or before an instant.
func midnightAtOrBefore(t time.Time) time.Time {
	utc := t.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
}
