package runs

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/rating"
	"github.com/b42labs/tally/internal/engine/source"
)

func TestTrailingStateRuns(t *testing.T) {
	var (
		periodFrom = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		attach     = time.Date(2026, 6, 3, 8, 0, 0, 0, time.UTC)
		detach     = time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
		resize     = time.Date(2026, 6, 7, 18, 0, 0, 0, time.UTC)
		retag      = time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC)
		asOf       = time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	)
	volume := source.Resource{Cloud: "os-a", Platform: "openstack", ResourceType: "volume", ResourceID: "vol-1"}
	instance := source.Resource{Cloud: "os-a", Platform: "openstack", ResourceType: "instance", ResourceID: "inst-1"}
	volumes := []string{"volume"}

	// usage and rated build the input of one resource: its drafts and the
	// records they were rated as, index-aligned the way rating.Rate returns
	// them.
	usage := func(r source.Resource, drafts ...metering.UsageDraft) metering.ResourceUsage {
		return metering.ResourceUsage{Resource: r, Drafts: drafts}
	}
	rated := func(r source.Resource, records ...rating.RecordRating) rating.ResourceRating {
		return rating.ResourceRating{Resource: r, Records: records}
	}

	for _, tc := range []struct {
		name      string
		resources []metering.ResourceUsage
		rated     []rating.ResourceRating
		types     []string
		want      []stateRunAmount
	}{
		{
			name: "a detach starts the run the volume is in",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("in-use", periodFrom, detach), stateDraft("available", detach, asOf))},
			rated: []rating.ResourceRating{rated(volume, ratedRecord("4.00", "1.00"), ratedRecord("0.75", "0.10"))},
			types: volumes,
			want:  []stateRunAmount{{Resource: volume, State: "available", StateFrom: detach, Amount: decimalOf("0.85")}},
		},
		{
			name: "a resize inside the state keeps the run",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("in-use", periodFrom, detach), stateDraft("available", detach, resize),
				stateDraft("available", resize, asOf))},
			rated: []rating.ResourceRating{rated(volume,
				ratedRecord("4.00"), ratedRecord("0.50"), ratedRecord("1.25"))},
			types: volumes,
			want:  []stateRunAmount{{Resource: volume, State: "available", StateFrom: detach, Amount: decimalOf("1.75")}},
		},
		{
			// The application is not the state: a volume that changes its tag while
			// it sits unattached has been unattached since the detach, and the run
			// costs what both parts of it cost, 0.50 and 1.25.
			name: "a tag change inside the state keeps the run",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("in-use", periodFrom, detach),
				taggedDraft("checkout", "available", detach, retag),
				taggedDraft("billing", "available", retag, asOf))},
			rated: []rating.ResourceRating{rated(volume,
				ratedRecord("4.00"), ratedRecord("0.50"), ratedRecord("1.25"))},
			types: volumes,
			want:  []stateRunAmount{{Resource: volume, State: "available", StateFrom: detach, Amount: decimalOf("1.75")}},
		},
		{
			name:      "a state older than the period starts at the period",
			resources: []metering.ResourceUsage{usage(volume, stateDraft("available", periodFrom, asOf))},
			rated:     []rating.ResourceRating{rated(volume, ratedRecord("2.50"))},
			types:     volumes,
			want:      []stateRunAmount{{Resource: volume, State: "available", StateFrom: periodFrom, Amount: decimalOf("2.50")}},
		},
		{
			name: "a gap a delete left ends the run",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("available", periodFrom, attach), stateDraft("available", detach, asOf))},
			rated: []rating.ResourceRating{rated(volume, ratedRecord("1.00"), ratedRecord("3.00"))},
			types: volumes,
			want:  []stateRunAmount{{Resource: volume, State: "available", StateFrom: detach, Amount: decimalOf("3.00")}},
		},
		{
			name: "a resource deleted before the instant has no run",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("available", periodFrom, detach))},
			rated: []rating.ResourceRating{rated(volume, ratedRecord("1.00"))},
			types: volumes,
		},
		{
			name:      "a type the list does not name has no run",
			resources: []metering.ResourceUsage{usage(instance, stateDraft("active", periodFrom, asOf))},
			rated:     []rating.ResourceRating{rated(instance, ratedRecord("9.00"))},
			types:     volumes,
		},
		{
			name:      "a type the model does not price has no run",
			resources: []metering.ResourceUsage{usage(volume, stateDraft("available", periodFrom, asOf))},
			types:     volumes,
		},
		{
			name:  "no resources have no runs",
			rated: []rating.ResourceRating{rated(volume, ratedRecord("1.00"))},
			types: volumes,
		},
		{
			name:      "an empty resource list has no runs",
			resources: []metering.ResourceUsage{},
			types:     volumes,
		},
		{
			name:      "an empty type list has no runs",
			resources: []metering.ResourceUsage{usage(volume, stateDraft("available", periodFrom, asOf))},
			rated:     []rating.ResourceRating{rated(volume, ratedRecord("1.00"))},
		},
		{
			name: "records that do not align with the drafts have no run",
			resources: []metering.ResourceUsage{usage(volume,
				stateDraft("in-use", periodFrom, detach), stateDraft("available", detach, asOf))},
			rated: []rating.ResourceRating{rated(volume, ratedRecord("1.00"))},
			types: volumes,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := trailingStateRuns(tc.resources, rating.Result{Currency: "EUR", Resources: tc.rated}, asOf, tc.types)

			if len(got) != len(tc.want) {
				t.Fatalf("trailingStateRuns() = %+v, want %+v", got, tc.want)
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Resource != w.Resource || g.State != w.State || !g.StateFrom.Equal(w.StateFrom) ||
					!g.Amount.Equal(w.Amount) {
					t.Errorf("trailingStateRuns()[%d] = %+v, want %+v", i, g, w)
				}
			}
		})
	}
}

// TestLiveRecordAmounts covers the rows the running month is priced from: every
// draft of a live resource of a listed type, and nothing of any other.
func TestLiveRecordAmounts(t *testing.T) {
	var (
		periodFrom = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		stop       = time.Date(2026, 6, 3, 8, 0, 0, 0, time.UTC)
		start      = time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
		asOf       = time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	)
	inst := func(id string) source.Resource {
		return source.Resource{Cloud: "os-a", Platform: "openstack", ResourceType: "instance", ResourceID: id}
	}
	volume := source.Resource{Cloud: "os-a", Platform: "openstack", ResourceType: "volume", ResourceID: "vol-1"}
	wholePeriod := []metering.UsageDraft{stateDraft("active", periodFrom, asOf)}

	resources := []metering.ResourceUsage{
		{Resource: inst("live"), Drafts: []metering.UsageDraft{
			stateDraft("active", periodFrom, stop), stateDraft("shutoff", stop, start), stateDraft("active", start, asOf),
		}},
		{Resource: inst("deleted"), Drafts: []metering.UsageDraft{stateDraft("active", periodFrom, stop)}},
		{Resource: inst("unrated"), Drafts: wholePeriod},
		{Resource: inst("misaligned"), Drafts: []metering.UsageDraft{
			stateDraft("active", periodFrom, stop), stateDraft("active", stop, asOf),
		}},
		{Resource: volume, Drafts: wholePeriod},
	}
	rated := rating.Result{Currency: "EUR", Resources: []rating.ResourceRating{
		{Resource: inst("live"), Records: []rating.RecordRating{
			ratedRecord("4.00", "1.00"), ratedRecord("0.50"), ratedRecord("3.10", "0.02"),
		}},
		{Resource: inst("deleted"), Records: []rating.RecordRating{ratedRecord("9.00")}},
		{Resource: inst("misaligned"), Records: []rating.RecordRating{ratedRecord("9.00")}},
		{Resource: volume, Records: []rating.RecordRating{ratedRecord("2.50")}},
	}}

	for _, tc := range []struct {
		name  string
		types []string
		want  []recordAmount
	}{
		{name: "every draft of the live instance", types: []string{"instance"}, want: []recordAmount{
			{Resource: inst("live"), FromTS: periodFrom, ToTS: stop, Amount: decimalOf("5.00")},
			{Resource: inst("live"), FromTS: stop, ToTS: start, Amount: decimalOf("0.50")},
			{Resource: inst("live"), FromTS: start, ToTS: asOf, Amount: decimalOf("3.12")},
		}},
		{name: "another type alone", types: []string{"volume"}, want: []recordAmount{
			{Resource: volume, FromTS: periodFrom, ToTS: asOf, Amount: decimalOf("2.50")},
		}},
		{name: "an empty type list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := liveRecordAmounts(resources, rated, asOf, tc.types)
			if !slices.EqualFunc(got, tc.want, func(g, w recordAmount) bool {
				return g.Resource == w.Resource && g.FromTS.Equal(w.FromTS) && g.ToTS.Equal(w.ToTS) && g.Amount.Equal(w.Amount)
			}) {
				t.Errorf("liveRecordAmounts() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// stateDraft is a usage draft of a state over [from, to), of a resource that
// names no application.
func stateDraft(state string, from, to time.Time) metering.UsageDraft {
	return taggedDraft("untagged", state, from, to)
}

// taggedDraft is the same draft billed under an application.
func taggedDraft(application, state string, from, to time.Time) metering.UsageDraft {
	return metering.UsageDraft{State: state, ProjectID: "p-1", Application: application, FromTS: from, ToTS: to}
}

// ratedRecord is a rated record with one dimension per amount.
func ratedRecord(amounts ...string) rating.RecordRating {
	r := rating.RecordRating{}
	for _, a := range amounts {
		r.Amounts = append(r.Amounts, rating.DimensionAmount{Metric: "size_gb", Amount: decimalOf(a)})
	}
	return r
}

// decimalOf reads a decimal from its text, which is how money enters a test.
func decimalOf(s string) decimal.Decimal {
	return decimal.RequireFromString(s)
}
