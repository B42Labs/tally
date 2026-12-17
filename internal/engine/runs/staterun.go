package runs

import (
	"iter"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/rating"
	"github.com/b42labs/tally/internal/engine/source"
)

// stateRunAmount is what the current state run of one resource was rated in a
// cost snapshot: the state the resource is in at the snapshot's instant, the
// instant that state began within the rated interval, and the sum of the base
// rated amounts of its usage from then on.
type stateRunAmount struct {
	Resource  source.Resource
	State     string
	StateFrom time.Time
	Amount    decimal.Decimal
}

// recordAmount is what one usage draft of one resource was rated in a cost
// snapshot: the interval of the draft and the sum of its base rated amounts.
type recordAmount struct {
	Resource     source.Resource
	FromTS, ToTS time.Time
	Amount       decimal.Decimal
}

// trailingStateRuns returns, for every rated resource of the given types that
// is alive at asOf, the state run it is in and what that run was rated.
//
// The run walks back from the last draft while the draft before it has the same
// state and ends where the next one starts, so a resize, a transfer or a tag
// change inside one state keeps it and a gap ends it. A state that began before
// the rated interval starts at the interval's start.
//
// The walk is the rule trailingRunStart in internal/reporting/projection
// applies to state_since. The unattached-volume report keeps a row only where
// StateFrom lies at or after that state_since, so a change to one rule is a
// change to the other.
//
// A resource type the model does not price has no rating and so no entry.
func trailingStateRuns(resources []metering.ResourceUsage, rated rating.Result, asOf time.Time, types []string) []stateRunAmount {
	var runs []stateRunAmount
	for rr, ds := range liveRated(resources, rated, asOf, types) {
		first := len(ds) - 1
		for first > 0 && ds[first-1].State == ds[first].State && ds[first-1].ToTS.Equal(ds[first].FromTS) {
			first--
		}
		amount := decimal.Zero
		for _, record := range rr.Records[first:] {
			amount = amount.Add(baseAmount(record))
		}
		runs = append(runs, stateRunAmount{
			Resource:  rr.Resource,
			State:     ds[len(ds)-1].State,
			StateFrom: ds[first].FromTS,
			Amount:    amount,
		})
	}
	return runs
}

// liveRecordAmounts returns what every draft of every rated resource of the
// given types that is alive at asOf was rated, in draft order. The sum over the
// drafts of one resource is what a run over the same interval rates for it.
//
// A resource type the model does not price has no rating and so no entry.
func liveRecordAmounts(resources []metering.ResourceUsage, rated rating.Result, asOf time.Time, types []string) []recordAmount {
	var amounts []recordAmount
	for rr, ds := range liveRated(resources, rated, asOf, types) {
		for i, d := range ds {
			amounts = append(amounts, recordAmount{
				Resource: rr.Resource,
				FromTS:   d.FromTS,
				ToTS:     d.ToTS,
				Amount:   baseAmount(rr.Records[i]),
			})
		}
	}
	return amounts
}

// liveRated yields every rated resource of the given types that is alive at
// asOf, with the drafts its records were rated from. The two slices are
// index-aligned and hold one draft at least.
//
// A resource is alive at asOf when its last draft ends there: metering clips an
// open interval to the end of the rated interval, and a deleted resource's last
// draft ends at its delete.
func liveRated(
	resources []metering.ResourceUsage, rated rating.Result, asOf time.Time, types []string,
) iter.Seq2[rating.ResourceRating, []metering.UsageDraft] {
	return func(yield func(rating.ResourceRating, []metering.UsageDraft) bool) {
		if len(resources) == 0 || len(types) == 0 {
			return
		}
		drafts := make(map[source.Resource][]metering.UsageDraft, len(resources))
		for _, r := range resources {
			drafts[r.Resource] = r.Drafts
		}
		for _, rr := range rated.Resources {
			if !slices.Contains(types, rr.Resource.ResourceType) {
				continue
			}
			ds := drafts[rr.Resource]
			// rating.Rate rates every draft into the record of the same index.
			// The length check keeps a broken invariant from taking the tick
			// down with an index out of range.
			if len(ds) == 0 || len(rr.Records) != len(ds) || !ds[len(ds)-1].ToTS.Equal(asOf) {
				continue
			}
			if !yield(rr, ds) {
				return
			}
		}
	}
}

// baseAmount is the sum of the amounts a record's dimensions were rated.
func baseAmount(record rating.RecordRating) decimal.Decimal {
	amount := decimal.Zero
	for _, dimension := range record.Amounts {
		amount = amount.Add(dimension.Amount)
	}
	return amount
}
