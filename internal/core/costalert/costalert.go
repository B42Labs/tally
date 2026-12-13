// Package costalert holds what an operator puts on a project to be alerted on
// its rated cost: a monthly budget with the shares of it that warn, and the
// factor a day's cost has to exceed the trend of the recent days by. They live
// in the "cost_alerts" member of a project's metadata, and this package holds
// the JSON Schema that member is held to.
//
// It is the one place the Reporting API reads cost_alerts from. The API holds
// a written project to the schema and answers 422 for a member it refuses, and
// the cost gauges of the Reporting API read the member through FromMetadata.
//
// The package does no I/O.
package costalert

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/shopspring/decimal"
)

// MetadataKey is the member of a project's metadata that carries the cost
// alerts. A project whose metadata does not hold it is alerted on by nothing
// but the deployment's default factor.
const MetadataKey = "cost_alerts"

// monthLayout is how an override names the UTC month it applies to.
const monthLayout = "2006-01"

// MinAnomalyFactor, exclusive, and MaxAnomalyFactor are the bounds the schema
// holds anomaly_factor to.
const (
	MinAnomalyFactor = 1.0
	MaxAnomalyFactor = 100.0
)

// Config is what one cost_alerts member says.
type Config struct {
	// Budget is the monthly budget, nil where the member sets none.
	Budget *Budget
	// AnomalyFactor is the factor of the project's own trend rule, nil where
	// the deployment's default applies.
	AnomalyFactor *float64
}

// Budget is a standing monthly amount, in the currency the period is rated in,
// and the amounts that replace it for named months.
type Budget struct {
	// Amount is the budget of every month without an override.
	Amount decimal.Decimal
	// WarnAt are the shares of the budget that warn when the cost crosses them,
	// ascending.
	WarnAt []float64
	// Overrides are the budgets of named months, keyed YYYY-MM.
	Overrides map[string]decimal.Decimal
}

// For returns the budget of the UTC month periodFrom falls in: the override
// of that month where one is set, the standing amount otherwise.
func (b Budget) For(periodFrom time.Time) decimal.Decimal {
	if amount, ok := b.Overrides[periodFrom.UTC().Format(monthLayout)]; ok {
		return amount
	}
	return b.Amount
}

// Violation is one place the member was refused, located inside it.
type Violation struct {
	Location string // the JSON pointer below the member; empty for the member itself
	Message  string // the validator's own sentence, or this package's for a zero amount or a rounded bound
}

// InvalidError is what FromMetadata returns for a member the schema refuses.
// It carries every violation found, so a caller answering 422 names all of
// them at once.
type InvalidError struct {
	Violations []Violation
}

// Error names every violation with the place it sits in.
func (e *InvalidError) Error() string {
	places := make([]string, 0, len(e.Violations))
	for _, violation := range e.Violations {
		places = append(places, MetadataKey+violation.Location+": "+violation.Message)
	}
	return "the cost alerts do not match the schema: " + strings.Join(places, "; ")
}

// schemaDocument is the JSON Schema every cost_alerts member is checked
// against. It is embedded so that a binary and the rules it enforces travel as
// one artifact.
//
//go:embed cost_alerts_schema.json
var schemaDocument []byte

// schemaURL is the location the embedded schema is compiled under. Nothing
// loads it: the scheme is one no loader serves, so a $ref that resolves
// against it fails to compile instead of reaching for a file.
const schemaURL = "tally:cost-alerts"

// schema compiles the embedded document once. A compile error is the
// package's own bug and reaches every caller.
var schema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaDocument))
	if err != nil {
		return nil, fmt.Errorf("decoding the cost alerts schema: %w", err)
	}

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	if err := compiler.AddResource(schemaURL, doc); err != nil {
		return nil, fmt.Errorf("adding the cost alerts schema: %w", err)
	}
	compiled, err := compiler.Compile(schemaURL)
	if err != nil {
		return nil, fmt.Errorf("compiling the cost alerts schema: %w", err)
	}
	return compiled, nil
})

// FromMetadata reads the cost alerts out of a whole project metadata document.
// Metadata without the member is not an error: the project is alerted on by
// the default factor alone. The second result says whether the metadata
// carries the member at all: a member that is there and refused comes back as
// true beside the *InvalidError, and metadata that is not JSON is a decoding
// error.
//
// Beside the schema, an amount of zero is refused at its location with the
// message "must be greater than 0", which a pattern over a string cannot state.
// A share or a factor is checked again as the float64 it is read into: the
// schema compares the decimal as written, and the float64 it rounds to can land
// on a bound the schema excludes.
func FromMetadata(metadata []byte) (Config, bool, error) {
	if len(metadata) == 0 {
		return Config{}, false, nil
	}

	var members map[string]json.RawMessage
	if err := json.Unmarshal(metadata, &members); err != nil {
		return Config{}, false, fmt.Errorf("decoding the project metadata: %w", err)
	}
	member, ok := members[MetadataKey]
	if !ok {
		return Config{}, false, nil
	}

	config, err := parse(member)
	return config, true, err
}

// parse holds the member to the schema and returns what it spells.
func parse(member []byte) (Config, error) {
	compiled, err := schema()
	if err != nil {
		return Config{}, err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(member))
	if err != nil {
		return Config{}, fmt.Errorf("decoding the cost alerts: %w", err)
	}
	if err := compiled.Validate(value); err != nil {
		var invalid *jsonschema.ValidationError
		if errors.As(err, &invalid) {
			return Config{}, &InvalidError{Violations: appendLeaves(nil, invalid.DetailedOutput(), "")}
		}
		return Config{}, fmt.Errorf("validating the cost alerts: %w", err)
	}

	var doc struct {
		Budget *struct {
			Amount    decimal.Decimal            `json:"amount"`
			WarnAt    []float64                  `json:"warn_at"`
			Overrides map[string]decimal.Decimal `json:"overrides"`
		} `json:"budget"`
		AnomalyFactor *float64 `json:"anomaly_factor"`
	}
	if err := json.Unmarshal(member, &doc); err != nil {
		return Config{}, fmt.Errorf("reading the cost alerts: %w", err)
	}

	var violations []Violation
	if f := doc.AnomalyFactor; f != nil && !(*f > MinAnomalyFactor && *f <= MaxAnomalyFactor) {
		violations = append(violations, Violation{
			Location: "/anomaly_factor",
			Message:  fmt.Sprintf("must be above %g and at most %g", MinAnomalyFactor, MaxAnomalyFactor),
		})
	}
	if doc.Budget != nil {
		if doc.Budget.Amount.IsZero() {
			violations = append(violations, Violation{Location: "/budget/amount", Message: "must be greater than 0"})
		}
		for i, share := range doc.Budget.WarnAt {
			if !(share > 0 && share < 1) {
				violations = append(violations, Violation{
					Location: "/budget/warn_at/" + strconv.Itoa(i), Message: "must be above 0 and below 1",
				})
			}
		}
		for _, month := range slices.Sorted(maps.Keys(doc.Budget.Overrides)) {
			if doc.Budget.Overrides[month].IsZero() {
				violations = append(violations, Violation{
					Location: "/budget/overrides/" + month, Message: "must be greater than 0",
				})
			}
		}
	}
	if len(violations) > 0 {
		return Config{}, &InvalidError{Violations: violations}
	}

	config := Config{AnomalyFactor: doc.AnomalyFactor}
	if doc.Budget == nil {
		return config, nil
	}
	// Two shares the schema tells apart can round to one float64, and the
	// gauges carry that one share once.
	slices.Sort(doc.Budget.WarnAt)
	doc.Budget.WarnAt = slices.Compact(doc.Budget.WarnAt)
	config.Budget = &Budget{Amount: doc.Budget.Amount, WarnAt: doc.Budget.WarnAt, Overrides: doc.Budget.Overrides}
	return config, nil
}

// appendLeaves appends the leaves of one output unit to the violations. Only
// a leaf names a defect; a unit with children says no more than that something
// below it is wrong. It is the walk internal/core/adjustment does, with two
// additions. A unit below a propertyNames keyword is located at the object
// holding the names, derived from the keyword location: propertyNames
// validates a name as an instance of its own, and the validator hands that
// unit the empty pointer or, depending on map order, the location of a
// sibling member. Any other unit whose location does not lie below its
// parent's is located at the parent.
func appendLeaves(violations []Violation, unit *jsonschema.OutputUnit, parent string) []Violation {
	location := unit.InstanceLocation
	if before, _, ok := strings.Cut(unit.KeywordLocation+"/", "/propertyNames/"); ok {
		location = instanceOfKeywordPath(before)
	} else if !strings.HasPrefix(location, parent) {
		location = parent
	}
	if len(unit.Errors) == 0 {
		return append(violations, Violation{
			Location: location,
			Message:  unit.Error.String(),
		})
	}
	for i := range unit.Errors {
		violations = appendLeaves(violations, &unit.Errors[i], location)
	}
	return violations
}

// instanceOfKeywordPath maps a keyword location such as
// "/properties/budget/$ref/properties/overrides" to the instance location it
// validates, "/budget/overrides": each properties/<name> step is one step into
// the instance. The schema reaches a propertyNames keyword through properties
// and $ref alone.
func instanceOfKeywordPath(keyword string) string {
	segments := strings.Split(strings.TrimPrefix(keyword, "/"), "/")
	var b strings.Builder
	for i := 0; i < len(segments); i++ {
		if segments[i] == "properties" && i+1 < len(segments) {
			b.WriteString("/" + segments[i+1])
			i++
		}
	}
	return b.String()
}
