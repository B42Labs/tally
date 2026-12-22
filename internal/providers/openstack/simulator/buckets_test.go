package simulator

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// quartersIn is the volume a bucket stores over one interval, in quarter
// gibibytes. It fails the test on a size that states anything but size_gb, and on
// a volume that is no whole number of quarters.
func quartersIn(t *testing.T, id string, interval OracleInterval) int64 {
	t.Helper()

	if members := slices.Sorted(maps.Keys(interval.Size)); !slices.Equal(members, []string{"size_gb"}) {
		t.Fatalf("the oracle states %s by %v, want size_gb alone", id, members)
	}
	stated, ok := interval.Size["size_gb"].(json.Number)
	if !ok {
		t.Fatalf("the oracle states %s with size_gb = %#v, want a json.Number", id, interval.Size["size_gb"])
	}
	volume, err := decimal.NewFromString(stated.String())
	if err != nil {
		t.Fatalf("NewFromString(%q) error = %v, want nil", stated, err)
	}
	quarters := volume.Mul(decimal.NewFromInt(4))
	if !quarters.IsInteger() {
		t.Fatalf("%s stores %s GiB, want a whole number of quarter gibibytes", id, stated)
	}
	return quarters.IntPart()
}

// checkVolume holds a volume to its range, both ends included. All three are in
// quarter gibibytes.
func checkVolume(t *testing.T, what string, drawn, fewest, most int64) {
	t.Helper()

	if drawn < fewest || drawn > most {
		t.Errorf("%s is %d quarter gibibytes, want %d to %d", what, drawn, fewest, most)
	}
}

// checkDay holds an instant to one day of the month, counted from zero.
func checkDay(t *testing.T, what string, at, from time.Time, n int) {
	t.Helper()

	first := from.AddDate(0, 0, n)
	if at.Before(first) || !at.Before(first.AddDate(0, 0, 1)) {
		t.Errorf("%s at %s, want it on the day of %s", what, at.Format(time.RFC3339),
			first.Format(time.RFC3339))
	}
}

// checkBucket holds what every interval of a bucket shares: the workload, the
// project that owns it, the one state a bucket has, and no gap to the interval
// after it.
func checkBucket(t *testing.T, stated OracleResource, tenant Tenant) {
	t.Helper()

	if stated.Workload != workloadClassic {
		t.Errorf("%s belongs to the workload %q, want %q", stated.ResourceID, stated.Workload, workloadClassic)
	}
	for i, interval := range stated.Intervals {
		if interval.State != "active" || interval.ProjectID != tenant.ID {
			t.Errorf("interval %d of %s is %s under the project %s, want active under %s", i,
				stated.ResourceID, interval.State, interval.ProjectID, tenant.ID)
		}
		if i > 0 && !interval.From.Equal(stated.Intervals[i-1].To) {
			t.Errorf("interval %d of %s starts at %s and the one before it ends at %s, want no gap", i,
				stated.ResourceID, interval.From.Format(time.RFC3339),
				stated.Intervals[i-1].To.Format(time.RFC3339))
		}
	}
}

// TestBucketsOfAMonth holds the buckets of every month of a year against the
// life buckets.go gives them: assets grows once on every day after its create and
// outlives the month, and exports is emptied and then deleted inside it. February
// is the shortest month, which is where assets has the fewest days to grow on and
// where the delete of exports lies closest to the month's end.
//
// The oracle is all that states them. No notification announces a bucket, so the
// schedule names none and the counts expect no event for one.
func TestBucketsOfAMonth(t *testing.T) {
	for month := time.January; month <= time.December; month++ {
		from := time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 1, 0)
		days := to.AddDate(0, 0, -1).Day()
		t.Run(month.String(), func(t *testing.T) {
			generated, err := GenerateMonth(1, from, to, testCloud, Faults{})
			if err != nil {
				t.Fatalf("GenerateMonth(1, %s) error = %v, want nil", from.Format(time.RFC3339), err)
			}

			held := map[string]OracleResource{}
			for _, resource := range generated.Oracle.Resources {
				if resource.ResourceType == "bucket" {
					held[resource.ResourceID] = resource
				}
			}
			if len(held) != 2*projectCount {
				t.Fatalf("the oracle states %d buckets, want two for each of the %d classic projects",
					len(held), projectCount)
			}

			for _, tenant := range generated.Tenants[:projectCount] {
				assets, ok := held[tenant.ID+"/assets"]
				if !ok {
					t.Fatalf("the oracle states no bucket %s/assets, only %v", tenant.ID,
						slices.Sorted(maps.Keys(held)))
				}
				checkBucket(t, assets, tenant)
				// One interval per day from the create on, which lies on the second.
				if len(assets.Intervals) != days-1 {
					t.Fatalf("%s runs over %d intervals, want one for each of the %d days from its create on",
						assets.ResourceID, len(assets.Intervals), days-1)
				}
				for i, interval := range assets.Intervals {
					checkDay(t, fmt.Sprintf("interval %d of %s starts", i, assets.ResourceID),
						interval.From, from, i+1)
					stored := quartersIn(t, assets.ResourceID, interval)
					if i == 0 {
						checkVolume(t, "the first volume of "+assets.ResourceID, stored, 200, 400)
						continue
					}
					checkVolume(t, fmt.Sprintf("what %s grows by at interval %d", assets.ResourceID, i),
						stored-quartersIn(t, assets.ResourceID, assets.Intervals[i-1]), 1, 20)
				}
				if end := assets.Intervals[days-2].To; !end.Equal(to) {
					t.Errorf("%s ends at %s, want it to outlive the month", assets.ResourceID,
						end.Format(time.RFC3339))
				}

				exports, ok := held[tenant.ID+"/exports"]
				if !ok {
					t.Fatalf("the oracle states no bucket %s/exports, only %v", tenant.ID,
						slices.Sorted(maps.Keys(held)))
				}
				checkBucket(t, exports, tenant)
				if len(exports.Intervals) != 2 {
					t.Fatalf("%s runs over %d intervals, want the filled one and the emptied one",
						exports.ResourceID, len(exports.Intervals))
				}
				filled, emptied := exports.Intervals[0], exports.Intervals[1]
				checkDay(t, exports.ResourceID+" is created", filled.From, from, 3)
				checkVolume(t, "the first volume of "+exports.ResourceID,
					quartersIn(t, exports.ResourceID, filled), 80, 160)
				checkDay(t, exports.ResourceID+" is emptied", emptied.From, from, 15)
				checkVolume(t, "the volume left in "+exports.ResourceID,
					quartersIn(t, exports.ResourceID, emptied), 0, 0)
				checkDay(t, exports.ResourceID+" is deleted", emptied.To, from, 22)
			}

			for _, transition := range generated.Schedule {
				if _, ok := held[transition.ResourceID]; ok {
					t.Errorf("%s at %s names the bucket %s, want no notification about one",
						transition.EventType, transition.At.Format(time.RFC3339), transition.ResourceID)
				}
			}
			expected := 0
			for _, count := range generated.Oracle.Counts {
				expected += count.Count
			}
			if billable := len(generated.Schedule.Billable()); expected != billable {
				t.Errorf("the oracle expects %d events, want the %d the billable transitions become: a "+
					"bucket has none", expected, billable)
			}
		})
	}
}

// TestBucketsDrawBothEndsOfTheirRanges draws the buckets of one project for many
// seeds and holds each drawn volume to the smallest and the largest its range
// holds. A month of one seed draws too few of them to tell a range that leaves an
// end out from one that includes it.
func TestBucketsDrawBothEndsOfTheirRanges(t *testing.T) {
	to := july2026.AddDate(0, 1, 0)
	var created, grown, filled []int64
	for seed := uint64(1); seed <= 2000; seed++ {
		g := &generator{
			from: july2026, to: to,
			bucketShape: rand.New(rand.NewPCG(seed, bucketShapeStream)),
		}
		g.buckets(&project{id: "p1"})
		oracle, err := buildOracle(g.facts, seed, testCloud, july2026, to, Faults{}, nil)
		if err != nil {
			t.Fatalf("buildOracle() of seed %d error = %v, want nil", seed, err)
		}

		assets := resourceNamed(t, oracle, "p1/assets")
		for i, interval := range assets.Intervals {
			stored := quartersIn(t, assets.ResourceID, interval)
			if i == 0 {
				created = append(created, stored)
				continue
			}
			grown = append(grown, stored-quartersIn(t, assets.ResourceID, assets.Intervals[i-1]))
		}
		exports := resourceNamed(t, oracle, "p1/exports")
		filled = append(filled, quartersIn(t, exports.ResourceID, exports.Intervals[0]))
	}

	for _, tc := range []struct {
		name         string
		drawn        []int64
		fewest, most int64
	}{
		{name: "assets at its create, 50 to 100 GiB", drawn: created, fewest: 200, most: 400},
		{name: "assets growing, 0.25 to 5 GiB", drawn: grown, fewest: 1, most: 20},
		{name: "exports at its create, 20 to 40 GiB", drawn: filled, fewest: 80, most: 160},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if fewest, most := slices.Min(tc.drawn), slices.Max(tc.drawn); fewest != tc.fewest || most != tc.most {
				t.Errorf("the %d draws run from %d to %d quarter gibibytes, want %d to %d", len(tc.drawn),
					fewest, most, tc.fewest, tc.most)
			}
		})
	}
}

// TestBucketsFollowTheSeedOnEveryCloud holds the bucket stream to the seed. A
// month generated for another cloud renames the projects, and their buckets
// change at the same instants and to the same volumes.
func TestBucketsFollowTheSeedOnEveryCloud(t *testing.T) {
	to := july2026.AddDate(0, 1, 0)
	generate := func(cloud string) Month {
		month, err := GenerateMonth(1, july2026, to, cloud, Faults{})
		if err != nil {
			t.Fatalf("GenerateMonth(1, %q) error = %v, want nil", cloud, err)
		}
		return month
	}
	here, elsewhere := generate(testCloud), generate("another-cloud")

	for i := range projectCount {
		if here.Tenants[i].ID == elsewhere.Tenants[i].ID {
			t.Fatalf("project %d is %s on both clouds, want another cloud to rename it", i, here.Tenants[i].ID)
		}
		for _, name := range []string{"assets", "exports"} {
			got := resourceNamed(t, elsewhere.Oracle, elsewhere.Tenants[i].ID+"/"+name).Intervals
			want := resourceNamed(t, here.Oracle, here.Tenants[i].ID+"/"+name).Intervals
			if !slices.EqualFunc(got, want, func(a, b OracleInterval) bool {
				return a.From.Equal(b.From) && a.To.Equal(b.To) && maps.Equal(a.Size, b.Size)
			}) {
				t.Errorf("%s of project %d is stated as %v on the other cloud, want the instants and the "+
					"volumes of %v", name, i, got, want)
			}
		}
	}
}

// TestBucketsReachForNoOtherStream is the guard on the rule buckets.go exists
// for, checked on the file the way the shares are: a draw from any other stream
// moves the rest of the month.
func TestBucketsReachForNoOtherStream(t *testing.T) {
	requireOwnStreams(t, "buckets.go", "bucketShape")
}
