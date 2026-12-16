package costs

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/reporting/costs/sqlcgen"
)

// StateRun is one resource's current state run: the state it is in, and the
// instant that state began.
type StateRun struct {
	Cloud, ResourceID, State string
	Since                    time.Time
}

// Amount is a sum of rated amounts in one currency.
type Amount struct {
	Currency string
	Amount   decimal.Decimal
}

// SortedAmounts returns one Amount per currency of sums, ordered by currency.
// It is empty, never nil, when sums holds nothing.
func SortedAmounts(sums map[string]decimal.Decimal) []Amount {
	amounts := make([]Amount, 0, len(sums))
	for _, currency := range slices.Sorted(maps.Keys(sums)) {
		amounts = append(amounts, Amount{Currency: currency, Amount: sums[currency]})
	}
	return amounts
}

// StateRunCost is what the engine rated of one state run, or of one resource
// within a window.
type StateRunCost struct {
	// Amounts holds one sum per currency, ordered by currency. It is empty,
	// never nil, when nothing was rated.
	Amounts []Amount
	// Through is the exclusive end of what Amounts covers, nil when not even
	// the month the walk starts at is covered.
	Through *time.Time
}

// StateRunCosts returns one cost per state run, index-aligned with stateRuns:
// what the engine rated of the usage of each resource of resourceType since its
// state run began.
//
// The months are walked in UTC from the one that holds Since, or from the first
// month the engine rated, by a run or a cost snapshot, when Since lies in a
// month before it. A billing period the engine recorded and refused to price
// has neither, so it moves no walk. A month that ended by now and has a
// completed or finalized regular run adds what that run rated of the resource
// from Since on, and the walk goes on. Otherwise a month whose newest
// per-resource cost snapshot lies after Since adds the snapshot's row of the
// state run, or nothing where the snapshot saw the resource in another state or
// in a state that began before Since, and the walk goes on only when that
// snapshot closed the month. Any other month ends the walk. Through is where
// the last month the walk took ends, or the snapshot's instant.
//
// The amounts are base rated amounts, before the adjustments a statement
// applies, and no correction delta is in them. Callers pass at most 1000 state
// runs a call. An empty stateRuns reads nothing and returns an empty slice.
//
// The reads run in one REPEATABLE READ, read-only transaction. Every error is
// wrapped as reading the cost of the state runs; an engine database below
// migration 7 has no cost_snapshot_resources table, and the error wraps the
// *pgconn.PgError of that.
func (s *Store) StateRunCosts(ctx context.Context, resourceType string, stateRuns []StateRun, now time.Time) ([]StateRunCost, error) {
	if len(stateRuns) == 0 {
		return []StateRunCost{}, nil
	}
	costs, err := s.stateRunCosts(ctx, resourceType, stateRuns, now)
	if err != nil {
		return nil, fmt.Errorf("reading the cost of the state runs: %w", err)
	}
	return costs, nil
}

// stateRunCosts is StateRunCosts without the wrapping of its errors.
func (s *Store) stateRunCosts(ctx context.Context, resourceType string, stateRuns []StateRun, now time.Time) ([]StateRunCost, error) {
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
	periods, err := q.ListRegularRunPeriods(ctx, pgtype.Timestamptz{Time: now, Valid: true})
	if err != nil {
		return nil, err
	}
	snapshots, err := q.ListResourceSnapshotPeriods(ctx, resourceType)
	if err != nil {
		return nil, err
	}

	cov := coverage{billed: map[time.Time]bool{}, snapshots: map[time.Time]time.Time{}}
	// The aggregate answers an empty table with NULL, which bounds no walk.
	if first.Valid {
		cov.first = monthOf(first.Time)
	}
	// A run whose period ends at or before the earliest Since holds no usage
	// record of any of the state runs, so its id is not sent.
	earliest := stateRuns[0].Since
	for _, r := range stateRuns[1:] {
		if r.Since.Before(earliest) {
			earliest = r.Since
		}
	}
	billedRunIDs := make([]pgtype.UUID, 0, len(periods))
	for _, p := range periods {
		cov.billed[monthOf(p.PeriodFrom.Time)] = true
		if p.PeriodTo.Time.After(earliest) {
			billedRunIDs = append(billedRunIDs, p.ID)
		}
	}
	// The engine keeps the rows on a period's newest snapshot alone, so this
	// keeps the newest for the rare period that still holds two.
	for _, snap := range snapshots {
		cov.snapshots[monthOf(snap.PeriodFrom.Time)] = snap.AsOf.Time
	}

	clouds := make([]string, len(stateRuns))
	ids := make([]string, len(stateRuns))
	states := make([]string, len(stateRuns))
	since := make([]pgtype.Timestamptz, len(stateRuns))
	for i, r := range stateRuns {
		clouds[i], ids[i], states[i] = r.Cloud, r.ResourceID, r.State
		since[i] = pgtype.Timestamptz{Time: r.Since, Valid: true}
	}

	// Per state run, by its position, then per month and currency.
	rated := make([]monthAmounts, len(stateRuns))
	if len(billedRunIDs) > 0 {
		rows, err := q.SumStateRunRatedByPeriod(ctx, sqlcgen.SumStateRunRatedByPeriodParams{
			Clouds: clouds, ResourceIds: ids, Since: since, RunIds: billedRunIDs, ResourceType: resourceType,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := add(rated, stateRuns, row.Ord, row.PeriodFrom, row.Currency, row.Amount); err != nil {
				return nil, err
			}
		}
	}
	snapped := make([]monthAmounts, len(stateRuns))
	if len(cov.snapshots) > 0 {
		froms := make([]pgtype.Timestamptz, 0, len(cov.snapshots))
		asOfs := make([]pgtype.Timestamptz, 0, len(cov.snapshots))
		for from, asOf := range cov.snapshots {
			froms = append(froms, pgtype.Timestamptz{Time: from, Valid: true})
			asOfs = append(asOfs, pgtype.Timestamptz{Time: asOf, Valid: true})
		}
		rows, err := q.ListStateRunSnapshotAmounts(ctx, sqlcgen.ListStateRunSnapshotAmountsParams{
			Clouds: clouds, ResourceIds: ids, States: states, Since: since,
			SnapshotPeriodFroms: froms, SnapshotAsOfs: asOfs, ResourceType: resourceType,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if err := add(snapped, stateRuns, row.Ord, row.PeriodFrom, row.Currency, row.Amount); err != nil {
				return nil, err
			}
		}
	}

	costs := make([]StateRunCost, len(stateRuns))
	for i, r := range stateRuns {
		costs[i] = priceStateRun(r.Since, cov, rated[i], snapped[i])
	}
	return costs, nil
}

// coverage is what the engine stored that a month's cost can be read from:
// the months a regular run covers, and the instant of the per-resource
// snapshot of a month, both keyed by the month's first instant in UTC.
type coverage struct {
	// first is the first month the engine rated, by a run or a cost snapshot,
	// and the zero time when it rated none.
	first     time.Time
	billed    map[time.Time]bool
	snapshots map[time.Time]time.Time
}

// monthAmounts is what one state run was rated, per month and currency.
type monthAmounts map[time.Time]map[string]decimal.Decimal

// add books one summed amount under the state run at the 1-based position ord.
func add(into []monthAmounts, stateRuns []StateRun, ord int64, periodFrom pgtype.Timestamptz, currency string, stored pgtype.Numeric) error {
	i := int(ord) - 1
	amount, number := export.Amount(stored)
	if !number {
		return fmt.Errorf("the amount of %s in %s is not a number", stateRuns[i].ResourceID, currency)
	}
	if into[i] == nil {
		into[i] = monthAmounts{}
	}
	month := monthOf(periodFrom.Time)
	if into[i][month] == nil {
		into[i][month] = map[string]decimal.Decimal{}
	}
	into[i][month][currency] = into[i][month][currency].Add(amount)
	return nil
}

// priceStateRun walks the months from the one that holds since, or from the
// first month the engine rated, and adds what each covered month rated of the
// state run, the walk StateRunCosts describes.
func priceStateRun(since time.Time, cov coverage, rated, snapped monthAmounts) StateRunCost {
	sums := map[string]decimal.Decimal{}
	var through *time.Time
	addAll := func(amounts map[string]decimal.Decimal) {
		for currency, amount := range amounts {
			sums[currency] = sums[currency].Add(amount)
		}
	}

	month := monthOf(since)
	if month.Before(cov.first) {
		month = cov.first
	}
	for {
		next := month.AddDate(0, 1, 0)
		if cov.billed[month] {
			addAll(rated[month])
			end := next
			through = &end
			month = next
			continue
		}
		asOf, ok := cov.snapshots[month]
		if !ok || !asOf.After(since) {
			break
		}
		addAll(snapped[month])
		end := asOf
		through = &end
		if !asOf.Equal(next) {
			break
		}
		month = next
	}

	return StateRunCost{Amounts: SortedAmounts(sums), Through: through}
}

// monthOf is the first instant, in UTC, of the month that holds t.
func monthOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}
