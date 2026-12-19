package httpapi

// This file drives the three instance load operations through the full router,
// over a reporting database holding day rows. Every 200 is validated against
// the contract.

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// loadDefaults and loadDefaultMinSeconds are the load thresholds and the
// duration of the router under test.
var loadDefaults = instanceusage.LoadThresholds{CPUPercent: 90, MemoryPercent: 90}

const loadDefaultMinSeconds = 86400

// The three paths of the report.
const (
	loadListPath = "/api/v1/reports/instance-load"
	loadSumsPath = loadListPath + "/projects"
	loadIOPath   = loadListPath + "/io"
)

// loadAnswer is the 200 of any of the three operations.
type loadAnswer struct {
	Items      []map[string]any       `json:"items"`
	NextCursor *string                `json:"next_cursor"`
	Days       json.Number            `json:"days"`
	MinSeconds json.Number            `json:"min_seconds"`
	Thresholds map[string]json.Number `json:"thresholds"`
	By         string                 `json:"by"`

	body string
}

// getLoad requests one path with the read_all token, validates the 200 against
// the contract and decodes it, every number kept as the text it was sent as.
func (f usageFixture) getLoad(t *testing.T, path string) loadAnswer {
	t.Helper()

	rec := f.call(t, http.MethodGet, path, f.readAll, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200 (body %s)", path, rec.Code, rec.Body)
	}
	assertMatchesContract(t, path, rec)
	var a loadAnswer
	numbers(t, rec.Body.Bytes(), &a)
	a.body = rec.Body.String()
	return a
}

// loadLines is every item as cloud/resource id.
func loadLines(a loadAnswer) []string {
	lines := make([]string, 0, len(a.Items))
	for _, item := range a.Items {
		lines = append(lines, fmt.Sprintf("%v/%v", item["cloud"], item["resource_id"]))
	}
	return lines
}

// newLoadFixture seeds the instances every case reads. os-a has three days
// counted under the thresholds of the router and an older one measured under
// others, os-b two counted days that end a day earlier, and os-old only days
// measured under other thresholds.
func newLoadFixture(t *testing.T) usageFixture {
	t.Helper()

	reporting := storetest.NewDB(t)
	q := sqlcgen.New(reporting.Store.Pool())
	f := usageFixture{api: newUsageAPI(t, reporting.Store, instanceusage.New(q, nil), io.Discard)}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	// first and last are the days before today a run of measured days covers.
	for _, m := range []struct {
		cloud       string
		first, last int
		cpu, memory string
	}{
		{"os-a", 1, 3, "90", "90"},
		{"os-a", 4, 4, "80", "80"},
		{"os-b", 2, 3, "90", "90"},
		{"os-old", 1, 2, "80", "90"},
	} {
		f.exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances,
		                                                     load_cpu_percent, load_memory_percent)
		           SELECT $1, $2::date - n, 0, 0, $5::numeric, $6::numeric FROM generate_series($3::int, $4::int) n`,
			m.cloud, usageNow, m.first, m.last, m.cpu, m.memory)
	}
	const medium = `{"vcpus": 4, "ram_gb": 8, "flavor": "medium"}`
	for _, i := range []struct {
		cloud, project, id, size string
		// first and last are the days before today the rows cover.
		first, last                                  int
		cpu, memory, peakVCPUs, peakRAM              any
		usedDisk, peakDisk, usedNetwork, peakNetwork any
	}{
		{"os-a", "p-1", "vm-cpu", medium, 1, 3, "50000", "0", "3.6", "4", "300", "900", "10", "20"},
		{"os-a", "p-1", "vm-both", `{"vcpus": 2, "ram_gb": 4}`, 1, 3, "40000", "40000", "1", "1", "200", "300", "50", "60"},
		{"os-a", "p-1", "vm-tie", medium, 1, 3, "0", "0", "1", "1", "200", "200", "40", "40"},
		{"os-a", "p-1", "vm-quiet", medium, 1, 3, "0", "0", "1", "1", "100", "100", "1000", "5000"},
		{"os-a", "p-1", "vm-silent", medium, 1, 3, "0", "0", "1", "1", nil, nil, nil, nil},
		// The one day of vm-old was measured under other thresholds: the I/O
		// ranking reads it, the list does not.
		{"os-a", "p-1", "vm-old", medium, 4, 4, "86400", "86400", "4", "8", "50", "50", "5", "5"},
		{"os-a", "p-2", "vm-memory", medium, 1, 3, "0", "30000", "1", "1", "10", "10", "10", "10"},
		{"os-b", "p-1", "vm-b", medium, 2, 3, "86400", "0", "4", "1", "10", "10", "10", "10"},
		{"os-old", "p-1", "vm-old", medium, 1, 2, "86400", "86400", "4", "8", "10", "10", "10", "10"},
	} {
		f.exec(t, `INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                          size, last_event_type, last_event_at, first_event_at)
		           VALUES ($1, 'openstack', 'instance', $2, $3, 'active', $4::jsonb, 'instance.update', $5, $5)`,
			i.cloud, i.id, i.project, i.size, usageNow.AddDate(0, 0, -50))
		f.exec(t, `INSERT INTO instance_usage_days (
		               cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		               reserved_vcpus, reserved_ram_gb, cpu_seconds_above, memory_seconds_above,
		               peak_vcpus, peak_ram_gb, used_disk_bps, peak_disk_bps, used_network_bps, peak_network_bps)
		           SELECT $1, $2::date - n, $3, $4, 86400, 0, 86400, 4, 8, $7::int, $8::int,
		                  $9::numeric, $10::numeric, $11::numeric, $12::numeric, $13::numeric, $14::numeric
		           FROM generate_series($5::int, $6::int) n`,
			i.cloud, usageNow, i.id, i.project, i.first, i.last, i.cpu, i.memory, i.peakVCPUs, i.peakRAM,
			i.usedDisk, i.peakDisk, i.usedNetwork, i.peakNetwork)
	}
	return f
}

func TestInstanceLoad(t *testing.T) {
	f := newLoadFixture(t)
	ioOf := loadIOPath + "?cloud=os-a&project_id=p-1"
	paths := []string{loadListPath, loadSumsPath, ioOf}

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

	t.Run("lists the instances at the limit with every member", func(t *testing.T) {
		a := f.getLoad(t, loadListPath)

		want := []string{"os-a/vm-both", "os-a/vm-cpu", "os-a/vm-memory", "os-b/vm-b"}
		if got := loadLines(a); !slices.Equal(got, want) {
			t.Fatalf("items = %q, want %q", got, want)
		}
		if a.Days.String() != "10" || a.MinSeconds.String() != "86400" || a.NextCursor != nil {
			t.Errorf("days %s, min_seconds %s, next_cursor %v, want 10, 86400 and null", a.Days, a.MinSeconds, a.NextCursor)
		}
		if got, want := fmt.Sprint(a.Thresholds), "map[cpu_percent:90 memory_percent:90]"; got != want {
			t.Errorf("thresholds = %s, want %s", got, want)
		}

		for i, members := range []map[string]string{
			{
				"cloud": "os-a", "project_id": "p-1", "resource_id": "vm-both", "state": "active",
				"flavor": "<nil>", "vcpus": "2.0000", "ram_gb": "4.0000",
				"window_from": "2026-07-01T00:00:00Z", "window_to": "2026-07-11T00:00:00Z", "counted_days": "3",
				"active_seconds": "259200", "cpu_seconds_above": "120000", "memory_seconds_above": "120000",
				"cpu_share_percent": "46.2963", "memory_share_percent": "46.2963",
				"peak_cpu_percent": "50.0000", "peak_memory_percent": "25.0000",
			},
			{
				"cloud": "os-a", "project_id": "p-1", "resource_id": "vm-cpu", "state": "active",
				"flavor": "medium", "vcpus": "4.0000", "ram_gb": "8.0000",
				"window_from": "2026-07-01T00:00:00Z", "window_to": "2026-07-11T00:00:00Z", "counted_days": "3",
				"active_seconds": "259200", "cpu_seconds_above": "150000", "memory_seconds_above": "0",
				"cpu_share_percent": "57.8704", "memory_share_percent": "0.0000",
				"peak_cpu_percent": "90.0000", "peak_memory_percent": "50.0000",
			},
			nil,
			{
				"cloud": "os-b", "project_id": "p-1", "resource_id": "vm-b", "state": "active",
				"flavor": "medium", "vcpus": "4.0000", "ram_gb": "8.0000",
				"window_from": "2026-06-30T00:00:00Z", "window_to": "2026-07-10T00:00:00Z", "counted_days": "2",
				"active_seconds": "172800", "cpu_seconds_above": "172800", "memory_seconds_above": "0",
				"cpu_share_percent": "100.0000", "memory_share_percent": "0.0000",
				"peak_cpu_percent": "100.0000", "peak_memory_percent": "12.5000",
			},
		} {
			if members == nil {
				continue
			}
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

	t.Run("applies the window and the duration of the request", func(t *testing.T) {
		for path, want := range map[string][]string{
			"?min_seconds=100000":           {"os-a/vm-both", "os-a/vm-cpu", "os-b/vm-b"},
			"?min_seconds=120000":           {"os-a/vm-cpu", "os-b/vm-b"},
			"?days=1&min_seconds=45000":     {"os-a/vm-cpu", "os-b/vm-b"},
			"?cloud=os-a&project_id=p-2":    {"os-a/vm-memory"},
			"?cloud=os-b&min_seconds=0":     {"os-b/vm-b"},
			"?cloud=os-old&min_seconds=0":   {},
			"?cloud=os-nowhere":             {},
			"?project_id=p-1&min_seconds=0": {"os-a/vm-both", "os-a/vm-cpu", "os-b/vm-b"},
		} {
			if got := loadLines(f.getLoad(t, loadListPath+path)); !slices.Equal(got, want) {
				t.Errorf("%s = %q, want %q", path, got, want)
			}
		}
		for _, path := range []string{loadListPath, loadSumsPath} {
			a := f.getLoad(t, path+"?days=7&min_seconds=3600")
			if got, want := fmt.Sprint(a.Days, " ", a.MinSeconds, " ", a.Thresholds),
				"7 3600 map[cpu_percent:90 memory_percent:90]"; got != want {
				t.Errorf("%s names %s, want %s", path, got, want)
			}
		}
	})

	t.Run("answers an empty page where no day is counted", func(t *testing.T) {
		body := f.getLoad(t, loadListPath+"?cloud=os-old").body
		if !strings.Contains(body, `"items":[]`) || !strings.Contains(body, `"next_cursor":null`) {
			t.Errorf("the list of a cloud without a counted day is answered %s, want items [] and next_cursor null", body)
		}
	})

	t.Run("walks the list a page at a time", func(t *testing.T) {
		var got []string
		pages := 0
		next := loadListPath + "?limit=1"
		for {
			a := f.getLoad(t, next)
			pages++
			got = append(got, loadLines(a)...)
			if a.NextCursor == nil {
				break
			}
			if pages > 10 {
				t.Fatal("the walk did not end after 10 pages")
			}
			next = loadListPath + "?limit=1&cursor=" + *a.NextCursor
		}
		want := loadLines(f.getLoad(t, loadListPath))
		if !slices.Equal(got, want) || pages != len(want) {
			t.Errorf("the walk served %q over %d pages, want %q over %d", got, pages, want, len(want))
		}
	})

	t.Run("counts the instances at the limit per cloud and project", func(t *testing.T) {
		a := f.getLoad(t, loadSumsPath)
		want := []string{
			"os-a/p-1 cpu 1 memory 0 both 1",
			"os-a/p-2 cpu 0 memory 1 both 0",
			"os-b/p-1 cpu 1 memory 0 both 0",
		}
		got := make([]string, 0, len(a.Items))
		for _, item := range a.Items {
			got = append(got, fmt.Sprintf("%v/%v cpu %v memory %v both %v",
				item["cloud"], item["project_id"], item["cpu"], item["memory"], item["both"]))
		}
		if !slices.Equal(got, want) {
			t.Errorf("sums = %q, want %q", got, want)
		}
		if body := f.getLoad(t, loadSumsPath+"?min_seconds=7776000").body; !strings.Contains(body, `"items":[]`) {
			t.Errorf("the sums without an instance at the limit are answered %s, want items []", body)
		}
	})

	t.Run("ranks the instances of one project by I/O", func(t *testing.T) {
		rank := func(path string) []string {
			a := f.getLoad(t, path)
			lines := make([]string, 0, len(a.Items))
			for _, item := range a.Items {
				lines = append(lines, fmt.Sprintf("%v %v days, disk %v peak %v, network %v peak %v",
					item["resource_id"], item["measured_days"], item["mean_disk_bps"], item["peak_disk_bps"],
					item["mean_network_bps"], item["peak_network_bps"]))
			}
			return lines
		}
		assertRanking := func(path string, want []string) {
			t.Helper()
			if got := rank(path); !slices.Equal(got, want) {
				t.Errorf("%s =\n  %s\nwant\n  %s", path, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
		}

		byDisk := []string{
			"vm-cpu 3 days, disk 300.0000 peak 900.0000, network 10.0000 peak 20.0000",
			"vm-both 3 days, disk 200.0000 peak 300.0000, network 50.0000 peak 60.0000",
			"vm-tie 3 days, disk 200.0000 peak 200.0000, network 40.0000 peak 40.0000",
			"vm-quiet 3 days, disk 100.0000 peak 100.0000, network 1000.0000 peak 5000.0000",
			"vm-old 1 days, disk 50.0000 peak 50.0000, network 5.0000 peak 5.0000",
		}
		assertRanking(ioOf, byDisk)
		assertRanking(ioOf+"&by=disk", byDisk)
		assertRanking(ioOf+"&by=disk&limit=2", byDisk[:2])
		assertRanking(ioOf+"&by=network", []string{
			"vm-quiet 3 days, disk 100.0000 peak 100.0000, network 1000.0000 peak 5000.0000",
			"vm-both 3 days, disk 200.0000 peak 300.0000, network 50.0000 peak 60.0000",
			"vm-tie 3 days, disk 200.0000 peak 200.0000, network 40.0000 peak 40.0000",
			"vm-cpu 3 days, disk 300.0000 peak 900.0000, network 10.0000 peak 20.0000",
			"vm-old 1 days, disk 50.0000 peak 50.0000, network 5.0000 peak 5.0000",
		})
		// The days of the request cut vm-old, whose one day is the oldest.
		assertRanking(ioOf+"&days=3", byDisk[:4])

		a := f.getLoad(t, ioOf+"&by=network&days=7")
		if a.By != "network" || a.Days.String() != "7" {
			t.Errorf("the ranking names by %q and days %s, want network and 7", a.By, a.Days)
		}
		if a = f.getLoad(t, ioOf); a.By != "disk" || a.Days.String() != "10" {
			t.Errorf("the ranking names by %q and days %s, want disk and 10", a.By, a.Days)
		}
		if item := a.Items[0]; fmt.Sprint(item["window_from"], " ", item["window_to"], " ", item["flavor"]) !=
			"2026-07-01T00:00:00Z 2026-07-11T00:00:00Z medium" {
			t.Errorf("the first item = %v, want the window of os-a and the flavor medium", item)
		}
		if body := f.getLoad(t, loadIOPath+"?cloud=os-a&project_id=p-unknown").body; !strings.Contains(body, `"items":[]`) {
			t.Errorf("an unknown project is answered %s, want items []", body)
		}
	})

	t.Run("refuses what the contract does not take", func(t *testing.T) {
		for _, tc := range []struct {
			paths  []string
			params []string
		}{
			{[]string{loadListPath + "?", loadSumsPath + "?", ioOf + "&"}, []string{"days=0", "days=91"}},
			{[]string{loadListPath + "?", loadSumsPath + "?"}, []string{"min_seconds=-1", "min_seconds=7776001"}},
			{[]string{loadListPath + "?"}, []string{
				"limit=0", "limit=1001", "cursor=not-a-cursor", "cursor=" + encodeCursor([]string{"os-a", "vm-cpu", "x"}),
			}},
			{[]string{ioOf + "&"}, []string{"by=cpu", "limit=0"}},
			{[]string{loadIOPath + "?"}, []string{"cloud=os-a", "project_id=p-1"}},
		} {
			for _, path := range tc.paths {
				for _, param := range tc.params {
					rec := f.call(t, http.MethodGet, path+param, f.readAll, nil)
					if rec.Code != http.StatusBadRequest {
						t.Errorf("%s%s status = %d, want 400 (body %s)", path, param, rec.Code, rec.Body)
						continue
					}
					assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
				}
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
			if got := problemDetail(t, rec); got != instanceLoadDetail {
				t.Errorf("%s detail = %q, want %q", path, got, instanceLoadDetail)
			}
			if line := errorLine(t, logs); line == nil || line["request_id"] == nil || line["error"] == nil {
				t.Errorf("%s logged %v, want an error line with the request id and the cause", path, line)
			}
		}
	})

	// The instances it seeds are part of every answer of the list after it.
	t.Run("refuses to count more instances than the bound", func(t *testing.T) {
		f.exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances,
		                                                     load_cpu_percent, load_memory_percent)
		           VALUES ('os-many', $1::date - 1, 0, 0, 90, 90)`, usageNow)
		f.exec(t, `INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                          size, last_event_type, last_event_at, first_event_at)
		           SELECT 'os-many', 'openstack', 'instance', 'vm-' || lpad(n::text, 5, '0'), 'p-many', 'active',
		                  '{"vcpus": 1}', 'instance.update', $1, $1
		           FROM generate_series(1, $2::int) AS n`, usageNow.AddDate(0, 0, -50), maxInstanceUsageSum+1)
		f.exec(t, `INSERT INTO instance_usage_days (
		               cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		               reserved_vcpus, reserved_ram_gb, cpu_seconds_above, memory_seconds_above)
		           SELECT cloud, $1::date - 1, resource_id, project_id, 86400, 0, 86400, 1, 0, 300, 0
		           FROM current_resources WHERE cloud = 'os-many'`, usageNow)
		logs := &lockedBuffer{}
		a := newUsageAPI(t, f.store, instanceusage.New(f.queries, nil), logs)

		const many = loadSumsPath + "?cloud=os-many&days=1&min_seconds=0"
		rec := a.call(t, http.MethodGet, many, f.readAll, nil)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeResultTooLarge)
		if got := problemDetail(t, rec); got != tooManyInstancesDetail {
			t.Errorf("detail = %q, want %q", got, tooManyInstancesDetail)
		}
		if !strings.Contains(logs.String(), "refusing an instance load sum above the bound") {
			t.Errorf("the log holds no refusal:\n%s", logs)
		}

		// One instance fewer is a whole answer.
		f.exec(t, `DELETE FROM current_resources WHERE cloud = 'os-many' AND resource_id = 'vm-00001'`)
		items := f.getLoad(t, many).Items
		if len(items) != 1 || fmt.Sprint(items[0]["cpu"]) != "10000" {
			t.Errorf("sums = %v, want the one project with 10000 instances at the CPU limit", items)
		}
	})
}
