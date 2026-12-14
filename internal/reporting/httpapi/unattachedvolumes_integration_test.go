package httpapi

// This file drives the two unattached-volume operations through the full
// router, over a reporting database holding projection rows and an engine
// database the router reads as tally_reporting. Every 200 is validated against
// the contract.

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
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
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// unattachedNow is the instant the router's clock is pinned at, which every
// age of the cases is measured from.
var unattachedNow = time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)

// unattachedDaysAgo is the instant d days before unattachedNow.
func unattachedDaysAgo(d int) time.Time { return unattachedNow.AddDate(0, 0, -d) }

// The two routes of the report.
const (
	unattachedListPath = "/api/v1/reports/unattached-volumes"
	unattachedSumsPath = unattachedListPath + "/projects"
)

// unattachedRow is one projection row a case seeds. A nil since is the NULL
// state_since of a row the background pass has not filled.
type unattachedRow struct {
	cloud, platform, resourceType, id, project, state, size string
	since                                                   *time.Time
}

// unattachedFixture is the router over both databases.
type unattachedFixture struct {
	api
	engine enginestoretest.DB
	// readAll is a token of the role both operations take.
	readAll string
}

// newUnattachedFixture seeds the volumes every case reads and builds the
// router over them. vol-40 is available since the 16th of May, and the closing
// snapshot of May and the newest one of June each hold a row of its state run.
func newUnattachedFixture(t *testing.T) unattachedFixture {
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

	f := unattachedFixture{api: newUnattachedAPI(t, reporting.Store, reader, io.Discard), engine: engine}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	forty, ten := unattachedDaysAgo(40), unattachedDaysAgo(10)
	seedUnattached(t, reporting.Store,
		unattachedRow{"os-a", "openstack", "volume", "vol-40", "p-1", "available", `{"size_gb": 100, "type": "ssd"}`, &forty},
		unattachedRow{"os-a", "openstack", "volume", "vol-decimal", "p-1", "available", `{"size_gb": 12.5}`, &forty},
		unattachedRow{"os-a", "openstack", "volume", "vol-in-use", "p-1", "in-use", `{"size_gb": 10}`, &forty},
		unattachedRow{"os-a", "openstack", "volume", "vol-deleted", "p-1", "deleted", `{"size_gb": 10}`, &forty},
		unattachedRow{"os-a", "openstack", "volume", "vol-10", "p-1", "available", `{"size_gb": 10}`, &ten},
		unattachedRow{"os-a", "openstack", "volume", "vol-unfilled", "p-1", "available", `{"size_gb": 10}`, nil},
		unattachedRow{"os-a", "openstack", "instance", "inst-40", "p-1", "available", `{}`, &forty},
		unattachedRow{"os-a", "gardener", "volume", "vol-gardener", "p-1", "available", `{"size_gb": 10}`, &forty},
		unattachedRow{"os-b", "openstack", "volume", "vol-error", "p-2", "error", `{"size_gb": "12"}`, &forty},
		unattachedRow{"os-b", "openstack", "volume", "vol-sizeless", "p-3", "available", `{}`, &forty},
	)

	june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	may := june.AddDate(0, -1, 0)
	asOf := time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)
	execEngine(t, engine,
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1'), ($2, $3, 'v1')`,
		may, june, asOf)
	execEngine(t, engine,
		`INSERT INTO cost_snapshot_resources (period_from, as_of, resource_type, cloud, resource_id,
		                                     state, state_from, amount, currency)
		 VALUES ($1, $2, 'volume', 'os-a', 'vol-40', 'available', $4, 1.50, 'EUR'),
		        ($2, $3, 'volume', 'os-a', 'vol-40', 'available', $2, 2.00, 'EUR')`,
		may, june, asOf, forty)
	return f
}

// newUnattachedAPI builds the full router over a reporting database with its
// clock at unattachedNow and a threshold of 30 days, reading rated cost through
// reader, which may be nil, and logging into logs.
func newUnattachedAPI(t *testing.T, s *store.Store, reader *costs.Store, logs io.Writer) api {
	t.Helper()

	q := sqlcgen.New(s.Pool())
	handler, err := NewRouter(Options{
		Logger:             slog.New(slog.NewJSONHandler(logs, nil)),
		DB:                 s,
		UnhealthyThreshold: time.Minute,
		Now:                func() time.Time { return unattachedNow },
		Queries:            q,
		Store:              s,
		AuthMode:           auth.ModeEnforced,
		InternalToken:      internalToken,
		Authenticator:      auth.NewStaticTokenAuthenticator(q),
		Pipeline:           ingest.New(registry.New(), false, nil, nil),
		Syncer: reconciliation.New(s, ingest.New(registry.New(), false, nil, nil),
			reconciliation.Config{}, map[string]reconciliation.Adapter{}, time.Now, 0, nil),
		Costs:             reader,
		UnattachedMinDays: 30,
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	return api{store: s, queries: q, handler: handler}
}

// seedUnattached writes projection rows with the state_since each names.
func seedUnattached(t *testing.T, s *store.Store, rows ...unattachedRow) {
	t.Helper()

	for _, r := range rows {
		if _, err := s.Pool().Exec(t.Context(),
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at, state_since)
			 VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, 'volume.update', $8, $8, $9)`,
			r.cloud, r.platform, r.resourceType, r.id, r.project, r.state, r.size,
			unattachedDaysAgo(50), r.since); err != nil {
			t.Fatalf("seeding %s: %v", r.id, err)
		}
	}
}

// get requests one path of the report with the read_all token and validates a
// 200 against the contract.
func (f unattachedFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()

	rec := f.call(t, http.MethodGet, path, f.readAll, nil)
	if rec.Code == http.StatusOK {
		assertMatchesContract(t, path, rec)
	}
	return rec
}

// unattachedAnswer is the 200 of either operation, its items kept as decoded
// maps with every number as the text it was sent as.
type unattachedAnswer struct {
	Items      []map[string]any `json:"items"`
	NextCursor *string          `json:"next_cursor"`
	MinDays    json.Number      `json:"min_days"`
	AsOf       string           `json:"as_of"`
}

// answerOf decodes the 200 of either operation.
func answerOf(t *testing.T, rec *httptest.ResponseRecorder) unattachedAnswer {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var a unattachedAnswer
	numbers(t, rec.Body.Bytes(), &a)
	return a
}

// volumeKeys is the cloud and resource id of every item, in order.
func volumeKeys(items []map[string]any) []string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, fmt.Sprint(item["cloud"], "/", item["resource_id"]))
	}
	return keys
}

// projectSums renders every item of the sums as cloud/project, the count, the
// size and the costs.
func projectSums(items []map[string]any) []string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		lines = append(lines, fmt.Sprintf("%v/%v %v %v %v",
			item["cloud"], item["project_id"], item["volumes"], item["size_gb"], item["costs"]))
	}
	return lines
}

func TestUnattachedVolumes(t *testing.T) {
	f := newUnattachedFixture(t)
	past30 := []string{"os-a/vol-40", "os-a/vol-decimal", "os-b/vol-error", "os-b/vol-sizeless"}

	t.Run("answers both operations by the role of the token", func(t *testing.T) {
		_, project := seedAPIToken(t, f.queries, auth.RoleProject, []uuid.UUID{uuid.New()})
		_, admin := seedAPIToken(t, f.queries, auth.RoleAdmin, nil)

		for _, path := range []string{unattachedListPath, unattachedSumsPath} {
			rec := f.call(t, http.MethodGet, path, "", nil)
			assertProblem(t, rec, http.StatusUnauthorized, problem.TypeUnauthorized)

			rec = f.call(t, http.MethodGet, path, project, nil)
			assertProblem(t, rec, http.StatusForbidden, problem.TypeForbidden)

			for _, token := range []string{f.readAll, admin} {
				if rec = f.call(t, http.MethodGet, path, token, nil); rec.Code != http.StatusOK {
					t.Errorf("%s status = %d, want 200 (body %s)", path, rec.Code, rec.Body)
				}
			}
		}
	})

	t.Run("lists the volumes past the threshold with the ten members", func(t *testing.T) {
		a := answerOf(t, f.get(t, unattachedListPath))

		if got := volumeKeys(a.Items); !slices.Equal(got, past30) {
			t.Fatalf("items = %v, want %v", got, past30)
		}
		if a.MinDays.String() != "30" || a.AsOf != "2026-06-25T12:00:00Z" || a.NextCursor != nil {
			t.Errorf("min_days %s, as_of %s, next_cursor %v, want 30, 2026-06-25T12:00:00Z and null",
				a.MinDays, a.AsOf, a.NextCursor)
		}

		got := a.Items[0]
		want := map[string]string{
			"cloud":              "os-a",
			"project_id":         "p-1",
			"resource_id":        "vol-40",
			"state":              "available",
			"state_since":        "2026-05-16T12:00:00Z",
			"unattached_seconds": "3456000",
			"size_gb":            "100.0000",
			"volume_type":        "ssd",
			"costs":              "[map[amount:3.50 currency:EUR]]",
			"cost_through":       "2026-06-25T10:00:00Z",
		}
		if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, slices.Sorted(maps.Keys(want))) {
			t.Errorf("the members of vol-40 are %v, want %v", keys, slices.Sorted(maps.Keys(want)))
		}
		for member, value := range want {
			if fmt.Sprint(got[member]) != value {
				t.Errorf("%s of vol-40 = %v, want %s", member, got[member], value)
			}
		}
	})

	t.Run("applies the deployment's threshold unless the request names one", func(t *testing.T) {
		a := answerOf(t, f.get(t, unattachedListPath+"?min_days=0"))
		want := []string{"os-a/vol-10", "os-a/vol-40", "os-a/vol-decimal", "os-b/vol-error", "os-b/vol-sizeless"}
		if got := volumeKeys(a.Items); !slices.Equal(got, want) || a.MinDays.String() != "0" {
			t.Errorf("items = %v at min_days %s, want %v at 0", got, a.MinDays, want)
		}

		sums := answerOf(t, f.get(t, unattachedSumsPath))
		if sums.MinDays.String() != "30" || sums.AsOf != "2026-06-25T12:00:00Z" {
			t.Errorf("the sums answer min_days %s and as_of %s, want 30 and 2026-06-25T12:00:00Z",
				sums.MinDays, sums.AsOf)
		}

		for _, path := range []string{unattachedListPath, unattachedSumsPath} {
			for _, days := range []string{"-1", "3651"} {
				rec := f.call(t, http.MethodGet, path+"?min_days="+days, f.readAll, nil)
				assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			}
		}
	})

	t.Run("narrows to a cloud and to a project", func(t *testing.T) {
		for path, want := range map[string][]string{
			unattachedListPath + "?cloud=os-b":                     {"os-b/vol-error", "os-b/vol-sizeless"},
			unattachedListPath + "?project_id=p-3":                 {"os-b/vol-sizeless"},
			unattachedListPath + "?cloud=os-a&project_id=p-1":      {"os-a/vol-40", "os-a/vol-decimal"},
			unattachedListPath + "?cloud=os-nowhere":               {},
			unattachedListPath + "?cloud=os-nowhere&min_days=3650": {},
		} {
			if got := volumeKeys(answerOf(t, f.get(t, path)).Items); !slices.Equal(got, want) {
				t.Errorf("%s = %v, want %v", path, got, want)
			}
		}

		body := f.get(t, unattachedListPath+"?cloud=os-nowhere").Body.String()
		if !strings.Contains(body, `"items":[]`) || !strings.Contains(body, `"next_cursor":null`) {
			t.Errorf("a cloud nothing matches is answered %s, want items [] and next_cursor null", body)
		}
		body = f.get(t, unattachedSumsPath+"?cloud=os-nowhere").Body.String()
		if !strings.Contains(body, `"items":[]`) {
			t.Errorf("the sums of a cloud nothing matches are answered %s, want items []", body)
		}
	})

	t.Run("walks the list a page at a time", func(t *testing.T) {
		var got []string
		pages := 0
		next := unattachedListPath + "?limit=2&min_days=0"
		for {
			a := answerOf(t, f.get(t, next))
			pages++
			got = append(got, volumeKeys(a.Items)...)
			if a.NextCursor == nil {
				break
			}
			if pages > 10 {
				t.Fatal("the walk did not end after 10 pages")
			}
			next = unattachedListPath + "?limit=2&min_days=0&cursor=" + *a.NextCursor
		}
		want := []string{"os-a/vol-10", "os-a/vol-40", "os-a/vol-decimal", "os-b/vol-error", "os-b/vol-sizeless"}
		if !slices.Equal(got, want) || pages != 3 {
			t.Errorf("the walk served %v over %d pages, want %v over 3", got, pages, want)
		}

		for _, cursor := range []string{"not-a-cursor", encodeCursor([]string{"os-a", "vol-40", "x"})} {
			rec := f.call(t, http.MethodGet, unattachedListPath+"?cursor="+cursor, f.readAll, nil)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			if got := problemDetail(t, rec); got != badCursorDetail {
				t.Errorf("cursor %q detail = %q, want %q", cursor, got, badCursorDetail)
			}
		}
	})

	t.Run("lists a volume without a size_gb as null and adds nothing to its project", func(t *testing.T) {
		a := answerOf(t, f.get(t, unattachedListPath+"?cloud=os-b"))
		for _, item := range a.Items {
			if item["size_gb"] != nil {
				t.Errorf("size_gb of %s = %v, want null", item["resource_id"], item["size_gb"])
			}
		}
		if item := a.Items[0]; item["volume_type"] != nil || fmt.Sprint(item["costs"]) != "[]" ||
			fmt.Sprint(item["cost_through"]) != "2026-06-25T10:00:00Z" {
			t.Errorf("vol-error = %v, want no volume_type, no costs and the snapshot's as_of", item)
		}
	})

	t.Run("sums the volumes per cloud and project", func(t *testing.T) {
		a := answerOf(t, f.get(t, unattachedSumsPath))
		want := []string{
			"os-a/p-1 2 112.5000 [map[amount:3.50 currency:EUR]]",
			"os-b/p-2 1 0.0000 []",
			"os-b/p-3 1 0.0000 []",
		}
		if got := projectSums(a.Items); !slices.Equal(got, want) {
			t.Errorf("sums = %v, want %v", got, want)
		}

		a = answerOf(t, f.get(t, unattachedSumsPath+"?project_id=p-2&min_days=0"))
		if got, want := projectSums(a.Items), []string{"os-b/p-2 1 0.0000 []"}; !slices.Equal(got, want) {
			t.Errorf("the sums of p-2 = %v, want %v", got, want)
		}
	})

	t.Run("answers no cost without an engine database", func(t *testing.T) {
		bare := unattachedFixture{api: newUnattachedAPI(t, f.store, nil, io.Discard), readAll: f.readAll}

		a := answerOf(t, bare.get(t, unattachedListPath))
		if got := volumeKeys(a.Items); !slices.Equal(got, past30) {
			t.Fatalf("items = %v, want %v", got, past30)
		}
		for _, item := range a.Items {
			if fmt.Sprint(item["costs"]) != "[]" || item["cost_through"] != nil {
				t.Errorf("%s costs %v through %v, want [] through null",
					item["resource_id"], item["costs"], item["cost_through"])
			}
		}

		sums := answerOf(t, bare.get(t, unattachedSumsPath))
		for _, item := range sums.Items {
			if fmt.Sprint(item["costs"]) != "[]" {
				t.Errorf("%s/%s costs %v, want []", item["cloud"], item["project_id"], item["costs"])
			}
		}
	})

	t.Run("answers 500 while the engine database is unreachable", func(t *testing.T) {
		reader, err := costs.New(t.Context(),
			"postgres://tally_reporting:unused@127.0.0.1:1/tally?sslmode=disable&connect_timeout=2", 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		t.Cleanup(reader.Close)

		for _, path := range []string{unattachedListPath, unattachedSumsPath} {
			logs := &lockedBuffer{}
			a := newUnattachedAPI(t, f.store, reader, logs)

			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != unattachedVolumesDetail {
				t.Errorf("%s detail = %q, want %q", path, got, unattachedVolumesDetail)
			}
			line := errorLine(t, logs)
			if line == nil || line["request_id"] == nil ||
				!strings.Contains(fmt.Sprint(line["error"]), "pricing the unattached volumes: ") {
				t.Errorf("%s logged %v, want an error line with the request id and the wrapped cause", path, line)
			}
		}
	})

	// Last, because the volumes it seeds are part of every answer after it.
	t.Run("refuses to sum more volumes than the bound", func(t *testing.T) {
		if _, err := f.store.Pool().Exec(t.Context(),
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at, state_since)
			 SELECT 'os-many', 'openstack', 'volume', 'vol-' || lpad(n::text, 5, '0'), 'p-many', 'available',
			        '{"size_gb": 1}', 'volume.update', $1, $1, $1
			 FROM generate_series(1, $2::int) AS n`,
			unattachedDaysAgo(50), maxUnattachedVolumeSum+1); err != nil {
			t.Fatalf("seeding the volumes: %v", err)
		}
		logs := &lockedBuffer{}
		a := newUnattachedAPI(t, f.store, nil, logs)

		rec := a.call(t, http.MethodGet, unattachedSumsPath+"?cloud=os-many", f.readAll, nil)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeResultTooLarge)
		if got := problemDetail(t, rec); got != tooManyUnattachedVolumesDetail {
			t.Errorf("detail = %q, want %q", got, tooManyUnattachedVolumesDetail)
		}
		if !strings.Contains(logs.String(), "refusing an unattached-volume sum above the bound") {
			t.Errorf("the log holds no refusal:\n%s", logs)
		}

		// One volume fewer is a whole answer.
		if _, err := f.store.Pool().Exec(t.Context(),
			`DELETE FROM current_resources WHERE cloud = 'os-many' AND resource_id = 'vol-00001'`); err != nil {
			t.Fatalf("deleting one volume: %v", err)
		}
		rec = a.call(t, http.MethodGet, unattachedSumsPath+"?cloud=os-many", f.readAll, nil)
		if got, want := projectSums(answerOf(t, rec).Items), []string{"os-many/p-many 10000 10000.0000 []"}; !slices.Equal(got, want) {
			t.Errorf("sums = %v, want %v", got, want)
		}
	})
}
