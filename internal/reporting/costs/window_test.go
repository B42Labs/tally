package costs

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestShare(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, time.June, day, hour, 0, 0, 0, time.UTC) }
	window := ResourceWindow{From: at(10, 0), To: at(20, 0)}

	for _, tc := range []struct {
		name     string
		from, to time.Time
		amount   string
		want     string
	}{
		{"a record inside the window", at(11, 0), at(12, 0), "1.01", "1.01"},
		{"a record that fills the window", at(10, 0), at(20, 0), "7.00", "7"},
		{"a record the start cuts in the middle", at(8, 0), at(12, 0), "3.00", "1.5"},
		{"a record the end cuts to a quarter", at(19, 0), at(23, 0), "1.00", "0.25"},
		{"a record both ends cut", at(5, 0), at(25, 0), "2.00", "1"},
		{"a share that does not end in two places", at(9, 0), at(12, 0), "1.00", "0.6666666666666667"},
		{"a record before the window", at(1, 0), at(10, 0), "5.00", "0"},
		{"a record after the window", at(20, 0), at(21, 0), "5.00", "0"},
		{"a record without a length", at(11, 0), at(11, 0), "0.30", "0.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := share(decimal.RequireFromString(tc.amount), tc.from, tc.to, window)
			if got.Round(16).String() != tc.want {
				t.Errorf("share() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestPriceWindow(t *testing.T) {
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
	}
	first := func(month time.Month) time.Time { return at(month, 1, 0) }
	eur := func(amount string) map[string]decimal.Decimal {
		return map[string]decimal.Decimal{"EUR": decimal.RequireFromString(amount)}
	}
	window := ResourceWindow{From: at(time.May, 16, 0), To: at(time.June, 15, 0)}

	for _, tc := range []struct {
		name    string
		window  ResourceWindow
		cov     coverage
		rated   monthAmounts
		snapped monthAmounts
		want    string
	}{
		{
			name:   "a run past the window ends the span at the window",
			window: window,
			cov: coverage{first: first(time.March), billed: map[time.Time]bool{
				first(time.May): true, first(time.June): true, first(time.July): true,
			}},
			rated: monthAmounts{first(time.May): eur("2.00"), first(time.June): eur("3.00")},
			want:  "EUR 5 through 2026-06-15T00:00:00Z",
		},
		{
			name:   "a snapshot past the window ends the span at the window",
			window: window,
			cov: coverage{
				first: first(time.May), billed: map[time.Time]bool{first(time.May): true},
				snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 15, 10)},
			},
			rated:   monthAmounts{first(time.May): eur("2.00")},
			snapped: monthAmounts{first(time.June): eur("1.00")},
			want:    "EUR 3 through 2026-06-15T00:00:00Z",
		},
		{
			name:   "a window past the snapshot ends at the snapshot",
			window: window,
			cov: coverage{
				first: first(time.May), billed: map[time.Time]bool{first(time.May): true},
				snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 14, 23)},
			},
			rated:   monthAmounts{first(time.May): eur("2.00")},
			snapped: monthAmounts{first(time.June): eur("1.00")},
			want:    "EUR 3 through 2026-06-14T23:00:00Z",
		},
		{
			name:   "the sum is rounded once",
			window: window,
			cov: coverage{first: first(time.May), billed: map[time.Time]bool{
				first(time.May): true, first(time.June): true,
			}},
			rated: monthAmounts{first(time.May): eur("0.004"), first(time.June): eur("0.004")},
			want:  "EUR 0.01 through 2026-06-15T00:00:00Z",
		},
		{
			name:   "a first month without a run or a snapshot covers nothing",
			window: window,
			cov:    coverage{first: first(time.March), billed: map[time.Time]bool{first(time.June): true}},
			rated:  monthAmounts{first(time.June): eur("3.00")},
			want:   "nothing through nil",
		},
		{
			name:   "a snapshot before the window covers nothing",
			window: ResourceWindow{From: at(time.June, 10, 0), To: at(time.June, 12, 0)},
			cov: coverage{
				first:     first(time.June),
				snapshots: map[time.Time]time.Time{first(time.June): at(time.June, 9, 0)},
			},
			want: "nothing through nil",
		},
		{
			name:   "a window that begins before the first rated month is walked from it",
			window: window,
			cov:    coverage{first: first(time.June), billed: map[time.Time]bool{first(time.June): true}},
			rated:  monthAmounts{first(time.June): eur("3.00")},
			want:   "EUR 3 through 2026-06-15T00:00:00Z",
		},
		{
			name:   "a first rated month after the window covers nothing",
			window: ResourceWindow{From: at(time.April, 20, 0), To: first(time.May)},
			cov:    coverage{first: first(time.May), billed: map[time.Time]bool{first(time.May): true}},
			rated:  monthAmounts{first(time.May): eur("2.00")},
			want:   "nothing through nil",
		},
		{
			name:   "nothing rated covers nothing",
			window: window,
			want:   "nothing through nil",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := priceWindow(tc.window, tc.cov, tc.rated, tc.snapped)
			if got.Amounts == nil {
				t.Error("priceWindow() amounts = nil, want a slice")
			}
			if rendered := renderCost(got); rendered != tc.want {
				t.Errorf("priceWindow() = %s, want %s", rendered, tc.want)
			}
		})
	}
}
