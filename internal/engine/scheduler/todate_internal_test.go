package scheduler

import (
	"fmt"
	"testing"
	"time"
)

// TestToDateDue pins which instants one tick rates the running month up to:
// the start of today in the month it closes, and the last interval boundary
// of today in the running month. It needs no database: all three inputs are
// arguments.
func TestToDateDue(t *testing.T) {
	december := at(2026, time.December, 1, 0, 0)
	november := at(2026, time.November, 1, 0, 0)
	inDecember := func(asOf time.Time) toDateInstant {
		return toDateInstant{PeriodFrom: december, PeriodTo: december.AddDate(0, 1, 0), AsOf: asOf}
	}
	inNovember := func(asOf time.Time) toDateInstant {
		return toDateInstant{PeriodFrom: november, PeriodTo: december, AsOf: asOf}
	}
	longPriced := pricedAt(at(2026, time.January, 1, 0, 0))

	for name, tc := range map[string]struct {
		now      time.Time
		interval int
		priced   *time.Time
		want     []toDateInstant
	}{
		"the 13th at 09:20 every hour is midnight and 09:00": {
			now: at(2026, time.December, 13, 9, 20), interval: 1, priced: longPriced,
			want: []toDateInstant{
				inDecember(at(2026, time.December, 13, 0, 0)),
				inDecember(at(2026, time.December, 13, 9, 0)),
			},
		},
		"the 13th at 09:20 every four hours is midnight and 08:00": {
			now: at(2026, time.December, 13, 9, 20), interval: 4, priced: longPriced,
			want: []toDateInstant{
				inDecember(at(2026, time.December, 13, 0, 0)),
				inDecember(at(2026, time.December, 13, 8, 0)),
			},
		},
		"the 13th at 09:20 once a day is midnight alone": {
			now: at(2026, time.December, 13, 9, 20), interval: 24, priced: longPriced,
			want: []toDateInstant{inDecember(at(2026, time.December, 13, 0, 0))},
		},
		"the 1st at 00:10 closes the previous month alone": {
			now: at(2026, time.December, 1, 0, 10), interval: 1, priced: longPriced,
			want: []toDateInstant{inNovember(december)},
		},
		"the 1st at 05:00 closes the previous month and rates the running one": {
			now: at(2026, time.December, 1, 5, 0), interval: 1, priced: longPriced,
			want: []toDateInstant{inNovember(december), inDecember(at(2026, time.December, 1, 5, 0))},
		},
		"no stored model rates nothing": {
			now: at(2026, time.December, 13, 9, 20), interval: 1, priced: nil,
		},
		"a model valid from the running month leaves the previous one alone": {
			now: at(2026, time.December, 1, 5, 0), interval: 1, priced: pricedAt(december),
			want: []toDateInstant{inDecember(at(2026, time.December, 1, 5, 0))},
		},
		"a clock in another zone is read in UTC": {
			now: time.Date(2026, time.December, 13, 11, 20, 0, 0, time.FixedZone("CEST", 2*3600)), interval: 1,
			priced: longPriced,
			want: []toDateInstant{
				inDecember(at(2026, time.December, 13, 0, 0)),
				inDecember(at(2026, time.December, 13, 9, 0)),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := toDateDue(tc.now, tc.interval, tc.priced)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("toDateDue(%s, %d) = %v, want %v", tc.now, tc.interval, got, tc.want)
			}
		})
	}
}
