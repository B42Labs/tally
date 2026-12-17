// This file holds syncs of the simulated cloud with observe_network set,
// through the Syncer cmd/tally-reporting builds, into the network tables of a
// real database. api_network_test.go holds what the listings answer; this is
// what a drill reads back from the database afterwards, and what the network
// usage report finds in it.
package simulator

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/reporting/ingest"
	inventory "github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// networkCloud is the cloud the sync stores the simulated network under.
const networkCloud = "os-sim-network"

// networkIdleBPS is the threshold the recorder counts an active day by, the
// default of TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS.
const networkIdleBPS = 10240

// syncNetwork serves the month at the instant at and runs one sync of cloud
// against it, with the network observed.
func syncNetwork(t *testing.T, db storetest.DB, month Month, cloud string, at time.Time) {
	t.Helper()

	api, err := NewCloudAPI(NewClock(at, 0, time.Now), month.Oracle, month.Schedule)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
		Cloud: cloud, Platform: "openstack", Adapter: "openstack",
		AdapterConfig:  map[string]any{"os_cloud": testCloud, "include_octavia": true},
		ObserveNetwork: true,
	}}}
	syncer := reconciliation.New(db.Store, ingest.New(registry.New(), false, nil, nil), cfg,
		map[string]reconciliation.Adapter{"openstack": adapters.NewOpenStack(slog.New(slog.DiscardHandler))},
		func() time.Time { return at }, 0, nil).
		WithNetwork(inventory.NewRecorder(db.Store, networkIdleBPS))

	// The fake cloud attaches no volume to a server, so the adapter reads no
	// size for a shoot worker booted from one. Over a projection that never
	// held such a worker, the sync creates it without a size, which the size
	// schema refuses. That refusal is the one error a run here may carry: the
	// network step runs after it, and its own errors fail the test.
	result, err := syncer.Sync(t.Context(), cloud, nil)
	if err != nil {
		for _, e := range result.Stats.Errors {
			if !strings.HasPrefix(e, "event ") || !strings.Contains(e, " rejected: size_schema: ") {
				t.Fatalf("Sync(%s at %s) error = %v, want none but the refused sizeless creates", cloud,
					instantText(at), err)
			}
		}
	}
	// The list of errors is capped, so the network step is proved by what it
	// wrote rather than by the absence of its error.
	var observedAt time.Time
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT observed_at FROM network_observed_clouds WHERE cloud = $1`, cloud).Scan(&observedAt); err != nil {
		t.Fatalf("reading when %s was listed: %v", cloud, err)
	}
	if !observedAt.Equal(at) {
		t.Fatalf("observed_at of %s = %s, want the instant of the sync %s", cloud, instantText(observedAt),
			instantText(at))
	}
}

func TestSyncStoresTheNetworkOfTheSimulatedCloud(t *testing.T) {
	db := storetest.NewDB(t)
	month := syncMonth(t)
	at := month.Oracle.PeriodFrom.AddDate(0, 0, 20)

	syncNetwork(t, db, month, networkCloud, at)

	// What the network usage report finds in a simulated cloud: the addresses
	// of the classic tenants, which are never associated, the addresses of the
	// load balancers, on a VIP port nothing measures, and the routers of the
	// shoots and of the CI tenant, with the servers on their networks.
	var unbound, balancers, routers int
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT count(*) FILTER (WHERE kind = 'floating_ip' AND NOT bound),
		        count(*) FILTER (WHERE kind = 'floating_ip' AND bound AND unmeasured_ports = 1
		                         AND cardinality(instance_ids) = 0),
		        count(*) FILTER (WHERE kind = 'router' AND bound AND cardinality(instance_ids) > 0)
		 FROM network_resources WHERE cloud = $1`, networkCloud).Scan(&unbound, &balancers, &routers); err != nil {
		t.Fatalf("reading the network of %s: %v", networkCloud, err)
	}
	if unbound == 0 || balancers == 0 || routers == 0 {
		t.Errorf("the sync stored %d unbound addresses, %d load balancer addresses and %d routers with "+
			"instances, want each of them", unbound, balancers, routers)
	}
}

// TestTheReportJudgesTheSimulatedNetwork runs the order a drill follows: a sync
// early in the month, the measured days of the month so far, and a sync while
// a CI runner and the workers of the shoots are alive. The second sync is what
// carries the active days to the routers, so the same month without it calls
// no router used.
func TestTheReportJudgesTheSimulatedNetwork(t *testing.T) {
	db := storetest.NewDB(t)
	month := syncMonth(t)
	first := month.Oracle.PeriodFrom.AddDate(0, 0, 7).Add(12 * time.Hour)
	second := ciRunnerAlive(t, month.Oracle)
	now := second.Add(time.Hour)
	// The longest threshold under which every binding of the first sync is
	// judged at now.
	minDays := int(now.Sub(first) / (24 * time.Hour))

	const twice, once = "os-sim-twice", "os-sim-once"
	syncNetwork(t, db, month, twice, first)
	syncNetwork(t, db, month, once, first)
	for _, cloud := range []string{twice, once} {
		storeMeasuredDays(t, db, month.Oracle, cloud, second)
	}
	syncNetwork(t, db, month, twice, second)

	report := inventory.New(sqlcgen.New(db.Store.Pool()), nil, true)
	judge := func(t *testing.T, cloud string) []inventory.Usage {
		t.Helper()
		var all []inventory.Usage
		for _, finding := range []inventory.Finding{
			inventory.Unbound, inventory.Silent, inventory.Unmeasured, inventory.Used,
		} {
			usages, err := report.Resources(t.Context(), inventory.Filter{
				Cloud: &cloud, Finding: &finding, MinDays: minDays, Now: now,
			}, nil, 10000)
			if err != nil {
				t.Fatalf("Resources(%s) error = %v, want nil", finding, err)
			}
			all = append(all, usages...)
		}
		return all
	}

	t.Run("calls the shoot and CI routers used, and the addresses unbound or unmeasured", func(t *testing.T) {
		var shoots, ci, unbound, balancers int
		for _, u := range judge(t, twice) {
			// A binding the second sync saw first is used for its age alone.
			if !u.BindingSince.Equal(first) {
				continue
			}
			switch {
			case u.Kind == inventory.Router && u.Finding == inventory.Used && strings.HasPrefix(u.Name, "shoot--"):
				shoots++
			case u.Kind == inventory.Router && u.Finding == inventory.Used && u.Name == "ci":
				ci++
			case u.Kind == inventory.FloatingIP && u.Finding == inventory.Unbound:
				unbound++
			case u.Kind == inventory.FloatingIP && u.Finding == inventory.Unmeasured && u.UnmeasuredPorts == 1:
				balancers++
			}
		}
		if shoots == 0 || ci != 1 || unbound == 0 || balancers == 0 {
			t.Errorf("the report judged %d shoot routers and %d CI routers used, %d addresses unbound and %d "+
				"load balancer addresses unmeasured, want shoot routers, the CI router and addresses of both",
				shoots, ci, unbound, balancers)
		}
	})

	t.Run("calls no router used without the second sync", func(t *testing.T) {
		routers := 0
		for _, u := range judge(t, once) {
			if u.Kind != inventory.Router {
				continue
			}
			routers++
			if u.Finding == inventory.Used {
				t.Errorf("router %s (%s) is used, want silent or unmeasured", u.ResourceID, u.Name)
			}
		}
		if routers == 0 {
			t.Error("the first sync stored no router")
		}
	})
}

// ciRunnerAlive is the first full hour from day 15 of the month on, in
// working hours, at which a CI runner is active.
func ciRunnerAlive(t *testing.T, oracle Oracle) time.Time {
	t.Helper()

	for day := 14; day < 28; day++ {
		for hour := 9; hour < 17; hour++ {
			at := oracle.PeriodFrom.AddDate(0, 0, day).Add(time.Duration(hour) * time.Hour)
			for _, resource := range oracle.Resources {
				if resource.ResourceType != typeInstance || resource.Workload != workloadCI {
					continue
				}
				for _, interval := range resource.Intervals {
					if interval.State == stateActive && !at.Before(interval.From) && at.Before(interval.To) {
						return at
					}
				}
			}
		}
	}
	t.Fatal("no CI runner is active in the working hours of days 15 to 28")
	return time.Time{}
}

// storeMeasuredDays writes what the daily measurement would store for cloud
// from the first day of the month through the UTC day of through: every day as
// measured, and every instance polled on it with the busiest hour of its
// network traffic, in and out together.
func storeMeasuredDays(t *testing.T, db storetest.DB, oracle Oracle, cloud string, through time.Time) {
	t.Helper()

	// The grid the metrics store is fed on. The increment between two samples
	// is the bytes of the step that began at the first of them, and the steps
	// are summed per hour, so a runner that lived for minutes has its hour.
	samples, _, err := TrafficOf(oracle, oracle.Seed, testMetricsInterval)
	if err != nil {
		t.Fatalf("TrafficOf() error = %v, want nil", err)
	}
	type series struct{ name, id string }
	type hour struct {
		id string
		at time.Time
	}
	previous := map[series]Sample{}
	hourly := map[hour]int64{}
	projects := map[string]string{}
	for _, s := range samples {
		key := series{s.Name, s.Labels["resource_id"]}
		if p, ok := previous[key]; ok {
			hourly[hour{key.id, p.At.Truncate(time.Hour)}] += s.Value - p.Value
		}
		previous[key] = s
		projects[key.id] = s.Labels["project_id"]
	}

	last := through.UTC().Truncate(24 * time.Hour)
	type instanceDay struct {
		id  string
		day time.Time
	}
	peaks := map[instanceDay]float64{}
	for h, bytes := range hourly {
		day := h.at.UTC().Truncate(24 * time.Hour)
		if day.After(last) {
			continue
		}
		key := instanceDay{h.id, day}
		peaks[key] = max(peaks[key], float64(bytes)/3600)
	}

	var ids, projectIDs []string
	var days []time.Time
	var peakBPS []float64
	for key, peak := range peaks {
		ids = append(ids, key.id)
		projectIDs = append(projectIDs, projects[key.id])
		days = append(days, key.day)
		peakBPS = append(peakBPS, peak)
	}
	pool := db.Store.Pool()
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		 SELECT $1, d::date, 0, 0 FROM generate_series($2::date, $3::date, interval '1 day') d`,
		cloud, oracle.PeriodFrom, last); err != nil {
		t.Fatalf("storing the measured days of %s: %v", cloud, err)
	}
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
		                                  measured_seconds, reserved_vcpus, reserved_ram_gb, peak_network_bps)
		 SELECT $1, d.day, d.id, d.project, 86400, 0, 86400, 1, 1, d.peak
		 FROM unnest($2::date[], $3::text[], $4::text[], $5::float8[]) AS d(day, id, project, peak)`,
		cloud, days, ids, projectIDs, peakBPS); err != nil {
		t.Fatalf("storing the instance days of %s: %v", cloud, err)
	}
}
