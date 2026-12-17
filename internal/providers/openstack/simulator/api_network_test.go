package simulator

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	inventory "github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
)

// The paths a sync of a cloud that observes its network reads beside the
// floating IPs.
const (
	routersPath = "/network/v2.0/routers"
	portsPath   = "/network/v2.0/ports"
)

// networkSchedule is a hand-built schedule of one router with an interface,
// one server port that is bound a minute after it is created, and one address
// created on a load balancer's VIP. Each transition carries the payload member
// the index reads, shaped the way render.go writes it.
func networkSchedule() Schedule {
	at := func(day int, offset time.Duration) time.Time { return cloudDay(day).Add(offset) }
	port := func(status string) map[string]any {
		return map[string]any{"port": map[string]any{
			"id": "port-1", "network_id": "net-1", "device_owner": "compute:nova",
			"device_id": "web-01", "project_id": cloudTenant, "tenant_id": cloudTenant, "status": status,
		}}
	}
	iface := map[string]any{"router_interface": map[string]any{
		"id": "router-1", "network_id": "net-1", "port_id": "router-port-1", "subnet_id": "subnet-1",
		"tenant_id": cloudTenant,
	}}
	return Schedule{
		{
			At: at(2, 0), EventType: "router.create.end", ResourceID: "router-1",
			Payload: map[string]any{"router": map[string]any{"id": "router-1", "name": "edge"}},
		},
		{At: at(2, time.Second), EventType: "router.interface.create", ResourceID: "router-1", Payload: iface},
		{
			At: at(2, time.Hour), EventType: "floatingip.create.end", ResourceID: "fip-vip",
			Payload: map[string]any{"floatingip": map[string]any{
				"id": "fip-vip", "port_id": "vip-port-1", "fixed_ip_address": "10.250.0.5",
				"router_id": "router-1",
			}},
		},
		{At: at(3, 0), EventType: "port.create.end", ResourceID: "port-1", Payload: port("DOWN")},
		{At: at(3, time.Minute), EventType: "port.update.end", ResourceID: "port-1", Payload: port("ACTIVE")},
		{
			At: at(6, 0), EventType: "port.delete.end", ResourceID: "port-1",
			Payload: map[string]any{"port_id": "port-1"},
		},
		{At: at(8, 0), EventType: "router.interface.delete", ResourceID: "router-1", Payload: iface},
		{
			At: at(8, time.Second), EventType: "router.delete.end", ResourceID: "router-1",
			Payload: map[string]any{"router_id": "router-1"},
		},
	}
}

// networkServer serves networkSchedule beside an oracle of two addresses, one
// the schedule created and one it did not, with the clock frozen at at.
func networkServer(t *testing.T, at time.Time) (*httptest.Server, string) {
	t.Helper()

	handler, err := NewCloudAPI(NewClock(at, 0, time.Now), Oracle{
		Cloud: "os-sim", PeriodFrom: cloudFrom, PeriodTo: cloudTo, Resources: []OracleResource{
			oneResource(typeFloatingIP, "fip-vip", cloudDay(1), cloudTo, stateActive, floatingIPSizeOf()),
			oneResource(typeFloatingIP, "fip-spare", cloudDay(1), cloudTo, stateActive, floatingIPSizeOf()),
		},
	}, networkSchedule())
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server, tokenOf(t, server)
}

func TestFakeAPIListsTheRoutersAndPortsOfTheInstant(t *testing.T) {
	tests := []struct {
		name        string
		at          time.Time
		wantRouters []string
		wantPorts   []string
	}{
		{name: "before the router", at: cloudDay(1)},
		{
			name: "after the server's port was created", at: cloudDay(4),
			wantRouters: []string{"router-1"}, wantPorts: []string{"router-port-1", "port-1"},
		},
		{
			name: "a nanosecond before the port's delete", at: cloudDay(6).Add(-time.Nanosecond),
			wantRouters: []string{"router-1"}, wantPorts: []string{"router-port-1", "port-1"},
		},
		{
			name: "at the port's delete", at: cloudDay(6),
			wantRouters: []string{"router-1"}, wantPorts: []string{"router-port-1"},
		},
		{
			name: "after the server's port was deleted", at: cloudDay(7),
			wantRouters: []string{"router-1"}, wantPorts: []string{"router-port-1"},
		},
		{
			name: "a nanosecond before the router's delete", at: cloudDay(8).Add(time.Second - time.Nanosecond),
			wantRouters: []string{"router-1"},
		},
		{name: "at the router's delete", at: cloudDay(8).Add(time.Second)},
		{name: "after the router was deleted", at: cloudDay(9)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, token := networkServer(t, tt.at)

			for path, want := range map[string][]string{routersPath: tt.wantRouters, portsPath: tt.wantPorts} {
				status, body := askCloud(t, server, token, path)
				if status != http.StatusOK {
					t.Fatalf("GET %s = %d, want %d (body %q)", path, status, http.StatusOK, body)
				}
				member := map[string]string{routersPath: "routers", portsPath: "ports"}[path]
				if got := servedIDs(t, body, member); !slices.Equal(got, want) {
					t.Errorf("GET %s at %s served %v, want %v", path, instantText(tt.at), got, want)
				}
			}
		})
	}
}

func TestFakeAPIRefusesTheNetworkListingsWithoutAToken(t *testing.T) {
	server, token := networkServer(t, cloudDay(4))

	for _, path := range []string{routersPath, portsPath} {
		t.Run(path, func(t *testing.T) {
			if status, body := askCloud(t, server, "", path); status != http.StatusUnauthorized {
				t.Errorf("GET %s without a token = %d, want %d (body %q)",
					path, status, http.StatusUnauthorized, body)
			}
			if status, body := askCloud(t, server, token, path); status != http.StatusOK {
				t.Errorf("GET %s with the run's token = %d, want %d (body %q)",
					path, status, http.StatusOK, body)
			}
		})
	}
}

// TestFakeAPIListsTheRoutersTheMetricsFold holds the routers the fake neutron
// lists against the ones the metrics fold out of the same month, at the instant
// of every router create and delete and a nanosecond before it. Both describe
// one cloud, so a router that one of them states and the other does not is a
// world that contradicts itself.
func TestFakeAPIListsTheRoutersTheMetricsFold(t *testing.T) {
	month := syncMonth(t)

	var instants []time.Time
	for _, transition := range month.Schedule {
		if transition.EventType == routerCreateType || transition.EventType == routerDeleteType {
			instants = append(instants, transition.At.Add(-time.Nanosecond), transition.At)
		}
	}
	if len(instants) == 0 {
		t.Fatal("the month creates no router, want routers to compare")
	}

	for _, at := range instants {
		t.Run(at.Format(time.RFC3339Nano), func(t *testing.T) {
			api, err := NewCloudAPI(NewClock(at, 0, time.Now), month.Oracle, month.Schedule)
			if err != nil {
				t.Fatalf("NewCloudAPI() error = %v, want nil", err)
			}
			server := httptest.NewServer(api)
			t.Cleanup(server.Close)

			status, body := askCloud(t, server, tokenOf(t, server), routersPath)
			if status != http.StatusOK {
				t.Fatalf("GET %s = %d, want %d (body %q)", routersPath, status, http.StatusOK, body)
			}
			var want []string
			for _, held := range (&routerFold{schedule: month.Schedule}).at(at) {
				want = append(want, held.id)
			}
			if got := servedIDs(t, body, "routers"); !slices.Equal(got, want) {
				t.Errorf("GET %s at %s served %v, want the %v the fold holds",
					routersPath, at.Format(time.RFC3339Nano), got, want)
			}
		})
	}
}

func TestFakeAPIServesTheInterfaceOfARouterAsItsPort(t *testing.T) {
	server, token := networkServer(t, cloudDay(7))

	port := servedListing(t, server, token, portsPath, "ports")

	holdsMember(t, port, "device_owner", "network:router_interface")
	holdsMember(t, port, "device_id", "router-1")
	holdsMember(t, port, "network_id", "net-1")
	holdsMember(t, port, "project_id", cloudTenant)
}

func TestFakeAPIServesAPortAsItsLatestUpdateLeftIt(t *testing.T) {
	for _, tt := range []struct {
		name string
		at   time.Time
		want string
	}{
		{name: "between the create and the update", at: cloudDay(3).Add(30 * time.Second), want: "DOWN"},
		{name: "after the update", at: cloudDay(3).Add(2 * time.Minute), want: "ACTIVE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, token := networkServer(t, tt.at)
			status, body := askCloud(t, server, token, portsPath)
			if status != http.StatusOK {
				t.Fatalf("GET %s = %d, want %d (body %q)", portsPath, status, http.StatusOK, body)
			}
			served := false
			for _, port := range servedDocuments(t, body, "ports") {
				if port["id"] != "port-1" {
					continue
				}
				served = true
				if port["status"] != tt.want {
					t.Errorf("port-1 at %s is served %v, want %s", instantText(tt.at), port["status"], tt.want)
				}
			}
			if !served {
				t.Errorf("port-1 is not listed at %s, want it listed %s", instantText(tt.at), tt.want)
			}
		})
	}
}

func TestFakeAPIServesTheBindingAnAddressWasCreatedWith(t *testing.T) {
	server, token := networkServer(t, cloudDay(4))

	status, body := askCloud(t, server, token, "/network/v2.0/floatingips")
	if status != http.StatusOK {
		t.Fatalf("GET floatingips = %d, want %d (body %q)", status, http.StatusOK, body)
	}
	served := map[string]map[string]any{}
	for _, document := range servedDocuments(t, body, "floatingips") {
		served[document["id"].(string)] = document
	}

	holdsMember(t, served["fip-vip"], "port_id", "vip-port-1")
	holdsMember(t, served["fip-vip"], "fixed_ip_address", "10.250.0.5")
	holdsMember(t, served["fip-vip"], "router_id", "router-1")
	// No create of it is in the schedule, so it is associated with nothing.
	holdsMember(t, served["fip-spare"], "port_id", nil)
	holdsMember(t, served["fip-spare"], "router_id", nil)
}

// TestFakeAPIListsTheNetworkThroughTheRealAdapter reads the network of a
// generated month back through the adapter a sync uses. What it holds the
// listing to comes from the month rather than from a fixture: the addresses are
// the ones the oracle states live, and the instances behind a router are ones
// it states live too.
func TestFakeAPIListsTheNetworkThroughTheRealAdapter(t *testing.T) {
	month := syncMonth(t)
	at := month.Oracle.PeriodFrom.AddDate(0, 0, 20)
	resources := listNetwork(t, month, at)

	live := map[resourceKey]bool{}
	for _, resource := range month.Oracle.Resources {
		if _, ok := liveAt(resource, at, month.Oracle.PeriodTo); ok {
			live[resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}] = true
		}
	}

	var unbound, balancers, routersWithInstances, addresses int
	for _, res := range resources {
		switch res.Kind {
		case inventory.FloatingIP:
			addresses++
			if !live[resourceKey{resourceType: typeFloatingIP, resourceID: res.ResourceID}] {
				t.Errorf("the address %s is listed at %s, which the oracle states no address live under",
					res.ResourceID, instantText(at))
			}
			switch {
			case !res.Bound:
				unbound++
			case len(res.InstanceIDs) == 0 && res.UnmeasuredPorts == 1:
				// The address of a load balancer, on the VIP port octavia owns.
				balancers++
			default:
				t.Errorf("the address %s is listed bound to %+v, want only a load balancer's address bound",
					res.ResourceID, res)
			}
		case inventory.Router:
			if len(res.InstanceIDs) > 0 {
				routersWithInstances++
			}
			for _, id := range res.InstanceIDs {
				if !live[resourceKey{resourceType: typeInstance, resourceID: id}] {
					t.Errorf("the router %s is listed with the instance %s, which the oracle states "+
						"not live at %s", res.ResourceID, id, instantText(at))
				}
			}
		}
	}

	wantAddresses := 0
	for key := range live {
		if key.resourceType == typeFloatingIP {
			wantAddresses++
		}
	}
	if addresses != wantAddresses {
		t.Errorf("the listing holds %d addresses, want the %d the oracle states live", addresses, wantAddresses)
	}
	if unbound == 0 || balancers == 0 || routersWithInstances == 0 {
		t.Errorf("the listing at %s holds %d unbound addresses, %d load balancer addresses and %d routers "+
			"with instances, want each of them", instantText(at), unbound, balancers, routersWithInstances)
	}
}

// listNetwork serves a month at the instant at and lists its network through
// the real adapter.
func listNetwork(t *testing.T, month Month, at time.Time) []inventory.Resource {
	t.Helper()

	api, err := NewCloudAPI(NewClock(at, 0, time.Now), month.Oracle, month.Schedule)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	lister, ok := adapters.NewOpenStack(slog.New(slog.DiscardHandler)).(reconciliation.NetworkLister)
	if !ok {
		t.Fatal("the OpenStack adapter lists no network, want it to list neutron's")
	}
	resources, err := lister.ListNetwork(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("ListNetwork() error = %v, want nil", err)
	}
	return resources
}
