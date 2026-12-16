package costs

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/reporting/costs/sqlcgen"
)

// ResourceWindow is one resource and the interval [From, To) its cost is asked
// for.
type ResourceWindow struct {
	Cloud, ResourceID string
	From, To          time.Time
}

// WindowCosts returns one cost per window, index-aligned with windows: what the
// engine rated of the usage of each resource of resourceType inside it.
//
// The months are walked as StateRunCosts walks them, in UTC from the one that
// holds From, or from the first month the engine rated when From lies in a
// month before it, until To. A month that ended by now and has a completed or
// finalized regular run adds the records of that run, and the walk goes on.
// Otherwise a month whose newest cost snapshot with per-draft rows of the type
// lies after From adds those rows, and the walk goes on only when that snapshot
// closed the month. Any other month ends the walk. Through is where the last
// month the walk took ends, or the snapshot's instant, and To where that lies
// after To. It is nil when the first month the engine rated begins at or after
// To.
//
// A record inside the window adds its whole amount, and one the window cuts adds
// the share of it that lies inside, by time. The sum of a currency is rounded
// once, to two places. The amounts are base rated amounts, before the
// adjustments a statement applies, and no correction delta is in them.
//
// Callers pass at most 1000 windows a call. An empty windows reads nothing and
// returns an empty slice. The reads run in one REPEATABLE READ, read-only
// transaction. Every error is wrapped as reading the cost of the windows; an
// engine database below migration 9 has no cost_snapshot_records table, and the
// error wraps the *pgconn.PgError of that.
func (s *Store) WindowCosts(ctx context.Context, resourceType string, windows []ResourceWindow, now time.Time) ([]StateRunCost, error) {
	if len(windows) == 0 {
		return []StateRunCost{}, nil
	}
	costs, err := s.windowCosts(ctx, resourceType, windows, now)
	if err != nil {
		return nil, fmt.Errorf("reading the cost of the windows: %w", err)
	}
	return costs, nil
}

// windowCosts is WindowCosts without the wrapping of its errors.
func (s *Store) windowCosts(ctx context.Context, resourceType string, windows []ResourceWindow, now time.Time) ([]StateRunCost, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	// The rollback that ends the read transaction, as inRun ends its own.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	first, err := q.EarliestRatedPeriod(ctx)
	if err != nil {
		return nil, err
	}
	periods, err := q.ListRegularRunPeriods(ctx, timestamptz(now))
	if err != nil {
		return nil, err
	}
	snapshots, err := q.ListRecordSnapshotPeriods(ctx, resourceType)
	if err != nil {
		return nil, err
	}

	cov := coverage{billed: map[time.Time]bool{}, snapshots: map[time.Time]time.Time{}}
	// The aggregate answers an empty table with NULL, which bounds no walk.
	if first.Valid {
		cov.first = monthOf(first.Time)
	}

	clouds := make([]string, len(windows))
	ids := make([]string, len(windows))
	froms := make([]pgtype.Timestamptz, len(windows))
	tos := make([]pgtype.Timestamptz, len(windows))
	// A run that ended before every window, or began after all of them, holds no
	// record any of them overlaps, so its id is not sent.
	earliest, latest := windows[0].From, windows[0].To
	for i, w := range windows {
		clouds[i], ids[i], froms[i], tos[i] = w.Cloud, w.ResourceID, timestamptz(w.From), timestamptz(w.To)
		if w.From.Before(earliest) {
			earliest = w.From
		}
		if w.To.After(latest) {
			latest = w.To
		}
	}
	var runIDs []pgtype.UUID
	for _, p := range periods {
		cov.billed[monthOf(p.PeriodFrom.Time)] = true
		if p.PeriodTo.Time.After(earliest) && p.PeriodFrom.Time.Before(latest) {
			runIDs = append(runIDs, p.ID)
		}
	}
	// The engine keeps the rows on a period's newest snapshot alone, so this
	// keeps the newest for the rare period that still holds two.
	for _, snap := range snapshots {
		cov.snapshots[monthOf(snap.PeriodFrom.Time)] = snap.AsOf.Time
	}

	// Per window, by its position, then per month and currency.
	rated := make([]monthAmounts, len(windows))
	if len(runIDs) > 0 {
		rows, err := q.ListWindowRatedRecords(ctx, sqlcgen.ListWindowRatedRecordsParams{
			Clouds: clouds, ResourceIds: ids, WindowFroms: froms, WindowTos: tos,
			RunIds: runIDs, ResourceType: resourceType,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := addShare(rated, windows, row.Ord, row.PeriodFrom, row.FromTs, row.ToTs, row.Currency, row.Amount); err != nil {
				return nil, err
			}
		}
	}
	// The same holds for a snapshot, and the walk prices a billed month from its
	// run alone.
	var periodFroms, asOfs []pgtype.Timestamptz
	for from, asOf := range cov.snapshots {
		if cov.billed[from] || !asOf.After(earliest) || !from.Before(latest) {
			continue
		}
		periodFroms = append(periodFroms, timestamptz(from))
		asOfs = append(asOfs, timestamptz(asOf))
	}
	snapped := make([]monthAmounts, len(windows))
	if len(periodFroms) > 0 {
		rows, err := q.ListWindowSnapshotRecords(ctx, sqlcgen.ListWindowSnapshotRecordsParams{
			Clouds: clouds, ResourceIds: ids, WindowFroms: froms, WindowTos: tos,
			SnapshotPeriodFroms: periodFroms, SnapshotAsOfs: asOfs, ResourceType: resourceType,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := addShare(snapped, windows, row.Ord, row.PeriodFrom, row.FromTs, row.ToTs, row.Currency, row.Amount); err != nil {
				return nil, err
			}
		}
	}

	costs := make([]StateRunCost, len(windows))
	for i, w := range windows {
		costs[i] = priceWindow(w, cov, rated[i], snapped[i])
	}
	return costs, nil
}

// addShare books the share of one record that lies inside the window at the
// 1-based position ord.
func addShare(
	into []monthAmounts, windows []ResourceWindow, ord int64, periodFrom, from, to pgtype.Timestamptz,
	currency string, stored pgtype.Numeric,
) error {
	i := int(ord) - 1
	amount, number := export.Amount(stored)
	if !number {
		return fmt.Errorf("the amount of %s in %s is not a number", windows[i].ResourceID, currency)
	}
	if into[i] == nil {
		into[i] = monthAmounts{}
	}
	month := monthOf(periodFrom.Time)
	if into[i][month] == nil {
		into[i][month] = map[string]decimal.Decimal{}
	}
	into[i][month][currency] = into[i][month][currency].Add(share(amount, from.Time, to.Time, windows[i]))
	return nil
}

// share is the part of an amount rated over [from, to) that falls into the
// window, by time. An amount that lies inside as a whole is returned as it is,
// which also keeps a division out of the way of a record without a length.
func share(amount decimal.Decimal, from, to time.Time, w ResourceWindow) decimal.Decimal {
	start, end := from, to
	if start.Before(w.From) {
		start = w.From
	}
	if end.After(w.To) {
		end = w.To
	}
	if start.Equal(from) && end.Equal(to) {
		return amount
	}
	if !end.After(start) {
		return decimal.Zero
	}
	inside := decimal.NewFromInt(int64(end.Sub(start)))
	return money.Div(amount.Mul(inside), decimal.NewFromInt(int64(to.Sub(from))))
}

// priceWindow walks the months of one window the way priceStateRun walks those
// of a state run, and ends the covered span at the window's end. A month past
// the window holds none of its records, so the walk adds nothing there.
func priceWindow(w ResourceWindow, cov coverage, rated, snapped monthAmounts) StateRunCost {
	if !cov.first.Before(w.To) {
		return StateRunCost{Amounts: []Amount{}}
	}
	cost := priceStateRun(w.From, cov, rated, snapped)
	for i := range cost.Amounts {
		cost.Amounts[i].Amount = money.Round2(cost.Amounts[i].Amount)
	}
	if cost.Through != nil && cost.Through.After(w.To) {
		end := w.To
		cost.Through = &end
	}
	return cost
}

// timestamptz is t as a query parameter.
func timestamptz(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}
