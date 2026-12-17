package network_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// idleNetworkBPS is the threshold the recorder under test counts an active day
// by, the default of TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS.
const idleNetworkBPS = 10240

// The instants the listings of a subtest are recorded at, one day apart.
var (
	firstSync  = time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	secondSync = time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
	thirdSync  = time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)
)

// storedRow is a network_resources row as the assertions compare it: the
// instants as text, and the empty string for a column holding NULL.
type storedRow struct {
	kind          string
	resourceID    string
	projectID     string
	name          string
	portID        string
	bound         bool
	bindingSince  string
	instanceIDs   []string
	unmeasured    int
	lastActiveDay string
}

// address is a floating IP of project p-1 on port, bound unless port is
// empty, with the instances behind it.
func address(id, port string, instances ...string) network.Resource {
	return network.Resource{
		Kind: network.FloatingIP, ResourceID: id, ProjectID: "p-1", Name: "203.0.113.7",
		PortID: port, Bound: port != "", InstanceIDs: instances,
	}
}

// router is a router of project p-1 with an interface, and the instances on
// the networks behind it.
func router(id string, instances ...string) network.Resource {
	return network.Resource{
		Kind: network.Router, ResourceID: id, ProjectID: "p-1", Name: "edge",
		Bound: true, InstanceIDs: instances,
	}
}

func TestRecord(t *testing.T) {
	db := storetest.NewDB(t)
	recorder := network.NewRecorder(db.Store, idleNetworkBPS)

	record := func(t *testing.T, cloud string, at time.Time, resources ...network.Resource) {
		t.Helper()
		if err := recorder.Record(t.Context(), cloud, resources, at); err != nil {
			t.Fatalf("Record() error = %v, want nil", err)
		}
	}

	// measure stores the busiest hour of network traffic of one instance on one
	// day, beside the measured day it belongs to.
	measure := func(t *testing.T, cloud, day, instance string, peakBPS float64) {
		t.Helper()
		ctx := t.Context()
		if _, err := db.Store.Pool().Exec(ctx,
			`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
			 VALUES ($1, $2::date, 1, 1) ON CONFLICT DO NOTHING`, cloud, day); err != nil {
			t.Fatalf("storing the measured day %s: %v", day, err)
		}
		if _, err := db.Store.Pool().Exec(ctx,
			`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds,
			                                  shutoff_seconds, measured_seconds, reserved_vcpus,
			                                  reserved_ram_gb, peak_network_bps)
			 VALUES ($1, $2::date, $3, 'p-1', 86400, 0, 86400, 1, 1, $4)`,
			cloud, day, instance, peakBPS); err != nil {
			t.Fatalf("storing the day %s of %s: %v", day, instance, err)
		}
	}

	t.Run("stores a resource seen for the first time with the run's instant", func(t *testing.T) {
		const cloud = "os-new"
		record(t, cloud, firstSync,
			address("fip-1", "port-1", "vm-1"),
			address("fip-2", ""),
			network.Resource{
				Kind: network.Router, ResourceID: "r-1", ProjectID: "p-2", Name: "edge",
				Bound: true, InstanceIDs: []string{"vm-1", "vm-2"}, UnmeasuredPorts: 2,
			},
		)

		assertRows(t, db, cloud, []storedRow{
			{
				kind: "floating_ip", resourceID: "fip-1", projectID: "p-1", name: "203.0.113.7",
				portID: "port-1", bound: true, bindingSince: rfc(firstSync), instanceIDs: []string{"vm-1"},
			},
			{
				kind: "floating_ip", resourceID: "fip-2", projectID: "p-1", name: "203.0.113.7",
				bindingSince: rfc(firstSync), instanceIDs: []string{},
			},
			{
				kind: "router", resourceID: "r-1", projectID: "p-2", name: "edge", bound: true,
				bindingSince: rfc(firstSync), instanceIDs: []string{"vm-1", "vm-2"}, unmeasured: 2,
			},
		})
		assertObservedAt(t, db, cloud, firstSync)
	})

	t.Run("keeps binding_since through a sync with the same binding", func(t *testing.T) {
		const cloud = "os-same"
		record(t, cloud, firstSync, address("fip-1", "port-1", "vm-1"), address("fip-2", ""), router("r-1"))
		// The instances behind a resource are no part of its binding.
		record(t, cloud, secondSync, address("fip-1", "port-1", "vm-1"), address("fip-2", ""),
			router("r-1", "vm-3"))

		for _, row := range rowsOf(t, db, cloud) {
			if row.bindingSince != rfc(firstSync) {
				t.Errorf("binding_since of %s = %s, want the first sync %s",
					row.resourceID, row.bindingSince, rfc(firstSync))
			}
		}
		assertObservedAt(t, db, cloud, secondSync)
	})

	t.Run("starts binding_since over once the binding changed", func(t *testing.T) {
		const cloud = "os-changed"
		record(t, cloud, firstSync,
			address("fip-unbound", "port-1"),
			address("fip-moved", "port-2"),
			address("fip-bound", ""),
			network.Resource{Kind: network.Router, ResourceID: "r-detached", ProjectID: "p-1", Bound: true},
		)
		record(t, cloud, secondSync,
			address("fip-unbound", ""),
			address("fip-moved", "port-3"),
			address("fip-bound", "port-4"),
			network.Resource{Kind: network.Router, ResourceID: "r-detached", ProjectID: "p-1"},
			address("fip-new", "port-5"),
		)

		for _, row := range rowsOf(t, db, cloud) {
			if row.bindingSince != rfc(secondSync) {
				t.Errorf("binding_since of %s = %s, want the second sync %s",
					row.resourceID, row.bindingSince, rfc(secondSync))
			}
		}
	})

	t.Run("advances last_active_day to a day at or above the threshold", func(t *testing.T) {
		const cloud = "os-active"
		record(t, cloud, firstSync, address("fip-1", "port-1", "vm-1"), router("r-1", "vm-1", "vm-2"))
		// The day the binding began counts. A day below the threshold does not.
		measure(t, cloud, "2026-07-01", "vm-1", idleNetworkBPS)
		measure(t, cloud, "2026-07-02", "vm-1", idleNetworkBPS-1)
		record(t, cloud, secondSync, address("fip-1", "port-1", "vm-1"), router("r-1", "vm-1", "vm-2"))
		assertLastActive(t, db, cloud, map[string]string{"fip-1": "2026-07-01", "r-1": "2026-07-01"})

		// Either instance behind the router moves it on.
		measure(t, cloud, "2026-07-03", "vm-2", 50000)
		record(t, cloud, thirdSync, address("fip-1", "port-1", "vm-1"), router("r-1", "vm-1", "vm-2"))
		assertLastActive(t, db, cloud, map[string]string{"fip-1": "2026-07-01", "r-1": "2026-07-03"})
	})

	t.Run("never moves last_active_day back while the binding holds", func(t *testing.T) {
		const cloud = "os-back"
		measure(t, cloud, "2026-07-01", "vm-1", 50000)
		record(t, cloud, firstSync, router("r-1", "vm-1", "vm-2"))
		measure(t, cloud, "2026-07-02", "vm-2", 20000)
		record(t, cloud, secondSync, router("r-1", "vm-1", "vm-2"))
		assertLastActive(t, db, cloud, map[string]string{"r-1": "2026-07-02"})

		// A raised threshold still counts the older day of vm-1, and no longer
		// the newer one of vm-2.
		raised := network.NewRecorder(db.Store, 30000)
		if err := raised.Record(t.Context(), cloud, []network.Resource{router("r-1", "vm-1", "vm-2")},
			secondSync.Add(time.Hour)); err != nil {
			t.Fatalf("Record() error = %v, want nil", err)
		}
		assertLastActive(t, db, cloud, map[string]string{"r-1": "2026-07-02"})

		// vm-2 is gone, and the instance left behind the router lists an older day.
		record(t, cloud, thirdSync, router("r-1", "vm-1"))
		assertLastActive(t, db, cloud, map[string]string{"r-1": "2026-07-02"})
	})

	t.Run("counts no active day from before the binding began", func(t *testing.T) {
		const cloud = "os-earlier"
		measure(t, cloud, "2026-06-30", "vm-1", 50000)
		record(t, cloud, firstSync, address("fip-1", "port-1", "vm-1"))

		assertLastActive(t, db, cloud, map[string]string{"fip-1": ""})
	})

	t.Run("keeps last_active_day once the instance is deleted", func(t *testing.T) {
		const cloud = "os-deleted"
		measure(t, cloud, "2026-07-01", "vm-1", 50000)
		record(t, cloud, firstSync, router("r-1", "vm-1"))
		assertLastActive(t, db, cloud, map[string]string{"r-1": "2026-07-01"})

		// The instance is gone from the listing, and its day rows are gone too.
		if _, err := db.Store.Pool().Exec(t.Context(),
			`DELETE FROM instance_usage_measured_days WHERE cloud = $1`, cloud); err != nil {
			t.Fatalf("forgetting the measured days: %v", err)
		}
		record(t, cloud, secondSync, router("r-1"))

		assertLastActive(t, db, cloud, map[string]string{"r-1": "2026-07-01"})
	})

	t.Run("clears last_active_day once the binding changed", func(t *testing.T) {
		const cloud = "os-rebound"
		measure(t, cloud, "2026-07-01", "vm-1", 50000)
		record(t, cloud, firstSync, address("fip-1", "port-1", "vm-1"))
		assertLastActive(t, db, cloud, map[string]string{"fip-1": "2026-07-01"})

		record(t, cloud, secondSync, address("fip-1", "port-2", "vm-2"))

		assertLastActive(t, db, cloud, map[string]string{"fip-1": ""})
	})

	t.Run("deletes the rows of a cloud whose listing is empty", func(t *testing.T) {
		const cloud = "os-emptied"
		record(t, cloud, firstSync, address("fip-1", "port-1"), router("r-1"))
		record(t, "os-neighbour", firstSync, address("fip-1", "port-1"))

		record(t, cloud, secondSync)

		assertRows(t, db, cloud, nil)
		// The listing happened, and it is what says the cloud holds nothing.
		assertObservedAt(t, db, cloud, secondSync)
		if rows := rowsOf(t, db, "os-neighbour"); len(rows) != 1 {
			t.Errorf("the other cloud holds %d rows, want its 1", len(rows))
		}
	})

	t.Run("refuses an incomplete or doubled listing and writes nothing", func(t *testing.T) {
		const cloud = "os-refused"
		record(t, cloud, firstSync, address("fip-1", "port-1"))
		want := rowsOf(t, db, cloud)

		for _, tt := range []struct {
			name      string
			resources []network.Resource
			want      string
		}{
			{
				name:      "no kind",
				resources: []network.Resource{{ResourceID: "fip-2", ProjectID: "p-1"}},
				want:      "the listing names an incomplete network resource",
			},
			{
				name:      "another kind",
				resources: []network.Resource{{Kind: "port", ResourceID: "fip-2", ProjectID: "p-1"}},
				want:      "the listing names an incomplete network resource",
			},
			{
				name:      "no id",
				resources: []network.Resource{{Kind: network.FloatingIP, ProjectID: "p-1"}},
				want:      "the listing names an incomplete network resource",
			},
			{
				name:      "no project",
				resources: []network.Resource{{Kind: network.Router, ResourceID: "r-1"}},
				want:      "the listing names an incomplete network resource",
			},
			{
				name:      "twice",
				resources: []network.Resource{address("fip-2", ""), address("fip-2", "port-2")},
				want:      "the listing names the floating_ip fip-2 twice",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				err := recorder.Record(t.Context(), cloud, tt.resources, secondSync)

				if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
					t.Fatalf("Record() error = %v, want it prefixed %q", err, tt.want)
				}
				if got := rowsOf(t, db, cloud); !reflect.DeepEqual(got, want) {
					t.Errorf("rows = %+v, want the ones before, %+v", got, want)
				}
				assertObservedAt(t, db, cloud, firstSync)
			})
		}
	})
}

// rowsOf reads the stored network of one cloud, ordered by kind and id.
func rowsOf(t *testing.T, db storetest.DB, cloud string) []storedRow {
	t.Helper()

	found, err := db.Store.Pool().Query(t.Context(),
		`SELECT kind, resource_id, project_id, name, port_id, bound, binding_since, instance_ids,
		        unmeasured_ports, last_active_day
		 FROM network_resources WHERE cloud = $1 ORDER BY kind, resource_id`, cloud)
	if err != nil {
		t.Fatalf("reading the network of %s: %v", cloud, err)
	}
	defer found.Close()

	var rows []storedRow
	for found.Next() {
		var (
			row        storedRow
			port       pgtype.Text
			since      time.Time
			lastActive pgtype.Date
		)
		if err := found.Scan(&row.kind, &row.resourceID, &row.projectID, &row.name, &port, &row.bound,
			&since, &row.instanceIDs, &row.unmeasured, &lastActive); err != nil {
			t.Fatalf("scanning a network row: %v", err)
		}
		row.portID, row.bindingSince = port.String, rfc(since)
		if lastActive.Valid {
			row.lastActiveDay = lastActive.Time.Format(time.DateOnly)
		}
		rows = append(rows, row)
	}
	if err := found.Err(); err != nil {
		t.Fatalf("reading the network of %s: %v", cloud, err)
	}
	return rows
}

// assertRows fails the test unless the stored network of cloud is exactly
// want.
func assertRows(t *testing.T, db storetest.DB, cloud string, want []storedRow) {
	t.Helper()

	if got := rowsOf(t, db, cloud); !reflect.DeepEqual(got, want) {
		t.Errorf("rows of %s =\n%+v\nwant\n%+v", cloud, got, want)
	}
}

// assertLastActive fails the test unless the last_active_day of each resource
// of cloud is the one want names for it, the empty string for NULL.
func assertLastActive(t *testing.T, db storetest.DB, cloud string, want map[string]string) {
	t.Helper()

	got := map[string]string{}
	for _, row := range rowsOf(t, db, cloud) {
		got[row.resourceID] = row.lastActiveDay
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("last_active_day of %s = %v, want %v", cloud, got, want)
	}
}

// assertObservedAt fails the test unless the last listing of cloud is recorded
// at want.
func assertObservedAt(t *testing.T, db storetest.DB, cloud string, want time.Time) {
	t.Helper()

	var got time.Time
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT observed_at FROM network_observed_clouds WHERE cloud = $1`, cloud).Scan(&got); err != nil {
		t.Fatalf("reading when %s was listed: %v", cloud, err)
	}
	if !got.Equal(want) {
		t.Errorf("observed_at of %s = %s, want %s", cloud, rfc(got), rfc(want))
	}
}

// rfc renders an instant the way the assertions compare instants.
func rfc(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339)
}
