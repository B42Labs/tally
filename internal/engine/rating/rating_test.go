package rating_test

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/rating"
	"github.com/b42labs/tally/internal/engine/source"
)

// conceptModel is the openstack part of the model the concept gives as its
// example. The cases below parse it rather than building a pricing.Model by
// hand, so what is rated is what an operator's file yields.
const conceptModel = `version: "2026-03"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    instance:
      dimensions:
        - metric: "vcpus"
          type: "time_gauge"
          price_per_unit_hour: "0.02"
        - metric: "ram_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.005"
        - metric: "disk_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.001"
        - metric: "egress_gb"
          type: "counter"
          price_per_unit: "0.09"
      state_modifiers:
        shelved: "0.0"
        shutoff: "0.5"
    volume:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0001"
      type_modifiers:
        ssd: "1.0"
        hdd: "0.5"
    floating_ip:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour: "0.005"
`

// counterModel prices one counter metric at one unit of currency, so a rated
// amount is the quantity the usage map was read as.
const counterModel = `version: "2026-03"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    bucket:
      dimensions:
        - metric: "egress_gb"
          type: "counter"
          price_per_unit: "1"
`

// roundingModel is what makes the fifth decimal place of a quantity, and the
// sixth of a state modifier, visible in the two-place amount they are billed
// into: a counter priced at ten thousand per unit, and a time_gauge priced at a
// thousand per unit-hour under a state modifier of six places. The schema takes
// any non-negative price, so a modifier finer than a quantity is rendered at is
// a model an operator can write.
const roundingModel = `version: "2026-03"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    bucket:
      dimensions:
        - metric: "egress_gb"
          type: "counter"
          price_per_unit: "10000"
    instance:
      dimensions:
        - metric: "vcpus"
          type: "time_gauge"
          price_per_unit_hour: "1000"
      state_modifiers:
        shutoff: "0.123456"
`

// byTypeModel prices a bare-metal server per server model, under a state
// modifier, and beside a volume that keeps one price and its type modifiers.
// The second dimension is what shows that a draft is counted once however many
// dimensions its type has no price in.
const byTypeModel = `version: "2026-03"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    baremetal_server:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour_by_type:
            bm1.gpu: "12.50"
        - metric: "racks"
          type: "time_gauge"
          price_per_unit_hour_by_type:
            bm1.gpu: "1"
      state_modifiers:
        shutoff: "0.5"
    volume:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0001"
      type_modifiers:
        hdd: "0.5"
`

// The resources the cases rate. Only the platform and the resource type select
// a pricing entry; the rest travels through the pass untouched.
var (
	instance   = source.Resource{Cloud: "prod", Platform: "openstack", ResourceType: "instance", ResourceID: "abc-123"}
	volume     = source.Resource{Cloud: "prod", Platform: "openstack", ResourceType: "volume", ResourceID: "vol-1"}
	floatingIP = source.Resource{Cloud: "prod", Platform: "openstack", ResourceType: "floating_ip", ResourceID: "fip-1"}
	bucket     = source.Resource{Cloud: "prod", Platform: "openstack", ResourceType: "bucket", ResourceID: "buck-1"}
	bareMetal  = source.Resource{Cloud: "prod", Platform: "openstack", ResourceType: "baremetal_server", ResourceID: "bm-1"}
)

// mustParse parses a model the case expects to hold.
func mustParse(t *testing.T, document string) pricing.Model {
	t.Helper()

	model, _, err := pricing.Parse([]byte(document))
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	return model
}

// draft builds a usage draft the way metering builds one: the size fields of
// the interval, plus the minutes its seconds are worth and the count of one
// that prices a resource by its existence.
func draft(state string, minutes int64, size map[string]any) metering.UsageDraft {
	seconds := minutes * 60
	usage := map[string]any{
		"minutes": money.NewQuantity(money.Minutes(seconds)),
		"count":   1,
	}
	maps.Copy(usage, size)

	return metering.UsageDraft{
		State:     state,
		ProjectID: "proj-456",
		Seconds:   seconds,
		Usage:     usage,
	}
}

// instanceSize is the m1.large of the concept's example, spelled the way the
// payload envelope decodes a size: every JSON number is a float64.
func instanceSize(egressGB float64) map[string]any {
	return map[string]any{
		"vcpus":     float64(4),
		"ram_gb":    float64(8),
		"disk_gb":   float64(80),
		"egress_gb": egressGB,
	}
}

// wantAmount is one expected amount: the metric it is rated under, and the text
// the expected decimal is built from.
type wantAmount struct {
	metric string
	amount string
}

// assertAmounts holds a record's amounts against the dimensions and values it
// is expected to carry, in order. Decimals are compared by value, so 19.20 and
// 19.2 are the same amount.
func assertAmounts(t *testing.T, got []rating.DimensionAmount, want []wantAmount) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("amounts = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Metric != w.metric {
			t.Errorf("amount %d is the metric %q, want %q", i, got[i].Metric, w.metric)
			continue
		}
		if expected := decimal.RequireFromString(w.amount); !got[i].Amount.Equal(expected) {
			t.Errorf("%s = %s, want %s", w.metric, got[i].Amount, w.amount)
		}
	}
}

// assertQuantities holds a record's amounts against the quantities they were
// rated from, in the same order and by value, so 18 and 18.0 are the same
// quantity.
func assertQuantities(t *testing.T, got []rating.DimensionAmount, want []string) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("amounts = %d, want %d quantities", len(got), len(want))
	}
	for i, w := range want {
		if expected := decimal.RequireFromString(w); !got[i].Quantity.Equal(expected) {
			t.Errorf("%s quantity = %s, want %s", got[i].Metric, got[i].Quantity, w)
		}
	}
}

// assertModifier holds a record's state modifier against the one the pricing
// entry names for the state of its draft.
func assertModifier(t *testing.T, got rating.RecordRating, want string) {
	t.Helper()

	if expected := decimal.RequireFromString(want); !got.StateModifier.Equal(expected) {
		t.Errorf("StateModifier = %s, want %s", got.StateModifier, want)
	}
}

// rateOne rates the drafts of a single resource and returns its records. It
// fails the case where the resource type was not priced.
func rateOne(t *testing.T, model pricing.Model, resource source.Resource, drafts ...metering.UsageDraft) []rating.RecordRating {
	t.Helper()

	result := rating.Rate(model, []metering.ResourceUsage{{Resource: resource, Drafts: drafts}})
	if len(result.Resources) != 1 {
		t.Fatalf("Resources = %d, want 1 (unpriced: %v)", len(result.Resources), result.Unpriced)
	}
	if got := len(result.Resources[0].Records); got != len(drafts) {
		t.Fatalf("Records = %d, want %d", got, len(drafts))
	}
	return result.Resources[0].Records
}

// TestRateEndToEndExample rates the worked example of the concept: one instance
// that ran for ten days, was shut off for ten, and ran for the rest of March.
func TestRateEndToEndExample(t *testing.T) {
	model := mustParse(t, conceptModel)

	result := rating.Rate(model, []metering.ResourceUsage{{
		Resource: instance,
		Drafts: []metering.UsageDraft{
			draft("active", 14400, instanceSize(18.0)),
			draft("shutoff", 14400, instanceSize(0)),
			draft("active", 15840, instanceSize(22.5)),
		},
	}})

	if result.Currency != "EUR" {
		t.Errorf("Currency = %q, want %q", result.Currency, "EUR")
	}
	if len(result.Unpriced) != 0 {
		t.Errorf("Unpriced = %v, want none: the instance is priced", result.Unpriced)
	}
	if len(result.Resources) != 1 {
		t.Fatalf("Resources = %d, want 1", len(result.Resources))
	}

	rated := result.Resources[0]
	if rated.Resource != instance {
		t.Errorf("Resource = %+v, want %+v", rated.Resource, instance)
	}
	if len(rated.Records) != 3 {
		t.Fatalf("Records = %d, want 3, one per draft", len(rated.Records))
	}

	records := []struct {
		name string
		want []wantAmount
		// The quantities and the modifier the amounts were rated from, which a
		// statement shows beside them: the size of the m1.large, the egress of
		// the period, and what the state of the draft was billed at.
		quantities []string
		modifier   string
	}{
		{
			name: "active for 240 hours",
			want: []wantAmount{
				{"vcpus", "19.20"}, {"ram_gb", "9.60"}, {"disk_gb", "19.20"}, {"egress_gb", "1.62"},
			},
			quantities: []string{"4", "8", "80", "18.0"},
			modifier:   "1",
		},
		{
			name: "shut off for 240 hours, at half the time_gauge price",
			want: []wantAmount{
				{"vcpus", "9.60"}, {"ram_gb", "4.80"}, {"disk_gb", "9.60"}, {"egress_gb", "0.00"},
			},
			quantities: []string{"4", "8", "80", "0"},
			modifier:   "0.5",
		},
		{
			name: "active for 264 hours, the egress rounded half away from zero",
			want: []wantAmount{
				{"vcpus", "21.12"}, {"ram_gb", "10.56"}, {"disk_gb", "21.12"}, {"egress_gb", "2.03"},
			},
			quantities: []string{"4", "8", "80", "22.5"},
			modifier:   "1",
		},
	}
	for i, record := range records {
		t.Run(record.name, func(t *testing.T) {
			assertAmounts(t, rated.Records[i].Amounts, record.want)
			assertQuantities(t, rated.Records[i].Amounts, record.quantities)
			assertModifier(t, rated.Records[i], record.modifier)
		})
	}
}

func TestRateModifiers(t *testing.T) {
	model := mustParse(t, conceptModel)

	t.Run("a type modifier halves the volume it names", func(t *testing.T) {
		records := rateOne(t, model, volume,
			draft("in-use", 17280, map[string]any{"size_gb": float64(200), "type": "hdd"}))

		assertAmounts(t, records[0].Amounts, []wantAmount{{"size_gb", "2.88"}})
		// The volume entry names no state at all, so what halved the amount is
		// the type and the record says as much.
		assertModifier(t, records[0], "1")
	})

	t.Run("a state modifier of zero rates every time_gauge dimension as zero", func(t *testing.T) {
		records := rateOne(t, model, instance, draft("shelved", 14400, instanceSize(4.0)))

		// The counter keeps its price: the state modifier is not applied to it.
		assertAmounts(t, records[0].Amounts, []wantAmount{
			{"vcpus", "0.00"}, {"ram_gb", "0.00"}, {"disk_gb", "0.00"}, {"egress_gb", "0.36"},
		})
		assertModifier(t, records[0], "0")
	})

	t.Run("a floating ip is priced by the count of one", func(t *testing.T) {
		records := rateOne(t, model, floatingIP, draft("active", 44640, nil))

		assertAmounts(t, records[0].Amounts, []wantAmount{{"count", "3.72"}})
	})

	t.Run("a counter on a modified state is rated unmodified", func(t *testing.T) {
		records := rateOne(t, model, instance, draft("shutoff", 14400, instanceSize(18.0)))

		// 18.0 × 0.09 is 1.62, not the 0.81 the state modifier would make of it.
		assertAmounts(t, records[0].Amounts, []wantAmount{
			{"vcpus", "9.60"}, {"ram_gb", "4.80"}, {"disk_gb", "9.60"}, {"egress_gb", "1.62"},
		})
		// The record carries the modifier of its state whatever the counter was
		// rated at, because the statement shows it per period.
		assertModifier(t, records[0], "0.5")
	})

	t.Run("a type nothing names is billed unmodified", func(t *testing.T) {
		records := rateOne(t, model, volume,
			draft("in-use", 17280, map[string]any{"size_gb": float64(200), "type": "nvme"}))

		assertAmounts(t, records[0].Amounts, []wantAmount{{"size_gb", "5.76"}})
	})
}

// TestRateByType rates drafts against dimensions that carry a price per type.
// The type selects the price, and a type without one is billed at zero and
// named, so an invoice short by a whole server says which model it lacks.
func TestRateByType(t *testing.T) {
	model := mustParse(t, byTypeModel)

	unpriced := func(typeName string) []rating.UnpricedType {
		return []rating.UnpricedType{{
			Platform: "openstack", ResourceType: "baremetal_server", Type: typeName, Count: 1,
		}}
	}
	for _, tc := range []struct {
		name       string
		resource   source.Resource
		draft      metering.UsageDraft
		want       []wantAmount
		quantities []string
		unpriced   []rating.UnpricedType
		unreadable []rating.UnreadableQuantity
	}{
		{
			name:     "an hour of a type the model prices",
			resource: bareMetal,
			draft:    draft("active", 60, map[string]any{"type": "bm1.gpu"}),
			want:     []wantAmount{{"count", "12.50"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
		},
		{
			name:     "a state modifier applies to a price per type",
			resource: bareMetal,
			draft:    draft("shutoff", 60, map[string]any{"type": "bm1.gpu"}),
			want:     []wantAmount{{"count", "6.25"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
		},
		{
			name:     "a type no price is named for",
			resource: bareMetal,
			draft:    draft("active", 60, map[string]any{"type": "bm1.hpc"}),
			want:     []wantAmount{{"count", "0.00"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
			unpriced: unpriced("bm1.hpc"),
		},
		{
			name:     "a draft without a type",
			resource: bareMetal,
			draft:    draft("active", 60, nil),
			want:     []wantAmount{{"count", "0.00"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
			unpriced: unpriced(""),
		},
		{
			name:     "a type spelled as null",
			resource: bareMetal,
			draft:    draft("active", 60, map[string]any{"type": nil}),
			want:     []wantAmount{{"count", "0.00"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
			unpriced: unpriced(""),
		},
		{
			// The field is named as unreadable, and counting it as a type
			// without a price as well would report one draft twice.
			name:     "a type nothing reads as a name",
			resource: bareMetal,
			draft:    draft("active", 60, map[string]any{"type": float64(7)}),
			want:     []wantAmount{{"count", "0.00"}, {"racks", "0.00"}}, quantities: []string{"1", "0"},
			unreadable: []rating.UnreadableQuantity{
				{Platform: "openstack", ResourceType: "baremetal_server", Field: "type", Count: 1},
			},
		},
		{
			name:     "a single price with a type modifier",
			resource: volume,
			draft:    draft("in-use", 17280, map[string]any{"size_gb": float64(200), "type": "hdd"}),
			want:     []wantAmount{{"size_gb", "2.88"}}, quantities: []string{"200"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := rating.Rate(model, []metering.ResourceUsage{{
				Resource: tc.resource,
				Drafts:   []metering.UsageDraft{tc.draft},
			}})

			amounts := result.Resources[0].Records[0].Amounts
			assertAmounts(t, amounts, tc.want)
			assertQuantities(t, amounts, tc.quantities)
			if !slices.Equal(result.UnpricedTypes, tc.unpriced) {
				t.Errorf("UnpricedTypes = %+v, want %+v", result.UnpricedTypes, tc.unpriced)
			}
			if !slices.Equal(result.Unreadable, tc.unreadable) {
				t.Errorf("Unreadable = %+v, want %+v", result.Unreadable, tc.unreadable)
			}
		})
	}

	t.Run("a draft without a type takes no price written under an empty name", func(t *testing.T) {
		named := mustParse(t, strings.Replace(byTypeModel, `bm1.gpu: "12.50"`, `"": "12.50"`, 1))
		result := rating.Rate(named, []metering.ResourceUsage{{
			Resource: bareMetal,
			Drafts:   []metering.UsageDraft{draft("active", 60, nil)},
		}})

		assertAmounts(t, result.Resources[0].Records[0].Amounts, []wantAmount{{"count", "0.00"}, {"racks", "0.00"}})
		if want := unpriced(""); !slices.Equal(result.UnpricedTypes, want) {
			t.Errorf("UnpricedTypes = %+v, want %+v", result.UnpricedTypes, want)
		}
	})

	t.Run("counts drafts and sorts by platform, resource type and type", func(t *testing.T) {
		hpc := draft("active", 60, map[string]any{"type": "bm1.hpc"})
		result := rating.Rate(model, []metering.ResourceUsage{
			{Resource: bareMetal, Drafts: []metering.UsageDraft{hpc, hpc}},
			{Resource: bareMetal, Drafts: []metering.UsageDraft{draft("active", 60, map[string]any{"type": "bm1.cpu"})}},
			{Resource: bareMetal, Drafts: []metering.UsageDraft{hpc}},
		})

		data, err := json.Marshal(result.UnpricedTypes)
		if err != nil {
			t.Fatalf("Marshal() error = %v, want nil", err)
		}
		// The names are the ones a reader of runs.stats finds the slice under.
		const want = `[{"platform":"openstack","resource_type":"baremetal_server","type":"bm1.cpu","count":1},` +
			`{"platform":"openstack","resource_type":"baremetal_server","type":"bm1.hpc","count":3}]`
		if string(data) != want {
			t.Errorf("Marshal() = %s, want %s", data, want)
		}
	})
}

// TestRateEmitsEveryDimension rates records that carry no quantity a dimension
// can be billed from. Every dimension is still emitted, at 0.00 and in the
// order the pricing entry lists it, so a record shows what it was held against.
func TestRateEmitsEveryDimension(t *testing.T) {
	model := mustParse(t, conceptModel)

	free := []wantAmount{
		{"vcpus", "0.00"}, {"ram_gb", "0.00"}, {"disk_gb", "0.00"}, {"egress_gb", "0.00"},
	}
	// A dimension billed at zero for want of a quantity carries zero as the
	// quantity too, so a statement line shows no size beside the empty amount.
	nothing := []string{"0", "0", "0", "0"}

	cases := []struct {
		name  string
		draft metering.UsageDraft
	}{
		{
			name:  "no priced metric is in the usage map",
			draft: draft("active", 14400, nil),
		},
		{
			name:  "a metric carries a string",
			draft: draft("active", 14400, map[string]any{"vcpus": "m1.small"}),
		},
		{
			name:  "the usage map is nil",
			draft: metering.UsageDraft{State: "active"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := rateOne(t, model, instance, tc.draft)

			assertAmounts(t, records[0].Amounts, free)
			assertQuantities(t, records[0].Amounts, nothing)
		})
	}
}

// TestQuantityTypes rates one counter dimension priced at one, over every type
// a usage map holds a quantity as.
func TestQuantityTypes(t *testing.T) {
	model := mustParse(t, counterModel)

	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"a money quantity", money.NewQuantity(decimal.RequireFromString("2.5")), "2.50"},
		{"a decimal", decimal.RequireFromString("2.5"), "2.50"},
		{"an int", 3, "3.00"},
		{"an int64", int64(4), "4.00"},
		{"a json number", json.Number("2.5"), "2.50"},
		{"a float64", float64(2.5), "2.50"},
		{"a float64 whose shortest text is exponent notation", float64(1e21), "1e21"},
		{"a string holding digits", "2.5", "2.50"},
		{"a string nothing reads a number from", "m1.small", "0.00"},
		// A decimal is digits and an exponent, so text is cheap to parse and
		// expensive to compute with: 1e2000000000 is four bytes of exponent and
		// two billion digits the moment the cost is rounded. The bound is held
		// at the text, and what it refuses is read the way a flavor name is.
		{"a string whose exponent no quantity carries", "1e100000", "0.00"},
		{"a string of more digits than a quantity is spelled with", strings.Repeat("9", 65), "0.00"},
		{"a type nothing computes with", true, "0.00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := rateOne(t, model, bucket, metering.UsageDraft{
				State: "active",
				Usage: map[string]any{"egress_gb": tc.value},
			})

			assertAmounts(t, records[0].Amounts, []wantAmount{{"egress_gb", tc.want}})
		})
	}
}

// TestQuantityOf reads quantities straight out of a usage map, which is the
// contract the export holds rather than the rated dimensions TestQuantityTypes
// covers. A stored usage object is decoded with UseNumber, so a number out of
// JSONB arrives as a json.Number and not as the float64 a plain decode leaves.
// A metric the object does not hold is zero and readable, because nothing was
// reported under it, while a value nothing reads a number from is zero and
// unreadable, which is what rating billed it at.
func TestQuantityOf(t *testing.T) {
	usage := map[string]any{
		"json_number":  json.Number("2.5"),
		"float64":      float64(2.5),
		"digit_string": "2.5",
		"null":         nil,
		"bool":         true,
	}

	cases := []struct {
		name     string
		metric   string
		want     string
		readable bool
	}{
		{"a json number, as UseNumber decodes a stored object", "json_number", "2.5", true},
		{"a float64, as a plain decode leaves one", "float64", "2.5", true},
		{"a string holding digits", "digit_string", "2.5", true},
		{"a null", "null", "0", true},
		{"a metric the object does not hold", "absent", "0", true},
		{"a type nothing computes with", "bool", "0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			quantity, readable := rating.QuantityOf(usage, tc.metric)

			if got := quantity.String(); got != tc.want {
				t.Errorf("QuantityOf(%q) = %s, want %s", tc.metric, got, tc.want)
			}
			if readable != tc.readable {
				t.Errorf("QuantityOf(%q) readable = %t, want %t", tc.metric, readable, tc.readable)
			}
		})
	}
}

// TestRateRoundsToTheRenderedScale rates a quantity and a state modifier that
// carry more places than a statement renders them at. Both are rounded to four
// places before anything is billed at them, because the document of WP 3.7
// prints them at that scale: a line a customer recomputes from the numbers it
// shows has to come out at what it was charged.
func TestRateRoundsToTheRenderedScale(t *testing.T) {
	model := mustParse(t, roundingModel)

	t.Run("the quantity an amount is rated from", func(t *testing.T) {
		records := rateOne(t, model, bucket, draft("active", 60, map[string]any{"egress_gb": "10.00005"}))

		assertQuantities(t, records[0].Amounts, []string{"10.0001"})
		// 10.0001 at ten thousand per unit, and not the 100000.50 the unrounded
		// 10.00005 the collector reported would have cost.
		assertAmounts(t, records[0].Amounts, []wantAmount{{"egress_gb", "100001.00"}})
	})

	t.Run("the state modifier a period is billed at", func(t *testing.T) {
		records := rateOne(t, model, instance, draft("shutoff", 60, map[string]any{"vcpus": float64(1)}))

		assertModifier(t, records[0], "0.1235")
		// One vcpu for one hour at a thousand, taken to 0.1235 and not to the
		// 0.123456 the entry spells, which would have cost 123.46.
		assertAmounts(t, records[0].Amounts, []wantAmount{{"vcpus", "123.50"}})
	})
}

// TestUnpriced rates resources of types the model does not price, interleaved
// with one it does.
func TestUnpriced(t *testing.T) {
	model := mustParse(t, conceptModel)

	resource := func(platform, resourceType, id string) metering.ResourceUsage {
		return metering.ResourceUsage{
			Resource: source.Resource{Cloud: "prod", Platform: platform, ResourceType: resourceType, ResourceID: id},
			Drafts:   []metering.UsageDraft{draft("active", 14400, instanceSize(1.0))},
		}
	}

	result := rating.Rate(model, []metering.ResourceUsage{
		resource("openstack", "router", "rtr-1"),
		{Resource: instance, Drafts: []metering.UsageDraft{draft("active", 14400, instanceSize(18.0))}},
		resource("hetzner", "server", "srv-1"),
		resource("openstack", "router", "rtr-2"),
		resource("openstack", "loadbalancer", "lb-1"),
	})

	if len(result.Resources) != 1 {
		t.Fatalf("Resources = %d, want 1: only the instance is priced", len(result.Resources))
	}
	if result.Resources[0].Resource != instance {
		t.Errorf("Resource = %+v, want %+v", result.Resources[0].Resource, instance)
	}

	want := []rating.UnpricedResourceType{
		{Platform: "hetzner", ResourceType: "server", Count: 1},
		{Platform: "openstack", ResourceType: "loadbalancer", Count: 1},
		{Platform: "openstack", ResourceType: "router", Count: 2},
	}
	if len(result.Unpriced) != len(want) {
		t.Fatalf("Unpriced = %v, want %v", result.Unpriced, want)
	}
	for i, w := range want {
		if result.Unpriced[i] != w {
			t.Errorf("Unpriced[%d] = %+v, want %+v", i, result.Unpriced[i], w)
		}
	}

	t.Run("the slice carries the field names the run's stats are read under", func(t *testing.T) {
		data, err := json.Marshal(result.Unpriced)
		if err != nil {
			t.Fatalf("Marshal() error = %v, want nil", err)
		}

		const document = `[{"platform":"hetzner","resource_type":"server","count":1},` +
			`{"platform":"openstack","resource_type":"loadbalancer","count":1},` +
			`{"platform":"openstack","resource_type":"router","count":2}]`
		if string(data) != document {
			t.Errorf("Marshal() = %s, want %s", data, document)
		}
	})
}

func TestRateEmptyInput(t *testing.T) {
	model := mustParse(t, byTypeModel)

	cases := []struct {
		name      string
		resources []metering.ResourceUsage
	}{
		{"no resources at all", nil},
		{"an empty resource list", []metering.ResourceUsage{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := rating.Rate(model, tc.resources)

			if result.Currency != "EUR" {
				t.Errorf("Currency = %q, want %q", result.Currency, "EUR")
			}
			if len(result.Resources) != 0 {
				t.Errorf("Resources = %v, want none", result.Resources)
			}
			if len(result.Unpriced) != 0 {
				t.Errorf("Unpriced = %v, want none", result.Unpriced)
			}
			if len(result.UnpricedTypes) != 0 {
				t.Errorf("UnpricedTypes = %v, want none", result.UnpricedTypes)
			}
		})
	}
}

// TestUnreadableQuantities rates drafts that hold a value under a field rating
// reads by name and no quantity comes out of. The field is billed the way an
// absent one is, at zero, and the pass names it: a line item short by a whole
// metric must not read as a resource that consumed nothing.
func TestUnreadableQuantities(t *testing.T) {
	model := mustParse(t, conceptModel)

	cases := []struct {
		name     string
		resource source.Resource
		draft    metering.UsageDraft
		want     []rating.UnreadableQuantity
	}{
		{
			// A collector that sends the flavor where the schema of its
			// resource type says nothing about the field. Nothing reads a
			// count of vCPUs from a name, so the dimension is billed at zero
			// and the field is named.
			name:     "a size sent as a flavor name",
			resource: instance,
			draft:    draft("active", 14400, map[string]any{"vcpus": "m1.small", "ram_gb": float64(8)}),
			want: []rating.UnreadableQuantity{
				{Platform: "openstack", ResourceType: "instance", Field: "vcpus", Count: 1},
			},
		},
		{
			// The spelling a collector reaches for when a size can outgrow the
			// range a float64 holds exactly, and the one a price is written in
			// too. The digits are the quantity, so nothing is unreadable here.
			name:     "a size sent as a JSON string",
			resource: instance,
			draft:    draft("active", 14400, map[string]any{"vcpus": "4", "ram_gb": float64(8)}),
		},
		{
			// Read once per time_gauge dimension, and the draft it was
			// unreadable in is one draft however many dimensions read it.
			name:     "the minutes the draft is billed over",
			resource: instance,
			draft: metering.UsageDraft{State: "active", Usage: map[string]any{
				"minutes": true, "vcpus": float64(4),
			}},
			want: []rating.UnreadableQuantity{
				{Platform: "openstack", ResourceType: "instance", Field: "minutes", Count: 1},
			},
		},
		{
			// The modifier stays at 1, which is a price the operator did not
			// write, so the field is named rather than passed for a volume
			// that carries no type.
			name:     "a type nothing reads as a name",
			resource: volume,
			draft:    draft("in-use", 17280, map[string]any{"size_gb": float64(200), "type": float64(2)}),
			want: []rating.UnreadableQuantity{
				{Platform: "openstack", ResourceType: "volume", Field: "type", Count: 1},
			},
		},
		{
			// A negative exponent rounds to zero, so the amount alone would not
			// tell this from a resource that consumed nothing. What the bound
			// refuses is the arithmetic behind it: an exponent near the int32 a
			// decimal holds it in panics when the hours are multiplied by it.
			name:     "a size spelled with an exponent past what a quantity carries",
			resource: instance,
			draft:    draft("active", 14400, map[string]any{"vcpus": "1e-2000"}),
			want: []rating.UnreadableQuantity{
				{Platform: "openstack", ResourceType: "instance", Field: "vcpus", Count: 1},
			},
		},
		{
			name:     "a metric the payload spelled as null",
			resource: instance,
			draft:    draft("active", 14400, map[string]any{"vcpus": nil}),
		},
		{
			name:     "a volume that carries no type at all",
			resource: volume,
			draft:    draft("in-use", 17280, map[string]any{"size_gb": float64(200)}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := rating.Rate(model, []metering.ResourceUsage{{
				Resource: tc.resource,
				Drafts:   []metering.UsageDraft{tc.draft},
			}})

			if !slices.Equal(result.Unreadable, tc.want) {
				t.Errorf("Unreadable = %+v, want %+v", result.Unreadable, tc.want)
			}
		})
	}

	t.Run("counts one draft per resource and field", func(t *testing.T) {
		unreadable := draft("active", 14400, map[string]any{"vcpus": "m1.small"})
		result := rating.Rate(model, []metering.ResourceUsage{{
			Resource: instance,
			Drafts:   []metering.UsageDraft{unreadable, draft("active", 14400, instanceSize(0)), unreadable},
		}})

		want := []rating.UnreadableQuantity{
			{Platform: "openstack", ResourceType: "instance", Field: "vcpus", Count: 2},
		}
		if !slices.Equal(result.Unreadable, want) {
			t.Errorf("Unreadable = %+v, want %+v", result.Unreadable, want)
		}

		// The dimension is still emitted, at the amount an absent quantity
		// would have been billed at, so the record shows what it was held
		// against either way. The flavor name is no quantity either, and the
		// zero it leaves behind is what Unreadable above tells from a vCPU
		// count nobody reported.
		assertAmounts(t, result.Resources[0].Records[0].Amounts, []wantAmount{
			{"vcpus", "0.00"}, {"ram_gb", "0.00"}, {"disk_gb", "0.00"}, {"egress_gb", "0.00"},
		})
		assertQuantities(t, result.Resources[0].Records[0].Amounts, []string{"0", "0", "0", "0"})
	})
}

// TestRatePeriod rates one resource over the whole of March 2026 with the
// model the repository ships, which is what a price estimate does. The amounts
// are those of docs/explanation/worked-examples.md over 744 hours.
func TestRatePeriod(t *testing.T) {
	document, err := os.ReadFile("../../../pricing/2026-03.yaml")
	if err != nil {
		t.Fatalf("reading the shipped pricing model: %v", err)
	}
	model := mustParse(t, string(document))
	march := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	april := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	flavor := map[string]any{"vcpus": float64(4), "ram_gb": float64(8), "disk_gb": float64(80)}

	for _, tc := range []struct {
		name, resourceType, state string
		size                      map[string]any
		want                      []wantAmount
		modifier                  string
	}{
		{
			name: "an active instance", resourceType: "instance", state: "active", size: flavor,
			want:     []wantAmount{{"vcpus", "59.52"}, {"ram_gb", "29.76"}, {"disk_gb", "59.52"}, {"egress_gb", "0.00"}},
			modifier: "1",
		},
		{
			name: "a shut-off instance", resourceType: "instance", state: "shutoff", size: flavor,
			want:     []wantAmount{{"vcpus", "29.76"}, {"ram_gb", "14.88"}, {"disk_gb", "29.76"}, {"egress_gb", "0.00"}},
			modifier: "0.5",
		},
		{
			name: "an hdd volume", resourceType: "volume", state: "in-use",
			size:     map[string]any{"size_gb": float64(100), "type": "hdd"},
			want:     []wantAmount{{"size_gb", "3.72"}},
			modifier: "1",
		},
		{
			name: "an ssd volume", resourceType: "volume", state: "in-use",
			size:     map[string]any{"size_gb": float64(100), "type": "ssd"},
			want:     []wantAmount{{"size_gb", "7.44"}},
			modifier: "1",
		},
		{
			name: "a floating IP without a size", resourceType: "floating_ip", state: "",
			want:     []wantAmount{{"count", "3.72"}},
			modifier: "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rating.RatePeriod(model, "openstack", tc.resourceType, tc.state, tc.size, march, april)
			if err != nil {
				t.Fatalf("RatePeriod() error = %v, want nil", err)
			}
			assertAmounts(t, got.Amounts, tc.want)
			assertModifier(t, got, tc.modifier)
		})
	}

	t.Run("a resource type the model does not price", func(t *testing.T) {
		got, err := rating.RatePeriod(model, "openstack", "image", "active", nil, march, april)
		if !errors.Is(err, rating.ErrUnpriced) {
			t.Errorf("RatePeriod() = %+v, %v, want rating.ErrUnpriced", got, err)
		}
	})

	for _, tc := range []struct {
		name, resourceType string
		size               map[string]any
		want               []string
	}{
		{
			name: "a flavor name for a quantity", resourceType: "instance",
			size: map[string]any{"vcpus": "m1.large"}, want: []string{"vcpus"},
		},
		{
			name: "a number for a volume type", resourceType: "volume",
			size: map[string]any{"size_gb": float64(100), "type": float64(7)}, want: []string{"type"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rating.RatePeriod(model, "openstack", tc.resourceType, "active", tc.size, march, april)
			var unreadable *rating.UnreadableError
			if !errors.As(err, &unreadable) {
				t.Fatalf("RatePeriod() = %+v, %v, want a *rating.UnreadableError", got, err)
			}
			if !slices.Equal(unreadable.Fields, tc.want) {
				t.Errorf("Fields = %v, want %v", unreadable.Fields, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		size map[string]any
		want string
	}{
		{name: "a type without a price", size: map[string]any{"type": "bm1.hpc"}, want: "bm1.hpc"},
		{name: "no type where the dimension is priced by type", size: nil, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rating.RatePeriod(mustParse(t, byTypeModel), "openstack", "baremetal_server", "active",
				tc.size, march, april)
			var unpriced *rating.UnpricedTypeError
			if !errors.As(err, &unpriced) {
				t.Fatalf("RatePeriod() = %+v, %v, want a *rating.UnpricedTypeError", got, err)
			}
			if unpriced.Type != tc.want {
				t.Errorf("Type = %q, want %q", unpriced.Type, tc.want)
			}
		})
	}

	t.Run("a size carrying a reserved field", func(t *testing.T) {
		got, err := rating.RatePeriod(model, "openstack", "instance", "active",
			map[string]any{"minutes": float64(1)}, march, april)
		var reserved *metering.ReservedFieldError
		if !errors.As(err, &reserved) || reserved.Field != "minutes" {
			t.Errorf("RatePeriod() = %+v, %v, want the *metering.ReservedFieldError of minutes", got, err)
		}
	})

	t.Run("a period with no length", func(t *testing.T) {
		if got, err := rating.RatePeriod(model, "openstack", "instance", "active", flavor, march, march); err == nil {
			t.Errorf("RatePeriod() = %+v, want an error", got)
		}
	})
}

// TestRateASmallBucketThatChangesDaily rates April 2026, a month of 30 days, for
// a bucket whose volume differs on every one of them. Each day is a usage record
// of its own and rounds to cents on its own, so at the price the repository
// ships a bucket of about 1 GiB is billed 0.00, where 1 GiB that stays the same
// all month is billed 0.07. A day costs its first cent from 2.0834 GiB on. The
// two cases on either side of that volume fail for a price that is lower or
// higher, and the first case alone would pass for every lower one.
func TestRateASmallBucketThatChangesDaily(t *testing.T) {
	document, err := os.ReadFile("../../../pricing/2026-03.yaml")
	if err != nil {
		t.Fatalf("reading the shipped pricing model: %v", err)
	}
	model := mustParse(t, string(document))
	april := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	may := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		// first is the volume of the first day in GiB, and step is what every
		// later day adds to it.
		first, step string
		daily, sum  string
	}{
		{name: "about 1 GiB", first: "1", step: "0.01", daily: "0.00", sum: "0.00"},
		{name: "2.0833 GiB and less", first: "2.0833", step: "-0.0001", daily: "0.00", sum: "0.00"},
		{name: "2.0834 GiB and more", first: "2.0834", step: "0.0001", daily: "0.01", sum: "0.30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := "active"
			volume, step := decimal.RequireFromString(tc.first), decimal.RequireFromString(tc.step)
			var volumes []string
			var history []event.Stored
			for day := april; day.Before(may); day = day.AddDate(0, 0, 1) {
				eventType := "sync.update"
				if day.Equal(april) {
					eventType = "sync.create"
				}
				volumes = append(volumes, volume.String())
				history = append(history, event.Stored{Event: event.Event{
					EventID: "ev-" + day.Format(time.DateOnly), Timestamp: day, EventType: eventType,
					ProjectID: "proj-456",
					Payload: event.PayloadEnvelope{
						State: &state, Size: map[string]any{"size_gb": json.Number(volume.String())},
					},
				}})
				volume = volume.Add(step)
			}

			drafts, err := metering.MeterResource(history, april, may)
			if err != nil {
				t.Fatalf("MeterResource() error = %v, want nil", err)
			}
			if len(drafts) != 30 {
				t.Fatalf("drafts = %d, want one per day of April", len(drafts))
			}

			var sum decimal.Decimal
			for i, record := range rateOne(t, model, bucket, drafts...) {
				assertAmounts(t, record.Amounts, []wantAmount{{"size_gb", tc.daily}})
				assertQuantities(t, record.Amounts, []string{volumes[i]})
				sum = sum.Add(record.Amounts[0].Amount)
			}
			if want := decimal.RequireFromString(tc.sum); !sum.Equal(want) {
				t.Errorf("the month is billed %s, want %s", sum, want)
			}
		})
	}
}

// FuzzRatePeriod drives the usage of a price estimate, which a client writes
// and the Reporting API decodes with json.Decoder.UseNumber straight into
// RatePeriod. The invariant is that every usage is either rated or refused
// with one of the errors RatePeriod documents, never a panic, and that a
// rated record carries one amount per dimension the model prices.
func FuzzRatePeriod(f *testing.F) {
	document, err := os.ReadFile("../../../pricing/2026-03.yaml")
	if err != nil {
		f.Fatalf("reading the shipped pricing model: %v", err)
	}
	model, _, err := pricing.Parse(document)
	if err != nil {
		f.Fatalf("parsing the shipped pricing model: %v", err)
	}
	march := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	april := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	f.Add("instance", "active", `{"vcpus":4,"ram_gb":8,"disk_gb":80}`)
	f.Add("instance", "shutoff", `{"vcpus":"1e1000"}`)
	f.Add("instance", "active", `{"vcpus":1e-1000}`)
	f.Add("volume", "in-use", `{"size_gb":100,"type":7}`)
	f.Add("volume", "in-use", `{"size_gb":100,"type":"hdd"}`)
	f.Add("instance", "", `{"minutes":1}`)
	f.Add("image", "", `{}`)
	f.Add("baremetal_server", "active", `{"type":"bm1.gpu"}`)
	f.Add("baremetal_server", "active", `{"type":"bm1.hpc"}`)

	f.Fuzz(func(t *testing.T, resourceType, state, usage string) {
		var size map[string]any
		decoder := json.NewDecoder(strings.NewReader(usage))
		decoder.UseNumber()
		if decoder.Decode(&size) != nil {
			return
		}

		got, err := rating.RatePeriod(model, "openstack", resourceType, state, size, march, april)
		var reserved *metering.ReservedFieldError
		var unreadable *rating.UnreadableError
		var unpriced *rating.UnpricedTypeError
		switch {
		case err == nil:
			if want := len(model.Pricing["openstack"][resourceType].Dimensions); len(got.Amounts) != want {
				t.Errorf("RatePeriod() rated %d amounts, want one per dimension, %d", len(got.Amounts), want)
			}
		case errors.Is(err, rating.ErrUnpriced), errors.As(err, &reserved),
			errors.As(err, &unreadable), errors.As(err, &unpriced):
		default:
			t.Errorf("RatePeriod() error = %v, want rating.ErrUnpriced, a *metering.ReservedFieldError, "+
				"a *rating.UnreadableError or a *rating.UnpricedTypeError", err)
		}
	})
}
