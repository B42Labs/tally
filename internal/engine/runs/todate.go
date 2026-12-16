package runs

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/b42labs/tally/internal/engine/period"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/source"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/engine/store/sqlcgen"
)

// snapshotRetention is how long a cost snapshot at a UTC midnight is kept. The
// trend of a project's cost per day reads the midnights of the last nine days,
// and the rest is margin for a tick that did not run.
const snapshotRetention = 40 * 24 * time.Hour

// ToDateResult is what one call to RateToDate did.
type ToDateResult struct {
	// AsOf is the exclusive end of the rated interval.
	AsOf time.Time
	// PricingVersion is the model version the interval was rated with.
	PricingVersion string
	// Statements is how many statements the rating rendered, and so how many
	// totals the snapshot holds.
	Statements int
	// Stored is false when another process had stored this snapshot already, in
	// which case nothing was written.
	Stored bool
}

// RateToDate rates the billing period opts names up to asOf and stores what
// each statement totals as a cost snapshot: the cost of a running month so far,
// which the budget and cost anomaly alerts of the Reporting API read.
//
// Beside the totals, the snapshot stores one row per live resource of the
// types opts.ToDateResourceTypes names: the state it is in at asOf, the instant
// that state began within the rated interval, and what its usage from then on
// was rated. The unattached-volume report of the Reporting API reads them. An
// empty list stores none. For the types opts.ToDateRecordTypes names it stores
// one row per usage draft of each live resource, with the interval of the draft
// and what it was rated, which is what the instance usage report prices the
// running month from. An empty list stores none of those either.
//
// opts.PeriodFrom and opts.PeriodTo name the billing month, and asOf has to lie
// in (PeriodFrom, PeriodTo]; any other instant is refused before anything is
// read. The model is the one that prices the month, and the interval
// [PeriodFrom, asOf) is metered and rated with the chain a run uses, so a
// resource that is still alive is billed up to asOf rather than to the month's
// end. With asOf at PeriodTo the totals are the ones a run of the month stores.
//
// A cost snapshot is not a run. It writes no runs row and no usage, rated or
// statement record, it stores no stats and no warnings, and it takes no period
// lock: none of the tables a run writes is touched, and the snapshot's own
// write is idempotent. That write is one transaction. A snapshot another
// process stored first under the same period and instant is left as it is and
// reported with Stored false. Otherwise the totals, the per-resource rows and
// the per-draft rows are written, the rows of both kinds of every older
// snapshot of the period are deleted, the older snapshots of the period that do
// not lie on a UTC midnight are deleted, and so is every snapshot older than
// snapshotRetention.
//
// Errors pass through as the passes return them: a period no model prices
// wraps pricing.ErrNoModel, a resource that breaches an invariant is a
// *metering.ViolationError, and a reporting database that refuses the snapshot
// returns the error source.DB.Snapshot gave. Nothing is stored on any of them.
func RateToDate(
	ctx context.Context,
	engine *pgxpool.Pool,
	reporting *source.DB,
	opts Options,
	asOf time.Time,
) (ToDateResult, error) {
	if !opts.PeriodFrom.Before(asOf) || asOf.After(opts.PeriodTo) {
		return ToDateResult{}, fmt.Errorf("as of %s lies outside the period %s",
			asOf.UTC().Format(time.RFC3339), period.Format(opts.PeriodFrom))
	}

	model, err := pricing.ForPeriod(ctx, sqlcgen.New(engine), opts.PeriodFrom)
	if err != nil {
		return ToDateResult{}, err
	}

	// Relations are read and counters measured over the rated interval, which
	// is what the shorter period does to the passes. The statements carry the
	// period in their labels only, so no amount changes but through the usage.
	upTo := opts
	upTo.PeriodTo = asOf
	var discarded Stats
	metered, g, err := meter(ctx, reporting, upTo, &discarded)
	if err != nil {
		return ToDateResult{}, err
	}
	rated, built, err := rateMetered(upTo, model, metered, g, &discarded)
	if err != nil {
		return ToDateResult{}, err
	}
	if err := statements.CheckTotals(built.Statements); err != nil {
		return ToDateResult{}, err
	}
	resources := trailingStateRuns(metered.Resources, rated, asOf, opts.ToDateResourceTypes)
	records := liveRecordAmounts(metered.Resources, rated, asOf, opts.ToDateRecordTypes)

	stored, err := writeCostSnapshot(ctx, engine, opts.PeriodFrom, asOf, model.Version, built.Statements,
		resources, records, rated.Currency)
	if err != nil {
		return ToDateResult{}, err
	}
	return ToDateResult{
		AsOf:           asOf,
		PricingVersion: model.Version,
		Statements:     len(built.Statements),
		Stored:         stored,
	}, nil
}

// writeCostSnapshot stores one cost snapshot, its totals, its per-resource rows
// and its per-draft rows in one transaction, and reports false when the snapshot
// was stored already. Every resource and draft amount is in currency.
func writeCostSnapshot(
	ctx context.Context,
	engine *pgxpool.Pool,
	periodFrom, asOf time.Time,
	pricingVersion string,
	sts []statements.Statement,
	resources []stateRunAmount,
	records []recordAmount,
	currency string,
) (bool, error) {
	at := asOf.UTC().Format(time.RFC3339)
	tx, err := engine.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("opening the write transaction of the cost snapshot as of %s: %w", at, err)
	}
	// The rollback of the failure paths and of a snapshot stored already, on
	// the same terms as the rollback of a run's write transaction.
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	q := sqlcgen.New(tx)
	inserted, err := q.InsertCostSnapshot(ctx, sqlcgen.InsertCostSnapshotParams{
		PeriodFrom:     timestamptz(periodFrom),
		AsOf:           timestamptz(asOf),
		PricingVersion: pricingVersion,
	})
	if err != nil {
		return false, fmt.Errorf("opening the cost snapshot as of %s: %w", at, err)
	}
	if inserted == 0 {
		return false, nil
	}

	if len(sts) > 0 {
		rows := make([]sqlcgen.CreateCostSnapshotTotalsParams, 0, len(sts))
		for _, st := range sts {
			// The column is NUMERIC(14,2), and the decimal reaches it as the
			// text of the amount the statement shows, as Persist writes it.
			var total pgtype.Numeric
			if err := total.Scan(st.Total.StringFixed(2)); err != nil {
				return false, fmt.Errorf("writing the cost snapshot total of %s: %w", st.Key, err)
			}
			rows = append(rows, sqlcgen.CreateCostSnapshotTotalsParams{
				PeriodFrom: timestamptz(periodFrom),
				AsOf:       timestamptz(asOf),
				ProjectID:  st.Key,
				Total:      total,
				Currency:   st.Currency,
			})
		}
		if _, err := q.CreateCostSnapshotTotals(ctx, rows); err != nil {
			return false, fmt.Errorf("writing the totals of the cost snapshot as of %s: %w", at, err)
		}
	}

	if len(resources) > 0 {
		rows := make([]sqlcgen.CreateCostSnapshotResourcesParams, 0, len(resources))
		for _, r := range resources {
			var amount pgtype.Numeric
			if err := amount.Scan(r.Amount.StringFixed(2)); err != nil {
				return false, fmt.Errorf("writing the cost snapshot amount of %s: %w", name(r.Resource), err)
			}
			rows = append(rows, sqlcgen.CreateCostSnapshotResourcesParams{
				PeriodFrom:   timestamptz(periodFrom),
				AsOf:         timestamptz(asOf),
				ResourceType: r.Resource.ResourceType,
				Cloud:        r.Resource.Cloud,
				ResourceID:   r.Resource.ResourceID,
				State:        r.State,
				StateFrom:    timestamptz(r.StateFrom),
				Amount:       amount,
				Currency:     currency,
			})
		}
		if _, err := q.CreateCostSnapshotResources(ctx, rows); err != nil {
			return false, fmt.Errorf("writing the per-resource amounts of the cost snapshot as of %s: %w", at, err)
		}
	}
	// Only the newest snapshot of a period keeps its per-resource rows, a
	// midnight's included: no reader looks at an older one.
	if _, err := q.DeleteSupersededSnapshotResources(ctx, sqlcgen.DeleteSupersededSnapshotResourcesParams{
		PeriodFrom: timestamptz(periodFrom),
		AsOf:       timestamptz(asOf),
	}); err != nil {
		return false, fmt.Errorf("deleting the per-resource amounts the cost snapshot as of %s replaces: %w", at, err)
	}

	if len(records) > 0 {
		rows := make([]sqlcgen.CreateCostSnapshotRecordsParams, 0, len(records))
		for _, r := range records {
			var amount pgtype.Numeric
			if err := amount.Scan(r.Amount.StringFixed(2)); err != nil {
				return false, fmt.Errorf("writing the cost snapshot amount of %s from %s: %w",
					name(r.Resource), r.FromTS.UTC().Format(time.RFC3339), err)
			}
			rows = append(rows, sqlcgen.CreateCostSnapshotRecordsParams{
				PeriodFrom:   timestamptz(periodFrom),
				AsOf:         timestamptz(asOf),
				ResourceType: r.Resource.ResourceType,
				Cloud:        r.Resource.Cloud,
				ResourceID:   r.Resource.ResourceID,
				FromTs:       timestamptz(r.FromTS),
				ToTs:         timestamptz(r.ToTS),
				Amount:       amount,
				Currency:     currency,
			})
		}
		if _, err := q.CreateCostSnapshotRecords(ctx, rows); err != nil {
			return false, fmt.Errorf("writing the per-draft amounts of the cost snapshot as of %s: %w", at, err)
		}
	}
	if _, err := q.DeleteSupersededSnapshotRecords(ctx, sqlcgen.DeleteSupersededSnapshotRecordsParams{
		PeriodFrom: timestamptz(periodFrom),
		AsOf:       timestamptz(asOf),
	}); err != nil {
		return false, fmt.Errorf("deleting the per-draft amounts the cost snapshot as of %s replaces: %w", at, err)
	}

	if _, err := q.DeleteSupersededCostSnapshots(ctx, sqlcgen.DeleteSupersededCostSnapshotsParams{
		PeriodFrom: timestamptz(periodFrom),
		AsOf:       timestamptz(asOf),
	}); err != nil {
		return false, fmt.Errorf("deleting the cost snapshots the one as of %s replaces: %w", at, err)
	}
	if _, err := q.DeleteExpiredCostSnapshots(ctx, timestamptz(asOf.Add(-snapshotRetention))); err != nil {
		return false, fmt.Errorf("deleting the expired cost snapshots: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing the cost snapshot as of %s: %w", at, err)
	}
	return true, nil
}
