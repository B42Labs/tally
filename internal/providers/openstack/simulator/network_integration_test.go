// This file holds a sync of the simulated cloud with observe_network set,
// through the Syncer cmd/tally-reporting builds, into the network tables of a
// real database. api_network_test.go holds what the listings answer; this is
// what a drill reads back from the database afterwards.
package simulator

import (
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/reporting/ingest"
	inventory "github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// networkCloud is the cloud the sync stores the simulated network under.
const networkCloud = "os-sim-network"

func TestSyncStoresTheNetworkOfTheSimulatedCloud(t *testing.T) {
	db := storetest.NewDB(t)
	month := syncMonth(t)
	at := month.Oracle.PeriodFrom.AddDate(0, 0, 20)

	api, err := NewCloudAPI(NewClock(at, 0, time.Now), month.Oracle, month.Schedule)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
		Cloud: networkCloud, Platform: "openstack", Adapter: "openstack",
		AdapterConfig:  map[string]any{"os_cloud": testCloud, "include_octavia": true},
		ObserveNetwork: true,
	}}}
	syncer := reconciliation.New(db.Store, ingest.New(registry.New(), false, nil, nil), cfg,
		map[string]reconciliation.Adapter{"openstack": adapters.NewOpenStack(slog.New(slog.DiscardHandler))},
		func() time.Time { return at }, 0, nil).
		WithNetwork(inventory.NewRecorder(db.Store, 10240))

	if _, err := syncer.Sync(t.Context(), networkCloud, nil); err != nil {
		t.Fatalf("Sync() error = %v, want nil", err)
	}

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

	var observedAt time.Time
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT observed_at FROM network_observed_clouds WHERE cloud = $1`, networkCloud).Scan(&observedAt); err != nil {
		t.Fatalf("reading when %s was listed: %v", networkCloud, err)
	}
	if !observedAt.Equal(at) {
		t.Errorf("observed_at = %s, want the instant of the sync %s", instantText(observedAt), instantText(at))
	}
}
