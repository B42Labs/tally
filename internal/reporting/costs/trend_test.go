package costs_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/costs"
)

// The midnights the trend cases read: m0 is the tenth of June 2026, and the
// running month began nine days before it.
var (
	juneFrom = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	m0       = time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	// newestAsOf is the newest snapshot of most cases, ten hours past m0.
	newestAsOf = m0.Add(10 * time.Hour)
)

// midnight is mk, the midnight k days before m0.
func midnight(k int) time.Time { return m0.AddDate(0, 0, -k) }

// stored is what a case stores: the totals of each midnight snapshot, by
// statement key.
type stored map[time.Time]map[string]string

// june stores one key whose day [m(k+1), mk) cost dayCosts[k], for k from 0 to
// 8, so the totals at m0 to m8 are those of June 2026 so far. More keys join
// with add.
func june(key string, dayCosts ...string) stored {
	s := stored{}
	s.add(key, dayCosts...)
	return s
}

// add stores one more key the way june does.
func (s stored) add(key string, dayCosts ...string) stored {
	if len(dayCosts) != 9 {
		panic("june stores the nine days from m9 to m0")
	}
	total := decimal.Zero
	for k := 8; k >= 0; k-- {
		total = total.Add(decimal.RequireFromString(dayCosts[k]))
		if s[midnight(k)] == nil {
			s[midnight(k)] = map[string]string{}
		}
		s[midnight(k)][key] = total.StringFixed(2)
	}
	return s
}

// view is the ToDate of what s stores, with the newest snapshot as of newest.
func (s stored) view(newest time.Time) costs.ToDate {
	view := costs.ToDate{Newest: snapshotOf(newest, s[newest])}
	for _, at := range slices.Backward(slices.SortedFunc(maps.Keys(s), time.Time.Compare)) {
		if at.After(midnight(0)) {
			continue
		}
		view.DayStarts = append(view.DayStarts, snapshotOf(at, s[at]))
	}
	return view
}

// snapshotOf is a snapshot as of an instant, in the month of the instant just
// before it, with totals in EUR.
func snapshotOf(asOf time.Time, totals map[string]string) costs.Snapshot {
	before := asOf.Add(-time.Nanosecond)
	snap := costs.Snapshot{
		PeriodFrom:     time.Date(before.Year(), before.Month(), 1, 0, 0, 0, 0, time.UTC),
		AsOf:           asOf,
		PricingVersion: "2026-06",
		Totals:         map[string]costs.Total{},
	}
	for key, amount := range totals {
		cloud, projectID, err := statements.ParseKey(key)
		if err != nil {
			panic(err)
		}
		snap.Totals[key] = costs.Total{
			Cloud: cloud, ProjectID: projectID,
			Amount: decimal.RequireFromString(amount), Currency: "EUR",
		}
	}
	return snap
}

// renderTrends spells trends one per line, the amounts at two places.
func renderTrends(trends []costs.Trend) string {
	var b strings.Builder
	for _, tr := range trends {
		b.WriteString(tr.Key + " " + tr.Cloud + " " + tr.ProjectID + " " + tr.Currency +
			" last " + tr.LastDay.StringFixed(2) + " mean " + tr.Mean.StringFixed(2) + "\n")
	}
	return b.String()
}

func TestTrends(t *testing.T) {
	tests := []struct {
		name string
		view costs.ToDate
		want string
	}{
		{
			name: "seven known days of 10.00 and a last day of 30.00",
			view: june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00").
				view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 30.00 mean 10.00\n",
		},
		{
			name: "every key the snapshot at m0 holds, sorted by key",
			view: june("os-prod/proj-2", "6.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00").
				add("os-dr/proj-1", "1.00", "2.00", "2.00", "2.00", "2.00", "2.00", "2.00", "2.00", "2.00").
				view(newestAsOf),
			want: "os-dr/proj-1 os-dr proj-1 EUR last 1.00 mean 2.00\n" +
				"os-prod/proj-2 os-prod proj-2 EUR last 6.00 mean 4.00\n",
		},
		{
			name: "a newest snapshot at a midnight is m0 itself",
			view: june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00").
				view(m0),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 30.00 mean 10.00\n",
		},
		{
			// The days k = 4 to 7 belong to May, whose totals at its own
			// midnights are far above June's. Subtracting the May total at the
			// month start from the first June total would make the day [m4, m3)
			// negative and leave it out of the mean, which would then be 10.00.
			name: "a day whose lower midnight is a month start is the total at its upper midnight",
			view: monthStartView(),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 10.00 mean 11.00\n",
		},
		{
			// The days [m4, m3) and [m5, m4) are unknown, so the mean is
			// (10 + 20 + 50 + 60 + 70) / 5.
			name: "a missing day-start snapshot makes both days it bounds unknown",
			view: without(june("os-prod/proj-1", "5.00", "10.00", "20.00", "30.00", "40.00", "50.00", "60.00", "70.00", "1.00"),
				midnight(4)).view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 5.00 mean 42.00\n",
		},
		{
			name: "a missing snapshot at m1 leaves the last day unknown",
			view: without(june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00"),
				midnight(1)).view(newestAsOf),
			want: "",
		},
		{
			name: "a missing snapshot at m0 yields no trend",
			view: without(june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00"),
				midnight(0)).view(newestAsOf),
			want: "",
		},
		{
			name: "three positive days yield no trend",
			view: june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "0.00", "0.00", "0.00", "0.00", "0.00").
				view(newestAsOf),
			want: "",
		},
		{
			name: "four positive days are enough",
			view: june("os-prod/proj-1", "30.00", "10.00", "10.00", "10.00", "10.00", "0.00", "0.00", "0.00", "0.00").
				view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 30.00 mean 10.00\n",
		},
		{
			name: "days of zero are left out of the mean",
			view: june("os-prod/proj-1", "30.00", "10.00", "0.00", "20.00", "0.00", "30.00", "0.00", "40.00", "0.00").
				view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 30.00 mean 25.00\n",
		},
		{
			// A late credit lowers a total, so a day and the last day can be
			// below zero. The trend keeps such a last day, and the mean leaves
			// such a day out.
			name: "a day below zero is left out of the mean and a last day below zero is kept",
			view: june("os-prod/proj-1", "-3.00", "-5.00", "10.00", "10.00", "10.00", "10.00", "0.00", "0.00", "20.00").
				view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last -3.00 mean 10.00\n",
		},
		{
			// The project appeared on the 5th, so the older snapshots do not
			// hold it, and its days before then cost nothing.
			name: "a key an older snapshot does not hold counts as zero there",
			view: withoutKey(june("os-prod/proj-1", "8.00", "4.00", "4.00", "4.00", "4.00", "4.00", "0.00", "0.00", "0.00"),
				"os-prod/proj-1", midnight(6), midnight(7), midnight(8)).view(newestAsOf),
			want: "os-prod/proj-1 os-prod proj-1 EUR last 8.00 mean 4.00\n",
		},
		{
			name: "a key the snapshot at m0 does not hold yields no trend",
			view: withoutKey(june("os-prod/proj-1", "0.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00", "10.00").
				add("os-prod/proj-2", "6.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00", "4.00"),
				"os-prod/proj-1", midnight(0)).view(newestAsOf),
			want: "os-prod/proj-2 os-prod proj-2 EUR last 6.00 mean 4.00\n",
		},
		{
			name: "an empty view",
			view: costs.ToDate{},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			trends := costs.Trends(tc.view)
			if trends == nil {
				t.Fatal("Trends() = nil, want a slice")
			}
			if got := renderTrends(trends); got != tc.want {
				t.Errorf("Trends() =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}

	t.Run("the mean keeps the places a division needs", func(t *testing.T) {
		view := june("os-prod/proj-1", "1.00", "1.00", "1.00", "1.00", "0.01", "0.00", "0.00", "0.00", "0.00").
			view(newestAsOf)
		trends := costs.Trends(view)
		if len(trends) != 1 || !trends[0].Mean.Equal(decimal.RequireFromString("0.7525")) {
			t.Errorf("Trends() = %+v, want one trend with the mean 0.7525", trends)
		}
	})
}

// monthStartView stores the fifth of June 2026 as m0, so that m4 is the first
// instant of June and the snapshot at it is May's closing one.
func monthStartView() costs.ToDate {
	at := func(day int, month time.Month) time.Time { return time.Date(2026, month, day, 0, 0, 0, 0, time.UTC) }
	s := stored{
		// The days [m4, m3) to [m8, m7) are the last four of May, 10.00 each.
		at(28, time.May): {"os-prod/proj-1": "300.00"},
		at(29, time.May): {"os-prod/proj-1": "310.00"},
		at(30, time.May): {"os-prod/proj-1": "320.00"},
		at(31, time.May): {"os-prod/proj-1": "330.00"},
		at(1, time.June): {"os-prod/proj-1": "340.00"},
		// The first of June costs 17.00, every later day 10.00.
		at(2, time.June): {"os-prod/proj-1": "17.00"},
		at(3, time.June): {"os-prod/proj-1": "27.00"},
		at(4, time.June): {"os-prod/proj-1": "37.00"},
		at(5, time.June): {"os-prod/proj-1": "47.00"},
	}
	view := costs.ToDate{Newest: snapshotOf(at(5, time.June).Add(3*time.Hour), s[at(5, time.June)])}
	for _, day := range slices.Backward(slices.SortedFunc(maps.Keys(s), time.Time.Compare)) {
		view.DayStarts = append(view.DayStarts, snapshotOf(day, s[day]))
	}
	return view
}

// without drops the snapshots of some midnights.
func without(s stored, midnights ...time.Time) stored {
	for _, at := range midnights {
		delete(s, at)
	}
	return s
}

// withoutKey drops one key from the snapshots of some midnights.
func withoutKey(s stored, key string, midnights ...time.Time) stored {
	for _, at := range midnights {
		delete(s[at], key)
	}
	return s
}
