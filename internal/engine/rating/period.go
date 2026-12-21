package rating

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/source"
)

// ErrUnpriced is what RatePeriod returns for a platform and resource type the
// model does not price.
var ErrUnpriced = errors.New("the pricing model does not price this resource type")

// UnreadableError names the usage fields no quantity could be read from,
// sorted. RatePeriod returns it where Rate would bill such a field at zero and
// count it in Result.Unreadable.
type UnreadableError struct {
	Fields []string
}

// Error names the fields.
func (e *UnreadableError) Error() string {
	return fmt.Sprintf("the usage fields %s hold no value a quantity can be read from",
		strings.Join(e.Fields, ", "))
}

// UnpricedTypeError names the type a dimension priced by type holds no price
// for, empty where the size carries none. RatePeriod returns it where Rate
// would bill such a dimension at zero and count the type in
// Result.UnpricedTypes.
type UnpricedTypeError struct {
	Type string
}

// Error names the type.
func (e *UnpricedTypeError) Error() string {
	if e.Type == "" {
		return "the resource type is priced by type, and the size carries none"
	}
	return fmt.Sprintf("the pricing model names no price for the type %q", e.Type)
}

// RatePeriod rates one resource of platform and resourceType that holds state
// and size over the whole of [periodFrom, periodTo). The draft is the one
// metering.PeriodDraft builds and the amounts are the ones Rate computes, so
// the record is what a run rates for the same resource over the same period.
//
// The error of metering.PeriodDraft is returned unchanged, a
// *metering.ReservedFieldError among them. A resource type the model does not
// price is ErrUnpriced, a size holding a value no quantity reads from is a
// *UnreadableError, and a type a dimension priced by type does not name is a
// *UnpricedTypeError: a run bills each of them at zero and names it in its
// stats, and a single resource has no stats to name it in.
func RatePeriod(model pricing.Model, platform, resourceType, state string,
	size map[string]any, periodFrom, periodTo time.Time,
) (RecordRating, error) {
	draft, err := metering.PeriodDraft(state, size, periodFrom, periodTo)
	if err != nil {
		return RecordRating{}, err
	}

	result := Rate(model, []metering.ResourceUsage{{
		Resource: source.Resource{Platform: platform, ResourceType: resourceType},
		Drafts:   []metering.UsageDraft{draft},
	}})
	if len(result.Unpriced) > 0 {
		return RecordRating{}, ErrUnpriced
	}
	if len(result.Unreadable) > 0 {
		fields := make([]string, 0, len(result.Unreadable))
		for _, unreadable := range result.Unreadable {
			fields = append(fields, unreadable.Field)
		}
		return RecordRating{}, &UnreadableError{Fields: fields}
	}
	if len(result.UnpricedTypes) > 0 {
		return RecordRating{}, &UnpricedTypeError{Type: result.UnpricedTypes[0].Type}
	}
	return result.Resources[0].Records[0], nil
}
