package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/engine/counters"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/config"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/instanceusage/measure"
	"github.com/b42labs/tally/internal/reporting/store"
	reportingstoretest "github.com/b42labs/tally/internal/reporting/store/storetest"
)

// startupTimeout is how long a test waits for the server to answer its first
// request. Binding a port takes milliseconds; the margin is for a loaded CI
// machine.
const startupTimeout = 10 * time.Second

// setEnv applies vars and blanks every other variable the server reads, so a
// test never inherits a value from the developer's shell. A variable set to the
// empty string falls back to its default exactly as an unset one does.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()

	for name := range vars {
		if !slices.Contains(config.EnvNames, name) {
			t.Fatalf("test sets %s, which the server does not read", name)
		}
	}
	for _, name := range config.EnvNames {
		t.Setenv(name, vars[name])
	}
}

// serverEnv is a configuration the server starts on. The database URL points at
// a port nothing listens on: the pool connects lazily, so the process starts
// and the probes report the outage instead. The log level keeps the probe's
// warnings about that unreachable database out of the test output.
func serverEnv(port int) map[string]string {
	return map[string]string{
		"TALLY_LOG_LEVEL":                "ERROR",
		"TALLY_REPORTING_HTTP_PORT":      strconv.Itoa(port),
		"TALLY_REPORTING_DB_URL":         "postgres://tally:tally@127.0.0.1:1/tally",
		"TALLY_REPORTING_INTERNAL_TOKEN": "test-token",
	}
}

func TestRunShutsDownWhenTheContextIsCancelled(t *testing.T) {
	port := freePort(t)
	setEnv(t, serverEnv(port))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	waitForHealthz(t, port, done)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		// An idle server has nothing to drain, so it never needs the full
		// budget. Waiting for half of it separates a slow shutdown from a
		// shutdown that never happens.
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// TestRunServesTheScrapeRoute holds the assembled process to what the metrics
// switch decides: the registry every component records into is served under
// /metrics while the switch is on, and the route is gone while it is off. The
// database is unreachable in both cases, which the exposition does not depend
// on.
func TestRunServesTheScrapeRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled string
		want    int
	}{
		"on by default":     {enabled: "", want: http.StatusOK},
		"off by the switch": {enabled: "false", want: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			port := freePort(t)
			env := serverEnv(port)
			env["TALLY_METRICS_ENABLED"] = tc.enabled
			setEnv(t, env)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()
			waitForHealthz(t, port, done)

			body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", port))

			if status != tc.want {
				t.Errorf("GET /metrics = %d, want %d (body %q)", status, tc.want, body)
			}
			if tc.want == http.StatusOK && !strings.Contains(body, "go_goroutines") {
				t.Errorf("the body carries no go_goroutines series, want the exposition:\n%s", body)
			}

			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("run() error = %v, want nil after a cancelled context", err)
				}
			case <-time.After(shutdownTimeout / 2):
				t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
			}
		})
	}
}

// TestRunEndsASyncOnTheConfiguredBudget holds the assembled process to the
// budget the environment names. The router falls back to a default of its own,
// so a budget that never reached it, or reached it in the wrong unit, would go
// unnoticed everywhere but here. The database takes the connection and never
// answers, which holds the run where it acquires one until the budget ends it.
func TestRunEndsASyncOnTheConfiguredBudget(t *testing.T) {
	const cloud = "os-budget"
	const budget = time.Second

	clouds := filepath.Join(t.TempDir(), "clouds-config.yaml")
	if err := os.WriteFile(clouds, []byte("clouds:\n"+
		"  - cloud: "+cloud+"\n"+
		"    platform: openstack\n"+
		"    adapter: openstack\n"), 0o600); err != nil {
		t.Fatalf("writing the clouds config: %v", err)
	}

	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_DB_URL"] = "postgres://tally:tally@" + silentDatabase(t) + "/tally"
	env["TALLY_REPORTING_CLOUDS_CONFIG"] = clouds
	env["TALLY_REPORTING_SYNC_BUDGET_S"] = "1"
	// The gauge refresher would query the silent database on its own schedule.
	env["TALLY_METRICS_ENABLED"] = "false"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/internal/sync/%s", port, cloud), nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env["TALLY_REPORTING_INTERNAL_TOKEN"])
	start := time.Now()
	// The client gives up after startupTimeout, which is how a run left on the
	// 45 seconds of the router's default fails here.
	resp, err := testClient.Do(req)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("the sync request failed after %s: %v, want the 500 of a run that ended on its budget",
			took, err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
	}
	// A budget that lost its unit on the way is nanoseconds long and ends the
	// run at once.
	if took < budget {
		t.Errorf("the call took %s, want at least the configured %s", took, budget)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

func TestRunRefusesToStart(t *testing.T) {
	t.Run("when the OIDC JWKS URL names an unimplemented provider", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_OIDC_JWKS_URL"] = "https://idp.example.com/jwks.json"
		setEnv(t, env)

		assertRunFails(t, "not implemented")
	})

	t.Run("when enforced authentication has no internal token", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_AUTH_MODE"] = "enforced"
		env["TALLY_REPORTING_INTERNAL_TOKEN"] = ""
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_INTERNAL_TOKEN")
	})

	t.Run("when the database URL is missing", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_DB_URL"] = ""
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_DB_URL")
	})

	t.Run("when the clouds config cannot be read", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_CLOUDS_CONFIG"] = filepath.Join(t.TempDir(), "absent.yaml")
		setEnv(t, env)

		assertRunFails(t, "loading the clouds config")
	})

	t.Run("when the sync budget is not positive", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_SYNC_BUDGET_S"] = "0"
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_SYNC_BUDGET_S")
	})

	t.Run("when the engine database URL does not parse", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_ENGINE_DB_URL"] = "postgres://tally_reporting@%zz/tally_engine"
		setEnv(t, env)

		assertRunFails(t, "opening the engine database pool")
	})

	t.Run("when the engine pool bound is not positive", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_ENGINE_DB_MAX_CONNS"] = "0"
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_ENGINE_DB_MAX_CONNS")
	})

	t.Run("when the metrics store URL has no scheme", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_VM_URL"] = "victoriametrics:8428"
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_VM_URL")
	})

	t.Run("when the usage queries file cannot be read", func(t *testing.T) {
		env := serverEnv(freePort(t))
		env["TALLY_REPORTING_VM_URL"] = "http://127.0.0.1:1"
		env["TALLY_REPORTING_USAGE_QUERIES"] = filepath.Join(t.TempDir(), "absent.yaml")
		setEnv(t, env)

		assertRunFails(t, "TALLY_REPORTING_USAGE_QUERIES")
	})
}

// notServed is the line a deployment that names no engine database logs once
// at start.
const notServed = "rated cost and the pricing model are not served: TALLY_REPORTING_ENGINE_DB_URL is unset"

// TestRunServesNoRatedCostWithoutTheEngineDatabase holds a deployment that
// names no engine database to what the contract promises it: the process
// starts, says once that it serves no rated cost and no pricing model, answers
// each of the nine rated cost operations and the two pricing operations 404,
// and exports no cost gauge. Authentication is off, because the token lookup
// would otherwise fail first on the unreachable reporting database.
func TestRunServesNoRatedCostWithoutTheEngineDatabase(t *testing.T) {
	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	env["TALLY_REPORTING_AUTH_MODE"] = "disabled"
	env["TALLY_METRICS_ENABLED"] = "true"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	const runPath = "/api/v1/runs/3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4"
	for _, path := range []string{
		"/api/v1/billing-periods",
		"/api/v1/runs",
		runPath,
		runPath + "/costs",
		runPath + "/documents/os-prod/proj-456",
		runPath + "/rollup?relation_type=member_of",
		runPath + "/kickbacks",
		runPath + "/rated-records",
		runPath + "/deltas",
	} {
		body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if status != http.StatusNotFound || !strings.Contains(body, `"urn:tally:error:not_found"`) ||
			!strings.Contains(body, `"this deployment serves no rated cost"`) {
			t.Errorf("GET %s = %d %s, want the 404 of a deployment that serves no rated cost", path, status, body)
		}
	}

	const noPricing = `"this deployment serves no pricing model"`
	body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/api/v1/pricing/rates", port))
	if status != http.StatusNotFound || !strings.Contains(body, noPricing) {
		t.Errorf("GET /api/v1/pricing/rates = %d %s, want the 404 of a deployment that serves no pricing model",
			status, body)
	}
	resp, err := testClient.Post(fmt.Sprintf("http://127.0.0.1:%d/api/v1/pricing/estimates", port),
		"application/json", strings.NewReader(`{"platform":"openstack","resource_type":"floating_ip"}`))
	if err != nil {
		t.Fatalf("POST /api/v1/pricing/estimates: %v", err)
	}
	estimate, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("reading the body of POST /api/v1/pricing/estimates: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(estimate), noPricing) {
		t.Errorf("POST /api/v1/pricing/estimates = %d %s, want the 404 of a deployment that serves no pricing model",
			resp.StatusCode, estimate)
	}

	// The cost refresher needs the engine database, so none runs, and the
	// cost gauges carry no series.
	body, status = get(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	if status != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", status)
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "tally_project_") || strings.HasPrefix(line, "tally_cost_") {
			t.Errorf("GET /metrics carries %q, want no cost series without the engine database", line)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}

	logged, err := os.ReadFile(stdout.Name())
	if err != nil {
		t.Fatalf("reading the captured log: %v", err)
	}
	if n := strings.Count(string(logged), notServed); n != 1 {
		t.Errorf("the log carries %q %d times, want once:\n%s", notServed, n, logged)
	}
}

// TestRunServesRatedCostWithTheEngineDatabase holds a deployment that names an
// engine database to reading rated cost through it, and to exporting the cost
// gauges once the engine stored a cost snapshot.
func TestRunServesRatedCostWithTheEngineDatabase(t *testing.T) {
	t.Run("answers the 500 of an engine database that is down", testRatedCostOfADownEngineDatabase)
	t.Run("exports the cost gauges once a snapshot is stored", testCostGaugesOfAStoredSnapshot)
}

// testRatedCostOfADownEngineDatabase points the engine URL at a port nothing
// listens on: the pool connects lazily, so the process starts, and a rated
// cost operation answers the 500 of an engine database that is down rather
// than the 404 of a deployment that serves no rated cost.
func testRatedCostOfADownEngineDatabase(t *testing.T) {
	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	env["TALLY_REPORTING_AUTH_MODE"] = "disabled"
	env["TALLY_METRICS_ENABLED"] = "false"
	env["TALLY_REPORTING_ENGINE_DB_URL"] = "postgres://tally_reporting:x@127.0.0.1:1/tally_engine?connect_timeout=1"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/api/v1/billing-periods", port))
	if status != http.StatusInternalServerError || !strings.Contains(body, `"the rated cost could not be read"`) {
		t.Errorf("GET /api/v1/billing-periods = %d %s, want the 500 of an engine database that is down", status, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}

	logged, err := os.ReadFile(stdout.Name())
	if err != nil {
		t.Fatalf("reading the captured log: %v", err)
	}
	if strings.Contains(string(logged), notServed) {
		t.Errorf("the log says rated cost and the pricing model are not served although the engine database is named:\n%s",
			logged)
	}
}

// testCostGaugesOfAStoredSnapshot runs the server over a reporting and an
// engine database that both answer, stores a cost snapshot after it started,
// and waits for the cost refresher to export the instant the snapshot rates up
// to.
func testCostGaugesOfAStoredSnapshot(t *testing.T) {
	const password = "cost-gauges-password"
	reporting := reportingstoretest.NewDB(t)
	engine := enginestoretest.NewDB(t)
	if _, err := engine.Store.EnsureReportingRole(t.Context(), password); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}

	captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_AUTH_MODE"] = "disabled"
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_REPORTING_ENGINE_DB_URL"] = enginestoretest.URLAs(t, engine.URL, enginestore.ReportingRole, password)
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_METRICS_REFRESH_S"] = "1"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	asOf := time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	if _, err := engine.Store.Pool().Exec(t.Context(),
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, '2026-06')`,
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), asOf); err != nil {
		t.Fatalf("storing a cost snapshot: %v", err)
	}

	const gauge = "tally_cost_to_date_as_of_timestamp_seconds"
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		body, status := get(t, url)
		if status == http.StatusOK && sampleOf(body, gauge) == float64(asOf.Unix()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /metrics = %d without %s at %d 15s after the snapshot was stored:\n%s",
				status, gauge, asOf.Unix(), body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// TestRunFillsStateSince holds the assembled process to filling the
// state_since of a projection row written before migration 0014, with the
// instrumentation off: the pass writes the projection and no gauge.
func TestRunFillsStateSince(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	created := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	if _, err := reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
		                     resource_type, resource_id, project_id, payload)
		 VALUES ('vol-legacy-create', $1, 'volume.create', 'openstack', 'os-legacy',
		         'volume', 'vol-legacy', 'p-1', '{"state": "available"}')`, created); err != nil {
		t.Fatalf("seeding the event: %v", err)
	}
	if _, err := reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
		                                state, last_event_type, last_event_at, first_event_at)
		 VALUES ('os-legacy', 'openstack', 'volume', 'vol-legacy', 'p-1', 'available',
		         'volume.create', $1, $1)`, created); err != nil {
		t.Fatalf("seeding the projection row without a state_since: %v", err)
	}

	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_METRICS_ENABLED"] = "false"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	for deadline := time.Now().Add(15 * time.Second); ; {
		var filled bool
		if err := reporting.Store.Pool().QueryRow(t.Context(),
			`SELECT state_since IS NOT NULL FROM current_resources WHERE resource_id = 'vol-legacy'`,
		).Scan(&filled); err != nil {
			t.Fatalf("reading the state_since: %v", err)
		}
		logged, err := os.ReadFile(stdout.Name())
		if err != nil {
			t.Fatalf("reading the captured log: %v", err)
		}
		if filled && loggedPass(string(logged)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state_since filled = %t 15s after the start, want the row filled and the pass logged:\n%s",
				filled, logged)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// TestRunExportsTheUnattachedGauges holds the assembled process to serving the
// unattached-volume report and summing it into the gauges under the threshold
// TALLY_REPORTING_UNATTACHED_VOLUME_DAYS names, without an engine database.
func TestRunExportsTheUnattachedGauges(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	if _, err := reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at, state_since)
		 VALUES ('os-a', 'openstack', 'volume', 'vol-idle', 'p-1', 'available', '{"size_gb": 40}',
		         'volume.detach', $1, $1, $1)`, time.Now().AddDate(0, 0, -10)); err != nil {
		t.Fatalf("seeding the volume: %v", err)
	}

	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_REPORTING_AUTH_MODE"] = "disabled"
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_UNATTACHED_VOLUME_DAYS"] = "7"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	const volumes = `tally_unattached_volumes{cloud="os-a",platform="openstack",project_id="p-1"} 1`
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		body, status := get(t, url)
		if status == http.StatusOK && sampleOf(body, "tally_unattached_volume_min_days") == 7 &&
			strings.Contains(body, volumes) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /metrics = %d without the threshold 7 and %s 15s after the start:\n%s",
				status, volumes, body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/api/v1/reports/unattached-volumes", port))
	if status != http.StatusOK || !strings.Contains(body, `"resource_id":"vol-idle"`) ||
		!strings.Contains(body, `"min_days":7`) || !strings.Contains(body, `"costs":[]`) {
		t.Errorf("GET /api/v1/reports/unattached-volumes = %d %s, want vol-idle at min_days 7 and no cost",
			status, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// TestRunExportsTheNetworkGauges holds a deployment without a metrics store to
// exporting the network usage gauges and answering the list: an unbound
// floating IP counts as unbound, and a bound router as unmeasured.
func TestRunExportsTheNetworkGauges(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	old := time.Now().AddDate(0, 0, -10)
	for _, statement := range []string{
		`INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ('os-a', $1)`,
		`INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, bound, binding_since,
		                                instance_ids, unmeasured_ports)
		 VALUES ('os-a', 'floating_ip', 'fip-idle', 'p-1', '203.0.113.9', false, $1, '{}', 0),
		        ('os-a', 'router', 'r-1', 'p-1', 'edge', true, $1, '{vm-1}', 0)`,
	} {
		if _, err := reporting.Store.Pool().Exec(t.Context(), statement, old); err != nil {
			t.Fatalf("seeding the network: %v", err)
		}
	}

	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_REPORTING_AUTH_MODE"] = "disabled"
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_NETWORK_IDLE_DAYS"] = "7"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	const (
		unbound    = `tally_network_resources{cloud="os-a",finding="unbound",kind="floating_ip",platform="openstack",project_id="p-1"} 1`
		unmeasured = `tally_network_resources{cloud="os-a",finding="unmeasured",kind="router",platform="openstack",project_id="p-1"} 1`
	)
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		body, status := get(t, url)
		if status == http.StatusOK && sampleOf(body, "tally_network_idle_min_days") == 7 &&
			strings.Contains(body, unbound) && strings.Contains(body, unmeasured) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /metrics = %d without the threshold 7, %s and %s 15s after the start:\n%s",
				status, unbound, unmeasured, body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	body, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/api/v1/reports/network-usage", port))
	if status != http.StatusOK || !strings.Contains(body, `"resource_id":"fip-idle"`) ||
		!strings.Contains(body, `"min_days":7`) {
		t.Errorf("GET /api/v1/reports/network-usage = %d %s, want fip-idle at min_days 7", status, body)
	}
	body, status = get(t, fmt.Sprintf("http://127.0.0.1:%d/api/v1/reports/network-usage/traffic?cloud=os-a", port))
	if status != http.StatusOK || strings.TrimSpace(body) != `{"billed_months":[],"days":[]}` {
		t.Errorf("GET /api/v1/reports/network-usage/traffic = %d %s, want no days and no billed months",
			status, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// loggedPass reports whether the log carries the line of a state_since pass
// that replayed the one row and left none.
func loggedPass(log string) bool {
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, `"msg":"filled state_since"`) &&
			strings.Contains(line, `"replayed":1,"left":0`) {
			return true
		}
	}
	return false
}

// TestFillStateSinceRetriesAFailedPass holds the state_since loop to logging a
// pass that fails, running the next one on the next tick, and returning once
// its context is done. Every pass fails on a store whose pool is closed.
func TestFillStateSinceRetriesAFailedPass(t *testing.T) {
	closed, err := store.New(t.Context(), "postgres://tally@127.0.0.1:1/tally_reporting", 1)
	if err != nil {
		t.Fatalf("store.New() error = %v, want nil", err)
	}
	closed.Close()

	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		fillStateSince(ctx, closed, nil, slog.New(slog.NewJSONHandler(logs, nil)), 10*time.Millisecond)
		close(done)
	}()

	const failed = `"level":"WARN","msg":"could not fill state_since"`
	for deadline := time.Now().Add(5 * time.Second); strings.Count(logs.String(), failed) < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("failed passes logged 5s after the start = %d, want 2:\n%s",
				strings.Count(logs.String(), failed), logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fillStateSince() did not return within 5s of the cancellation")
	}
}

// TestFillStateSinceLogsTheRowsLeftOfAFailedKey holds the state_since loop to
// logging how many rows are left on a pass that fails on one key whose history
// cannot be decoded. That row keeps no state_since, so every pass from then on
// logs the warning, and the warning is the only line that carries the count.
func TestFillStateSinceLogsTheRowsLeftOfAFailedKey(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	created := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	// The second event's state is not a string, which Replay cannot decode.
	if _, err := reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
		                     resource_type, resource_id, project_id, payload)
		 VALUES ('vol-broken-create', $1, 'volume.create', 'openstack', 'os-legacy',
		         'volume', 'vol-broken', 'p-1', '{"state": "available"}'),
		        ('vol-broken-update', $2, 'volume.update', 'openstack', 'os-legacy',
		         'volume', 'vol-broken', 'p-1', '{"state": 5}')`, created, created.Add(time.Hour)); err != nil {
		t.Fatalf("seeding the events: %v", err)
	}
	if _, err := reporting.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
		                                state, last_event_type, last_event_at, first_event_at)
		 VALUES ('os-legacy', 'openstack', 'volume', 'vol-broken', 'p-1', 'available',
		         'volume.create', $1, $1)`, created); err != nil {
		t.Fatalf("seeding the projection row without a state_since: %v", err)
	}

	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		fillStateSince(ctx, reporting.Store, nil, slog.New(slog.NewJSONHandler(logs, nil)), time.Hour)
		close(done)
	}()

	const failed = `"level":"WARN","msg":"could not fill state_since"`
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(logs.String(), failed); {
		if time.Now().After(deadline) {
			t.Fatalf("no failed pass logged 30s after the start:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fillStateSince() did not return within 5s of the cancellation")
	}
	if !strings.Contains(logs.String(), `"replayed":0,"left":1`) {
		t.Errorf("failed pass logged:\n%s\nwant it to carry the 1 row left", logs.String())
	}
}

// notMeasured is the line a deployment that names no metrics store logs once at
// start.
const notMeasured = "instance usage is not measured: TALLY_REPORTING_VM_URL is unset"

// seedInstance writes the create event of an active instance and the projection
// row it folds into.
func seedInstance(t *testing.T, db reportingstoretest.DB, cloud, id string, created time.Time) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
		                     resource_type, resource_id, project_id, payload)
		 VALUES ($2 || '-create', $3, 'instance.create', 'openstack', $1, 'instance', $2, 'p-1',
		         '{"state": "active", "size": {"vcpus": 2, "ram_gb": 4}}')`, cloud, id, created); err != nil {
		t.Fatalf("seeding the event of %s: %v", id, err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state, size,
		                                last_event_type, last_event_at, first_event_at, state_since)
		 VALUES ($1, 'openstack', 'instance', $2, 'p-1', 'active', '{"vcpus": 2, "ram_gb": 4}',
		         'instance.create', $3, $3, $3)`, cloud, id, created); err != nil {
		t.Fatalf("seeding the projection row of %s: %v", id, err)
	}
}

// metricsStore is a VictoriaMetrics read endpoint that answers every query with
// one series of value 1 for the instance, and the count of its samples, or of
// its steps above a bound, with every five-minute step of a day. It answers a
// cloud of the sampleless ones with an empty vector.
func metricsStore(t *testing.T, instance string, sampleless ...string) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := "1"
		if strings.HasPrefix(r.FormValue("query"), "count_over_time(") {
			value = "288"
		}
		series := fmt.Sprintf(`{"metric": {"instance_id": %q}, "value": [0, %q]}`, instance, value)
		for _, cloud := range sampleless {
			if strings.Contains(r.FormValue("query"), `"`+cloud+`"`) {
				series = ""
			}
		}
		_, _ = fmt.Fprintf(w, `{"status": "success", "data": {"resultType": "vector", "result": [%s]}}`, series)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// TestRunMeasuresTheInstanceUsage holds the assembled process to measuring the
// finished days at start with the instrumentation off, because the report
// answers from the rows and not from a gauge, and to logging each of them.
func TestRunMeasuresTheInstanceUsage(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	seedInstance(t, reporting, "os-a", "vm-1", time.Now().AddDate(0, 0, -10))

	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_METRICS_ENABLED"] = "false"
	env["TALLY_REPORTING_VM_URL"] = metricsStore(t, "vm-1")
	env["TALLY_REPORTING_INSTANCE_USAGE_DAYS"] = "3"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	// The day before yesterday has settled whatever the hour the test runs at.
	day := time.Now().UTC().AddDate(0, 0, -2).Format(time.DateOnly)
	for deadline := time.Now().Add(15 * time.Second); ; {
		var recorded bool
		if err := reporting.Store.Pool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT FROM instance_usage_days
			                WHERE cloud = 'os-a' AND day = $1::date AND resource_id = 'vm-1' AND used_vcpus = 1)`, day,
		).Scan(&recorded); err != nil {
			t.Fatalf("reading the measured day: %v", err)
		}
		logged, err := os.ReadFile(stdout.Name())
		if err != nil {
			t.Fatalf("reading the captured log: %v", err)
		}
		line := fmt.Sprintf(`"msg":"measured instance usage","service":"tally-reporting","cloud":"os-a","day":%q,"instances":1`, day)
		if recorded && strings.Contains(string(logged), line) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s recorded = %t 15s after the start, want the day recorded and logged:\n%s", day, recorded, logged)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() error = %v, want nil after a cancelled context", err)
		}
	case <-time.After(shutdownTimeout / 2):
		t.Fatalf("run() did not return within %v of the cancellation", shutdownTimeout/2)
	}
}

// TestRunMeasuresOnceTheSchemaIsMigrated holds a process that starts ahead of
// the migration of its own release to measuring soon after the migration ran,
// and not an hour later on the next pass.
func TestRunMeasuresOnceTheSchemaIsMigrated(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	seedInstance(t, reporting, "os-a", "vm-1", time.Now().AddDate(0, 0, -10))
	if _, err := store.MigrateDownTo(t.Context(), reporting.URL, 14); err != nil {
		t.Fatalf("MigrateDownTo(14) error = %v, want nil", err)
	}

	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_VM_URL"] = metricsStore(t, "vm-1")
	env["TALLY_REPORTING_INSTANCE_USAGE_DAYS"] = "3"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	// waitForLog returns the log once it holds the text that many times.
	waitForLog := func(text string, times int) string {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			logged, err := os.ReadFile(stdout.Name())
			if err != nil {
				t.Fatalf("reading the captured log: %v", err)
			}
			if strings.Count(string(logged), text) >= times {
				return string(logged)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%q logged fewer than %d times within 30s:\n%s", text, times, logged)
			}
		}
	}
	// The pass waits, the gauges that sum its rows do, and so do the network
	// usage gauges.
	waitForLog(`"msg":"instance usage waits for the reporting schema"`, 2)
	waitForLog(`"msg":"instance load waits for the reporting schema"`, 1)
	waitForLog(`"msg":"network usage waits for the reporting schema"`, 1)
	if _, err := store.Migrate(t.Context(), reporting.URL); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}
	logged := waitForLog(`"msg":"measured instance usage"`, 1)
	for _, failure := range []string{
		"could not measure instance usage", "could not refresh the instance usage gauges",
		"could not refresh the instance load gauges", "could not refresh the network usage gauges",
	} {
		if strings.Contains(logged, failure) {
			t.Errorf("the log says %q, want both to wait for the schema:\n%s", failure, logged)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run() error = %v, want nil after a cancelled context", err)
	}
}

// TestRunExportsTheInstanceUsageGauges holds the assembled process to summing
// the days the pass measured into the gauges, under the window and the threshold
// the environment names.
func TestRunExportsTheInstanceUsageGauges(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	seedInstance(t, reporting, "os-a", "vm-1", time.Now().AddDate(0, 0, -10))

	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_VM_URL"] = metricsStore(t, "vm-1")
	env["TALLY_REPORTING_INSTANCE_USAGE_DAYS"] = "3"
	env["TALLY_REPORTING_INSTANCE_IDLE_CPU_PERCENT"] = "7"
	// The refresh at start may come before the first measured day.
	env["TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S"] = "1"
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	wanted := []string{
		`tally_instance_usage_days 3`,
		`tally_instance_usage_threshold{name="idle_cpu_percent"} 7`,
		`tally_instance_usage_reserved_vcpus{cloud="os-a",platform="openstack",project_id="p-1"} 2`,
		`tally_instance_usage_used_vcpus{cloud="os-a",platform="openstack",project_id="p-1"} 1`,
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		body, status := get(t, url)
		missing := slices.DeleteFunc(slices.Clone(wanted), func(series string) bool {
			return strings.Contains(body, "\n"+series+"\n")
		})
		if status == http.StatusOK && len(missing) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /metrics = %d without %q 15s after the start:\n%s", status, missing, body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run() error = %v, want nil after a cancelled context", err)
	}
}

// TestRunExportsTheInstanceLoadGauges holds the assembled process to counting
// the time above the thresholds the environment names when it measures a day,
// and to summing the instances at the limit into the gauges. The metrics store
// answers 1 for the CPU of an instance of 2 vCPUs, which is above 40 % and
// below 90 %.
func TestRunExportsTheInstanceLoadGauges(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	seedInstance(t, reporting, "os-a", "vm-1", time.Now().AddDate(0, 0, -10))

	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_REPORTING_DB_URL"] = reporting.URL
	env["TALLY_METRICS_ENABLED"] = "true"
	env["TALLY_REPORTING_VM_URL"] = metricsStore(t, "vm-1")
	env["TALLY_REPORTING_INSTANCE_USAGE_DAYS"] = "3"
	env["TALLY_REPORTING_INSTANCE_LOAD_CPU_PERCENT"] = "40"
	env["TALLY_REPORTING_INSTANCE_LOAD_MIN_S"] = "0"
	// The refresh at start may come before the first measured day.
	env["TALLY_REPORTING_INSTANCE_USAGE_REFRESH_S"] = "1"
	setEnv(t, env)

	// A pass leaves a day alone until two hours after its end, so before 02:00
	// UTC the last of the three days is not measured yet.
	countedDays := 3
	if time.Now().UTC().Hour() < 2 {
		countedDays = 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	wanted := []string{
		`tally_instance_load_threshold{name="cpu_percent"} 40`,
		`tally_instance_load_threshold{name="memory_percent"} 90`,
		`tally_instance_load_threshold{name="min_seconds"} 0`,
		fmt.Sprintf(`tally_instance_load_counted_days{cloud="os-a",platform="openstack"} %d`, countedDays),
		`tally_instance_load_instances{cloud="os-a",platform="openstack",project_id="p-1",reason="cpu"} 1`,
		`tally_instance_load_instances{cloud="os-a",platform="openstack",project_id="p-1",reason="memory"} 0`,
		`tally_instance_load_instances{cloud="os-a",platform="openstack",project_id="p-1",reason="both"} 0`,
		`tally_instance_load_disk_bps{cloud="os-a",platform="openstack",project_id="p-1"} 1`,
		`tally_instance_load_network_bps{cloud="os-a",platform="openstack",project_id="p-1"} 1`,
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		body, status := get(t, url)
		missing := slices.DeleteFunc(slices.Clone(wanted), func(series string) bool {
			return strings.Contains(body, "\n"+series+"\n")
		})
		if status == http.StatusOK && len(missing) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /metrics = %d without %q 15s after the start:\n%s", status, missing, body)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run() error = %v, want nil after a cancelled context", err)
	}
}

// TestRunMeasuresNoInstanceUsageWithoutTheMetricsStore holds a deployment that
// names no metrics store to starting, saying so once, and exporting no instance
// usage or instance load gauge.
func TestRunMeasuresNoInstanceUsageWithoutTheMetricsStore(t *testing.T) {
	stdout := captureStdout(t)
	port := freePort(t)
	env := serverEnv(port)
	env["TALLY_LOG_LEVEL"] = "INFO"
	// A file that does not exist is not read without a store to query.
	env["TALLY_REPORTING_USAGE_QUERIES"] = filepath.Join(t.TempDir(), "absent.yaml")
	setEnv(t, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	waitForHealthz(t, port, done)

	exposition, status := get(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	if status != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", status)
	}
	for _, prefix := range []string{"\ntally_instance_usage_", "\ntally_instance_load_"} {
		if strings.Contains(exposition, prefix) {
			t.Errorf("the exposition carries a %s gauge, want none without a metrics store:\n%s",
				strings.TrimPrefix(prefix, "\n"), exposition)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run() error = %v, want nil after a cancelled context", err)
	}
	logged, err := os.ReadFile(stdout.Name())
	if err != nil {
		t.Fatalf("reading the captured log: %v", err)
	}
	if got := strings.Count(string(logged), notMeasured); got != 1 {
		t.Errorf("the log says %d times that nothing is measured, want once:\n%s", got, logged)
	}
	if strings.Contains(string(logged), "could not measure instance usage") {
		t.Errorf("a pass ran without a metrics store:\n%s", logged)
	}
}

// TestRunWarnsOfAQueriesFileWithoutEgress holds a deployment whose queries file
// was written for a release without the egress key to starting on it, and to one
// warning that names the file. A file that has the key logs none.
func TestRunWarnsOfAQueriesFileWithoutEgress(t *testing.T) {
	const older = "cpu: cpu{cloud=\"{cloud}\"}\nmemory: memory{cloud=\"{cloud}\"}\n" +
		"network: net{cloud=\"{cloud}\"}\ndisk: disk{cloud=\"{cloud}\"}\n"
	for name, tc := range map[string]struct {
		content string
		want    int
	}{
		"without egress": {older, 1},
		"with egress":    {older + "egress: out{cloud=\"{cloud}\"}\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage-queries.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v, want nil", err)
			}
			stdout := captureStdout(t)
			port := freePort(t)
			env := serverEnv(port)
			env["TALLY_LOG_LEVEL"] = "WARN"
			env["TALLY_REPORTING_VM_URL"] = metricsStore(t, "vm-1")
			env["TALLY_REPORTING_USAGE_QUERIES"] = path
			setEnv(t, env)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()
			waitForHealthz(t, port, done)
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("run() error = %v, want nil after a cancelled context", err)
			}

			logged, err := os.ReadFile(stdout.Name())
			if err != nil {
				t.Fatalf("reading the captured log: %v", err)
			}
			line := fmt.Sprintf(`the usage queries file has no egress expression","service":"tally-reporting","file":%q`, path)
			if got := strings.Count(string(logged), line); got != tc.want {
				t.Errorf("warnings of a missing egress that name the file = %d, want %d:\n%s", got, tc.want, logged)
			}
		})
	}
}

// TestMeasureInstanceUsageLogsTheDaysWithoutSamples holds the measuring loop to
// one warning per cloud and pass for the days it skipped, next to the days of
// another cloud it recorded.
func TestMeasureInstanceUsageLogsTheDaysWithoutSamples(t *testing.T) {
	reporting := reportingstoretest.NewDB(t)
	seedInstance(t, reporting, "os-a", "vm-a", time.Now().AddDate(0, 0, -10))
	seedInstance(t, reporting, "os-down", "vm-b", time.Now().AddDate(0, 0, -10))
	seedInstance(t, reporting, "os-mute", "vm-c", time.Now().AddDate(0, 0, -10))

	vm, err := counters.NewVMClient(metricsStore(t, "vm-a", "os-down", "os-mute"), nil)
	if err != nil {
		t.Fatalf("NewVMClient() error = %v, want nil", err)
	}
	queries, err := instanceusage.LoadQueries("")
	if err != nil {
		t.Fatalf("LoadQueries() error = %v, want nil", err)
	}

	// The window has five days, and yesterday has not settled in the first two
	// hours of a UTC day.
	days := 5
	if time.Now().UTC().Hour() < 2 {
		days = 4
	}

	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		measureInstanceUsage(ctx, measure.New(reporting.Store, vm, queries), 5, 400,
			slog.New(slog.NewJSONHandler(logs, nil)), time.Hour)
		close(done)
	}()

	// The clouds are passed over by name, so the line of os-mute comes last.
	const skipped = `"level":"WARN","msg":"too few CPU samples for days with active instances","cloud":`
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(logs.String(), skipped+`"os-mute"`); {
		if time.Now().After(deadline) {
			t.Fatalf("no skipped day of os-mute logged 30s after the start:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("measureInstanceUsage() did not return within 5s of the cancellation")
	}

	for _, cloud := range []string{"os-down", "os-mute"} {
		want := fmt.Sprintf(`%s%q,"days":%d}`, skipped, cloud, days)
		if got := strings.Count(logs.String(), want); got != 1 {
			t.Errorf("warnings %s = %d, want one:\n%s", want, got, logs.String())
		}
	}
	if !strings.Contains(logs.String(), `"msg":"measured instance usage","cloud":"os-a"`) {
		t.Errorf("no day of os-a logged, want the cloud with samples measured:\n%s", logs.String())
	}
}

// TestMeasureInstanceUsageRetriesAFailedPass holds the measuring loop to logging
// a pass that fails, running the next one on the next tick, and returning once
// its context is done. Every pass fails on a store whose pool is closed.
func TestMeasureInstanceUsageRetriesAFailedPass(t *testing.T) {
	closed, err := store.New(t.Context(), "postgres://tally@127.0.0.1:1/tally_reporting", 1)
	if err != nil {
		t.Fatalf("store.New() error = %v, want nil", err)
	}
	closed.Close()

	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		measureInstanceUsage(ctx, measure.New(closed, nil, instanceusage.Queries{}), 30, 400,
			slog.New(slog.NewJSONHandler(logs, nil)), 10*time.Millisecond)
		close(done)
	}()

	const failed = `"level":"WARN","msg":"could not measure instance usage"`
	for deadline := time.Now().Add(5 * time.Second); strings.Count(logs.String(), failed) < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("failed passes logged 5s after the start = %d, want 2:\n%s",
				strings.Count(logs.String(), failed), logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("measureInstanceUsage() did not return within 5s of the cancellation")
	}
}

// syncBuffer is a log destination the loop on another goroutine writes to
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestEnvExampleListsEveryVariable keeps the example file complete: a variable
// the server reads but nobody documents is one an operator finds out about from
// a failure.
func TestEnvExampleListsEveryVariable(t *testing.T) {
	example, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatalf("reading .env.example: %v", err)
	}

	for _, name := range config.EnvNames {
		if !strings.Contains(string(example), name) {
			t.Errorf(".env.example does not mention %s", name)
		}
	}
}

// sampleOf is the value of a label-free series in an exposition, and -1 where
// the exposition carries none.
func sampleOf(exposition, name string) float64 {
	for line := range strings.SplitSeq(exposition, "\n") {
		value, ok := strings.CutPrefix(line, name+" ")
		if !ok {
			continue
		}
		if parsed, err := strconv.ParseFloat(value, 64); err == nil {
			return parsed
		}
	}
	return -1
}

// assertRunFails checks that run refuses this configuration before it listens,
// and that the error says which variable to fix.
func assertRunFails(t *testing.T, want string) {
	t.Helper()

	err := run(context.Background())
	if err == nil {
		t.Fatalf("run() error = nil, want one mentioning %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("run() error = %q, want it to mention %q", err, want)
	}
}

// captureStdout points os.Stdout at a file for the rest of the test, which is
// where run writes its log, and returns the file.
func captureStdout(t *testing.T) *os.File {
	t.Helper()

	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("creating the file the log is captured in: %v", err)
	}
	original := os.Stdout
	os.Stdout = file
	t.Cleanup(func() {
		os.Stdout = original
		_ = file.Close()
	})
	return file
}

// freePort reserves a port by taking one from the kernel and handing it back.
// It is the closest a test gets to naming a free port before the server binds
// it.
func freePort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not a TCP address", listener.Addr())
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("releasing the reserved port: %v", err)
	}
	return addr.Port
}

// silentDatabase is the address of a listener nothing accepts on. The kernel
// completes the handshake from the listen backlog, so a client that dials it is
// connected and then blocks on its first read, which is what a database that
// stopped answering looks like to the pool.
func silentDatabase(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening as the silent database: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String()
}

// testClient is what every request in this file goes through. It reuses no
// connection: the transport pools one it never sent a request on when a dial
// and a freed idle connection race, and net/http holds Server.Shutdown for five
// seconds over such a connection before it counts it as idle. That is longer
// than the budget the shutdown assertions allow, so a pooled connection turns
// them into a coin flip. Nothing here is hot enough to miss the reuse.
var testClient = &http.Client{
	Timeout:   startupTimeout,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// get reads one URL off the running server and returns the body and the status
// it answered with.
func get(t *testing.T, url string) (string, int) {
	t.Helper()

	resp, err := testClient.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the body of %s: %v", url, err)
	}
	return string(body), resp.StatusCode
}

// waitForHealthz polls the liveness probe until the server answers it. A server
// that just started is still inside its unhealthy threshold, so the probe
// reports 200 even though the database behind it is unreachable.
func waitForHealthz(t *testing.T, port int, done <-chan error) {
	t.Helper()

	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)

	for deadline := time.Now().Add(startupTimeout); time.Now().Before(deadline); {
		select {
		case err := <-done:
			t.Fatalf("run() returned %v before the server answered", err)
		default:
		}

		resp, err := testClient.Get(url)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz = %d, want %d", resp.StatusCode, http.StatusOK)
		}
		return
	}
	t.Fatalf("the server did not answer on port %d within %v", port, startupTimeout)
}
