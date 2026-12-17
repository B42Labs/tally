package adapters_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
)

// The resources the recorded network listings hold, by the ids
// floatingips_network.json, routers.json and the two ports pages hold.
const (
	// boundAddress is on the port of webInstance.
	boundAddress = "e1a7c3b5-0d92-4f68-8a41-6b2c9d5e7f03"
	// unboundAddress is on no port.
	unboundAddress = "f28d5a91-6c04-4e73-b1f8-9a2d7c3e5b46"
	// balancerAddress is on the virtual address port of a load balancer.
	balancerAddress = "b45c9e17-2a68-4d03-91f7-6c8e0b3a5d92"
	// ownerlessAddress is on a port no device owns, the way a virtual address
	// that keepalived moves between instances is.
	ownerlessAddress = "c56da028-3b79-4e14-a2f8-7d9f1c4b6e03"
	// strayAddress is on a port the ports listing does not hold.
	strayAddress = "d67eb139-4c8a-4f25-b3a9-8eaf2d5c7f14"

	// appRouter has an interface on the network of webInstance and on the one
	// of dbInstance, beside a DHCP port and a distributed router port.
	appRouter = "a9c5e3b1-7f42-4d08-96b5-2e8c4a1d6f30"
	// balancerRouter has an interface on the network of the load balancer
	// and the ownerless port.
	balancerRouter = "c3e7a1d5-9b24-4f68-a0c2-4e6b8d0f2a14"
	// spareRouter has no interface.
	spareRouter = "d4f8b2e6-0c35-4a79-b1d3-5f7c9e1a3b25"

	webInstance = "1f4e7a2c-3b5d-4e6f-8a9b-0c1d2e3f4a5b"
	dbInstance  = "2a5f8b3d-4c6e-4f70-9bac-1d2e3f4a5b6c"
)

// recordedNetwork is what ListNetwork returns for the recorded listings: the
// floating IPs in the order neutron listed them, then the routers.
var recordedNetwork = []network.Resource{
	{
		Kind: network.FloatingIP, ResourceID: boundAddress, ProjectID: projectA, Name: "203.0.113.42",
		PortID: "4f2a8c60-1d75-4b39-a8e2-3c6b9d1f5a07", Bound: true, InstanceIDs: []string{webInstance},
	},
	{
		Kind: network.FloatingIP, ResourceID: unboundAddress, ProjectID: projectB, Name: "2001:db8:2a::7",
	},
	{
		Kind: network.FloatingIP, ResourceID: balancerAddress, ProjectID: projectB, Name: "203.0.113.24",
		PortID: "7c1e5b39-8d24-4a06-bf95-2d3c7a1e6b48", Bound: true, UnmeasuredPorts: 1,
	},
	{
		Kind: network.FloatingIP, ResourceID: ownerlessAddress, ProjectID: projectB, Name: "203.0.113.25",
		PortID: "5fa2de18-90ce-4d71-a4eb-81cd4fa06cd9", Bound: true, UnmeasuredPorts: 1,
	},
	{
		Kind: network.FloatingIP, ResourceID: strayAddress, ProjectID: projectA, Name: "203.0.113.26",
		PortID: "9a2c4e6f-8b1d-4f3a-a5c7-e9b1d3f5a7c9", Bound: true, UnmeasuredPorts: 1,
	},
	{
		Kind: network.Router, ResourceID: appRouter, ProjectID: projectA, Name: "app-router",
		Bound: true, InstanceIDs: []string{webInstance, dbInstance},
	},
	{
		Kind: network.Router, ResourceID: balancerRouter, ProjectID: projectB, Name: "lb-router",
		Bound: true, UnmeasuredPorts: 2,
	},
	{
		Kind: network.Router, ResourceID: spareRouter, ProjectID: projectB, Name: "spare-router",
	},
}

// serveNetwork registers the recorded network listings, the ports in two pages.
func (c *cloud) serveNetwork(t *testing.T) {
	t.Helper()

	c.serve(t, floatingIPsPath, "floatingips_network.json")
	c.serve(t, routersPath, "routers.json")
	c.serve(t, portsPath, "ports_page1.json", "ports_page2.json")
}

// networkLister is the adapter as the framework sees it once it asserted the
// optional part, which is the only way a sync reaches ListNetwork.
func networkLister(t *testing.T) reconciliation.NetworkLister {
	t.Helper()

	lister, ok := adapters.NewOpenStack(discardLogs).(reconciliation.NetworkLister)
	if !ok {
		t.Fatal("the OpenStack adapter lists no network, want it to list neutron's")
	}
	return lister
}

func TestOpenStackListsTheNetworkOfTheCloud(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveNetwork(t)
	writeCloudsYAML(t, cloud.URL)

	got, err := networkLister(t).ListNetwork(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("ListNetwork() error = %v, want nil", err)
	}

	// The load balancer's port and the ownerless one hold traffic nothing
	// measures, and so does the port the listing lacks. The DHCP port, the
	// distributed router port, the gateway, the floating IP's own port and the
	// HA port are neutron's and count nowhere.
	if !reflect.DeepEqual(got, recordedNetwork) {
		t.Errorf("ListNetwork() =\n%s\nwant\n%s", renderNetwork(got), renderNetwork(recordedNetwork))
	}
	if requests := cloud.requestsTo(portsPath); len(requests) != 2 {
		t.Errorf("the cloud answered %d requests for %s, want the 2 pages", len(requests), portsPath)
	}
	// The run that calls this has proven its scope already.
	if probes := cloud.scopeProbes(); len(probes) != 0 {
		t.Errorf("the cloud answered %d scope probes, want none", len(probes))
	}
}

func TestOpenStackListsTheNetworkOfAnEmptyCloud(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, floatingIPsPath, "floatingips_empty.json")
	cloud.serve(t, routersPath, "routers_empty.json")
	cloud.serve(t, portsPath, "ports_empty.json")
	writeCloudsYAML(t, cloud.URL)

	// An empty listing is an answer: the sync deletes the rows it stored.
	got, err := networkLister(t).ListNetwork(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("ListNetwork() error = %v, want nil", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("ListNetwork() = %#v, want an empty slice", got)
	}
}

func TestOpenStackReportsWhyItListedNoNetwork(t *testing.T) {
	tests := []struct {
		name  string
		cloud func(t *testing.T) string
		cfg   map[string]any
		want  string
	}{
		{
			name: "neutron fails the ports listing",
			cloud: func(t *testing.T) string {
				cloud := newCloud(t)
				cloud.serve(t, floatingIPsPath, "floatingips_network.json")
				cloud.serve(t, routersPath, "routers.json")
				cloud.serve(t, portsPath)
				return cloud.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: "listing the ports: ",
		},
		{
			name: "neutron fails the second page of the ports listing",
			cloud: func(t *testing.T) string {
				cloud := newCloud(t)
				cloud.serve(t, floatingIPsPath, "floatingips_network.json")
				cloud.serve(t, routersPath, "routers.json")
				cloud.serve(t, portsPath, "ports_page1.json")
				return cloud.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: "listing the ports: ",
		},
		{
			name: "neutron fails the routers listing",
			cloud: func(t *testing.T) string {
				cloud := newCloud(t)
				cloud.serve(t, floatingIPsPath, "floatingips_network.json")
				cloud.serve(t, routersPath)
				return cloud.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: "listing the routers: ",
		},
		{
			name: "neutron fails the floating IP listing",
			cloud: func(t *testing.T) string {
				cloud := newCloud(t)
				cloud.serve(t, floatingIPsPath)
				return cloud.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: "listing the floating IPs: ",
		},
		{
			name:  "the catalog publishes no network endpoint",
			cloud: func(t *testing.T) string { return newCloud(t, "network").URL },
			cfg:   map[string]any{"os_cloud": testCloud},
			want:  "building the network client: ",
		},
		{
			name: "keystone refuses the credentials",
			cloud: func(t *testing.T) string {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				}))
				t.Cleanup(server.Close)
				return server.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: fmt.Sprintf("authenticating against the cloud %q: ", testCloud),
		},
		{
			name:  "the config names no cloud",
			cloud: func(t *testing.T) string { return newCloud(t).URL },
			cfg:   map[string]any{},
			want:  "os_cloud must be set",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeCloudsYAML(t, tt.cloud(t))

			got, err := networkLister(t).ListNetwork(t.Context(), tt.cfg)

			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("ListNetwork() error = %v, want it prefixed %q", err, tt.want)
			}
			if got != nil {
				t.Errorf("ListNetwork() = %v, want no network beside the error", got)
			}
		})
	}
}

// renderNetwork spells a listing one resource per line, so a failure shows
// which resource differs.
func renderNetwork(resources []network.Resource) string {
	lines := make([]string, len(resources))
	for i, res := range resources {
		lines[i] = fmt.Sprintf("  %+v", res)
	}
	return strings.Join(lines, "\n")
}
