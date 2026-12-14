package costs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestPriceStateRun(t *testing.T) {
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
	}
	first := func(month time.Month) time.Time { return at(month, 1, 0) }
	eur := func(amount string) map[string]decimal.Decimal {
		return map[string]decimal.Decimal{"EUR": decimal.RequireFromString(amount)}
	}

	for _, tc := range []struct {
		name    string
		since   time.Time
		cov     coverage
		rated   monthAmounts
		snapped monthAmounts
		want    string
	}{
		{
			name:  "a billed month and the running one's snapshot",
			since: at(time.May, 10, 0),
			cov: coverage{
				billed:    map[time.Time]bool{first(time.May): true},
				snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 15, 10)},
			},
			rated:   monthAmounts{first(time.May): eur("2.20")},
			snapped: monthAmounts{first(time.June): eur("1.40")},
			want:    "EUR 3.6 through 2026-06-15T10:00:00Z",
		},
		{
			name:  "a month without a run or a snapshot ends the walk",
			since: at(time.March, 10, 0),
			cov: coverage{
				billed:    map[time.Time]bool{first(time.March): true, first(time.May): true},
				snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 15, 10)},
			},
			rated:   monthAmounts{first(time.March): eur("1.00"), first(time.May): eur("5.00")},
			snapped: monthAmounts{first(time.June): eur("2.00")},
			want:    "EUR 1 through 2026-04-01T00:00:00Z",
		},
		{
			name:  "a closing snapshot hands on to the next month",
			since: at(time.May, 10, 0),
			cov: coverage{snapshots: map[time.Time]time.Time{
				first(time.May): first(time.June), first(time.June): at(time.June, 15, 10),
			}},
			snapped: monthAmounts{first(time.May): eur("1.00"), first(time.June): eur("2.00")},
			want:    "EUR 3 through 2026-06-15T10:00:00Z",
		},
		{
			name:  "a snapshot inside its month ends the walk",
			since: at(time.May, 10, 0),
			cov: coverage{snapshots: map[time.Time]time.Time{
				first(time.May): at(time.May, 20, 0), first(time.June): at(time.June, 15, 10),
			}},
			snapped: monthAmounts{first(time.May): eur("1.00"), first(time.June): eur("2.00")},
			want:    "EUR 1 through 2026-05-20T00:00:00Z",
		},
		{
			name:  "a run takes the month a snapshot also covers",
			since: at(time.May, 10, 0),
			cov: coverage{
				billed:    map[time.Time]bool{first(time.May): true},
				snapshots: map[time.Time]time.Time{first(time.May): first(time.June)},
			},
			rated:   monthAmounts{first(time.May): eur("2.20")},
			snapped: monthAmounts{first(time.May): eur("9.00")},
			want:    "EUR 2.2 through 2026-06-01T00:00:00Z",
		},
		{
			name:  "a snapshot without a row of the state run covers it with nothing",
			since: at(time.June, 5, 0),
			cov:   coverage{snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 15, 10)}},
			want:  "nothing through 2026-06-15T10:00:00Z",
		},
		{
			name:    "a state run after the newest snapshot is not covered",
			since:   at(time.June, 15, 11),
			cov:     coverage{snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 15, 10)}},
			snapped: monthAmounts{first(time.June): eur("2.00")},
			want:    "nothing through nil",
		},
		{
			name:  "nothing stored covers nothing",
			since: at(time.June, 5, 0),
			want:  "nothing through nil",
		},
		{
			name:  "each currency is summed on its own and ordered",
			since: at(time.May, 10, 0),
			cov: coverage{
				billed:    map[time.Time]bool{first(time.April): true, first(time.May): true},
				snapshots: map[time.Time]time.Time{},
			},
			rated: monthAmounts{first(time.May): {
				"USD": decimal.RequireFromString("1.25"), "EUR": decimal.RequireFromString("2.00"),
			}},
			want: "EUR 2, USD 1.25 through 2026-06-01T00:00:00Z",
		},
		{
			name:  "a state run older than the first rated month is walked from it",
			since: time.Date(2025, time.February, 10, 0, 0, 0, 0, time.UTC),
			cov: coverage{
				first:     first(time.March),
				billed:    map[time.Time]bool{first(time.March): true, first(time.April): true},
				snapshots: map[time.Time]time.Time{first(time.May): at(time.May, 15, 10)},
			},
			rated:   monthAmounts{first(time.March): eur("1.00"), first(time.April): eur("2.00")},
			snapped: monthAmounts{first(time.May): eur("0.50")},
			want:    "EUR 3.5 through 2026-05-15T10:00:00Z",
		},
		{
			name:  "a state run that began after the first rated month starts at its own month",
			since: at(time.April, 10, 0),
			cov: coverage{
				first:  first(time.March),
				billed: map[time.Time]bool{first(time.March): true, first(time.April): true},
			},
			rated: monthAmounts{first(time.March): eur("1.00"), first(time.April): eur("2.00")},
			want:  "EUR 2 through 2026-05-01T00:00:00Z",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := priceStateRun(tc.since, tc.cov, tc.rated, tc.snapped)
			if got.Amounts == nil {
				t.Error("priceStateRun() amounts = nil, want a slice")
			}
			if rendered := renderCost(got); rendered != tc.want {
				t.Errorf("priceStateRun() = %s, want %s", rendered, tc.want)
			}
		})
	}
}

// renderCost spells a cost as its amounts and the instant they run through.
func renderCost(c StateRunCost) string {
	amounts := make([]string, 0, len(c.Amounts))
	for _, a := range c.Amounts {
		amounts = append(amounts, a.Currency+" "+a.Amount.String())
	}
	if len(amounts) == 0 {
		amounts = append(amounts, "nothing")
	}
	through := "nil"
	if c.Through != nil {
		through = c.Through.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s through %s", strings.Join(amounts, ", "), through)
}
