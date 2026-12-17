package httpapi

// This file drives the three network usage operations through the full router,
// over a reporting database holding the network of a cloud and its measured
// days, and an engine database the router reads as tally_reporting. Every 200
// is validated against the contract.

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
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
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// networkNow is the instant the router's clock is pinned at. The newest
// measured day of os-a is the one before it.
var networkNow = time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)

// networkDefaultDays is the threshold of the router under test.
const networkDefaultDays = 30

// The three paths of the report.
const (
	networkListPath    = "/api/v1/reports/network-usage"
	networkSumsPath    = networkListPath + "/projects"
	networkTrafficPath = networkListPath + "/traffic"
)

// networkFixture is the router over both databases.
type networkFixture struct {
	api
	// readAll is a token of the role the three operations take.
	readAll string
	// june is the regular run of June the billed month is read from.
	june uuid.UUID
}

// newNetworkAPI builds the full router over a reporting database with its
// clock at networkNow.
func newNetworkAPI(t *testing.T, s *store.Store, report *network.Report, logs io.Writer) api {
	t.Helper()

	q := sqlcgen.New(s.Pool())
	handler, err := NewRouter(Options{
		Logger:             slog.New(slog.NewJSONHandler(logs, nil)),
		DB:                 s,
		UnhealthyThreshold: time.Minute,
		Now:                func() time.Time { return networkNow },
		Queries:            q,
		Store:              s,
		AuthMode:           auth.ModeEnforced,
		InternalToken:      internalToken,
		Authenticator:      auth.NewStaticTokenAuthenticator(q),
		Pipeline:           ingest.New(registry.New(), false, nil, nil),
		Syncer: reconciliation.New(s, ingest.New(registry.New(), false, nil, nil),
			reconciliation.Config{}, map[string]reconciliation.Adapter{}, time.Now, 0, nil),
		Network:         report,
		NetworkIdleDays: networkDefaultDays,
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	return api{store: s, queries: q, handler: handler}
}

// newNetworkFixture seeds two observed clouds. os-a holds an unbound and a
// silent resource of p-1, an unmeasured and a used one of p-2 and a young
// floating IP of p-1, and is measured for all of July up to the day before
// networkNow. os-b holds nothing. The engine billed the egress of os-a in
// June.
func newNetworkFixture(t *testing.T) networkFixture {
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
	f := networkFixture{api: newNetworkAPI(t, reporting.Store, network.New(q, reader, true), io.Discard)}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := reporting.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("seeding the reporting database: %v", err)
		}
	}
	old := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	exec(`INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ('os-a', $1), ('os-b', $1)`,
		networkNow.Add(-time.Hour))
	exec(`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
	      SELECT 'os-a', d::date, 0, 0 FROM generate_series('2026-07-01'::date, '2026-07-30'::date, interval '1 day') d`)
	exec(`INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, port_id, bound, binding_since,
	                                     instance_ids, unmeasured_ports, last_active_day)
	      VALUES ('os-a', 'floating_ip', 'fip-1', 'p-1', '203.0.113.1', NULL, false, $1, '{}', 0, NULL),
	             ('os-a', 'router', 'r-1', 'p-1', 'edge', NULL, true, $1, '{vm-1}', 0, NULL),
	             ('os-a', 'floating_ip', 'fip-2', 'p-2', '203.0.113.2', 'port-lb', true, $1, '{}', 1, NULL),
	             ('os-a', 'router', 'r-2', 'p-2', 'core', NULL, true, $1, '{vm-2}', 0, '2026-07-20'),
	             ('os-a', 'floating_ip', 'fip-3', 'p-1', '203.0.113.3', NULL, false, $2, '{}', 0, NULL)`,
		old, networkNow.AddDate(0, 0, -2))
	exec(`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
	                                       measured_seconds, reserved_vcpus, reserved_ram_gb, peak_network_bps,
	                                       sent_bytes)
	      VALUES ('os-a', '2026-07-29', 'vm-1', 'p-1', 86400, 0, 86400, 1, 1, 100, 1000),
	             ('os-a', '2026-07-30', 'vm-1', 'p-1', 86400, 0, 86400, 1, 1, 100, 3000),
	             ('os-a', '2026-07-30', 'vm-2', 'p-2', 86400, 0, 86400, 1, 1, NULL, NULL)`)

	f.june = seedCostRun(t, engine, costRun{from: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), status: "completed"})
	for _, record := range []struct{ id, project, usage string }{
		{"vm-1", "p-1", `{"egress_gb": 1.5}`},
		{"vm-2", "p-2", `{"egress_gb": 2.25}`},
	} {
		execEngine(t, engine,
			`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
			                            state, from_ts, to_ts, seconds, usage)
			 SELECT id, 'os-a', 'openstack', 'instance', $2, $3, 'active', period_from, period_to,
			        extract(epoch FROM period_to - period_from)::bigint, $4::jsonb
			 FROM runs WHERE id = $1`, f.june, record.id, record.project, record.usage)
	}
	return f
}

// get requests one path with the read_all token, validates the 200 against
// the contract and decodes it, every number kept as the text it was sent as.
func (f networkFixture) get(t *testing.T, path string) networkAnswer {
	t.Helper()

	rec := f.call(t, http.MethodGet, path, f.readAll, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200 (body %s)", path, rec.Code, rec.Body)
	}
	assertMatchesContract(t, path, rec)
	var a networkAnswer
	numbers(t, rec.Body.Bytes(), &a)
	a.body = rec.Body.String()
	return a
}

// networkAnswer is the 200 of any of the three operations.
type networkAnswer struct {
	Items        []map[string]any `json:"items"`
	Clouds       []map[string]any `json:"clouds"`
	Days         []map[string]any `json:"days"`
	BilledMonths []map[string]any `json:"billed_months"`
	NextCursor   *string          `json:"next_cursor"`
	MinDays      any              `json:"min_days"`
	AsOf         string           `json:"as_of"`

	body string
}

func TestNetworkUsage(t *testing.T) {
	f := newNetworkFixture(t)
	trafficOf := networkTrafficPath + "?cloud=os-a"
	paths := []string{networkListPath, networkSumsPath, trafficOf}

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

	t.Run("lists the unbound and the silent with every member", func(t *testing.T) {
		a := f.get(t, networkListPath)

		want := []map[string]string{
			{
				"cloud": "os-a", "project_id": "p-1", "kind": "floating_ip", "resource_id": "fip-1",
				"name": "203.0.113.1", "finding": "unbound", "bound": "false",
				"binding_since": "2026-05-01T09:00:00Z", "idle_since": "2026-05-01T09:00:00Z",
				"last_active_day": "<nil>", "instances": "0", "unmeasured_ports": "0",
			},
			{
				"cloud": "os-a", "project_id": "p-1", "kind": "router", "resource_id": "r-1",
				"name": "edge", "finding": "silent", "bound": "true",
				"binding_since": "2026-05-01T09:00:00Z", "idle_since": "2026-05-01T09:00:00Z",
				"last_active_day": "<nil>", "instances": "1", "unmeasured_ports": "0",
			},
		}
		assertNetworkItems(t, a.Items, want)
		if fmt.Sprint(a.MinDays) != "30" || a.AsOf != "2026-07-31T12:00:00Z" || a.NextCursor != nil {
			t.Errorf("min_days %v, as_of %s, next_cursor %v, want 30, 2026-07-31T12:00:00Z and null",
				a.MinDays, a.AsOf, a.NextCursor)
		}
	})

	t.Run("filters by finding, kind, project and min_days", func(t *testing.T) {
		for path, want := range map[string][]string{
			networkListPath + "?finding=used":                          {"fip-3 used", "r-2 used"},
			networkListPath + "?finding=unmeasured":                    {"fip-2 unmeasured"},
			networkListPath + "?kind=router&finding=used":              {"r-2 used"},
			networkListPath + "?project_id=p-2&finding=used":           {"r-2 used"},
			networkListPath + "?cloud=os-a&kind=floating_ip":           {"fip-1 unbound"},
			networkListPath + "?min_days=1&finding=unbound":            {"fip-1 unbound", "fip-3 unbound"},
			networkListPath + "?finding=unbound":                       {"fip-1 unbound"},
			networkListPath + "?min_days=1&kind=router&finding=silent": {"r-1 silent"},
		} {
			var got []string
			for _, item := range f.get(t, path).Items {
				got = append(got, fmt.Sprintf("%v %v", item["resource_id"], item["finding"]))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s = %q, want %q", path, got, want)
			}
		}
		if a := f.get(t, networkListPath+"?min_days=1"); fmt.Sprint(a.MinDays) != "1" {
			t.Errorf("min_days = %v, want 1", a.MinDays)
		}
	})

	t.Run("pages across both kinds without a repeat or a gap", func(t *testing.T) {
		var walked []string
		path := networkListPath + "?finding=used&limit=1"
		for path != "" {
			a := f.get(t, path)
			for _, item := range a.Items {
				walked = append(walked, fmt.Sprintf("%v/%v", item["kind"], item["resource_id"]))
			}
			path = ""
			if a.NextCursor != nil {
				path = networkListPath + "?finding=used&limit=1&cursor=" + url.QueryEscape(*a.NextCursor)
			}
		}
		if want := []string{"floating_ip/fip-3", "router/r-2"}; !slices.Equal(walked, want) {
			t.Errorf("the walk served %q, want %q", walked, want)
		}
	})

	t.Run("refuses a cursor of another length and a min_days of 0", func(t *testing.T) {
		for _, path := range []string{
			networkListPath + "?cursor=" + url.QueryEscape(encodeCursor([]string{"os-a", "fip-1"})),
			networkListPath + "?cursor=" + url.QueryEscape(encodeCursor([]string{"os-a", "router", "r-1", "x"})),
			networkListPath + "?min_days=0",
			networkSumsPath + "?min_days=0",
			networkListPath + "?min_days=3651",
			networkListPath + "?kind=port",
			networkTrafficPath,
			networkTrafficPath + "?cloud=os-a&days=401",
		} {
			rec := f.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
		}
	})

	t.Run("sums per project and per cloud with every member", func(t *testing.T) {
		a := f.get(t, networkSumsPath)

		want := []string{
			"os-a/p-1 fip map[silent:0 unbound:1 unmeasured:0 used:1] routers map[silent:1 unbound:0 unmeasured:0 used:0] sent 3000",
			"os-a/p-2 fip map[silent:0 unbound:0 unmeasured:1 used:0] routers map[silent:0 unbound:0 unmeasured:0 used:1] sent <nil>",
		}
		if got := networkSumLines(a.Items, "project_id"); !slices.Equal(got, want) {
			t.Errorf("items =\n%q\nwant\n%q", got, want)
		}
		want = []string{
			"os-a/ fip map[silent:0 unbound:1 unmeasured:1 used:1] routers map[silent:1 unbound:0 unmeasured:0 used:1] sent 3000" +
				" observed 2026-07-31T11:00:00Z last 2026-07-30",
			"os-b/ fip map[silent:0 unbound:0 unmeasured:0 used:0] routers map[silent:0 unbound:0 unmeasured:0 used:0] sent <nil>" +
				" observed 2026-07-31T11:00:00Z last <nil>",
		}
		if got := networkSumLines(a.Clouds, ""); !slices.Equal(got, want) {
			t.Errorf("clouds =\n%q\nwant\n%q", got, want)
		}
		if fmt.Sprint(a.MinDays) != "30" || a.AsOf != "2026-07-31T12:00:00Z" {
			t.Errorf("min_days %v, as_of %s, want 30 and 2026-07-31T12:00:00Z", a.MinDays, a.AsOf)
		}

		a = f.get(t, networkSumsPath+"?project_id=p-2")
		if got, want := networkSumLines(a.Clouds, ""), []string{
			"os-a/ fip map[silent:0 unbound:0 unmeasured:1 used:0] routers map[silent:0 unbound:0 unmeasured:0 used:1] sent <nil>" +
				" observed 2026-07-31T11:00:00Z last 2026-07-30",
		}; !slices.Equal(got, want) {
			t.Errorf("clouds of p-2 =\n%q\nwant\n%q", got, want)
		}
	})

	t.Run("serves the measured days and the billed months", func(t *testing.T) {
		// Only two of the 30 measured days had an instance.
		a := f.get(t, trafficOf)
		if got, want := trafficDayLines(a.Days), []string{"2026-07-29 1000 1/0", "2026-07-30 3000 2/1"}; !slices.Equal(got, want) {
			t.Errorf("days = %q, want %q", got, want)
		}
		// June ends where the 30 days begin, so it does not overlap them.
		if len(a.BilledMonths) != 0 {
			t.Errorf("billed_months = %v, want none", a.BilledMonths)
		}

		for path, want := range map[string]string{
			trafficOf + "&days=40":                 fmt.Sprintf("2026-06-01T00:00:00Z 2026-07-01T00:00:00Z %s 3.7500", f.june),
			trafficOf + "&days=40&project_id=p-1":  fmt.Sprintf("2026-06-01T00:00:00Z 2026-07-01T00:00:00Z %s 1.5000", f.june),
			trafficOf + "&days=400&project_id=p-2": fmt.Sprintf("2026-06-01T00:00:00Z 2026-07-01T00:00:00Z %s 2.2500", f.june),
		} {
			a := f.get(t, path)
			var got []string
			for _, m := range a.BilledMonths {
				got = append(got, fmt.Sprintf("%v %v %v %v", m["period_from"], m["period_to"], m["run_id"], m["egress_gb"]))
			}
			if !slices.Equal(got, []string{want}) {
				t.Errorf("%s billed_months = %q, want %q", path, got, want)
			}
		}

		a = f.get(t, trafficOf+"&project_id=p-1&days=2")
		if got, want := trafficDayLines(a.Days), []string{"2026-07-29 1000 1/0", "2026-07-30 3000 1/0"}; !slices.Equal(got, want) {
			t.Errorf("the days of p-1 = %q, want %q", got, want)
		}
	})

	t.Run("answers an unknown cloud or project with empty arrays", func(t *testing.T) {
		for path, want := range map[string]string{
			networkListPath + "?cloud=os-unknown":                    `"items":[]`,
			networkListPath + "?project_id=p-unknown":                `"items":[]`,
			networkSumsPath + "?cloud=os-unknown":                    `"clouds":[],"items":[],`,
			networkSumsPath + "?project_id=p-unknown":                `"clouds":[],"items":[],`,
			networkTrafficPath + "?cloud=os-unknown":                 `{"billed_months":[],"days":[]}`,
			networkTrafficPath + "?cloud=os-a&project_id=p-unknown":  `{"billed_months":[],"days":[]}`,
			networkTrafficPath + "?cloud=os-b&project_id=p-1&days=1": `{"billed_months":[],"days":[]}`,
		} {
			if body := f.get(t, path).body; !strings.Contains(body, want) {
				t.Errorf("%s = %s, want it to carry %s", path, body, want)
			}
		}
	})

	t.Run("lists the unbound and no days without a metrics store or an engine", func(t *testing.T) {
		bare := networkFixture{
			api:     newNetworkAPI(t, f.store, network.New(f.queries, nil, false), io.Discard),
			readAll: f.readAll,
		}

		var got []string
		for _, item := range bare.get(t, networkListPath).Items {
			got = append(got, fmt.Sprintf("%v %v", item["resource_id"], item["finding"]))
		}
		if want := []string{"fip-1 unbound"}; !slices.Equal(got, want) {
			t.Errorf("items = %q, want %q", got, want)
		}

		a := bare.get(t, trafficOf+"&days=40")
		if strings.TrimSpace(a.body) != `{"billed_months":[],"days":[]}` {
			t.Errorf("traffic = %s, want no days and no billed months", a.body)
		}
		for _, c := range bare.get(t, networkSumsPath).Clouds {
			if c["sent_bytes"] != nil || c["last_day"] != nil {
				t.Errorf("cloud %v sent %v on %v, want null on null", c["cloud"], c["sent_bytes"], c["last_day"])
			}
		}
	})

	t.Run("answers 500 when the database fails", func(t *testing.T) {
		closed, err := store.New(t.Context(), "postgres://nobody@127.0.0.1:1/none", 1)
		if err != nil {
			t.Fatalf("opening a second pool: %v", err)
		}
		closed.Close()

		for path, cause := range map[string]string{
			networkListPath: "listing the network usage: ",
			networkSumsPath: "summing the network usage: ",
			trafficOf:       "reading the newest measured day of os-a: ",
		} {
			logs := &lockedBuffer{}
			// The tokens are read from the database that answers, the report
			// from the one that does not.
			a := newNetworkAPI(t, f.store, network.New(sqlcgen.New(closed.Pool()), nil, true), logs)

			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != networkUsageDetail {
				t.Errorf("%s detail = %q, want %q", path, got, networkUsageDetail)
			}
			line := errorLine(t, logs)
			if line == nil || line["request_id"] == nil || !strings.Contains(fmt.Sprint(line["error"]), cause) {
				t.Errorf("%s logged %v, want an error line with the request id and %q", path, line, cause)
			}
		}
	})

	t.Run("answers 500 when the engine database fails", func(t *testing.T) {
		closed, err := costs.New(t.Context(), "postgres://nobody@127.0.0.1:1/none", 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()
		logs := &lockedBuffer{}
		// The reporting database answers, so the days are read and the billed
		// months are what fails.
		a := newNetworkAPI(t, f.store, network.New(f.queries, closed, true), logs)

		rec := a.call(t, http.MethodGet, trafficOf, f.readAll, nil)
		assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
		if got := problemDetail(t, rec); got != networkUsageDetail {
			t.Errorf("detail = %q, want %q", got, networkUsageDetail)
		}
		const cause = "reading the billed quantities: "
		line := errorLine(t, logs)
		if line == nil || line["request_id"] == nil || !strings.Contains(fmt.Sprint(line["error"]), cause) {
			t.Errorf("logged %v, want an error line with the request id and %q", line, cause)
		}
	})
}

// assertNetworkItems fails the test unless the items carry exactly the members
// want names, each rendered as text.
func assertNetworkItems(t *testing.T, items []map[string]any, want []map[string]string) {
	t.Helper()

	if len(items) != len(want) {
		t.Fatalf("items = %v, want %d", items, len(want))
	}
	for i, members := range want {
		if len(items[i]) != len(members) {
			t.Errorf("item %d carries %d members, want %d: %v", i, len(items[i]), len(members), items[i])
		}
		for name, value := range members {
			if got := fmt.Sprint(items[i][name]); got != value {
				t.Errorf("item %d %s = %s, want %s", i, name, got, value)
			}
		}
	}
}

// networkSumLines renders the sums as cloud/project, the counts of each kind
// and the sent bytes, and for a cloud entry when it was listed and its newest
// day.
func networkSumLines(entries []map[string]any, project string) []string {
	lines := make([]string, len(entries))
	for i, e := range entries {
		id := ""
		if project != "" {
			id = fmt.Sprint(e[project])
		}
		lines[i] = fmt.Sprintf("%v/%s fip %v routers %v sent %v", e["cloud"], id, e["floating_ips"], e["routers"],
			e["sent_bytes"])
		if project == "" {
			lines[i] += fmt.Sprintf(" observed %v last %v", e["observed_at"], e["last_day"])
		}
	}
	return lines
}

// trafficDayLines renders the days as day, sent bytes and instances over
// unmeasured instances.
func trafficDayLines(days []map[string]any) []string {
	lines := make([]string, len(days))
	for i, d := range days {
		lines[i] = fmt.Sprintf("%v %v %v/%v", d["day"], d["sent_bytes"], d["instances"], d["unmeasured_instances"])
	}
	return lines
}
