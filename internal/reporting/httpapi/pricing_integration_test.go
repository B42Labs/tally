package httpapi

// This file drives the two pricing operations through the full router, over a
// reporting database for the tokens and an engine database the router reads as
// tally_reporting, holding the pricing model the repository ships. The router's
// clock is pinned to the middle of March 2026, the month every amount below is
// computed over unless a case names another. Every 200 is validated against
// the contract.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/engine/pricing"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginesqlcgen "github.com/b42labs/tally/internal/engine/store/sqlcgen"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// pricingNow is the instant the router's clock is pinned to.
var pricingNow = time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)

// The paths of the two operations.
const (
	ratesPath     = "/api/v1/pricing/rates"
	estimatesPath = "/api/v1/pricing/estimates"
)

// The bodies the estimate cases send: the m1.large of the worked examples, a
// floating IP, and an unpriced type.
const (
	instanceEstimate = `{"platform":"openstack","resource_type":"instance","state":"active",` +
		`"usage":{"vcpus":4,"ram_gb":8,"disk_gb":80,"flavor":"m1.large"},"at":"2026-03-15T12:00:00Z"}`
	floatingIPEstimate = `{"platform":"openstack","resource_type":"floating_ip","at":"2026-03-15T12:00:00Z"}`
)

// pricingRates is the answer of the rates operation, every number as the text
// it was sent with.
type pricingRates struct {
	PricingVersion string `json:"pricing_version"`
	ValidFrom      string `json:"valid_from"`
	Currency       string `json:"currency"`
	PeriodFrom     string `json:"period_from"`
	PeriodTo       string `json:"period_to"`
	ResourceTypes  []struct {
		Platform     string `json:"platform"`
		ResourceType string `json:"resource_type"`
		Dimensions   []struct {
			Metric                 string       `json:"metric"`
			Type                   string       `json:"type"`
			PricePerUnitHour       *json.Number `json:"price_per_unit_hour"`
			PricePerUnitHourByType []typePrice  `json:"price_per_unit_hour_by_type"`
			PricePerUnit           *json.Number `json:"price_per_unit"`
		} `json:"dimensions"`
		StateModifiers []priceModifier `json:"state_modifiers"`
		TypeModifiers  []priceModifier `json:"type_modifiers"`
	} `json:"resource_types"`
}

// typePrice is one price per type of a rates answer.
type typePrice struct {
	Name             string      `json:"name"`
	PricePerUnitHour json.Number `json:"price_per_unit_hour"`
}

// priceModifier is one modifier of a rates answer.
type priceModifier struct {
	Name   string      `json:"name"`
	Factor json.Number `json:"factor"`
}

// estimate is the answer of the estimate operation, every number as the text
// it was sent with.
type estimate struct {
	Platform       string      `json:"platform"`
	ResourceType   string      `json:"resource_type"`
	State          *string     `json:"state"`
	PricingVersion string      `json:"pricing_version"`
	Currency       string      `json:"currency"`
	PeriodFrom     string      `json:"period_from"`
	PeriodTo       string      `json:"period_to"`
	StateModifier  json.Number `json:"state_modifier"`
	Dimensions     []struct {
		Metric   string      `json:"metric"`
		Quantity json.Number `json:"quantity"`
		Amount   json.Number `json:"amount"`
	} `json:"dimensions"`
	Total json.Number `json:"total"`
}

// amounts renders the dimensions of an estimate as metric=amount pairs.
func (e estimate) amounts() string {
	parts := make([]string, len(e.Dimensions))
	for i, d := range e.Dimensions {
		parts[i] = d.Metric + "=" + d.Amount.String()
	}
	return strings.Join(parts, " ")
}

// pricingAPI is the router the cases call and the token of the lowest role.
type pricingAPI struct {
	api
	project string
}

// rates asks for the rates under query with token and validates a 200
// against the contract.
func (a pricingAPI) rates(t *testing.T, token, query string) *httptest.ResponseRecorder {
	t.Helper()

	path := ratesPath + query
	rec := a.call(t, http.MethodGet, path, token, nil)
	if rec.Code == http.StatusOK {
		assertMatchesContractFor(t, http.MethodGet, path, rec)
	}
	return rec
}

// estimate posts body with token and validates a 200 against the contract.
func (a pricingAPI) estimate(t *testing.T, token, body string) *httptest.ResponseRecorder {
	t.Helper()

	rec := a.call(t, http.MethodPost, estimatesPath, token, []byte(body))
	if rec.Code == http.StatusOK {
		assertMatchesContractFor(t, http.MethodPost, estimatesPath, rec)
	}
	return rec
}

// ratesOf decodes a 200 of the rates operation.
func ratesOf(t *testing.T, rec *httptest.ResponseRecorder) pricingRates {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var got pricingRates
	numbers(t, rec.Body.Bytes(), &got)
	return got
}

// estimateOf decodes a 200 of the estimate operation.
func estimateOf(t *testing.T, rec *httptest.ResponseRecorder) estimate {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var got estimate
	numbers(t, rec.Body.Bytes(), &got)
	return got
}

// assertFieldError checks that a refusal names one field error, at loc, and
// with msg where msg is not empty.
func assertFieldError(t *testing.T, rec *httptest.ResponseRecorder, loc, msg string) {
	t.Helper()

	var body struct {
		Errors []problem.FieldError `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the body %q: %v", rec.Body.String(), err)
	}
	if len(body.Errors) != 1 || body.Errors[0].Loc != loc || (msg != "" && body.Errors[0].Msg != msg) {
		t.Errorf("errors = %+v, want one at %s saying %q", body.Errors, loc, msg)
	}
}

// assertFieldErrors checks that a refusal names exactly want, in its order.
func assertFieldErrors(t *testing.T, rec *httptest.ResponseRecorder, want []problem.FieldError) {
	t.Helper()

	var body struct {
		Errors []problem.FieldError `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the body %q: %v", rec.Body.String(), err)
	}
	if !slices.Equal(body.Errors, want) {
		t.Errorf("errors = %+v, want %+v", body.Errors, want)
	}
}

// shippedModel is pricing/2026-03.yaml, the model the repository ships.
func shippedModel(t *testing.T) string {
	t.Helper()

	return string(readFile(t, "../../../pricing/2026-03.yaml"))
}

// importModel imports a pricing model document into the engine database as
// the owner, the way tally-engine pricing import does.
func importModel(t *testing.T, engine enginestoretest.DB, document string) {
	t.Helper()

	model, doc, err := pricing.Parse([]byte(document))
	if err != nil {
		t.Fatalf("parsing the pricing model: %v", err)
	}
	if _, err := pricing.Import(t.Context(), enginesqlcgen.New(engine.Store.Pool()), model, doc); err != nil {
		t.Fatalf("importing the pricing model %s: %v", model.Version, err)
	}
}

func TestPricing(t *testing.T) {
	f := newCostFixture(t)
	importModel(t, f.engine, shippedModel(t))
	clock := func() time.Time { return pricingNow }
	a := pricingAPI{api: newCostAPIAt(t, f.store, f.costs, &lockedBuffer{}, clock)}
	_, a.project = seedAPIToken(t, f.queries, auth.RoleProject, []uuid.UUID{uuid.New()})

	t.Run("serves the rates of March to a project token", func(t *testing.T) {
		got := ratesOf(t, a.rates(t, a.project, "?at=2026-03-15T12:00:00Z"))

		if got.PricingVersion != "2026-03" || got.ValidFrom != "2026-03-01T00:00:00Z" || got.Currency != "EUR" ||
			got.PeriodFrom != "2026-03-01T00:00:00Z" || got.PeriodTo != "2026-04-01T00:00:00Z" {
			t.Errorf("rates = %s valid from %s, %s [%s, %s), want 2026-03 valid from March 1, EUR over March",
				got.PricingVersion, got.ValidFrom, got.Currency, got.PeriodFrom, got.PeriodTo)
		}
		names := make([]string, len(got.ResourceTypes))
		for i, entry := range got.ResourceTypes {
			names[i] = entry.Platform + "/" + entry.ResourceType
		}
		want := []string{
			"gardener/shoot", "harbor/repository", "hetzner/server", "ionos/server",
			"openstack/baremetal_server", "openstack/bucket", "openstack/floating_ip", "openstack/instance",
			"openstack/share", "openstack/volume", "openstack/volume_backup", "openstack/volume_snapshot",
			"stackit/server",
		}
		if !slices.Equal(names, want) {
			t.Errorf("resource types = %v, want %v", names, want)
		}
	})

	t.Run("lists the dimensions in model order and the modifiers by name", func(t *testing.T) {
		got := ratesOf(t, a.rates(t, a.project, "?platform=openstack&resource_type=instance"))
		if len(got.ResourceTypes) != 1 {
			t.Fatalf("resource types = %d, want the instance alone", len(got.ResourceTypes))
		}
		instance := got.ResourceTypes[0]

		var dimensions []string
		for _, d := range instance.Dimensions {
			hour, unit := "-", "-"
			if d.PricePerUnitHour != nil {
				hour = d.PricePerUnitHour.String()
			}
			if d.PricePerUnit != nil {
				unit = d.PricePerUnit.String()
			}
			dimensions = append(dimensions, fmt.Sprintf("%s %s %s %s", d.Metric, d.Type, hour, unit))
		}
		want := []string{
			"vcpus time_gauge 0.02 -",
			"ram_gb time_gauge 0.005 -",
			"disk_gb time_gauge 0.001 -",
			"egress_gb counter - 0.09",
		}
		if !slices.Equal(dimensions, want) {
			t.Errorf("dimensions = %q, want %q", dimensions, want)
		}
		wantModifiers := []priceModifier{{Name: "shelved", Factor: "0"}, {Name: "shutoff", Factor: "0.5"}}
		if !slices.Equal(instance.StateModifiers, wantModifiers) {
			t.Errorf("state modifiers = %v, want %v", instance.StateModifiers, wantModifiers)
		}
		if instance.TypeModifiers == nil || len(instance.TypeModifiers) != 0 {
			t.Errorf("type modifiers = %#v, want the empty list", instance.TypeModifiers)
		}
	})

	t.Run("lists the prices per type of a bare-metal server", func(t *testing.T) {
		rec := a.rates(t, a.project, "?platform=openstack&resource_type=baremetal_server")
		got := ratesOf(t, rec)
		if len(got.ResourceTypes) != 1 || len(got.ResourceTypes[0].Dimensions) != 1 {
			t.Fatalf("resource types = %+v, want the bare-metal server with one dimension", got.ResourceTypes)
		}

		count := got.ResourceTypes[0].Dimensions[0]
		if count.Metric != "count" || count.Type != "time_gauge" {
			t.Errorf("dimension = %s %s, want count time_gauge", count.Metric, count.Type)
		}
		want := []typePrice{{Name: "bm1.gpu", PricePerUnitHour: "12.5"}}
		if !slices.Equal(count.PricePerUnitHourByType, want) {
			t.Errorf("price_per_unit_hour_by_type = %v, want %v", count.PricePerUnitHourByType, want)
		}
		if count.PricePerUnitHour != nil || count.PricePerUnit != nil {
			t.Errorf("the dimension carries %v and %v, want no price beside the ones per type",
				count.PricePerUnitHour, count.PricePerUnit)
		}

		// Every other dimension of the model carries one price, and an empty
		// list beside it would read as a dimension without any.
		for _, entry := range ratesOf(t, a.rates(t, a.project, "")).ResourceTypes {
			for _, dimension := range entry.Dimensions {
				if entry.ResourceType != "baremetal_server" && dimension.PricePerUnitHourByType != nil {
					t.Errorf("%s/%s %s carries price_per_unit_hour_by_type, want the member left out",
						entry.Platform, entry.ResourceType, dimension.Metric)
				}
			}
		}
	})

	t.Run("answers empty modifier lists rather than null", func(t *testing.T) {
		got := ratesOf(t, a.rates(t, a.project, "?platform=openstack&resource_type=floating_ip"))
		if len(got.ResourceTypes) != 1 {
			t.Fatalf("resource types = %d, want the floating IP alone", len(got.ResourceTypes))
		}
		entry := got.ResourceTypes[0]
		if entry.StateModifiers == nil || len(entry.StateModifiers) != 0 ||
			entry.TypeModifiers == nil || len(entry.TypeModifiers) != 0 {
			t.Errorf("modifiers = %#v %#v, want two empty lists", entry.StateModifiers, entry.TypeModifiers)
		}
	})

	t.Run("filters by platform and resource type", func(t *testing.T) {
		got := ratesOf(t, a.rates(t, a.project, "?platform=openstack&resource_type=volume"))
		if len(got.ResourceTypes) != 1 || got.ResourceTypes[0].ResourceType != "volume" {
			t.Errorf("resource types = %+v, want the volume alone", got.ResourceTypes)
		}

		servers := ratesOf(t, a.rates(t, a.project, "?resource_type=server"))
		names := make([]string, len(servers.ResourceTypes))
		for i, entry := range servers.ResourceTypes {
			names[i] = entry.Platform + "/" + entry.ResourceType
		}
		if want := []string{"hetzner/server", "ionos/server", "stackit/server"}; !slices.Equal(names, want) {
			t.Errorf("resource types = %v, want %v", names, want)
		}

		rec := a.rates(t, a.project, "?platform=nowhere")
		if got := ratesOf(t, rec); got.ResourceTypes == nil || len(got.ResourceTypes) != 0 {
			t.Errorf("resource types = %#v, want the empty list", got.ResourceTypes)
		}
		if !strings.Contains(rec.Body.String(), `"resource_types":[]`) {
			t.Errorf("body = %s, want resource_types: []", rec.Body)
		}
	})

	t.Run("resolves the instant to its UTC month", func(t *testing.T) {
		for _, tc := range []struct{ query, from string }{
			{"", "2026-03-01T00:00:00Z"},
			{"?at=2026-04-01T00:00:00Z", "2026-04-01T00:00:00Z"},
			{"?at=2026-04-01T01:00:00%2B02:00", "2026-03-01T00:00:00Z"},
		} {
			if got := ratesOf(t, a.rates(t, a.project, tc.query)); got.PeriodFrom != tc.from {
				t.Errorf("%q: period_from = %s, want %s", tc.query, got.PeriodFrom, tc.from)
			}
		}
	})

	t.Run("answers 404 for a month no version prices", func(t *testing.T) {
		rec := a.rates(t, a.project, "?at=2026-02-10T00:00:00Z")
		assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
		if got := problemDetail(t, rec); got != noPricingModelDetail {
			t.Errorf("detail = %q, want %q", got, noPricingModelDetail)
		}
	})

	t.Run("answers the rates by the role of the token", func(t *testing.T) {
		_, admin := seedAPIToken(t, f.queries, auth.RoleAdmin, nil)

		assertProblem(t, a.rates(t, "", ""), http.StatusUnauthorized, problem.TypeUnauthorized)
		for _, token := range []string{f.readAll, admin} {
			if rec := a.rates(t, token, ""); rec.Code != http.StatusOK {
				t.Errorf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
			}
		}
		assertProblem(t, a.rates(t, a.project, "?at=yesterday"), http.StatusBadRequest, problem.TypeValidation)
	})

	t.Run("estimates an active instance over March", func(t *testing.T) {
		got := estimateOf(t, a.estimate(t, a.project, instanceEstimate))

		if want := "vcpus=59.52 ram_gb=29.76 disk_gb=59.52 egress_gb=0.00"; got.amounts() != want {
			t.Errorf("amounts = %s, want %s", got.amounts(), want)
		}
		if got.Total != "148.80" || got.StateModifier != "1.0000" || got.PricingVersion != "2026-03" {
			t.Errorf("total %s, state modifier %s, version %s, want 148.80, 1.0000, 2026-03",
				got.Total, got.StateModifier, got.PricingVersion)
		}
		if got.PeriodFrom != "2026-03-01T00:00:00Z" || got.PeriodTo != "2026-04-01T00:00:00Z" {
			t.Errorf("period = [%s, %s), want March", got.PeriodFrom, got.PeriodTo)
		}
		if got.Currency != "EUR" || got.Platform != "openstack" || got.ResourceType != "instance" ||
			got.State == nil || *got.State != "active" {
			t.Errorf("estimate = %+v, want the openstack instance in state active, in EUR", got)
		}
		quantities := make([]string, len(got.Dimensions))
		for i, d := range got.Dimensions {
			quantities[i] = d.Quantity.String()
		}
		if want := []string{"4.0000", "8.0000", "80.0000", "0.0000"}; !slices.Equal(quantities, want) {
			t.Errorf("quantities = %v, want %v", quantities, want)
		}
	})

	t.Run("applies the state modifier", func(t *testing.T) {
		body := strings.Replace(instanceEstimate, `"active"`, `"shutoff"`, 1)
		got := estimateOf(t, a.estimate(t, a.project, body))
		if got.Total != "74.40" || got.StateModifier != "0.5000" {
			t.Errorf("total %s, state modifier %s, want 74.40 and 0.5000", got.Total, got.StateModifier)
		}
	})

	t.Run("estimates a floating IP without usage or state", func(t *testing.T) {
		got := estimateOf(t, a.estimate(t, a.project, floatingIPEstimate))
		if got.Total != "3.72" || len(got.Dimensions) != 1 ||
			got.Dimensions[0].Metric != "count" || got.Dimensions[0].Quantity != "1.0000" {
			t.Errorf("estimate = %+v, want a count of 1.0000 at 3.72", got)
		}
		if got.State != nil {
			t.Errorf("state = %q, want it absent", *got.State)
		}
	})

	t.Run("reads an empty usage as an absent one", func(t *testing.T) {
		absent := a.estimate(t, a.project, floatingIPEstimate)
		empty := a.estimate(t, a.project, strings.Replace(floatingIPEstimate, `"at"`, `"usage":{},"at"`, 1))
		if empty.Code != http.StatusOK || empty.Body.String() != absent.Body.String() {
			t.Errorf("an empty usage = %d %s, want the body of an absent one %s", empty.Code, empty.Body, absent.Body)
		}

		body := `{"platform":"openstack","resource_type":"instance","usage":{},"at":"2026-03-15T12:00:00Z"}`
		got := estimateOf(t, a.estimate(t, a.project, body))
		if want := "vcpus=0.00 ram_gb=0.00 disk_gb=0.00 egress_gb=0.00"; got.amounts() != want || got.Total != "0.00" {
			t.Errorf("amounts = %s, total %s, want %s and 0.00", got.amounts(), got.Total, want)
		}
	})

	t.Run("prices the month the instant names", func(t *testing.T) {
		february := strings.Replace(instanceEstimate, "2026-03-15T12:00:00Z", "2027-02-10T00:00:00Z", 1)
		got := estimateOf(t, a.estimate(t, a.project, february))
		if got.Total != "134.40" || got.PeriodTo != "2027-03-01T00:00:00Z" {
			t.Errorf("total %s up to %s, want 134.40 up to 2027-03-01T00:00:00Z", got.Total, got.PeriodTo)
		}

		clocked := strings.Replace(instanceEstimate, `,"at":"2026-03-15T12:00:00Z"`, "", 1)
		got = estimateOf(t, a.estimate(t, a.project, clocked))
		if got.Total != "148.80" || got.PeriodFrom != "2026-03-01T00:00:00Z" {
			t.Errorf("total %s from %s, want the March amounts of the pinned clock", got.Total, got.PeriodFrom)
		}

		before := strings.Replace(instanceEstimate, "2026-03-15T12:00:00Z", "2026-02-15T12:00:00Z", 1)
		rec := a.estimate(t, a.project, before)
		assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
		if got := problemDetail(t, rec); got != noPricingModelDetail {
			t.Errorf("detail = %q, want %q", got, noPricingModelDetail)
		}
	})

	// The two cases below import later versions, which rate the periods from
	// May 2026 on. No case after them expects a price of one of those periods.
	t.Run("serves the version valid at the start of the month", func(t *testing.T) {
		importModel(t, f.engine, strings.NewReplacer(
			`version: "2026-03"`, `version: "2026-04-15"`,
			`valid_from: "2026-03-01T00:00:00Z"`, `valid_from: "2026-04-15T00:00:00Z"`,
		).Replace(shippedModel(t)))

		got := ratesOf(t, a.rates(t, a.project, "?at=2026-05-10T00:00:00Z"))
		if got.PricingVersion != "2026-04-15" || got.ValidFrom != "2026-04-15T00:00:00Z" ||
			got.PeriodFrom != "2026-05-01T00:00:00Z" {
			t.Errorf("rates = %s valid from %s over the period from %s, want 2026-04-15 valid from "+
				"2026-04-15T00:00:00Z over the period from 2026-05-01T00:00:00Z",
				got.PricingVersion, got.ValidFrom, got.PeriodFrom)
		}
	})

	t.Run("publishes a state modifier at the factor an estimate bills", func(t *testing.T) {
		importModel(t, f.engine, strings.NewReplacer(
			`version: "2026-03"`, `version: "2026-06"`,
			`valid_from: "2026-03-01T00:00:00Z"`, `valid_from: "2026-06-01T00:00:00Z"`,
			`shutoff: "0.5"`, `shutoff: "0.33333"`,
		).Replace(shippedModel(t)))

		rates := ratesOf(t, a.rates(t, a.project, "?at=2026-06-10T00:00:00Z&platform=openstack&resource_type=instance"))
		if len(rates.ResourceTypes) != 1 {
			t.Fatalf("resource types = %d, want the instance alone", len(rates.ResourceTypes))
		}
		want := []priceModifier{{Name: "shelved", Factor: "0"}, {Name: "shutoff", Factor: "0.3333"}}
		if got := rates.ResourceTypes[0].StateModifiers; !slices.Equal(got, want) {
			t.Errorf("state modifiers = %v, want %v", got, want)
		}

		body := strings.NewReplacer(`"active"`, `"shutoff"`, "2026-03-15T12:00:00Z", "2026-06-10T00:00:00Z").
			Replace(instanceEstimate)
		got := estimateOf(t, a.estimate(t, a.project, body))
		if got.PricingVersion != "2026-06" || got.StateModifier != "0.3333" {
			t.Errorf("version %s, state modifier %s, want 2026-06 and 0.3333", got.PricingVersion, got.StateModifier)
		}
	})

	t.Run("refuses an unpriced resource type", func(t *testing.T) {
		body := `{"platform":"openstack","resource_type":"image","at":"2026-03-15T12:00:00Z"}`
		rec := a.estimate(t, a.project, body)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeValidation)
		assertFieldError(t, rec, "body.resource_type", "is not priced on this platform")
		if got := problemDetail(t, rec); got != unpricedDetail {
			t.Errorf("detail = %q, want %q", got, unpricedDetail)
		}
	})

	t.Run("estimates a bare-metal server at the price of its type", func(t *testing.T) {
		got := estimateOf(t, a.estimate(t, a.project,
			`{"platform":"openstack","resource_type":"baremetal_server","state":"shutoff",`+
				`"usage":{"type":"bm1.gpu"},"at":"2026-03-15T12:00:00Z"}`))
		if got.amounts() != "count=9300.00" || got.Total != "9300.00" {
			t.Errorf("estimate = %s in total %s, want 744 hours at 12.50", got.amounts(), got.Total)
		}
	})

	t.Run("refuses a type the model does not price", func(t *testing.T) {
		for _, usage := range []string{`{"type":"bm1.hpc"}`, `{"type":null}`, `{}`} {
			rec := a.estimate(t, a.project,
				`{"platform":"openstack","resource_type":"baremetal_server","usage":`+usage+`}`)
			assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeValidation)
			assertFieldErrors(t, rec, []problem.FieldError{
				{Loc: "body.usage.type", Msg: "names no type this dimension prices"},
			})
			if got := problemDetail(t, rec); got != unpricedTypeDetail {
				t.Errorf("%s: detail = %q, want %q", usage, got, unpricedTypeDetail)
			}
		}
	})

	t.Run("refuses a usage the engine cannot rate", func(t *testing.T) {
		const (
			derived    = "is derived by the engine and cannot be sent"
			unreadable = "holds no value the engine can rate"
			negative   = "is negative"
		)
		for _, tc := range []struct {
			usage string
			want  []problem.FieldError
		}{
			{`{"minutes":1}`, []problem.FieldError{{Loc: "body.usage.minutes", Msg: derived}}},
			{`{"count":1}`, []problem.FieldError{{Loc: "body.usage.count", Msg: derived}}},
			{`{"vcpus":"m1.large"}`, []problem.FieldError{{Loc: "body.usage.vcpus", Msg: unreadable}}},
			// Unreadable fields are named in the order of their names.
			{`{"vcpus":"m1.large","ram_gb":"big"}`, []problem.FieldError{
				{Loc: "body.usage.ram_gb", Msg: unreadable}, {Loc: "body.usage.vcpus", Msg: unreadable},
			}},
			{`{"vcpus":-1}`, []problem.FieldError{{Loc: "body.usage.vcpus", Msg: negative}}},
			// Negative quantities are named in the order of the model's dimensions.
			{`{"ram_gb":-2,"vcpus":-1}`, []problem.FieldError{
				{Loc: "body.usage.vcpus", Msg: negative}, {Loc: "body.usage.ram_gb", Msg: negative},
			}},
		} {
			body := `{"platform":"openstack","resource_type":"instance","usage":` + tc.usage + `}`
			rec := a.estimate(t, a.project, body)
			assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeValidation)
			assertFieldErrors(t, rec, tc.want)
			if got := problemDetail(t, rec); got != estimateUsageDetail {
				t.Errorf("%s: detail = %q, want %q", tc.usage, got, estimateUsageDetail)
			}
		}
	})

	t.Run("refuses a body the contract does not describe", func(t *testing.T) {
		members := make([]string, 33)
		for i := range members {
			members[i] = fmt.Sprintf(`"m%d":1`, i)
		}
		for _, body := range []string{
			`{"resource_type":"instance"}`,
			`{"platform":"openstack","resource_type":"instance","flavor":"m1.large"}`,
			`{"platform":"openstack","resource_type":"instance","usage":{` + strings.Join(members, ",") + `}}`,
		} {
			assertProblem(t, a.estimate(t, a.project, body), http.StatusBadRequest, problem.TypeValidation)
		}
		assertProblem(t, a.estimate(t, "", floatingIPEstimate), http.StatusUnauthorized, problem.TypeUnauthorized)
	})

	t.Run("refuses an instant whose UTC month does not end by the year 9999", func(t *testing.T) {
		// The first lies in January 10000 in UTC, the second in December 9999,
		// which ends on 10000-01-01.
		for _, at := range []string{"9999-12-31T23:00:00-02:00", "9999-12-15T00:00:00Z"} {
			rec := a.rates(t, a.project, "?at="+at)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			assertFieldError(t, rec, "query.at", "")
			if got := problemDetail(t, rec); got != noPeriodDetail {
				t.Errorf("%s: detail = %q, want %q", at, got, noPeriodDetail)
			}

			body := strings.Replace(floatingIPEstimate, "2026-03-15T12:00:00Z", at, 1)
			rec = a.estimate(t, a.project, body)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			assertFieldError(t, rec, "body.at", "")
			if got := problemDetail(t, rec); got != noPeriodDetail {
				t.Errorf("%s: detail = %q, want %q", at, got, noPeriodDetail)
			}
		}
	})

	t.Run("refuses an instant the contract takes and RFC 3339 does not", func(t *testing.T) {
		// The validator takes a second of 60 for a leap second, which Go's
		// RFC 3339 parser refuses.
		body := strings.Replace(floatingIPEstimate, "2026-03-15T12:00:00Z", "2026-03-15T12:00:60Z", 1)
		rec := a.estimate(t, a.project, body)
		assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
		assertFieldErrors(t, rec, []problem.FieldError{{Loc: "body.at", Msg: "does not match the contract"}})
		if got := problemDetail(t, rec); got != contractDetail {
			t.Errorf("detail = %q, want %q", got, contractDetail)
		}
	})

	t.Run("answers 404 without an engine database", func(t *testing.T) {
		bare := pricingAPI{api: newCostAPIAt(t, f.store, nil, &lockedBuffer{}, clock), project: a.project}
		for _, rec := range []*httptest.ResponseRecorder{
			bare.rates(t, a.project, ""),
			bare.estimate(t, a.project, floatingIPEstimate),
		} {
			assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
			if got := problemDetail(t, rec); got != noPricingDetail {
				t.Errorf("detail = %q, want %q", got, noPricingDetail)
			}
		}
	})

	t.Run("answers 500 over an engine database below version 8", func(t *testing.T) {
		behind := f.engine.NewSiblingDB(t, "below_pricing_grant")
		if _, err := enginestore.Migrate(t.Context(), behind); err != nil {
			t.Fatalf("migrating the sibling database: %v", err)
		}
		if _, err := enginestore.MigrateDownTo(t.Context(), behind, 7); err != nil {
			t.Fatalf("rolling the sibling database back to version 7: %v", err)
		}
		reader, err := costs.New(t.Context(),
			enginestoretest.URLAs(t, behind, enginestore.ReportingRole, costRolePassword), 2)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		t.Cleanup(reader.Close)
		logs := &lockedBuffer{}
		behindAPI := pricingAPI{api: newCostAPIAt(t, f.store, reader, logs, clock)}

		for _, rec := range []*httptest.ResponseRecorder{
			behindAPI.rates(t, a.project, ""),
			behindAPI.estimate(t, a.project, floatingIPEstimate),
		} {
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != pricingDetail {
				t.Errorf("detail = %q, want %q", got, pricingDetail)
			}
		}
		if !strings.Contains(logs.String(), "permission denied") {
			t.Errorf("the log holds no permission denied:\n%s", logs)
		}
	})

	// Last, because it stops the engine database every case above reads.
	t.Run("answers 500 while the engine database is down and stays ready", func(t *testing.T) {
		stopTimeout := 10 * time.Second
		if err := f.engine.Container.Stop(t.Context(), &stopTimeout); err != nil {
			t.Fatalf("stopping the engine database: %v", err)
		}

		for _, rec := range []*httptest.ResponseRecorder{
			a.rates(t, a.project, ""),
			a.estimate(t, a.project, floatingIPEstimate),
		} {
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != pricingDetail {
				t.Errorf("detail = %q, want %q", got, pricingDetail)
			}
		}
		if rec := a.call(t, http.MethodGet, "/readyz", "", nil); rec.Code != http.StatusOK {
			t.Errorf("/readyz = %d %s, want 200: the engine database is not what readiness reads", rec.Code, rec.Body)
		}
	})
}
