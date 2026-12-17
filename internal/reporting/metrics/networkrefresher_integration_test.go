package metrics_test

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// networkNow is the clock of the network refreshes, and networkListed the
// instant os-a was last listed at.
var (
	networkNow    = time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	networkListed = time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC)
)

// resourcesOf is the eight tally_network_resources series of one project, with
// the counts given and zeros for the rest.
func resourcesOf(cloud, project string, counts map[string]float64) map[string]float64 {
	series := map[string]float64{}
	for _, kind := range []string{"floating_ip", "router"} {
		for _, finding := range []string{"unbound", "silent", "unmeasured", "used"} {
			series[fmt.Sprintf(`tally_network_resources{cloud=%q,finding=%q,kind=%q,platform="openstack",project_id=%q}`,
				cloud, finding, kind, project)] = counts[kind+"/"+finding]
		}
	}
	return series
}

// wantNetwork is what a refresh at networkNow exports over the rows
// seedNetwork writes, at a threshold of 30 days.
func wantNetwork() map[string]float64 {
	want := map[string]float64{
		`tally_network_sent_bytes{cloud="os-a",platform="openstack",project_id="p-1"}`:    5000,
		`tally_network_last_day_timestamp_seconds{cloud="os-a",platform="openstack"}`:     float64(networkNow.Truncate(24 * time.Hour).Unix()),
		`tally_network_observed_timestamp_seconds{cloud="os-a",platform="openstack"}`:     float64(networkListed.Unix()),
		`tally_network_observed_timestamp_seconds{cloud="os-empty",platform="openstack"}`: float64(networkListed.Unix()),
		`tally_network_idle_min_days`:   30,
		`tally_network_projects_folded`: 0,
	}
	maps.Copy(want, resourcesOf("os-a", "p-1", map[string]float64{"floating_ip/unbound": 1, "router/silent": 1}))
	maps.Copy(want, resourcesOf("os-a", "p-2", map[string]float64{"floating_ip/unmeasured": 1}))
	return want
}

func TestNetworkRefresh(t *testing.T) {
	db := storetest.NewDB(t)
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := db.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	seedNetwork(t, exec)
	report := network.New(sqlcgen.New(db.Store.Pool()), nil, true)
	thirty := metrics.NetworkOptions{MinDays: 30, Now: func() time.Time { return networkNow }}

	// many replaces the projects of os-many with n of one unbound floating IP
	// each, and the project of os-long with one whose id is too long for a
	// label when long is set. A cloud with a resource was listed, the way the
	// recorder leaves it.
	many := func(t *testing.T, n int, long bool) {
		t.Helper()
		exec(t, `DELETE FROM network_resources WHERE cloud IN ('os-many', 'os-long')`)
		exec(t, `DELETE FROM network_observed_clouds WHERE cloud IN ('os-many', 'os-long')`)
		if n > 0 {
			exec(t, `INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ('os-many', $1)`, networkListed)
		}
		exec(t, `INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, bound, binding_since,
		                                        instance_ids, unmeasured_ports)
		         SELECT 'os-many', 'floating_ip', 'fip-' || n, 'pp-' || lpad(n::text, 4, '0'), '', false, $1, '{}', 0
		         FROM generate_series(1, $2::int) AS n`, networkNow.AddDate(0, 0, -90), n)
		if long {
			exec(t, `INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ('os-long', $1)`, networkListed)
			exec(t, `INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, bound, binding_since,
			                                        instance_ids, unmeasured_ports)
			         VALUES ('os-long', 'router', 'r-long', $1, '', false, $2, '{}', 0)`,
				strings.Repeat("x", 129), networkNow.AddDate(0, 0, -90))
		}
	}

	t.Run("exports the resources, the sent bytes and the instants of every cloud", func(t *testing.T) {
		r, reg, _ := newNetworkRefresher(report, thirty)
		networkRefresh(t, r)
		assertGauges(t, gaugesOf(t, reg, "tally_network_"), wantNetwork())
	})

	t.Run("folds the projects past the limit into the overflow value of their cloud", func(t *testing.T) {
		// os-a holds two projects, so 1,999 more make 2,001. p-1 holds two
		// resources and every other project one, so the one folded is the
		// last of os-many by project id.
		many(t, 1999, false)
		r, reg, _ := newNetworkRefresher(report, thirty)
		networkRefresh(t, r)

		got := gaugesOf(t, reg, "tally_network_")
		labelled := projectsOf(got)
		if !labelled["os-many/other"] {
			t.Error("os-many has no series under the overflow value")
		}
		delete(labelled, "os-many/other")
		if len(labelled) != 2000 {
			t.Errorf("%d projects keep a label, want 2000", len(labelled))
		}
		if got[`tally_network_projects_folded`] != 1 {
			t.Errorf("tally_network_projects_folded = %v, want 1", got[`tally_network_projects_folded`])
		}
		if labelled["os-many/pp-1999"] {
			t.Error("os-many/pp-1999 keeps its label, want it folded")
		}
		overflow := `tally_network_resources{cloud="os-many",finding="unbound",kind="floating_ip",platform="openstack",project_id="other"}`
		if got[overflow] != 1 {
			t.Errorf("%s = %v, want 1", overflow, got[overflow])
		}
		if sum := cloudSum(got, "os-many"); sum != 1999 {
			t.Errorf("the resources of os-many sum to %v, want 1999", sum)
		}
		many(t, 0, false)
	})

	t.Run("sums the sent bytes of the folded projects under the overflow value", func(t *testing.T) {
		// 2,000 projects of os-many beside the two of os-a fold the last two by
		// project id, whose instances sent 700 and 300 bytes on the newest day.
		many(t, 2000, false)
		exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		         VALUES ('os-many', '2026-07-30', 2, 2)`)
		exec(t, `INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
		                                          measured_seconds, reserved_vcpus, reserved_ram_gb, sent_bytes)
		         VALUES ('os-many', '2026-07-30', 'vm-x', 'pp-1999', 86400, 0, 86400, 1, 1, 700),
		                ('os-many', '2026-07-30', 'vm-y', 'pp-2000', 86400, 0, 86400, 1, 1, 300)`)
		r, reg, _ := newNetworkRefresher(report, thirty)
		networkRefresh(t, r)

		got := gaugesOf(t, reg, "tally_network_")
		if got[`tally_network_projects_folded`] != 2 {
			t.Errorf("tally_network_projects_folded = %v, want 2", got[`tally_network_projects_folded`])
		}
		const other = `tally_network_sent_bytes{cloud="os-many",platform="openstack",project_id="other"}`
		if got[other] != 1000 {
			t.Errorf("%s = %v, want the 1000 bytes of the two folded projects", other, got[other])
		}
		exec(t, `DELETE FROM instance_usage_days WHERE cloud = 'os-many'`)
		exec(t, `DELETE FROM instance_usage_measured_days WHERE cloud = 'os-many'`)
		many(t, 0, false)
	})

	t.Run("sets an id too long for a label aside before the limit", func(t *testing.T) {
		for _, tc := range []struct {
			others       int
			wantLabelled int
			wantFolded   float64
		}{
			{others: 1998, wantLabelled: 2000, wantFolded: 1},
			{others: 1999, wantLabelled: 2000, wantFolded: 2},
		} {
			many(t, tc.others, true)
			r, reg, _ := newNetworkRefresher(report, thirty)
			networkRefresh(t, r)

			got := gaugesOf(t, reg, "tally_network_")
			labelled := projectsOf(got)
			delete(labelled, "os-long/other")
			delete(labelled, "os-many/other")
			if len(labelled) != tc.wantLabelled || got[`tally_network_projects_folded`] != tc.wantFolded {
				t.Errorf("beside %d others: %d projects keep a label and %v are folded, want %d and %v",
					tc.others+2, len(labelled), got[`tally_network_projects_folded`], tc.wantLabelled, tc.wantFolded)
			}
			long := `tally_network_resources{cloud="os-long",finding="unbound",kind="router",platform="openstack",project_id="other"}`
			if got[long] != 1 {
				t.Errorf("%s = %v, want 1", long, got[long])
			}
		}
		many(t, 0, false)
	})

	t.Run("touches no gauge when the read fails", func(t *testing.T) {
		pool, err := pgxpool.New(t.Context(), db.URL)
		if err != nil {
			t.Fatalf("pgxpool.New() error = %v, want nil", err)
		}
		pool.Close()
		// Both refreshers write the one registry, so what the second leaves on
		// it is what the first wrote.
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		good := metrics.NewNetworkRefresher(report, m, slog.New(slog.DiscardHandler), thirty)
		failing := metrics.NewNetworkRefresher(network.New(sqlcgen.New(pool), nil, true), m,
			slog.New(slog.DiscardHandler), metrics.NetworkOptions{MinDays: 1, Now: thirty.Now})
		networkRefresh(t, good)
		before := gaugesOf(t, reg, "tally_network_")

		err = failing.Refresh(t.Context())
		if err == nil || !strings.HasPrefix(err.Error(), "summing the network usage: ") {
			t.Fatalf("Refresh() error = %v, want the wrapped read error", err)
		}
		assertGauges(t, gaugesOf(t, reg, "tally_network_"), before)
	})

	t.Run("removes the series of a project that is gone", func(t *testing.T) {
		r, reg, _ := newNetworkRefresher(report, thirty)
		networkRefresh(t, r)
		exec(t, `DELETE FROM network_resources WHERE cloud = 'os-a' AND project_id = 'p-2'`)
		networkRefresh(t, r)

		want := wantNetwork()
		for series := range want {
			if strings.Contains(series, `project_id="p-2"`) {
				delete(want, series)
			}
		}
		assertGauges(t, gaugesOf(t, reg, "tally_network_"), want)
	})

	t.Run("logs a refresh that fails", func(t *testing.T) {
		r, _, logs := newNetworkRefresher(report, thirty)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r.Run(ctx, time.Hour)

		if lines := logs.lines("could not refresh the network usage gauges"); len(lines) != 1 {
			t.Errorf("the log holds %d warn lines, want 1:\n%s", len(lines), logs)
		}
	})
}

// seedNetwork writes two clouds. os-a is measured for all of July up to the
// day before networkNow and holds an unbound floating IP and a router with
// nothing behind it of p-1, and a load balancer address of p-2; an instance of
// p-1 sent 5000 bytes on the newest day. os-empty is listed and holds nothing.
func seedNetwork(t *testing.T, exec func(*testing.T, string, ...any)) {
	t.Helper()

	old := networkNow.AddDate(0, 0, -90)
	exec(t, `INSERT INTO network_observed_clouds (cloud, observed_at) VALUES ('os-a', $1), ('os-empty', $1)`,
		networkListed)
	exec(t, `INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
	         SELECT 'os-a', d::date, 0, 0
	         FROM generate_series('2026-07-01'::date, '2026-07-30'::date, interval '1 day') d`)
	exec(t, `INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
	                                          measured_seconds, reserved_vcpus, reserved_ram_gb, peak_network_bps,
	                                          sent_bytes)
	         VALUES ('os-a', '2026-07-30', 'vm-1', 'p-1', 86400, 0, 86400, 1, 1, 100, 5000)`)
	exec(t, `INSERT INTO network_resources (cloud, kind, resource_id, project_id, name, port_id, bound, binding_since,
	                                        instance_ids, unmeasured_ports)
	         VALUES ('os-a', 'floating_ip', 'fip-1', 'p-1', '203.0.113.1', NULL, false, $1, '{}', 0),
	                ('os-a', 'router', 'r-1', 'p-1', 'edge', NULL, true, $1, '{}', 0),
	                ('os-a', 'floating_ip', 'fip-2', 'p-2', '203.0.113.2', 'port-lb', true, $1, '{}', 1)`, old)
}

// newNetworkRefresher builds a NetworkRefresher over a registry of its own,
// and returns the log it writes.
func newNetworkRefresher(report *network.Report, opts metrics.NetworkOptions,
) (*metrics.NetworkRefresher, *prometheus.Registry, *syncBuffer) {
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return metrics.NewNetworkRefresher(report, metrics.New(reg), logger, opts), reg, logs
}

// networkRefresh runs one refresh and fails the test unless it succeeded.
func networkRefresh(t *testing.T, r *metrics.NetworkRefresher) {
	t.Helper()

	if err := r.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
}

// projectsOf is every cloud/project the resource gauge carries a series of.
func projectsOf(gauges map[string]float64) map[string]bool {
	projects := map[string]bool{}
	for series := range gauges {
		if !strings.HasPrefix(series, "tally_network_resources{") {
			continue
		}
		projects[labelOf(series, "cloud")+"/"+labelOf(series, "project_id")] = true
	}
	return projects
}

// cloudSum adds up the resource gauge of one cloud over every project, kind
// and finding.
func cloudSum(gauges map[string]float64, cloud string) float64 {
	total := 0.0
	for series, value := range gauges {
		if strings.HasPrefix(series, "tally_network_resources{") && labelOf(series, "cloud") == cloud {
			total += value
		}
	}
	return total
}

// labelOf reads one label value out of a series as gaugesOf renders it.
func labelOf(series, name string) string {
	_, rest, ok := strings.Cut(series, name+`="`)
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, `"`)
	return value
}
