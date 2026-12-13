package metrics

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/reporting/costs"
)

// TestKeepHighestBreaksTiesByKey pins which of two projects with the same last
// day stays above the limit, so the per-day series do not swap from one
// refresh to the next.
func TestKeepHighestBreaksTiesByKey(t *testing.T) {
	trends := []costs.Trend{
		{Key: "os-prod/b", LastDay: decimal.RequireFromString("10")},
		{Key: "os-prod/c", LastDay: decimal.RequireFromString("-5")},
		{Key: "os-prod/a", LastDay: decimal.RequireFromString("10")},
	}

	kept, dropped := keepHighest(trends, 2)
	if len(kept) != 2 || kept[0].Key != "os-prod/a" || kept[1].Key != "os-prod/b" || dropped != 1 {
		t.Errorf("keepHighest() = %+v, %d, want os-prod/a and os-prod/b kept and 1 dropped", kept, dropped)
	}
}
