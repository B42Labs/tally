package simulator

import (
	"net/http"
	"time"
)

// The routers and ports the fake neutron lists, for a sync of a cloud whose
// entry sets observe_network. The oracle states neither: nothing of either is
// billed, so the month books no interval for them. They come from the schedule
// instead, out of the payloads neutron sent when it created and deleted them, so
// a listing names the routers and ports the notifications of the month left
// standing at the instant it is answered at.
//
// A router's interface is a port of its own in neutron, with the router as its
// device, and router.interface.create names it. A classic tenant's network
// pre-exists the month, so its router and its interface are never announced
// and never listed: the instances on it are behind no router.

// The device owner neutron gives the port that puts a router on a subnet.
const routerInterfaceOwner = "network:router_interface"

// networkIndex is the routers and ports of a month, each with the span it
// exists in, and the binding each floating IP was created with. It is built
// once, before the API serves anything, and only read afterwards.
type networkIndex struct {
	routers []timedDocument
	ports   []timedDocument
	// bindings holds the port, the fixed address and the router of every
	// floating IP the schedule created, keyed by its id. An address associated
	// with nothing holds three nils.
	bindings map[string]floatingIPBinding
}

// timedDocument is one router or port as neutron lists it, and the span
// [from, to) it is listed in. A zero to is one the month never deleted.
type timedDocument struct {
	id       string
	from, to time.Time
	document map[string]any
}

// liveAt reports whether the document is listed at the instant at.
func (d timedDocument) liveAt(at time.Time) bool {
	return !at.Before(d.from) && (d.to.IsZero() || at.Before(d.to))
}

// floatingIPBinding is what a floating IP is associated with, as the payload
// of its create states it.
type floatingIPBinding struct {
	portID, fixedAddress, routerID any
}

// newNetworkIndex reads the routers, the ports and the floating IP bindings
// out of a schedule. A port update replaces the document from its instant on,
// which is how a port is listed unbound before nova bound it to its host and
// bound after. A payload of another shape than the one this package renders is
// skipped rather than guessed at.
func newNetworkIndex(schedule Schedule) networkIndex {
	index := networkIndex{bindings: make(map[string]floatingIPBinding)}
	openRouters := make(map[string]int)
	openPorts := make(map[string]int)

	open := func(documents *[]timedDocument, opened map[string]int, id string, at time.Time,
		document map[string]any,
	) {
		closeDocument(*documents, opened, id, at)
		opened[id] = len(*documents)
		*documents = append(*documents, timedDocument{id: id, from: at, document: document})
	}

	for _, transition := range schedule {
		at := transition.At.UTC()
		switch transition.EventType {
		case routerCreateType:
			if router, ok := transition.Payload["router"].(map[string]any); ok {
				open(&index.routers, openRouters, transition.ResourceID, at, router)
			}
		case routerDeleteType:
			closeDocument(index.routers, openRouters, transition.ResourceID, at)
		case "port.create.end", "port.update.end":
			if port, ok := transition.Payload["port"].(map[string]any); ok {
				open(&index.ports, openPorts, transition.ResourceID, at, port)
			}
		case "port.delete.end":
			closeDocument(index.ports, openPorts, transition.ResourceID, at)
		case "router.interface.create":
			if iface, ok := transition.Payload["router_interface"].(map[string]any); ok {
				if portID, ok := iface["port_id"].(string); ok {
					open(&index.ports, openPorts, portID, at, routerInterfacePort(iface))
				}
			}
		case "router.interface.delete":
			if iface, ok := transition.Payload["router_interface"].(map[string]any); ok {
				if portID, ok := iface["port_id"].(string); ok {
					closeDocument(index.ports, openPorts, portID, at)
				}
			}
		case "floatingip.create.end":
			if address, ok := transition.Payload["floatingip"].(map[string]any); ok {
				index.bindings[transition.ResourceID] = floatingIPBinding{
					portID:       address["port_id"],
					fixedAddress: address["fixed_ip_address"],
					routerID:     address["router_id"],
				}
			}
		}
	}
	return index
}

// closeDocument ends the listed span of the open document of id at the
// instant at. An id with no open document is left alone.
func closeDocument(documents []timedDocument, opened map[string]int, id string, at time.Time) {
	position, ok := opened[id]
	if !ok {
		return
	}
	documents[position].to = at
	delete(opened, id)
}

// routerInterfacePort is the port neutron lists for a router's interface on a
// subnet: the router is its device, and its address is the subnet's gateway,
// which the notification does not name.
func routerInterfacePort(iface map[string]any) map[string]any {
	return map[string]any{
		"id":              iface["port_id"],
		"name":            "",
		"network_id":      iface["network_id"],
		"admin_state_up":  true,
		"status":          "ACTIVE",
		"device_owner":    routerInterfaceOwner,
		"device_id":       iface["id"],
		"fixed_ips":       []any{map[string]any{"subnet_id": iface["subnet_id"]}},
		"project_id":      iface["tenant_id"],
		"tenant_id":       iface["tenant_id"],
		"security_groups": []any{},
	}
}

// listedAt is the documents listed at the instant at, in the order the month
// created them.
func listedAt(documents []timedDocument, at time.Time) []map[string]any {
	listed := make([]map[string]any, 0, len(documents))
	for _, held := range documents {
		if held.liveAt(at) {
			listed = append(listed, held.document)
		}
	}
	return listed
}

// serveRouters answers neutron's router listing.
func (a *cloudAPI) serveRouters(w http.ResponseWriter, _ *http.Request) {
	writeListing(w, "routers", listedAt(a.network.routers, a.effective()))
}

// servePorts answers neutron's port listing.
func (a *cloudAPI) servePorts(w http.ResponseWriter, _ *http.Request) {
	writeListing(w, "ports", listedAt(a.network.ports, a.effective()))
}
