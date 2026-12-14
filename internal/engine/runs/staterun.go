package runs

import (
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

// trailingStateRuns returns, for every rated resource of the given types that
// is alive at asOf, the state run it is in and what that run was rated.
//
// A resource is alive at asOf when its last draft ends there: metering clips
// an open interval to the end of the rated interval, and a deleted resource's
// last draft ends at its delete. The run walks back from the last draft while
// the draft before it has the same state and ends where the next one starts,
// so a resize or a transfer inside one state keeps it and a gap ends it. A
// state that began before the rated interval starts at the interval's start.
//
// The walk is the rule trailingRunStart in internal/reporting/projection
// applies to state_since. The unattached-volume report keeps a row only where
// StateFrom lies at or after that state_since, so a change to one rule is a
// change to the other.
//
// A resource type the model does not price has no rating and so no entry.
func trailingStateRuns(resources []metering.ResourceUsage, rated rating.Result, asOf time.Time, types []string) []stateRunAmount {
	if len(resources) == 0 || len(types) == 0 {
		return nil
	}
	drafts := make(map[source.Resource][]metering.UsageDraft, len(resources))
	for _, r := range resources {
		drafts[r.Resource] = r.Drafts
	}

	var runs []stateRunAmount
	for _, rr := range rated.Resources {
		if !slices.Contains(types, rr.Resource.ResourceType) {
			continue
		}
		ds := drafts[rr.Resource]
		// rating.Rate rates every draft into the record of the same index. The
		// length check keeps a broken invariant from taking the tick down with
		// an index out of range.
		if len(ds) == 0 || len(rr.Records) != len(ds) || !ds[len(ds)-1].ToTS.Equal(asOf) {
			continue
		}

		first := len(ds) - 1
		for first > 0 && ds[first-1].State == ds[first].State && ds[first-1].ToTS.Equal(ds[first].FromTS) {
			first--
		}
		amount := decimal.Zero
		for _, record := range rr.Records[first:] {
			for _, dimension := range record.Amounts {
				amount = amount.Add(dimension.Amount)
			}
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
