package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// loadNewest is the newest measured day of every cloud the load refreshes read.
var loadNewest = time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)

// loadOptions are the settings of a deployment that counts two days at 90 %
// and an hour.
func loadOptions() metrics.InstanceLoadOptions {
	return metrics.InstanceLoadOptions{
		Days:       2,
		MinSeconds: 3600,
		Thresholds: instanceusage.LoadThresholds{CPUPercent: 90, MemoryPercent: 90},
	}
}

// wantLoadSettings are the gauges that carry no project.
func wantLoadSettings() map[string]float64 {
	return map[string]float64{
		`tally_instance_load_projects_dropped`:                 0,
		`tally_instance_load_threshold{name="cpu_percent"}`:    90,
		`tally_instance_load_threshold{name="memory_percent"}`: 90,
		`tally_instance_load_threshold{name="min_seconds"}`:    3600,
	}
}

// reasonsOf is the three tally_instance_load_instances series of one project.
func reasonsOf(cloud, project string, cpu, memory, both float64) map[string]float64 {
	series := map[string]float64{}
	for reason, count := range map[string]float64{"cpu": cpu, "memory": memory, "both": both} {
		series[fmt.Sprintf(`tally_instance_load_instances{cloud=%q,platform="openstack",project_id=%q,reason=%q}`,
			cloud, project, reason)] = count
	}
	return series
}

// wantLoad is what a refresh under loadOptions exports over the instances of
// seedInstanceLoad.
func wantLoad() map[string]float64 {
	want := wantLoadSettings()
	maps.Copy(want, map[string]float64{
		`tally_instance_load_counted_days{cloud="os-a",platform="openstack"}`: 2,
		// The days of os-b were measured under other thresholds.
		`tally_instance_load_counted_days{cloud="os-b",platform="openstack"}`: 0,

		`tally_instance_load_disk_bps{cloud="os-a",platform="openstack",project_id="p-1"}`:    300,
		`tally_instance_load_network_bps{cloud="os-a",platform="openstack",project_id="p-1"}`: 30,
		`tally_instance_load_disk_bps{cloud="os-b",platform="openstack",project_id="p-3"}`:    50,
		`tally_instance_load_network_bps{cloud="os-b",platform="openstack",project_id="p-3"}`: 5,
	})
	maps.Copy(want, reasonsOf("os-a", "p-1", 1, 0, 1))
	// No instance of p-2 holds a rate, so it has no rate series.
	maps.Copy(want, reasonsOf("os-a", "p-2", 0, 1, 0))
	// The instance of p-3 is above the thresholds of os-b, which are not those
	// of the deployment, so p-3 has its rates and zeros.
	maps.Copy(want, reasonsOf("os-b", "p-3", 0, 0, 0))
	return want
}

func TestInstanceLoadRefresh(t *testing.T) {
	db := storetest.NewDB(t)
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := db.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	seedInstanceLoad(t, exec)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)

	t.Run("exports the instances at the limit, the rates and the counted days", func(t *testing.T) {
		r, reg, _ := newInstanceLoadRefresher(report, loadOptions())
		instanceLoadRefresh(t, r)
		assertGauges(t, gaugesOf(t, reg, "tally_instance_load_"), wantLoad())
	})

	t.Run("removes the series of a project that has no instance left", func(t *testing.T) {
		r, reg, _ := newInstanceLoadRefresher(report, loadOptions())
		instanceLoadRefresh(t, r)
		exec(t, `DELETE FROM instance_usage_days WHERE cloud = 'os-a' AND project_id = 'p-2'`)
		instanceLoadRefresh(t, r)

		want := wantLoad()
		for series := range want {
			if strings.Contains(series, `project_id="p-2"`) {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_instance_load_"), want)

		seedLoadDays(t, exec, "os-a", "p-2", "vm-memory", "0", "7200", "", "")
	})

	for _, name := range []string{"ListInstanceLoad", "ListInstanceLoadNewestDays", "ListInstanceLoadWindows"} {
		t.Run("touches no gauge when "+name+" fails", func(t *testing.T) {
			// Both refreshers write the one registry, so what the second leaves
			// on it is what the first wrote.
			reg := prometheus.NewRegistry()
			m := metrics.New(reg)
			other := loadOptions()
			other.MinSeconds = 0
			good := metrics.NewInstanceLoadRefresher(report, m, slog.New(slog.DiscardHandler), loadOptions())
			failing := metrics.NewInstanceLoadRefresher(
				instanceusage.New(sqlcgen.New(failingQuery{Pool: db.Store.Pool(), name: name}), nil),
				m, slog.New(slog.DiscardHandler), other)
			instanceLoadRefresh(t, good)

			if err := failing.Refresh(t.Context()); !errors.Is(err, errQueryBroken) {
				t.Fatalf("Refresh() error = %v, want one that wraps %v", err, errQueryBroken)
			}
			assertGauges(t, gaugesOf(t, reg, "tally_instance_load_"), wantLoad())
		})
	}

	t.Run("logs a refresh that fails", func(t *testing.T) {
		r, _, logs := newInstanceLoadRefresher(report, loadOptions())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r.Run(ctx, time.Hour)

		if lines := logs.lines("could not refresh the instance load gauges"); len(lines) != 1 {
			t.Errorf("the log holds %d warn lines, want 1:\n%s", len(lines), logs)
		}
	})

	t.Run("sums a project id longer than a label value under the overflow value", func(t *testing.T) {
		// Two long ids fold into the overflow value, and a project that carries
		// that name already is summed in with them, instances and rates alike.
		seedLoadMeasured(t, exec, "os-long", 90, 90)
		for _, seed := range []struct{ project, id, cpu, memory, disk string }{
			{strings.Repeat("x", 129), "vm-long-1", "7200", "0", "10"},
			{strings.Repeat("y", 200), "vm-long-2", "7200", "7200", ""},
			{"other", "vm-long-3", "0", "0", "5"},
		} {
			seedLoadInstance(t, exec, "os-long", seed.project, seed.id)
			seedLoadDays(t, exec, "os-long", seed.project, seed.id, seed.cpu, seed.memory, seed.disk, "")
		}
		r, reg, _ := newInstanceLoadRefresher(report, loadOptions())
		instanceLoadRefresh(t, r)

		want := wantLoad()
		maps.Copy(want, reasonsOf("os-long", "other", 1, 0, 1))
		maps.Copy(want, map[string]float64{
			`tally_instance_load_counted_days{cloud="os-long",platform="openstack"}`:                2,
			`tally_instance_load_disk_bps{cloud="os-long",platform="openstack",project_id="other"}`: 15,
		})
		assertGauges(t, gaugesOf(t, reg, "tally_instance_load_"), want)

		exec(t, `DELETE FROM current_resources WHERE cloud = 'os-long'`)
		exec(t, `DELETE FROM instance_usage_days WHERE cloud = 'os-long'`)
		exec(t, `DELETE FROM instance_usage_measured_days WHERE cloud = 'os-long'`)
	})

	t.Run("keeps the projects with the most instances at the limit above the series limit", func(t *testing.T) {
		// Of os-many, p-2000 has an instance at the limit, and every project
		// from p-0003 on a disk rate equal to its number. p-2000 is kept after
		// os-a/p-1 and os-a/p-2, and the 1,997 places left go to the projects
		// with the highest disk rate. The four dropped are p-0001 and p-0002,
		// whose rate is unknown, and p-0003 and p-0004, whose rate is lowest.
		seedLoadMeasured(t, exec, "os-many", 90, 90)
		seedLoadInstance(t, exec, "os-many", "p-2000", "vm-2000")
		exec(t,
			`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
			                                  measured_seconds, reserved_vcpus, reserved_ram_gb,
			                                  cpu_seconds_above, memory_seconds_above, used_disk_bps)
			 SELECT 'os-many', $1::date, 'vm-' || n, 'p-' || lpad(n::text, 4, '0'), 86400, 0, 86400, 4, 8,
			        CASE WHEN n = 2000 THEN 7200 ELSE 0 END, 0, CASE WHEN n > 2 THEN n END
			 FROM generate_series(1, 2001) AS n`, loadNewest)
		r, reg, _ := newInstanceLoadRefresher(report, loadOptions())
		instanceLoadRefresh(t, r)

		got := gaugesOf(t, reg, "tally_instance_load_")
		kept := 0
		for series := range got {
			if strings.HasPrefix(series, "tally_instance_load_instances{") && strings.Contains(series, `reason="cpu"`) {
				kept++
			}
		}
		if kept != 2000 || got[`tally_instance_load_projects_dropped`] != 4 {
			t.Errorf("%d projects kept and %v dropped, want 2000 and 4",
				kept, got[`tally_instance_load_projects_dropped`])
		}
		for project, want := range map[string]bool{
			`cloud="os-a",platform="openstack",project_id="p-1"`:       true,
			`cloud="os-a",platform="openstack",project_id="p-2"`:       true,
			`cloud="os-b",platform="openstack",project_id="p-3"`:       true,
			`cloud="os-many",platform="openstack",project_id="p-2000"`: true,
			`cloud="os-many",platform="openstack",project_id="p-2001"`: true,
			`cloud="os-many",platform="openstack",project_id="p-0005"`: true,
			`cloud="os-many",platform="openstack",project_id="p-0004"`: false,
			`cloud="os-many",platform="openstack",project_id="p-0001"`: false,
		} {
			series := `tally_instance_load_instances{` + project + `,reason="cpu"}`
			if _, ok := got[series]; ok != want {
				t.Errorf("%s exported = %v, want %v", series, ok, want)
			}
		}
	})
}

func TestInstanceLoadRefreshWithNothingMeasured(t *testing.T) {
	db := storetest.NewDB(t)
	r, reg, _ := newInstanceLoadRefresher(instanceusage.New(sqlcgen.New(db.Store.Pool()), nil), loadOptions())

	instanceLoadRefresh(t, r)

	assertGauges(t, gaugesOf(t, reg, "tally_instance_load_"), wantLoadSettings())
}

// errQueryBroken is what failingQuery answers the query it fails with.
var errQueryBroken = errors.New("the query broke")

// failingQuery is a database that fails the query of one name and passes
// every other statement to the pool.
type failingQuery struct {
	*pgxpool.Pool
	name string
}

func (db failingQuery) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: "+db.name+" ") {
		return nil, errQueryBroken
	}
	return db.Pool.Query(ctx, sql, args...)
}

// newInstanceLoadRefresher builds an InstanceLoadRefresher over a registry of
// its own, and returns the log it writes.
func newInstanceLoadRefresher(report *instanceusage.Report, opts metrics.InstanceLoadOptions,
) (*metrics.InstanceLoadRefresher, *prometheus.Registry, *syncBuffer) {
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return metrics.NewInstanceLoadRefresher(report, metrics.New(reg), logger, opts), reg, logs
}

// instanceLoadRefresh runs one refresh and fails the test unless it succeeded.
func instanceLoadRefresh(t *testing.T, r *metrics.InstanceLoadRefresher) {
	t.Helper()

	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
}

// seedInstanceLoad writes the instances the load refreshes count. os-a is
// measured under 90 % for CPU and memory: p-1 holds one instance at the limit
// of CPU, one at the limit of both and one below, and p-2 one at the limit of
// memory. os-b is measured under 80 % for CPU, and the one instance of p-3 is
// above it.
func seedInstanceLoad(t *testing.T, exec func(*testing.T, string, ...any)) {
	t.Helper()

	seedLoadMeasured(t, exec, "os-a", 90, 90)
	seedLoadMeasured(t, exec, "os-b", 80, 90)
	for _, i := range []struct{ cloud, project, id, cpu, memory, disk, network string }{
		{"os-a", "p-1", "vm-cpu", "7200", "0", "200", "20"},
		{"os-a", "p-1", "vm-both", "7200", "7200", "", ""},
		{"os-a", "p-1", "vm-quiet", "0", "0", "100", "10"},
		{"os-a", "p-2", "vm-memory", "0", "7200", "", ""},
		{"os-b", "p-3", "vm-b", "7200", "0", "50", "5"},
	} {
		seedLoadInstance(t, exec, i.cloud, i.project, i.id)
		seedLoadDays(t, exec, i.cloud, i.project, i.id, i.cpu, i.memory, i.disk, i.network)
	}
}

// seedLoadMeasured records that the two days up to loadNewest are measured
// under the thresholds given.
func seedLoadMeasured(t *testing.T, exec func(*testing.T, string, ...any), cloud string, cpu, memory float64) {
	t.Helper()

	exec(t,
		`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances,
		                                           load_cpu_percent, load_memory_percent)
		 SELECT $1, $2::date - n, 0, 0, $3, $4 FROM generate_series(0, 1) AS n`,
		cloud, loadNewest, cpu, memory)
}

// seedLoadInstance writes one active instance of 4 vCPUs and 8 GB.
func seedLoadInstance(t *testing.T, exec func(*testing.T, string, ...any), cloud, project, id string) {
	t.Helper()

	exec(t,
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at)
		 VALUES ($1, 'openstack', 'instance', $2, $3, 'active', '{"vcpus": 4, "ram_gb": 8}',
		         'instance.update', $4, $4)`,
		cloud, id, project, loadNewest.AddDate(0, 0, -60))
}

// seedLoadDays writes the same active day of an instance on the two days up to
// loadNewest, with the seconds above and the mean rates given. An empty value
// is NULL.
func seedLoadDays(t *testing.T, exec func(*testing.T, string, ...any), cloud, project, id,
	cpuAbove, memoryAbove, disk, network string,
) {
	t.Helper()

	exec(t,
		`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
		                                  measured_seconds, reserved_vcpus, reserved_ram_gb,
		                                  cpu_seconds_above, memory_seconds_above, used_disk_bps, used_network_bps)
		 SELECT $1, $2::date - n, $3, $4, 86400, 0, 86400, 4, 8,
		        nullif($5, '')::int, nullif($6, '')::int, nullif($7, '')::numeric, nullif($8, '')::numeric
		 FROM generate_series(0, 1) AS n`,
		cloud, loadNewest, id, project, cpuAbove, memoryAbove, disk, network)
}
