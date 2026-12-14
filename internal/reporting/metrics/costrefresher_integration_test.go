package metrics_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// reportingPassword is what the fixture sets on the engine's tally_reporting.
const reportingPassword = "cost-refresh-password"

// The instants of the cost fixture: a refresh in the afternoon of the 10th of
// June 2026, the newest snapshot an hour before it, and the midnights m0 to m8
// the trends read.
var (
	juneFrom   = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	refreshNow = time.Date(2026, 6, 10, 15, 30, 0, 0, time.UTC)
	newestAsOf = time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	m0         = time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
)

// newestTotals are the statement totals of the newest snapshot. p-member-3 left
// customer-a before the refresh, and p-member-4 billed nothing.
var newestTotals = []string{
	"os-prod/p-budget=4100.00",
	"os-prod/p-member-1=100.00",
	"os-prod/p-member-2=20.50",
	"os-prod/p-member-3=999.00",
	"os-prod/p-trend-1=125.00",
	"os-prod/p-trend-2=68.00",
}

// wantAll is what a refresh at refreshNow over the whole fixture exports.
func wantAll() map[string]float64 {
	return map[string]float64{
		// A budget with two shares and the total of the project's statement.
		`tally_project_budget{cloud="os-prod",project_id="p-budget"}`:                        5000,
		`tally_project_budget_warn_share{cloud="os-prod",project_id="p-budget",share="0.5"}`: 0.5,
		`tally_project_budget_warn_share{cloud="os-prod",project_id="p-budget",share="0.8"}`: 0.8,
		`tally_project_cost_to_date{cloud="os-prod",currency="EUR",project_id="p-budget"}`:   4100,
		// The override of June, and no statement in the snapshot.
		`tally_project_budget{cloud="os-prod",project_id="p-override"}`:                      1500,
		`tally_project_cost_to_date{cloud="os-prod",currency="EUR",project_id="p-override"}`: 0,
		// The members of customer-a now: p-member-1 and p-member-2, which is
		// related to it twice.
		`tally_project_budget{cloud="meta",project_id="customer-a"}`:                      900,
		`tally_project_cost_to_date{cloud="meta",currency="EUR",project_id="customer-a"}`: 120.5,
		// A member without a statement adds nothing.
		`tally_project_budget{cloud="meta",project_id="customer-b"}`:                      50,
		`tally_project_cost_to_date{cloud="meta",currency="EUR",project_id="customer-b"}`: 0,
		// A partner sums the sources of its managed_by relations.
		`tally_project_budget{cloud="partner",project_id="reseller-x"}`:                      300,
		`tally_project_cost_to_date{cloud="partner",currency="EUR",project_id="reseller-x"}`: 100,
		// The trends: p-trend-1 carries its own factor, p-trend-2 no registry row.
		`tally_project_cost_per_day{cloud="os-prod",currency="EUR",project_id="p-trend-1"}`:       40,
		`tally_project_cost_per_day_trend{cloud="os-prod",currency="EUR",project_id="p-trend-1"}`: 10,
		`tally_project_cost_anomaly_factor{cloud="os-prod",project_id="p-trend-1"}`:               3,
		`tally_project_cost_per_day{cloud="os-prod",currency="EUR",project_id="p-trend-2"}`:       25,
		`tally_project_cost_per_day_trend{cloud="os-prod",currency="EUR",project_id="p-trend-2"}`: 5,
		`tally_project_cost_anomaly_factor{cloud="os-prod",project_id="p-trend-2"}`:               2,
		`tally_cost_projects_dropped`:                float64(0),
		`tally_cost_to_date_as_of_timestamp_seconds`: float64(newestAsOf.Unix()),
		`tally_cost_anomaly_min_daily_cost`:          1,
	}
}

// costFixture is a registry and an engine database the cost refresher reads,
// the engine as tally_reporting.
type costFixture struct {
	reporting storetest.DB
	engine    enginestoretest.DB
	costs     *costs.Store
	// computed counts the times the newest snapshot was stored, so that each
	// one is a snapshot the cache has not seen.
	computed int
}

func TestCostRefresh(t *testing.T) {
	f := newCostFixture(t)
	f.seedRegistry(t)
	defaults := metrics.CostOptions{AnomalyFactor: 2, MinDailyCost: 1, MaxProjects: 10}

	r, reg, _ := f.refresher(t, f.costs, f.reporting.Store, defaults)

	t.Run("exports nothing while no snapshot is stored", func(t *testing.T) {
		costRefresh(t, r)
		assertCostSeries(t, reg, map[string]float64{})
	})

	f.seedTrendMidnights(t)
	f.seedNewest(t)

	t.Run("exports the budgets, the cost to date and the trends", func(t *testing.T) {
		costRefresh(t, r)
		assertCostSeries(t, reg, wantAll())
	})

	t.Run("reads no totals over an unchanged newest snapshot", func(t *testing.T) {
		costRefresh(t, r) // reads the newest snapshot into the cache
		// The engine never changes a stored snapshot; deleting its totals is
		// how this test tells a read of them from the cache.
		f.engineExec(t, `DELETE FROM cost_snapshot_totals WHERE as_of = $1`, newestAsOf)
		costRefresh(t, r)
		assertCostSeries(t, reg, wantAll())
		f.seedNewest(t)
	})

	t.Run("exports budgets and no cost to date over a snapshot of the previous month", func(t *testing.T) {
		july := metrics.CostOptions{
			AnomalyFactor: 2, MinDailyCost: 1, MaxProjects: 10,
			Now: func() time.Time { return time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC) },
		}
		r, reg, _ := f.refresher(t, f.costs, f.reporting.Store, july)
		costRefresh(t, r)

		want := map[string]float64{}
		for series, value := range wantAll() {
			if !strings.HasPrefix(series, "tally_project_cost_to_date{") {
				want[series] = value
			}
		}
		// July has no override, so p-override is back at its standing amount.
		want[`tally_project_budget{cloud="os-prod",project_id="p-override"}`] = 1000
		assertCostSeries(t, reg, want)
	})

	t.Run("keeps the trends with the highest last day above the limit", func(t *testing.T) {
		limited := metrics.CostOptions{AnomalyFactor: 2, MinDailyCost: 1, MaxProjects: 1, Now: fixedNow}
		r, reg, _ := f.refresher(t, f.costs, f.reporting.Store, limited)
		costRefresh(t, r)

		want := wantAll()
		for series := range want {
			if strings.Contains(series, `project_id="p-trend-2"`) {
				delete(want, series)
			}
		}
		want[`tally_cost_projects_dropped`] = 1
		assertCostSeries(t, reg, want)
	})

	t.Run("deletes the series of a project whose member was removed", func(t *testing.T) {
		f.reportingExec(t, `UPDATE projects SET metadata = '{}' WHERE external_id = 'p-budget'`)
		costRefresh(t, r)

		want := wantAll()
		for series := range want {
			if strings.Contains(series, `project_id="p-budget"`) {
				delete(want, series)
			}
		}
		assertCostSeries(t, reg, want)

		f.reportingExec(t, `UPDATE projects SET metadata = $1 WHERE external_id = 'p-budget'`,
			`{"cost_alerts": {"budget": {"amount": "5000.00", "warn_at": [0.8, 0.5]}}}`)
		costRefresh(t, r)
		assertCostSeries(t, reg, wantAll())
	})

	t.Run("skips the members the schema refuses with one warn line", func(t *testing.T) {
		r, reg, logs := f.refresher(t, f.costs, f.reporting.Store, defaults)
		first := f.seedProject(t, "openstack", "os-prod", "p-bad-1", `{"cost_alerts": {"budget": {"amount": "0"}}}`)
		f.seedProject(t, "openstack", "os-prod", "p-bad-2", `{"cost_alerts": {"anomaly_factor": 1}}`)
		costRefresh(t, r)
		f.reportingExec(t, `DELETE FROM projects WHERE external_id LIKE 'p-bad-%'`)

		assertCostSeries(t, reg, wantAll())
		lines := logs.lines("skipping cost alerts the schema refuses")
		if len(lines) != 1 || !strings.Contains(lines[0], "projects=2") ||
			!strings.Contains(lines[0], "first_project="+first.String()) {
			t.Errorf("the log holds %q, want one warn line with projects=2 and first_project=%s", lines, first)
		}
	})

	t.Run("leaves every gauge as it was when the engine read fails", func(t *testing.T) {
		engine := f.openCosts(t)
		r, reg, _ := f.refresher(t, engine, f.reporting.Store, defaults)
		costRefresh(t, r)
		engine.Close()

		err := r.Refresh(t.Context())
		if err == nil || !strings.Contains(err.Error(), "reading the cost snapshots") {
			t.Fatalf("Refresh() error = %v, want the failed read of the cost snapshots", err)
		}
		assertCostSeries(t, reg, wantAll())
	})

	t.Run("leaves every gauge as it was when the registry read fails", func(t *testing.T) {
		registry, err := store.New(t.Context(), f.reporting.URL, 2)
		if err != nil {
			t.Fatalf("store.New() error = %v", err)
		}
		r, reg, _ := f.refresher(t, f.costs, registry, defaults)
		costRefresh(t, r)
		registry.Close()

		err = r.Refresh(t.Context())
		if err == nil || !strings.Contains(err.Error(), "listing the projects with cost alerts") {
			t.Fatalf("Refresh() error = %v, want the failed read of the registry", err)
		}
		assertCostSeries(t, reg, wantAll())
	})

	t.Run("logs a failed refresh and keeps ticking", func(t *testing.T) {
		engine := f.openCosts(t)
		engine.Close()
		r, _, logs := f.refresher(t, engine, f.reporting.Store, defaults)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.Run(ctx, 10*time.Millisecond)
		}()
		deadline := time.Now().Add(10 * time.Second)
		for len(logs.lines("could not refresh the cost gauges")) < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("the log holds %q after 10s, want two failed refreshes", logs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run() has not returned 10s after its context was cancelled")
		}
	})

	t.Run("deletes every series once no snapshot is stored", func(t *testing.T) {
		costRefresh(t, r)
		assertCostSeries(t, reg, wantAll())

		f.engineExec(t, `DELETE FROM cost_snapshot_totals`)
		f.engineExec(t, `DELETE FROM cost_snapshots`)
		costRefresh(t, r)
		assertCostSeries(t, reg, map[string]float64{})
	})
}

// fixedNow is the clock of the fixture's refreshes.
func fixedNow() time.Time { return refreshNow }

// newCostFixture starts both databases and opens the engine one as
// tally_reporting.
func newCostFixture(t *testing.T) *costFixture {
	t.Helper()

	f := &costFixture{reporting: storetest.NewDB(t), engine: enginestoretest.NewDB(t)}
	if _, err := f.engine.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	f.costs = f.openCosts(t)
	return f
}

// openCosts opens a pool on the engine database as tally_reporting.
func (f *costFixture) openCosts(t *testing.T) *costs.Store {
	t.Helper()

	s, err := costs.New(t.Context(),
		enginestoretest.URLAs(t, f.engine.URL, enginestore.ReportingRole, reportingPassword), 2)
	if err != nil {
		t.Fatalf("costs.New() error = %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// refresher builds a CostRefresher over a registry of its own, at refreshNow
// unless opts names a clock, and returns the log it writes.
func (f *costFixture) refresher(t *testing.T, engine *costs.Store, registry *store.Store,
	opts metrics.CostOptions,
) (*metrics.CostRefresher, *prometheus.Registry, *syncBuffer) {
	t.Helper()

	if opts.Now == nil {
		opts.Now = fixedNow
	}
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return metrics.NewCostRefresher(registry, engine, metrics.New(reg), logger, opts), reg, logs
}

// seedRegistry registers the projects of the fixture and the relations of the
// two meta-projects and the partner.
func (f *costFixture) seedRegistry(t *testing.T) {
	t.Helper()

	f.seedProject(t, "openstack", "os-prod", "p-budget",
		`{"cost_alerts": {"budget": {"amount": "5000.00", "warn_at": [0.8, 0.5]}}}`)
	f.seedProject(t, "openstack", "os-prod", "p-override",
		`{"cost_alerts": {"budget": {"amount": "1000.00", "overrides": {"2026-06": "1500.00"}}}}`)
	f.seedProject(t, "openstack", "os-prod", "p-trend-1", `{"cost_alerts": {"anomaly_factor": 3}}`)
	// A project without the member is read by nothing.
	f.seedProject(t, "openstack", "os-prod", "p-plain", `{"owner": "someone"}`)

	customerA := f.seedProject(t, "meta", "meta", "customer-a", `{"cost_alerts": {"budget": {"amount": "900.00"}}}`)
	customerB := f.seedProject(t, "meta", "meta", "customer-b", `{"cost_alerts": {"budget": {"amount": "50.00"}}}`)
	resellerX := f.seedProject(t, "partner", "partner", "reseller-x", `{"cost_alerts": {"budget": {"amount": "300.00"}}}`)
	members := map[string]uuid.UUID{}
	for _, id := range []string{"p-member-1", "p-member-2", "p-member-3", "p-member-4"} {
		members[id] = f.seedProject(t, "openstack", "os-prod", id, `{}`)
	}
	since := juneFrom.AddDate(0, -1, 0)
	f.seedRelation(t, members["p-member-1"], customerA, "member_of", since, nil)
	f.seedRelation(t, members["p-member-2"], customerA, "member_of", since, nil)
	// A second relation to the same group adds the member once.
	f.seedRelation(t, members["p-member-2"], customerA, "managed_by", since, nil)
	left := refreshNow.Add(-24 * time.Hour)
	f.seedRelation(t, members["p-member-3"], customerA, "member_of", since, &left)
	f.seedRelation(t, members["p-member-4"], customerB, "member_of", since, nil)
	f.seedRelation(t, members["p-member-1"], resellerX, "managed_by", since, nil)
}

// seedProject registers one project and returns its id.
func (f *costFixture) seedProject(t *testing.T, platform, cloud, externalID, metadata string) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	if err := f.reporting.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO projects (platform, cloud, external_id, metadata) VALUES ($1, $2, $3, $4) RETURNING id`,
		platform, cloud, externalID, metadata).Scan(&id); err != nil {
		t.Fatalf("registering %s/%s: %v", cloud, externalID, err)
	}
	return id
}

// seedRelation writes one relation, closed at validTo where that is not nil.
func (f *costFixture) seedRelation(t *testing.T, source, target uuid.UUID, relationType string,
	validFrom time.Time, validTo *time.Time,
) {
	t.Helper()

	f.reportingExec(t, `INSERT INTO project_relations (source_id, target_id, relation_type, valid_from, valid_to)
	                    VALUES ($1, $2, $3, $4, $5)`, source, target, relationType, validFrom, validTo)
}

// seedTrendMidnights stores the snapshots of the midnights m0 to m8. Day k is
// [m(k+1), mk); p-trend-1 costs 40.00 on day 0 and 10.00 on every other,
// p-trend-2 25.00 and 5.00.
func (f *costFixture) seedTrendMidnights(t *testing.T) {
	t.Helper()

	for k := 8; k >= 0; k-- {
		days := 9 - k
		trend1, trend2 := 10*days, 5*days
		if k == 0 {
			trend1, trend2 = 10*8+40, 5*8+25
		}
		f.seedSnapshot(t, m0.AddDate(0, 0, -k), time.Now(),
			fmt.Sprintf("os-prod/p-trend-1=%d.00", trend1), fmt.Sprintf("os-prod/p-trend-2=%d.00", trend2))
	}
}

// seedNewest stores the newest snapshot again, as a snapshot computed anew.
func (f *costFixture) seedNewest(t *testing.T) {
	t.Helper()

	f.engineExec(t, `DELETE FROM cost_snapshot_totals WHERE as_of = $1`, newestAsOf)
	f.engineExec(t, `DELETE FROM cost_snapshots WHERE as_of = $1`, newestAsOf)
	f.computed++
	f.seedSnapshot(t, newestAsOf, newestAsOf.Add(time.Duration(f.computed)*time.Minute), newestTotals...)
}

// seedSnapshot stores one snapshot of June 2026 as the owner, with one EUR
// total per "key=amount".
func (f *costFixture) seedSnapshot(t *testing.T, asOf, computedAt time.Time, totals ...string) {
	t.Helper()

	f.engineExec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version, computed_at)
	                 VALUES ($1, $2, '2026-06', $3)`, juneFrom, asOf, computedAt)
	for _, total := range totals {
		key, amount, _ := strings.Cut(total, "=")
		f.engineExec(t, `INSERT INTO cost_snapshot_totals (period_from, as_of, project_id, total, currency)
		                 VALUES ($1, $2, $3, $4::numeric, 'EUR')`, juneFrom, asOf, key, amount)
	}
}

// engineExec runs one statement on the engine database as the owner.
func (f *costFixture) engineExec(t *testing.T, sql string, args ...any) {
	t.Helper()

	if _, err := f.engine.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// reportingExec runs one statement on the reporting database.
func (f *costFixture) reportingExec(t *testing.T, sql string, args ...any) {
	t.Helper()

	if _, err := f.reporting.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// costRefresh runs one refresh and fails the test unless it succeeded.
func costRefresh(t *testing.T, r *metrics.CostRefresher) {
	t.Helper()

	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
}

// costSeries reads the tally_project_ and tally_cost_ series off reg, keyed by
// their name and labels in the exposition's order.
func costSeries(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()

	return gaugesOf(t, reg, "tally_project_", "tally_cost_")
}

// gaugesOf reads the gauges off reg whose name starts with one of prefixes,
// keyed by their name and labels in the exposition's order.
func gaugesOf(t *testing.T, reg *prometheus.Registry, prefixes ...string) map[string]float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}
	found := map[string]float64{}
	for _, family := range families {
		name := family.GetName()
		if !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make([]string, 0, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", pair.GetName(), pair.GetValue()))
			}
			series := name
			if len(labels) > 0 {
				series += "{" + strings.Join(labels, ",") + "}"
			}
			found[series] = metric.GetGauge().GetValue()
		}
	}
	return found
}

// assertCostSeries fails the test unless reg carries exactly the cost series
// want holds.
func assertCostSeries(t *testing.T, reg *prometheus.Registry, want map[string]float64) {
	t.Helper()

	assertGauges(t, costSeries(t, reg), want)
}

// assertGauges fails the test unless got holds exactly the series want holds.
func assertGauges(t *testing.T, got, want map[string]float64) {
	t.Helper()

	for _, series := range slices.Sorted(maps.Keys(want)) {
		switch value, ok := got[series]; {
		case !ok:
			t.Errorf("no %s, want %v", series, want[series])
		case value != want[series]:
			t.Errorf("%s = %v, want %v", series, value, want[series])
		}
	}
	for _, series := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[series]; !ok {
			t.Errorf("%s = %v, want no such series", series, got[series])
		}
	}
}

// syncBuffer is a log destination a refresher on another goroutine writes to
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

// lines are the log lines that hold msg.
func (b *syncBuffer) lines(msg string) []string {
	var found []string
	for line := range strings.SplitSeq(b.String(), "\n") {
		if strings.Contains(line, msg) {
			found = append(found, line)
		}
	}
	return found
}
