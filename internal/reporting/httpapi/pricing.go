package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/metering"
	"github.com/b42labs/tally/internal/engine/period"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/rating"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// The details the pricing operations answer with. Each is the same sentence
// for every request it answers, so two refusals of one kind are identical byte
// for byte whatever made them.
const (
	// noPricingDetail answers both pricing operations of a deployment that
	// sets no TALLY_REPORTING_ENGINE_DB_URL.
	noPricingDetail = "this deployment serves no pricing model"
	// noPricingModelDetail answers a billing month no stored version prices.
	noPricingModelDetail = "no pricing model is valid for this period"
	// pricingDetail answers every failure of the engine database a caller can
	// do nothing about, an unreachable database, a missing grant and a stored
	// model the engine cannot read included.
	pricingDetail = "the pricing model could not be read"
	// unpricedDetail answers an estimate of a resource type the model does not
	// price on the platform.
	unpricedDetail = "the pricing model does not price this resource type"
	// unpricedTypeDetail answers an estimate whose usage carries no type, or one
	// the model names no price for, where the type selects the price.
	unpricedTypeDetail = "the pricing model does not price this type"
	// estimateUsageDetail answers an estimate whose usage holds a value the
	// rating cannot bill: a field the engine derives, a value no quantity is
	// read from, or a negative quantity.
	estimateUsageDetail = "the usage holds a value the engine cannot rate"
	// noPeriodDetail answers an instant whose UTC billing month starts or ends
	// outside the years 0000 to 9999, the years the contract's date-time
	// writes: an offset carries an instant of 9999 or 0000 past them in UTC,
	// and December 9999 ends on 10000-01-01.
	noPeriodDetail = "the instant lies in no billing month this API can answer for"
)

// servesPricing reports whether this deployment reads the pricing model at
// all, and answers the request 404 when it does not, the way servesRatedCost
// answers the rated cost operations.
func (s *server) servesPricing(w http.ResponseWriter) bool {
	if s.costs == nil {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", noPricingDetail)
		return false
	}
	return true
}

// pricingModelAt resolves at, or the server clock where at is nil, to the UTC
// calendar month it falls in, and reads the model that rates that billing
// period. Where it cannot, it answers the request and ok is false. loc is where
// the request carries at, for the field error of an instant no month is named
// for.
func (s *server) pricingModelAt(w http.ResponseWriter, r *http.Request, at *time.Time, loc string) (
	model pricing.Model, periodFrom, periodTo time.Time, ok bool,
) {
	ctx := r.Context()

	instant := s.now()
	if at != nil {
		instant = *at
	}
	periodFrom, periodTo, err := period.Parse(period.Format(instant))
	// The answer carries both bounds of the period, and time.Time.MarshalJSON
	// refuses a year past 9999, so December 9999 is refused here as well.
	if err != nil || periodTo.Year() > 9999 {
		problem.Write(w, http.StatusBadRequest, problem.TypeValidation, "Validation failed", noPeriodDetail,
			problem.FieldError{Loc: loc, Msg: "lies in a billing month that starts or ends outside the years 0000 to 9999 in UTC"})
		return pricing.Model{}, time.Time{}, time.Time{}, false
	}

	model, err = s.costs.PricingModel(ctx, periodFrom)
	switch {
	case errors.Is(err, pricing.ErrNoModel):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", noPricingModelDetail)
		return pricing.Model{}, time.Time{}, time.Time{}, false
	case err != nil:
		writeInternal(ctx, w, "reading the pricing model", err, pricingDetail)
		return pricing.Model{}, time.Time{}, time.Time{}, false
	}
	return model, periodFrom, periodTo, true
}

// GetPricingRates answers the rates of the model that rates one billing
// period, every platform and resource type of it or the ones the filters name.
func (s *server) GetPricingRates(w http.ResponseWriter, r *http.Request, params GetPricingRatesParams) {
	if !s.servesPricing(w) {
		return
	}
	model, periodFrom, periodTo, ok := s.pricingModelAt(w, r, params.At, "query.at")
	if !ok {
		return
	}

	writeJSON(w, PricingRates{
		PricingVersion: model.Version,
		ValidFrom:      model.ValidFrom.UTC(),
		Currency:       model.Currency,
		PeriodFrom:     periodFrom,
		PeriodTo:       periodTo,
		ResourceTypes:  pricedResourceTypes(model, params.Platform, params.ResourceType),
	})
}

// pricedResourceTypes renders a model the way the console's catalog page
// does: platforms sorted, resource types sorted inside a platform, dimensions
// in the order of the model. A filter left nil matches everything, and the
// slice is empty, never nil, when the filters match nothing.
func pricedResourceTypes(model pricing.Model, platform, resourceType *string) []PricedResourceType {
	types := []PricedResourceType{}
	for _, p := range slices.Sorted(maps.Keys(model.Pricing)) {
		if platform != nil && *platform != p {
			continue
		}
		entries := model.Pricing[p]
		for _, rt := range slices.Sorted(maps.Keys(entries)) {
			if resourceType != nil && *resourceType != rt {
				continue
			}
			entry := entries[rt]
			dimensions := make([]PricedDimension, len(entry.Dimensions))
			for i, dimension := range entry.Dimensions {
				dimensions[i] = pricedDimension(dimension)
			}
			types = append(types, PricedResourceType{
				Platform:       p,
				ResourceType:   rt,
				Dimensions:     dimensions,
				StateModifiers: stateModifiers(entry.StateModifiers),
				TypeModifiers:  priceModifiers(entry.TypeModifiers),
			})
		}
	}
	return types
}

// pricedDimension carries the price the dimension's type quotes and leaves the
// other ones out: a counter has no price per hour, a time gauge none per unit,
// and a time gauge priced by type no price that holds for every type.
func pricedDimension(dimension pricing.Dimension) PricedDimension {
	priced := PricedDimension{Metric: dimension.Metric, Type: PricedDimensionType(dimension.Type)}
	switch dimension.Type {
	case pricing.TypeTimeGauge:
		if dimension.PricePerUnitHourByType != nil {
			prices := typePrices(dimension.PricePerUnitHourByType)
			priced.PricePerUnitHourByType = &prices
		} else {
			price := money.NewExact(dimension.PricePerUnitHour)
			priced.PricePerUnitHour = &price
		}
	case pricing.TypeCounter:
		price := money.NewExact(dimension.PricePerUnit)
		priced.PricePerUnit = &price
	}
	return priced
}

// typePrices sorts the prices of a dimension priced by type by name.
func typePrices(prices map[string]decimal.Decimal) []TypePrice {
	sorted := make([]TypePrice, 0, len(prices))
	for _, name := range slices.Sorted(maps.Keys(prices)) {
		sorted = append(sorted, TypePrice{Name: name, PricePerUnitHour: money.NewExact(prices[name])})
	}
	return sorted
}

// priceModifiers sorts a modifier map by name. It is empty, never nil, where
// the model sets none.
func priceModifiers(factors map[string]decimal.Decimal) []PriceModifier {
	modifiers := make([]PriceModifier, 0, len(factors))
	for _, name := range slices.Sorted(maps.Keys(factors)) {
		modifiers = append(modifiers, PriceModifier{Name: name, Factor: money.NewExact(factors[name])})
	}
	return modifiers
}

// stateModifiers is priceModifiers at the four places rating.rateDraft rounds
// a state modifier to before it bills anything at it, so a factor read off the
// rates is the one an estimate and a statement apply. A type modifier is
// billed as the model carries it and goes through priceModifiers alone.
func stateModifiers(factors map[string]decimal.Decimal) []PriceModifier {
	modifiers := priceModifiers(factors)
	for i, modifier := range modifiers {
		modifiers[i].Factor = money.NewExact(money.RoundQuantity(modifier.Factor.Decimal))
	}
	return modifiers
}

// EstimatePrice answers what one resource costs over one whole billing period
// at the rates of the model that rates it. The draft and the amounts come from
// metering and rating, through rating.RatePeriod, so the estimate is what a
// run rates for the same resource.
func (s *server) EstimatePrice(w http.ResponseWriter, r *http.Request) {
	if !s.servesPricing(w) {
		return
	}
	ctx := r.Context()

	// The usage is decoded with every number as its text, which QuantityOf
	// reads within its bounds rather than through a float64.
	var body EstimateRequest
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil {
		// The validator's date-time takes instants Go's RFC 3339 parser
		// refuses, a second of 60 among them, and at is the only member parsed
		// as a time. Such an at is the caller's, as writeBindingProblem has it
		// for the same value in a query.
		var parseErr *time.ParseError
		if errors.As(err, &parseErr) {
			problem.Write(w, http.StatusBadRequest, problem.TypeValidation, "Validation failed", contractDetail,
				problem.FieldError{Loc: "body.at", Msg: "does not match the contract"})
			return
		}
		// Anything else passed the validator's check against the contract, so
		// a failure now is this service disagreeing with itself rather than a
		// caller error.
		writeInternal(ctx, w, "decoding an estimate request the contract accepted", err,
			"the estimate request could not be read")
		return
	}

	model, periodFrom, periodTo, ok := s.pricingModelAt(w, r, body.At, "body.at")
	if !ok {
		return
	}

	state := ""
	if body.State != nil {
		state = *body.State
	}
	usage := map[string]any{}
	if body.Usage != nil {
		usage = *body.Usage
	}
	rated, err := rating.RatePeriod(model, body.Platform, body.ResourceType, state, usage, periodFrom, periodTo)
	if err != nil {
		writeEstimateError(ctx, w, err)
		return
	}

	// A negative quantity is rated like any other, into a negative amount,
	// which is no price a client orders at.
	var negative []problem.FieldError
	for _, amount := range rated.Amounts {
		if amount.Quantity.IsNegative() {
			negative = append(negative, problem.FieldError{Loc: "body.usage." + amount.Metric, Msg: "is negative"})
		}
	}
	if len(negative) > 0 {
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeValidation,
			"Validation failed", estimateUsageDetail, negative...)
		return
	}

	// The amounts are rounded per dimension, so the total is their plain sum,
	// the rule a statement totals its line items by.
	dimensions := make([]EstimateDimension, len(rated.Amounts))
	total := decimal.Zero
	for i, amount := range rated.Amounts {
		dimensions[i] = EstimateDimension{
			Metric:   amount.Metric,
			Quantity: money.NewQuantity(amount.Quantity),
			Amount:   money.NewAmount(amount.Amount),
		}
		total = total.Add(amount.Amount)
	}
	writeJSON(w, Estimate{
		Platform:       body.Platform,
		ResourceType:   body.ResourceType,
		State:          body.State,
		PricingVersion: model.Version,
		Currency:       model.Currency,
		PeriodFrom:     periodFrom,
		PeriodTo:       periodTo,
		StateModifier:  money.NewQuantity(rated.StateModifier),
		Dimensions:     dimensions,
		Total:          money.NewAmount(total),
	})
}

// writeEstimateError answers what rating one resource refused. The four
// refusals a request can cause are 422s with the place in the body at fault;
// anything else is logged against the request and answered 500.
func writeEstimateError(ctx context.Context, w http.ResponseWriter, err error) {
	var reserved *metering.ReservedFieldError
	var unreadable *rating.UnreadableError
	var unpricedType *rating.UnpricedTypeError
	switch {
	case errors.Is(err, rating.ErrUnpriced):
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeValidation, "Validation failed", unpricedDetail,
			problem.FieldError{Loc: "body.resource_type", Msg: "is not priced on this platform"})
	case errors.As(err, &reserved):
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeValidation, "Validation failed", estimateUsageDetail,
			problem.FieldError{Loc: "body.usage." + reserved.Field, Msg: "is derived by the engine and cannot be sent"})
	case errors.As(err, &unreadable):
		fields := make([]problem.FieldError, len(unreadable.Fields))
		for i, field := range unreadable.Fields {
			fields[i] = problem.FieldError{Loc: "body.usage." + field, Msg: "holds no value the engine can rate"}
		}
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeValidation, "Validation failed",
			estimateUsageDetail, fields...)
	case errors.As(err, &unpricedType):
		problem.Write(w, http.StatusUnprocessableEntity, problem.TypeValidation, "Validation failed", unpricedTypeDetail,
			problem.FieldError{Loc: "body.usage.type", Msg: "names no type this dimension prices"})
	default:
		writeInternal(ctx, w, "rating an estimate", err, "the estimate could not be computed")
	}
}
