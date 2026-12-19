package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// TestAuthDispatch pins the seam the generated routes are mounted behind: which
// guard a request meets is decided by the pattern chi matched, and a pattern the
// table does not name is refused rather than served.
func TestAuthDispatch(t *testing.T) {
	t.Run("refuses a route no rule covers and never reaches its handler", func(t *testing.T) {
		// An operation that reached the contract without an entry in the dispatch
		// table looks like this: chi matches it, and nothing says who may call it.
		ran := false
		handler := dispatchOn(t, http.MethodGet, "/widgets", &ran)

		rec := serve(handler, httptest.NewRequest(http.MethodGet, "/widgets", nil))

		assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
		if ran {
			t.Error("the wrapped handler ran for a route no rule covers")
		}
	})

	t.Run("serves the probes and the scrape route without a credential", func(t *testing.T) {
		for _, pattern := range []string{"/healthz", "/readyz", "/metrics"} {
			t.Run(pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, http.MethodGet, pattern, &ran)

				rec := serve(handler, httptest.NewRequest(http.MethodGet, pattern, nil))

				if got := rec.Code; got != http.StatusNoContent {
					t.Errorf("status = %d, want %d (body %q)", got, http.StatusNoContent, rec.Body)
				}
				if !ran {
					t.Error("the handler did not run, want the route served without a credential")
				}
			})
		}
	})

	t.Run("puts the events list behind a credential of its own", func(t *testing.T) {
		// The list shares its pattern with the ingest endpoint, so what says the
		// table keyed the two methods apart is a GET meeting a guard rather than
		// being refused as a route no rule covers.
		ran := false
		handler := dispatchOn(t, http.MethodGet, "/api/v1/events", &ran)

		rec := serve(handler, httptest.NewRequest(http.MethodGet, "/api/v1/events", nil))

		assertChallenged(t, rec)
		if ran {
			t.Error("the list handler ran for a request carrying no credential")
		}
	})

	t.Run("puts the project refresh behind an ingest credential", func(t *testing.T) {
		// The guard is the ingest one, so a request carrying no credential meets
		// it rather than being refused as a route no rule covers; which
		// credential it takes is the integration test's business.
		ran := false
		handler := dispatchOn(t, http.MethodPost, "/api/v1/project-refreshes", &ran)

		rec := serve(handler, httptest.NewRequest(http.MethodPost, "/api/v1/project-refreshes", nil))

		assertChallenged(t, rec)
		if ran {
			t.Error("the refresh handler ran for a request carrying no credential")
		}
	})

	t.Run("puts the dead-letter list behind a credential", func(t *testing.T) {
		// The route is the query-class one that takes read_all. What the table is
		// keyed with is the pattern, so a request carrying no credential meets the
		// guard rather than being refused as a route no rule covers; which role it
		// demands is the integration test's business.
		ran := false
		handler := dispatchOn(t, http.MethodGet, "/api/v1/rejected-events", &ran)

		rec := serve(handler, httptest.NewRequest(http.MethodGet, "/api/v1/rejected-events", nil))

		assertChallenged(t, rec)
		if ran {
			t.Error("the dead-letter handler ran for a request carrying no credential")
		}
	})

	t.Run("puts the registry operations behind a credential", func(t *testing.T) {
		// The four operations sit on two patterns, two methods each, so what says
		// the table keyed the methods apart is every one of them meeting a guard
		// rather than being refused as a route no rule covers. Which role each
		// demands is the integration test's business.
		for _, tc := range []struct{ method, pattern, path string }{
			{method: http.MethodGet, pattern: "/api/v1/projects", path: "/api/v1/projects"},
			{method: http.MethodPost, pattern: "/api/v1/projects", path: "/api/v1/projects"},
			{
				method:  http.MethodGet,
				pattern: projectRoute,
				path:    "/api/v1/projects/0f2a1c3e-5d70-4c31-8f6b-9b1d2b7e4d0a",
			},
			{
				method:  http.MethodPatch,
				pattern: projectRoute,
				path:    "/api/v1/projects/0f2a1c3e-5d70-4c31-8f6b-9b1d2b7e4d0a",
			},
		} {
			t.Run(tc.method+" "+tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, tc.method, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(tc.method, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the relation operations behind a credential", func(t *testing.T) {
		// The five operations sit on three patterns, and the two of them that
		// carry a second path parameter are keyed on the pattern rather than on
		// a path. What says the table names all of them is every one meeting a
		// guard rather than being refused as a route no rule covers. Which role
		// each demands is the integration test's business.
		const (
			project  = "/api/v1/projects/0f2a1c3e-5d70-4c31-8f6b-9b1d2b7e4d0a"
			relation = project + "/relations/6c4b2a10-9e83-4d55-a2f1-7c0e5b3a9d64"
		)
		for _, tc := range []struct{ method, pattern, path string }{
			{method: http.MethodGet, pattern: projectRelationsRoute, path: project + "/relations"},
			{method: http.MethodPost, pattern: projectRelationsRoute, path: project + "/relations"},
			{method: http.MethodGet, pattern: projectRelatedRoute, path: project + "/related"},
			{method: http.MethodPatch, pattern: projectRelationRoute, path: relation},
			{method: http.MethodDelete, pattern: projectRelationRoute, path: relation},
		} {
			t.Run(tc.method+" "+tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, tc.method, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(tc.method, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the stats routes behind a credential", func(t *testing.T) {
		// The three of them are the aggregate reads, and the summary is keyed on
		// the pattern rather than on a path. What says the table names all of them
		// is every one meeting a guard rather than being refused as a route no rule
		// covers. Which role each demands is the integration test's business.
		for _, tc := range []struct{ pattern, path string }{
			{pattern: "/api/v1/stats/resources", path: "/api/v1/stats/resources"},
			{pattern: "/api/v1/stats/events", path: "/api/v1/stats/events"},
			{
				pattern: projectSummaryRoute,
				path:    "/api/v1/projects/00000000-0000-0000-0000-000000000000/summary",
			},
		} {
			t.Run(tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, http.MethodGet, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(http.MethodGet, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the resource reads behind a credential", func(t *testing.T) {
		// The two per-resource routes are keyed on the pattern rather than on a
		// path, so what says the table names them is a request whose path
		// parameters carry values no rule could match.
		for _, tc := range []struct{ pattern, path string }{
			{pattern: "/api/v1/resources", path: "/api/v1/resources"},
			{
				pattern: resourceRoute + "/events",
				path:    "/api/v1/resources/os-prod-eu1/instance/i-1/events",
			},
			{
				pattern: resourceRoute + "/lifecycle",
				path:    "/api/v1/resources/os-prod-eu1/instance/i-1/lifecycle",
			},
		} {
			t.Run(tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, http.MethodGet, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(http.MethodGet, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the rated cost operations behind a credential", func(t *testing.T) {
		// Seven of the nine hang off one run, so what says the table names each
		// of them is every one meeting a guard rather than being refused as a
		// route no rule covers. Which role each demands is the integration
		// test's business.
		const run = "/api/v1/runs/3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4"
		for _, tc := range []struct{ pattern, path string }{
			{pattern: "/api/v1/billing-periods", path: "/api/v1/billing-periods"},
			{pattern: "/api/v1/runs", path: "/api/v1/runs"},
			{pattern: runRoute, path: run},
			{pattern: runCostsRoute, path: run + "/costs"},
			{pattern: runDocumentRoute, path: run + "/documents/os-prod/proj-456"},
			{pattern: runRollupRoute, path: run + "/rollup?relation_type=member_of"},
			{pattern: runKickbacksRoute, path: run + "/kickbacks"},
			{pattern: runRatedRecordsRoute, path: run + "/rated-records"},
			{pattern: runDeltasRoute, path: run + "/deltas"},
		} {
			t.Run(tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, http.MethodGet, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(http.MethodGet, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the four reports behind a credential", func(t *testing.T) {
		for _, tc := range []struct{ pattern, path string }{
			{pattern: unattachedVolumesRoute, path: "/api/v1/reports/unattached-volumes?min_days=90"},
			{pattern: unattachedVolumeProjectsRoute, path: "/api/v1/reports/unattached-volumes/projects"},
			{pattern: instanceUsageRoute, path: "/api/v1/reports/instance-usage?days=7"},
			{pattern: instanceUsageProjectsRoute, path: "/api/v1/reports/instance-usage/projects"},
			{pattern: instanceUsageTrendRoute, path: "/api/v1/reports/instance-usage/trend"},
			{pattern: instanceLoadRoute, path: "/api/v1/reports/instance-load?min_seconds=0"},
			{pattern: instanceLoadProjectsRoute, path: "/api/v1/reports/instance-load/projects"},
			{pattern: instanceLoadIORoute, path: "/api/v1/reports/instance-load/io?cloud=os-prod&project_id=p-1"},
			{pattern: networkUsageRoute, path: "/api/v1/reports/network-usage?finding=silent"},
			{pattern: networkUsageProjectsRoute, path: "/api/v1/reports/network-usage/projects"},
			{pattern: networkTrafficRoute, path: "/api/v1/reports/network-usage/traffic?cloud=os-prod"},
		} {
			t.Run(tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, http.MethodGet, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(http.MethodGet, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})

	t.Run("puts the pricing operations behind a credential", func(t *testing.T) {
		for _, tc := range []struct{ method, pattern, path string }{
			{method: http.MethodGet, pattern: pricingRatesRoute, path: "/api/v1/pricing/rates?platform=openstack"},
			{method: http.MethodPost, pattern: pricingEstimatesRoute, path: "/api/v1/pricing/estimates"},
		} {
			t.Run(tc.method+" "+tc.pattern, func(t *testing.T) {
				ran := false
				handler := dispatchOn(t, tc.method, tc.pattern, &ran)

				rec := serve(handler, httptest.NewRequest(tc.method, tc.path, nil))

				assertChallenged(t, rec)
				if ran {
					t.Error("the handler ran for a request carrying no credential")
				}
			})
		}
	})
}

// dispatchOn mounts the dispatch middleware on one chi route the way the
// generated wrapper does, inside the route rather than in front of the router,
// so that the matched pattern is what the rule is looked up by. The wrapped
// handler sets ran and answers 204, which tells a served request from a refused
// one.
//
// The request-id middleware is in front of it because the refusal path logs
// against the request logger, which keeps that line out of the test output.
func dispatchOn(t *testing.T, method, pattern string, ran *bool) http.Handler {
	t.Helper()

	guarded := newAuthDispatch(Options{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*ran = true
		w.WriteHeader(http.StatusNoContent)
	}))

	r := chi.NewRouter()
	r.Use(newRequestID(slog.New(slog.NewJSONHandler(io.Discard, nil))))
	r.Method(method, pattern, guarded)
	return r
}
