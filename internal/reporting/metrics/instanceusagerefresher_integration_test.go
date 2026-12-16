package metrics_test

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

var (
	// usageNow is the clock of the instance usage refreshes.
	usageNow = time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	// usageNewest is the newest measured day of os-a. os-b ends a day earlier.
	usageNewest = time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
)

// usageOptions are the settings of a deployment that judges two days.
func usageOptions() metrics.InstanceUsageOptions {
	return metrics.InstanceUsageOptions{
		Days: 2,
		Thresholds: instanceusage.Thresholds{
			IdleCPUPercent: 5, IdleNetworkBPS: 10240, IdleDiskBPS: 20480,
			OversizedCPUPercent: 30, OversizedMemoryPercent: 50,
		},
		Now: func() time.Time { return usageNow },
	}
}

// wantSettings are the gauges that carry no project.
func wantSettings() map[string]float64 {
	return map[string]float64{
		`tally_instance_usage_days`:                                       2,
		`tally_instance_usage_projects_dropped`:                           0,
		`tally_instance_usage_threshold{name="idle_cpu_percent"}`:         5,
		`tally_instance_usage_threshold{name="idle_network_bps"}`:         10240,
		`tally_instance_usage_threshold{name="idle_disk_bps"}`:            20480,
		`tally_instance_usage_threshold{name="oversized_cpu_percent"}`:    30,
		`tally_instance_usage_threshold{name="oversized_memory_percent"}`: 50,
	}
}

// wantUsage is what a refresh at usageNow over the instances of
// seedInstanceUsage exports.
func wantUsage() map[string]float64 {
	want := wantSettings()
	maps.Copy(want, map[string]float64{
		`tally_instance_usage_last_day_timestamp_seconds{cloud="os-a",platform="openstack"}`: float64(usageNewest.AddDate(0, 0, 1).Unix()),
		`tally_instance_usage_last_day_timestamp_seconds{cloud="os-b",platform="openstack"}`: float64(usageNewest.Unix()),

		`tally_instance_usage_candidates{cloud="os-a",finding="idle",platform="openstack",project_id="p-1"}`:               1,
		`tally_instance_usage_candidates{cloud="os-a",finding="oversized",platform="openstack",project_id="p-1"}`:          1,
		`tally_instance_usage_candidates{cloud="os-a",finding="unmeasured",platform="openstack",project_id="p-1"}`:         1,
		`tally_instance_usage_cost{cloud="os-a",currency="EUR",finding="idle",platform="openstack",project_id="p-1"}`:      1.5,
		`tally_instance_usage_cost{cloud="os-a",currency="EUR",finding="oversized",platform="openstack",project_id="p-1"}`: 4,
		`tally_instance_usage_reserved_vcpus{cloud="os-a",platform="openstack",project_id="p-1"}`:                          12,
		`tally_instance_usage_used_vcpus{cloud="os-a",platform="openstack",project_id="p-1"}`:                              1,
		`tally_instance_usage_reserved_ram_gb{cloud="os-a",platform="openstack",project_id="p-1"}`:                         24,
		`tally_instance_usage_used_ram_gb{cloud="os-a",platform="openstack",project_id="p-1"}`:                             4.5,

		// A project whose instances all do their work carries zeros.
		`tally_instance_usage_candidates{cloud="os-b",finding="idle",platform="openstack",project_id="p-2"}`:       0,
		`tally_instance_usage_candidates{cloud="os-b",finding="oversized",platform="openstack",project_id="p-2"}`:  0,
		`tally_instance_usage_candidates{cloud="os-b",finding="unmeasured",platform="openstack",project_id="p-2"}`: 0,
		`tally_instance_usage_reserved_vcpus{cloud="os-b",platform="openstack",project_id="p-2"}`:                  4,
		`tally_instance_usage_used_vcpus{cloud="os-b",platform="openstack",project_id="p-2"}`:                      3,
		`tally_instance_usage_reserved_ram_gb{cloud="os-b",platform="openstack",project_id="p-2"}`:                 8,
		`tally_instance_usage_used_ram_gb{cloud="os-b",platform="openstack",project_id="p-2"}`:                     6,
	})
	return want
}

func TestInstanceUsageRefresh(t *testing.T) {
	f := newCostFixture(t)
	f.seedInstanceUsage(t)
	report := instanceusage.New(sqlcgen.New(f.reporting.Store.Pool()), f.costs)

	r, reg, _ := newInstanceUsageRefresher(report, usageOptions())

	t.Run("exports the findings, the cost and the capacity of every project", func(t *testing.T) {
		instanceUsageRefresh(t, r)
		assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), wantUsage())
	})

	t.Run("removes the series of a project that has no instance left", func(t *testing.T) {
		f.reportingExec(t, `DELETE FROM instance_usage_days WHERE cloud = 'os-b'`)
		instanceUsageRefresh(t, r)

		want := wantUsage()
		for series := range want {
			if strings.Contains(series, `project_id="p-2"`) {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), want)

		f.seedUsageDays(t, "os-b", "p-2", "vm-busy", usageNewest.AddDate(0, 0, -1), 86400, 3, 6, 4, 7)
	})

	t.Run("exports no cost without an engine database", func(t *testing.T) {
		r, reg, _ := newInstanceUsageRefresher(
			instanceusage.New(sqlcgen.New(f.reporting.Store.Pool()), nil), usageOptions())
		instanceUsageRefresh(t, r)

		want := wantUsage()
		for series := range want {
			if strings.HasPrefix(series, "tally_instance_usage_cost{") {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), want)
	})

	t.Run("touches no gauge when the engine read fails", func(t *testing.T) {
		unreachable, err := costs.New(t.Context(),
			"postgres://tally_reporting:unused@127.0.0.1:1/tally?sslmode=disable&connect_timeout=2", 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		t.Cleanup(unreachable.Close)
		// Both refreshers write the one registry, so what the second leaves on
		// it is what the first wrote.
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		other := usageOptions()
		other.Thresholds.IdleCPUPercent = 6
		good := metrics.NewInstanceUsageRefresher(report, m, slog.New(slog.DiscardHandler), usageOptions())
		failing := metrics.NewInstanceUsageRefresher(
			instanceusage.New(sqlcgen.New(f.reporting.Store.Pool()), unreachable),
			m, slog.New(slog.DiscardHandler), other)
		instanceUsageRefresh(t, good)

		err = failing.Refresh(t.Context())
		if err == nil || !strings.HasPrefix(err.Error(), "summing the instance usage: ") {
			t.Fatalf("Refresh() error = %v, want the wrapped read of the report", err)
		}
		assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), wantUsage())
	})

	t.Run("logs a refresh that fails", func(t *testing.T) {
		r, _, logs := newInstanceUsageRefresher(report, usageOptions())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r.Run(ctx, time.Hour)

		if lines := logs.lines("could not refresh the instance usage gauges"); len(lines) != 1 {
			t.Errorf("the log holds %d warn lines, want 1:\n%s", len(lines), logs)
		}
	})

	t.Run("sums a project id longer than a label value under the overflow value", func(t *testing.T) {
		// Two long ids fold into the overflow value, and a project that carries
		// that name already is summed in with them, findings, costs and
		// capacity alike.
		f.seedMeasuredDays(t, "os-long", usageNewest)
		for _, seed := range []struct{ project, id string }{
			{strings.Repeat("x", 129), "vm-long-1"},
			{strings.Repeat("y", 200), "vm-long-2"},
			{"other", "vm-long-3"},
		} {
			f.seedUsageInstance(t, "os-long", seed.project, seed.id)
			f.seedUsageDays(t, "os-long", seed.project, seed.id, usageNewest, 86400, 0.1, 1, 0.1, 1)
		}
		f.engineExec(t,
			`INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
			                                    from_ts, to_ts, amount, currency)
			 VALUES ($1, $2, 'instance', 'os-long', 'vm-long-1', $3, $2, 0.40, 'EUR'),
			        ($1, $2, 'instance', 'os-long', 'vm-long-2', $3, $2, 0.60, 'EUR'),
			        ($1, $2, 'instance', 'os-long', 'vm-long-3', $3, $2, 0.25, 'EUR')`,
			usageMonth, usageAsOf, usageNewest)
		r, reg, _ := newInstanceUsageRefresher(report, usageOptions())
		instanceUsageRefresh(t, r)

		want := wantUsage()
		maps.Copy(want, map[string]float64{
			`tally_instance_usage_last_day_timestamp_seconds{cloud="os-long",platform="openstack"}`:                            float64(usageNewest.AddDate(0, 0, 1).Unix()),
			`tally_instance_usage_candidates{cloud="os-long",finding="idle",platform="openstack",project_id="other"}`:          3,
			`tally_instance_usage_candidates{cloud="os-long",finding="oversized",platform="openstack",project_id="other"}`:     0,
			`tally_instance_usage_candidates{cloud="os-long",finding="unmeasured",platform="openstack",project_id="other"}`:    0,
			`tally_instance_usage_cost{cloud="os-long",currency="EUR",finding="idle",platform="openstack",project_id="other"}`: 1.25,
			`tally_instance_usage_reserved_vcpus{cloud="os-long",platform="openstack",project_id="other"}`:                     12,
			`tally_instance_usage_used_vcpus{cloud="os-long",platform="openstack",project_id="other"}`:                         0.3,
			`tally_instance_usage_reserved_ram_gb{cloud="os-long",platform="openstack",project_id="other"}`:                    24,
			`tally_instance_usage_used_ram_gb{cloud="os-long",platform="openstack",project_id="other"}`:                        3,
		})
		assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), want)

		f.reportingExec(t, `DELETE FROM current_resources WHERE cloud = 'os-long'`)
		f.reportingExec(t, `DELETE FROM instance_usage_days WHERE cloud = 'os-long'`)
		f.reportingExec(t, `DELETE FROM instance_usage_measured_days WHERE cloud = 'os-long'`)
		f.engineExec(t, `DELETE FROM cost_snapshot_records WHERE cloud = 'os-long'`)
	})

	t.Run("keeps the projects with the most reserved vCPUs above the series limit", func(t *testing.T) {
		// os-a/p-1 reserves 12 vCPUs and os-b/p-2 four. The projects of os-many
		// reserve one each, so those kept after the two are the first 1,998 by
		// project id, and the last three are dropped.
		f.seedMeasuredDays(t, "os-many", usageNewest)
		f.reportingExec(t,
			`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
			                                  measured_seconds, reserved_vcpus, reserved_ram_gb)
			 SELECT 'os-many', $1::date, 'vm-' || n, 'p-' || lpad(n::text, 4, '0'), 86400, 0, 0, 1, 1
			 FROM generate_series(1, 2001) AS n`, usageNewest)
		r, reg, _ := newInstanceUsageRefresher(report, usageOptions())
		instanceUsageRefresh(t, r)

		got := gaugesOf(t, reg, "tally_instance_usage_")
		kept := 0
		for series := range got {
			if strings.HasPrefix(series, "tally_instance_usage_reserved_vcpus{") {
				kept++
			}
		}
		if kept != 2000 || got[`tally_instance_usage_projects_dropped`] != 3 {
			t.Errorf("%d projects kept and %v dropped, want 2000 and 3",
				kept, got[`tally_instance_usage_projects_dropped`])
		}
		for series, want := range map[string]bool{
			`tally_instance_usage_reserved_vcpus{cloud="os-a",platform="openstack",project_id="p-1"}`:       true,
			`tally_instance_usage_reserved_vcpus{cloud="os-b",platform="openstack",project_id="p-2"}`:       true,
			`tally_instance_usage_reserved_vcpus{cloud="os-many",platform="openstack",project_id="p-1998"}`: true,
			`tally_instance_usage_reserved_vcpus{cloud="os-many",platform="openstack",project_id="p-1999"}`: false,
		} {
			if _, ok := got[series]; ok != want {
				t.Errorf("%s exported = %v, want %v", series, ok, want)
			}
		}
	})
}

func TestInstanceUsageRefreshWithNothingMeasured(t *testing.T) {
	f := newCostFixture(t)
	r, reg, _ := newInstanceUsageRefresher(
		instanceusage.New(sqlcgen.New(f.reporting.Store.Pool()), f.costs), usageOptions())

	instanceUsageRefresh(t, r)

	assertGauges(t, gaugesOf(t, reg, "tally_instance_usage_"), wantSettings())
}

// newInstanceUsageRefresher builds an InstanceUsageRefresher over a registry of
// its own, and returns the log it writes.
func newInstanceUsageRefresher(report *instanceusage.Report, opts metrics.InstanceUsageOptions,
) (*metrics.InstanceUsageRefresher, *prometheus.Registry, *syncBuffer) {
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return metrics.NewInstanceUsageRefresher(report, metrics.New(reg), logger, opts), reg, logs
}

// instanceUsageRefresh runs one refresh and fails the test unless it succeeded.
func instanceUsageRefresh(t *testing.T, r *metrics.InstanceUsageRefresher) {
	t.Helper()

	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
}

// The month the seeded records belong to and the instant of its snapshot.
var (
	usageMonth = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	usageAsOf  = time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
)

// seedInstanceUsage writes the measured instances the refreshes sum and the
// snapshot that prices two of them. os-a/p-1 holds one idle, one oversized and
// one instance without samples, os-b/p-2 one that does its work. The measured
// days of os-b end one day before those of os-a.
func (f *costFixture) seedInstanceUsage(t *testing.T) {
	t.Helper()

	f.seedMeasuredDays(t, "os-a", usageNewest)
	f.seedMeasuredDays(t, "os-b", usageNewest.AddDate(0, 0, -1))
	for _, i := range []struct {
		cloud, project, id                     string
		last                                   time.Time
		measured                               int
		usedVCPUs, usedRAM, peakVCPUs, peakRAM float64
	}{
		{"os-a", "p-1", "vm-idle", usageNewest, 86400, 0.1, 1, 0.1, 1},
		{"os-a", "p-1", "vm-oversized", usageNewest, 86400, 0.5, 2, 1, 3},
		{"os-a", "p-1", "vm-unmeasured", usageNewest, 0, 0.4, 1.5, 4, 8},
		{"os-b", "p-2", "vm-busy", usageNewest.AddDate(0, 0, -1), 86400, 3, 6, 4, 7},
	} {
		f.seedUsageInstance(t, i.cloud, i.project, i.id)
		f.seedUsageDays(t, i.cloud, i.project, i.id, i.last, i.measured, i.usedVCPUs, i.usedRAM, i.peakVCPUs, i.peakRAM)
	}

	f.engineExec(t, `INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`,
		usageMonth, usageAsOf)
	f.engineExec(t,
		`INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
		                                    from_ts, to_ts, amount, currency)
		 VALUES ($1, $2, 'instance', 'os-a', 'vm-idle', $3, $2, 1.50, 'EUR'),
		        ($1, $2, 'instance', 'os-a', 'vm-oversized', $3, $2, 4.00, 'EUR'),
		        ($1, $2, 'instance', 'os-a', 'vm-unmeasured', $3, $2, 9.00, 'EUR')`,
		usageMonth, usageAsOf, usageNewest)
}

// seedMeasuredDays records that the two days of the window up to last are
// measured.
func (f *costFixture) seedMeasuredDays(t *testing.T, cloud string, last time.Time) {
	t.Helper()

	f.reportingExec(t,
		`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		 SELECT $1, $2::date - n, 0, 0 FROM generate_series(0, 1) AS n`, cloud, last)
}

// seedUsageInstance writes one active instance of 4 vCPUs and 8 GB.
func (f *costFixture) seedUsageInstance(t *testing.T, cloud, project, id string) {
	t.Helper()

	f.reportingExec(t,
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at)
		 VALUES ($1, 'openstack', 'instance', $2, $3, 'active', '{"vcpus": 4, "ram_gb": 8}',
		         'instance.update', $4, $4)`,
		cloud, id, project, usageNewest.AddDate(0, 0, -60))
}

// seedUsageDays writes the same active day of an instance on the two days up to
// last. Its network and its disk are busy below the idle thresholds.
func (f *costFixture) seedUsageDays(t *testing.T, cloud, project, id string, last time.Time, measured int,
	usedVCPUs, usedRAM, peakVCPUs, peakRAM float64,
) {
	t.Helper()

	f.reportingExec(t,
		`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
		                                  measured_seconds, reserved_vcpus, reserved_ram_gb, used_vcpus,
		                                  used_ram_gb, peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps)
		 SELECT $1, $2::date - n, $3, $4, 86400, 0, $5, 4, 8, $6, $7, $8, $9, 100, 100
		 FROM generate_series(0, 1) AS n`,
		cloud, last, id, project, measured, usedVCPUs, usedRAM, peakVCPUs, peakRAM)
}
