---
title: OpenStack notification mapping
description: Which oslo notification types the collector records, the Tally event each becomes, and how its state, size and application are read.
quadrant: reference
audience: integrator
---

# OpenStack notification mapping

The OpenStack collector turns oslo notifications into canonical events with a
table. The table is data, the `mappings` literal in
[`internal/providers/openstack/mapping.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/mapping.go),
because oslo names and payload members differ per OpenStack release: adapting
the collector to a deployment is an edit to that literal and to nothing around
it.

A notification whose type the table does not name produces no event. The
collector counts it under `tally_collector_skipped_total`, labelled by the oslo
type, and acknowledges the delivery.

Mapping itself never fails. A payload the table did not understand still becomes
an event, and the Reporting API dead-letters it with the validation reason it
broke. That leaves a record of the notification, where dropping it in the
collector would have been silent.

## The table

The state, the size and the skip columns name the function the entry derives the
value with, which is what to look up in the same file.

<!-- refdoc:begin mapping -->
| Oslo event type | Tally event type | Resource type | State | Size | Resource id | Project id | Skipped when |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `compute.instance.create.end` | `compute.instance.create.end` | `instance` | `vmState` | `instanceSize` | `instance_id` | `tenant_id` | none |
| `compute.instance.delete.end` | `compute.instance.delete.end` | `instance` | none | none | `instance_id` | `tenant_id` | none |
| `compute.instance.finish_resize.end` | `compute.instance.resize.end` | `instance` | `vmState` | `instanceSize` | `instance_id` | `tenant_id` | none |
| `compute.instance.resize.confirm.end` | `compute.instance.resize.confirm.end` | `instance` | `vmState` | `instanceSize` | `instance_id` | `tenant_id` | none |
| `compute.instance.resize.revert.end` | `compute.instance.resize.revert.end` | `instance` | `vmState` | `instanceSize` | `instance_id` | `tenant_id` | none |
| `compute.instance.rebuild.end` | `compute.instance.rebuild.end` | `instance` | `vmState` | `instanceSize` | `instance_id` | `tenant_id` | none |
| `compute.instance.shelve_offload.end` | `compute.instance.shelve` | `instance` | `fixedState("shelved")` | none | `instance_id` | `tenant_id` | none |
| `compute.instance.unshelve.end` | `compute.instance.unshelve` | `instance` | `fixedState("active")` | none | `instance_id` | `tenant_id` | none |
| `compute.instance.power_off.end` | `compute.instance.power_off` | `instance` | `fixedState("shutoff")` | none | `instance_id` | `tenant_id` | none |
| `compute.instance.power_on.end` | `compute.instance.power_on` | `instance` | `fixedState("active")` | none | `instance_id` | `tenant_id` | none |
| `volume.create.end` | `volume.create.end` | `volume` | `fixedState("available")` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `volume.delete.end` | `volume.delete.end` | `volume` | none | none | `volume_id` | `tenant_id` | none |
| `volume.resize.end` | `volume.resize.end` | `volume` | `volumeStatus` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `volume.retype` | `volume.retype` | `volume` | `volumeStatus` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `volume.transfer.accept.end` | `volume.transfer.accept.end` | `volume` | `volumeStatus` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `volume.attach.end` | `volume.attach.end` | `volume` | `volumeStatusOr("in-use")` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `volume.detach.end` | `volume.detach.end` | `volume` | `volumeStatus` | `volumeSize` | `volume_id` | `tenant_id` | none |
| `snapshot.create.end` | `snapshot.create.end` | `volume_snapshot` | `fixedState("available")` | `snapshotSize` | `snapshot_id` | `tenant_id` | none |
| `snapshot.delete.end` | `snapshot.delete.end` | `volume_snapshot` | none | none | `snapshot_id` | `tenant_id` | none |
| `backup.create.end` | `backup.create.end` | `volume_backup` | `fixedState("available")` | `backupSize` | `backup_id` | `tenant_id` | `abortedBackup` |
| `backup.delete.end` | `backup.delete.end` | `volume_backup` | none | none | `backup_id` | `tenant_id` | none |
| `share.create.end` | `share.create.end` | `share` | `fixedState("available")` | `shareSize` | `share_id` | `project_id` | none |
| `share.delete.end` | `share.delete.end` | `share` | none | none | `share_id` | `project_id` | none |
| `share.extend.end` | `share.extend.end` | `share` | `fixedState("available")` | `shareSize` | `share_id` | `project_id` | none |
| `share.shrink.end` | `share.shrink.end` | `share` | `fixedState("available")` | `shareSize` | `share_id` | `project_id` | none |
| `floatingip.create.end` | `floatingip.create.end` | `floating_ip` | `fixedState("active")` | `floatingIPSize` | `floatingip.id` | `floatingip.tenant_id` | none |
| `floatingip.delete.end` | `floatingip.delete.end` | `floating_ip` | none | none | `floatingip_id` | request context | none |
| `image.upload` | `image.create` | `image` | `fixedState("active")` | `imageSize` | `id` | `owner` | none |
| `image.create` | `image.create` | `image` | `fixedState("active")` | `imageSize` | `id` | `owner` | `unsizedImage` |
| `image.delete` | `image.delete` | `image` | none | none | `id` | `owner` | none |
| `octavia.loadbalancer.create.end` | `octavia.loadbalancer.create.end` | `loadbalancer` | `fixedState("active")` | `loadBalancerSize` | `loadbalancer_id` or `id` | `project_id` | none |
| `octavia.loadbalancer.update.end` | `octavia.loadbalancer.update.end` | `loadbalancer` | `fixedState("active")` | none | `loadbalancer_id` or `id` | `project_id` | none |
| `octavia.loadbalancer.delete.end` | `octavia.loadbalancer.delete.end` | `loadbalancer` | none | none | `loadbalancer_id` or `id` | `project_id` | none |
<!-- refdoc:end mapping -->

## Identity

`event_id` is the oslo `message_id`, which is unique per notification and is
what makes a redelivery a duplicate at ingestion rather than a second event. A
notification that carries none is given the deterministic id
`internal/core/ids.DeterministicEventID` derives from the platform, the cloud,
the resource id, the mapped event type and the timestamp.

`platform` is `openstack`, `cloud` is the cloud named by `TALLY_OSC_CLOUD` in
the collector's configuration, and `source` is `collector`.

`payload.provider` carries `oslo_event_type`, the oslo type as it arrived, so an
event that was renamed on the way in is traced back to the notification it came
from.

The owning project is resolved in three steps. The payload path of the entry
wins, because it describes the resource while the request context describes
whoever made the call, and the two differ when an administrator acts on another
project's resource. Where the entry names no path, or the path leads nowhere,
the context project id is taken, and where that is empty the context tenant id
is. An entry with no path at all is the `request context` the table's project id
column names.

The mapping reads the project and does not judge it. An instance or a volume a
service created in its own project, an octavia amphora for instance, is booked
to that project like any other.
[Zero-rate a service project](/how-to/openstack/zero-rate-a-service-project)
bills such a project at zero.

## State rules

`vmState` reads `state` out of the payload and normalizes it: `stopped` becomes
`shutoff`, `shelved_offloaded` becomes `shelved`, and `resized` becomes
`active`. Nova reports a server it resized while stopped as `resized` as well
and keeps it powered off, and neither the payload nor the table tells the two
apart, so such a server is booked `active` until the confirm or the revert
reports it stopped. A state the normalization table has no entry for passes
through as nova reported it, because substituting something known for an
unknown one would hide it, and an absent `state` stays empty.

A collector or a Reporting API up to v0.5.0 records `resized` as nova reports
it. The reconciliation sync normalizes through the same table as the collector,
so while the two run different versions, it books a correction for every
instance it finds waiting for its resize to be confirmed or reverted. The first
sync after both are upgraded corrects the instances an earlier version left at
`resized`; without reconciliation, such an instance keeps `resized` until its
next event. A `resized` state modifier in a pricing model rates only the
intervals an earlier version booked.

`fixedState` reads nothing. The notification type already says what the state
became, so the entry names the value in the table itself.

`volumeStatus` reads `status`. Most events it serves change a volume's size or
its owner rather than its status, and cinder does not always repeat the status
in them, so an absent one falls back to `available`. It serves the detach of a
volume as well, and a detach without a status left the volume usable.

`volumeStatusOr("in-use")` reads `status` the same way and falls back to
`in-use`. It serves the attach of a volume: an attach that reports no status
still attached the volume.

## Size builders

A builder returns a size object even where it can read nothing, so a create says
"this is the size" rather than "the size did not change". A member whose source
is absent, out of bounds, or of another type is left out of the object rather
than defaulted, and the Reporting API then refuses the event against the
registered size schema rather than booking a value nobody reported.

`instanceSize` reads `vcpus` into `vcpus`, `memory_mb` divided by 1024 into
`ram_gb`, `root_gb` plus `ephemeral_gb` into `disk_gb`, `instance_type` into
`flavor`, and the image the instance runs into `image_id`. Either disk member
may be absent and counts as zero then, an instance without ephemeral storage
reports no `ephemeral_gb`, and a payload naming neither leaves `disk_gb` out
altogether.

Nova's payload carries no bare image id. It renders the image reference of the
instance into `image_ref_url` as a glance URL ending in `/images/<id>`, or as
the bare id when it finds no glance endpoint, and `instanceSize` books the text
after the last `/`. A server booted from a volume has an empty image reference,
so its URL ends in `/`. That value, an empty one, an absent one, and one that is
not a string all leave `image_id` out. The image of a server booted from a
volume reaches Tally through reconciliation alone, which reads it off the root
volume, as
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud)
explains. Until the first sync after its creation such an instance is reported
under no image. Every later event that books its size, a resize for example,
books it without `image_id` again, so the image the sync booked is dropped until
the next sync books it again. `GET /api/v1/projects/{id}/images` credits that
time to the image the instance ran before.

`volumeSize` reads `size` into `size_gb` and `volume_type` into `type`. Cinder
reports the volume type's id in `volume_type`, on a retype the id of the type
the volume was moved to, so one builder serves every volume event. The collector
sends the id as it reads. The Reporting API replaces it with the type's name at
ingest once a reconciliation run stored the cloud's types, as
[Size names](/reference/formats/canonical-event#size-names) states.

`imageSize` reads `size`, which glance reports in bytes, divided by 1073741824
into `size_gb`. It copies `name` into `name`, and `os_distro` and `os_version`
out of the `properties` object into members of the same name. Glance names the
image at the top level of its payload and lists the extra properties of the
image under `properties`. Each of the three is copied only when it is a
non-empty string, which is the rule the reconciliation adapter follows too: a
member only one side books would be drift on every sync. A `properties` that is
absent or not an object leaves both OS members out.

Glance's `image.update` has no entry. A rename reaches Tally through the next
sync, which counts it under `action="refreshed"`. Mapping the update would book
a rename sooner, but glance sends it on every save of an image, the saves around
an upload included, and an update ordered before the `image.upload` that books
the image would start its history without a create.

A collector up to v0.9.0 books neither `image_id` on an instance nor `name`,
`os_distro` and `os_version` on an image. No stored event is rewritten, so the
events it booked keep the sizes they have. The first sync after the upgrade
books the members on every resource that has them, as a `sync.update` dated at
the sync's own instant, and counts each such correction under
`action="refreshed"`: no notification carries the image members, and the
adapter reports `image_id` as a member an older collector did not book, which
the stored size of an instance does not hold. The time before that sync is
reported under no image. The correction changes the size of every instance and
every image, so the fold opens an interval at its instant, and the billing
period that holds it rates each of these resources as two records, each rounded
on its own. A later rename of an image splits its record the same way, and so
does the sync that books the image of an instance booted from a volume again
after a resize.

Before the upgrade, read `GET /api/v1/resource-types/openstack/instance` and
`GET /api/v1/resource-types/openstack/image`. The shipped schemas admit members
they do not list, but the seed keeps a schema an operator registered before it.
A registered schema with `additionalProperties: false` has to list `image_id`,
or `name`, `os_distro` and `os_version`, first. Otherwise the Reporting API
refuses every event and every sync correction of that type against it.

Upgrade the Reporting API, whose reconciliation adapter reads the members,
before the collectors: a newer collector beside an older adapter books the image
on every event, and every sync drops it again and counts that under
`action="updated"`. To go back, roll the collectors back first and then the
Reporting API. The older adapter observes no image and no image name, so its
first sync writes a `sync.update` that drops them from every instance and every
image, and counts each under `action="updated"`. That fires
`TallyReconciliationDriftHigh` on a cloud with more than 50 of them, so silence
the alert for that run. The corrections stay in the event log: after a later
upgrade, the time from that sync to the first sync after the upgrade is reported
under no image.

`floatingIPSize` reads `floatingip.floating_ip_address` and records which
protocol it is an address of under `ip_version`. An address that is absent or
unreadable counts as version 4, which is what a deployment allocates unless it
says otherwise, and a skipped event would cost the address its whole billing
record.

`snapshotSize` reads `volume_size` into `size_gb`, which is the size the volume
had when the snapshot was taken. `backupSize` reads `size` into `size_gb` and
sets `type` to `incremental` when `parent_id` is a non-empty string and to
`full` otherwise, so a `parent_id` that is null, empty, or not a string books a
full backup. A payload without the size still books the `type`.

`shareSize` reads `size` into `size_gb`, the provisioned size of a file share,
and `share_type` into `type` when it is a non-empty string, so a payload whose
`share_type` is absent, empty, null or not a string books a share without a
type. A payload without the size still books the `type`.

`loadBalancerSize` serves the create alone. It counts the elements of the
`listeners` and the `pools` arrays, and an absent member and a null one both
count as zero. The dictionary octavia's worker publishes names neither, whatever
the load balancer holds, so a create books `{"listeners": 0, "pools": 0}`. A
member that is not an array is left out.

## The application

`setApplication` in the same file reads `payload.application` once the table
mapped a notification. It stands outside the table because the key it reads
belongs to the deployment rather than to a notification type:
`TALLY_OSC_APPLICATION_KEY` names it, and without one no event carries the
member. It serves the instances and the volumes, and it leaves a delete alone.
A snapshot, a backup, an image, a floating IP address and a load balancer name
no application, so they are reported under `untagged`. So does a share: manila's
notification carries no metadata.

The value comes out of the payload's `metadata`. Nova publishes it as an object,
cinder as a list of objects that hold one `key` and its `value` each, and both
shapes are read for both types. The key is matched exactly, case included.

| `metadata` in the notification | `payload.application` |
| --- | --- |
| holds the key with a string | that string |
| can be read and does not hold the key, or holds it with a value that is no string | the empty string, which means the resource carries no such tag |
| is absent, or is neither an object nor a list | left out, which means unchanged |

An element of cinder's list that is not an object is skipped. NUL characters are
removed from the value, because the database stores none and the Reporting API
refuses an event that holds one. A sync removes them as well.

No notification the table books announces a changed tag on its own. The change
reaches Tally with the next mapped notification of the resource or with the next
sync, whichever comes first. The sync dates it at its own instant and counts it
under `action="refreshed"`, as
[how reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud#what-a-run-counts-as-refreshed)
explains.
[Report cost by application](/how-to/openstack/report-cost-by-application) sets
the key up.

## Skipped notifications

`unsizedImage` skips an `image.create` whose payload carries no `size`, or a
size that is not positive. Glance creates an image before its bits are uploaded,
and the `image.upload` that follows carries the real size and is the
notification the image is booked from. Both types map to the Tally event
`image.create`.

Octavia publishes the load balancer dictionary the controller carried through
the flow that finished, and two shapes of it are in circulation. The one the
worker passes between its own tasks names the load balancer `loadbalancer_id`
and carries no status at all; the one octavia's admin guide records names it
`id` and repeats `provisioning_status`. The three octavia entries read
`loadbalancer_id` and fall back to `id`, and the fallback is consulted only once
the first path came back empty, so a payload carrying both spellings is read
from the first.

The state of the octavia create and update is fixed at `active` rather than read
from the payload, because both are sent by the task that follows the one marking
the load balancer active. The delete carries no state, as every delete does.

`abortedBackup` skips a `backup.create.end` whose `status` is `deleting` or
`deleted`. Cinder sends it for a backup whose creation a delete aborted, and it
can arrive after the backup's `backup.delete.end`, where booking it would bring
a deleted backup back.

Keystone's `identity.project.created` and `identity.project.updated` map to no
event. A collector with `TALLY_OSC_REFRESH_PROJECTS=true` passes the project
their `resource_info` names on to the Reporting API instead, and counts it on
`tally_collector_project_refreshes_total` rather than as consumed or skipped;
one without `resource_info` is counted as skipped. Without the switch both are
skipped, and `identity.project.deleted` is skipped either way.

## The size of a load balancer

Octavia publishes a load balancer without its collections. The create, the
update and the delete carry the dictionary of the flow that finished
([`notification_tasks.py`](https://github.com/openstack/octavia/blob/d3a882b734cdcc176301c77e20cac9f7720451b0/octavia/controller/worker/v2/tasks/notification_tasks.py#L31-L40)),
and octavia-lib's `to_dict` leaves out every member that is a list
([`data_models.py`](https://github.com/openstack/octavia-lib/blob/0444975bf3cf6c5eca7d191d5c672df75ba4970f/octavia_lib/api/drivers/data_models.py#L60-L68)),
so neither `listeners` nor `pools` is in any of the three, whatever the load
balancer holds. The same holds on 2025.1, 2026.2 and master. The update
therefore states no size, and the create states zero of both. Octavia sends
nothing at all when a listener or a pool is added or removed.

The counts reach Tally through reconciliation alone. A sync of a cloud whose
entry sets `include_octavia` reads them off the API and books them as a
`sync.update` dated at the sync's own instant, so the time between the change
and that sync is booked at the earlier counts. Without such a sync every load
balancer stays at zero of both. A correction whose whole difference lies in the
two counts counts in `tally_sync_resources_reconciled_total` under
`action="refreshed"` rather than `action="updated"`, because no notification
could have carried it.
[How reconciliation observes a cloud](/explanation/how-reconciliation-observes-a-cloud)
explains the sync, and [reconcile a cloud](/how-to/openstack/reconcile-a-cloud)
sets it up.

A sync can run ahead of the collector, while the collector works off a backlog
or restarts. It then books a load balancer the collector has not delivered yet
as a `sync.create` with the counts it reads, dated at the `created_at` the API
reports. The collector's create follows it: octavia dates the create at the end
of its flow, no earlier than `created_at`, and the fold orders the events of
one instant by when they were received. The create's zero counts are then the
current ones, and the load balancer is booked at zero of both from the create's
instant until the next sync books a `sync.update`.

A collector up to v0.5.0 books `{"listeners": 0, "pools": 0}` on every
`octavia.loadbalancer.update.end`, which resets a count a sync booked until the
next sync books it again. Upgrading the collector ends that, and the intervals
already booked at zero stay as they are.

## The resize sequence

The table books two notifications of every resize or cold migration: the
destination's `compute.instance.finish_resize.end`, and the
`compute.instance.resize.confirm.end` or `compute.instance.resize.revert.end`
that ends it.

`compute.instance.resize.end` comes from the source host before the destination
applies the new flavor, so it carries the flavor the instance is leaving. The
table has no entry for it, and the collector counts it under
`tally_collector_skipped_total`.

`compute.instance.finish_resize.end` carries the new flavor and `vm_state`
`resized`. It is booked as `compute.instance.resize.end` with the state
`active`.

`compute.instance.resize.confirm.end` repeats the new flavor, and
`compute.instance.resize.revert.end` carries the flavor the instance went back
to. Each is booked under its own name with the state nova set, `active` or
`stopped`, which `vmState` records as `active` or `shutoff`. Nova confirms a
resize on its own only when `resize_confirm_window` is set; its default of 0
leaves the instance in `resized` until the user confirms or reverts.

## The rebuild of an instance

The table books `compute.instance.rebuild.end` under its own name, with the
state `vmState` reads and the size `instanceSize` reads. Nova sends
`compute.instance.exists` and then `compute.instance.rebuild.start` while the
instance still names the image it is leaving, and sends the `.end` once the
instance names the image it now runs, so the `.end` is the notification whose
`image_ref_url` names the new image. The table has no entry for the other two,
and the collector counts them under `tally_collector_skipped_total`.

The type names no `create` or `delete` segment, so the projection folds it as an
update. A rebuild onto another image changes the size and opens an interval of
its own. An evacuation sends the same pair of notifications with the image
unchanged. For a server booted from an image its `.end` opens no interval. For a
server booted from a volume it books a size without the `image_id` a sync
booked, as a resize does.

## The bare-metal servers

Nova announces a bare-metal server with the notifications of an instance, and
none of them says what the flavor it names stands for. The table therefore maps
them to `instance`, and the collector sends them under it. The Reporting API
moves an event of such a server to `baremetal_server` when it arrives, by the
bare-metal flavors a sync read from nova
([type rules](/reference/formats/canonical-event#type-rules)). The state, the
application and the size stay the ones the mapping read, and the size gains
`type`, the name of the flavor. `payload.provider.resource_type_as_reported`
holds the `instance` the event arrived under.

A cloud nothing reconciles has no such flavors stored, and neither has one whose
[clouds file entry](/reference/configuration/clouds-file#the-openstack-adapter)
does not set `include_baremetal`. Its bare-metal servers are booked as
instances.

## The attach and the detach of a volume

The table books the `.end` of every attach and every detach of a volume, so a
volume is booked `in-use` or `available` at the instant cinder changes it.

Cinder sends `volume.attach.end` from `AttachmentsController.complete` in
[`cinder/api/v3/attachments.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/api/v3/attachments.py#L289-L305),
right after it sets the volume `in-use`, and from the legacy
`VolumeManager.attach_volume` in
[`cinder/volume/manager.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1476-L1482)
after `finish_attach`. It sends `volume.detach.end` from `API.attachment_delete`
in
[`cinder/volume/api.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/api.py#L2663-L2693)
after `finish_detach`, and from the legacy `VolumeManager.detach_volume` in
[`cinder/volume/manager.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1572-L1573)
after `finish_detach`. `VolumeManager.attachment_update` sends only
`volume.attach.start`.

Both carry cinder's whole usage payload,
[`_usage_from_volume`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/volume_utils.py#L93-L134),
and its `status` is the one cinder set before it notified: `in-use` after an
attach, and after a detach `available`, or `in-use` while another attachment of
a multiattach volume remains. The attach reads it with
`volumeStatusOr("in-use")` and the detach with `volumeStatus`, so an absent
status falls back to `in-use` on the attach and to `available` on the detach.
The size is read with `volumeSize`, as on every other volume event, and an
attach or a detach whose payload lacks `size` is dead-lettered with a
`size_schema` reason, as every volume event is.

The payload also carries `volume_attachment`, the list of the volume's
attachments, and on a real cloud its records hold `connection_info` with the
storage backend's credentials. The mapping reads nothing of that list, so none
of it reaches an event.

The `.start` halves report `reserved`, `attaching` or `detaching`, and the table
has no entry for them: cinder sends the `.end` for every attach and detach that
finishes. The collector counts them under `tally_collector_skipped_total`.

Both `.end` types keep their oslo names. Neither names a `create` or a `delete`
segment, so the projection folds them as updates. A collector up to v0.6.0
skips both and books a volume `available` from its create until the next
billable notification about it or a sync corrects it; the intervals it booked
stay as they are.

## The snapshots and the backups of a volume

The table books the `.end` of the create and of the delete of a volume snapshot
and of a volume backup, so each is billed by its size from the instant cinder
finished creating it to the instant cinder finished deleting it. They are the
resource types `volume_snapshot` and `volume_backup`, and a statement lists them
apart from `volume`.

Cinder sends `snapshot.create.end` and `snapshot.delete.end` from
`VolumeManager.create_snapshot` and `VolumeManager.delete_snapshot` in
[`cinder/volume/manager.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1307)
([delete](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/manager.py#L1386)),
and `backup.create.end` and `backup.delete.end` from `BackupManager.create_backup`
and `BackupManager.delete_backup` in
[`cinder/backup/manager.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L603-L619)
([delete](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L963)).
Both publish on the exchange cinder's volume notifications use. The payloads
are built by `_usage_from_snapshot` and `_usage_from_backup` in
[`cinder/volume/volume_utils.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/volume_utils.py#L137-L221).

The size is the provisioned size, the only figure cinder reports. A snapshot
carries the size its volume had when it was taken, and a backup carries its
volume's size, an incremental backup included
([`cinder/backup/manager.py`](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/manager.py#L608)).
Neither payload states the bytes a copy occupies. The backup payload has no
`is_incremental` member either, so the mapping reads a backup that names a
parent as incremental. A price list tells the two apart through
`type_modifiers`.

The create is booked `available` whatever status the payload names, the way
`volume.create.end` is. A reconciliation run books cinder's status as it reads,
so a snapshot or a backup that failed is observed in the state `error`.

The snapshots nova takes of a volume-backed server are cinder snapshots like
any other. Cinder announces them with the project that took them, so they are
booked by these entries with no handling of their own.

`snapshot.revert.*`, `backup.restore.*`, `backup.reset_status.end`, every
`.start` half, and the manage and unmanage operations have no entry. They
change neither the size nor the owner, and a sync settles the state and the
existence they change. A snapshot that moved with a transferred volume changes
its owner through the next sync alone, because cinder sends no snapshot
notification for a transfer.

No recorded sample of these four notifications exists in this repository. The
golden fixtures under `internal/providers/openstack/testdata/golden/` are
written from cinder's payload builders at commit
`b5de51c977077ee767cb4937f7b2d256382f7ed3`, and a payload recorded from a
deployment replaces a fixture once one is available.

## The shares of a project

The table books the `.end` of the create, the extend, the shrink and the delete
of a manila file share, so a share is billed by its size from the instant
manila finished creating it to the instant manila finished deleting it, and at
each size for the time it held it. It is the resource type `share`, and a
statement lists it apart from `volume`.

Manila sends the four from `ShareManager` in `manila/share/manager.py`: the
create once the share instance is available
([create](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L2443-L2444)),
the delete once the instance is gone
([delete](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L3914-L3915)),
and the extend and the shrink once the share holds its new size
([extend](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L5059-L5060),
[shrink](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L5164-L5165)).
Manila sets no `control_exchange`, so they arrive on oslo's default,
`openstack`, the exchange cinder publishes on. The payload is built by
`_usage_from_share` in
[`manila/share/utils.py`](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/utils.py#L114-L152).

The size is the provisioned size in GiB, the only figure the payload states.
`share.consumed.size`, which some drivers send with the bytes in use, has no
entry. `share_type` names the share type, and a price list tells the types
apart through `type_modifiers`. Manila puts it into the payload from 2023.2 on
([the change](https://github.com/openstack/manila/commit/94b71a5faf)); an older
manila names none, and the first sync books the type.

The state is fixed at `available` rather than read. The payload's `status` is
the one of the share instance as manila read it before the operation,
`creating`, `extending` or `shrinking`, and manila has set the share available
by the time it notifies. A reconciliation run books manila's status as it
reads, so a share that failed is observed in the state `error`.

A host-assisted migration creates a second share instance and deletes the
first, and manila sends a `share.create.end` and later a `share.delete.end`
with the share's own id for them
([the create](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L1762),
[the delete](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/manager.py#L2070)).
The payload names no share instance, so the two cannot be told from a real
create and a real delete. The delete is booked, and the share is unbilled until
the next sync books it created again.

Every `.start` half has no entry, and neither do a soft delete into manila's
recycle bin and a restore out of it, for which manila sends nothing. A sync
lists the recycle bin, so a share there is billed until manila deletes it.

No recorded sample of these four notifications exists in this repository. The
golden fixtures under `internal/providers/openstack/testdata/golden/` are
written from manila's payload builder at commit
`415064aa991b1382ddebed47fa6028c96f4b0e3f`, and a payload recorded from a
deployment replaces a fixture once one is available.

## See also

The [canonical event](/reference/formats/canonical-event) page states the shape
the mapped events take and the size schemas they are validated against. The
[tally-openstack-collector](/reference/command-line/tally-openstack-collector)
page states how the collector is run.
