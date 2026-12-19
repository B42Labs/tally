package httpapi

// This file drives the three instance usage operations through the full router,
// over a reporting database holding day rows and an engine database the router
// reads as tally_reporting. Every 200 is validated against the contract.

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// usageNow is the instant the router's clock is pinned at. The newest measured
// day of os-a is the one before it.
var usageNow = time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)

// usageDefaultDays and usageDefaults are the window and the thresholds of the
// router under test.
const usageDefaultDays = 10

var usageDefaults = instanceusage.Thresholds{
	IdleCPUPercent: 5, IdleNetworkBPS: 10240, IdleDiskBPS: 10240,
	OversizedCPUPercent: 30, OversizedMemoryPercent: 50,
}

// The three paths of the report.
const (
	usageListPath  = "/api/v1/reports/instance-usage"
	usageSumsPath  = usageListPath + "/projects"
	usageTrendPath = usageListPath + "/trend"
)

// usageFixture is the router over both databases.
type usageFixture struct {
	api
	// readAll is a token of the role the three operations take.
	readAll string
}

// newUsageAPI builds the full router over a reporting database with its clock at
// usageNow. report may be nil, which is a deployment without a metrics store.
func newUsageAPI(t *testing.T, s *store.Store, report *instanceusage.Report, logs io.Writer) api {
	t.Helper()

	q := sqlcgen.New(s.Pool())
	handler, err := NewRouter(Options{
		Logger:             slog.New(slog.NewJSONHandler(logs, nil)),
		DB:                 s,
		UnhealthyThreshold: time.Minute,
		Now:                func() time.Time { return usageNow },
		Queries:            q,
		Store:              s,
		AuthMode:           auth.ModeEnforced,
		InternalToken:      internalToken,
		Authenticator:      auth.NewStaticTokenAuthenticator(q),
		Pipeline:           ingest.New(registry.New(), false, nil, nil),
		Syncer: reconciliation.New(s, ingest.New(registry.New(), false, nil, nil),
			reconciliation.Config{}, map[string]reconciliation.Adapter{}, time.Now, 0, nil),
		InstanceUsage:           report,
		InstanceUsageDays:       usageDefaultDays,
		InstanceUsageThresholds: usageDefaults,
		InstanceLoadThresholds:  loadDefaults,
		InstanceLoadMinSeconds:  loadDefaultMinSeconds,
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	return api{store: s, queries: q, handler: handler}
}

// newUsageFixture seeds the instances every case reads: one idle, one shut off,
// one oversized and one without enough samples in p-1 of os-a, a busy one in
// p-2 and another idle one in os-b. The newest snapshot of July rates two.
func newUsageFixture(t *testing.T) usageFixture {
	t.Helper()

	reporting := storetest.NewDB(t)
	engine := enginestoretest.NewDB(t)
	if _, err := engine.Store.EnsureReportingRole(t.Context(), costRolePassword); err != nil {
		t.Fatalf("creating the login role tally_reporting: %v", err)
	}
	reader, err := costs.New(t.Context(),
		enginestoretest.URLAs(t, engine.URL, enginestore.ReportingRole, costRolePassword), 2)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(reader.Close)

	q := sqlcgen.New(reporting.Store.Pool())
	f := usageFixture{api: newUsageAPI(t, reporting.Store, instanceusage.New(q, reader), io.Discard)}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	for _, cloud := range []string{"os-a", "os-b"} {
		f.exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		           SELECT $1, $2::date - n, 0, 0 FROM generate_series(1, 10) n`, cloud, usageNow)
	}
	const medium = `{"vcpus": 4, "ram_gb": 8, "flavor": "medium"}`
	for _, i := range []struct {
		cloud, project, id, state, size         string
		active, measured                        int
		used, peak, usedRAM, peakRAM, peakBytes any
	}{
		{"os-a", "p-1", "vm-idle", "active", medium, 86400, 86400, "0.05", "0.1", "1", "2", "512.5"},
		{"os-a", "p-1", "vm-off", "shutoff", `{"vcpus": 2}`, 0, 0, "0", "0", "0", "0", "0"},
		{"os-a", "p-1", "vm-oversized", "active", medium, 86400, 86400, "0.5", "1", "2", "3", "4000000"},
		{"os-a", "p-1", "vm-unmeasured", "active", medium, 86400, 3600, nil, "0.1", nil, "2", "512"},
		{"os-a", "p-2", "vm-busy", "active", medium, 86400, 86400, "3", "3.5", "7", "7.5", "4000000"},
		{"os-b", "p-1", "vm-idle", "active", medium, 86400, 86400, "0.05", "0.1", "1", "2", "512"},
	} {
		f.exec(t, `INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                          size, last_event_type, last_event_at, first_event_at)
		           VALUES ($1, 'openstack', 'instance', $2, $3, $4, $5::jsonb, 'instance.update', $6, $6)`,
			i.cloud, i.id, i.project, i.state, i.size, usageNow.AddDate(0, 0, -50))
		f.exec(t, `INSERT INTO instance_usage_days (
		               cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		               reserved_vcpus, reserved_ram_gb, used_vcpus, used_ram_gb,
		               peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps)
		           SELECT $1, $2::date - n, $3, $4, $5::int, 86400 - $5::int, $6, 4, 8,
		                  $7::numeric, $8::numeric, $9::numeric, $10::numeric, $11::numeric, $11::numeric
		           FROM generate_series(1, 10) n`,
			i.cloud, usageNow, i.id, i.project, i.active, i.measured, i.used, i.usedRAM, i.peak, i.peakRAM, i.peakBytes)
	}

	july := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	execEngine(t, engine,
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`, july, asOf)
	execEngine(t, engine,
		`INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
		                                    from_ts, to_ts, amount, currency)
		 VALUES ($1, $2, 'instance', 'os-a', 'vm-idle', $1, $2, 3.50, 'EUR'),
		        ($1, $2, 'instance', 'os-a', 'vm-oversized', $1, $2, 1.25, 'EUR')`, july, asOf)
	return f
}

// exec runs one statement against the reporting database.
func (f usageFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()

	if _, err := f.store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("seeding the reporting database: %v", err)
	}
}

// get requests one path with the read_all token, validates the 200 against the
// contract and decodes it, every number kept as the text it was sent as.
func (f usageFixture) get(t *testing.T, path string) usageAnswer {
	t.Helper()

	rec := f.call(t, http.MethodGet, path, f.readAll, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200 (body %s)", path, rec.Code, rec.Body)
	}
	assertMatchesContract(t, path, rec)
	var a usageAnswer
	numbers(t, rec.Body.Bytes(), &a)
	a.body = rec.Body.String()
	return a
}

// usageAnswer is the 200 of any of the three operations.
type usageAnswer struct {
	Items      []map[string]any       `json:"items"`
	NextCursor *string                `json:"next_cursor"`
	Days       json.Number            `json:"days"`
	Thresholds map[string]json.Number `json:"thresholds"`
	AsOf       string                 `json:"as_of"`

	body string
}

// findingLines is every item of the list as cloud/resource id and finding.
func findingLines(a usageAnswer) []string {
	lines := make([]string, 0, len(a.Items))
	for _, item := range a.Items {
		lines = append(lines, fmt.Sprintf("%v/%v %v", item["cloud"], item["resource_id"], item["finding"]))
	}
	return lines
}

func TestInstanceUsage(t *testing.T) {
	f := newUsageFixture(t)
	trendOf := usageTrendPath + "?cloud=os-a&project_id=p-1"
	paths := []string{usageListPath, usageSumsPath, trendOf}

	t.Run("answers the three operations by the role of the token", func(t *testing.T) {
		_, project := seedAPIToken(t, f.queries, auth.RoleProject, []uuid.UUID{uuid.New()})

		for _, path := range paths {
			rec := f.call(t, http.MethodGet, path, "", nil)
			assertProblem(t, rec, http.StatusUnauthorized, problem.TypeUnauthorized)

			rec = f.call(t, http.MethodGet, path, project, nil)
			assertProblem(t, rec, http.StatusForbidden, problem.TypeForbidden)

			if rec = f.call(t, http.MethodGet, path, f.readAll, nil); rec.Code != http.StatusOK {
				t.Errorf("%s status = %d, want 200 (body %s)", path, rec.Code, rec.Body)
			}
		}
	})

	t.Run("lists the idle and the oversized with every member", func(t *testing.T) {
		a := f.get(t, usageListPath)

		want := []string{"os-a/vm-idle idle", "os-a/vm-off idle", "os-a/vm-oversized oversized", "os-b/vm-idle idle"}
		if got := findingLines(a); !slices.Equal(got, want) {
			t.Fatalf("items = %q, want %q", got, want)
		}
		if a.Days.String() != "10" || a.AsOf != "2026-07-11T12:00:00Z" || a.NextCursor != nil {
			t.Errorf("days %s, as_of %s, next_cursor %v, want 10, 2026-07-11T12:00:00Z and null", a.Days, a.AsOf, a.NextCursor)
		}
		if got, want := fmt.Sprint(a.Thresholds), "map[idle_cpu_percent:5 idle_disk_bps:10240 idle_network_bps:10240 "+
			"oversized_cpu_percent:30 oversized_memory_percent:50]"; got != want {
			t.Errorf("thresholds = %s, want %s", got, want)
		}

		for i, members := range []map[string]string{
			{
				"cloud": "os-a", "project_id": "p-1", "resource_id": "vm-idle", "finding": "idle", "state": "active",
				"flavor": "medium", "vcpus": "4.0000", "ram_gb": "8.0000",
				"window_from": "2026-07-01T00:00:00Z", "window_to": "2026-07-11T00:00:00Z", "measured_days": "10",
				"active_seconds": "864000", "shutoff_seconds": "0",
				"mean_cpu_percent": "1.2500", "peak_cpu_percent": "2.5000",
				"mean_memory_percent": "12.5000", "peak_memory_percent": "25.0000",
				"peak_network_bps": "512.5000", "peak_disk_bps": "512.5000",
				"costs": "[map[amount:3.50 currency:EUR]]", "cost_through": "2026-07-10T12:00:00Z",
			},
			{
				"cloud": "os-a", "project_id": "p-1", "resource_id": "vm-off", "finding": "idle", "state": "shutoff",
				"flavor": "<nil>", "vcpus": "2.0000", "ram_gb": "<nil>",
				"window_from": "2026-07-01T00:00:00Z", "window_to": "2026-07-11T00:00:00Z", "measured_days": "10",
				"active_seconds": "0", "shutoff_seconds": "864000",
				"mean_cpu_percent": "0.0000", "peak_cpu_percent": "0.0000",
				"mean_memory_percent": "<nil>", "peak_memory_percent": "<nil>",
				"peak_network_bps": "0.0000", "peak_disk_bps": "0.0000",
				"costs": "[]", "cost_through": "2026-07-10T12:00:00Z",
			},
		} {
			got := a.Items[i]
			if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, slices.Sorted(maps.Keys(members))) {
				t.Errorf("the members of item %d are %v, want %v", i, keys, slices.Sorted(maps.Keys(members)))
			}
			for member, value := range members {
				if fmt.Sprint(got[member]) != value {
					t.Errorf("%s of item %d = %v, want %s", member, i, got[member], value)
				}
			}
		}
	})

	t.Run("applies the window, the finding and the five thresholds of the request", func(t *testing.T) {
		for path, want := range map[string][]string{
			"?finding=idle":                          {"os-a/vm-idle idle", "os-a/vm-off idle", "os-b/vm-idle idle"},
			"?finding=oversized":                     {"os-a/vm-oversized oversized"},
			"?finding=unmeasured":                    {"os-a/vm-unmeasured unmeasured"},
			"?cloud=os-b":                            {"os-b/vm-idle idle"},
			"?project_id=p-2":                        {},
			"?cloud=os-a&project_id=p-1&days=90":     {},
			"?cloud=os-a&days=3&finding=oversized":   {"os-a/vm-oversized oversized"},
			"?cloud=os-a&oversized_cpu_percent=25":   {"os-a/vm-idle idle", "os-a/vm-off idle"},
			"?cloud=os-b&idle_cpu_percent=2.5":       {"os-b/vm-idle oversized"},
			"?cloud=os-b&idle_network_bps=512":       {"os-b/vm-idle oversized"},
			"?cloud=os-b&idle_disk_bps=512.01":       {"os-b/vm-idle idle"},
			"?cloud=os-a&oversized_memory_percent=0": {"os-a/vm-idle idle", "os-a/vm-off idle"},
		} {
			if got := findingLines(f.get(t, usageListPath+path)); !slices.Equal(got, want) {
				t.Errorf("%s = %q, want %q", path, got, want)
			}
		}

		const all = "?days=7&idle_cpu_percent=1.5&idle_network_bps=2097152&idle_disk_bps=0&" +
			"oversized_cpu_percent=100&oversized_memory_percent=12.25"
		for _, path := range []string{usageListPath, usageSumsPath} {
			a := f.get(t, path+all)
			got := fmt.Sprint(a.Days, " ", a.Thresholds)
			want := "7 map[idle_cpu_percent:1.5 idle_disk_bps:0 idle_network_bps:2097152 " +
				"oversized_cpu_percent:100 oversized_memory_percent:12.25]"
			if got != want {
				t.Errorf("%s names %s, want %s", path, got, want)
			}
		}
	})

	t.Run("refuses what the contract and the report cannot compare", func(t *testing.T) {
		for _, tc := range []struct {
			paths  []string
			params []string
		}{
			{[]string{usageListPath, usageSumsPath}, []string{
				"days=0", "days=91", "idle_cpu_percent=101", "idle_cpu_percent=NaN", "idle_network_bps=NaN",
				"idle_network_bps=Inf", "idle_disk_bps=-1", "oversized_cpu_percent=-0.5", "oversized_memory_percent=100.5",
			}},
			{[]string{usageListPath}, []string{
				"finding=busy", "limit=0", "cursor=not-a-cursor", "cursor=" + encodeCursor([]string{"os-a", "vm-idle", "x"}),
			}},
			{[]string{trendOf + "&"}, []string{"days=0", "days=401"}},
		} {
			for _, path := range tc.paths {
				for _, param := range tc.params {
					separator := "?"
					if strings.HasSuffix(path, "&") {
						separator = ""
					}
					rec := f.call(t, http.MethodGet, path+separator+param, f.readAll, nil)
					if rec.Code != http.StatusBadRequest {
						t.Errorf("%s with %s status = %d, want 400 (body %s)", path, param, rec.Code, rec.Body)
						continue
					}
					assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
				}
			}
		}
		for _, path := range []string{usageTrendPath, usageTrendPath + "?cloud=os-a", usageTrendPath + "?project_id=p-1"} {
			rec := f.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
		}
	})

	t.Run("walks the list a page at a time", func(t *testing.T) {
		var got []string
		pages := 0
		next := usageListPath + "?limit=1"
		for {
			a := f.get(t, next)
			pages++
			got = append(got, findingLines(a)...)
			if a.NextCursor == nil {
				break
			}
			if pages > 10 {
				t.Fatal("the walk did not end after 10 pages")
			}
			next = usageListPath + "?limit=1&cursor=" + *a.NextCursor
		}
		want := findingLines(f.get(t, usageListPath))
		if !slices.Equal(got, want) || pages != len(want) {
			t.Errorf("the walk served %q over %d pages, want %q over %d", got, pages, want, len(want))
		}
	})

	t.Run("sums the findings per cloud and project", func(t *testing.T) {
		a := f.get(t, usageSumsPath)
		want := []string{
			"os-a/p-1 idle map[costs:[map[amount:3.50 currency:EUR]] instances:2 ram_gb:8.0000 vcpus:6.0000] " +
				"oversized map[costs:[map[amount:1.25 currency:EUR]] instances:1 ram_gb:8.0000 vcpus:4.0000] unmeasured 1",
			"os-b/p-1 idle map[costs:[] instances:1 ram_gb:8.0000 vcpus:4.0000] " +
				"oversized map[costs:[] instances:0 ram_gb:0.0000 vcpus:0.0000] unmeasured 0",
		}
		got := make([]string, 0, len(a.Items))
		for _, item := range a.Items {
			got = append(got, fmt.Sprintf("%v/%v idle %v oversized %v unmeasured %v",
				item["cloud"], item["project_id"], item["idle"], item["oversized"], item["unmeasured"]))
		}
		if !slices.Equal(got, want) {
			t.Errorf("sums = %q, want %q", got, want)
		}
		if body := f.get(t, usageSumsPath+"?cloud=os-nowhere").body; !strings.Contains(body, `"items":[]`) {
			t.Errorf("the sums of a cloud nothing is measured of are answered %s, want items []", body)
		}
	})

	t.Run("reports the measured days of one project, oldest first", func(t *testing.T) {
		a := f.get(t, trendOf+"&days=2")
		want := []string{
			"2026-07-09 4 instances, 1 unmeasured, vcpus 0.5500 of 16.0000, ram 3.0000 of 32.0000",
			"2026-07-10 4 instances, 1 unmeasured, vcpus 0.5500 of 16.0000, ram 3.0000 of 32.0000",
		}
		got := make([]string, 0, len(a.Items))
		for _, item := range a.Items {
			got = append(got, fmt.Sprintf("%v %v instances, %v unmeasured, vcpus %v of %v, ram %v of %v",
				item["day"], item["instances"], item["unmeasured_instances"],
				item["used_vcpus"], item["reserved_vcpus"], item["used_ram_gb"], item["reserved_ram_gb"]))
		}
		if !slices.Equal(got, want) {
			t.Errorf("trend = %q, want %q", got, want)
		}
		if got := len(f.get(t, trendOf).Items); got != 10 {
			t.Errorf("the trend without days holds %d items, want the ten measured ones", got)
		}
		if body := f.get(t, usageTrendPath+"?cloud=os-a&project_id=p-unknown").body; strings.TrimSpace(body) != `{"items":[]}` {
			t.Errorf("an unknown project is answered %s, want items []", body)
		}
	})

	t.Run("answers no cost without an engine database", func(t *testing.T) {
		bare := usageFixture{
			api: newUsageAPI(t, f.store, instanceusage.New(f.queries, nil), io.Discard), readAll: f.readAll,
		}
		for _, item := range bare.get(t, usageListPath).Items {
			if fmt.Sprint(item["costs"]) != "[]" || item["cost_through"] != nil {
				t.Errorf("%s costs %v through %v, want [] through null", item["resource_id"], item["costs"], item["cost_through"])
			}
		}
	})

	t.Run("answers 404 without a metrics store", func(t *testing.T) {
		a := newUsageAPI(t, f.store, nil, io.Discard)
		for _, path := range paths {
			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
			if got := problemDetail(t, rec); got != noInstanceUsageDetail {
				t.Errorf("%s detail = %q, want %q", path, got, noInstanceUsageDetail)
			}
		}
	})

	t.Run("answers 500 when the database fails", func(t *testing.T) {
		closed, err := store.New(t.Context(), "postgres://nobody@127.0.0.1:1/none", 1)
		if err != nil {
			t.Fatalf("opening a second pool: %v", err)
		}
		closed.Close()

		for _, path := range paths {
			logs := &lockedBuffer{}
			// The tokens are read from the database that answers, the report
			// from the one that does not.
			a := newUsageAPI(t, f.store, instanceusage.New(sqlcgen.New(closed.Pool()), nil), logs)

			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != instanceUsageDetail {
				t.Errorf("%s detail = %q, want %q", path, got, instanceUsageDetail)
			}
			if line := errorLine(t, logs); line == nil || line["request_id"] == nil || line["error"] == nil {
				t.Errorf("%s logged %v, want an error line with the request id and the cause", path, line)
			}
		}
	})

	// The instances it seeds are part of every answer of the list after it.
	t.Run("refuses to sum more instances than the bound", func(t *testing.T) {
		f.exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		           VALUES ('os-many', $1::date - 1, 0, 0)`, usageNow)
		f.exec(t, `INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                          size, last_event_type, last_event_at, first_event_at)
		           SELECT 'os-many', 'openstack', 'instance', 'vm-' || lpad(n::text, 5, '0'), 'p-many', 'shutoff',
		                  '{"vcpus": 1}', 'instance.update', $1, $1
		           FROM generate_series(1, $2::int) AS n`, usageNow.AddDate(0, 0, -50), maxInstanceUsageSum+1)
		f.exec(t, `INSERT INTO instance_usage_days (
		               cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		               reserved_vcpus, reserved_ram_gb)
		           SELECT cloud, $1::date - 1, resource_id, project_id, 0, 86400, 0, 0, 0
		           FROM current_resources WHERE cloud = 'os-many'`, usageNow)
		logs := &lockedBuffer{}
		a := newUsageAPI(t, f.store, instanceusage.New(f.queries, nil), logs)

		const many = usageSumsPath + "?cloud=os-many&days=1"
		rec := a.call(t, http.MethodGet, many, f.readAll, nil)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeResultTooLarge)
		if got := problemDetail(t, rec); got != tooManyInstancesDetail {
			t.Errorf("detail = %q, want %q", got, tooManyInstancesDetail)
		}
		if !strings.Contains(logs.String(), "refusing an instance usage sum above the bound") {
			t.Errorf("the log holds no refusal:\n%s", logs)
		}

		// One instance fewer is a whole answer.
		f.exec(t, `DELETE FROM current_resources WHERE cloud = 'os-many' AND resource_id = 'vm-00001'`)
		items := f.get(t, many).Items
		if len(items) != 1 || !strings.Contains(fmt.Sprint(items[0]["idle"]), "instances:10000 ") {
			t.Errorf("sums = %v, want the one project with 10000 idle instances", items)
		}
	})
}

// TestInstanceUsageBeforeTheFirstPass holds the list to the empty page of a
// deployment that has measured no day yet.
func TestInstanceUsageBeforeTheFirstPass(t *testing.T) {
	db := storetest.NewDB(t)
	q := sqlcgen.New(db.Store.Pool())
	f := usageFixture{api: newUsageAPI(t, db.Store, instanceusage.New(q, nil), io.Discard)}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	body := f.get(t, usageListPath).body
	if !strings.Contains(body, `"items":[]`) || !strings.Contains(body, `"next_cursor":null`) {
		t.Errorf("the list is answered %s, want items [] and next_cursor null", body)
	}
}
