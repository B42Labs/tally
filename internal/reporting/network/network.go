// Package network reports, per cloud and project, which floating IPs and routers
// a project holds, which of them are idle, and how much its instances send per
// day. The reconciliation sync hands it what a cloud's network listing names,
// and Recorder is the one writer of the two tables that keep it. Report is the
// one reader that judges a resource, which the Reporting API and the gauges
// both read.
//
// Nothing a deployment reads measures the traffic of a floating IP or a router
// on OVN, so a resource is judged by the instances behind it: the one on the
// port of a floating IP, and every one with a port on a network a router is
// connected to. Their traffic between each other counts as use, so the report
// misses an idle resource rather than naming a used one.
//
// The report reads and does not act. Releasing an address or deleting a router
// stays with the project that owns it.
package network

// Platform is the platform the floating IPs and routers belong to. The
// OpenStack adapter is the one that lists a network.
const Platform = "openstack"

// Kind is what a network resource is.
type Kind string

const (
	// FloatingIP is a public address a project allocated.
	FloatingIP Kind = "floating_ip"
	// Router is a router a project created.
	Router Kind = "router"
)

// Resource is one floating IP or router as the network listing of its cloud
// names it.
type Resource struct {
	Kind       Kind
	ResourceID string
	// ProjectID is the project that owns the resource.
	ProjectID string
	// Name is the address of a floating IP and the name of a router.
	Name string
	// PortID is the port a floating IP is bound to, and empty for an unbound
	// floating IP and for every router.
	PortID string
	// Bound says that neutron names a port for a floating IP, or at least one
	// interface port for a router.
	Bound bool
	// InstanceIDs are the instances the traffic of the resource is judged by.
	InstanceIDs []string
	// UnmeasuredPorts counts the ports behind the resource that belong to no
	// instance, such as the virtual address of a load balancer, and whose
	// traffic nothing measures.
	UnmeasuredPorts int
}

// Finding is what the report says of a floating IP or router.
type Finding string

const (
	// Unbound is a resource that has not been bound for at least the minimum
	// number of days.
	Unbound Finding = "unbound"
	// Silent is a resource bound for at least the minimum number of days whose
	// instances reached the idle network threshold on none of the window's
	// days.
	Silent Finding = "silent"
	// Unmeasured is a resource that would be silent, but whose traffic is not
	// fully known.
	Unmeasured Finding = "unmeasured"
	// Used is every other resource, one bound for fewer than the minimum
	// number of days included.
	Used Finding = "used"
)
