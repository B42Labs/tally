package costs

import (
	"maps"
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// trendDays is how many of the days before the last full one the mean of a
// trend reads, and trendMinDays how many of them it needs.
const (
	trendDays    = 7
	trendMinDays = 4
)

// Trend is the cost per day of one statement over the recent days: what the
// last full UTC day cost, and the mean of the seven days before it.
type Trend struct {
	// Key is the statement key, Cloud and ProjectID its halves, and Currency
	// the currency of its total in the snapshot of the newest midnight.
	Key, Cloud, ProjectID, Currency string
	// LastDay is what the day ending at the midnight at or before the newest
	// snapshot cost. A late usage event, a credit or a correction can make it
	// negative.
	LastDay decimal.Decimal
	// Mean is the arithmetic mean of the known days above zero among the
	// seven before the last full day.
	Mean decimal.Decimal
}

// Trends computes the cost per day of every statement the snapshot of the
// newest midnight holds. With m0 the UTC midnight at or before
// view.Newest.AsOf and mk the midnight k days earlier, the day [m(k+1), mk)
// costs the total at mk minus the total at m(k+1), and only the snapshot at mk
// when m(k+1) is the first instant of a month, where the running month totals
// nothing. A key a stored snapshot does not hold counts as zero there, and a
// day is unknown when a snapshot it needs is not stored.
//
// A key gets a Trend only when the day [m1, m0) is known, the snapshot at m0
// holds the key, and at least four of the seven days before it are known and
// above zero. Counting only those days keeps a project that started in the
// middle of last week from having a baseline of almost nothing. The trends come
// sorted by key, and an empty view has none.
func Trends(view ToDate) []Trend {
	stored := make(map[time.Time]Snapshot, len(view.DayStarts))
	for _, snap := range view.DayStarts {
		stored[snap.AsOf.UTC()] = snap
	}
	m0 := midnightAtOrBefore(view.Newest.AsOf)
	newest, ok := stored[m0]
	if !ok {
		return []Trend{}
	}
	// dayCost is what one key cost over [m(k+1), mk), false where that is
	// unknown.
	dayCost := func(key string, k int) (decimal.Decimal, bool) {
		end := m0.AddDate(0, 0, -k)
		start := end.AddDate(0, 0, -1)
		at, ok := stored[end]
		if !ok {
			return decimal.Decimal{}, false
		}
		cost := at.Totals[key].Amount
		if start.Day() == 1 {
			return cost, true
		}
		before, ok := stored[start]
		if !ok {
			return decimal.Decimal{}, false
		}
		return cost.Sub(before.Totals[key].Amount), true
	}

	trends := []Trend{}
	for _, key := range slices.Sorted(maps.Keys(newest.Totals)) {
		lastDay, ok := dayCost(key, 0)
		if !ok {
			continue
		}
		var sum decimal.Decimal
		days := 0
		for k := 1; k <= trendDays; k++ {
			cost, ok := dayCost(key, k)
			if ok && cost.IsPositive() {
				sum = sum.Add(cost)
				days++
			}
		}
		if days < trendMinDays {
			continue
		}
		total := newest.Totals[key]
		trends = append(trends, Trend{
			Key:       key,
			Cloud:     total.Cloud,
			ProjectID: total.ProjectID,
			Currency:  total.Currency,
			LastDay:   lastDay,
			Mean:      sum.Div(decimal.NewFromInt(int64(days))),
		})
	}
	return trends
}
