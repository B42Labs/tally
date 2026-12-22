// Package adapters holds the platform adapters the Reporting API registers for
// reconciliation. The framework in internal/reporting/reconciliation does
// everything a sync does apart from observing the platform, so an adapter is
// the whole of what a new provider contributes.
//
// The OpenStack adapter reads a cloud through the clouds.yaml every other
// OpenStack client on the host reads. Its credentials therefore never enter
// Tally's own configuration: adapter_config names an entry in that file, and
// the file alone says what the entry means, so a rotated password reaches the
// next sync without a change to Tally.
//
// The normative specification is roadmap/01-phase-1-core-platform-openstack.md,
// WP 1.13.
package adapters

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/backups"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/snapshots"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumetypes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/config"
	"github.com/gophercloud/gophercloud/v2/openstack/config/clouds"
	keystoneprojects "github.com/gophercloud/gophercloud/v2/openstack/identity/v3/projects"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	"github.com/gophercloud/gophercloud/v2/openstack/loadbalancer/v2/loadbalancers"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/layer3/floatingips"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/layer3/routers"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/gophercloud/gophercloud/v2/openstack/sharedfilesystems/v2/shares"
	"github.com/gophercloud/gophercloud/v2/openstack/utils"
	"github.com/gophercloud/gophercloud/v2/pagination"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/providers/openstack/osmap"
	"github.com/b42labs/tally/internal/reporting/network"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
)

// openStack observes one OpenStack cloud. It holds no configuration of its own:
// a configuration reaches it per call, so one instance serves every configured
// OpenStack cloud of a deployment. What it does hold is what the process around
// it decides rather than one cloud: the log a run writes what it worked around
// to.
type openStack struct {
	logger *slog.Logger
}

// NewOpenStack is the adapter for OpenStack clouds. Every call it receives
// authenticates from the clouds.yaml entry its configuration names, which is
// what keeps a long-lived process from holding a token past its lifetime.
//
// logger is where a failure this adapter absorbs rather than reports is
// written. Stats.Errors is reachable through an EnumerationError alone, and
// that costs the resource type its completeness, so a fallback that deliberately
// keeps the run whole has nowhere else to say that it happened.
func NewOpenStack(logger *slog.Logger) reconciliation.Adapter {
	return &openStack{logger: logger}
}

// The adapter names the volume types the cloud's notifications carry by id.
var _ reconciliation.SizeNamer = (*openStack)(nil)

// The adapter lists the flavors whose servers are bare-metal servers.
var _ reconciliation.Retyper = (*openStack)(nil)

// The adapter confirms that the gateway no longer holds a bucket its listing
// left out.
var _ reconciliation.AbsenceChecker = (*openStack)(nil)

// The adapter reads the cloud's projects from keystone.
var _ reconciliation.ProjectLister = (*openStack)(nil)

// The adapter lists the cloud's floating IPs and routers from neutron.
var _ reconciliation.NetworkLister = (*openStack)(nil)

// Platform is the platform this adapter observes. It is the same string the
// collector writes into every event, which is what lets LoadConfig catch a
// cloud wired to an adapter for a different platform.
func (a *openStack) Platform() string {
	return "openstack"
}

// openStackConfig is one cloud's adapter_config after parsing.
type openStackConfig struct {
	// osCloud is the entry in clouds.yaml this cloud authenticates with.
	osCloud string
	// includeOctavia reports whether load balancers belong to the inventory. It
	// is off by default: a deployment that runs no octavia would otherwise fail
	// to enumerate a type it does not have, on every sync, forever.
	includeOctavia bool
	// includeManila reports whether file shares belong to the inventory. It is
	// off by default for the reason includeOctavia is: a deployment that runs no
	// manila would otherwise fail to enumerate a type it does not have, on every
	// sync, forever.
	includeManila bool
	// includeBaremetal reports whether a server on a bare-metal flavor is
	// observed as a baremetal_server rather than as an instance. It is off by
	// default: telling the two apart takes a nova that speaks microversion 2.61
	// and a credential its policy shows flavor extra specs to, and the instances
	// of a cloud that lacks either would fail to enumerate on every sync.
	includeBaremetal bool
	// includeRGW reports whether the buckets of a Ceph Object Gateway belong to
	// the inventory. It is off by default: the gateway is no service of the
	// catalog, and a cloud whose clouds.yaml entry holds no rgw_admin would fail
	// to enumerate them on every sync.
	includeRGW bool
	// applicationKey is the metadata key whose value an instance or a volume is
	// observed under as its application. Empty observes none.
	applicationKey string
}

// parseConfig reads one cloud's adapter_config. It refuses a setting it does
// not know rather than ignoring it, because an operator who misspells
// include_octavia would otherwise get exactly the sync they did not ask for and
// nothing that says so.
func parseConfig(cfg map[string]any) (openStackConfig, error) {
	// Sorted, so a configuration with two mistakes in it names the same one on
	// every run rather than whichever the map iteration reached first.
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		switch key {
		case "os_cloud", "include_octavia", "include_manila", "include_baremetal", "include_rgw",
			"application_key":
		default:
			return openStackConfig{}, fmt.Errorf("unknown setting %q", key)
		}
	}

	raw, ok := cfg["os_cloud"]
	if !ok {
		return openStackConfig{}, fmt.Errorf("os_cloud must be set")
	}
	osCloud, ok := raw.(string)
	if !ok {
		return openStackConfig{}, fmt.Errorf("os_cloud must be a string, got %T", raw)
	}
	if osCloud == "" {
		return openStackConfig{}, fmt.Errorf("os_cloud must not be empty")
	}

	parsed := openStackConfig{osCloud: osCloud}
	var err error
	if parsed.includeOctavia, err = boolSetting(cfg, "include_octavia"); err != nil {
		return openStackConfig{}, err
	}
	if parsed.includeManila, err = boolSetting(cfg, "include_manila"); err != nil {
		return openStackConfig{}, err
	}
	if parsed.includeBaremetal, err = boolSetting(cfg, "include_baremetal"); err != nil {
		return openStackConfig{}, err
	}
	if parsed.includeRGW, err = boolSetting(cfg, "include_rgw"); err != nil {
		return openStackConfig{}, err
	}
	if raw, ok := cfg["application_key"]; ok {
		applicationKey, ok := raw.(string)
		if !ok {
			return openStackConfig{}, fmt.Errorf("application_key must be a string, got %T", raw)
		}
		// Trimmed the way the collector trims TALLY_OSC_APPLICATION_KEY, so that
		// one key written in both places stays one key.
		parsed.applicationKey = strings.TrimSpace(applicationKey)
		if parsed.applicationKey == "" {
			return openStackConfig{}, fmt.Errorf("application_key must not be empty")
		}
	}
	return parsed, nil
}

// boolSetting reads the boolean cfg holds under key. A setting that is absent is
// false, and one of another type is refused.
func boolSetting(cfg map[string]any, key string) (bool, error) {
	raw, ok := cfg[key]
	if !ok {
		return false, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean, got %T", key, raw)
	}
	return value, nil
}

// service is one listing together with the OpenStack service client it reads
// from and the resource types it speaks for. Locating a service in the catalog
// is what fails on a cloud that does not run it, and keeping the two together is
// what makes that failure attributable to the types of this listing alone.
type service struct {
	resourceType string
	// also names the further resource types the same listing observes. They fail
	// with resourceType, because what one listing did not read is unknown for
	// every type it speaks for.
	also []string
	// newClient is nil for a listing that reads no service of the catalog. Its
	// list is then handed no client.
	newClient func(*gophercloud.ProviderClient, gophercloud.EndpointOpts) (*gophercloud.ServiceClient, error)
	// list observes what the service holds. It returns false once the consumer
	// has stopped reading the stream, which ends the run.
	list func(context.Context, *gophercloud.ServiceClient, *observer) bool
}

// typeInstance and typeBareMetalServer are the two resource types the server
// listing observes. The others are written once, in services, apart from
// typeBucket.
const (
	typeInstance        = "instance"
	typeBareMetalServer = "baremetal_server"
)

// services is what cfg observes, one entry per listing. ResourceTypes and
// ListResources both read it, so the types a run reports cannot drift from the
// types it attempts.
//
// since bounds the deleted listing of the one type that has one, and nothing
// else; at is the instant that listing's floor is measured from. volumeClient
// builds the block storage client the instance listing reads the boot volumes
// through. ResourceTypes names the types alone and passes no bound and no
// client builder, so neither at nor volumeClient is read there.
func (a *openStack) services(cfg openStackConfig, since *time.Time, at time.Time,
	volumeClient func() (*gophercloud.ServiceClient, error),
) []service {
	// Instances are the one type this cloud will name its deletions for, so the
	// bound a run carries reaches this listing and no other.
	instances := func(ctx context.Context, client *gophercloud.ServiceClient,
		out *observer,
	) bool {
		return a.listInstances(ctx, client, out, since, at, volumeClient, cfg.includeBaremetal)
	}

	list := []service{
		// The listing speaks for bare-metal servers whatever include_baremetal
		// says. A cloud that switched the setting off again still holds rows of
		// the type, and the absence pass deletes them only for a type the run
		// reached the end of.
		{
			resourceType: typeInstance, also: []string{typeBareMetalServer},
			newClient: openstack.NewComputeV2, list: instances,
		},
		{resourceType: "volume", newClient: openstack.NewBlockStorageV3, list: listVolumes},
		{resourceType: "floating_ip", newClient: openstack.NewNetworkV2, list: listFloatingIPs},
		{resourceType: "image", newClient: openstack.NewImageV2, list: listImages},
		{resourceType: "volume_snapshot", newClient: openstack.NewBlockStorageV3, list: listSnapshots},
		{resourceType: "volume_backup", newClient: newBackupClient, list: listBackups},
	}
	if cfg.includeOctavia {
		list = append(list, service{
			resourceType: "loadbalancer",
			newClient:    openstack.NewLoadBalancerV2,
			list:         listLoadBalancers,
		})
	}
	if cfg.includeManila {
		list = append(list, service{resourceType: "share", newClient: newShareClient, list: listShares})
	}
	if cfg.includeRGW {
		// The buckets come last. Their listing asks once per bucket and takes up to
		// half of the time the run has left when it starts.
		list = append(list, service{
			resourceType: typeBucket,
			list: func(ctx context.Context, _ *gophercloud.ServiceClient, out *observer) bool {
				return a.listBuckets(ctx, cfg.osCloud, out)
			},
		})
	}
	return list
}

// ResourceTypes is the set of resource types this adapter enumerates under cfg:
// the ones the listings are named for, and after them the further ones the
// listings observe.
func (a *openStack) ResourceTypes(cfg map[string]any) ([]string, error) {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}

	services := a.services(parsed, nil, time.Time{}, nil)
	types := make([]string, 0, len(services)+1)
	var also []string
	for _, svc := range services {
		types = append(types, svc.resourceType)
		also = append(also, svc.also...)
	}
	return append(types, also...), nil
}

// ListResources streams the live inventory of one OpenStack cloud.
//
// The framework validates the clouds file but not what an adapter makes of an
// adapter_config, so this stream is the first place a mistake in one can be
// reported. A configuration that does not parse, a clouds.yaml entry that
// cannot be resolved, and a Keystone that refuses the credentials all say
// nothing about any single resource type, so each is yielded as a plain error
// and the run is abandoned. Reporting them per type would let a sync conclude
// that a cloud it never reached holds nothing.
//
// A service missing from the catalog is the opposite case: it is a fact about
// one resource type. It is yielded as an EnumerationError, the remaining types
// are still enumerated, and the missed-delete pass leaves that one type's rows
// alone.
//
// An account that cannot see every project is a third case, and the loudest of
// the three: it is refused before a single resource is observed. Nothing
// downstream can tell a narrowed listing from a complete one, so a run that
// cannot prove its scope must not observe at all.
//
// since bounds the deleted listing alone, never the live one. It is the start
// of the last completed run of this cloud less the settle window, so the
// deleted listing walks the window this sync may have missed and names again a
// deletion the last run deferred. at is the instant this run is at, and how far
// back that window may reach is measured from it.
func (a *openStack) ListResources(ctx context.Context, cfg map[string]any, since *time.Time,
	at time.Time,
) iter.Seq2[reconciliation.ObservedResource, error] {
	return func(yield func(reconciliation.ObservedResource, error) bool) {
		parsed, err := parseConfig(cfg)
		if err != nil {
			yield(reconciliation.ObservedResource{}, err)
			return
		}

		provider, endpointOptions, err := authenticate(ctx, parsed)
		if err != nil {
			yield(reconciliation.ObservedResource{}, err)
			return
		}

		if err := probeAdminScope(ctx, provider, endpointOptions); err != nil {
			yield(reconciliation.ObservedResource{},
				fmt.Errorf("the clouds.yaml entry %q cannot observe the whole cloud: %w",
					parsed.osCloud, err))
			return
		}

		volumeClient := func() (*gophercloud.ServiceClient, error) {
			return openstack.NewBlockStorageV3(provider, endpointOptions)
		}
		for _, svc := range a.services(parsed, since, at, volumeClient) {
			out := observer{
				resourceType:   svc.resourceType,
				also:           svc.also,
				applicationKey: parsed.applicationKey,
				yield:          yield,
			}

			// Building the client is what looks the service up in the catalog, so
			// a cloud that publishes no endpoint for it fails here, and fails for
			// the resource types of this listing alone.
			var client *gophercloud.ServiceClient
			if svc.newClient != nil {
				if client, err = svc.newClient(provider, endpointOptions); err != nil {
					if !out.fail(ctx, fmt.Errorf("building the service client: %w", err)) {
						return
					}
					continue
				}
			}

			if !svc.list(ctx, client, &out) {
				return
			}
		}
	}
}

// SizeNames lists the volume types of one OpenStack cloud. Cinder reports a
// volume's type by id in every notification and by name in its volume
// listing, so the names stored from here are what the Reporting API resolves
// the ids of the collector's events by.
//
// The zero ListOpts sends is_public=None, which is what makes cinder list the
// private types beside the public ones for an admin; without the parameter it
// lists the public ones alone. No scope probe is sent: the framework calls this
// once ListResources of the same run proved the scope.
func (a *openStack) SizeNames(ctx context.Context, cfg map[string]any,
) (map[reconciliation.SizeValue]string, error) {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}

	provider, endpointOptions, err := authenticate(ctx, parsed)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewBlockStorageV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("building the block storage client: %w", err)
	}

	names := map[reconciliation.SizeValue]string{}
	err = volumetypes.List(client, volumetypes.ListOpts{}).EachPage(ctx,
		func(_ context.Context, page pagination.Page) (bool, error) {
			listed, err := volumetypes.ExtractVolumeTypes(page)
			if err != nil {
				return false, err
			}
			for _, volumeType := range listed {
				names[reconciliation.SizeValue{
					ResourceType: "volume", Member: "type", Value: volumeType.ID,
				}] = volumeType.Name
			}
			return true, nil
		})
	if err != nil {
		return nil, fmt.Errorf("listing the volume types: %w", err)
	}
	return names, nil
}

// TypeRules lists the bare-metal flavors of one OpenStack cloud, each as the
// rule that an instance event naming it is one of a baremetal_server. Nova's
// notifications carry the flavor's name and no extra specs, so the rules stored
// from here are what the Reporting API tells the two apart by. A cloud that does
// not set include_baremetal has none.
//
// A flavor listed without extra specs is one the credential may not read them
// of: nova leaves the member out for it, and reports an empty object for a
// flavor that has none. Reading it as an ordinary flavor would answer with an
// empty list, which deletes the stored rules.
//
// No scope probe is sent: the framework calls this once ListResources of the
// same run proved the scope.
func (a *openStack) TypeRules(ctx context.Context, cfg map[string]any) ([]reconciliation.TypeRule, error) {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	if !parsed.includeBaremetal {
		return nil, nil
	}

	provider, endpointOptions, err := authenticate(ctx, parsed)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewComputeV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("building the compute client: %w", err)
	}
	negotiated, err := utils.RequireMicroversion(ctx, *client, flavorExtraSpecsMicroversion)
	if err != nil {
		return nil, fmt.Errorf("negotiating the compute microversion %s: %w", flavorExtraSpecsMicroversion, err)
	}

	listed, err := allPages(ctx, flavors.ListDetail(&negotiated, flavors.ListOpts{AccessType: flavors.AllAccess}),
		flavors.ExtractFlavors)
	if err != nil {
		return nil, fmt.Errorf("listing the flavors: %w", err)
	}

	var rules []reconciliation.TypeRule
	for _, flavor := range listed {
		if flavor.ExtraSpecs == nil {
			return nil, fmt.Errorf("listing the flavors: nova reports the flavor %s without extra specs", flavor.Name)
		}
		if isBareMetal(flavor.ExtraSpecs) {
			rules = append(rules, bareMetalRule(flavor.Name))
		}
	}
	return rules, nil
}

// bareMetalRule is the rule that an instance event naming flavor is one of a
// baremetal_server.
func bareMetalRule(flavor string) reconciliation.TypeRule {
	return reconciliation.TypeRule{
		ResourceType: typeInstance, Member: "flavor", Value: flavor, Becomes: typeBareMetalServer,
	}
}

// ListNetwork lists the floating IPs and the routers of one OpenStack cloud,
// each with the instances behind it, from three unfiltered neutron listings:
// the floating IPs, the routers and the ports. Neutron answers an admin with
// the resources of every project. No scope probe is sent: the framework calls
// this once ListResources of the same run proved the scope.
func (a *openStack) ListNetwork(ctx context.Context, cfg map[string]any) ([]network.Resource, error) {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}

	provider, endpointOptions, err := authenticate(ctx, parsed)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewNetworkV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("building the network client: %w", err)
	}

	addresses, err := allPages(ctx, floatingips.List(client, nil), floatingips.ExtractFloatingIPs)
	if err != nil {
		return nil, fmt.Errorf("listing the floating IPs: %w", err)
	}
	listedRouters, err := allPages(ctx, routers.List(client, routers.ListOpts{}), routers.ExtractRouters)
	if err != nil {
		return nil, fmt.Errorf("listing the routers: %w", err)
	}
	listedPorts, err := allPages(ctx, ports.List(client, ports.ListOpts{}), ports.ExtractPorts)
	if err != nil {
		return nil, fmt.Errorf("listing the ports: %w", err)
	}
	return networkOf(addresses, listedRouters, listedPorts), nil
}

// allPages reads every page of a listing.
func allPages[T any](ctx context.Context, pager pagination.Pager, extract func(pagination.Page) ([]T, error),
) ([]T, error) {
	var all []T
	err := pager.EachPage(ctx, func(_ context.Context, page pagination.Page) (bool, error) {
		found, err := extract(page)
		if err != nil {
			return false, err
		}
		all = append(all, found...)
		return true, nil
	})
	return all, err
}

// routerInterfaceOwners are the device owners of the ports that connect the
// router in their device_id to their network: a plain interface, the interface
// of a distributed router, and that of a router that runs on several hosts.
var routerInterfaceOwners = map[string]bool{
	"network:router_interface":               true,
	"network:router_interface_distributed":   true,
	"network:ha_router_replicated_interface": true,
}

// behind is what one port or one network holds of what a resource is judged
// by: the instances, and the ports that belong to none.
type behind struct {
	instances  map[string]bool
	unmeasured map[string]bool
}

// add puts the port into b by its device owner. A port neutron owns itself,
// such as the one of its DHCP agent, holds no traffic of a project's own and
// counts nowhere.
func (b behind) add(port ports.Port) {
	switch {
	case strings.HasPrefix(port.DeviceOwner, "compute:") && port.DeviceID != "":
		b.instances[port.DeviceID] = true
	case strings.HasPrefix(port.DeviceOwner, "network:"):
	default:
		// A load balancer's virtual address, a trunk's subport, a port without an
		// owner that holds a virtual address, and an instance's port that names no
		// instance. Nothing measures their traffic.
		b.unmeasured[port.ID] = true
	}
}

func newBehind() behind {
	return behind{instances: map[string]bool{}, unmeasured: map[string]bool{}}
}

// networkOf joins the three listings. The instances behind a floating IP are
// the one on its port, and those behind a router are every one with a port on a
// network the router has an interface on. A floating IP whose port the listing
// lacks, created between the two requests, is bound with one unmeasured port.
func networkOf(addresses []floatingips.FloatingIP, listedRouters []routers.Router, listedPorts []ports.Port,
) []network.Resource {
	byID := make(map[string]ports.Port, len(listedPorts))
	onNetwork := map[string]behind{}
	routerNetworks := map[string]map[string]bool{}
	for _, port := range listedPorts {
		byID[port.ID] = port
		if routerInterfaceOwners[port.DeviceOwner] {
			if routerNetworks[port.DeviceID] == nil {
				routerNetworks[port.DeviceID] = map[string]bool{}
			}
			routerNetworks[port.DeviceID][port.NetworkID] = true
			continue
		}
		held, ok := onNetwork[port.NetworkID]
		if !ok {
			held = newBehind()
			onNetwork[port.NetworkID] = held
		}
		held.add(port)
	}

	resources := make([]network.Resource, 0, len(addresses)+len(listedRouters))
	for _, address := range addresses {
		res := network.Resource{
			Kind:       network.FloatingIP,
			ResourceID: address.ID,
			ProjectID:  cmp.Or(address.ProjectID, address.TenantID),
			Name:       address.FloatingIP,
			PortID:     address.PortID,
			Bound:      address.PortID != "",
		}
		if res.Bound {
			held := newBehind()
			if port, ok := byID[address.PortID]; ok {
				held.add(port)
			} else {
				held.unmeasured[address.PortID] = true
			}
			res.InstanceIDs, res.UnmeasuredPorts = sortedKeys(held.instances), len(held.unmeasured)
		}
		resources = append(resources, res)
	}
	for _, router := range listedRouters {
		held := newBehind()
		for networkID := range routerNetworks[router.ID] {
			maps.Copy(held.instances, onNetwork[networkID].instances)
			maps.Copy(held.unmeasured, onNetwork[networkID].unmeasured)
		}
		resources = append(resources, network.Resource{
			Kind:            network.Router,
			ResourceID:      router.ID,
			ProjectID:       cmp.Or(router.ProjectID, router.TenantID),
			Name:            router.Name,
			Bound:           len(routerNetworks[router.ID]) > 0,
			InstanceIDs:     sortedKeys(held.instances),
			UnmeasuredPorts: len(held.unmeasured),
		})
	}
	return resources
}

// sortedKeys is the keys of a set in order, nil for an empty one.
func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(set))
}

// errProjectListTruncated is what ListProjects returns for a listing keystone
// cut short at its list_limit. A partial listing registers part of the cloud and
// reads as if the rest did not exist, so the run fails instead.
var errProjectListTruncated = errors.New(
	"keystone truncated the project listing; raise or unset list_limit under [resource] in keystone.conf")

// ProjectFactsMember is the metadata member the facts keystone reports about a
// project are stored under.
func (a *openStack) ProjectFactsMember() string {
	return "keystone"
}

// ListProjects lists the projects of one OpenStack cloud from keystone. Keystone
// leaves the domains out of this listing unless it is asked for them, so every
// item is a project. No scope probe is sent: keystone's policy refuses the
// listing to a token that may not read every project with a 403, and never
// narrows it.
func (a *openStack) ListProjects(ctx context.Context, cfg map[string]any,
) ([]reconciliation.ObservedProject, error) {
	client, err := identityClient(ctx, cfg)
	if err != nil {
		return nil, err
	}

	var listed []reconciliation.ObservedProject
	err = keystoneprojects.List(client, keystoneprojects.ListOpts{}).EachPage(ctx,
		func(_ context.Context, page pagination.Page) (bool, error) {
			if body, ok := page.(keystoneprojects.ProjectPage).Body.(map[string]any); ok && body["truncated"] == true {
				return false, errProjectListTruncated
			}
			projects, err := keystoneprojects.ExtractProjects(page)
			if err != nil {
				return false, err
			}
			for _, project := range projects {
				listed = append(listed, observedProject(project))
			}
			return true, nil
		})
	switch {
	case errors.Is(err, errProjectListTruncated):
		return nil, errProjectListTruncated
	case err != nil:
		return nil, fmt.Errorf("listing the projects: %w", err)
	}
	return listed, nil
}

// Project reads one project of an OpenStack cloud from keystone. An id keystone
// does not hold, and one that names a domain, are not a project of the cloud.
func (a *openStack) Project(ctx context.Context, cfg map[string]any, externalID string,
) (reconciliation.ObservedProject, error) {
	client, err := identityClient(ctx, cfg)
	if err != nil {
		return reconciliation.ObservedProject{}, err
	}

	project, err := keystoneprojects.Get(ctx, client, externalID).Extract()
	switch {
	case gophercloud.ResponseCodeIs(err, http.StatusNotFound):
		return reconciliation.ObservedProject{}, fmt.Errorf("reading the project %s: %w",
			externalID, reconciliation.ErrProjectNotFound)
	case err != nil:
		return reconciliation.ObservedProject{}, fmt.Errorf("reading the project %s: %w", externalID, err)
	case project == nil:
		// An answer without a project document, which keystone never sends for a
		// project it holds.
		return reconciliation.ObservedProject{}, fmt.Errorf("reading the project %s: keystone answered no project",
			externalID)
	case project.IsDomain:
		return reconciliation.ObservedProject{}, fmt.Errorf("reading the project %s: it is a domain: %w",
			externalID, reconciliation.ErrProjectNotFound)
	}
	return observedProject(*project), nil
}

// identityClient authenticates with the clouds.yaml entry cfg names and builds
// the keystone client both project reads go through.
func identityClient(ctx context.Context, cfg map[string]any) (*gophercloud.ServiceClient, error) {
	parsed, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}

	provider, endpointOptions, err := authenticate(ctx, parsed)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewIdentityV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("building the identity client: %w", err)
	}
	return client, nil
}

// observedProject is the framework's form of one keystone project. A project
// at the top of its domain has no parent, which keystone reports as null or
// leaves out, and gophercloud reads as the empty string; it is stored as null.
func observedProject(p keystoneprojects.Project) reconciliation.ObservedProject {
	var parentID any
	if p.ParentID != "" {
		parentID = p.ParentID
	}
	return reconciliation.ObservedProject{
		ExternalID: p.ID,
		Name:       p.Name,
		Facts:      map[string]any{"domain_id": p.DomainID, "parent_id": parentID},
	}
}

// authenticate resolves the clouds.yaml entry parsed names and signs in with
// it. Both calls a run makes go through here, so an entry that is missing or
// refused reads the same whichever of them met it.
func authenticate(ctx context.Context, parsed openStackConfig,
) (*gophercloud.ProviderClient, gophercloud.EndpointOpts, error) {
	authOptions, endpointOptions, tlsConfig, err := cloudEntry(parsed.osCloud)
	if err != nil {
		return nil, gophercloud.EndpointOpts{}, err
	}

	provider, err := config.NewProviderClient(ctx, authOptions, config.WithTLSConfig(tlsConfig))
	if err != nil {
		return nil, gophercloud.EndpointOpts{},
			fmt.Errorf("authenticating against the cloud %q: %w", parsed.osCloud, err)
	}
	return provider, endpointOptions, nil
}

// cloudEntry reads the clouds.yaml entry osCloud names: the credentials, the
// choice of endpoints, and the TLS settings, which serve the gateway client as
// well.
//
// The file OS_CLIENT_CONFIG_FILE names is passed on as the one location to
// read. gophercloud takes the variable for clouds.yaml on its own, but only a
// location passed in makes it look for secure.yaml beside that file; left to
// itself it searches the working directory, the user's config directory and
// /etc/openstack for one. A secure.yaml dropped into the working directory
// would then be merged over the mounted Secret's entry, auth_url included.
func cloudEntry(osCloud string,
) (gophercloud.AuthOptions, gophercloud.EndpointOpts, *tls.Config, error) {
	options := []clouds.ParseOption{clouds.WithCloudName(osCloud)}
	if location := os.Getenv("OS_CLIENT_CONFIG_FILE"); location != "" {
		options = append(options, clouds.WithLocations(location))
	}

	authOptions, endpointOptions, tlsConfig, err := clouds.Parse(options...)
	if err != nil {
		// The one error of the parser that quotes a value of the entry, which is a
		// password or a key that starts with an asterisk.
		if strings.Contains(err.Error(), "unknown anchor") {
			err = errors.New("a value that starts with * has to be quoted")
		}
		return gophercloud.AuthOptions{}, gophercloud.EndpointOpts{}, nil,
			fmt.Errorf("reading the clouds.yaml entry %q: %w", osCloud, err)
	}
	return authOptions, endpointOptions, tlsConfig, nil
}

// probeAdminScope sends the one listing a cloud refuses a lesser account
// outright, before any of the seven that would narrow silently.
//
// Only one of the eight listings that authenticate with keystone says so itself:
// nova answers an account without the reach with a 403 on all_tenants. Cinder
// takes the flag and ignores it for an account that is not admin, on its volume
// listing and on its snapshot and backup listings alike
// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/api.py#L135),
// manila takes it and ignores it for an account its list_all_projects policy
// does not admit
// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/api.py#L2541-L2545),
// and floating IP addresses, images and load balancers carry no such flag —
// cinder, manila, neutron, glance and octavia narrow the listing to the
// caller's own project and answer 200. That answer is
// indistinguishable from a complete one, so the missed-delete pass books a
// delete correction for every projection row of every other project, the
// endpoint reports a completed run, and no later run with a restored account
// undoes it: the diff skips a row it already holds as deleted.
//
// So the scope is established by asking the cloud, not by reading a name off
// the token. Only the cloud knows what its policy.yaml resolves
// context_is_admin to, and a deployment that renamed that role needs no setting
// here: whatever the role is called, an account that holds it is answered and
// one that does not is refused. A name in adapter_config could establish
// neither — it would only say which name to compare against, so a name that
// happens to be in the token would pass the check while the seven silent
// listings still narrowed, and the run would wipe every other project's rows
// with nothing to say it had.
//
// The bucket listing is none of the eight. It signs in to the gateway with a key
// pair of its own, whose capability covers every bucket or is refused, and the
// probe says nothing about it.
func probeAdminScope(ctx context.Context, provider *gophercloud.ProviderClient,
	endpoint gophercloud.EndpointOpts,
) error {
	client, err := openstack.NewComputeV2(provider, endpoint)
	if err != nil {
		return fmt.Errorf("building the compute client its scope is established with: %w", err)
	}
	// One server is the whole of the proof: nova refuses the request itself, so
	// what it would have answered with does not matter. The walk stops at the
	// first page because the limit alone would not stop it — nova answers a
	// limited listing with a link to the next one, and AllPages would follow that
	// through every instance of the cloud, one at a time.
	return servers.List(client, servers.ListOpts{AllTenants: true, Limit: 1}).EachPage(ctx,
		func(_ context.Context, page pagination.Page) (bool, error) {
			_, err := servers.ExtractServers(page)
			return false, err
		})
}

// observer hands one resource type's listing to the stream. It carries the
// type, so a listing says what it observed without repeating which type it
// speaks for, and it remembers a consumer that stopped reading: the iterator
// contract forbids a second yield after the first one returned false, and a
// listing that has already read a whole page would otherwise have to check
// after every observation it builds from it.
type observer struct {
	resourceType string
	// also names the further resource types the listing speaks for, as the
	// service it belongs to states them.
	also []string
	// applicationKey is the configured metadata key, empty for a cloud that
	// names none.
	applicationKey string
	yield          func(reconciliation.ObservedResource, error) bool
	stopped        bool
}

// application reads the configured key out of a resource's metadata. It is nil,
// which the framework reads as not observed, where no key is configured or the
// platform's answer carried no metadata. A resource whose metadata lacks the key
// is observed with the empty string.
func (o *observer) application(metadata map[string]string) *string {
	if o.applicationKey == "" || metadata == nil {
		return nil
	}
	value := application.Clean(metadata[o.applicationKey])
	return &value
}

// observe hands one resource to the stream under the type the listing is named
// for, and reports whether the consumer is still reading.
func (o *observer) observe(resource reconciliation.ObservedResource) bool {
	return o.observeAs(o.resourceType, resource)
}

// observeAs hands one resource to the stream under resourceType, which is one of
// the types the listing speaks for.
func (o *observer) observeAs(resourceType string, resource reconciliation.ObservedResource) bool {
	resource.ResourceType = resourceType
	return o.hand(resource, nil)
}

// fail reports that every resource type of this listing stayed incomplete.
// Whatever went wrong, the consequence is the one thing an EnumerationError
// says: the missed-delete pass leaves the rows of these types alone, and the run
// carries on with the types that finished.
//
// A cancelled run is the one failure that is not attributable. It says nothing
// about this resource type and nothing about the types after it, so the stream
// ends here with a plain error and no further type is attempted: the framework
// refuses the partial inventory of a cancelled run anyway
// (reconciliation/sync.go:432-438), and an EnumerationError per remaining type
// would only bury the one thing that happened.
func (o *observer) fail(ctx context.Context, err error) bool {
	if cause := ctx.Err(); cause != nil {
		o.hand(reconciliation.ObservedResource{},
			fmt.Errorf("the run ended while enumerating %s: %w", o.resourceType, cause))
		// Nothing is yielded after it, whether or not the consumer would read on.
		o.stopped = true
		return false
	}
	reading := o.hand(reconciliation.ObservedResource{},
		&reconciliation.EnumerationError{ResourceType: o.resourceType, Err: err})
	for _, resourceType := range o.also {
		reading = o.hand(reconciliation.ObservedResource{},
			&reconciliation.EnumerationError{ResourceType: resourceType, Err: err})
	}
	return reading
}

// hand is the one place this adapter's stream is written to.
func (o *observer) hand(resource reconciliation.ObservedResource, err error) bool {
	if o.stopped {
		return false
	}
	o.stopped = !o.yield(resource, err)
	return !o.stopped
}

// enumerate walks one listing to its end and observes what its pages hold. A
// request that fails part way through leaves as an EnumerationError: the pages
// before it stay observed, and this one type is what the run does not know the
// whole of.
//
// observe reports whether the consumer is still reading, and a false ends the
// walk, so a stream nobody reads stops asking the cloud for more of it.
func enumerate[T any](ctx context.Context, out *observer, pager pagination.Pager,
	extract func(pagination.Page) ([]T, error), observe func(T) bool,
) bool {
	err := pager.EachPage(ctx, func(_ context.Context, page pagination.Page) (bool, error) {
		found, err := extract(page)
		if err != nil {
			return false, err
		}
		for _, item := range found {
			if !observe(item) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return out.fail(ctx, err)
	}
	return !out.stopped
}

// embeddedFlavorMicroversion is the compute microversion from which nova reports
// a server's flavor in full rather than by id, out of the instance's own record
// rather than out of the catalog. It is what lets an instance on a flavor the
// operator retired still say what it is made of.
const embeddedFlavorMicroversion = "2.47"

// flavorExtraSpecsMicroversion is the compute microversion from which nova's
// flavor listing carries extra specs. The flavor a server embeds carries them
// from embeddedFlavorMicroversion on, and both listings are read at this one, so
// that a nova either serves the detection whole or fails it
// (https://docs.openstack.org/nova/latest/reference/api-microversion-history.html).
//
// Nova leaves the member out for a credential its policy does not show it to.
// The flavor listing asks os_compute_api:os-flavor-extra-specs:index. The server
// listing asks os_compute_api:servers:show:flavor-extra-specs from nova 25 on,
// and the flavor listing's rule before, so a policy can show the one and hide
// the other.
const flavorExtraSpecsMicroversion = "2.61"

// isBareMetal reports whether a flavor with these extra specs is scheduled to a
// bare-metal node. The ironic guide has an operator request the node by its
// resource class, which placement knows as resources:CUSTOM_<class>, and set the
// ordinary classes to zero, because a node offers none
// (https://docs.openstack.org/ironic/latest/install/configure-nova-flavors.html).
// Both are asked for: a custom class alone also stands for a device a virtual
// machine is given, and such a flavor still requests its vCPUs.
func isBareMetal(extraSpecs map[string]string) bool {
	if extraSpecs["resources:VCPU"] != "0" {
		return false
	}
	for key, value := range extraSpecs {
		if !strings.HasPrefix(key, "resources:CUSTOM_") {
			continue
		}
		if amount, err := strconv.ParseUint(value, 10, 64); err == nil && amount > 0 {
			return true
		}
	}
	return false
}

// embeddedExtraSpecs reads the extra specs of the flavor nova embeds in a
// server. The second return is false for a flavor without the member, which is
// what nova answers a credential that may not read it. A value that is not a
// string is one nova does not store, and is left out.
func embeddedExtraSpecs(embedded map[string]any) (map[string]string, bool) {
	reported, ok := embedded["extra_specs"].(map[string]any)
	if !ok {
		return nil, false
	}
	extraSpecs := make(map[string]string, len(reported))
	for key, value := range reported {
		if text, ok := value.(string); ok {
			extraSpecs[key] = text
		}
	}
	return extraSpecs, true
}

// listInstances observes every project's instances, and the ones nova destroyed
// within the window this run is responsible for. The flavor cache and the boot
// image cache are built here rather than held by the adapter, which is what
// bounds them to one run: a flavor the operator edited between two syncs is
// read again by the next one.
//
// bareMetal has a server on a bare-metal flavor observed as a baremetal_server.
// Nothing falls back then: a server that cannot be told from a bare-metal one,
// observed as an instance, would move every bare-metal server to the other type
// for one run. A nova that does not speak the microversion fails both types and
// is asked for no server, and a server nova names no extra specs for fails them
// once and is not observed.
func (a *openStack) listInstances(ctx context.Context, client *gophercloud.ServiceClient,
	out *observer, since *time.Time, at time.Time,
	volumeClient func() (*gophercloud.ServiceClient, error), bareMetal bool,
) bool {
	microversion := embeddedFlavorMicroversion
	if bareMetal {
		microversion = flavorExtraSpecsMicroversion
	}
	// Without bareMetal the version is negotiated rather than demanded: a nova too
	// old for the microversion and an endpoint that publishes no range at all both
	// answer the listing the way they always did, and the flavor cache below is
	// what resolves a server that carries its flavor by id.
	//
	// Discovery is an HTTP request, so it fails for reasons that say nothing about
	// the range nova speaks as well — a proxy answering 503, a reset connection —
	// and gophercloud reports those as the endpoint publishing no range whenever
	// the catalog entry carries a version, which is how every deployment
	// publishes nova. The two cannot be told apart here, so both fall back. The
	// reason is logged rather than dropped: the fallback is only complete while
	// the cloud still publishes every flavor its instances run on, and an
	// instance on a retired one is observed without a size after this.
	negotiated, err := utils.RequireMicroversion(ctx, *client, microversion)
	switch {
	case err == nil:
		client = &negotiated
	case bareMetal:
		return out.fail(ctx, fmt.Errorf("negotiating the compute microversion %s that reports flavor extra specs: %w",
			microversion, err))
	default:
		a.logger.Warn("reading the flavors from the catalog, because the compute microversion "+
			"that embeds them could not be negotiated",
			"microversion", microversion, "error", truncate(err.Error()))
	}

	cache := flavorCache{client: client}
	boot := bootImageCache{newClient: volumeClient}
	var untold bool
	live := enumerate(ctx, out, servers.List(client, servers.ListOpts{AllTenants: true}),
		servers.ExtractServers, func(server servers.Server) bool {
			resourceType := typeInstance
			var rule *reconciliation.TypeRule
			if bareMetal {
				extraSpecs, told := embeddedExtraSpecs(server.Flavor)
				if !told {
					// One credential reads the extra specs of every flavor or of none,
					// so the first server is the whole of the reason.
					if untold {
						return true
					}
					untold = true
					return out.fail(ctx, fmt.Errorf("nova reports the server %s without flavor extra specs, "+
						"so it cannot be told from a bare-metal server", server.ID))
				}
				if isBareMetal(extraSpecs) {
					resourceType = typeBareMetalServer
					// The server carries the rule itself, because nova lets an operator
					// delete a flavor that servers still run on.
					if flavor, ok := server.Flavor["original_name"].(string); ok {
						carried := bareMetalRule(flavor)
						rule = &carried
					}
				}
			}
			// A cloud that would not say what its flavors are still says which
			// instances exist, so the failure is reported for the type and the
			// instance is observed without the size nova did not describe.
			size, err := instanceSize(ctx, &cache, server)
			if err != nil && !out.fail(ctx, err) {
				return false
			}
			var unannounced []string
			if size != nil {
				var reading bool
				size, unannounced, reading = bootImage(ctx, &boot, out, server, size)
				if !reading {
					return false
				}
			}
			// The type a bare-metal server is priced by is its flavor. It is set on
			// the size that is left, so a server observed without one stays so.
			if size != nil && resourceType == typeBareMetalServer {
				size["type"] = size["flavor"]
			}
			return out.observeAs(resourceType, reconciliation.ObservedResource{
				ResourceID:  server.ID,
				ProjectID:   server.TenantID,
				State:       osmap.VMState(server.VmState),
				Size:        size,
				CreatedAt:   timestamp(server.Created),
				Application: out.application(server.Metadata),
				// Nova sets a task state for every operation in flight and clears it
				// when the operation ends, and building is the vm_state of an
				// instance that was never active.
				Transitional: server.TaskState != "" || server.VmState == "building",
				ChangedAt:    changedAt(server.Updated, server.Created),
				Unannounced:  unannounced,
				Introduced:   instanceIntroduced,
				TypeRule:     rule,
			})
		})
	// Nova names the root device only from microversion 2.3 on, and only to a
	// credential its policy grants os_compute_api:os-extended-server-attributes.
	// Without it every server booted from a volume loses its size for the run,
	// and nothing but this line says so.
	if boot.rootless > 0 {
		a.logger.Warn("observing servers booted from a volume without a size, because nova "+
			"names no root device for them", "servers", boot.rootless)
	}
	// Cinder ignores all_tenants for a caller it does not treat as an admin and
	// lists that caller's own project alone, so every server booted from a volume
	// in another project goes unlisted on every run, and nothing but this line
	// says so. The count includes the shelved servers and the roots still being
	// attached, which are never listed.
	if boot.unlisted > 0 {
		a.logger.Warn("observing servers booted from a volume without a size, because the volume "+
			"listing holds no root attachment for them", "servers", boot.unlisted)
	}
	if !live {
		return false
	}

	// A run without a bound is the first completed run of this cloud. It has no
	// window behind it to catch up on, and what the projection holds while the
	// cloud does not is exactly what the absence pass books.
	if since == nil {
		return true
	}
	return a.listDeletedInstances(ctx, client, out, *since, at, bareMetal)
}

// maxDeletedWindow is how far back a run asks nova for the servers it
// destroyed. A bound older than this is not worth the pages it costs: the
// absence pass books those deletes at poll time anyway, while a deleted listing
// that no longer fits the run's budget is what keeps the bound from ever moving
// forward again.
const maxDeletedWindow = 24 * time.Hour

// listDeletedInstances observes the instances nova reports as deleted since the
// last completed run. It is the only pass that can date a missed delete at the
// instant the platform performed it: the absence pass books one at poll time,
// and no later run corrects that, because the diff skips a row it already holds
// as deleted (reconciliation/sync.go:524-534).
//
// A listing that fails here costs both server types their completeness, even
// though the live listing succeeded. That is the point of it: the absence pass
// must not book the same deletes at poll time in this run, and a failed run
// does not move the bound the next one starts from
// (reconciliation/sync.go:377-391), so the window is walked again and the real
// instants still land.
//
// bareMetal has each server observed as an instance and as a baremetal_server.
// Which of the two it was is what the projection knows: the diff books nothing
// for the deletion of a resource it does not hold.
func (a *openStack) listDeletedInstances(ctx context.Context, client *gophercloud.ServiceClient,
	out *observer, since, at time.Time, bareMetal bool,
) bool {
	// The floor is the one thing a run asks the cloud for that the instant the
	// run is at decides rather than the database. Both clamps end at it, and both
	// are logged: the deletes a clamp leaves out are booked by the absence pass at
	// poll time, and a completed run says nothing about which of its delete
	// corrections carry the platform's own instant, so the log is the one place a
	// clamped window shows at all.
	floor := at.Add(-maxDeletedWindow)

	// A cloud that has not completed a run in a week would otherwise ask nova
	// for a week of churn, inside the same budget the live listings share, and
	// time out before it can complete and move the bound. The window would
	// then be longer on every following run: a ratchet with no way back, and one
	// nothing but a hand-written sync_runs row recovers from.
	if since.Before(floor) {
		a.logger.Warn("asking nova only for the newest part of the window this run is "+
			"responsible for, because the last completed run is older than the window",
			"bound", since.UTC(), "asking_since", floor.UTC(), "window", maxDeletedWindow)
		since = floor
	}

	// A bound after the instant this run is at asks nova for a window that has
	// not happened yet, and nova answers that with an empty listing rather than
	// with a refusal: the type would count as enumerated, and every delete inside
	// the window be booked by the absence pass at poll time instead of at nova's
	// own terminated_at. The bound is the newest run this cloud completed and
	// started_at is the instant a run was told it ran at, so a run told an instant
	// ahead of this one is what puts it there, a host whose clock ran away as
	// much. The run walks the whole window it may instead, which is the one it is
	// answerable for either way.
	if since.After(at) {
		a.logger.Warn("asking nova for the whole window this run is responsible for, "+
			"because the last completed run started after the instant this run is at",
			"bound", since.UTC(), "asking_since", floor.UTC(), "at", at.UTC(),
			"window", maxDeletedWindow)
		since = floor
	}

	opts := deletedServerOpts{ListOpts: servers.ListOpts{
		AllTenants:   true,
		ChangesSince: since.UTC().Format(time.RFC3339),
	}}
	var skipped int
	var newest time.Time
	ok := enumerate(ctx, out, servers.List(client, opts), servers.ExtractServers,
		func(server servers.Server) bool {
			deletedAt := timestamp(server.TerminatedAt)
			// A nova that reports no terminated_at has nothing this pass could add:
			// the absence pass books that delete at poll time, and an instant
			// invented here would be worse than the approximation it replaces.
			if deletedAt == nil {
				return true
			}
			// changes-since is a lower bound and the compute API has no upper one,
			// so the listing runs to nova's own present rather than to the instant
			// this run is at. A run told an instant behind that present — a replay,
			// a drill re-run, a bound that clamped the window back to the floor —
			// would otherwise book a delete dated after the run it belongs to, and
			// therefore outside the period the run was told it reconciles. The
			// absence pass books that one at poll time, like every delete this pass
			// leaves out.
			if deletedAt.After(at) {
				skipped++
				if deletedAt.After(newest) {
					newest = *deletedAt
				}
				return true
			}
			// A deleted resource is reported by its key alone. What it was, how big
			// it was and who owned it is what the projection row already holds
			// (reconciliation/sync.go:468-491).
			gone := reconciliation.ObservedResource{ResourceID: server.ID, DeletedAt: deletedAt}
			if bareMetal && !out.observeAs(typeBareMetalServer, gone) {
				return false
			}
			return out.observe(gone)
		})

	// The third clamp is logged for the same reason the two window clamps are: a
	// completed run says nothing about which of its delete corrections carry the
	// platform's own instant. A nova whose clock runs ahead of this host by more
	// than one sync interval leaves every delete of every run past the instant the
	// run is at, so this pass books nothing and the absence pass dates all of them
	// at poll time, permanently — and nothing but this line tells that apart from
	// a window in which the cloud destroyed nothing.
	if skipped > 0 {
		a.logger.Warn("leaving the instances nova destroyed after the instant this run is at "+
			"to the absence pass, because a correction dated past that instant falls outside "+
			"the period this run reconciles",
			"skipped", skipped, "newest", newest.UTC(), "at", at.UTC())
	}
	return ok
}

// deletedServerOpts asks nova for the servers it destroyed since an instant.
// servers.ListOpts carries changes-since but has no deleted field at all, so
// the query is where that half of the request comes from: nova reads
// deleted=true&changes-since=<RFC3339> as the listing of what it destroyed
// within the window, and a listing without changes-since would be every
// instance the cloud ever had.
type deletedServerOpts struct {
	servers.ListOpts
}

// ToServerListQuery renders the listing's query, the embedded options and the
// deleted flag the compute API has no option for.
func (o deletedServerOpts) ToServerListQuery() (string, error) {
	query, err := gophercloud.BuildQueryString(o.ListOpts)
	if err != nil {
		return "", err
	}
	values := query.Query()
	values.Set("deleted", "true")
	return "?" + values.Encode(), nil
}

// transitionalVolumeStatuses are the statuses cinder holds a volume in while an
// operation on it is in flight
// (https://github.com/openstack/cinder/blob/ef0d50cb18d0ceb5d70d500c9a032b0eb66e749b/cinder/objects/fields.py#L168-L190).
// The others are statuses a volume rests in, and a status cinder does not define
// is not transitional either.
var transitionalVolumeStatuses = map[string]bool{
	"creating":         true,
	"deleting":         true,
	"managing":         true,
	"attaching":        true,
	"detaching":        true,
	"reserved":         true,
	"restoring-backup": true,
	"backing-up":       true,
	"downloading":      true,
	"uploading":        true,
	"retyping":         true,
	"extending":        true,
}

// listVolumes observes every project's volumes.
func listVolumes(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	return enumerate(ctx, out, volumes.List(client, volumes.ListOpts{AllTenants: true}),
		volumes.ExtractVolumes, func(volume volumes.Volume) bool {
			return out.observe(reconciliation.ObservedResource{
				ResourceID: volume.ID,
				ProjectID:  volume.TenantID,
				// Cinder's status is booked as it reads, the way the collector books
				// it (mapping.go:283-288).
				State: volume.Status,
				Size: map[string]any{
					"size_gb": quantity(int64(volume.Size)),
					"type":    volume.VolumeType,
				},
				CreatedAt:    timestamp(volume.CreatedAt),
				Application:  out.application(volume.Metadata),
				Transitional: transitionalVolumeStatuses[volume.Status],
				ChangedAt:    changedAt(volume.UpdatedAt, volume.CreatedAt),
			})
		})
}

// transitionalSnapshotStatuses are the statuses cinder holds a snapshot in
// while an operation on it is in flight, and transitionalBackupStatuses the ones
// it holds a backup in
// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/objects/fields.py#L25-L35,
// https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/objects/fields.py#L113-L126).
// The others are statuses a copy rests in, error and error_deleting among them.
var (
	transitionalSnapshotStatuses = map[string]bool{
		"creating":   true,
		"deleting":   true,
		"updating":   true,
		"unmanaging": true,
		"backing-up": true,
		"restoring":  true,
	}
	transitionalBackupStatuses = map[string]bool{
		"creating":  true,
		"deleting":  true,
		"restoring": true,
	}
)

// listSnapshots observes every project's volume snapshots. The owner is
// os-extended-snapshot-attributes:project_id, which only the detail listing
// carries.
//
// A snapshot cinder names no project for is not observed, the way an ownerless
// image is not (listImages): the first one fails the type, so the missed-delete
// pass leaves its rows alone, and the walk goes on to the end of the listing. A
// policy that narrows who may read the project attribute is what produces one,
// and booking it to an empty project would bill nobody.
func listSnapshots(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	var reported bool
	return enumerate(ctx, out, snapshots.ListDetail(client, snapshots.ListOpts{AllTenants: true}),
		snapshots.ExtractSnapshots, func(snapshot snapshots.Snapshot) bool {
			if snapshot.ProjectID == "" {
				if reported {
					return true
				}
				reported = true
				return out.fail(ctx,
					fmt.Errorf("cinder reports the snapshot %s without a project", snapshot.ID))
			}
			return out.observe(reconciliation.ObservedResource{
				ResourceID: snapshot.ID,
				ProjectID:  snapshot.ProjectID,
				// Cinder's status is booked as it reads, as for a volume, so a
				// snapshot that failed is observed in the state error.
				State:        snapshot.Status,
				Size:         map[string]any{"size_gb": quantity(int64(snapshot.Size))},
				CreatedAt:    timestamp(snapshot.CreatedAt),
				Transitional: transitionalSnapshotStatuses[snapshot.Status],
				ChangedAt:    changedAt(snapshot.UpdatedAt, snapshot.CreatedAt),
			})
		})
}

// backupProjectMicroversion is the block storage microversion from which cinder
// reports a backup's owner as os-backup-project-attr:project_id
// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/api/v3/backups.py#L84-L101).
// A cinder that cannot speak it refuses the request, which leaves as an
// EnumerationError for volume_backup alone.
const backupProjectMicroversion = "3.18"

// newBackupClient builds the block storage client the backup listing is read
// through, pinned to the microversion that names a backup's project.
func newBackupClient(provider *gophercloud.ProviderClient,
	endpoint gophercloud.EndpointOpts,
) (*gophercloud.ServiceClient, error) {
	client, err := openstack.NewBlockStorageV3(provider, endpoint)
	if err != nil {
		return nil, fmt.Errorf("building the block storage client for backups: %w", err)
	}
	client.Microversion = backupProjectMicroversion
	return client, nil
}

// listBackups observes every project's volume backups. A backup is full or
// incremental, and the size names which, the way the collector books it
// (mapping.go, backupSize). The ownerless rule of listSnapshots applies.
func listBackups(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	var reported bool
	return enumerate(ctx, out, backups.ListDetail(client, backups.ListDetailOpts{AllTenants: true}),
		backups.ExtractBackups, func(backup backups.Backup) bool {
			if backup.ProjectID == "" {
				if reported {
					return true
				}
				reported = true
				return out.fail(ctx,
					fmt.Errorf("cinder reports the backup %s without a project", backup.ID))
			}
			kind := "full"
			if backup.IsIncremental {
				kind = "incremental"
			}
			return out.observe(reconciliation.ObservedResource{
				ResourceID:   backup.ID,
				ProjectID:    backup.ProjectID,
				State:        backup.Status,
				Size:         map[string]any{"size_gb": quantity(int64(backup.Size)), "type": kind},
				CreatedAt:    timestamp(backup.CreatedAt),
				Transitional: transitionalBackupStatuses[backup.Status],
				ChangedAt:    changedAt(backup.UpdatedAt, backup.CreatedAt),
			})
		})
}

// listFloatingIPs observes every project's floating IP addresses.
func listFloatingIPs(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	return enumerate(ctx, out, floatingips.List(client, nil),
		floatingips.ExtractFloatingIPs, func(address floatingips.FloatingIP) bool {
			// An address the cloud does not spell readably counts as IPv4, which is
			// the whole of what this adapter does about it: an address left
			// unobserved would read as deleted.
			version, _ := osmap.IPVersion(address.FloatingIP)
			return out.observe(reconciliation.ObservedResource{
				ResourceID: address.ID,
				// Neutron names the owner twice and older deployments fill only the
				// second of the two.
				ProjectID: cmp.Or(address.ProjectID, address.TenantID),
				// An allocated address is billed whether or not it is attached, so
				// the collector books every one of them as active (mapping.go:166).
				// Reporting neutron's own ACTIVE/DOWN here would make every detached
				// address drift on every run.
				State:     "active",
				Size:      map[string]any{"ip_version": version},
				CreatedAt: timestamp(address.CreatedAt),
				ChangedAt: changedAt(address.UpdatedAt, address.CreatedAt),
			})
		})
}

// imageVisibilityAll is the visibility filter that lifts every visibility
// condition from a glance listing. gophercloud names public, private, shared and
// community, but not this one.
const imageVisibilityAll images.ImageVisibility = "all"

// listImages observes every project's images. Glance's inventory takes two
// listings, because its default listing is narrower than the store, for an
// admin as well.
//
// The first is the listing glance answers by default, the images it does not
// hide. Glance reads an absent os_hidden as false and accepts nothing but true
// and false
// (https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/api/v2/images.py#L525-L531),
// and its database compares the flag for equality
// (https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/db/sqlalchemy/api.py#L489-L491).
// The hidden images are therefore a second listing, disjoint from the first,
// and no value of the flag asks for both. Both listings ask for visibility=all:
// without it glance keeps a community image only for the project that owns it,
// whoever asks
// (https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/db/sqlalchemy/api.py#L706-L722).
// An image left out of both would be booked deleted while it still occupies
// the store.
//
// The visible listing is asked first. An image hidden between the two requests
// is observed by both, and the later observation, which is identical, replaces
// the earlier one (reconciliation.collect). One un-hidden between them is
// observed by neither and booked deleted, and the next run observes it again
// and books it created at the poll. Hiding an image is the routine operation,
// so this order is the one that turns it into the harmless race.
//
// The hidden listing is walked even after the visible one failed. Holding the
// type back stops the deletes and nothing else, so a hidden image's create or
// update still lands. Only a consumer that stopped reading or a run that ended
// stops both.
func listImages(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	// Whether this run has already reported an ownerless image, which is what
	// keeps it to one reason for however many of them glance holds. One flag
	// spans both listings, so an ownerless image in each is still one reason.
	var reported bool
	observe := func(image images.Image) bool {
		// glance holds an image in its listing before its bits are uploaded and
		// after it was removed, and neither is a resource the collector booked:
		// an image is registered without a size and reaches the projection with
		// the upload that follows (mapping.go:178-197, 294-297). A deactivated
		// image is the opposite case. It still exists, still occupies the store,
		// and glance publishes no notification that would have taken its row out
		// of the projection, so skipping it would book a delete for a resource
		// that is there.
		if image.Status != images.ImageStatusActive &&
			image.Status != images.ImageStatusDeactivated {
			return true
		}
		// An image glance names no owner for is one the collector booked to the
		// project of whoever registered it (mapping.go:252-265). This run cannot
		// say which that was, so the whole type stays incomplete rather than one
		// row being deleted for an absence the adapter caused.
		//
		// Only the first of them is reported. A glance holding a hundred would
		// otherwise fill the whole of Stats.Errors with copies of one reason: the
		// cap is 100 (reconciliation.maxRecordedErrors), and whatever a later type
		// failed with would never reach the row an operator reads.
		//
		// The listing still walks to its end. Holding the type back stops the
		// deletes and nothing else — the diff still books a create or an update
		// for every image this run observed (reconciliation.diff), and
		// glance orders its listing newest first, so ending here would leave every
		// image older than the ownerless one unobserved until somebody reaps it by
		// hand: a create the run missed would never be corrected, and a size or
		// owner that drifted would never settle.
		if image.Owner == "" {
			if reported {
				return true
			}
			reported = true
			return out.fail(ctx,
				fmt.Errorf("glance reports the image %s without an owner", image.ID))
		}
		return out.observe(reconciliation.ObservedResource{
			ResourceID: image.ID,
			ProjectID:  image.Owner,
			// The state glance reports is not booked: the collector writes
			// "active" for every image it records and has no notification that
			// would write another, so reporting a deactivation here would be
			// drift no collector event could ever settle.
			State:       "active",
			Size:        imageSize(image),
			CreatedAt:   timestamp(image.CreatedAt),
			ChangedAt:   changedAt(image.UpdatedAt, image.CreatedAt),
			Unannounced: imageUnannounced,
		})
	}
	return enumerate(ctx, out,
		images.List(client, images.ListOpts{Visibility: imageVisibilityAll}),
		images.ExtractImages, observe) &&
		enumerate(ctx, out,
			images.List(client, images.ListOpts{Visibility: imageVisibilityAll, Hidden: true}),
			images.ExtractImages, observe)
}

// imageSize describes an image the way the collector books it
// (mapping.go, imageSize): its size in gibibytes, and its name and the two
// glance properties that identify an OS release, each only when glance reports
// it as a non-empty string. A member only one side books would be drift on
// every sync.
func imageSize(image images.Image) map[string]any {
	size := map[string]any{
		"size_gb": json.Number(
			money.Div(decimal.NewFromInt(image.SizeBytes), osmap.BytesPerGibibyte).String()),
	}
	if image.Name != "" {
		size["name"] = image.Name
	}
	for _, member := range []string{"os_distro", "os_version"} {
		if value, _ := image.Properties[member].(string); value != "" {
			size[member] = value
		}
	}
	return size
}

// imageUnannounced are the size members of an image no mapped notification
// announces a change to. The collector books all three on the upload, but
// glance's image.update, which a rename or a property change sends, is not
// mapped (the comment above the image entries of the collector's mapping
// table, internal/providers/openstack/mapping.go), so a sync is the only
// source of a later change and a correction of them alone is a refresh rather
// than drift.
var imageUnannounced = []string{"name", "os_distro", "os_version"}

// loadBalancerUnannounced are the size members of a load balancer no OpenStack
// notification carries. Octavia notifies on the load balancer alone, and the
// dictionary it publishes names neither its listeners nor its pools (the
// comment above the octavia entries of the collector's mapping table,
// internal/providers/openstack/mapping.go), so a sync is the only source of
// both counts and a correction of them alone is a refresh rather than drift.
var loadBalancerUnannounced = []string{"listeners", "pools"}

// listLoadBalancers observes every project's load balancers.
func listLoadBalancers(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	return enumerate(ctx, out, loadbalancers.List(client, nil),
		loadbalancers.ExtractLoadBalancers, func(balancer loadbalancers.LoadBalancer) bool {
			state := strings.ToLower(balancer.ProvisioningStatus)
			// Octavia keeps a deleted load balancer in its listing. Observing one
			// would resurrect a resource the collector already booked as gone. One
			// in pending_create, pending_update or pending_delete is observed as in
			// transition: the run books nothing for it, and the absence pass does
			// not book the delete of one on its way out before octavia sends
			// delete.end.
			if state == "deleted" {
				return true
			}
			return out.observe(reconciliation.ObservedResource{
				ResourceID: balancer.ID,
				ProjectID:  balancer.ProjectID,
				State:      state,
				Size: map[string]any{
					"listeners": len(balancer.Listeners),
					"pools":     len(balancer.Pools),
				},
				CreatedAt:    timestamp(balancer.CreatedAt),
				Transitional: strings.HasPrefix(state, "pending_"),
				ChangedAt:    changedAt(balancer.UpdatedAt, balancer.CreatedAt),
				Unannounced:  loadBalancerUnannounced,
			})
		})
}

// shareRecycleBinMicroversion is the shared file system microversion from which
// manila lists the shares in its recycle bin and says of each whether it is
// there
// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/api/views/shares.py#L206-L208).
// The same version names a share's type by name as share_type_name, which
// manila does from 2.6 on, and leaves the export locations out of the listing,
// which it does from 2.9 on. A manila that cannot speak it refuses the request,
// which leaves as an EnumerationError for share alone.
const shareRecycleBinMicroversion = "2.69"

// newShareClient builds the shared file system client the share listings are
// read through, pinned to the microversion that lists the recycle bin.
func newShareClient(provider *gophercloud.ProviderClient,
	endpoint gophercloud.EndpointOpts,
) (*gophercloud.ServiceClient, error) {
	client, err := openstack.NewSharedFileSystemV2(provider, endpoint)
	if err != nil {
		return nil, fmt.Errorf("building the shared file system client: %w", err)
	}
	client.Microversion = shareRecycleBinMicroversion
	return client, nil
}

// softDeletedShareOpts asks manila for every project's shares in its recycle
// bin. shares.ListOpts has no member for is_soft_deleted, so the query is where
// that half of the request comes from.
type softDeletedShareOpts struct{}

// ToShareListQuery renders the listing's query: all_tenants, and the recycle
// bin flag the shared file system API has no option for.
func (softDeletedShareOpts) ToShareListQuery() (string, error) {
	return "?all_tenants=true&is_soft_deleted=true", nil
}

// listShares observes every project's file shares. Manila's inventory takes two
// listings, because its default listing leaves out the shares in the recycle
// bin
// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/db/sqlalchemy/api.py#L2709-L2712),
// and a share there is billed until manila deletes it: manila sends no
// notification for a soft delete or a restore, and share.delete.end once it
// removes the share. The recycle bin is therefore a second listing, disjoint
// from the first. A share left out of both would be booked deleted while it
// still occupies the storage.
//
// The default listing is asked first. A share soft-deleted between the two
// requests is observed by both, and the later observation, which is identical,
// replaces the earlier one (reconciliation.collect). One restored between them
// is observed by neither and booked deleted, and the next run observes it again
// and books it created at the poll.
//
// Neither request sets a limit. Manila answers an unlimited listing whole, and
// gophercloud's SharePage asks for a second page only where a limit was sent;
// paging by offset would let a share deleted between two pages shift the next
// one and leave a share out of a listing the missed-delete pass takes for
// complete.
//
// The recycle bin is walked even after the default listing failed, the way
// listImages walks its hidden listing. A share manila names no project for is
// not observed, under the ownerless rule of listSnapshots, and one flag spans
// both listings, so an ownerless share in each is still one reason.
func listShares(ctx context.Context, client *gophercloud.ServiceClient, out *observer) bool {
	var reported bool
	observe := func(share shares.Share) bool {
		if share.ProjectID == "" {
			if reported {
				return true
			}
			reported = true
			return out.fail(ctx, fmt.Errorf("manila reports the share %s without a project", share.ID))
		}
		size := map[string]any{"size_gb": quantity(int64(share.Size))}
		if share.ShareTypeName != "" {
			size["type"] = share.ShareTypeName
		}
		return out.observe(reconciliation.ObservedResource{
			ResourceID: share.ID,
			ProjectID:  share.ProjectID,
			// Manila's status is booked as it reads, so a share in error or in
			// shrinking_error is observed in that state, which a price list can
			// bill through its state_modifiers.
			State:     share.Status,
			Size:      size,
			CreatedAt: timestamp(share.CreatedAt),
			// Manila's share view carries no updated_at, so a share it lists
			// changed when it was created unless a manila adds the member.
			ChangedAt:    changedAt(share.UpdatedAt, share.CreatedAt),
			Transitional: transitionalShareStatuses[share.Status],
			Introduced:   shareIntroduced,
		})
	}
	return enumerate(ctx, out, shares.ListDetail(client, shares.ListOpts{AllTenants: true}),
		shares.ExtractShares, observe) &&
		enumerate(ctx, out, shares.ListDetail(client, softDeletedShareOpts{}),
			shares.ExtractShares, observe)
}

// shareIntroduced are the size members of a share a manila before 2023.2 does
// not announce. Such a manila names no share type in its notifications, so a
// projection row built from its events lacks the member, and the sync delivers
// it.
var shareIntroduced = []string{"type"}

// transitionalShareStatuses are the statuses manila holds a share in while an
// operation on it is in flight: its TRANSITIONAL_STATUSES
// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/common/constants.py#L154-L164),
// and creating_from_snapshot and replication_change, which manila holds a share
// in while it copies a snapshot into it and while it promotes a replica. The
// others are statuses a share rests in, error and shrinking_error among them.
var transitionalShareStatuses = map[string]bool{
	"creating":               true,
	"deleting":               true,
	"manage_starting":        true,
	"unmanage_starting":      true,
	"extending":              true,
	"shrinking":              true,
	"migrating":              true,
	"migrating_to":           true,
	"restoring":              true,
	"reverting":              true,
	"server_migrating":       true,
	"server_migrating_to":    true,
	"backup_restoring":       true,
	"backup_creating":        true,
	"ensuring":               true,
	"reverting_to_snapshot":  true,
	"creating_from_snapshot": true,
	"replication_change":     true,
}

// flavorCache resolves the flavors of a run's instances. A cloud of any size
// runs far more instances than it publishes flavors, so the flavors are read
// once, in full, on the first instance that needs them, rather than one GET per
// instance. A run whose servers all carry their flavor embedded reads none.
type flavorCache struct {
	client *gophercloud.ServiceClient
	byID   map[string]flavors.Flavor
}

// lookup resolves one flavor id. The second return says whether the cloud
// publishes that flavor at all, which it does not for one an operator deleted
// while instances of it keep running.
//
// The error is the one the single fetch failed with, and only the call that
// made that fetch sees it: a cloud whose flavor listing is broken says so once
// per run rather than once per instance.
func (c *flavorCache) lookup(ctx context.Context, id string) (flavors.Flavor, bool, error) {
	if c.byID == nil {
		c.byID = make(map[string]flavors.Flavor)
		if err := c.fetch(ctx); err != nil {
			return flavors.Flavor{}, false, err
		}
	}
	flavor, ok := c.byID[id]
	return flavor, ok, nil
}

// fetch reads every flavor the cloud publishes. AllAccess is what includes the
// private flavors a deployment sells to single projects; a cloud that refuses
// it answers with the public ones, and the instances on a private flavor then
// miss the cache instead of failing the listing.
func (c *flavorCache) fetch(ctx context.Context) error {
	return flavors.ListDetail(c.client, flavors.ListOpts{AccessType: flavors.AllAccess}).EachPage(ctx,
		func(_ context.Context, page pagination.Page) (bool, error) {
			found, err := flavors.ExtractFlavors(page)
			if err != nil {
				return false, err
			}
			for _, flavor := range found {
				c.byID[flavor.ID] = flavor
			}
			return true, nil
		})
}

// instanceUnannounced are the size members of an instance booted from a volume
// that no notification carries. Nova reports such a server with an empty image
// reference, so the collector books it without an image (the image_ref_url
// rule in the collector's mapping, internal/providers/openstack/mapping.go),
// and the root volume a sync reads is the only source of the image it was
// created from. A correction of it alone is a refresh rather than drift.
var instanceUnannounced = []string{"image_id"}

// instanceIntroduced are the size members of an instance a collector up to
// v0.9.0 did not book. A projection row built from its events lacks them, and
// the first sync after the upgrade books them on every instance as a refresh
// rather than drift.
var instanceIntroduced = []string{"image_id"}

// bootImage completes the flavor size of a server with the image it runs. A
// server booted from an image names it, and the collector books the same id
// from the notification. One booted from a volume names none, so its image is
// read off the root volume: the attachment cinder records for the server under
// the device nova reports as its root.
//
// A server booted from a volume whose root cannot be read is observed without
// a size, which the diff reads as no evidence, so the image a sync booked
// before is never dropped by a correction. That holds for a nova that does not
// report the root device, for a root attachment the volume listing does not
// hold, and for a cinder that could not be listed. The listing's failure is
// reported once, for the instance type, and the third return is false once the
// consumer stopped reading. A server without a root device, and one whose root
// attachment a listing that succeeded does not hold, is counted in boot, for
// the run to log.
func bootImage(ctx context.Context, boot *bootImageCache, out *observer, server servers.Server,
	size map[string]any,
) (map[string]any, []string, bool) {
	if id, _ := server.Image["id"].(string); id != "" {
		size["image_id"] = id
		return size, nil, true
	}
	if server.RootDeviceName == nil {
		boot.rootless++
		return nil, instanceUnannounced, true
	}
	id, known, err := boot.lookup(ctx, server.ID, *server.RootDeviceName)
	if err != nil {
		return nil, instanceUnannounced, out.fail(ctx, fmt.Errorf("reading the boot volumes: %w", err))
	}
	if !known {
		if !boot.failed {
			boot.unlisted++
		}
		return nil, instanceUnannounced, true
	}
	if id != "" {
		size["image_id"] = id
	}
	return size, instanceUnannounced, true
}

// bootAttachment is one attachment of a volume, as cinder records it: the
// server the volume is attached to and the device it appears as there.
type bootAttachment struct {
	serverID, device string
}

// bootImageCache resolves the image the root volume of a server was created
// from. A run reads every volume once, on the first server booted from a volume,
// rather than one request per server, and a run whose servers were all booted
// from an image reads none.
type bootImageCache struct {
	newClient func() (*gophercloud.ServiceClient, error)
	// images is the image id of the volume behind each attachment, or the empty
	// string for a volume cinder records no source image for.
	images map[bootAttachment]string
	loaded bool
	failed bool
	// rootless counts the servers booted from a volume that nova named no root
	// device for.
	rootless int
	// unlisted counts the servers booted from a volume whose root attachment the
	// volume listing does not hold.
	unlisted int
}

// lookup resolves the image of the volume attached to a server as one device.
// The second return says whether the image is known. It is not when the
// volumes could not be read, and not for an attachment the listing does not
// hold: cinder lists an attachment once it is attached, so the root of a
// shelved server, whose attachment nova only reserves, and a root still being
// attached are absent, which says nothing about the image. A volume cinder
// records no source image for resolves to the empty string, and is known.
//
// The error is the one the single listing failed with, and only the call that
// made the listing sees it: a cinder that cannot be read says so once per run
// rather than once per server.
func (c *bootImageCache) lookup(ctx context.Context, serverID, device string) (string, bool, error) {
	if c.failed {
		return "", false, nil
	}
	if !c.loaded {
		if err := c.fetch(ctx); err != nil {
			c.failed = true
			return "", false, err
		}
		c.loaded = true
	}
	image, found := c.images[bootAttachment{serverID: serverID, device: device}]
	return image, found, nil
}

// fetch reads every project's volumes and indexes their attachments.
func (c *bootImageCache) fetch(ctx context.Context) error {
	client, err := c.newClient()
	if err != nil {
		return fmt.Errorf("building the block storage client: %w", err)
	}
	c.images = make(map[bootAttachment]string)
	return volumes.List(client, volumes.ListOpts{AllTenants: true}).EachPage(ctx,
		func(_ context.Context, page pagination.Page) (bool, error) {
			found, err := volumes.ExtractVolumes(page)
			if err != nil {
				return false, err
			}
			for _, volume := range found {
				for _, attachment := range volume.Attachments {
					key := bootAttachment{serverID: attachment.ServerID, device: attachment.Device}
					c.images[key] = volume.VolumeImageMetadata["image_id"]
				}
			}
			return true, nil
		})
}

// instanceSize describes an instance the way the rating engine meters it. A
// nova of microversion 2.47 or later embeds the whole flavor in the server, and
// an older one embeds its id alone, which is what the cache is for.
//
// A size is nil where neither source describes one. That reads as "no evidence"
// to the diff rather than as a size that became empty, which is the right
// answer for a flavor the cloud no longer publishes: the instance exists, and
// what it is made of is not something this run learned.
func instanceSize(ctx context.Context, cache *flavorCache, server servers.Server,
) (map[string]any, error) {
	if size, ok := embeddedSize(server.Flavor); ok {
		return size, nil
	}

	id, _ := server.Flavor["id"].(string)
	flavor, found, err := cache.lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return flavorSize(int64(flavor.VCPUs), int64(flavor.RAM), int64(flavor.Disk),
		int64(flavor.Ephemeral), flavor.Name), nil
}

// embeddedSize reads the flavor nova embeds in a server. Every member has to be
// there: a deployment answering an older microversion embeds the id alone, and
// half a size object would be booked as a resize on every single sync.
func embeddedSize(embedded map[string]any) (map[string]any, bool) {
	name, ok := embedded["original_name"].(string)
	if !ok {
		return nil, false
	}
	vcpus, haveVCPUs := embeddedInt(embedded, "vcpus")
	ram, haveRAM := embeddedInt(embedded, "ram")
	disk, haveDisk := embeddedInt(embedded, "disk")
	ephemeral, haveEphemeral := embeddedInt(embedded, "ephemeral")
	if !haveVCPUs || !haveRAM || !haveDisk || !haveEphemeral {
		return nil, false
	}
	return flavorSize(vcpus, ram, disk, ephemeral, name), true
}

// embeddedInt reads one member of the embedded flavor. encoding/json decodes an
// untyped number as a float64, and nova reports these four in whole vCPUs,
// mebibytes and gibibytes, so the integer is the whole of the value and no
// quantity is derived from a float.
func embeddedInt(embedded map[string]any, key string) (int64, bool) {
	value, ok := embedded[key].(float64)
	if !ok {
		return 0, false
	}
	return int64(value), true
}

// flavorSize builds a size object out of a flavor's dimensions, in the units
// the collector books them in (mapping.go:300-333): nova reports memory in MiB
// and the two disks separately, while a size object holds gibibytes and their
// sum. The quotient goes through the exact decimals every quantity in Tally is
// calculated in and lands as a JSON number literal, so 512 MiB is booked as 0.5
// and not as whatever a float would render.
func flavorSize(vcpus, ram, disk, ephemeral int64, name string) map[string]any {
	return map[string]any{
		"vcpus":  quantity(vcpus),
		"ram_gb": json.Number(money.Div(decimal.NewFromInt(ram), osmap.MebibytesPerGibibyte).String()),
		"disk_gb": json.Number(
			decimal.NewFromInt(disk).Add(decimal.NewFromInt(ephemeral)).String()),
		"flavor": name,
	}
}

// quantity renders a whole number as the JSON literal a size object carries it
// as, which is the form the projection stores and compares against.
func quantity(value int64) json.Number {
	return json.Number(strconv.FormatInt(value, 10))
}

// maxLoggedErrorBytes is how much of a platform's error text one log record
// keeps. It is the bound the run's stats already apply, for the same reason
// (reconciliation/sync.go:61-66): what a platform answered is rendered into the
// error verbatim, so nothing but this bounds how long one is, and a log record
// this adapter writes is written once per sync of every configured cloud
// forever, with nothing that throttles it.
const maxLoggedErrorBytes = 4 << 10

// truncate bounds one reason to what an operator works from. The cut can fall
// inside a character the platform sent, which the log's encoder replaces the way
// it replaces every other byte that is not UTF-8.
func truncate(reason string) string {
	if len(reason) <= maxLoggedErrorBytes {
		return reason
	}
	return reason[:maxLoggedErrorBytes] + "… (truncated)"
}

// changedAt is the instant the platform last changed a resource: when it was
// updated, and when it was created for a resource the platform reports no
// update of. Cinder reports updated_at as null until the first update.
func changedAt(updated, created time.Time) *time.Time {
	if changed := timestamp(updated); changed != nil {
		return changed
	}
	return timestamp(created)
}

// timestamp is a platform-reported instant as an observation carries it: absent
// where the platform reported none, and in UTC where it did, so two runs of one
// resource are compared as instants rather than as the zones two APIs happened
// to spell them in.
func timestamp(reported time.Time) *time.Time {
	if reported.IsZero() {
		return nil
	}
	utc := reported.UTC()
	return &utc
}
