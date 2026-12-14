package metrics_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/unattached"
)

// unattachedNow is the clock of the unattached refreshes.
var unattachedNow = time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)

// wantUnattached is what a refresh at unattachedNow over the volumes of
// seedUnattached exports at a threshold of 30 days.
func wantUnattached() map[string]float64 {
	return map[string]float64{
		`tally_unattached_volumes{cloud="os-a",platform="openstack",project_id="p-1"}`:                    2,
		`tally_unattached_volume_size_gb{cloud="os-a",platform="openstack",project_id="p-1"}`:             112.5,
		`tally_unattached_volume_cost{cloud="os-a",currency="EUR",platform="openstack",project_id="p-1"}`: 3.5,
		`tally_unattached_volumes{cloud="os-b",platform="openstack",project_id="p-2"}`:                    1,
		`tally_unattached_volume_size_gb{cloud="os-b",platform="openstack",project_id="p-2"}`:             20,
		`tally_unattached_volume_cost{cloud="os-b",currency="EUR",platform="openstack",project_id="p-2"}`: 0.8,
		`tally_unattached_volume_min_days`:         30,
		`tally_unattached_volume_projects_dropped`: 0,
	}
}

func TestUnattachedRefresh(t *testing.T) {
	f := newCostFixture(t)
	f.seedUnattached(t)
	report := unattached.New(sqlcgen.New(f.reporting.Store.Pool()), f.costs)
	thirty := metrics.UnattachedOptions{MinDays: 30, Now: func() time.Time { return unattachedNow }}

	r, reg, _ := newUnattachedRefresher(report, thirty)

	t.Run("exports the count, the size and the cost of every project", func(t *testing.T) {
		unattachedRefresh(t, r)
		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), wantUnattached())
	})

	t.Run("removes the series of a project whose last volume was attached", func(t *testing.T) {
		f.reportingExec(t, `UPDATE current_resources SET state = 'in-use', state_since = $1
		                    WHERE cloud = 'os-b' AND resource_id = 'vol-b'`, unattachedNow)
		unattachedRefresh(t, r)

		want := wantUnattached()
		for series := range want {
			if strings.Contains(series, `cloud="os-b"`) {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), want)

		f.reportingExec(t, `UPDATE current_resources SET state = 'available', state_since = $1
		                    WHERE cloud = 'os-b' AND resource_id = 'vol-b'`, unattachedNow.AddDate(0, 0, -40))
	})

	t.Run("exports no labelled series when no volume is past the threshold", func(t *testing.T) {
		r, reg, _ := newUnattachedRefresher(report,
			metrics.UnattachedOptions{MinDays: 3650, Now: func() time.Time { return unattachedNow }})
		unattachedRefresh(t, r)

		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), map[string]float64{
			`tally_unattached_volume_min_days`:         3650,
			`tally_unattached_volume_projects_dropped`: 0,
		})
	})

	t.Run("exports no cost without an engine database", func(t *testing.T) {
		r, reg, _ := newUnattachedRefresher(unattached.New(sqlcgen.New(f.reporting.Store.Pool()), nil), thirty)
		unattachedRefresh(t, r)

		want := wantUnattached()
		for series := range want {
			if strings.HasPrefix(series, "tally_unattached_volume_cost{") {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), want)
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
		good := metrics.NewUnattachedRefresher(report, m, slog.New(slog.DiscardHandler), thirty)
		failing := metrics.NewUnattachedRefresher(unattached.New(sqlcgen.New(f.reporting.Store.Pool()), unreachable),
			m, slog.New(slog.DiscardHandler), metrics.UnattachedOptions{MinDays: 0, Now: thirty.Now})
		unattachedRefresh(t, good)
		before := gaugesOf(t, reg, "tally_unattached_")

		err = failing.Refresh(t.Context())
		if err == nil || !strings.HasPrefix(err.Error(), "summing the unattached volumes: pricing the unattached volumes: ") {
			t.Fatalf("Refresh() error = %v, want the wrapped pricing error", err)
		}
		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), before)
	})

	t.Run("logs a refresh that fails", func(t *testing.T) {
		r, _, logs := newUnattachedRefresher(report, thirty)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r.Run(ctx, time.Hour)

		if lines := logs.lines("could not refresh the unattached-volume gauges"); len(lines) != 1 {
			t.Errorf("the log holds %d warn lines, want 1:\n%s", len(lines), logs)
		}
	})

	t.Run("sums a project id longer than a label value under the overflow value", func(t *testing.T) {
		// Two long ids fold into the overflow value, and a project that
		// carries that name already is summed in with them, costs included.
		since := unattachedNow.AddDate(0, 0, -40)
		f.seedVolume(t, "os-long", strings.Repeat("x", 129), "vol-long-1", `{"size_gb": 5}`, since)
		f.seedVolume(t, "os-long", strings.Repeat("y", 200), "vol-long-2", `{"size_gb": 7}`, since)
		f.seedVolume(t, "os-long", "other", "vol-long-3", `{"size_gb": 1}`, since)
		june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		f.engineExec(t,
			`INSERT INTO cost_snapshot_resources (period_from, as_of, resource_type, cloud, resource_id,
			                                     state, state_from, amount, currency)
			 VALUES ($1, $2, 'volume', 'os-long', 'vol-long-1', 'available', $1, 0.40, 'EUR'),
			        ($1, $2, 'volume', 'os-long', 'vol-long-2', 'available', $1, 0.60, 'EUR'),
			        ($1, $2, 'volume', 'os-long', 'vol-long-3', 'available', $1, 0.25, 'EUR')`,
			june, time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC))
		r, reg, _ := newUnattachedRefresher(report, thirty)
		unattachedRefresh(t, r)

		want := wantUnattached()
		want[`tally_unattached_volumes{cloud="os-long",platform="openstack",project_id="other"}`] = 3
		want[`tally_unattached_volume_size_gb{cloud="os-long",platform="openstack",project_id="other"}`] = 13
		want[`tally_unattached_volume_cost{cloud="os-long",currency="EUR",platform="openstack",project_id="other"}`] = 1.25
		assertGauges(t, gaugesOf(t, reg, "tally_unattached_"), want)

		f.reportingExec(t, `DELETE FROM current_resources WHERE cloud = 'os-long'`)
		f.engineExec(t, `DELETE FROM cost_snapshot_resources WHERE cloud = 'os-long'`)
	})

	t.Run("keeps the projects with the most volumes above the series limit", func(t *testing.T) {
		// os-a/p-1 holds two volumes and every other project one, so the
		// projects kept after it are the first 1,999 by cloud and project id:
		// os-b/p-2 and os-many/p-0001 to os-many/p-1998.
		f.reportingExec(t,
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at, state_since)
			 SELECT 'os-many', 'openstack', 'volume', 'vol-' || n, 'p-' || lpad(n::text, 4, '0'), 'available',
			        '{"size_gb": 1}', 'volume.update', $1, $1, $1
			 FROM generate_series(1, 2001) AS n`, unattachedNow.AddDate(0, 0, -40))
		r, reg, _ := newUnattachedRefresher(report, thirty)
		unattachedRefresh(t, r)

		got := gaugesOf(t, reg, "tally_unattached_")
		kept := 0
		for series := range got {
			if strings.HasPrefix(series, "tally_unattached_volumes{") {
				kept++
			}
		}
		if kept != 2000 || got[`tally_unattached_volume_projects_dropped`] != 3 {
			t.Errorf("%d projects kept and %v dropped, want 2000 and 3",
				kept, got[`tally_unattached_volume_projects_dropped`])
		}
		for series, want := range map[string]bool{
			`tally_unattached_volumes{cloud="os-a",platform="openstack",project_id="p-1"}`:       true,
			`tally_unattached_volumes{cloud="os-b",platform="openstack",project_id="p-2"}`:       true,
			`tally_unattached_volumes{cloud="os-many",platform="openstack",project_id="p-1998"}`: true,
			`tally_unattached_volumes{cloud="os-many",platform="openstack",project_id="p-1999"}`: false,
			`tally_unattached_volumes{cloud="os-many",platform="openstack",project_id="p-2001"}`: false,
		} {
			if _, ok := got[series]; ok != want {
				t.Errorf("%s exported = %v, want %v", series, ok, want)
			}
		}
	})
}

// newUnattachedRefresher builds an UnattachedRefresher over a registry of its
// own, and returns the log it writes.
func newUnattachedRefresher(report *unattached.Report, opts metrics.UnattachedOptions,
) (*metrics.UnattachedRefresher, *prometheus.Registry, *syncBuffer) {
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return metrics.NewUnattachedRefresher(report, metrics.New(reg), logger, opts), reg, logs
}

// unattachedRefresh runs one refresh and fails the test unless it succeeded.
func unattachedRefresh(t *testing.T, r *metrics.UnattachedRefresher) {
	t.Helper()

	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
}

// seedUnattached writes the volumes the refreshes count and the snapshots
// that price two of them. os-a/p-1 holds two volumes past the threshold and
// one attached, and os-b/p-2 one past it and one too young. vol-a1 and vol-b
// are available since the 16th of May. The closing snapshot of May and the
// newest one of June each hold a row of the state run of vol-a1, and the
// newest one of June alone a row of that of vol-b.
func (f *costFixture) seedUnattached(t *testing.T) {
	t.Helper()

	forty, ten := unattachedNow.AddDate(0, 0, -40), unattachedNow.AddDate(0, 0, -10)
	f.seedVolume(t, "os-a", "p-1", "vol-a1", `{"size_gb": 100}`, forty)
	f.seedVolume(t, "os-a", "p-1", "vol-a2", `{"size_gb": 12.5}`, forty)
	f.seedVolume(t, "os-a", "p-1", "vol-a3", `{"size_gb": 50}`, forty)
	f.reportingExec(t, `UPDATE current_resources SET state = 'in-use', state_since = $1
	                    WHERE resource_id = 'vol-a3'`, forty)
	f.seedVolume(t, "os-b", "p-2", "vol-b", `{"size_gb": 20}`, forty)
	f.seedVolume(t, "os-b", "p-2", "vol-b-young", `{"size_gb": 30}`, ten)

	june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	may := june.AddDate(0, -1, 0)
	asOf := time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC)
	f.engineExec(t,
		`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1'), ($2, $3, 'v1')`,
		may, june, asOf)
	f.engineExec(t,
		`INSERT INTO cost_snapshot_resources (period_from, as_of, resource_type, cloud, resource_id,
		                                     state, state_from, amount, currency)
		 VALUES ($1, $2, 'volume', 'os-a', 'vol-a1', 'available', $4, 1.50, 'EUR'),
		        ($2, $3, 'volume', 'os-a', 'vol-a1', 'available', $2, 2.00, 'EUR'),
		        ($2, $3, 'volume', 'os-b', 'vol-b', 'available', $2, 0.80, 'EUR')`,
		may, june, asOf, forty)
}

// seedVolume writes one available OpenStack volume whose state holds since
// since.
func (f *costFixture) seedVolume(t *testing.T, cloud, project, id, size string, since time.Time) {
	t.Helper()

	f.reportingExec(t,
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at, state_since)
		 VALUES ($1, 'openstack', 'volume', $2, $3, 'available', $4::jsonb, 'volume.update', $5, $5, $5)`,
		cloud, id, project, size, since)
}
