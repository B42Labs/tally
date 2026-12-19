// Package httpapi is the HTTP surface of the Reporting API: the router, the
// middleware stack every request passes through, and the handlers behind the
// generated routes.
//
// The contract in api/reporting/openapi.yaml drives both halves of this
// package. openapi.gen.go carries the routes generated from it, and the same
// document validates every incoming request at runtime, so a request that the
// contract does not describe never reaches a handler.
//
// Errors leave as RFC 9457 problems (see the problem subpackage), which is what
// makes a validation failure, a panic, and an unreachable database look alike
// to a client.
//
// The normative specification is roadmap/00-conventions.md section 7.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/go-chi/chi/v5"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/b42labs/tally/internal/core/health"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

// Options configures the router.
type Options struct {
	// Logger is the base logger every request logger derives from. It defaults
	// to the process-wide default logger.
	Logger *slog.Logger
	// DB is what the probes check. It is required.
	DB DB
	// UnhealthyThreshold is how long the database may stay unreachable before
	// liveness fails and Kubernetes restarts the pod.
	UnhealthyThreshold time.Duration
	// Now is the clock the liveness threshold is measured on. It defaults to
	// time.Now and exists so tests can control the threshold.
	Now func() time.Time
	// Queries is the sqlc handle the read endpoints and the ingest guard work
	// through. It is bound to the pool, so the writes that need a transaction
	// build their own handle instead.
	Queries *sqlcgen.Queries
	// Store is the database the handlers that write run their transactions on.
	Store *store.Store
	// AuthMode says whether the authentication middlewares check a credential
	// at all.
	AuthMode auth.Mode
	// InternalToken is the shared secret the /internal routes are guarded with.
	InternalToken string
	// Authenticator resolves the bearer token of a query request into the
	// principal it stands for.
	Authenticator auth.Authenticator
	// Pipeline ingests the batches POST /api/v1/events submits. The
	// resource-type registry and the strict-mode flag travel inside it.
	Pipeline *ingest.Pipeline
	// AttributingRelationTypes are the relation types that attribute cost,
	// which is what the cycle guard of a relation creation walks. It comes from
	// TALLY_REPORTING_ATTRIBUTING_RELATION_TYPES, and an empty list disables
	// the guard.
	AttributingRelationTypes []string
	// Syncer is the orchestrator behind POST /internal/sync/{cloud}. It is
	// required: a deployment that configured no clouds passes a Syncer built
	// over the empty configuration, which answers every cloud 404, so the
	// handler behind the route needs no nil check.
	Syncer *reconciliation.Syncer
	// SyncAllowAt comes from TALLY_REPORTING_SYNC_ALLOW_AT and lets
	// POST /internal/sync/{cloud} accept a request body naming the instant the
	// run is at. It is off everywhere but a development deployment, where the
	// cloud a sync reconciles is a simulated one.
	SyncAllowAt bool
	// SyncBudget comes from TALLY_REPORTING_SYNC_BUDGET_S and is how long one
	// run of POST /internal/sync/{cloud} may take. A zero or negative value
	// selects defaultSyncBudget.
	SyncBudget time.Duration
	// Metrics holds the instruments GET /metrics serves. A nil value leaves the
	// route answering 404, the way a disabled scrape route does.
	Metrics *metrics.Metrics
	// MetricsEnabled is whether GET /metrics serves the instruments. It comes
	// from the deployment's configuration, so an operator can take the scrape
	// route offline without rebuilding.
	MetricsEnabled bool
	// Costs reads rated cost and the pricing model out of the engine database
	// for the run, billing-period and pricing operations. A nil value is a
	// deployment that sets no TALLY_REPORTING_ENGINE_DB_URL, and those
	// operations answer 404.
	Costs *costs.Store
	// Unattached is the report the unattached-volume operations answer from.
	// When nil, NewRouter builds one over Queries and Costs, the way Logger and
	// Now default.
	Unattached *unattached.Report
	// UnattachedMinDays is the threshold in days the unattached-volume
	// operations apply when a request names none. It comes from
	// TALLY_REPORTING_UNATTACHED_VOLUME_DAYS.
	UnattachedMinDays int
	// InstanceUsage is the report the instance usage operations answer from. A
	// nil value is a deployment that sets no TALLY_REPORTING_VM_URL, and those
	// operations answer 404.
	InstanceUsage *instanceusage.Report
	// InstanceUsageDays and InstanceUsageThresholds are the window in days and
	// the thresholds those operations apply where a request names none. They
	// come from the TALLY_REPORTING_INSTANCE_* settings.
	InstanceUsageDays       int
	InstanceUsageThresholds instanceusage.Thresholds
	// InstanceLoadThresholds and InstanceLoadMinSeconds are the load thresholds
	// the instance load operations count a day under, and the duration they
	// apply where a request names none. They come from the
	// TALLY_REPORTING_INSTANCE_LOAD_* settings, and the operations answer from
	// InstanceUsage, with its window.
	InstanceLoadThresholds instanceusage.LoadThresholds
	InstanceLoadMinSeconds int
	// Network is the report the network usage operations answer from. When
	// nil, NewRouter builds one over Queries and Costs that reads the
	// measured traffic, the way Unattached defaults.
	Network *network.Report
	// NetworkIdleDays is the threshold in days the network usage operations
	// apply when a request names none. It comes from
	// TALLY_REPORTING_NETWORK_IDLE_DAYS.
	NetworkIdleDays int
}

// NewRouter assembles the API: the middleware stack, the request validator, and
// the generated routes.
//
// It fails when the embedded contract does not load or does not validate. That
// keeps a broken contract from starting a server whose request validation is
// weaker than the document promises.
func NewRouter(opts Options) (http.Handler, error) {
	spec, err := loadSpec(GetSpec)
	if err != nil {
		return nil, err
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	// A zero budget must never reach context.WithTimeout, where it would end
	// every run at once.
	syncBudget := opts.SyncBudget
	if syncBudget <= 0 {
		syncBudget = defaultSyncBudget
	}
	report := opts.Unattached
	if report == nil {
		report = unattached.New(opts.Queries, opts.Costs)
	}
	networkReport := opts.Network
	if networkReport == nil {
		networkReport = network.New(opts.Queries, opts.Costs, true)
	}

	r := chi.NewRouter()

	// The validator rejects unknown paths and methods before chi routes at all.
	// These two handlers cover what reaches chi anyway, so that both layers
	// answer a client the same way.
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound,
			"Not found", "this path is not part of the API")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		problem.Write(w, http.StatusMethodNotAllowed, problem.TypeMethodNotAllowed,
			"Method not allowed", "this path does not accept this method")
	})

	// Order matters: the id has to exist before anything logs, the recoverer has
	// to sit outside the validator and the handlers it protects, and the body cap
	// has to sit outside the validator, which is the first thing that reads a
	// body.
	r.Use(newRequestID(logger))
	r.Use(requestLogging)
	r.Use(recoverer)
	r.Use(limitRequestBody)
	r.Use(newValidator(spec))

	srv := &server{
		db:                opts.DB,
		health:            health.New(now, opts.UnhealthyThreshold),
		store:             opts.Store,
		queries:           opts.Queries,
		pipeline:          opts.Pipeline,
		attributingTypes:  opts.AttributingRelationTypes,
		syncer:            opts.Syncer,
		syncAllowAt:       opts.SyncAllowAt,
		syncBudget:        syncBudget,
		metrics:           opts.Metrics,
		metricsEnabled:    opts.MetricsEnabled,
		costs:             opts.Costs,
		unattached:        report,
		unattachedMinDays: opts.UnattachedMinDays,

		instanceUsage:           opts.InstanceUsage,
		instanceUsageDays:       opts.InstanceUsageDays,
		instanceUsageThresholds: opts.InstanceUsageThresholds,
		instanceLoadThresholds:  opts.InstanceLoadThresholds,
		instanceLoadMinSeconds:  opts.InstanceLoadMinSeconds,

		network:         networkReport,
		networkIdleDays: opts.NetworkIdleDays,

		now: now,
	}
	// The dispatch middleware is handed to the generated wrapper rather than to
	// chi, because it needs the route chi matched to know which guard applies.
	return HandlerWithOptions(srv, ChiServerOptions{
		BaseRouter:       r,
		Middlewares:      []MiddlewareFunc{newAuthDispatch(opts)},
		ErrorHandlerFunc: writeBindingProblem,
	}), nil
}

// maxRequestBody is how much of a request body this service will hold. The cap
// is what an unauthenticated caller is bounded by: the validator reads and
// decodes the whole body before the dispatch middleware checks any credential,
// so without it a body is only bounded by how much a client can send inside the
// read timeout.
const maxRequestBody = 8 << 20

// limitRequestBody caps every request body before anything reads one. A body
// past the cap fails the read it is in, which the validator's error handler
// answers 413.
func limitRequestBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// enforcedSchemes are the security schemes of the contract that a middleware
// behind this one actually checks a credential for. They mirror the dispatch
// table in newAuthDispatch: one store per scheme.
var enforcedSchemes = map[string]bool{
	"ingestToken":   true,
	"apiToken":      true,
	"internalToken": true,
}

// newValidator builds the middleware that checks every request against the
// contract.
//
// Its authentication function lets the contract's bearer schemes through: the
// credential itself is checked further in, by the dispatch middleware that runs
// once chi has matched a route (see newAuthDispatch), which is where the guard
// and the role a route needs are known. Every other scheme name is refused, so
// declaring one in the contract takes the route offline rather than serving it
// with nothing checking its credential.
func newValidator(spec *openapi3.T) func(http.Handler) http.Handler {
	return nethttpmiddleware.OapiRequestValidatorWithOptions(spec, &nethttpmiddleware.Options{
		Options: openapi3filter.Options{
			AuthenticationFunc: func(_ context.Context, input *openapi3filter.AuthenticationInput) error {
				if enforcedSchemes[input.SecuritySchemeName] {
					return nil
				}
				return errUnenforcedSecurity
			},
		},
		ErrorHandlerWithOpts: func(_ context.Context, err error, w http.ResponseWriter, r *http.Request, opts nethttpmiddleware.ErrorHandlerOpts) {
			status, typ, title := validationProblem(err, opts.StatusCode)
			if status >= http.StatusInternalServerError {
				// The validator's own failures carry spec internals: schema
				// paths, ref names, decoder detail. The operator gets those
				// through the log, the caller gets none of them.
				Logger(r.Context()).Error("validating the request", "error", err)
				problem.Write(w, status, typ, title, "the request could not be checked")
				return
			}
			if status == http.StatusUnauthorized {
				// RFC 9110 asks a 401 to name the scheme the caller should have
				// used, and the API accepts exactly one.
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			problem.Write(w, status, typ, title, validationDetail(err), fieldErrors(err)...)
		},
	})
}

// errUnenforcedSecurity is what the validator answers an operation that
// declares a security scheme this API has no middleware for.
var errUnenforcedSecurity = errors.New("this security scheme of the contract is not enforced")

// contractDetail is the detail of a request the contract rejects, whichever of
// the two layers refuses it: the validator or the parameter binding of the
// generated wrapper. The drill and the simulator how-to under docs/ quote the
// sentence, so a change to it is a change to those pages.
const contractDetail = "the request does not match the API contract"

// validationDetail is the sentence a rejected request is answered with. It says
// what happened without echoing the submitted values back, which the field
// errors carry instead.
func validationDetail(err error) string {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, errUnenforcedSecurity):
		return "this endpoint requires a credential this build does not check"
	case errors.As(err, &tooLarge):
		return fmt.Sprintf("a request body carries at most %d bytes", maxRequestBody)
	}
	return contractDetail
}

// fieldErrors turns what the validator rejected into the per-field entries the
// contract's errors array carries. A failure it cannot attribute to one place
// yields none, which leaves the client with the detail alone.
func fieldErrors(err error) []problem.FieldError {
	var reqErr *openapi3filter.RequestError
	if !errors.As(err, &reqErr) {
		return nil
	}

	switch {
	case reqErr.Parameter != nil:
		return []problem.FieldError{{
			Loc: reqErr.Parameter.In + "." + reqErr.Parameter.Name,
			Msg: reason(reqErr),
		}}
	case reqErr.RequestBody != nil:
		return []problem.FieldError{bodyFieldError(reqErr)}
	}
	return nil
}

// bodyFieldError points at the member of the request body that was rejected, as
// precisely as the validator names it.
func bodyFieldError(err *openapi3filter.RequestError) problem.FieldError {
	var schemaErr *openapi3.SchemaError
	if !errors.As(err.Err, &schemaErr) {
		return problem.FieldError{Loc: "body", Msg: reason(err)}
	}

	loc := "body"
	if pointer := schemaErr.JSONPointer(); len(pointer) > 0 {
		loc += "." + strings.Join(pointer, ".")
	}
	return problem.FieldError{Loc: loc, Msg: schemaErr.Reason}
}

// reason is the short half of a validator error: what is wrong, without the
// library's wrapping and without the value that was sent.
func reason(err *openapi3filter.RequestError) string {
	if err.Reason != "" {
		return err.Reason
	}
	return "does not match the contract"
}

// validationProblem maps a rejected request to the problem this API answers
// with. It takes the status the validator suggests and the error itself,
// because the suggestion alone is not enough: the middleware reports every
// unmatched route as 404, so a request that hits a known path with the wrong
// method is only recognizable from the error.
func validationProblem(err error, suggested int) (status int, typ, title string) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		// The body cap fires inside the validator's own read, which is what
		// makes an oversized body a rejected request rather than a batch this
		// service already paid for.
		return http.StatusRequestEntityTooLarge, problem.TypePayloadTooLarge, "Payload too large"
	case errors.Is(err, routers.ErrMethodNotAllowed):
		return http.StatusMethodNotAllowed, problem.TypeMethodNotAllowed, "Method not allowed"
	case suggested == http.StatusUnauthorized:
		return http.StatusUnauthorized, problem.TypeUnauthorized, "Unauthorized"
	case suggested == http.StatusNotFound:
		return http.StatusNotFound, problem.TypeNotFound, "Not found"
	case suggested == http.StatusInternalServerError:
		return http.StatusInternalServerError, problem.TypeInternal, "Internal error"
	default:
		// Everything the validator can still report is the request failing the
		// contract, whether it names 400 or 422.
		return http.StatusBadRequest, problem.TypeValidation, "Validation failed"
	}
}

// writeBindingProblem answers a request whose parameters the generated wrapper
// could not bind. The wrapper calls it once the validator has let the request
// through, and two cases get this far. One is a repeated query parameter: the
// validator reads one occurrence of it and checks that one, while the wrapper
// refuses to pick. The other is a value given once that the two layers parse by
// different rules, such as a date-time at second 60: the validator's pattern
// takes it for a leap second, and the binding's parser refuses it.
//
// Which of the two it is, is read from the request and not from the error,
// whose text comes from the binding library and can carry a submitted value.
// That text never reaches the response. A failure in a parameter the query does
// not carry is one this function cannot place, so it is answered with the
// detail alone and its cause goes to the log.
func writeBindingProblem(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *InvalidParamFormatError
	if errors.As(err, &invalid) {
		if given := len(r.URL.Query()[invalid.ParamName]); given > 0 {
			// The same words the validator has for a value it refuses.
			msg := "does not match the contract"
			if given > 1 {
				msg = "is given more than once"
			}
			problem.Write(w, http.StatusBadRequest, problem.TypeValidation, "Validation failed", contractDetail,
				problem.FieldError{Loc: "query." + invalid.ParamName, Msg: msg})
			return
		}
	}

	Logger(r.Context()).Warn("binding the request parameters", "error", err)
	problem.Write(w, http.StatusBadRequest, problem.TypeValidation, "Validation failed", contractDetail)
}
