package costs

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/reporting/costs/sqlcgen"
)

// QuantityFilter names the usage BilledQuantities sums: the OpenStack
// instances of one cloud, of one project or of all of them, over the billing
// periods that overlap [From, To) and ended by Now.
type QuantityFilter struct {
	Cloud string
	// ProjectID narrows the sum to one project. Nil sums every project of the
	// cloud.
	ProjectID *string
	From, To  time.Time
	Now       time.Time
}

// BilledQuantity is what the run of one billing period billed of the usage a
// QuantityFilter names.
type BilledQuantity struct {
	PeriodFrom, PeriodTo time.Time
	// RunID is the run the quantity is read from.
	RunID uuid.UUID
	// EgressGB is the sum of the egress_gb of the run's usage records.
	EgressGB decimal.Decimal
}

// BilledQuantities returns one quantity per billing period the filter covers,
// oldest first. A period is read from its newest completed or finalized
// regular run, the run WindowCosts reads it from: a failed, superseded or
// running run billed nothing, a correction run states deltas rather than
// quantities, and a period that has not ended by Now has no such run yet. A
// period is summed whole, however little of it the window overlaps.
//
// A period without such a run is left out, and so is one whose run holds no
// record of the usage with an egress_gb: a deployment that bills its traffic
// under another name gets no quantity rather than a zero.
//
// The reads run in one REPEATABLE READ, read-only transaction. The answer is
// empty, never nil, when no period is covered. Every error is wrapped as
// reading the billed quantities.
func (s *Store) BilledQuantities(ctx context.Context, filter QuantityFilter) ([]BilledQuantity, error) {
	quantities, err := s.billedQuantities(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("reading the billed quantities: %w", err)
	}
	return quantities, nil
}

// billedQuantities is BilledQuantities without the wrapping of its errors.
func (s *Store) billedQuantities(ctx context.Context, filter QuantityFilter) ([]BilledQuantity, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	// The rollback that ends the read transaction, as windowCosts ends its own.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	periods, err := q.ListRegularRunPeriods(ctx, timestamptz(filter.Now))
	if err != nil {
		return nil, err
	}
	quantities := []BilledQuantity{}
	var covered []sqlcgen.ListRegularRunPeriodsRow
	var runIDs []pgtype.UUID
	for _, p := range periods {
		if !p.PeriodTo.Time.After(filter.From) || !p.PeriodFrom.Time.Before(filter.To) {
			continue
		}
		covered = append(covered, p)
		runIDs = append(runIDs, p.ID)
	}
	if len(runIDs) == 0 {
		return quantities, nil
	}

	var project pgtype.Text
	if filter.ProjectID != nil {
		project = pgtype.Text{String: *filter.ProjectID, Valid: true}
	}
	rows, err := q.SumBilledEgress(ctx, sqlcgen.SumBilledEgressParams{
		RunIds: runIDs, Cloud: filter.Cloud, ProjectID: project,
	})
	if err != nil {
		return nil, err
	}
	egress := make(map[uuid.UUID]decimal.Decimal, len(rows))
	for _, row := range rows {
		id := uuid.UUID(row.RunID.Bytes)
		amount, number := export.Amount(row.EgressGb)
		if !number {
			return nil, fmt.Errorf("the egress run %s billed is not a number", id)
		}
		egress[id] = amount
	}
	for _, p := range covered {
		id := uuid.UUID(p.ID.Bytes)
		amount, ok := egress[id]
		if !ok {
			continue
		}
		quantities = append(quantities, BilledQuantity{
			PeriodFrom: p.PeriodFrom.Time.UTC(), PeriodTo: p.PeriodTo.Time.UTC(), RunID: id, EgressGB: amount,
		})
	}
	return quantities, nil
}
