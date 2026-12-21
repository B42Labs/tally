package simulator

import (
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"
)

// timestampLayout is how oslo writes a notification timestamp: no zone, six
// fractional digits. It is the first layout the collector tries, so a rendered
// notification carries the same timestamp form a recorded one does.
const timestampLayout = "2006-01-02 15:04:05.000000"

// The distances a payload reports between a resource's request and the instant
// it was ready. Nova and cinder both write a created_at that precedes the
// notification, and repeating that shape keeps a simulated payload from being
// the one payload where the two timestamps are equal.
const (
	instanceBoot    = 30 * time.Second
	volumeProvision = 8 * time.Second
)

// The constants glance and cinder repeat in every notification of the simulated
// cloud. They are the ones the recorded samples carry.
const (
	imageDiskFormat        = "qcow2"
	imageContainerFormat   = "bare"
	imageVisibility        = "private"
	imageMinDiskGB         = 5
	imageMinRAMMB          = 512
	imageVirtualSizeFactor = 5
	volumeReplication      = "disabled"
)

// stamp renders an instant the way a service writes it. It goes through UTC
// first, because the layout carries no zone and every reader of those digits,
// the collector included, takes them for UTC.
func stamp(t time.Time) string {
	return t.UTC().Format(timestampLayout)
}

// Render turns a transition into the message body an OpenStack service would
// publish for it.
//
// The body has two layers, and the inner one travels as a string rather than as
// a nested object. That is what oslo does, and reproducing it is the whole
// point: the collector decodes the body twice, so a simulator that nested the
// notification would produce something only the simulator could read.
func Render(t Transition) ([]byte, error) {
	// octavia publishes a null publisher, the way the recorded samples carry it.
	// Every other service names the instance the notification came from.
	var publisher any
	if t.PublisherID != "" {
		publisher = t.PublisherID
	}

	inner, err := json.Marshal(map[string]any{
		"message_id":   t.MessageID,
		"event_type":   t.EventType,
		"publisher_id": publisher,
		"priority":     "INFO",
		"timestamp":    stamp(t.At),
		// Services differ in which of the two they set. Setting both is what a
		// deployment running several releases side by side looks like on the bus.
		"_context_project_id": t.ProjectID,
		"_context_tenant_id":  t.ProjectID,
		"_context_user_id":    t.UserID,
		"payload":             t.Payload,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", t.EventType, err)
	}

	// The truncated twin of the refused-shapes switch (faults.go) cuts the inner
	// message and not the outer body, so the envelope stays a JSON document:
	// WriteStream carries every line as json.RawMessage, which cannot hold a
	// body that is not one. The collector's second decode, of oslo.message,
	// fails on the half that is left, and handle counts the delivery as
	// unparseable.
	if t.truncated {
		inner = inner[:len(inner)/2]
	}

	body, err := json.Marshal(map[string]string{
		"oslo.version": "2.0",
		"oslo.message": string(inner),
	})
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", t.EventType, err)
	}
	return body, nil
}

// schedulerPayload describes the placement decision a boot begins with. The
// scheduler reports the request it answered rather than a server, so the
// flavor arrives as the type that was asked for and the server-to-be as the
// properties it is going to have.
func schedulerPayload(p *project, inst *instance) map[string]any {
	// A server booted from a volume is scheduled without an image, because the
	// image was written to the volume before the request was made.
	imageID := inst.imageID
	if inst.bootVolume != nil {
		imageID = ""
	}

	return map[string]any{
		"request_spec": map[string]any{
			"image": map[string]any{"id": imageID},
			"instance_properties": map[string]any{
				"availability_zone": availabilityZone,
				"display_name":      inst.name,
				"ephemeral_gb":      inst.flavor.ephemeralGB,
				"memory_mb":         inst.flavor.memoryMB,
				"project_id":        p.id,
				"root_gb":           inst.flavor.rootGB,
				"user_id":           p.userID,
				"uuid":              inst.id,
				"vcpus":             inst.flavor.vcpus,
			},
			"instance_type": map[string]any{
				"ephemeral_gb": inst.flavor.ephemeralGB,
				"flavorid":     inst.flavor.flavorID,
				"id":           inst.flavor.typeID,
				"memory_mb":    inst.flavor.memoryMB,
				"name":         inst.flavor.name,
				"root_gb":      inst.flavor.rootGB,
				"vcpus":        inst.flavor.vcpus,
			},
			"num_instances": 1,
		},
	}
}

// instanceCreatePayload describes a server nova has just booted. It is the
// widest of the compute payloads: it names the flavor three times over and the
// image the server was booted from, none of which the later notifications
// repeat in full.
func instanceCreatePayload(p *project, inst *instance, cloud string) map[string]any {
	return map[string]any{
		"instance_id":        inst.id,
		"tenant_id":          p.id,
		"user_id":            p.userID,
		"display_name":       inst.name,
		"state":              "active",
		"state_description":  "",
		"vcpus":              inst.flavor.vcpus,
		"memory_mb":          inst.flavor.memoryMB,
		"root_gb":            inst.flavor.rootGB,
		"ephemeral_gb":       inst.flavor.ephemeralGB,
		"disk_gb":            inst.flavor.rootGB + inst.flavor.ephemeralGB,
		"instance_type":      inst.flavor.name,
		"instance_type_id":   inst.flavor.typeID,
		"instance_flavor_id": inst.flavor.flavorID,
		"host":               inst.host,
		"availability_zone":  availabilityZone,
		"image_ref_url":      imageRefURL(inst, cloud),
		"created_at":         stamp(inst.createdAt.Add(-instanceBoot)),
		"launched_at":        stamp(inst.createdAt),
	}
}

// imageRefURL is the glance URL nova renders the image of a server as. A server
// booted from a volume names no image, because the image was written to the
// volume before the server existed.
func imageRefURL(inst *instance, cloud string) string {
	imageID := bootImageOf(inst)
	if imageID == "" {
		return ""
	}
	return fmt.Sprintf("http://glance.%s.example:9292/images/%s", cloud, imageID)
}

// instanceCreateStartPayload describes the server nova is about to boot. It
// carries the members of the create it precedes: the server is still building
// and has not been launched, and everything else about it is already decided.
func instanceCreateStartPayload(p *project, inst *instance, cloud string) map[string]any {
	payload := instanceCreatePayload(p, inst, cloud)
	payload["state"] = "building"
	payload["launched_at"] = nil
	return payload
}

// instanceDeletePayload describes a destroyed server. It reports no
// state_description, which is the one member the other compute payloads carry
// and this one does not.
func instanceDeletePayload(p *project, inst *instance, at time.Time) map[string]any {
	return map[string]any{
		"instance_id":   inst.id,
		"tenant_id":     p.id,
		"user_id":       p.userID,
		"display_name":  inst.name,
		"state":         "deleted",
		"vcpus":         inst.flavor.vcpus,
		"memory_mb":     inst.flavor.memoryMB,
		"root_gb":       inst.flavor.rootGB,
		"ephemeral_gb":  inst.flavor.ephemeralGB,
		"instance_type": inst.flavor.name,
		"host":          inst.host,
		"created_at":    stamp(inst.createdAt.Add(-instanceBoot)),
		"deleted_at":    stamp(at),
		"terminated_at": stamp(at),
	}
}

// instanceResizePayload describes a server in a resize. Every notification of
// a resize carries the same members, with the flavor the instance holds when it
// is rendered: the old one for resize.start and resize.end, the new one from
// finish_resize.start on, and the old one again on a revert's .end. A resize
// keeps the image, which every notification names.
func instanceResizePayload(p *project, inst *instance, state, cloud string) map[string]any {
	return map[string]any{
		"instance_id":       inst.id,
		"tenant_id":         p.id,
		"user_id":           p.userID,
		"display_name":      inst.name,
		"state":             state,
		"state_description": "",
		"vcpus":             inst.flavor.vcpus,
		"memory_mb":         inst.flavor.memoryMB,
		"root_gb":           inst.flavor.rootGB,
		"ephemeral_gb":      inst.flavor.ephemeralGB,
		"instance_type":     inst.flavor.name,
		"instance_type_id":  inst.flavor.typeID,
		"host":              inst.host,
		"availability_zone": availabilityZone,
		"image_ref_url":     imageRefURL(inst, cloud),
		"created_at":        stamp(inst.createdAt.Add(-instanceBoot)),
		"launched_at":       stamp(inst.createdAt),
	}
}

// instancePowerPayload describes a server that was powered off or on. A power
// state change costs nova the shortest payload of them all: no disk, no zone,
// and no timestamps, because none of them changed.
func instancePowerPayload(p *project, inst *instance, state string) map[string]any {
	return map[string]any{
		"instance_id":       inst.id,
		"tenant_id":         p.id,
		"user_id":           p.userID,
		"display_name":      inst.name,
		"state":             state,
		"state_description": "",
		"vcpus":             inst.flavor.vcpus,
		"memory_mb":         inst.flavor.memoryMB,
		"instance_type":     inst.flavor.name,
		"host":              inst.host,
	}
}

// instanceUpdatePayload describes a server whose state or task changed. Nova
// sends one on every step of a boot and once more when a delete begins, and it
// is the payload that carries the audit window: what the server did between
// from and to, which for an update is the day so far.
//
// The task states are typed as any because nova reports a null for a server
// that is not working on anything, and the old state is the state itself,
// because an update reports the task a server took up and not a state it left.
func instanceUpdatePayload(p *project, inst *instance, state string, oldTask, newTask any,
	from, to time.Time,
) map[string]any {
	payload := instancePowerPayload(p, inst, state)
	payload["audit_period_beginning"] = stamp(from)
	payload["audit_period_ending"] = stamp(to)
	payload["bandwidth"] = map[string]any{}
	payload["new_task_state"] = newTask
	payload["old_state"] = state
	payload["old_task_state"] = oldTask
	return payload
}

// instanceShelvePayload describes a server that was shelved or brought back. It
// reports the disk a power change leaves out, since a shelved server keeps its
// image on disk while it holds no memory.
func instanceShelvePayload(p *project, inst *instance, state string) map[string]any {
	return map[string]any{
		"instance_id":       inst.id,
		"tenant_id":         p.id,
		"user_id":           p.userID,
		"display_name":      inst.name,
		"state":             state,
		"state_description": "",
		"vcpus":             inst.flavor.vcpus,
		"memory_mb":         inst.flavor.memoryMB,
		"root_gb":           inst.flavor.rootGB,
		"ephemeral_gb":      inst.flavor.ephemeralGB,
		"instance_type":     inst.flavor.name,
		"host":              inst.host,
	}
}

// instanceExistsPayload describes a server nova audits. base is the members of
// the create, which is what nova repeats in an existence audit, and it is
// cloned so that the caller's map stays what it was. The audit reports the
// window it covers, the traffic over it, and the image the server runs, and
// the simulated cloud meters none of the three.
func instanceExistsPayload(base map[string]any, from, to time.Time) map[string]any {
	payload := maps.Clone(base)
	payload["audit_period_beginning"] = stamp(from)
	payload["audit_period_ending"] = stamp(to)
	payload["bandwidth"] = map[string]any{}
	payload["image_meta"] = map[string]any{}
	return payload
}

// keypairPayload describes the keypair a shoot's workers are reachable under.
// Nova reports no id for one: a keypair is addressed by the name it was
// imported under, inside the user that holds it.
func keypairPayload(p *project, name string) map[string]any {
	return map[string]any{
		"key_name":  name,
		"tenant_id": p.id,
		"user_id":   p.userID,
	}
}

// floatingIPCreatePayload describes an allocated address. Neutron nests the
// resource one level down, and it reports both the older tenant_id and the
// newer project_id, which is why the mapping reads the address through a path
// instead of a member name.
func floatingIPCreatePayload(p *project, fip *floatingIP, networkID string) map[string]any {
	// An address is allocated before it is associated with a port, so it points
	// at nothing yet and is down. The VIP port of a load balancer is the
	// exception: that address is associated the moment it is created.
	var fixedAddress, portID, routerID any
	status := "DOWN"
	if fip.portID != "" {
		fixedAddress, portID, routerID = fip.fixedAddress, fip.portID, fip.routerID
		status = "ACTIVE"
	}

	return map[string]any{
		"floatingip": map[string]any{
			"id":                  fip.id,
			"tenant_id":           p.id,
			"project_id":          p.id,
			"floating_ip_address": fip.address,
			"floating_network_id": networkID,
			"fixed_ip_address":    fixedAddress,
			"port_id":             portID,
			"router_id":           routerID,
			"status":              status,
			"description":         "",
		},
	}
}

// floatingIPDeletePayload describes a released address. Neutron names the id
// and nothing else, so the project the address was billed to comes from the
// request context.
func floatingIPDeletePayload(fip *floatingIP) map[string]any {
	return map[string]any{"floatingip_id": fip.id}
}

// portRequestPayload describes the port neutron was asked for. The request
// names the network and the device the port is for and nothing neutron decides
// itself, so it carries neither an id nor an address yet.
func portRequestPayload(p *project, port *port) map[string]any {
	return map[string]any{
		"port": map[string]any{
			"admin_state_up": true,
			"device_id":      port.deviceID,
			"device_owner":   port.deviceOwner,
			"name":           "",
			"network_id":     port.networkID,
			"project_id":     p.id,
			"tenant_id":      p.id,
		},
	}
}

// portPayload describes a port neutron has created. A port is unbound while it
// belongs to no host: it names no host, its interface type is unknown, and it
// is down until the compute the server runs on binds it, which is what bound
// tells the two halves of a port's life apart.
func portPayload(p *project, port *port, bound bool) map[string]any {
	host, vifType, status := "", "unbound", "DOWN"
	if bound {
		host, vifType, status = port.host, "ovs", "ACTIVE"
	}
	// The group is a slice even when the network has none, because a null is
	// not a list of groups.
	securityGroups := []any{}
	if port.securityGroupID != "" {
		securityGroups = append(securityGroups, port.securityGroupID)
	}

	return map[string]any{
		"port": map[string]any{
			"admin_state_up":   true,
			"binding:host_id":  host,
			"binding:vif_type": vifType,
			"device_id":        port.deviceID,
			"device_owner":     port.deviceOwner,
			"fixed_ips": []any{map[string]any{
				"ip_address": port.address,
				"subnet_id":  port.subnetID,
			}},
			"id":              port.id,
			"mac_address":     port.macAddress,
			"name":            "",
			"network_id":      port.networkID,
			"project_id":      p.id,
			"security_groups": securityGroups,
			"status":          status,
			"tenant_id":       p.id,
		},
	}
}

// portBindingPayload describes the binding a compute asks for. It names the
// host the port is to be bound to and the device behind it, since those are
// the members the request changes.
func portBindingPayload(port *port) map[string]any {
	return map[string]any{
		"port": map[string]any{
			"binding:host_id": port.host,
			"device_id":       port.deviceID,
			"device_owner":    port.deviceOwner,
		},
	}
}

// neutronDeletePayload describes a removed neutron resource. Neutron names the
// kind and the id and nothing else, the way it announces a released address,
// so the project the resource belonged to comes from the request context.
func neutronDeletePayload(kind, id string) map[string]any {
	return map[string]any{kind + "_id": id}
}

// networkRequestPayload describes the network neutron was asked for. The
// request carries the name and the state the network is to come up in, because
// everything else about one is neutron's own.
func networkRequestPayload(net *network) map[string]any {
	return map[string]any{
		"network": map[string]any{
			"admin_state_up": true,
			"name":           net.name,
		},
	}
}

// networkPayload describes a network neutron has created. It is a tenant
// network: it is external to nobody, it is shared with nobody, and its MTU is
// what an overlay leaves of the underlay's after its encapsulation.
func networkPayload(p *project, net *network) map[string]any {
	return map[string]any{
		"network": map[string]any{
			"admin_state_up":  true,
			"description":     "",
			"id":              net.id,
			"mtu":             1450,
			"name":            net.name,
			"project_id":      p.id,
			"router:external": false,
			"shared":          false,
			"status":          "ACTIVE",
			"subnets":         []any{net.subnetID},
			"tenant_id":       p.id,
		},
	}
}

// subnetRequestPayload describes the subnet neutron was asked for: the range it
// covers and the network it belongs to.
func subnetRequestPayload(net *network) map[string]any {
	return map[string]any{
		"subnet": map[string]any{
			"cidr":       net.cidr,
			"ip_version": 4,
			"name":       net.name,
			"network_id": net.id,
		},
	}
}

// subnetPayload describes a subnet neutron has created. The gateway is the
// first address of the range and the pool the ports are served from starts at
// the tenth, which leaves the addresses in between to the deployment.
func subnetPayload(p *project, net *network) map[string]any {
	prefix := net.prefix()
	return map[string]any{
		"subnet": map[string]any{
			"allocation_pools": []any{map[string]any{
				"start": prefix + ".10",
				"end":   prefix + ".254",
			}},
			"cidr":            net.cidr,
			"dns_nameservers": []any{},
			"enable_dhcp":     true,
			"gateway_ip":      prefix + ".1",
			"id":              net.subnetID,
			"ip_version":      4,
			"name":            net.name,
			"network_id":      net.id,
			"project_id":      p.id,
			"tenant_id":       p.id,
		},
	}
}

// routerRequestPayload describes the router neutron was asked for. The gateway
// names the external network the tenant leaves through, which is the network
// the month's floating addresses come from.
func routerRequestPayload(net *network, externalNetworkID string) map[string]any {
	return map[string]any{
		"router": map[string]any{
			"admin_state_up": true,
			"external_gateway_info": map[string]any{
				"network_id": externalNetworkID,
			},
			"name": net.name,
		},
	}
}

// routerPayload describes a router neutron has created. Source NAT is on, the
// way it is on a router a tenant reaches the outside through.
func routerPayload(p *project, net *network, externalNetworkID string) map[string]any {
	return map[string]any{
		"router": map[string]any{
			"admin_state_up": true,
			"external_gateway_info": map[string]any{
				"enable_snat": true,
				"network_id":  externalNetworkID,
			},
			"id":         net.routerID,
			"name":       net.name,
			"project_id": p.id,
			"status":     "ACTIVE",
			"tenant_id":  p.id,
		},
	}
}

// routerInterfacePayload describes the interface that puts a router on a
// subnet. The router is the resource the notification is about, so it is
// reported under id, and the subnet arrives twice: as the one this interface
// covers, and in the list a router with several of them carries.
func routerInterfacePayload(p *project, net *network, routerPortID string) map[string]any {
	return map[string]any{
		"router_interface": map[string]any{
			"id":         net.routerID,
			"network_id": net.id,
			"port_id":    routerPortID,
			"subnet_id":  net.subnetID,
			"subnet_ids": []any{net.subnetID},
			"tenant_id":  p.id,
		},
	}
}

// securityGroupDescription is what a shoot's group says it is for. Gardener
// writes one, and the group and its rules repeat it.
func securityGroupDescription(s *shoot) string {
	return "Security group for the shoot " + s.technicalID
}

// securityGroupRequestPayload describes the security group neutron was asked
// for: the name Gardener gives it and what it is for.
func securityGroupRequestPayload(s *shoot) map[string]any {
	return map[string]any{
		"security_group": map[string]any{
			"description": securityGroupDescription(s),
			"name":        s.technicalID,
		},
	}
}

// securityGroupPayload describes a security group neutron has created. It holds
// no rule yet: a group is created empty and its rules are added to it
// afterwards, one notification each.
func securityGroupPayload(p *project, s *shoot) map[string]any {
	return map[string]any{
		"security_group": map[string]any{
			"description":          securityGroupDescription(s),
			"id":                   s.securityGroupID,
			"name":                 s.technicalID,
			"project_id":           p.id,
			"security_group_rules": []any{},
			"tenant_id":            p.id,
		},
	}
}

// securityGroupRulePayload describes one rule of a shoot's group. Rule 0 lets
// SSH in from anywhere and rule 1 lets the members of the group reach each
// other on every protocol, which is the pair Gardener opens a worker pool with.
//
// What a rule does not narrow is null: the second names neither a port range
// nor a protocol, and the first names no remote group. An empty id is the
// request neutron was handed, which carries no id because neutron hands that
// one out with the rule it created.
func securityGroupRulePayload(p *project, s *shoot, index int, id string) map[string]any {
	description := "SSH onto the workers"
	var portRangeMax, portRangeMin, protocol, remoteGroupID, remoteIPPrefix any = 22, 22, "tcp", nil, "0.0.0.0/0"
	if index == 1 {
		description = "Every protocol between the members of the group"
		portRangeMax, portRangeMin, protocol, remoteGroupID, remoteIPPrefix = nil, nil, nil, s.securityGroupID, nil
	}

	rule := map[string]any{
		"description":       description,
		"direction":         "ingress",
		"ethertype":         "IPv4",
		"port_range_max":    portRangeMax,
		"port_range_min":    portRangeMin,
		"project_id":        p.id,
		"protocol":          protocol,
		"remote_group_id":   remoteGroupID,
		"remote_ip_prefix":  remoteIPPrefix,
		"security_group_id": s.securityGroupID,
		"tenant_id":         p.id,
	}
	if id != "" {
		rule["id"] = id
	}
	return map[string]any{"security_group_rule": rule}
}

// imageCreatePayload describes an image glance has accepted but has no bits
// for. Both size members are null, which is what makes this the one
// notification the simulator emits that the mapping skips.
func imageCreatePayload(p *project, img *image) map[string]any {
	return map[string]any{
		"id":               img.id,
		"owner":            p.id,
		"name":             img.name,
		"status":           "queued",
		"size":             nil,
		"virtual_size":     nil,
		"disk_format":      imageDiskFormat,
		"container_format": imageContainerFormat,
		"visibility":       imageVisibility,
		"protected":        false,
		"created_at":       stamp(img.createdAt),
		"updated_at":       stamp(img.createdAt),
	}
}

// imageUploadPayload describes an image that now has content. It is the
// notification the image is billed from, because it is the first one to report
// a size. Glance puts the properties an operator set under properties, and the
// release of the image is two of them.
func imageUploadPayload(p *project, img *image, at time.Time) map[string]any {
	of := imageReleases[img.name]
	return map[string]any{
		"id":               img.id,
		"owner":            p.id,
		"name":             img.name,
		"status":           "active",
		"size":             img.size,
		"virtual_size":     img.size * imageVirtualSizeFactor,
		"disk_format":      imageDiskFormat,
		"container_format": imageContainerFormat,
		"checksum":         strings.ReplaceAll(img.id, "-", ""),
		"min_disk":         imageMinDiskGB,
		"min_ram":          imageMinRAMMB,
		"visibility":       imageVisibility,
		"protected":        false,
		"created_at":       stamp(img.createdAt),
		"updated_at":       stamp(at),
		"properties":       map[string]any{"os_distro": of.distro, "os_version": of.version},
	}
}

// imagePreparePayload describes an image glance is receiving the bits of. It
// carries the members of the finished image with the three that only exist once
// the content is there left empty: the size on disk, the size the disk grows
// to, and the checksum over what arrived.
func imagePreparePayload(p *project, img *image) map[string]any {
	payload := imageUploadPayload(p, img, img.createdAt)
	payload["status"] = "saving"
	payload["size"] = nil
	payload["virtual_size"] = nil
	payload["checksum"] = nil
	return payload
}

// imageDeletePayload describes a removed image. Glance still reports the size
// it had, which is what lets the projection close the record with the size it
// was billed at.
func imageDeletePayload(p *project, img *image, at time.Time) map[string]any {
	return map[string]any{
		"id":               img.id,
		"owner":            p.id,
		"name":             img.name,
		"status":           "deleted",
		"size":             img.size,
		"disk_format":      imageDiskFormat,
		"container_format": imageContainerFormat,
		"deleted":          true,
		"deleted_at":       stamp(at),
	}
}

// volumeCreatePayload describes a volume cinder has provisioned. It is
// available at this point: an attach follows for most of them, and cinder
// reports that one under a type the collector does not map.
func volumeCreatePayload(p *project, vol *volume) map[string]any {
	return map[string]any{
		"volume_id":          vol.id,
		"tenant_id":          p.id,
		"user_id":            p.userID,
		"display_name":       vol.name,
		"status":             "available",
		"size":               vol.sizeGB,
		"volume_type":        vol.volumeType,
		"availability_zone":  availabilityZone,
		"host":               volumeHost,
		"replication_status": volumeReplication,
		"created_at":         stamp(vol.createdAt.Add(-volumeProvision)),
		"launched_at":        stamp(vol.createdAt),
	}
}

// volumeCreateStartPayload describes a volume cinder has accepted and is
// building. It carries the members of the finished volume with two of them
// changed: the status is the one a volume has while it is provisioned, and
// there is no launched_at, because the volume has not been handed out yet.
func volumeCreateStartPayload(p *project, vol *volume) map[string]any {
	payload := volumeCreatePayload(p, vol)
	payload["status"] = "creating"
	payload["launched_at"] = nil
	return payload
}

// volumeDeletePayload describes a removed volume, with the size and type it
// carried when it went.
func volumeDeletePayload(p *project, vol *volume, at time.Time) map[string]any {
	return map[string]any{
		"volume_id":    vol.id,
		"tenant_id":    p.id,
		"user_id":      p.userID,
		"display_name": vol.name,
		"status":       "deleted",
		"size":         vol.sizeGB,
		"volume_type":  vol.volumeType,
		"host":         volumeHost,
		"created_at":   stamp(vol.createdAt.Add(-volumeProvision)),
		"deleted_at":   stamp(at),
	}
}

// volumeStatePayload describes a volume whose size, type, or owner changed.
// Cinder reports the same members for all three, each already carrying the new
// value, which is why one builder serves a resize, a retype, and an accepted
// transfer alike. The status is the one the world holds: a volume a server
// holds is in use, and a volume attached to nothing is available. The members
// themselves come from volumeStatusPayload, which the steps around a volume
// render their own statuses through.
func volumeStatePayload(p *project, vol *volume) map[string]any {
	status := "available"
	if vol.attached {
		status = "in-use"
	}
	return volumeStatusPayload(p, vol, status)
}

// volumeStatusPayload describes a volume in the status the caller names. Cinder
// reports the same members whatever the volume is doing, and the status is what
// tells a creating volume from an attaching, a deleting, or an available one.
func volumeStatusPayload(p *project, vol *volume, status string) map[string]any {
	return map[string]any{
		"volume_id":    vol.id,
		"tenant_id":    p.id,
		"user_id":      p.userID,
		"display_name": vol.name,
		"status":       status,
		"size":         vol.sizeGB,
		"volume_type":  vol.volumeType,
		"host":         volumeHost,
		"created_at":   stamp(vol.createdAt.Add(-volumeProvision)),
	}
}

// snapshotPayload describes a volume snapshot the way cinder's
// _usage_from_snapshot does. Cinder renders deleted and metadata as strings, and
// a false or an empty value as the empty string: deleted is "True" once the
// snapshot is gone, and a snapshot of this world carries no metadata.
func snapshotPayload(p *project, s *snapshot, status string) map[string]any {
	deleted := ""
	if status == "deleted" {
		deleted = "True"
	}
	return map[string]any{
		"tenant_id":         p.id,
		"user_id":           p.userID,
		"availability_zone": availabilityZone,
		"volume_id":         s.volumeID,
		"volume_size":       s.sizeGB,
		"snapshot_id":       s.id,
		"display_name":      s.name,
		"created_at":        stamp(s.createdAt),
		"status":            status,
		"deleted":           deleted,
		"metadata":          "",
	}
}

// backupPayload describes a volume backup the way cinder's _usage_from_backup
// does. Its size is the volume's whether the backup is full or incremental, and
// parent_id names the backup an incremental one builds on. The backups of this
// world go to a ceph backup service and none of them failed or was taken from a
// snapshot.
func backupPayload(p *project, b *backup, status string) map[string]any {
	var parentID any
	if b.parentID != "" {
		parentID = b.parentID
	}
	return map[string]any{
		"tenant_id":             p.id,
		"user_id":               p.userID,
		"availability_zone":     availabilityZone,
		"backup_id":             b.id,
		"host":                  backupHost,
		"display_name":          b.name,
		"created_at":            stamp(b.createdAt),
		"status":                status,
		"volume_id":             b.volumeID,
		"size":                  b.sizeGB,
		"service_metadata":      nil,
		"service":               backupService,
		"fail_reason":           nil,
		"parent_id":             parentID,
		"num_dependent_backups": 0,
		"snapshot_id":           nil,
	}
}

// sharePayload describes a file share the way manila's _usage_from_share does.
// The shares of this world are taken from no snapshot, belong to no share
// group, carry no description and are not public. status is the status of the
// share instance as manila read it before the operation the notification is
// about.
func sharePayload(p *project, s *share, status string) map[string]any {
	return map[string]any{
		"share_id":          s.id,
		"user_id":           p.userID,
		"project_id":        p.id,
		"snapshot_id":       nil,
		"share_group_id":    nil,
		"size":              s.sizeGB,
		"name":              s.name,
		"description":       nil,
		"proto":             shareProto,
		"is_public":         false,
		"availability_zone": availabilityZone,
		"host":              shareHost,
		"status":            status,
		"share_type_id":     shareTypeIDs[s.shareType],
		"share_type":        s.shareType,
	}
}

// attachmentOf is the record cinder writes when a volume is connected to a
// server: which server holds it, on which compute, since when, and under which
// device name. A server's root volume is its first disk and every other volume
// its second, which is what the two mountpoints stand for.
//
// The server may be nil, and the attachment then names neither an instance nor
// a host: both members are null, the way cinder writes an attachment whose
// server it does not know.
func attachmentOf(id string, vol *volume, inst *instance, t time.Time) map[string]any {
	var instanceID, host any
	mountpoint := "/dev/vdb"
	if inst != nil {
		instanceID, host = inst.id, inst.host
		if inst.bootVolume == vol {
			mountpoint = "/dev/vda"
		}
	}
	return map[string]any{
		"attach_mode":   "rw",
		"attach_status": "attached",
		"attach_time":   stamp(t),
		"attached_host": host,
		"id":            id,
		"instance_uuid": instanceID,
		"mountpoint":    mountpoint,
		"volume_id":     vol.id,
	}
}

// volumeAttachmentPayload describes a volume in the middle of an attach or a
// detach. Cinder repeats the members of the volume and adds what it is
// connected to, always as an array: it holds the one attachment of the server
// behind the volume, and it is empty while the volume is connected to nothing.
func volumeAttachmentPayload(p *project, vol *volume, status string,
	attachment map[string]any,
) map[string]any {
	payload := volumeStatusPayload(p, vol, status)
	payload["volume_attachment"] = []any{}
	if attachment != nil {
		payload["volume_attachment"] = []any{attachment}
	}
	return payload
}

// loadBalancerPayload describes one octavia load balancer the way octavia's
// worker publishes it, on a create, an update and a delete alike. The
// dictionary names none of the balancer's collections, so the listeners and the
// pools the balancer holds are in none of the three. They reach Tally through
// the fake API a sync reads.
func loadBalancerPayload(p *project, s *shoot, lb *loadBalancer) map[string]any {
	return map[string]any{
		"admin_state_up":    true,
		"description":       "",
		"loadbalancer_id":   lb.id,
		"name":              lb.name,
		"project_id":        p.id,
		"vip_address":       lb.vipAddress,
		"vip_network_id":    s.networkID,
		"vip_port_id":       lb.vipPortID,
		"vip_qos_policy_id": nil,
		"vip_subnet_id":     s.subnetID,
		"vip_sg_ids":        []any{},
		"additional_vips":   []any{},
	}
}

// identityPayload describes a project or a user keystone has created. Keystone
// names the resource it created and nothing else, so who created it comes from
// the request context.
func identityPayload(id string) map[string]any {
	return map[string]any{"resource_info": id}
}

// cadfLayout is how a CADF record writes an instant: six fractional digits and
// the zone written out, which is the one timestamp form of this file that
// carries an offset rather than none.
const cadfLayout = "2006-01-02T15:04:05.000000-07:00"

// The members every CADF record of the simulated cloud repeats.
const (
	cadfTypeURI = "http://schemas.dmtf.org/cloud/audit/1.0/event"
	// cadfInitiatorAddress is where the requests come from. It is an address of
	// the RFC 5737 documentation range, the way the floating addresses are.
	cadfInitiatorAddress = "198.51.100.200"
	cadfUserType         = "service/security/account/user"
	cadfObserverType     = "service/security"
)

// cadfTime renders an instant the way a CADF record carries it. The record is
// written in UTC, so the offset it reports is the zero one.
func cadfTime(t time.Time) string {
	return t.UTC().Format(cadfLayout)
}

// authenticatePayload describes one keystone authentication. The user is both
// who asks and what the record is about, because a token is issued for the user
// itself.
//
// The record's id is the one the transition reports as its resource, so the
// record and the resource behind it are one thing.
func authenticatePayload(p *project, recordID string, t time.Time) map[string]any {
	return map[string]any{
		"action":    "authenticate",
		"eventTime": cadfTime(t),
		"eventType": "activity",
		"id":        recordID,
		"initiator": map[string]any{
			"host":       map[string]any{"address": cadfInitiatorAddress},
			"id":         p.userID,
			"project_id": p.id,
			"typeURI":    cadfUserType,
		},
		"observer": map[string]any{
			"id":      "keystone-01",
			"typeURI": cadfObserverType,
		},
		"outcome": "success",
		"target": map[string]any{
			"id":      p.userID,
			"typeURI": cadfUserType,
		},
		"typeURI": cadfTypeURI,
	}
}

// auditPayload describes one call against barbican's API as its audit
// middleware records it. Both records of a call carry the same target and the
// same action, and they differ in what they say about the call itself: the
// request is pending and has no status yet, and the response carries the HTTP
// status under reason. A code of zero is therefore the request, and it reports
// no reason at all.
//
// The method the call was made with is no member of the record. It is what the
// caller reads the action off, which is what CADF names the operation under.
func auditPayload(p *project, cloud, recordID, action, outcome, path, targetType, targetID string,
	code int, t time.Time,
) map[string]any {
	payload := map[string]any{
		"action":    action,
		"eventTime": cadfTime(t),
		"eventType": "activity",
		"id":        recordID,
		"initiator": map[string]any{
			"host":       map[string]any{"address": cadfInitiatorAddress},
			"id":         p.userID,
			"project_id": p.id,
			"typeURI":    cadfUserType,
		},
		"observer": map[string]any{
			"id":      "barbican-01",
			"typeURI": cadfObserverType,
		},
		"outcome":     outcome,
		"requestPath": path,
		"target": map[string]any{
			"addresses": []any{map[string]any{
				"url": fmt.Sprintf("https://barbican.%s.example:%d%s", cloud, barbicanPort, path),
			}},
			"id":      targetID,
			"typeURI": targetType,
		},
		"typeURI": cadfTypeURI,
	}
	if code > 0 {
		payload["reason"] = map[string]any{
			"reasonCode": strconv.Itoa(code),
			"reasonType": "HTTP",
		}
	}
	return payload
}

// zonePayload describes the designate zone a Gardener project's records live
// in. The zone is a primary one: designate holds the data itself rather than
// pulling it from a master elsewhere, and the serial it starts at is the
// instant the zone was created.
func zonePayload(p *project, gp *gardenerProject, t time.Time) map[string]any {
	return map[string]any{
		"action":     "CREATE",
		"created_at": stamp(t),
		// The zone name carries a trailing dot and a mail address does not.
		"email":      "hostmaster@" + strings.TrimSuffix(gp.zoneName, "."),
		"id":         gp.zoneID,
		"name":       gp.zoneName,
		"project_id": p.id,
		"serial":     t.Unix(),
		"status":     "ACTIVE",
		"ttl":        3600,
		"type":       "PRIMARY",
		"version":    1,
	}
}

// recordSetPayload describes one record set of a zone. Designate reports the
// action the set is in the middle of together with the status it reaches with
// it, so a delete carries the set one last time rather than its id alone.
func recordSetPayload(p *project, gp *gardenerProject, rs *recordSet,
	action string, t time.Time,
) map[string]any {
	status := "ACTIVE"
	if action == "DELETE" {
		status = "DELETED"
	}
	return map[string]any{
		"action":     action,
		"created_at": stamp(t),
		"id":         rs.id,
		"name":       rs.name,
		"project_id": p.id,
		"records":    rs.records,
		"status":     status,
		"ttl":        300,
		"type":       rs.recordType,
		"version":    1,
		"zone_id":    gp.zoneID,
		"zone_name":  gp.zoneName,
	}
}
