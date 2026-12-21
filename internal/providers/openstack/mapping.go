package openstack

import (
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/ids"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/providers/openstack/osmap"
)

// platform is the platform name every event this collector produces carries. It
// is also half of the key the resource type registry validates a size against.
const platform = "openstack"

// stateRule derives an event's payload state from the notification payload.
type stateRule func(payload map[string]any) string

// sizeBuilder derives an event's payload size object from the notification
// payload. It returns a map even when it can read nothing from the payload, so
// that a create event says "this is the size" rather than "the size did not
// change".
type sizeBuilder func(payload map[string]any) map[string]any

// mappingEntry is one row of the mapping table: everything that turns one oslo
// notification type into a Tally event.
type mappingEntry struct {
	// eventType is the Tally event type the notification becomes. It is spelled
	// out per entry rather than inherited from the oslo type, because several
	// oslo types map onto one Tally type.
	eventType string
	// resourceType is the type the size object is validated against server-side.
	resourceType string
	// state derives payload.state. It is nil on a delete entry, where the core
	// sets the state itself, and set on every other entry, because validation
	// requires a state on everything but a delete.
	state stateRule
	// size derives payload.size. It is nil when the event does not describe a
	// size, which is how an event says the size is unchanged.
	size sizeBuilder
	// resourceIDPath is where in the payload the resource id sits, as a path
	// because neutron nests its resource inside the payload.
	resourceIDPath []string
	// resourceIDFallbackPath is read when resourceIDPath leads nowhere. It is nil
	// on every entry whose service names its resource one way, and set where a
	// service is known to publish two shapes of the same payload.
	resourceIDFallbackPath []string
	// projectIDPath is where in the payload the owning project sits. It is empty
	// when the notification carries no project of its own and the request context
	// is the only source.
	projectIDPath []string
	// skip reports whether a notification of this type carries nothing worth
	// recording yet. It is nil where every notification is mapped.
	skip func(payload map[string]any) bool
}

// mappings is one entry per oslo event type this collector records, keyed by the
// type as the emitting service spells it. Keeping it data rather than code is
// deliberate: oslo names and payload members differ per OpenStack release, so
// adapting the collector to a deployment is an edit to this table and to nothing
// around it. A type absent from the table is not mapped, and the caller counts
// and skips it.
var mappings = map[string]mappingEntry{
	"compute.instance.create.end": {
		eventType:      "compute.instance.create.end",
		resourceType:   "instance",
		state:          vmState,
		size:           instanceSize,
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"compute.instance.delete.end": {
		eventType:      "compute.instance.delete.end",
		resourceType:   "instance",
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// Nova finishes a resize on the destination host, where the server takes on
	// the new flavor and nova sets vm_state resized. The resize.end the source
	// host sends before it still carries the flavor the server is leaving, so
	// the table has no entry for it, and this event keeps the Tally type a
	// resize was always booked under.
	"compute.instance.finish_resize.end": {
		eventType:      "compute.instance.resize.end",
		resourceType:   "instance",
		state:          vmState,
		size:           instanceSize,
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// A confirm ends the wait for the user's decision. Nova sets the state from
	// the power state it finds, active or stopped, and the payload repeats the
	// new flavor, which books the size once more should the finish_resize.end
	// have been lost.
	"compute.instance.resize.confirm.end": {
		eventType:      "compute.instance.resize.confirm.end",
		resourceType:   "instance",
		state:          vmState,
		size:           instanceSize,
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// A revert puts the server back on the flavor it left, and the payload
	// carries that flavor.
	"compute.instance.resize.revert.end": {
		eventType:      "compute.instance.resize.revert.end",
		resourceType:   "instance",
		state:          vmState,
		size:           instanceSize,
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// Nova rebuilds a server onto an image, the one it named or another, and
	// sends rebuild.end once the instance record names the image it now runs, so
	// its image_ref_url is the new image. The rebuild.start, and the
	// compute.instance.exists nova sends before it, still carry the old image,
	// so neither is mapped. An evacuation sends the same pair with the image
	// unchanged. For a server booted from an image that books a size equal to the
	// one the fold already holds, which opens no interval. A server booted from a
	// volume names no image here, so its size drops the image a sync booked, as
	// a resize does, until the next sync books it again.
	"compute.instance.rebuild.end": {
		eventType:      "compute.instance.rebuild.end",
		resourceType:   "instance",
		state:          vmState,
		size:           instanceSize,
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"compute.instance.shelve_offload.end": {
		eventType:      "compute.instance.shelve",
		resourceType:   "instance",
		state:          fixedState("shelved"),
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"compute.instance.unshelve.end": {
		eventType:      "compute.instance.unshelve",
		resourceType:   "instance",
		state:          fixedState("active"),
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"compute.instance.power_off.end": {
		eventType:      "compute.instance.power_off",
		resourceType:   "instance",
		state:          fixedState("shutoff"),
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"compute.instance.power_on.end": {
		eventType:      "compute.instance.power_on",
		resourceType:   "instance",
		state:          fixedState("active"),
		resourceIDPath: []string{"instance_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"volume.create.end": {
		eventType:      "volume.create.end",
		resourceType:   "volume",
		state:          fixedState("available"),
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"volume.delete.end": {
		eventType:      "volume.delete.end",
		resourceType:   "volume",
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"volume.resize.end": {
		eventType:      "volume.resize.end",
		resourceType:   "volume",
		state:          volumeStatus,
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"volume.retype": {
		eventType:      "volume.retype",
		resourceType:   "volume",
		state:          volumeStatus,
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// A transfer changes nothing about the volume itself, only who owns it, and
	// the payload's tenant is already the new owner.
	"volume.transfer.accept.end": {
		eventType:      "volume.transfer.accept.end",
		resourceType:   "volume",
		state:          volumeStatus,
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// Cinder sends the attach's .end from AttachmentsController.complete in
	// cinder/api/v3/attachments.py, right after it sets the volume in-use, and
	// from the legacy VolumeManager.attach_volume after finish_attach. It sends
	// the detach's .end from API.attachment_delete in cinder/volume/api.py after
	// finish_detach, and from the legacy VolumeManager.detach_volume after
	// finish_detach. Either way the payload's status is the one cinder set before
	// it notified: in-use after an attach, and available after a detach, or
	// in-use while another attachment of a multiattach volume remains.
	//
	// Both payloads carry the volume_attachment list as well, and on a real cloud
	// its records hold connection_info with backend credentials. Nothing here
	// reads that list.
	"volume.attach.end": {
		eventType:      "volume.attach.end",
		resourceType:   "volume",
		state:          volumeStatusOr("in-use"),
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"volume.detach.end": {
		eventType:      "volume.detach.end",
		resourceType:   "volume",
		state:          volumeStatus,
		size:           volumeSize,
		resourceIDPath: []string{"volume_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// Cinder sends a snapshot's .end from VolumeManager.create_snapshot and
	// delete_snapshot in cinder/volume/manager.py
	// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1307,
	// https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1386),
	// and a backup's from BackupManager.create_backup and delete_backup in
	// cinder/backup/manager.py
	// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L603-L619,
	// https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L963).
	// Both payloads are built in cinder/volume/volume_utils.py
	// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/volume_utils.py#L137-L221),
	// and neither states occupied bytes: a snapshot carries the size its volume
	// had when it was taken as volume_size, and a backup carries its volume's
	// size as size, an incremental one included
	// (https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L608).
	//
	// A backup whose creation was aborted by a delete still sends its
	// create.end, with the status the delete set, and it can arrive after the
	// delete.end. Booking it would bring a deleted backup back, so abortedBackup
	// skips it.
	//
	// The revert of a snapshot, the restore and the status reset of a backup,
	// and every .start change neither the size nor the owner, and none of them
	// is mapped.
	"snapshot.create.end": {
		eventType:      "snapshot.create.end",
		resourceType:   "volume_snapshot",
		state:          fixedState("available"),
		size:           snapshotSize,
		resourceIDPath: []string{"snapshot_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"snapshot.delete.end": {
		eventType:      "snapshot.delete.end",
		resourceType:   "volume_snapshot",
		resourceIDPath: []string{"snapshot_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	"backup.create.end": {
		eventType:      "backup.create.end",
		resourceType:   "volume_backup",
		state:          fixedState("available"),
		size:           backupSize,
		resourceIDPath: []string{"backup_id"},
		projectIDPath:  []string{"tenant_id"},
		skip:           abortedBackup,
	},
	"backup.delete.end": {
		eventType:      "backup.delete.end",
		resourceType:   "volume_backup",
		resourceIDPath: []string{"backup_id"},
		projectIDPath:  []string{"tenant_id"},
	},
	// Manila sends a share's .end from ShareManager in manila/share/manager.py:
	// the create once the share instance is available
	// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L2443-L2444),
	// the delete once the instance is gone
	// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L3914-L3915),
	// and the extend and the shrink once the share holds its new size
	// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L5059-L5060,
	// https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L5164-L5165).
	// The payload is built in manila/share/utils.py
	// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/utils.py#L114-L152).
	// Its size is the provisioned size in GiB, not the bytes in use, and its
	// share_type is the name of the share type, which manila puts there from
	// 2023.2 on (https://github.com/openstack/manila/commit/94b71a5faf). An
	// older manila names no share type, and the first sync books it.
	//
	// The state is fixed rather than read: the payload's status is the one of
	// the share instance as manila read it before the operation, creating,
	// extending or shrinking, and manila has set the share available by the time
	// it notifies.
	//
	// A host-assisted migration creates a second share instance and deletes the
	// first, and manila sends a create.end and later a delete.end with the
	// share's own id for them
	// (https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L1762,
	// https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L2070).
	// The payload names no share instance, so they cannot be told from a real
	// create and a real delete. The delete is booked, and the next sync books
	// the share created again.
	//
	// Every .start and share.consumed.size, which only some drivers send, are
	// not mapped.
	"share.create.end": {
		eventType:      "share.create.end",
		resourceType:   "share",
		state:          fixedState("available"),
		size:           shareSize,
		resourceIDPath: []string{"share_id"},
		projectIDPath:  []string{"project_id"},
	},
	"share.delete.end": {
		eventType:      "share.delete.end",
		resourceType:   "share",
		resourceIDPath: []string{"share_id"},
		projectIDPath:  []string{"project_id"},
	},
	"share.extend.end": {
		eventType:      "share.extend.end",
		resourceType:   "share",
		state:          fixedState("available"),
		size:           shareSize,
		resourceIDPath: []string{"share_id"},
		projectIDPath:  []string{"project_id"},
	},
	"share.shrink.end": {
		eventType:      "share.shrink.end",
		resourceType:   "share",
		state:          fixedState("available"),
		size:           shareSize,
		resourceIDPath: []string{"share_id"},
		projectIDPath:  []string{"project_id"},
	},
	"floatingip.create.end": {
		eventType:      "floatingip.create.end",
		resourceType:   "floating_ip",
		state:          fixedState("active"),
		size:           floatingIPSize,
		resourceIDPath: []string{"floatingip", "id"},
		projectIDPath:  []string{"floatingip", "tenant_id"},
	},
	// The delete names the address that is gone at the top level and repeats
	// nothing else about it, so the project comes from the request context.
	"floatingip.delete.end": {
		eventType:      "floatingip.delete.end",
		resourceType:   "floating_ip",
		resourceIDPath: []string{"floatingip_id"},
	},
	// Glance's image.update is not mapped, although a rename or a change of a
	// property sends it: glance sends it on every save of an image, the saves
	// around an upload included, and one ordered before the image.upload that
	// creates the image would start its history without a create. A change to
	// the name or the OS release of an image reaches Tally through the next
	// sync instead.
	"image.upload": {
		eventType:      "image.create",
		resourceType:   "image",
		state:          fixedState("active"),
		size:           imageSize,
		resourceIDPath: []string{"id"},
		projectIDPath:  []string{"owner"},
	},
	"image.create": {
		eventType:      "image.create",
		resourceType:   "image",
		state:          fixedState("active"),
		size:           imageSize,
		resourceIDPath: []string{"id"},
		projectIDPath:  []string{"owner"},
		skip:           unsizedImage,
	},
	"image.delete": {
		eventType:      "image.delete",
		resourceType:   "image",
		resourceIDPath: []string{"id"},
		projectIDPath:  []string{"owner"},
	},
	// Octavia publishes the load balancer dictionary the controller carried
	// through the flow that just finished, and two shapes of that dictionary
	// exist. The one the worker passes between its tasks names the load balancer
	// loadbalancer_id and carries no status at all; the one octavia's own admin
	// guide records names it id and repeats provisioning_status. Both are read,
	// and both are recorded under testdata/golden/notifications. The dictionary
	// the worker passes also names none of the load balancer's collections,
	// because octavia-lib's to_dict leaves out every list, so neither listeners
	// nor pools is in it.
	//
	// The state is fixed rather than read because these notifications are sent
	// by the task that follows MarkLBActiveInDB, so the load balancer is active
	// however stale the published dictionary is. The reconciliation adapter
	// books the same load balancer as active, and a state read from the payload
	// would report drift against every event this entry produced.
	//
	// Octavia notifies on the load balancer alone: a listener, pool, member, or
	// health monitor changes without a notification, and a failover sends none
	// either, so those changes reach Tally through reconciliation. The listener
	// and pool counts themselves reach Tally through reconciliation too, because
	// no notification carries them.
	"octavia.loadbalancer.create.end": {
		eventType:              "octavia.loadbalancer.create.end",
		resourceType:           "loadbalancer",
		state:                  fixedState("active"),
		size:                   loadBalancerSize,
		resourceIDPath:         []string{"loadbalancer_id"},
		resourceIDFallbackPath: []string{"id"},
		projectIDPath:          []string{"project_id"},
	},
	// The update is sent when the load balancer itself was changed, its name or
	// its admin state for instance, and it carries the dictionary the create
	// carries: no listeners and no pools. It states no size, which leaves the
	// projection the counts the last sync booked. Counting the absent members
	// here would reset them to zero on every rename.
	"octavia.loadbalancer.update.end": {
		eventType:              "octavia.loadbalancer.update.end",
		resourceType:           "loadbalancer",
		state:                  fixedState("active"),
		resourceIDPath:         []string{"loadbalancer_id"},
		resourceIDFallbackPath: []string{"id"},
		projectIDPath:          []string{"project_id"},
	},
	"octavia.loadbalancer.delete.end": {
		eventType:              "octavia.loadbalancer.delete.end",
		resourceType:           "loadbalancer",
		resourceIDPath:         []string{"loadbalancer_id"},
		resourceIDFallbackPath: []string{"id"},
		projectIDPath:          []string{"project_id"},
	},
}

// MapNotification turns one oslo notification into the Tally event it stands
// for. The second return is false when the notification is not mapped, either
// because no table entry claims its type or because the entry's own rule says
// this particular notification carries nothing to record yet.
//
// Mapping never fails. A payload missing the resource id or the project still
// produces an event, and the Reporting API dead-letters it with the validation
// reason it broke. That leaves an operator a record of a notification the
// mapping did not understand, where dropping it here would have been silent.
func MapNotification(n Notification, cloud string) (event.Event, bool) {
	entry, ok := mappings[n.EventType]
	if !ok {
		return event.Event{}, false
	}
	if entry.skip != nil && entry.skip(n.Payload) {
		return event.Event{}, false
	}

	resourceID := stringAt(n.Payload, entry.resourceIDPath...)
	// The fallback is consulted only once the first path came back empty, which
	// is what keeps the primary path authoritative for a payload carrying both
	// spellings.
	if resourceID == "" && entry.resourceIDFallbackPath != nil {
		resourceID = stringAt(n.Payload, entry.resourceIDFallbackPath...)
	}
	mapped := event.Event{
		// The oslo message id is unique per notification, which is what makes a
		// redelivery a duplicate at ingestion rather than a second event.
		EventID:      n.MessageID,
		Timestamp:    n.Timestamp,
		EventType:    entry.eventType,
		Platform:     platform,
		Cloud:        cloud,
		ResourceType: entry.resourceType,
		ResourceID:   resourceID,
		ProjectID:    projectID(n, entry.projectIDPath),
		Source:       event.SourceCollector,
		Payload: event.PayloadEnvelope{
			// The oslo type is kept as it arrived, so an event that was renamed on
			// the way in can still be traced back to the notification it came from.
			Provider: map[string]any{"oslo_event_type": n.EventType},
		},
	}
	if entry.state != nil {
		state := entry.state(n.Payload)
		mapped.Payload.State = &state
	}
	if entry.size != nil {
		mapped.Payload.Size = entry.size(n.Payload)
	}
	if mapped.EventID == "" {
		mapped.EventID = ids.DeterministicEventID(platform, cloud, resourceID, entry.eventType, n.Timestamp)
	}
	return mapped, true
}

// setApplication records on an instance or volume event the value the resource
// carries under the configured metadata key. It stands outside the mapping table
// because the key is the operator's, not the notification type's. An empty key
// turns it off, and a delete says nothing about the resource's tags.
//
// Nova publishes metadata as an object, cinder as a list of objects that hold
// one key and its value each. Metadata that is missing or has another shape
// leaves the application unset, which means unchanged. Metadata that can be read
// and does not hold the key as a string sets the empty string, which means the
// resource has no tag: that is how a removed tag is reported.
func setApplication(mapped *event.Event, n Notification, key string) {
	if key == "" || event.Categorize(mapped.EventType) == event.CategoryDelete {
		return
	}
	if mapped.ResourceType != "instance" && mapped.ResourceType != "volume" {
		return
	}

	var value string
	switch metadata := lookup(n.Payload, "metadata").(type) {
	case map[string]any:
		value, _ = metadata[key].(string)
	case []any:
		for _, element := range metadata {
			if entry, ok := element.(map[string]any); ok && entry["key"] == key {
				value, _ = entry["value"].(string)
			}
		}
	default:
		return
	}
	value = application.Clean(value)
	mapped.Payload.Application = &value
}

// projectID resolves the project an event is booked to. The payload wins because
// it describes the resource, while the context describes whoever made the
// request, and the two differ when an administrator acts on another project's
// resource. Services set one of the two context members and not the other, so
// both are tried.
func projectID(n Notification, path []string) string {
	if id := stringAt(n.Payload, path...); id != "" {
		return id
	}
	if n.ContextProjectID != "" {
		return n.ContextProjectID
	}
	return n.ContextTenantID
}

// vmState reads nova's vm_state and normalizes it through osmap.VMState.
func vmState(payload map[string]any) string {
	return osmap.VMState(stringAt(payload, "state"))
}

// fixedState is the rule for a notification whose type already says what the
// state became, so the payload is not consulted at all.
func fixedState(state string) stateRule {
	return func(map[string]any) string { return state }
}

// volumeStatus reads the status cinder reports. Most of the events it is used
// for change a volume's size or owner rather than its status, and cinder does
// not always repeat the status in them, so an absent one falls back to the state
// a usable volume is in. A detach without a status left the volume usable too.
func volumeStatus(payload map[string]any) string {
	return volumeStatusOr("available")(payload)
}

// volumeStatusOr is the rule that reads the status cinder reports and takes the
// fallback when the payload has none. An event without a state is dead-lettered
// by the API, so the fallback is the state the event type itself implies: an
// attach that reports no status still attached the volume.
func volumeStatusOr(fallback string) stateRule {
	return func(payload map[string]any) string {
		if status := stringAt(payload, "status"); status != "" {
			return status
		}
		return fallback
	}
}

// unsizedImage reports whether a glance image is still without content. An image
// is created before its bits are uploaded, so its size is absent or zero at that
// point; the upload that follows carries the real size and is the notification
// the image is booked from.
func unsizedImage(payload map[string]any) bool {
	size, ok := decimalAt(payload, "size")
	return !ok || !size.IsPositive()
}

// abortedBackup reports whether a backup's create.end comes from a creation a
// delete aborted. Cinder sends it with the status the delete set, deleting or
// deleted, and it may arrive after the backup's delete.end.
func abortedBackup(payload map[string]any) bool {
	status := stringAt(payload, "status")
	return status == "deleting" || status == "deleted"
}

// instanceSize describes an instance the way the rating engine meters it, and
// names the image it runs.
func instanceSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 5)
	setNumber(size, "vcpus", payload, "vcpus")
	setQuotient(size, "ram_gb", payload, "memory_mb", osmap.MebibytesPerGibibyte)
	if disk, ok := diskGB(payload); ok {
		size["disk_gb"] = json.Number(disk.String())
	}
	setString(size, "flavor", payload, "instance_type")
	if image := imageID(payload); image != "" {
		size["image_id"] = image
	}
	return size
}

// imageID reads the image an instance runs out of image_ref_url. Nova's legacy
// payload carries no bare image id: it renders the instance's image reference
// as a glance URL ending in /images/<id>, or as the bare id when it finds no
// glance endpoint, so the id is the text after the last slash. A server booted
// from a volume has an empty image reference, which leaves nothing after the
// slash; an absent, empty, or non-string value yields nothing either, and the
// size then names no image.
func imageID(payload map[string]any) string {
	ref := stringAt(payload, "image_ref_url")
	return ref[strings.LastIndex(ref, "/")+1:]
}

// diskGB sums the two disks nova reports separately. Either of them may be
// absent, an instance without ephemeral storage reports no ephemeral_gb, and
// counts as zero then. A payload naming neither says nothing about the disk at
// all, which is why that case is reported as absent instead of as zero.
//
// The sum goes through the same exact decimals every other quantity in this
// file does, and for the same reason: a deployment whose notification path
// re-serializes payload numbers sends 20.0 where nova sent 20, and demanding a
// bare integer would drop that disk and book the instance with the ephemeral
// zero behind it.
func diskGB(payload map[string]any) (decimal.Decimal, bool) {
	var total decimal.Decimal
	var found bool
	for _, key := range []string{"root_gb", "ephemeral_gb"} {
		value, ok := decimalAt(payload, key)
		if !ok {
			continue
		}
		total = total.Add(value)
		found = true
	}
	return total, found
}

// volumeSize describes a volume. Cinder reports the type by its id in
// volume_type, on a retype the id of the type the volume was moved to, so the
// same builder serves every volume event. The Reporting API puts the type's
// name in place of the id at ingest, from the names a reconciliation run of the
// cloud stored.
func volumeSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 2)
	setNumber(size, "size_gb", payload, "size")
	setString(size, "type", payload, "volume_type")
	return size
}

// snapshotSize describes a volume snapshot by the size of its volume at the
// time it was taken, which cinder reports as volume_size.
func snapshotSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 1)
	setNumber(size, "size_gb", payload, "volume_size")
	return size
}

// backupSize describes a volume backup by the size of its volume and by whether
// it is full or incremental. The notification has no is_incremental member, so
// a backup is incremental when it names a parent and full otherwise: a null, an
// empty string, and a value that is not a string all name none.
func backupSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 2)
	setNumber(size, "size_gb", payload, "size")
	size["type"] = "full"
	if stringAt(payload, "parent_id") != "" {
		size["type"] = "incremental"
	}
	return size
}

// shareSize describes a file share by its provisioned size and the name of its
// share type. A manila before 2023.2 sends no share_type, and an empty or
// non-string one names no type either, so the size then carries none.
func shareSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 2)
	setNumber(size, "size_gb", payload, "size")
	setNonEmptyString(size, "type", payload, "share_type")
	return size
}

// imageSize describes an image. Glance reports the size in bytes, the name at
// the top level of its payload, and the properties an operator set, os_distro
// and os_version among them, under properties.
func imageSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 4)
	setQuotient(size, "size_gb", payload, "size", osmap.BytesPerGibibyte)
	setNonEmptyString(size, "name", payload, "name")
	setNonEmptyString(size, "os_distro", payload, "properties", "os_distro")
	setNonEmptyString(size, "os_version", payload, "properties", "os_version")
	return size
}

// floatingIPSize describes a floating IP, whose only billable property is which
// protocol it is an address of. An address that is absent or unreadable counts
// as IPv4, since that is what a deployment allocates unless it says otherwise,
// and a skipped event would cost the address its whole billing record.
func floatingIPSize(payload map[string]any) map[string]any {
	address := stringAt(payload, "floatingip", "floating_ip_address")
	version, err := osmap.IPVersion(address)
	if err != nil {
		slog.Default().Debug("floating ip address is unreadable, assuming IPv4",
			"address", address)
	}
	return map[string]any{"ip_version": version}
}

// loadBalancerSize states the size of a load balancer on its create, the one
// octavia event that has to state one, by the two counts the schema of
// migrations/reporting/0006_seed_loadbalancer_type.sql requires. The dictionary
// octavia publishes names neither collection, so a create books zero of both,
// and the reconciliation adapter, which reads the counts off the API, books the
// first correction. The shape of octavia's admin guide names both as arrays,
// and those are counted.
func loadBalancerSize(payload map[string]any) map[string]any {
	size := make(map[string]any, 2)
	for _, member := range []string{"listeners", "pools"} {
		if count, ok := countAt(payload, member); ok {
			size[member] = count
		}
	}
	return size
}

// lookup walks the payload along a path of keys. A step that is missing, or that
// is not an object where the path continues, yields nil: reading a payload never
// fails, it only comes back empty.
func lookup(payload map[string]any, path ...string) any {
	var current any = payload
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = object[key]
	}
	return current
}

// stringAt returns the string at a payload path, or the empty string when the
// path leads nowhere or to a value of another type.
func stringAt(payload map[string]any, path ...string) string {
	value, _ := lookup(payload, path...).(string)
	return value
}

// countAt counts the elements of the array at a payload path. An absent member
// and a null one both count as zero. Octavia's worker leaves both collections
// out of every notification, whatever the load balancer holds, and a create has
// to state a size the registered schema accepts, so zero is what a create can
// say.
//
// A value that is not an array is reported as uncountable, the way every other
// unusable value in this file is: the member is left out of the size object, and
// the Reporting API refuses the event against the registered schema rather than
// booking a count nobody reported.
func countAt(payload map[string]any, path ...string) (int, bool) {
	value := lookup(payload, path...)
	if value == nil {
		return 0, true
	}
	elements, ok := value.([]any)
	if !ok {
		return 0, false
	}
	return len(elements), true
}

// numberAt returns the JSON number at a payload path. The literal is kept as it
// arrived, so a quantity still carries every digit the service sent.
func numberAt(payload map[string]any, path ...string) (json.Number, bool) {
	number, ok := lookup(payload, path...).(json.Number)
	return number, ok
}

// maxQuantityDigits and maxQuantityExp bound what a payload number may cost.
// encoding/json validates a number's syntax and nothing about its magnitude, so
// the literal a publisher chose reaches here as it was written. A decimal's
// exponent is what big.Int expands on the first arithmetic the value takes part
// in: 1e2000000000 is 25 bytes on the wire, a valid JSON number, and a
// two-billion-digit integer inside the Add in diskGB or the Div in setQuotient.
// A quantity nova, cinder, or glance reports is far inside both bounds.
const (
	maxQuantityDigits = 40
	maxQuantityExp    = 30
)

// decimalAt reads a payload number as an exact decimal, which is the only form
// a quantity is calculated in. A number past the bounds above is reported as
// absent, the way every other unusable value in this file is: the event still
// goes out, without the member this one would have carried.
func decimalAt(payload map[string]any, path ...string) (decimal.Decimal, bool) {
	number, ok := numberAt(payload, path...)
	if !ok || len(number.String()) > maxQuantityDigits {
		return decimal.Decimal{}, false
	}
	value, err := decimal.NewFromString(number.String())
	if err != nil || value.Exponent() > maxQuantityExp || value.Exponent() < -maxQuantityExp {
		return decimal.Decimal{}, false
	}
	return value, true
}

// setNumber copies a payload number into the size object unchanged. A member
// whose source is absent or of another type is left out rather than defaulted,
// so a size says only what the notification actually reported.
func setNumber(size map[string]any, member string, payload map[string]any, key string) {
	if number, ok := numberAt(payload, key); ok {
		size[member] = number
	}
}

// setString copies a payload string into the size object, under the same rule as
// setNumber.
func setString(size map[string]any, member string, payload map[string]any, key string) {
	if value, ok := lookup(payload, key).(string); ok {
		size[member] = value
	}
}

// setNonEmptyString copies the string at a payload path into the size object
// when it is not empty. The reconciliation adapter books the same members only
// when they are non-empty, and a member only one side books would be drift on
// every sync.
func setNonEmptyString(size map[string]any, member string, payload map[string]any, path ...string) {
	if value := stringAt(payload, path...); value != "" {
		size[member] = value
	}
}

// setQuotient converts a payload number into another unit and stores the result
// as a JSON number literal. Rendering the decimal itself is what keeps the value
// exact through encoding: a quotient of 8192 by 1024 is written as 8 and one of
// 512 by 1024 as 0.5, neither of them rounded on the way.
func setQuotient(size map[string]any, member string, payload map[string]any, key string,
	divisor decimal.Decimal,
) {
	value, ok := decimalAt(payload, key)
	if !ok {
		return
	}
	size[member] = json.Number(money.Div(value, divisor).String())
}
