---
title: The simulated OpenStack world
description: What the simulator renders, why the month is deterministic, and why the noise catalogue is generated beside the notifications that get billed.
quadrant: explanation
audience: all
---

# The simulated OpenStack world

The simulator is one binary that puts a month of oslo.messaging notifications on
a RabbitMQ broker the way nova, cinder, neutron, glance, octavia, keystone,
designate, and barbican put them there.
[The collector](/explanation/how-the-collector-consumes-a-bus) consumes them
unmodified, off its ordinary `tally-notifications` queue, so a month of usage
reaches Tally with no OpenStack deployment behind it. This page is what the
month is made of and why it is made that way. The command lines, the flags and
the file formats are on
[the `tally-openstack-simulator` reference page](/reference/command-line/tally-openstack-simulator),
and the procedures are in
[run a month](/how-to/simulator/run-a-month),
[replay a recorded month](/how-to/simulator/replay-a-recorded-month),
[compare an export](/how-to/simulator/compare-an-export),
[switch on faults](/how-to/simulator/switch-on-faults),
[reconcile the simulated cloud](/how-to/simulator/reconcile-the-simulated-cloud)
and
[register simulated projects](/how-to/simulator/register-simulated-projects).

## The world and the workload

The simulated cloud has three classic projects, two Gardener projects on two
tenants, one CI tenant, and one external network. It is small on purpose: what
a run has to cover is every notification type and every shape of resource life,
not a realistic tenant count. Every tenant of it is addressed by its id alone:
no notification, payload, or log line of a month carries a tenant name.

Each tenant works on a network of its own. The classic tenants' networks are
`192.168.<n>.0/24`, they pre-exist the month, and neutron announces nothing
about them. The CI tenant's `10.100.0.0/24` with its router is built at the
start of the month, and every shoot carries a `10.250.<index>.0/24`, the range
that shoot's VIP addresses lie in. The Gardener and the CI tenants are created
in keystone at the month start; the classic tenants are there before the first
transition. Each Gardener project holds one designate zone its shoots publish
their records into, `alpha.<cloud>.example.` and `beta.<cloud>.example.`.

The flavor catalog holds four entries: `m1.small` with 1 vCPU, 2048 MB of
memory, and a 20 GB root disk; `m1.medium` with 2, 4096, and 40; `m1.large`
with 4, 8192, and 40 GB root plus 40 GB ephemeral; `m1.xlarge` with 8, 16384,
and 160. `m1.large` is the only one with ephemeral disk, and the first instance
of every project runs on it, so every month exercises the mapping's sum of root
and ephemeral disk. Beside the catalog stands `c1.large` with 4 vCPUs, 8192 MB
of memory, and no root disk. It is the flavor of a worker that boots from a
volume: a server reports the root disk of its flavor whether it boots from one
or not, so a flavor without root disk keeps the root volume from being billed
twice, once as disk and once as volume. `bm1.gpu` stands beside the catalog as
well, with 64 vCPUs, 524288 MB of memory, and a 960 GB root disk. It is the
flavor of the bare-metal servers, and the only one of the world with extra
specs.

A volume carries one of the types `ssd`, `hdd`, and `standard`. The first two
appear under `type_modifiers` in `pricing/2026-03.yaml` and `standard` does
not, so a month prices both paths. The fake OpenStack API lists the three under
fixed ids, so a sync of the simulated cloud stores their names the way it does
on a real one. The simulated notifications carry the name in `volume_type`,
where cinder sends the id: a month is ingested without a sync before its first
notification, and volumes booked under ids would match neither the oracle nor
the totals the tutorials state. A persistent volume claim is created with
10, 20, or 50 GB, and the root volume of a worker that boots from one is 50 GB
of `ssd`. Image sizes are drawn at quarter-gibibyte steps from 1 GiB to 4 GiB,
which keeps the mapping's division into gibibytes on exact decimals.

Instances run on `compute-01` to `compute-04` and keep the host they were
created on. The bare-metal servers are reported by `compute-ironic-01`. Cinder
publishes as `storage-01@ceph`, its snapshots as `snapshot.storage-01@ceph` and
its backups as `backup.storage-01`, manila as `share.storage-01@cephfs`, neutron
as `neutron-01`, and glance as `glance-01`. The services of the noise catalogue
publish as `scheduler.controller-01`, `api.controller-01` (nova-api is what
sends the keypair notifications), `identity.keystone-01`,
`central.designate-01`, and `barbican.barbican-01`. Floating addresses come from
`203.0.113.0/24`, the documentation range of RFC 5737, drawn as a permutation so
that no address is handed out twice inside a month.

Every classic project gets:

- two images, each announced by an unsized `image.create` and uploaded 30 to
  120 seconds later by an `image.upload`. The second image is deleted in the
  last week of the month.
- four instances, created within the first six hours, each with one to three
  power cycles. A resize always falls on the first instance and on any other
  with probability 1/2; a shelve always on the second and on any other with
  probability 1/3. Ten minutes after nova finished a resize, the user decides:
  the first instance's resize is reverted in the first classic project and
  confirmed in the other two, and every other resize is confirmed. The first
  instance is deleted in the last ten days of the month, together with its
  floating IP and its volumes.
- one or two volumes per instance. The second instance's first volume always
  resizes and retypes.
- one floating IP per instance. The third instance's is released mid-month,
  while the instance behind it lives on.
- one spare volume, transferred to the next project.
- two snapshots and two backups. The first instance's first volume is
  snapshotted one to two days into the month and the snapshot deleted 12 to 13
  days in, before the volume is. The same volume takes a full backup two to
  three days in, which outlives the volume, and an incremental backup on top of
  it eight to nine days in, deleted 15 to 16 days in. The spare volume is
  snapshotted 20 to 21 days in by the project it went to, and that snapshot
  outlives the month. Every copy takes the size its volume holds.
- two NFS file shares on `storage-01@cephfs#cephfs`. `data`, of the share type
  `default`, is created at 100 GB one to two days into the month, extended to
  200 GB nine to ten days in and shrunk to 150 GB 17 to 18 days in, and
  outlives the month. `scratch`, of the share type `replicated`, is created at
  50 GB three to four days in and deleted 20 to 21 days in.
- two bare-metal servers on `bm1.gpu`. `gpu-01` is created two to three days
  into the month, powered off 12 to 13 days in and on again 13 to 14 days in,
  and outlives the month. `gpu-02` is created five to six days in and deleted 22
  to 23 days in.
- two buckets in the object gateway, which no notification announces. `assets` is
  created at 50 to 100 GiB one to two days into the month, grows by 0.25 to 5 GiB
  at one instant of every following day, and outlives the month. `exports` is
  created at 20 to 40 GiB three to four days in, emptied 15 to 16 days in and
  deleted 22 to 23 days in.

### The Gardener projects

Two Gardener projects run their shoots on two OpenStack tenants. Nothing of the
Kubernetes side is rendered: what the simulator generates is what the platform
underneath a shoot creates in OpenStack, the workers of the machine controller,
the volumes of the CSI driver, and the load balancers of the cloud controller.
Each tenant uploads one image, `gardenlinux-1592.4`, in the first half hour of
the month and never deletes it, because the fleet that boots from it is created
and destroyed all month long. The project names below reach a notification
through the technical ids of the shoots, `shoot--alpha--api-prod` and the like,
and the tenants they run on carry no name of their own.

`alpha` runs on a tenant of its own with two shoots:

- `api-prod` on `m1.xlarge`, booted from the tenant image, created in the first
  hours of the month and alive through it. It rolls its workers once on a
  working day between 8 and 20 days into the month, takes a second load
  balancer between 3 and 20 days in, and a third listener on its first balancer
  between 5 and 25 days in.
- `api-dev` on `c1.large` from a 50 GB root volume, created in the first hours
  as well. It hibernates at 19:00 of every day it is awake and wakes at 07:00
  of every working day. Half the seeds give it a second load balancer.

`beta` runs on the other tenant with one shoot: `batch` on `m1.large`, created
in the working hours of a day between 2 and 8 days into the month and torn down
in the working hours of one between 18 and 27 days in.

A shoot's life renders:

- three or four workers, booted seconds apart. A worker that boots from a
  volume reports its `volume.create.end` 5 to 15 seconds before its
  `compute.instance.create.end` and carries an empty `image_ref_url`.
- two or three claims, each of them a `volume.create.end`. On a working day a
  claim is added with probability 1/3, one is doubled with probability 1/4 (at
  most twice per claim), and one is deleted with probability 1/5, never the
  first one.
- an autoscaler that adds one or two workers in the morning and gives them back
  in the evening of every working day the shoot is fully alive.
- a rolling update that boots a replacement and deletes the worker it replaces
  minutes later.
- hibernation, which deletes every worker and its root volume and keeps the
  claims, the balancers, and their addresses.
- a tear-down in the order the resources depend on each other: the address,
  the balancer with its VIP port and its certificate, the workers, the claims,
  and the infrastructure underneath them.

A load balancer renders three notifications. `octavia.loadbalancer.create.end`
is followed by a `floatingip.create.end` that gives its VIP port an address
and, one to five minutes later, by an `octavia.loadbalancer.update.end`, the
cloud controller's update of the balancer once the service's listeners and
pools are attached. None of the three names a listener or a pool, because
octavia publishes the dictionary its worker carries without the balancer's
collections. The balancer holds them from the instant of that update, and the
fake API reports them. The address of a balancer is associated from the moment
it is allocated: it names its `port_id`, its `fixed_ip_address`, and its
`router_id`, and its status is `ACTIVE`. The classic tenants' addresses are
allocated unassociated instead, with the three members `null` and the status
`DOWN`. The fake API lists each address with the three members its create
named, and lists the routers and ports the month's notifications left standing,
so a sync that observes the network finds the classic tenants' addresses
unbound and a balancer's address on a port nothing measures. Every octavia
notification carries a `publisher_id` of `null`, the way the recorded samples
do.

The names are the shapes Gardener's OpenStack extension and the
machine-controller-manager give the resources they create: the technical id
`shoot--<project>--<shoot>`, a worker
`<technical id>-worker-z1-<5 hex>-<5 hex>`, a root volume named after the
worker it carries, a claim `<technical id>-dynamic-pvc-<volume id>`, a load
balancer `kube_service_<technical id>_<namespace>_<service>`, and a keypair
`<technical id>-ssh-publickey`. They are cosmetic: nothing is metered by a name.

Gardener builds a shoot's infrastructure before its first worker boots: the
network with its subnet, the router out of it and the interface that puts the
router on the subnet, the security group with the two rules of a worker pool,
the keypair the workers are reachable under, and the record set the API server
answers on, `api.<shoot>.<project>.<cloud>.example.`. The first load balancer of
a shoot adds the ingress record `*.ingress.<shoot>.<project>.<cloud>.example.`,
and a balancer with an `https` listener holds its certificate in barbican as a
secret and a container. The tear-down gives all of it back in the order the
resources depend on each other and ends on the `network.delete.end`, after which
nothing of the shoot is emitted. "The noise" below holds those sequences with
the second each of their notifications falls on.

### The CI tenant

The CI tenant uploads the image `ubuntu-24.04-ci` and boots runners on every
Monday to Friday of the month: 4 to 8 bursts of 2 to 5 runners each, the
runners of one burst 1 to 3 seconds apart. A runner runs on `m1.small` or
`m1.medium`, is called `runner-<8 hex>`, and is deleted 3 to 40 minutes after
its create. It holds no volume and no address.

### The profile

The Gardener and the CI workload draw their instants on a working-week profile.
Every hour of the period carries a weight: 10 for a Monday to Friday between
07:00 and 19:00 UTC, 3 for 05:00 to 07:00 and 19:00 to 23:00 of those days, and
1 for every other hour, the nights and the weekends. What a machine drives (a
scale-up, the claim activity, a CI burst) is drawn on those weights. What
somebody triggers (a shoot's creation and its deletion, the rolling update day,
a second balancer, a listener) falls on the working hours alone.

The working days are the Mondays to Fridays of the real calendar of the
simulated period: July 2026 begins on a Wednesday and has 23 of them. The
profile follows that calendar rather than a synthetic one, which is the author's
decision of 2026-08-29. The consequence is that the same seed run over another
month keeps the classic tenants at their offsets from the month start and moves
the shoot and the CI activity onto that month's working days.

### The network a sync lists

The fake API serves neutron's floating IP, router and port listings at the
clock's instant, out of the notifications of the month, and adds no draw of its
own. A sync of a cloud that sets `observe_network` stores what follows from the
workloads above:

- The classic tenants' addresses are allocated without a port and stay so.
  Their networks pre-exist the month and are never announced, so those tenants
  hold no router.
- A balancer's address is bound to the balancer's VIP port, which belongs to no
  instance, so nothing measures its traffic.
- A shoot's router has the shoot's workers behind it, and the CI tenant's
  router the runners alive at the sync's instant.

[The drill on a dev cluster](/how-to/observability/report-network-usage#drill-the-report-on-a-dev-cluster)
measures the month once it holds and syncs once more at `period_to`, the
midnight that begins a Saturday in July 2026. For a month that ended longer
than `min_days` ago, the report then reads:

- the classic tenants' addresses `unbound` and the balancers' addresses
  `unmeasured`.
- the `api-prod` router `used`. Its workers live through the month, and in
  their busiest hours they reach the dev overlay's threshold of 2,097,152 bytes
  per second, which the classic servers and the CI runners never do.
- the `api-dev` router and the CI router `unmeasured`. At that instant
  `api-dev` hibernates and no runner is alive, so both are bound with nothing
  behind them, and none of July's days is recent enough to count as measured.
  While the month ended less than `min_days` ago, the two read `silent`
  instead.

## The noise

Beside the 32 types the mapping knows, a month renders 71 the collector bills
nothing for. They are what a real bus carries around every billable transition:
the scheduler's placement decisions, the ports of every server, the networks,
subnets, routers and security groups underneath them, the keypairs, keystone's
authentications, designate's zones and record sets, barbican's audit records,
the `.start` half of every step that has one, the attach and the detach of a
volume among them, and the `compute.instance.resize.end` the source host of a
resize sends.
The collector receives all of them and counts each as skipped, so a month
without them is a month whose skip counters stay at zero and whose ratio of
billable to received says nothing.

Three rules hold for the whole catalogue.

It is never billable. The collector's mapping claims nothing for any of these
types, and `WriteEvents` refuses a transition that is marked billable and mapped
to nothing, which is what `TestEveryBillableTransitionMapsToAnEvent` holds a
month to.

It takes no draw from the shape stream and no identifier from the identifier
stream. Every noise instant is a fixed offset in whole seconds from the billable
instant it belongs to, and every identifier comes from a third generator, the
noise identifier stream, salted with the cloud and the month the way the
identifier stream is. The billable transitions of a seed, a period, and a cloud
therefore keep every instant, id, and payload they had without the catalogue,
message ids aside. The one exception is the attachment record a billable
`volume.attach.end` carries: its id comes from the noise identifier stream, and
the mapping reads nothing of it.

It is rendered by
[`noise.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/simulator/noise.go) and by nothing
else, so what a month is billed for and what it merely carries stay two things a
reader can tell apart.

### A boot and a delete

A boot is ten notifications before the create the collector books, at these
distances from it in seconds. The scheduler picks the host and answers,
`scheduler.select_destinations.start` at -25 and its `.end` at -24. Nova
announces the server at -20 with `compute.instance.create.start` and reports its
progress through three `compute.instance.update` at -15, -10, and -5: scheduling
to networking, networking to block_device_mapping, and block_device_mapping to
spawning. Neutron creates the port the server holds its address on,
`port.create.start` at -17 with its `.end` at -16, and binds it to the compute,
`port.update.start` at -12 with its `.end` at -11. The billable
`compute.instance.create.end` comes last, because it is what the server is
billed from.

A delete opens with a `compute.instance.update` to the deleting task at -5. The
pre-delete `compute.instance.exists` at -4 reports what the server used on the
day so far, `compute.instance.delete.start` at -3 and the shutdown around it,
`.start` at -2 and `.end` at -1, tear it down, and the billable
`compute.instance.delete.end` follows. Neutron releases the port afterwards,
`port.delete.start` at +1 with its `.end` at +2, and cinder detaches every
volume the server still held, `volume.detach.start` at +3 with its `.end` at
+4. The collector books that `.end`, so the volume is `available` from there
on.

### The daily audits

`compute.instance.exists` is nova's periodic existence audit. Every instance
that existed during a calendar day of the month is reported at the following
midnight with an audit over that day, which is what a deployment gets from
`instance_usage_audit_period = day`. The default nova ships is the month, and a
monthly period would put no audit inside the simulated month at all, because the
first one falls on the midnight that ends it. An hourly period would put
twenty-four times as many lines on the bus for the same single type.

An audit sits at the midnight itself and is pushed on by whole seconds while the
instance already reports a transition at that second, which keeps two
notifications about one resource a second apart. An instance created and deleted
between two midnights is audited once, at the midnight that follows. What an
audit repeats is the instance as it stands: a resize moves the flavor over, a
revert moves it back, and every `.end` moves the state over.

### The paired steps

Nine steps send a `.start` five seconds before their `.end`:
`compute.instance.power_off`, `compute.instance.power_on`,
`compute.instance.resize`, `compute.instance.finish_resize`,
`compute.instance.resize.confirm`, `compute.instance.resize.revert`,
`compute.instance.shelve_offload`, `compute.instance.unshelve`, and
`volume.resize`. The collector books every one of those `.end`s except
`compute.instance.resize.end`, which still carries the flavor the server is
leaving. Every notification of a resize carries the `image_ref_url` of the
create, because a resize keeps the image. `volume.transfer.accept.start` comes one second before its `.end`. That
the catalogue carries both halves of every such step is the author's decision of
2026-08-30.

### The bare-metal servers

Nova announces a bare-metal server with the notifications of an instance, so the
two servers of a project add no type to the month. A create is announced by
`compute.instance.create.start` 20 seconds before its `.end`, and a power-off, a
power-on and a delete by their `.start` five seconds before theirs. The boot of
an instance is not repeated around them: the month carries no scheduler
decision, no `compute.instance.update` and no port for such a server, and no
volume is attached to one. It is audited every midnight like an instance. What
the notifications leave out is that the flavor is a bare-metal one, which only
the extra specs the fake OpenStack API serves say.

### The volumes and the images

A volume create is announced by `volume.create.start` eight seconds before it,
which is the `created_at` the billable payload reports. `volume.attach.start` at
+1 and its `.end` at +2 connect the volume to a server and hand out an
attachment record naming the server, its compute, and the device: `/dev/vda` for
a root volume and `/dev/vdb` otherwise. A delete of an attached volume detaches
it first, at -3 and -2, and `volume.delete.start` follows at -1. The claims of
`api-dev` are detached at every hibernation and attached again at every wake-up.
The spare volume a project hands over is never attached. The `.start` halves are
noise, and the collector books the `.end` of every attach and every detach: the
attach books the volume `in-use` and the detach books it `available`.

A snapshot is announced by `snapshot.create.start` two seconds before its
`.end`, and a backup by `backup.create.start` 90 seconds before its `.end`, and
each `.start` is the `created_at` its payload reports. The delete of either is
announced one second before its `.end`, by `snapshot.delete.start` or
`backup.delete.start`. The four `.start` halves are noise, and the collector
books the four `.end`s.

A share is announced by `share.create.start` five seconds before its `.end`,
which is the `created_at` the share keeps, an extend by `share.extend.start` and
a shrink by `share.shrink.start` three seconds before theirs, and a delete by
`share.delete.start` two seconds before its `.end`. Each `.start` carries the
status its `.end` carries, `creating`, `extending`, `shrinking` or `deleting`,
and the size the share holds before the step, so the `.start` of an extend
names the old size and its `.end` the new one. The four `.start` halves are
noise, and the collector books the four `.end`s.

An image is prepared before its upload and activated after it. `image.prepare`
at -1 is the image while its content is still arriving, the one notification
about it that carries neither a size nor a checksum, and `image.activate` at +1
repeats the payload of the upload unchanged. The upload names the release of the
image in its `properties`: `debian` `13` for `debian-13-golden`, `ubuntu`
`24.04` for `ubuntu-24.04` and `ubuntu-24.04-ci`, and `gardenlinux` `1592.4` for
`gardenlinux-1592.4`.

### A shoot's infrastructure

What Gardener creates before the first worker boots runs one transition per
second, from one second after the shoot's creation instant to sixteen after it,
with an `identity.authenticate` two seconds before it: the network and its
subnet, the router and the interface that puts it on the subnet, the security
group with two rules (SSH from anywhere, and everything from the group itself),
each of them a `.start` and an `.end`, the keypair the workers are reachable
under, and a `dns.recordset.create` for
`api.<shoot>.<project>.<cloud>.example.`. That record points at a placeholder
from the RFC 5737 range, because the API server of a shoot runs in Gardener's
seed and this world does not simulate one.

The tear-down after the last claim gives it all back one second apart, in the
order the resources depend on each other: a `dns.recordset.delete` for the api
record and one for the ingress record, the keypair, the security group, the
router's interface, the router, the subnet, and the network. Nothing of the
shoot follows its `network.delete.end`.

### The load balancers

A balancer holds its VIP on a neutron port with the device owner `Octavia`,
created by `port.create.start` two seconds before the billable create and its
`.end` a second later. The address follows the create. The first balancer of a
shoot carries the cluster's ingress record: a `dns.recordset.create` at +12
publishes `*.ingress.<shoot>.<project>.<cloud>.example.` with the balancer's
floating address. The balancer with the `https` listener terminates TLS, and its
certificate goes into barbican as four audit records from +20 to +23, an
`audit.http.request` and an `audit.http.response` for `POST /v1/secrets` and for
`POST /v1/containers`. All of it lies before the update that follows the
attachment of the service's ports. A torn-down balancer is followed by the
delete of its port at +1 and +2, and by four `DELETE` records from +3 to +6 when
it held a certificate.

### The tenants and the CADF records

The Gardener and the CI tenants are created in keystone at the month start:
`identity.project.created` at the first second and `identity.user.created` a
second later. Each Gardener project's zone `<project>.<cloud>.example.` follows
two seconds in as a `dns.zone.create`, and the CI tenant's network
`10.100.0.0/24` with its router is built two seconds in. The classic tenants
pre-exist the month on their `192.168.<n>.0/24` networks and are announced by
nothing.

`identity.authenticate` is rendered two seconds before a shoot's creation, a
wake-up, a rolling update, a tear-down, and every CI burst, and by nothing else,
which is one record per action somebody or a controller starts.

Every CADF record is reported under its own record id, keystone's
authentications as well as barbican's audit records: a user authenticates
several times a day and two of those may fall into one second. A keypair has no
id of its own and is reported under `<user id>:<keypair name>`. The barbican
endpoint the audit records name is `https://barbican.<cloud>.example:9311`.

### The catalogue

| Notification | Exchange | Sequence |
| --- | --- | --- |
| `scheduler.select_destinations.start` | `nova` | boot |
| `scheduler.select_destinations.end` | `nova` | boot |
| `compute.instance.create.start` | `nova` | boot |
| `compute.instance.update` | `nova` | boot, delete |
| `compute.instance.exists` | `nova` | daily audit, delete |
| `compute.instance.delete.start` | `nova` | delete |
| `compute.instance.shutdown.start` | `nova` | delete |
| `compute.instance.shutdown.end` | `nova` | delete |
| `compute.instance.power_off.start` | `nova` | paired step |
| `compute.instance.power_on.start` | `nova` | paired step |
| `compute.instance.resize.start` | `nova` | paired step |
| `compute.instance.finish_resize.start` | `nova` | paired step |
| `compute.instance.resize.end` | `nova` | paired step |
| `compute.instance.resize.confirm.start` | `nova` | paired step |
| `compute.instance.resize.revert.start` | `nova` | paired step |
| `compute.instance.shelve_offload.start` | `nova` | paired step |
| `compute.instance.unshelve.start` | `nova` | paired step |
| `keypair.import.start` | `nova` | shoot infrastructure |
| `keypair.import.end` | `nova` | shoot infrastructure |
| `keypair.delete.start` | `nova` | shoot tear-down |
| `keypair.delete.end` | `nova` | shoot tear-down |
| `volume.create.start` | `openstack` | volume |
| `volume.delete.start` | `openstack` | volume |
| `volume.resize.start` | `openstack` | paired step |
| `volume.transfer.accept.start` | `openstack` | paired step |
| `volume.attach.start` | `openstack` | volume |
| `volume.detach.start` | `openstack` | volume, delete |
| `snapshot.create.start` | `openstack` | volume copy |
| `snapshot.delete.start` | `openstack` | volume copy |
| `backup.create.start` | `openstack` | volume copy |
| `backup.delete.start` | `openstack` | volume copy |
| `share.create.start` | `openstack` | file share |
| `share.extend.start` | `openstack` | file share |
| `share.shrink.start` | `openstack` | file share |
| `share.delete.start` | `openstack` | file share |
| `network.create.start` | `neutron` | shoot infrastructure, tenant |
| `network.create.end` | `neutron` | shoot infrastructure, tenant |
| `network.delete.start` | `neutron` | shoot tear-down |
| `network.delete.end` | `neutron` | shoot tear-down |
| `subnet.create.start` | `neutron` | shoot infrastructure, tenant |
| `subnet.create.end` | `neutron` | shoot infrastructure, tenant |
| `subnet.delete.start` | `neutron` | shoot tear-down |
| `subnet.delete.end` | `neutron` | shoot tear-down |
| `router.create.start` | `neutron` | shoot infrastructure, tenant |
| `router.create.end` | `neutron` | shoot infrastructure, tenant |
| `router.interface.create` | `neutron` | shoot infrastructure, tenant |
| `router.interface.delete` | `neutron` | shoot tear-down |
| `router.delete.start` | `neutron` | shoot tear-down |
| `router.delete.end` | `neutron` | shoot tear-down |
| `security_group.create.start` | `neutron` | shoot infrastructure |
| `security_group.create.end` | `neutron` | shoot infrastructure |
| `security_group.delete.start` | `neutron` | shoot tear-down |
| `security_group.delete.end` | `neutron` | shoot tear-down |
| `security_group_rule.create.start` | `neutron` | shoot infrastructure |
| `security_group_rule.create.end` | `neutron` | shoot infrastructure |
| `port.create.start` | `neutron` | boot, load balancer |
| `port.create.end` | `neutron` | boot, load balancer |
| `port.update.start` | `neutron` | boot |
| `port.update.end` | `neutron` | boot |
| `port.delete.start` | `neutron` | delete, load balancer |
| `port.delete.end` | `neutron` | delete, load balancer |
| `image.prepare` | `glance` | image |
| `image.activate` | `glance` | image |
| `identity.project.created` | `keystone` | tenant |
| `identity.user.created` | `keystone` | tenant |
| `identity.authenticate` | `keystone` | before every action a controller starts |
| `dns.zone.create` | `designate` | tenant |
| `dns.recordset.create` | `designate` | shoot infrastructure, load balancer |
| `dns.recordset.delete` | `designate` | shoot tear-down |
| `audit.http.request` | `barbican` | load balancer |
| `audit.http.response` | `barbican` | load balancer |

Of the 71, only `compute.instance.resize.end` has a recorded sample, the 2025.1
shape the collector skips. The fixtures under
[`internal/providers/openstack/testdata/golden/notifications/`](https://github.com/B42Labs/tally/tree/main/internal/providers/openstack/testdata/golden/notifications)
are the collector's, and it maps none of these types, so a real deployment never
had one of the others recorded there. The member sets are the simulator's own,
chosen after the legacy notification payloads of the services, and
`TestNoisePayloadsCarryTheirMembers` pins them the way the fixtures pin the
billable ones. `TestEverySeedRendersTheWholeCatalogue` holds seeds 1 to 5 to the
whole list, so a type that leaves the catalogue fails the suite.

The collector's label limiter admits 128 distinct `event_type` values, which is
`LabelValueLimit` in
[`internal/providers/openstack/metrics.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/metrics.go),
and the consumed and the skipped series share that bound. The 103 types of a
month stay inside it, so no series of a simulated month lands under
`event_type="other"`. `TestAMonthStaysInsideTheCollectorsLabelBudget` holds the
month to the bound, so a catalogue or a mapping that grows past it fails the
suite rather than silently folding the types that arrive last.

The workload renders 103 oslo notification types: the 32 of the table below,
which the collector's mapping knows, and the 71 of the catalogue above, which it
skips.

| Notification | Exchange | Billable |
| --- | --- | --- |
| `compute.instance.create.end` | `nova` | yes |
| `compute.instance.delete.end` | `nova` | yes |
| `compute.instance.finish_resize.end` | `nova` | yes |
| `compute.instance.resize.confirm.end` | `nova` | yes |
| `compute.instance.resize.revert.end` | `nova` | yes |
| `compute.instance.power_off.end` | `nova` | yes |
| `compute.instance.power_on.end` | `nova` | yes |
| `compute.instance.shelve_offload.end` | `nova` | yes |
| `compute.instance.unshelve.end` | `nova` | yes |
| `volume.create.end` | `openstack` | yes |
| `volume.delete.end` | `openstack` | yes |
| `volume.resize.end` | `openstack` | yes |
| `volume.retype` | `openstack` | yes |
| `volume.transfer.accept.end` | `openstack` | yes |
| `volume.attach.end` | `openstack` | yes |
| `volume.detach.end` | `openstack` | yes |
| `snapshot.create.end` | `openstack` | yes |
| `snapshot.delete.end` | `openstack` | yes |
| `backup.create.end` | `openstack` | yes |
| `backup.delete.end` | `openstack` | yes |
| `share.create.end` | `openstack` | yes |
| `share.extend.end` | `openstack` | yes |
| `share.shrink.end` | `openstack` | yes |
| `share.delete.end` | `openstack` | yes |
| `floatingip.create.end` | `neutron` | yes |
| `floatingip.delete.end` | `neutron` | yes |
| `image.create` | `glance` | no |
| `image.upload` | `glance` | yes |
| `image.delete` | `glance` | yes |
| `octavia.loadbalancer.create.end` | `octavia` | yes |
| `octavia.loadbalancer.update.end` | `octavia` | yes |
| `octavia.loadbalancer.delete.end` | `octavia` | yes |

`image.create` is rendered in the unsized form glance emits before an upload,
and the mapping skips it on purpose: the `image.upload` that follows is the
first notification with a size to bill. A load balancer is booked at zero
listeners and zero pools from its create, its update books no size, and a sync
against the fake API books the counts, as
[reconcile the simulated cloud](/how-to/simulator/reconcile-the-simulated-cloud)
describes.

Billable here means the collector books the notification as an event, not that
the engine prices it. `pricing/2026-03.yaml`, the model `tally-engine pricing
import` loads, prices `instance`, `volume`, `volume_snapshot`, `volume_backup`,
`share`, `baremetal_server`, `bucket`, and `floating_ip` and no `loadbalancer`,
so a rated month counts every balancer of it under `runs.stats.unpriced` instead
of billing it. Pricing the resource type is a change to that model and not to
this simulator.

The forced steps of the classic tenants and of the shoots (the resize on the
first instance with its revert in the first project and its confirm in the
others, the shelve on the second, the resize and retype of the second instance's
first volume, the snapshots and the backups, the file shares, the bare-metal
servers, the rolling update of `api-prod`, the tear-down of `batch`, and the
load balancers) are what make every seed render every type rather than most of
them. The test suite holds seeds 1 to 5 over July 2026 against the recorded
samples under
[`internal/providers/openstack/testdata/golden/notifications/`](https://github.com/B42Labs/tally/tree/main/internal/providers/openstack/testdata/golden/notifications),
so a sample the catalog does not render fails the suite. The check holds the
octavia types against every seed as well, because every seed's `batch` tears its
balancer down and every shoot updates the balancers it creates.

## Determinism

The shape of the classic tenants (what happens, when, and with which sizes) is
a function of `--seed` alone, except for their buckets. The shape of the
Gardener and the CI workload is a function of the seed and the period's
calendar, because their steps fall on the working days of the month. The
identifiers (the project and user ids, the resource ids, the floating addresses,
the message ids) are a function of the seed together with the period and the
cloud. The identifiers of the resources a month churns (the workers, their root
volumes, the claims, the load balancers with their ports, listeners, pools, and
addresses, and the CI runners) come from that same salted stream at the moment
the resource is created.

A third generator names the resources that exist to be announced and never
billed: the tenants' networks, the zones, the ports, the attachments, the
security group rules, the record sets, the secrets and containers, and the CADF
record ids. It is salted with the cloud and the period the way the identifier
stream is, and holding the two apart is what leaves the identifier stream
drawing the billable month alone. That holds for the message ids as well: they
are drawn over the sorted schedule once it stands, and a noise transition takes
its own from the third stream, so a catalogue one transition longer renumbers
nothing the collector books. The one place the catalogue reaches into the
billable month is the bound of a deleted instance's last lifetime step, which
lies before the five seconds of nova's pre-delete sequence rather than at the
delete itself. The billable `volume.attach.end` carries the attachment record,
whose id comes from the third stream, and the mapping reads nothing of that
record.

The volume snapshots and backups of the classic tenants draw from two
generators of their own. A copy shape stream, seeded by the seed alone like the
shape stream, decides when they happen, and a copy identifier stream, salted
with the cloud and the period like the identifier stream, names them and hands
out the message ids of their booked transitions. They joined the month after
the rest of it, and keeping them off the first two streams is what leaves every
instant, id, and message id the rest of the month books where it was.

The file shares of the classic tenants draw from two more generators, for the
same reason. A share shape stream, seeded by the seed alone, decides when they
happen, and a share identifier stream, salted with the cloud and the period,
names them and hands out the message ids of their booked transitions. They
joined the month after the copies, and nothing the month booked before them
moved. Their `.start` halves are noise and take their message ids from the
third stream, so the noise of the month after the first share's `.start`
carries other message ids than before; no collector books one of them.

The bare-metal servers of the classic tenants draw from two more generators, a
bare-metal shape stream and a bare-metal identifier stream, seeded and salted
the way the two share streams are. They joined the month after the shares and
moved nothing the month booked before them. Their `.start` halves and their
audits take their message ids from the third stream, as every noise
notification does.

The buckets of the classic tenants draw from one more generator, a bucket shape
stream seeded by the seed alone. `assets` draws for every day it grows, so the
draws after it start at another place of the stream in a month of another length.
The buckets need no identifier stream, because a bucket is named after its
project and has no message id. They joined the month
after the bare-metal servers and moved nothing the month booked before them.

The fault switches draw from streams of their own, one per switch, seeded by the
seed together with the switch's name. A fault stream carries neither the cloud
nor the month: what it hands out is which resource or notification the switch
reaches, and the message id of a refused twin, which no collector stores. None
of them draws from the stream the month's shape comes from, so a run with every
switch off consumes the ten streams above the way a run without the switches
consumes them.

The traffic jitter is drawn from a stream of its own, seeded by the seed together
with a salt of its own, `metrics\x00traffic`. It never touches the shape stream,
the identifier stream, the noise stream, the two copy streams, the two share
streams, the two bare-metal streams, or the bucket stream, so a month whose
traffic was placed consumes those ten exactly as one whose traffic was not, and
the notifications of a month are the same bytes whatever its metrics say. The
metrics interval joins the seed, the period, and the cloud among the inputs the
oracle depends on: a coarser grid rounds each step's integer division
differently, so two runs of one seed under two intervals state traffic figures
that differ by a few bytes per interval.

The same seed, period, and cloud therefore publish byte-identical
notifications, and a rerun of the same build costs nothing at the far end: the
collector books the oslo message id as the event's `event_id`, and the
Reporting API stores an event once per (`event_id`, `timestamp`), which
[the collector page](/explanation/how-the-collector-consumes-a-bus) describes. Another cloud or
another month publishes fresh resources under fresh message ids, so two
collectors fed by two simulated clouds never collide on `event_id` at one
Reporting API.

Across two builds that disagree about the month it is a different matter. A
message id is the n-th draw of a stream over the schedule a build renders, so a
build that adds, drops, or moves a transition hands the same period a second
set of `event_id`, and the (`event_id`, `timestamp`) key absorbs neither set
into the other: the Reporting API then holds the period twice, with every
count, rollup, and invoice over it doubled and nothing logged. No subcommand of
`tally-reporting-admin` deletes what an ingest wrote, so the way back is to drop
the reporting database the events landed in, which for the dev cluster is
`make down` followed by `make up`. Regenerating a period against a database that
already holds it is therefore a decision, not a repeat.

Two of the fault switches fall under that rule inside one build. `pre-existing`
and `missing-create` move an instance's create across the period start, which
reorders the sorted schedule the message ids are drawn over, so every id of the
month is another one: such a run beside the plain month of the same seed,
period, and cloud leaves the Reporting API holding the period twice. The other
four keep every id, because none of them moves a transition in time or adds one
to the schedule. Publish a month with one of the two under another `SIM_CLOUD`,
or drop the reporting database before it.

Between two months of the same length the classic tenants' notifications sit at
the same offsets from the month start. The transitions anchored on the month's
end (the second image's delete and the first instance's) move with its length.
The activity of the shoots and of the CI tenant follows each month's own
working days.

## The oracle

`oracle.json` states the month the generator built. It holds the `format` of the
document, the `cloud` and the `seed` it was rendered from, the month as
`period_from` and `period_to`, the `resources` the month bills, the `counts`
of the events the collector has to record, and the `traffic` its instances
moved. A resource names its type, its id, and its workload (`classic`,
`gardener`, or `ci`), and lists the intervals of constant state, size, and
project it was billed over. The spare volume of a classic project has two of
them, meeting at the transfer that hands it to the next project. The document's
members are on
[the simulator reference page](/reference/command-line/tally-openstack-simulator#the-oracle).

The state is the one the billable notification reports, translated the way
[`mapping.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/mapping.go)
translates it. A power-off books `shutoff`, a shelve `shelved`, and an
unshelve, a power-on, a `finish_resize`, a confirm, and a revert book `active`.
A `finish_resize` reports nova's `resized`, which `osmap.VMState` normalizes to
`active`, and the `compute.instance.resize.end` before it is not booked. A
volume books `available` on its create, which is the state the mapping fixes on
`volume.create.end`, `in-use` on a `volume.attach.end`, two seconds later for a
volume attached at its create, and `available` on a `volume.detach.end`. On a
resize, a retype, and a transfer it books `in-use` when the world holds it
attached and `available` otherwise. A floating IP, an image, a load balancer, and
a bucket are `active` from their create to their delete, and a volume snapshot, a
volume backup and a file share `available`.

The size is the simulator's own view of the resource, written as JSON numbers
that carry every digit. An instance holds `vcpus`, `ram_gb` (the reported memory
in MiB over 1024), `disk_gb` (the root disk plus the ephemeral one), `flavor`,
and `image_id`, the image it boots from, which an instance booted from a volume
leaves out; a volume `size_gb` and `type`; an image `size_gb`, its bytes over
2^30, which is exact because every image size is a whole number of quarter
gibibytes, its `name`, and the `os_distro` and `os_version` its upload names; a
volume snapshot `size_gb`, the size of the volume it was taken of; a volume
backup `size_gb` the same way and `type`, `incremental` for a backup that names
a parent and `full` otherwise; a file share `size_gb` and `type`, the name of
its share type, so the `data` share of a project holds three intervals, at 100,
200 and 150 GB; a bucket `size_gb`, a whole number of quarter gibibytes, so
`assets` holds one interval per day from its create on; a floating IP
`ip_version` 4. A load balancer
holds `listeners` and `pools`: 0 and 0 from its create and, from its update on,
the counts the cloud holds, which no notification states. A bare-metal server is
stated as a `baremetal_server` with the size of an instance and `type`, the name
of its flavor, while every notification about it says it is an instance. These
two and the bucket, which no notification names, are the resource types whose
oracle says more than the bus does. `TestOracleAgreesWithTheEngineFold` holds a
load balancer to the zero counts of its create and a bare-metal server to the
instance the bus books, and leaves the buckets out. `compare` leaves all three
uncompared where a model prices them.

The fold splits an interval where the state, the size, or the project changes,
closes it on a delete, keeps two consecutive facts of equal state, size, and
project in one interval, and drops an interval of no length. The engine splits on
a changed application as well, but the simulated cloud tags nothing, so its month
is `untagged` throughout and the two folds agree. Every interval is then clipped
to the month: a start before the period start moves to it, an open end or one
past the period end moves to the period end, and a resource whose intervals all
fall outside the month is left out. A month with every fault switch off emits no
instant outside the period, so the clip there only closes the open interval of a
resource that outlives it. The other end of the rule is what the `pre-existing`
and the `missing-create` switches rely on: the transitions they move behind the
period start open an interval the clip pulls back to it.

The counts are one entry per project and Tally event type, one count per
billable notification the collector records. The event types are the mapping's:
an `image.upload` counts as `image.create`, a `compute.instance.power_off.end`
as `compute.instance.power_off`, and the transfer of a spare volume counts under
the accepting project. No count holds a bucket. They are what
`GET /api/v1/stats/events` of the Reporting API holds for the month.

The traffic is one row per instance and per interval of that instance: the
`resource_id`, the interval's `from` and `to`, and the `egress_bytes` and
`ingress_bytes` the instance moved over it. The rows are ordered by resource id
and then by `from`.

```json
{
  "resource_id": "079faae9-9d39-426f-a963-769cb12aa629",
  "from": "2026-07-01T03:17:02Z",
  "to": "2026-07-02T05:36:15Z",
  "egress_bytes": 39956080648,
  "ingress_bytes": 9989019968
}
```

A row states the exact sum of the grid steps of "The metric series" that fall
inside its interval, so an interval the instance spent `shutoff` or `shelved`
carries 0, and an interval shorter than the grid, which holds no step at all,
carries 0 as well rather than being left out: a comparison reads a row of every
interval the oracle holds. The rows stand beside the resources rather than
inside their intervals because of the fold: two adjacent facts that repeat
the state, the size, and the project are kept in one interval, and a traffic
figure inside an interval would make two such facts compare unequal and split
that fold.

The oracle is folded by the simulator's own code out of what the generator knows
while it emits a billable transition, not out of the rendered notification and
not out of what the engine made of it. The changes of a bucket have no transition,
and the generator states them for the oracle alone. A payload that lost a member
renders a notification the collector maps to a size nobody meant, and an oracle
read back from that notification would agree with it. The fold imports neither
`internal/core/timeline` nor `internal/engine/metering`, which
`TestOracleUsesNoEngineFold` holds it to. `TestOracleAgreesWithTheMapping` holds
its vocabulary against the collector's, and `TestOracleAgreesWithTheEngineFold`
folds seeds 1 to 5 twice, once here and once through the engine over the events
the mapping makes of the same transitions, so a drift between the two folds
fails a test rather than a drill.

A run that publishes without `--out` leaves no oracle behind. A file-mode `run`
of the same seed, period, and cloud writes the oracle of the month it
published, because the same triple renders the same month byte for byte, within
one build. Another build renders another month from the same seed
as soon as the generator gains a billable transition or a size member, so the
oracle has to be folded by the binary that published the month. `format` is what
makes that visible where it can be: it is raised whenever what the generator
books, what a size holds, or what the document states changes, and `ReadOracle`
refuses a document of another format, one that states a member this build does
not read, and one that leaves a member it does read unstated. The last of the
three is the one nothing else would catch, because JSON leaves an absent member
at its zero value: an oracle without its sizes would be compared, and every
`time_gauge` dimension of every priced resource would come out as a difference
the engine did not cause. This build is at format 10, which books buckets, so a
file an earlier build wrote at format 9 is refused rather than compared.

## The fault switches

`run --faults <name>[,<name>...]` turns fault switches on, and every one of the
six is off by default. A switch changes what the bus carries and never what the
simulated cloud did. The oracle is folded from the generator's own facts, so it
states the same intervals whichever switches are on; its counts are the events
the collector has to record, and a switch that keeps a notification off the bus
for good is the one place they move. A run with a switch on is therefore held
against the month the cloud lived, and a difference names the resource where the
collector's picture of it parted from the oracle's.

Every switch draws from a stream of its own, seeded by the seed together with
the switch's name. None of them draws from the stream the month's shape comes
from, so a run with every switch off renders byte for byte what the seed, the
period, and the cloud render on their own, and which resources one switch
touches does not move when another switch is on beside it. `missing-create`
draws from the `pre-existing` stream: the two exclude each other, and one stream
between them means both pick the same instances for one seed. A run that names
both is refused with `pre-existing and missing-create exclude each other`, and
one that names something else with `unknown fault switch`, which lists the six.

`oracle.json` states the switches the run was started with under `faults`, and
every resource carries a `faults` member of its own naming the switches that
touched it. `compare` reads both: a difference on a touched resource carries
` (touched by <names>)` behind it, and the line `the month ran with the fault
switches <names>` stands above the verdict. The verdict and the exit status are
the ones a month with no switch on prints, so a marked difference is still a
difference and counts as one. The mark says which switch reached the resource
and nothing about whether the difference is the one it was turned on for; that
is what a drill's write-up decides. A difference no mark names is a finding
about the engine.

The two pre-existing switches work on the classic tenants' instances alone, with
the volumes and the floating address of a picked instance. They pick no
bare-metal server and no bucket. The shoots and the CI runners are left out of
them by decision: their servers are created and deleted inside the month, and a
classic instance is the one whose life a lead of up to 30 days moves behind the
period start without changing anything else about it.

## The metric series

A run pushes the month's network traffic counters, the usage of its instances
and its inventory gauges to an OTLP endpoint on the same virtual clock, and
serves the inventory on the `/metrics` path of its control listener.

### The grid

Every series of a month lies on one grid, the whole steps of
`--metrics-interval` counted from the period start. The flag defaults to `300s`,
the interval Ceilometer polls at out of the box, and it takes a whole number of
seconds between 30s and 24h. Whole seconds because a step's bytes are counted in
seconds, and a grid of half seconds would drop that half out of every step it
places; 24h because the byte arithmetic below is a product of int64 factors, and
a longer step is where it stops fitting into one; 30s because the traffic and
the usage of the whole period are placed before the first notification goes out,
and a July of seed 1 that carries about 940,000 samples on the 300s grid carries
ten times that at 30s and about 280 million at 1s, which is where the run is
killed for its memory instead of publishing anything.

The grid is counted from the period start rather than from each instance's own
first interval, so two instances sampled around one instant carry the very same
timestamp and one query reads a step as one point per series.

### The traffic

Every instance carries two cumulative counters,
`ceilometer_network_outgoing_bytes_total` and
`ceilometer_network_incoming_bytes_total`, under the names Ceilometer's
Prometheus exporter publishes them with, so a dashboard written for a real cloud
reads a simulated one.

What an instance moves is stated per office hour and per workload: a classic
tenant's server sends 2 GiB, a shoot's worker 8 GiB, and a CI runner 256 MiB.
The ingress is the egress times 1/4 for a classic tenant, times 1/2 for a shoot,
and times 2/1 for a runner, which pulls its image and its dependencies and sends
little back; each of the three quotients is exact.

Every other hour of the month is that level weighed by the working-week profile
of "The profile" above. A step carries `hourWeight(step)/officeWeight` of the
level and the step's share of an hour, so a night step accrues a tenth of an
office step of the same length. The weight is read off the step's start, so a
step that straddles the boundary between two hours carries the weight of the
hour it began in. A jitter drawn once per instance, a numerator in [50, 150]
over a denominator of 100, keeps two instances of one workload from reporting
the same byte count without taking either of them out of its level:

```text
bytes = level * hourWeight(step) * step_seconds * jitter
        / (officeWeight * 3600 * 100)
```

`hourWeight` is 10 in an office hour, 3 in the fringe around it, and 1 at night
and on a weekend; `officeWeight` is 10. Every factor is an int64 and the one
division comes last. A byte count is a usage quantity that reaches an invoice,
and a quotient that went through a float64 would arrive carrying digits nobody
placed.

A step accrues bytes only while the interval its start falls in is `active`. A
`shutoff` and a `shelved` instance move nothing, so their steps carry zero and
the counter behind them stays flat, which is what the counter of a stopped
machine does. A step that falls into a gap between two intervals belongs to no
state and accrues nothing either.

A series begins at 0 on the first grid step at or after the instance's first
interval start and ends before the end of its last interval, which is where
Ceilometer starts polling an instance and where it stops. The value at an
instant is what accrued before it, the way a cumulative counter reports: the
increment of the last step therefore lands in the oracle's last traffic row of
that instance and in no sample at all, the way Ceilometer's last poll precedes a
delete.

Five labels identify a point: `platform`, `cloud`, `resource_type="instance"`,
`resource_id`, and `project_id`, the project the instance ran in over the
interval the step lies in.

### The usage

The traffic is what an instance is billed for, and the usage is what it made of
the size it reserved. Four more series per instance state it on the same grid,
under the names Ceilometer's exporter gives them: the CPU time as
`ceilometer_cpu_total`, the memory as `ceilometer_memory_usage`, and the bytes
of the root disk as `ceilometer_disk_device_read_bytes_total` and
`ceilometer_disk_device_write_bytes_total`. They are what the
[idle and oversized instance report](/how-to/observability/report-idle-and-oversized-instances)
and the [instance load report](/how-to/observability/report-instances-at-the-limit)
of the Reporting API read, so that a simulated month holds something for each to
find.

| Profile | CPU, share of the vCPUs | Memory, share of the size | Disk, each way |
| --- | --- | --- | --- |
| idle | 2 %, around the clock | 20 % | 1 KiB/s, around the clock |
| oversized | 15 % in an office hour | 30 % | 1 MiB/s in an office hour |
| normal | 75 % in an office hour | 70 % | 1 MiB/s in an office hour |
| saturated | 97 %, around the clock | 95 % | 8 MiB/s, around the clock |

The CPU and the disk of oversized and normal follow the working week the way
the traffic does, so a night hour carries a tenth of them. The classic
instances that live to the end of the month take the profiles idle, oversized,
normal, idle, oversized and saturated in turn, in the order of the oracle, and
every other instance is normal. A July of seed 1 has nine of them, all active
without a break from the 13th, so a report over the 14 days that end with that
month finds three idle and three oversized instances. The sixth is saturated:
it is at the limit of its CPU and its memory every day, and it leads the disk
ranking of its project.

The profiles differ in CPU, memory and disk and not in the network, because the
network counters reach an invoice: a classic server that uses 2 % of its CPU
moves as many bytes as one that works. Its busiest hour reaches 1.1 MB/s, which
lies above the report's default network threshold, and the dev overlay raises
that threshold to 2 MiB/s for this reason.

The counters stand still while an instance is not `active`, and the memory has
no sample then. No random draw goes into any of it, so the notifications, the
oracle and the traffic of a seed do not depend on the usage, and the oracle does
not state it: nothing bills it, so there is nothing to compare.

### The inventory

The inventory is the world of the month as it stands at one instant: one gauge
per live resource, the limits of every project, and the counts the cloud reports
about itself. The series it holds are on
[the simulator reference page](/reference/command-line/tally-openstack-simulator#the-inventory-endpoint).
A volume snapshot, a volume backup, a file share, a bare-metal server or a bucket
has no gauge, because Tally meters them from events and reconciliation alone.

The names and the label spellings are the exporter's own. A name this endpoint
spelled its own way is a panel that stays empty against a simulated cloud and
fills against a real one. The `id`, the `uuid`, and the `name` of a resource are
all its generated id, because the oracle these gauges are folded out of holds no
display name; the fake OpenStack API answers a listing the same way.

The `status` of a server is nova's own word, read through the same table the
fake OpenStack API answers a listing with, so it is `active`, `stopped`, or
`shelved_offloaded` where the oracle states the state the collector books. The
memory is `ram_gb` times 1024, because nova's limits report megabytes where a
size states gibibytes. The three maxima are constants: the simulated world has
no quota, and the drilldown's gauge panels divide a used series by a maximum
one, so a panel without the divisor would show a division by an absent series
rather than a ratio. A size member an interval does not carry reads as zero, so
one malformed interval costs its own series a value instead of failing a whole
scrape.

The routers are the one family the oracle does not hold, because nothing bills a
router and the generator books none. They are folded out of the schedule's
`router.create.end` and `router.delete.end` instead, which are transitions of
the noise catalogue. The classic tenants' networks pre-exist the month and
neutron announces nothing about them, so those projects report no router at all,
which is what the simulated world holds.

The samples carry neither `platform` nor `cloud`. A real exporter carries
neither: both come from the static labels of the scrape job, and an endpoint
that stated them as well would push the job's own under `exported_cloud`. A
pushed point carries both, because a push has no scrape job to take them from.

### The push

`TALLY_SIM_OTLP_URL` is the OTLP/HTTP endpoint a run posts to, and an empty one
is a run without a push. The document is OTLP/HTTP JSON, written by
[`otlp.go`](https://github.com/B42Labs/tally/blob/main/internal/providers/openstack/simulator/otlp.go)
rather than by the OpenTelemetry SDK: the SDK stamps a point with the instant it collected it,
and every point of a month belongs to a virtual instant months away from the
wall clock; `timeUnixNano` is where a point carries that instant. A value
travels as an `asInt` string, which keeps a byte count exact where a float64
stops being exact above 2^53. The counters go out as a monotonic cumulative
`sum`, the memory and the inventory as a `gauge`. No metric declares a unit and the counter
names already end in `_total`, so the OpenTelemetry collector's
`prometheusremotewrite` exporter appends nothing and the store keeps the name
that was sent.

One request carries at most 5000 data points, and when a batch goes out is the
clock's decision. At the default factor of 744 the run has not reached the next
grid instant by the time it has folded this one, so the batch of a grid step
leaves as the clock passes that step, about one request per 0.4 wall seconds on
a 300s grid. At factor 0 virtual time stands still, no step ever waits, and the
batch fills to the cap instead, which is what keeps a month at factor 0 from
being one request per step.

## What a month renders

Seed 1 over `2026-07` renders 15975 notifications, 2249 of them billable. Nine
of the other 13726 are the unsized `image.create`, one per image: two per
classic project, one per Gardener tenant, and one for the CI tenant. The
remaining 13717 are the noise catalogue. The month carries 103 distinct
`event_type` values. The fleet holds six file shares, six bare-metal servers and
six buckets, and three of each are live at the end of the month. The shape of a
month is the seed's alone, so the counts below hold on every cloud. They are
those of a run with every fault switch off. What each switch changes about them
is on
[the simulator reference page](/reference/command-line/tally-openstack-simulator#the-fault-switches).

`tally_collector_skipped_total` ends the month at these values. Of the 1891
`compute.instance.exists`, 1232 are daily audits and 659 are the audit nova
sends before a delete.

| `event_type` | Value |
| --- | --- |
| `compute.instance.update` | 2672 |
| `compute.instance.exists` | 1891 |
| `compute.instance.create.start` | 677 |
| `port.create.start` | 676 |
| `port.create.end` | 676 |
| `scheduler.select_destinations.start` | 671 |
| `scheduler.select_destinations.end` | 671 |
| `port.update.start` | 671 |
| `port.update.end` | 671 |
| `compute.instance.delete.start` | 662 |
| `port.delete.start` | 660 |
| `port.delete.end` | 660 |
| `compute.instance.shutdown.start` | 659 |
| `compute.instance.shutdown.end` | 659 |
| `volume.attach.start` | 203 |
| `volume.detach.start` | 186 |
| `volume.create.start` | 169 |
| `identity.authenticate` | 158 |
| `volume.delete.start` | 146 |
| `compute.instance.power_off.start` | 32 |
| `compute.instance.power_on.start` | 32 |
| `volume.resize.start` | 18 |
| `compute.instance.shelve_offload.start` | 10 |
| `compute.instance.unshelve.start` | 10 |
| `image.create` | 9 |
| `image.prepare` | 9 |
| `image.activate` | 9 |
| `audit.http.request` | 8 |
| `audit.http.response` | 8 |
| `compute.instance.resize.start` | 7 |
| `compute.instance.finish_resize.start` | 7 |
| `compute.instance.resize.end` | 7 |
| `backup.create.start` | 6 |
| `compute.instance.resize.confirm.start` | 6 |
| `dns.recordset.create` | 6 |
| `security_group_rule.create.start` | 6 |
| `security_group_rule.create.end` | 6 |
| `share.create.start` | 6 |
| `snapshot.create.start` | 6 |
| `network.create.start` | 4 |
| `network.create.end` | 4 |
| `subnet.create.start` | 4 |
| `subnet.create.end` | 4 |
| `router.create.start` | 4 |
| `router.create.end` | 4 |
| `router.interface.create` | 4 |
| `backup.delete.start` | 3 |
| `identity.project.created` | 3 |
| `identity.user.created` | 3 |
| `keypair.import.start` | 3 |
| `keypair.import.end` | 3 |
| `security_group.create.start` | 3 |
| `security_group.create.end` | 3 |
| `share.delete.start` | 3 |
| `share.extend.start` | 3 |
| `share.shrink.start` | 3 |
| `snapshot.delete.start` | 3 |
| `volume.transfer.accept.start` | 3 |
| `dns.zone.create` | 2 |
| `dns.recordset.delete` | 2 |
| `compute.instance.resize.revert.start` | 1 |
| `keypair.delete.start` | 1 |
| `keypair.delete.end` | 1 |
| `security_group.delete.start` | 1 |
| `security_group.delete.end` | 1 |
| `router.interface.delete` | 1 |
| `router.delete.start` | 1 |
| `router.delete.end` | 1 |
| `subnet.delete.start` | 1 |
| `subnet.delete.end` | 1 |
| `network.delete.start` | 1 |
| `network.delete.end` | 1 |
