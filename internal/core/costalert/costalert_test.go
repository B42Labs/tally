package costalert_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/costalert"
)

// example is the member as an operator writes it: a standing budget of 5000
// with two warning shares and a December of its own, and a factor of 3.
// Validating it also proves the embedded schema compiles.
const example = `{"budget":{"amount":"5000.00","warn_at":[0.5,0.8],"overrides":{"2026-12":"8000.00"}},` +
	`"anomaly_factor":3}`

// withMember is project metadata carrying the member beside a member of
// another owner.
func withMember(member string) []byte {
	return []byte(`{"owner":"team-a","cost_alerts":` + member + `}`)
}

// validate is FromMetadata with nothing but its error.
func validate(metadata []byte) error {
	_, _, err := costalert.FromMetadata(metadata)
	return err
}

func TestFromMetadataValidates(t *testing.T) {
	t.Run("accepts", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			metadata string
		}{
			{name: "empty metadata", metadata: ""},
			{name: "an empty object", metadata: `{}`},
			{name: "metadata without the member", metadata: `{"owner":"team-a"}`},
			{name: "a budget alone", metadata: string(withMember(`{"budget":{"amount":"5000"}}`))},
			{name: "a factor alone", metadata: string(withMember(`{"anomaly_factor":2.5}`))},
			{name: "the example", metadata: string(withMember(example))},
			{name: "the largest amount", metadata: string(withMember(`{"budget":{"amount":"999999999999.99"}}`))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := validate([]byte(tc.metadata)); err != nil {
					t.Errorf("FromMetadata(%s) error = %v, want nil", tc.metadata, err)
				}
			})
		}
	})

	t.Run("refuses metadata that is not JSON with a decoding error", func(t *testing.T) {
		err := validate([]byte(`{"cost_alerts":`))
		if err == nil {
			t.Fatal("FromMetadata() error = nil, want a decoding error")
		}
		var invalid *costalert.InvalidError
		if errors.As(err, &invalid) {
			t.Errorf("FromMetadata() error = %v, want a decoding error rather than *InvalidError", err)
		}
	})

	nineShares := `[0.1,0.2,0.3,0.4,0.5,0.6,0.7,0.8,0.9]`
	for _, tc := range []struct {
		name     string
		member   string
		location string
		message  string
	}{
		{name: "a member that is not an object", member: `[]`, location: ""},
		{name: "an empty object", member: `{}`, location: ""},
		{name: "an unknown member", member: `{"budget":{"amount":"1"},"owner":"x"}`, location: ""},
		{name: "an amount as a JSON number", member: `{"budget":{"amount":5000}}`, location: "/budget/amount"},
		{
			name: "an amount of zero", member: `{"budget":{"amount":"0"}}`, location: "/budget/amount",
			message: "must be greater than 0",
		},
		{name: "an amount with three decimals", member: `{"budget":{"amount":"1.001"}}`, location: "/budget/amount"},
		{name: "a budget without an amount", member: `{"budget":{"warn_at":[0.5]}}`, location: "/budget"},
		{name: "a warning share of 0", member: `{"budget":{"amount":"1","warn_at":[0]}}`, location: "/budget/warn_at/0"},
		{name: "a warning share of 1", member: `{"budget":{"amount":"1","warn_at":[1]}}`, location: "/budget/warn_at/0"},
		{
			name: "a warning share twice", member: `{"budget":{"amount":"1","warn_at":[0.5,0.5]}}`,
			location: "/budget/warn_at",
		},
		{
			name: "nine warning shares", member: `{"budget":{"amount":"1","warn_at":` + nineShares + `}}`,
			location: "/budget/warn_at",
		},
		{
			name: "an override of a month 13", member: `{"budget":{"amount":"1","overrides":{"2026-13":"1"}}}`,
			location: "/budget/overrides",
		},
		{
			name: "an override of zero", member: `{"budget":{"amount":"1","overrides":{"2026-12":"0.00"}}}`,
			location: "/budget/overrides/2026-12", message: "must be greater than 0",
		},
		{name: "a factor of 1", member: `{"anomaly_factor":1}`, location: "/anomaly_factor"},
		{name: "a factor of 101", member: `{"anomaly_factor":101}`, location: "/anomaly_factor"},
		// The schema compares these as written; each rounds to a float64 on
		// a bound it excludes.
		{
			name: "a warning share that rounds to 0", member: `{"budget":{"amount":"1","warn_at":[0.5,1e-400]}}`,
			location: "/budget/warn_at/1", message: "must be above 0 and below 1",
		},
		{
			name: "a warning share that rounds to 1", member: `{"budget":{"amount":"1","warn_at":[0.99999999999999999999]}}`,
			location: "/budget/warn_at/0", message: "must be above 0 and below 1",
		},
		{
			name: "a factor that rounds to 1", member: `{"anomaly_factor":1.00000000000000000001}`,
			location: "/anomaly_factor", message: "must be above 1 and at most 100",
		},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			err := validate(withMember(tc.member))
			var invalid *costalert.InvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("FromMetadata(%s) error = %v, want *costalert.InvalidError", tc.member, err)
			}
			if len(invalid.Violations) != 1 {
				t.Fatalf("FromMetadata(%s) violations = %+v, want exactly one", tc.member, invalid.Violations)
			}
			violation := invalid.Violations[0]
			if violation.Location != tc.location {
				t.Errorf("the violation of %s sits at %q, want %q", tc.member, violation.Location, tc.location)
			}
			if violation.Message == "" || (tc.message != "" && violation.Message != tc.message) {
				t.Errorf("the violation of %s says %q, want %q", tc.member, violation.Message, tc.message)
			}
			if want := "cost_alerts" + tc.location + ": "; !strings.Contains(err.Error(), want) {
				t.Errorf("Error() = %q, want it to name %q", err, want)
			}
		})
	}

	// The validator orders the units of a month name by map iteration, so a
	// single run can place it right by chance.
	t.Run("places a refused month name at the overrides on every run", func(t *testing.T) {
		member := withMember(`{"budget":{"amount":"1","overrides":{"2026-13":"1"}}}`)
		for i := range 200 {
			var invalid *costalert.InvalidError
			if err := validate(member); !errors.As(err, &invalid) ||
				len(invalid.Violations) != 1 || invalid.Violations[0].Location != "/budget/overrides" {
				t.Fatalf("run %d: FromMetadata() error = %v, want one violation at /budget/overrides", i, err)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		member string
		want   []string
	}{
		{
			name:   "a zero amount and two zero overrides",
			member: `{"budget":{"amount":"0","overrides":{"2026-11":"0","2026-12":"0.00"}}}`,
			want:   []string{"/budget/amount", "/budget/overrides/2026-11", "/budget/overrides/2026-12"},
		},
		{
			name:   "two shares out of range",
			member: `{"budget":{"amount":"1","warn_at":[0,1]}}`,
			want:   []string{"/budget/warn_at/0", "/budget/warn_at/1"},
		},
	} {
		t.Run("names every violation of "+tc.name, func(t *testing.T) {
			var invalid *costalert.InvalidError
			if err := validate(withMember(tc.member)); !errors.As(err, &invalid) {
				t.Fatalf("FromMetadata(%s) error = %v, want *costalert.InvalidError", tc.member, err)
			}
			locations := make([]string, 0, len(invalid.Violations))
			for _, violation := range invalid.Violations {
				locations = append(locations, violation.Location)
			}
			slices.Sort(locations)
			if !slices.Equal(locations, tc.want) {
				t.Errorf("FromMetadata(%s) violations sit at %q, want %q", tc.member, locations, tc.want)
			}
		})
	}
}

// TestSchemaBounds pins the bounds the schema holds anomaly_factor to to the
// ones the package exports for the deployment's default factor.
func TestSchemaBounds(t *testing.T) {
	document, err := os.ReadFile("cost_alerts_schema.json")
	if err != nil {
		t.Fatalf("reading the schema: %v", err)
	}
	var schema struct {
		Properties struct {
			AnomalyFactor struct {
				ExclusiveMinimum float64 `json:"exclusiveMinimum"`
				Maximum          float64 `json:"maximum"`
			} `json:"anomaly_factor"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(document, &schema); err != nil {
		t.Fatalf("decoding the schema: %v", err)
	}
	factor := schema.Properties.AnomalyFactor
	if factor.ExclusiveMinimum != costalert.MinAnomalyFactor || factor.Maximum != costalert.MaxAnomalyFactor {
		t.Errorf("the schema bounds anomaly_factor by %g and %g, want %g and %g", factor.ExclusiveMinimum,
			factor.Maximum, costalert.MinAnomalyFactor, costalert.MaxAnomalyFactor)
	}
}

func TestFromMetadata(t *testing.T) {
	t.Run("reads the example", func(t *testing.T) {
		config, held, err := costalert.FromMetadata(withMember(example))
		if err != nil || !held {
			t.Fatalf("FromMetadata() = %+v, %t, %v, want the member read", config, held, err)
		}
		budget := config.Budget
		if budget == nil || !budget.Amount.Equal(decimal.RequireFromString("5000")) {
			t.Fatalf("Budget = %+v, want an amount of 5000.00", budget)
		}
		if want := []float64{0.5, 0.8}; !slices.Equal(budget.WarnAt, want) {
			t.Errorf("WarnAt = %v, want %v", budget.WarnAt, want)
		}
		if got := budget.Overrides["2026-12"]; len(budget.Overrides) != 1 || !got.Equal(decimal.RequireFromString("8000")) {
			t.Errorf("Overrides = %v, want December 2026 at 8000.00", budget.Overrides)
		}
		if config.AnomalyFactor == nil || *config.AnomalyFactor != 3 {
			t.Errorf("AnomalyFactor = %v, want 3", config.AnomalyFactor)
		}
	})

	t.Run("sorts the warning shares", func(t *testing.T) {
		config, _, err := costalert.FromMetadata(withMember(`{"budget":{"amount":"1","warn_at":[0.8,0.5]}}`))
		if err != nil {
			t.Fatalf("FromMetadata() error = %v, want nil", err)
		}
		if want := []float64{0.5, 0.8}; !slices.Equal(config.Budget.WarnAt, want) {
			t.Errorf("WarnAt = %v, want %v", config.Budget.WarnAt, want)
		}
	})

	t.Run("reads two shares that round to one float64 as one share", func(t *testing.T) {
		member := `{"budget":{"amount":"1","warn_at":[0.5,0.50000000000000000001]}}`
		config, _, err := costalert.FromMetadata(withMember(member))
		if err != nil {
			t.Fatalf("FromMetadata() error = %v, want nil", err)
		}
		if want := []float64{0.5}; !slices.Equal(config.Budget.WarnAt, want) {
			t.Errorf("WarnAt = %v, want %v", config.Budget.WarnAt, want)
		}
	})

	t.Run("a factor alone sets no budget", func(t *testing.T) {
		config, held, err := costalert.FromMetadata(withMember(`{"anomaly_factor":2}`))
		if err != nil || !held || config.Budget != nil {
			t.Errorf("FromMetadata() = %+v, %t, %v, want a factor and no budget", config, held, err)
		}
	})

	t.Run("metadata without the member holds nothing", func(t *testing.T) {
		for _, metadata := range []string{"", `{"owner":"team-a"}`} {
			config, held, err := costalert.FromMetadata([]byte(metadata))
			if err != nil || held || config.Budget != nil || config.AnomalyFactor != nil {
				t.Errorf("FromMetadata(%q) = %+v, %t, %v, want nothing held", metadata, config, held, err)
			}
		}
	})

	t.Run("a refused member is held", func(t *testing.T) {
		_, held, err := costalert.FromMetadata(withMember(`{"budget":{"amount":5000}}`))
		var invalid *costalert.InvalidError
		if !held || !errors.As(err, &invalid) {
			t.Errorf("FromMetadata() = %t, %v, want the member held and refused", held, err)
		}
	})
}

func TestBudgetFor(t *testing.T) {
	config, _, err := costalert.FromMetadata(withMember(example))
	if err != nil {
		t.Fatalf("FromMetadata() error = %v, want nil", err)
	}

	for _, tc := range []struct {
		name string
		at   time.Time
		want string
	}{
		{name: "the month with an override", at: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), want: "8000"},
		{name: "a month without one", at: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), want: "5000"},
		// 23:30 on the 31st at -02:00 is 01:30 on 1 January in UTC.
		{
			name: "an instant in another zone is read as its UTC month",
			at:   time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("-02", -2*3600)), want: "5000",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := config.Budget.For(tc.at); !got.Equal(decimal.RequireFromString(tc.want)) {
				t.Errorf("For(%s) = %s, want %s", tc.at, got, tc.want)
			}
		})
	}
}

// FuzzFromMetadata drives the trust boundary of this package: the bytes of
// a project metadata document as they arrive off a request body. No document
// may take the API down instead of being stored or refused, and a refusal has
// to name what is wrong for a caller to correct it.
func FuzzFromMetadata(f *testing.F) {
	f.Add(withMember(example))
	f.Add([]byte(`{"owner":"team-a"}`))
	f.Add(withMember(`{"budget":{"amount":"0","overrides":{"2026-13":"0"}},"anomaly_factor":0}`))
	f.Add(withMember(`{}`))
	f.Add(withMember(`{"budget":{"amount":"1","warn_at":[0,1,1,"x"]}}`))
	f.Add([]byte(`{"cost_alerts":`))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, metadata []byte) {
		err := validate(metadata)

		var invalid *costalert.InvalidError
		if errors.As(err, &invalid) {
			for i, violation := range invalid.Violations {
				if violation.Message == "" {
					t.Errorf("violation %d of %s names no defect", i, metadata)
				}
			}
		}
	})
}

// Example shows the budget a month is held to.
func ExampleBudget_For() {
	config, _, _ := costalert.FromMetadata(withMember(example))
	fmt.Println(config.Budget.For(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)).StringFixed(2))
	fmt.Println(config.Budget.For(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)).StringFixed(2))
	// Output:
	// 8000.00
	// 5000.00
}
