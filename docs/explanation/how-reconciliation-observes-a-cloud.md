---
title: How reconciliation observes a cloud
description: What one OpenStack sync establishes, why an admin-scoped account is checked before anything is observed, and how a missed delete is dated.
quadrant: explanation
audience: all
---

# How reconciliation observes a cloud

[Dual ingestion and reconciliation](/explanation/dual-ingestion-and-reconciliation)
argues why a periodic sync exists at all. This page is the OpenStack half of it:
what one run establishes about a cloud, what it refuses to conclude, and which
instant each correction ends up carrying. The steps to configure and trigger a
sync are in
[reconcile a cloud](/how-to/openstack/reconcile-a-cloud).

## What a run does

The adapter is the OpenStack half of the reconciliation loop. A sync asks it
what one cloud currently holds, the framework diffs that observation against the
projection, and the difference goes back in as synthetic events through the
ordinary ingest pipeline. A resource a run corrected therefore ends up with the
same kind of history as one that was never missed, and the run itself is
recorded in `sync_runs`.

Every run enumerates the instances, the volumes, the volume snapshots, the
volume backups, the floating IP addresses, and the images of all projects of the
cloud, its load balancers where `include_octavia` is set, its file shares where
`include_manila` is set, and the buckets of its object storage where
`include_rgw` is set. Where `include_baremetal` is set, it observes the
bare-metal servers among nova's servers under a type of their own. It also asks
nova for the servers it destroyed since the last completed run, which is the one
listing that dates a missed delete at the instant the platform performed it. The
images come from two glance listings: the images glance shows and the ones it
hides.

An instance is observed with the image it runs, as `image_id`. Nova names the
image of a server booted from an image. A server booted from a volume names
none, so the adapter looks its root volume up in cinder: the first such server
of a run makes it list the volumes of every project once, and every such server
is then observed with the `image_id` cinder records in the
`volume_image_metadata` of the volume attached to it as its root device. A run
whose servers all boot from an image lists no volumes for the instance pass. An
image is observed with its `name` and the glance properties `os_distro` and
`os_version`. Each of these members is observed only when it is a non-empty
string, which is the rule the collector follows when it books them.

Where the cloud's entry names an `application_key`, an instance and a volume are
observed with the value their metadata holds under that key as well, the
`application` they are billed under. One whose metadata lacks the key is observed
as a resource without a tag. Without a configured key, and where the platform's
answer carries no metadata, the application is not observed at all, and a run
never corrects what it did not observe.

A volume snapshot is observed with the `size` cinder lists for it, as `size_gb`,
and a volume backup with its `size` and with `type`: `incremental` where cinder
lists the backup as `is_incremental`, and `full` otherwise. Cinder names a
backup's project only from block storage microversion 3.18 on
([the project attribute](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/api/v3/backups.py#L84-L101)),
so the backup listing asks for that microversion and no other listing does.

A file share is observed with the `size` manila lists for it, as `size_gb`, and
with `type`, the name of its share type, where manila names one. Manila's
default listing leaves out the shares in its recycle bin
([the filter](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/db/sqlalchemy/api.py#L2709-L2712)),
while a share there still holds its storage and is billed until manila deletes
it. A run therefore sends two share listings, the default one first and then
the recycle bin with `is_soft_deleted=true`, which manila answers from shared
file system microversion 2.69 on
([the member](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/api/views/shares.py#L206-L208)).
Both ask for that microversion, which also names the share type by name, and a
manila that cannot speak it refuses both. Neither sets a `limit`: manila
answers an unlimited listing whole, and paging by offset would let a share
deleted between two pages shift the next one and leave a share out of a
listing the missed-delete pass takes for complete.

A bucket is read from the admin API of the Ceph Object Gateway. The gateway is
in no Keystone catalog and publishes nothing on the bus, so a sync is the only
source of a bucket. One request answers the names of all buckets. One more per
bucket, eight at a time, answers its owner and its `usage`. The bucket is
observed as `active`, with a `size_gb` that adds up the `size` of every category
of the usage, noncurrent versions included, in GiB at four decimal places. That
`size` is the logical one. The gateway also reports what the objects take after
rounding to the allocation unit and after compression, but both depend on how
the cluster is set up and not on what the project stored.

The id of a bucket is the name the gateway lists it under, `<tenant>/<bucket>`,
or `<bucket>` for one without a tenant. The gateway writes the owner as
`<project>$<project>` where `rgw_keystone_implicit_tenants` is on and as
`<project>` where it is off
([multitenancy](https://github.com/ceph/ceph/blob/e00766e80daaed3bf8722531dad198cf400a8b36/doc/radosgw/multitenancy.rst)),
and a run reads the project out of both. Any other owner, such as a gateway user
Keystone does not know, stays as it is, and the usage is billed under that name.

The gateway can also answer all buckets with their stats in one request. A run
does not send it, because that answer drops a bucket whose stats the gateway
cannot read and is a 200 all the same
([the loop](https://github.com/ceph/ceph/blob/e00766e80daaed3bf8722531dad198cf400a8b36/src/rgw/driver/rados/rgw_bucket.cc#L1896-L1918)).
A bucket no run has booked yet would go unnoticed, and the run would still
complete.

After the listings, a run reads cinder's volume types, the private ones
included, and stores each type's id with its name in the `size_names` table.
Cinder's notifications carry a volume's type by id while its volume listing
reports the name, and a price list keys `type_modifiers` by name. The stored
names are what the Reporting API replaces the id with when a collector event
arrives, so a collector event and a correction carry the same type
([size names](/reference/formats/canonical-event#size-names)). The type listing
sends no probe of its own: the listings before it already proved the scope.

The adapter is compiled into `tally-reporting` and runs inside it. It has no
process, image, or port of its own. What a deployment provides is a clouds.yaml
the Reporting API pod can read, an account in it that may list every project's
resources, the key pair of a gateway user in it where `include_rgw` is set, and
something that calls the sync endpoint on a schedule. That the reconciliation
credentials sit next to the deployment configuration rather than in the API's
database is decision D6 of
[the Phase 1 roadmap](https://github.com/B42Labs/tally/blob/main/roadmap/01-phase-1-core-platform-openstack.md).

## How a run tells a bare-metal server from an instance

Nova lists a bare-metal server beside the virtual machines and announces both
with `compute.instance.*`. The flavor tells them apart. The ironic guide has an
operator set extra specs on a bare-metal flavor that request a node by its
resource class and none of the resources a hypervisor offers
([the guide](https://docs.openstack.org/ironic/latest/install/configure-nova-flavors.html)).
A run of a cloud whose entry sets `include_baremetal` takes a flavor for a
bare-metal one when both of these hold:

- The extra spec `resources:VCPU` is `0`.
- An extra spec whose name starts with `resources:CUSTOM_` is a positive
  integer.

A custom resource class alone does not make a flavor bare-metal. A flavor that
gives a virtual machine a device can request one as well, and still requests its
vCPUs.

Nova embeds the flavor of a server in the server, extra specs included, so one
listing observes both kinds. A server on a bare-metal flavor is observed as a
`baremetal_server`. Its size is the size of an instance and `type`, the name of
its flavor, which is the name a pricing model prices the server by. The flavor
nova embeds is the copy it took when the server was created or last resized, so
extra specs set on a flavor later do not reach the servers that already run on
it.

A notification names the flavor and no extra specs, so nothing in a collector
event says that its server is a bare-metal one. A run therefore also reads
nova's flavors, the private ones included, after the volume types, and stores
the name of every bare-metal one in the `type_rules` table. The Reporting API
moves a collector's `instance` event that names such a flavor to
`baremetal_server` when it arrives
([type rules](/reference/formats/canonical-event#type-rules)). A run replaces the
rules of its cloud with the flavors nova lists and the flavors of the bare-metal
servers it observed. A flavor deleted from nova therefore keeps its rule while a
server runs on it, and loses it at the first run that observes none. A run that
did not reach the end of the servers deletes no rule, because a server it did not
see can still run on a flavor nova no longer lists.

A flavor nova gained after the last run has no rule yet. A server created on it
is booked as an instance until the next run, which moves the server
([how a resource moves between two types](#how-a-resource-moves-between-two-types)).

## Where the credentials come from

The adapter reads a cloud through the clouds.yaml every other OpenStack client
on the host reads, using gophercloud's `openstack/config/clouds`. No credential
enters Tally's own configuration: `adapter_config` names an entry of that file,
and the file alone says what the entry means. A rotated password reaches the
next sync as soon as the file the pod reads carries it, with no change to Tally.

Without `OS_CLIENT_CONFIG_FILE` the search runs over three locations, in order:

1. `clouds.yaml` in the working directory of the process,
2. `${XDG_CONFIG_HOME:-$HOME/.config}/openstack/clouds.yaml`,
3. `/etc/openstack/clouds.yaml`.

The mounted Secret is last of those three and the working directory is first,
and this one file decides which Keystone the adapter authenticates against and
whose inventory is written into billing records as corrections. Anything that
can drop a `clouds.yaml` into the working directory (a writable volume mounted
there, an artifact in a base layer, a sidecar sharing the volume) therefore
outranks the Secret. Setting the variable to the file the deployment mounts
removes the question, because it is then the only location searched; a
`readOnlyRootFilesystem: true` on the pod is the other half of it.

The first file found is the one used. A `secure.yaml` is merged over it, which
is where an entry's password belongs when the clouds.yaml itself is not a
secret. With the variable set, the adapter reads only the `secure.yaml` beside
the file it names. Without it, gophercloud searches the same three directories
for a `secure.yaml` on its own, so the working directory outranks the Secret
there as well. `/etc/openstack/` is the directory a Kubernetes Secret volume
mounts at. A deployment with the file in none of those places fails every sync
of every OpenStack cloud, with the locations it searched named in the error.

The entry of a cloud that sets `include_rgw` has one member that only Tally
reads, `rgw_admin`, with the address and the key pair of the gateway. gophercloud
ignores a member it does not know. The adapter reads this one from the file
`OS_CLIENT_CONFIG_FILE` names and from the `secure.yaml` beside it, value by
value, and searches no other location. Without the variable, the buckets fail on
every run.

Two OpenStack variables of the pod's environment still reach the parse:
`OS_REGION_NAME` overrides the entry's `region_name`, and `OS_INTERFACE`
overrides its `interface`. Both apply to every cloud the process syncs, so a
stray one retargets all of them. `OS_CLOUD` has no such effect, because the
`os_cloud` setting is what picks the entry.

## The account an entry names

The account has to be admin-scoped. The instance, volume, snapshot, backup and
share listings ask for `all_tenants`, and the deleted-servers listing asks nova for
`deleted=true`. Both are admin operations in the stock policies. The floating IP
listing passes no project filter at all: neutron answers with every row the
account's policy lets it see, which for an admin-scoped account is the whole
cloud.

The run establishes that against the cloud, before it observes anything: it asks
nova for one server across every project, and a cloud that refuses that request
ends the run with an error naming the clouds.yaml entry. Not one listing
follows. This is not a formality: only nova answers a lesser account with a 403,
which the run would report as an enumeration error for that one resource type.
Cinder accepts `all_tenants` on its volume, snapshot and backup listings and
ignores it for an account that is not admin, manila accepts it on its share
listings and ignores it for an account its `list_all_projects` policy does not
admit
([the flag](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/share/api.py#L2541-L2545)),
and neutron, glance and octavia have no such flag at all, so all five narrow
the listing to the caller's own project and answer `200 OK`. A narrowed listing is a complete listing as far as
the framework can tell, so every resource of every other project would be a
projection row the run did not name, and the missed-delete pass would book a
delete for each one. That correction is permanent: the diff skips a row it
already holds as deleted, so no later run with a repaired account undoes it.

Nothing configures this, and nothing can. `policy.yaml` is a per-deployment
file, so a cloud that resolves `context_is_admin` to a role of its own name
needs no setting here: the cloud answers an account that holds that role and
refuses one that does not, whatever it is called. A setting naming the role
would establish nothing either way. It would only say which name to compare
against, so naming a role the token already carries would pass the check while
the seven silent listings still narrowed.

Losing the reach is not a hypothetical. It is what a credential rotation that
recreates an application credential without its role assignment leaves behind,
and what anyone who can edit the mounted `clouds.yaml`/`secure.yaml` Secret can
arrange. The probe turns both into a failed run rather than into a wiped
projection.

Glance's default listing is narrower than its store, for an admin as well. It
reads an absent `os_hidden` as `false` and accepts nothing but `true` and
`false`
([the flag](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/api/v2/images.py#L525-L531)),
and its database compares the flag for equality
([the condition](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/db/sqlalchemy/api.py#L489-L491)),
so the hidden images are a listing of their own and no value of the flag lists
both. Without a `visibility` filter, glance keeps a `community` image only where
the caller's project owns it, and `visibility=all` lifts every visibility
condition
([the visibility](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/db/sqlalchemy/api.py#L706-L722)).
A run therefore sends two image listings, both with `visibility=all` and the
second with `os_hidden=true`. An image left out of both would be booked deleted
while it still occupies the store.

## Why no reader account passes

Under the stock policies no reader role lists across projects. The probe and
both instance listings need nova's
`os_compute_api:servers:detail:get_all_tenants`, which nova checks before it
answers a request that carries `all_tenants`
([the server listing](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/api/openstack/compute/servers.py#L285-L291)).
The deleted-servers listing needs `os_compute_api:servers:allow_all_filters` as
well. Without it nova drops `deleted` from the query, because `deleted` is not
among the filters it takes from an account that lacks the rule
([the filters](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/api/openstack/compute/servers.py#L1436-L1458),
[their removal](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/api/openstack/compute/servers.py#L1538-L1554)).
Both rules resolve to `context_is_admin` and both are project-scoped
([the rules](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/policies/servers.py#L59-L97)),
and `context_is_admin` is `role:admin`
([`ADMIN`](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/policies/base.py#L40),
[`context_is_admin`](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/policies/base.py#L73-L77)).
A project reader is refused by the probe with a 403, and a system reader holds
neither the role nor a scope those rules accept.

Cinder, neutron and glance have no policy rule for a listing of every project.
They decide it by whether the request has an admin context, which is their
`context_is_admin` rule, `role:admin` unless a deployment changed it. Cinder
lists every project for such a context and the caller's own for any other, on
its snapshot and backup listings as on its volume listing
([the volume listing](https://github.com/openstack/cinder/blob/ef0d50cb18d0ceb5d70d500c9a032b0eb66e749b/cinder/volume/api.py#L665-L679),
[the snapshot listing](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/volume/api.py#L736-L746),
[the backup listing](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/backup/api.py#L135-L143),
[`context_is_admin`](https://github.com/openstack/cinder/blob/ef0d50cb18d0ceb5d70d500c9a032b0eb66e749b/cinder/policies/base.py#L153-L155)).
Neutron scopes a query to the caller's project unless the context is admin or
holds the `service` role OpenStack services call one another with
([the query scope](https://github.com/openstack/neutron-lib/blob/8c44d586e209a910495540284da7424e3db147c3/neutron_lib/db/utils.py#L167-L185),
[`context_is_admin`](https://github.com/openstack/neutron/blob/6dc774b25b9cc9b47dee127bfb41d67975677446/neutron/conf/policies/base.py#L102-L105)).
Glance treats every context that is not admin as a regular user
([the image query](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/db/sqlalchemy/api.py#L599),
[`is_admin`](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/glance/api/policy.py#L93-L100)).
An account without the admin context is answered `200 OK` with its own project.

Manila has a policy rule for it, `share:list_all_projects`, and the stock
policy resolves it to `context_is_admin`, which is `role:admin`
([the rule](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/policies/shares.py#L696-L712),
[`context_is_admin`](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/policies/base.py#L112-L117)).
An account the rule does not admit is answered `200 OK` with its own project's
shares as well.

The probe proves nova's rule and nothing else. Under the stock policies that is
enough, because the role nova's rule asks for is the role the other services
treat as admin. A deployment that grants nova's two rules to a role of its own
in `policy.yaml`, and leaves the other services alone, hands that role a probe
it passes and seven listings that narrow. The missed-delete pass then books a
delete for every volume, volume snapshot, volume backup, floating IP address,
image, load balancer and file share of every other project, and no later run
undoes it.
Such a role is not supported. A role a deployment makes `context_is_admin` in
every service is an admin by another name.

A reconciliation account that only reads is therefore established at the
credential, not at the role:
[a credential that only reads](#a-credential-that-only-reads).

## A credential that only reads

An application credential can carry access rules, each naming a service type, a
method and a path
([access rules](https://github.com/openstack/keystone/blob/537e65b2b1d4b8e0fe1faa09c8f882a6b2899b21/doc/source/user/application_credentials.rst?plain=1#L171-L228)).
The keystonemiddleware in front of each API compares every request made with the
credential's token against them and answers 401 when none matches
([the check](https://github.com/openstack/keystonemiddleware/blob/9401c513219f86008d1df380a10d57464bb20b2d/keystonemiddleware/auth_token/__init__.py#L545-L588)).
Rules for `GET` that name the requests a run sends leave the credential those
requests and nothing else.

A run sends `compute`, `block-storage`, `network`, `image`, `load-balancer` and
`sharev2` nothing but `GET`. Eleven paths need a rule: `servers/detail` for the
probe and both instance listings, `flavors/detail`, nova's version document,
which the run reads to negotiate the microversion, `volumes/detail`,
`snapshots/detail`, `backups/detail`, `types` for cinder's volume type listing,
`floatingips`, `images`, `lbaas/loadbalancers` and `shares/detail`. A cloud
whose entry sets `observe_network` adds `routers` and `ports`, and the
`floatingips` rule covers the second listing of the addresses. A rule matches a
request's path alone, because keystonemiddleware compares `request.path`
([the match](https://github.com/openstack/keystonemiddleware/blob/9401c513219f86008d1df380a10d57464bb20b2d/keystonemiddleware/auth_token/__init__.py#L586)),
so the `images` rule covers both image listings and the `shares/detail` rule
both share listings. The version documents
gophercloud reads from glance, neutron and octavia before it uses them are
answered before keystonemiddleware sees the request, so they need none
([glance](https://github.com/openstack/glance/blob/a160d42e94dc5ea70cf3aa6d76e6bfaa39e47069/etc/glance-api-paste.ini#L42),
[neutron](https://github.com/openstack/neutron/blob/6dc774b25b9cc9b47dee127bfb41d67975677446/etc/api-paste.ini#L1-L15),
[octavia](https://github.com/openstack/octavia/blob/d3a882b734cdcc176301c77e20cac9f7720451b0/octavia/common/keystone.py#L25-L26)).
The only `POST` a run sends is the token request, once for the listings, once
for the volume types, once for the flavors of a cloud whose entry sets
`include_baremetal`, and once for the network of a cloud that observes it. It
goes to keystone with the credential's secret, before a token exists that a rule
could apply to.

The role behind the credential is still `admin`, which is why the probe passes
and all eight listings it is used for are complete. The restriction is on the
credential: it cannot write, and keystone does not let it create further
credentials unless it was created `--unrestricted`
([restricted credentials](https://github.com/openstack/keystone/blob/537e65b2b1d4b8e0fe1faa09c8f882a6b2899b21/doc/source/user/application_credentials.rst?plain=1#L144-L153)).
The account's password is not restricted by any of it, so it stays out of the
Secret.

An API accepts the credential under two conditions: its `[keystone_authtoken]`
section sets `service_type`, and that type is one the catalog lists. Otherwise
keystonemiddleware answers every request of the credential with 401
([the conditions](https://github.com/openstack/keystonemiddleware/blob/9401c513219f86008d1df380a10d57464bb20b2d/keystonemiddleware/auth_token/__init__.py#L551-L574)).
A rule's `service` is that type. Kolla renders `service_type = volume` for
cinder
([the template](https://github.com/openstack/kolla-ansible/blob/570f2b77142d7145e55f39126e3987002afe7494/ansible/roles/cinder/templates/cinder.conf.j2#L116-L117))
and registers cinder in the catalog as `block-storage` and `volumev3`
([the catalog entries](https://github.com/openstack/kolla-ansible/blob/570f2b77142d7145e55f39126e3987002afe7494/ansible/roles/cinder/defaults/main.yml#L346-L355)),
so cinder refuses the credential there until the setting is overridden.
Kolla renders `service_type = share` for manila
([the template](https://github.com/openstack/kolla-ansible/blob/570f2b77142d7145e55f39126e3987002afe7494/ansible/roles/manila/templates/manila.conf.j2#L34))
and registers manila as `share` and `sharev2`
([the catalog entries](https://github.com/openstack/kolla-ansible/blob/570f2b77142d7145e55f39126e3987002afe7494/ansible/roles/manila/defaults/main.yml#L289-L301)),
while a run reaches manila through `sharev2`, so manila refuses the `sharev2`
rule there until the setting is overridden as well.

A cloud that misses a condition fails the run with an error, never with a
narrowed listing. A nova that cannot validate the rules answers the probe 401,
and the run ends before a listing with
`the clouds.yaml entry "os-prod-eu1" cannot observe the whole cloud: ...`. Any
other API that answers 401 costs its resource type the run's completeness:
`enumerating volume: ...` lands in `stats.errors`, the run ends `failed`, and
the missed-delete pass leaves that type alone. An entry without its secret ends
the run with
`authenticating against the cloud "os-prod-eu1": You must provide an Application Credential Secret`,
and a credential keystone no longer accepts (expired or deleted) ends it with
keystone's refusal after the same `authenticating against the cloud` prefix.

Each path starts with `/**`, because a rule is matched against the whole path
the API receives, and that path carries the API version, on some deployments
the project ID, and on some a prefix the API is served under. `**` matches
across `/`, at the start of a pattern too
([the match](https://github.com/openstack/keystonemiddleware/blob/9401c513219f86008d1df380a10d57464bb20b2d/keystonemiddleware/auth_token/__init__.py#L280-L297)),
so `/**/servers/detail` matches the server listing in each of those shapes, and
`/**/` matches nova's version document in each of them. None of the eleven
matches an image's data, a port or a backup's export record, and ten of them
let a leaked credential read what a run reads and nothing more. The
`shares/detail` rule is the exception, because a rule cannot pin manila's
microversion header: below microversion 2.9 manila's share listing carries
every share's export locations
([the view](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/api/views/shares.py#L134-L137)),
which a run never reads, because it asks for 2.69. A credential of a cloud
whose entry sets `include_manila` therefore tells whoever holds it where every
project's shares are exported.

The buckets take a credential of their own, and the access rules above do not
reach it. A run signs each request to the gateway with the key pair of a gateway
user, by AWS Signature Version 4, and never sends the gateway its Keystone
token. What the key pair can do is decided by the capabilities of that user.
`buckets=read` admits both requests of a run and no write. `metadata=read` and
`users=read` would let whoever holds the key pair read the secret keys of other
gateway users
([the metadata operations](https://github.com/ceph/ceph/blob/e00766e80daaed3bf8722531dad198cf400a8b36/src/rgw/rgw_rest_metadata.h#L33-L43)),
and a run needs neither. The gateway answers a user without the capability 403,
which costs the run its buckets. It never narrows the listing to what the user
owns.

The steps are in
[restrict the account to read requests](/how-to/openstack/reconcile-a-cloud#restrict-the-account-to-read-requests).

## Why adapter settings are checked on the first run

`include_octavia` adds `loadbalancer` to the enumerated types, and it is off by
default because a deployment that runs no octavia would otherwise fail to
enumerate a type it does not have, on every sync, forever. A load balancer is
reported with its listener and pool counts. No octavia notification carries
them, so the sync is their only source: the collector books a load balancer at
zero of both on its create, and the first sync that finds the load balancer out
of `pending_*` and not changed inside the settle window books the counts as a
`sync.update` (see [what a run defers](#what-a-run-defers)). The run counts
that correction as `refreshed` rather than `updated`, and so does every later
one that changes the counts alone
(see [what a run counts as refreshed](#what-a-run-counts-as-refreshed)). Migration `0006_seed_loadbalancer_type.sql` registers the size
schema those two are validated against, so on a database the chain seeded the
corrections land whatever `TALLY_INGEST_REQUIRE_SIZE_SCHEMA` is set to.

A database that already registered `openstack/loadbalancer` keeps its own
document: the migration leaves an operator's row alone rather than fail the
upgrade on the duplicate key, and it reports success either way. Once any schema
is registered it is enforced in both modes (the setting only decides what
happens to a pair nothing registers), so a document that does not accept
`{"listeners": <integer>, "pools": <integer>}` refuses every load balancer
correction with `size_schema: ...`, strict or lax. Compare the row against what
the migration seeds before enabling `include_octavia`:

```sql
SELECT size_schema FROM resource_types
WHERE platform = 'openstack' AND resource_type = 'loadbalancer';
```

Rolling the chain back below 6 deletes that row only while it still holds the
document the migration wrote, marker included. A document that was edited
through `PUT /resource-types/openstack/loadbalancer` is the operator's and
survives the rollback, because the marker is part of what a `GET` answers and
rides along unless it is removed.

`include_manila` adds `share` to the enumerated types, and it is off by default
for the same reason: a cloud without manila has no shared file system service
in its catalog, and a sync of an entry that sets it fails the type on every
run with `enumerating share: building the service client: ...`. Migration
`0019_seed_share_type.sql` registers the size schema a share is validated
against, `size_gb` required and `type` optional, and leaves a row an operator
registered alone, the way migration 6 does for the load balancer.

`include_baremetal` observes the servers on a bare-metal flavor as
`baremetal_server`. It is off by default because it asks more of nova than the
listing of the instances does, compute microversion 2.61 and a credential nova
shows the extra specs to, and because it moves servers to a type an existing
pricing model does not price. The adapter enumerates `baremetal_server` whether
the setting is on or off: a cloud that switched it off again still holds rows of
the type, and only a run that enumerates the type can end them. Migration
`0021_seed_baremetal_server_type.sql` registers the size schema, which requires
`type` alone, and leaves a row an operator registered alone, the way migration 6
does for the load balancer.

`include_rgw` adds `bucket` to the enumerated types. It is off by default,
because a cloud without a Ceph Object Gateway has nothing to answer the listing,
and because the listing needs `rgw_admin` in the clouds.yaml entry. A cloud that
switches it off again no longer enumerates the type. No run then ends a bucket
the projection holds, and each of them is billed at its last volume. Migration
`0022_seed_bucket_type.sql` registers the size schema, a `size_gb` of 0 or more,
and leaves a row an operator registered alone, the way migration 6 does for the
load balancer.

Parsing is strict. A setting the adapter does not know is refused with the key
named rather than ignored, so an operator who misspells `include_octavia` learns
that instead of getting exactly the sync they did not ask for. A blank
`application_key` is refused for the same reason: no resource carries a tag under
it, so a sync that accepted it would book every resource as untagged. The keys
themselves are on
[the clouds file page](/reference/configuration/clouds-file).

Nothing validates `adapter_config` at startup. The cloud name, the platform, and
the adapter of every entry are checked when the process reads the file, and the
framework has no hook for what an adapter makes of its own settings, so a
mistake in one surfaces on the first sync run of that cloud. That run aborts
before it observes anything: it leaves a `sync_runs` row at status `failed`
whose `stats.errors` names the setting, and the endpoint answers 500. The reason
is not in the response, because these errors carry platform detail. It is read
back from the row instead. The `rgw_admin` of a clouds.yaml entry is no adapter
setting. One that is missing or incomplete costs the run its buckets alone.

## A synchronous, bounded run

A sync of one cloud is one call to `POST /internal/sync/{cloud}`, and the run is
synchronous, so the caller learns the outcome from the response rather than by
polling for it
([the Reporting API reference](/reference/api/reporting-api)).

A cloud the configuration does not name is answered 404. A cloud another run is
holding is answered 409, because two syncs of one cloud would diff the same
projection rows against two overlapping observations; the lock behind that
answer lives in the database, so it holds across replicas. A run that recorded
any error at all is answered 500, and its `sync_runs` row holds the reasons.

A run is bounded by `TALLY_REPORTING_SYNC_BUDGET_S`, 45 seconds unless the
deployment sets it. The route holds its response open for the budget and 15
seconds more, where every other route is held to the server's write timeout of
60 seconds, so that a run ends while the connection that asked for it is still
there to be answered. A cloud whose enumeration does not fit the budget
completes no run until the budget is raised
([give a large cloud a longer budget](/how-to/openstack/reconcile-a-cloud#give-a-large-cloud-a-longer-budget)).
The work that budget has to cover does not grow with the outage: the
deleted-servers listing is the one part of a run bounded by how long the cloud
has gone without a completed one, and it is clamped at 24 hours.

The buckets are the one listing that sends a request per resource, so it takes
longer the more of them a cloud holds. It runs last and ends after half of the
time the run has left. An overrun costs the run its buckets, and the other half
is left to book the corrections of the other types.

## A told instant

A told instant is the run's one clock. It is read once and answered for the rest
of the run, so every correction the run books at poll time carries it however
long the run takes, and the 24 hours the deleted-servers window is clamped to
are measured back from it rather than from the wall clock. The run's
`sync_runs.started_at` is it as well, because that column is where the next run
of this cloud opens its window: a told run whose row said `now()` would send the
next one back to the wall clock. `completed_at` is not told. The row of a told
run therefore carries a virtual `started_at` beside the wall instant the run
finished at. The date a request to the object gateway is signed with is not told
either, because the gateway refuses a request dated more than 15 minutes from
its own clock.

The instants told to the runs of one cloud must not go backwards, and nothing
refuses one that does. The bound a run starts from is the newest `started_at` of
the cloud's completed runs, so a run told an earlier instant leaves that bound
where it is, ahead of the instant the run is at. Nova answers a window that has
not happened yet with an empty listing rather than with a refusal, so the run
asks it for the whole 24 hours behind its own instant instead, and logs at warn
level that it did. The deletes older than that window are the ones the absence
pass dates at poll time, the same as after an outage. So are the deletes newer
than the instant the run is at: `changes-since` is a lower bound and nova has no
upper one, so a listing runs to the cloud's own present, and an instance the
cloud destroyed after the run was told it ran would otherwise carry a correction
dated outside the period the run reconciled. What it corrects still lands: a
correction dated behind the newest event of the row it corrects is dated one
microsecond past that event instead, because a correction the fold does not
order last decides nothing. Such a correction carries the instant the row forced
rather than the one the request named.

The seam is there for the development deployment that reconciles the simulated
cloud. That cloud lives in a generated month on a virtual clock, so a sync at
wall time would observe it outside its period.
[The simulated OpenStack world](/explanation/the-simulated-openstack-world)
describes the fake OpenStack API a sync reads it through and the loop that tells
each sync where the month stands.

## What a partial outage does to a run

A service that stops answering must never read as a cloud that holds nothing.
The adapter reports a failure it can attribute to one resource type as an
enumeration error for that type alone. Locating the service in the catalog and
every request of its listing are both such failures, so a cinder that is down
costs the run its volumes and nothing else. Three things follow from such a
failure.

The reason lands in the run's `stats.errors`, naming the type it concerns
(`enumerating volume: ...`), and `stats.error_count` counts it.

The missed-delete pass leaves that type alone. Only a type the run reached the
end of may conclude that a row it did not name is gone, so the volume rows of
the projection keep the state they hold rather than being booked as deleted.

Reaching the end is not enough for a bucket. The gateway answers its names page
by page out of its own store, and when it cannot read the next page it ends the
listing there and still answers 200
([the loop](https://github.com/ceph/ceph/blob/e00766e80daaed3bf8722531dad198cf400a8b36/src/rgw/driver/rados/rgw_bucket.cc#L1900-L1922)).
Before a run books a delete, it therefore asks the gateway for every bucket the
projection holds live and the listing left out. One the gateway does not hold,
or knows no usage of, is gone. One it still holds, or a request that fails, keeps
the run from booking a delete of any bucket. The reason lands in `stats.errors`
as `confirming the absent bucket resources of os-prod-eu1: ...`. This check takes
at most half of the time the run has left, as the listing does.

The run ends `failed`, whatever it corrected for the types that finished. Those
corrections are kept: an enumeration failure is missing information, and the
facts the run did establish are facts either way.

Because the run is `failed`, it does not move the bound the next run starts
from. That bound is the `started_at` of the last run of the cloud that
completed, so the next sync walks the same window again and repairs what the
outage cost, as soon as the service answers.

A flavor listing the cloud refuses is reported the same way. The instances are
still observed, without the sizes nova did not describe, and the instance type
counts as incomplete for the run. A nova that speaks compute microversion 2.47
or later is not asked for its flavors at all: from that microversion on it
reports each server's flavor out of the instance's own record, so an instance
running on a flavor the operator has since retired still says what it is made
of. The microversion is negotiated, not demanded, so an older nova answers the
listing as it always did and the flavor catalog is read as before.

A cloud whose entry sets `include_baremetal` demands compute microversion 2.61
instead. A nova that cannot speak it ends `instance` and `baremetal_server` with
`negotiating the compute microversion 2.61 that reports flavor extra specs: ...`
and is asked for no server. Nova leaves the extra specs out of a server for a
credential its policy does not show them to. The rule is
`os_compute_api:servers:show:flavor-extra-specs`, and before nova 25
`os_compute_api:os-flavor-extra-specs:index`
([the rule](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/policies/servers.py#L109-L138)).
The stock policy grants it to an admin. The first such server fails both types
with
`nova reports the server <id> without flavor extra specs, so it cannot be told from a bare-metal server`,
and none of them is observed. Observing them as instances would move every
bare-metal server to the other type for one run.

A volume listing cinder refuses during the instance pass is reported the same
way, as `enumerating instance: reading the boot volumes: ...`, once per run. The
servers booted from an image are still observed with their whole size. Every
server booted from a volume is observed without a size, which the diff reads as
no evidence: its row keeps the size it holds, `image_id` included, and the
instance type counts as incomplete for the run. A server nova reports without a
root device name is observed without a size as well, because nothing then tells
which of its volumes holds the image. That costs the run nothing else, and the
run logs how many servers it observed that way. Nova reports the root device
only from compute microversion 2.3 on, and only to a credential its policy
grants `os_compute_api:os-extended-server-attributes`. A server whose root
attachment the volume listing does not hold is observed without a size too:
cinder lists an attachment once it is attached, so neither the root of a
shelved server, whose attachment nova only reserves, nor a root still being
attached says anything about the image. The run logs how many servers it
observed that way as well. Cinder ignores `all_tenants` for a caller it does not
treat as an admin and lists that caller's own project alone, so a count well
past the shelved servers points at a credential that is an admin to nova and
not to cinder.

An image glance names no owner for costs the run its images, in the same way and
for the same reason. The collector books such an image to the project of whoever
registered it, which this run has no way to recover, so the image type stays
incomplete rather than that live row being booked deleted. A deactivated image
is not one of these: it still exists, still occupies the store, and is observed
like any other.

A snapshot or a backup cinder lists without a project costs the run that type
in the same way. The first one fails the type with
`enumerating volume_snapshot: cinder reports the snapshot <id> without a project`,
or the same for a backup, the listing is walked to its end and every copy that
names a project is observed, and the missed-delete pass leaves the type's rows
alone. A policy that narrows who may read the project attribute is what
produces one. A cinder that cannot speak microversion 3.18 refuses the backup
listing, which costs the run its backups and nothing else.

A share manila lists without a project costs the run its shares the same way.
The first one fails the type with
`enumerating share: manila reports the share <id> without a project`, once
however many there are in either listing, both listings are walked to their
end, and every share that names a project is observed. A recycle bin listing
that fails after the default one succeeded costs the type as well, because a
share in the recycle bin left out would be booked deleted while it still holds
its storage, and the recycle bin is still walked after the default listing
failed. A manila that cannot speak microversion 2.69 refuses both listings,
and a 401 refuses both too, which is two reasons in `stats.errors` for the one
type, and costs the run its shares and nothing else.

A gateway that refuses the listing of the names costs the run its buckets, and
none is observed. A single bucket it cannot answer costs the type its
completeness, once however many there are, as
`enumerating bucket: reading 1 of 3 buckets failed, the first: ...`, and every
bucket that was read is still observed. A 200 with an empty body is such a
failure: the gateway sends the status before it reads the stats, so a bucket
whose index it cannot read answers that way. A bucket deleted since the names
were listed is answered `NoSuchBucket` and is left out.

A bucket without `usage` has no index or belongs to another zonegroup, and the
gateway knows no size of it. It is not observed, costs the run nothing else, and
the run logs how many there were with the name of the first. A Ceph before
19.2.5, 20.2.2 or 21.1.0 answers such a bucket with an empty body instead, which
fails the type on every run.

A volume type listing that fails costs no resource type its completeness,
because the names describe no resource. The reason lands in `stats.errors` as
`listing the size names of os-prod-eu1: listing the volume types: ...`. The run
ends `failed` and keeps every correction it made; like every failed run, it
does not move the bound the next run starts from. The names an earlier run
stored stay as they are, and collector events go on being resolved by them. A
credential whose access rules have no rule for `types` is one such case: cinder
answers its type listing 401 on every run.

The flavor listing behind the type rules is read the same way. Its failure lands
in `stats.errors` as
`listing the type rules of os-prod-eu1: listing the flavors: ...`, and the
stored rules stay as they are. A flavor listed without extra specs fails the
listing too, with `nova reports the flavor <name> without extra specs`. Nova
leaves them out for a credential that lacks
`os_compute_api:os-flavor-extra-specs:index`, and reading such an answer as a
cloud without a bare-metal flavor would delete its rules.

A run that could not store its rules moves no server between two types and
creates no bare-metal server. The next notification names such a server an
instance, and without the rule it would be booked behind the end of the row the
server left. What the run held back counts as `recent` in `stats.deferred`, and
the next run that stores its rules books it.

A failure that says nothing about any single resource type ends the whole run
before a type is observed: an `adapter_config` that does not parse, a
clouds.yaml entry that cannot be resolved, and a Keystone that refuses the
credentials are all of that kind. Reporting them per type would let a sync
conclude that a cloud it never reached holds nothing.

## What a run defers

A run compares the cloud at the instant it looks with the events the collector
delivered up to then. Nova lists an instance in `building` seconds before it
sends `create.end`, and reports a `terminated_at` seconds before `delete.end`,
so a correction booked at that instant books what the collector is about to
book. A run therefore books no correction for a resource the platform reports
as in transition, or for one whose change lies inside the settle window before
the run. The next run books the correction if the difference is still there.

The adapter reports the evidence, and the framework applies the rules. Whether a
resource is in transition, and when the platform last changed it, comes from
these fields:

| Type | In transition | Last changed |
| --- | --- | --- |
| `instance`, `baremetal_server` | any `OS-EXT-STS:task_state`, or `OS-EXT-STS:vm_state` `building` | `updated`, else `created` |
| `instance`, `baremetal_server` from the deleted listing | never | not reported; the deletion carries `terminated_at` |
| `volume` | one of the twelve statuses below | `updated_at`, else `created_at` |
| `volume_snapshot` | one of the six snapshot statuses below | `updated_at`, else `created_at` |
| `volume_backup` | one of the three backup statuses below | `updated_at`, else `created_at` |
| `floating_ip` | never | `updated_at`, else `created_at` |
| `image` | never | `updated_at`, else `created_at` |
| `loadbalancer` | a `provisioning_status` that starts with `PENDING_` | `updated_at`, else `created_at` |
| `share` | one of the eighteen share statuses below | `created_at`, because manila lists no `updated_at` |
| `bucket` | never | not reported |

Nova sets a task state for every operation in flight and clears it when the
operation ends
([`task_states.py`](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/compute/task_states.py)),
so any task state covers a build, a delete, a resize and every other operation
without a list to maintain. `building` is the `vm_state` of an instance that was
never active
([`vm_states.py`](https://github.com/openstack/nova/blob/ce37978276744e92d91251210a1d9c2784eea375/nova/compute/vm_states.py#L38)).

Cinder holds a volume in `creating`, `deleting`, `managing`, `attaching`,
`detaching`, `reserved`, `restoring-backup`, `backing-up`, `downloading`,
`uploading`, `retyping` or `extending` while an operation on it is in flight.
Its other ten statuses are statuses a volume rests in
([`fields.py`](https://github.com/openstack/cinder/blob/ef0d50cb18d0ceb5d70d500c9a032b0eb66e749b/cinder/objects/fields.py#L168-L190)),
and a status cinder does not define is not a transition. Cinder reports
`updated_at` as null until a volume is first updated, which is why a resource
without an update instant is read at its creation.

Cinder holds a snapshot in `creating`, `deleting`, `updating`, `unmanaging`,
`backing-up` or `restoring`, and a backup in `creating`, `deleting` or
`restoring`, while an operation on it is in flight
([the snapshot statuses](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/objects/fields.py#L113-L126),
[the backup statuses](https://github.com/openstack/cinder/blob/b5de51c977077ee767cb4937f7b2d256382f7ed3/cinder/objects/fields.py#L25-L35)).
Their other statuses, `error` and `error_deleting` among them, are statuses a
copy rests in, so a snapshot or a backup that failed is observed in the state
`error`.

Octavia's `PENDING_CREATE`, `PENDING_UPDATE` and `PENDING_DELETE` are a load
balancer it is still changing
([`constants.py`](https://github.com/openstack/octavia/blob/d3a882b734cdcc176301c77e20cac9f7720451b0/octavia/common/constants.py#L167-L175)).
A load balancer in `PENDING_DELETE` is observed for that reason: left out of the
listing, its row would be a live row the run did not name, and the absence pass
would book its delete before octavia sends `delete.end`. A `DELETED` one is not
observed.

Manila holds a share in `creating`, `deleting`, `manage_starting`,
`unmanage_starting`, `extending`, `shrinking`, `migrating`, `migrating_to`,
`restoring`, `reverting`, `server_migrating`, `server_migrating_to`,
`backup_restoring`, `backup_creating`, `ensuring` or `reverting_to_snapshot`
while an operation on it is in flight
([`TRANSITIONAL_STATUSES`](https://github.com/openstack/manila/blob/415064aa991b1382ddebed47fa6028c96f4b0e3f/manila/common/constants.py#L154-L164)),
and in `creating_from_snapshot` while it copies a snapshot into a new share and
`replication_change` while it promotes a replica. Its other statuses are
statuses a share rests in, `error`, `shrinking_error` and `awaiting_transfer`
among them, and they are observed as manila reads them, so a price list can
bill them through its `state_modifiers`. Manila's share view names no
`updated_at`, so a share's last change is read at its creation: a share
changed inside the window is deferred only through the row's newest event.

The framework decides per correction, once it found the difference:

| Correction | Deferred as `transitional` | Deferred as `recent` |
| --- | --- | --- |
| Create: a live resource the projection holds no live row for | the resource is in transition | the platform changed it inside the window, or the row exists and its newest event is inside it |
| Update: the state, size, project or application differs | the resource is in transition | the platform changed it inside the window, or the row's newest event is inside it |
| Delete the platform reported, from nova's deleted listing | never | the deletion, or the row's newest event, is inside the window |
| Delete by absence: a live row of an enumerated type the listing did not name | never | the row's newest event is inside the window |

The window is `TALLY_REPORTING_SYNC_SETTLE_S` seconds, 60 by default, before the
instant the run looks. An instant after that one counts as inside it too: a
platform clock ahead of the Reporting API's host, or a told instant behind the
cloud's present, dates a change the run cannot place before itself. A resource
the platform gives no instant for is not deferred as recent. 0 turns the window
off, and a resource in transition is deferred all the same.

The row's newest event counts because a run reads the listing before the
projection. An instance created after nova answered, whose `create.end` the
collector delivered before the run read the rows, is a live row the listing did
not name, and without the rule the absence pass would book a delete for an
instance that exists.

A resource in transition is deferred for as long as it stays there, with no
cap: the collector books nothing before the `.end` notification either. One
correction counts once, as `transitional` when both reasons hold, and a
resource that matches its row is no correction and counts nowhere. What a run
deferred is in `stats.deferred` of its `sync_runs` row and in
`tally_sync_resources_deferred_total{cloud, reason}`. Both count corrections a
run did not book rather than distinct resources, so a resource deferred in five
runs counts five times, and a count that stays above zero for one cloud points
at a resource stuck in transition. The volume of a bucket that a run leaves to
the next day counts nowhere either
([the daily volume of a bucket](#the-daily-volume-of-a-bucket)).

A correction a later run books is dated the way any correction is: a create at
the platform's creation instant, a reported delete at `terminated_at`, an update
and a delete by absence at the poll of the run that books them. Cinder dates a
backup at the instant it accepted the request, so a backup a sync finds is
booked from its `created_at`, while the collector books one from its
`backup.create.end`, the instant cinder finished it. The create of a bucket is
dated at the poll. The gateway reports when a bucket was created, but not what
it stored since, so an earlier date would bill the volume of today into months
that are closed.

## How a resource moves between two types

The first run of a cloud after its entry gains `include_baremetal` observes
servers as `baremetal_server` that the projection holds as `instance`. A run
that observes a resource under one type, and finds a live row of the same id
under another type of the adapter it did not observe it under, moves the
resource. A row of a type the adapter does not list belongs to another resource
that shares the id, and the run leaves it alone. A move books a `sync.create`
under the type the run observed and a `sync.delete` of the row the resource
leaves, both at one instant and the create first. The usage of the first type
ends where the usage of the second begins, so no minute is billed twice and none
is left out.

The instant is the one the run books its other corrections at, or one
microsecond past the newest event of either row where that is later. The create
of a resource the projection holds under another type is never dated at the
platform's creation instant, because the time before the run is already booked
under the other type. What was billed before the move stays billed that way: a
server that ran as an instance for half a month is an instance on that half of
the statement, and a finalized period does not change.

The two corrections land in one transaction or not at all, because a create
alone would hold the resource under both types and a delete alone under neither.
Where the Reporting API refuses the create, which a size schema an operator
edited can do, the run books no delete either: the resource stays live under the
type it had, and the run ends `failed` with the refusal in `stats.errors`.

A run holds the pair back for the reasons in the table above, with the newest
event of either row counted. It also holds the pair back in four other cases:

- It did not reach the end of the type the resource leaves.
- It observed the resource without a size, which the size schema of the entered
  type could refuse.
- It could not store the type rules of the cloud.
- The row the resource leaves was deleted, or gained an event newer than the
  move, between the comparison and the booking. A delete dated before that event
  would leave an update behind the end of the resource. The booking waits for the
  collector batches in flight, so it sees the events they store.

All four count as `recent` in `stats.deferred`, and a held-back pair counts once.
The absence pass leaves the row alone as well, so the next run finds the pair as
this one did.

A run with the setting switched off again moves the servers back the same way.
It lists no rule and observes no server that carries one, so it deletes the
stored rules after it moved the servers. While a server it held back is still
live as a `baremetal_server`, the rules stay: without them the next notification
would open an `instance` row beside that one. The run that moves the last server
deletes them. A moved server counts once under `created` and once under `deleted`
of its run.

## The daily volume of a bucket

Nobody sets the size of a bucket. It moves with every upload and every delete,
and at one sync every ten minutes a busy bucket would get up to 144 updates a
day. Each of them would split its usage and be rounded on its own
([what a split does to a total](/explanation/money-and-rounding#what-a-split-does-to-a-total)).
A run therefore books a changed volume only on a UTC day that holds no event of
the bucket yet. The first run that sees a change on a day books it, and that
volume stands until a later day brings another one. A run that finds the volume
unchanged books nothing, and leaves the day open for the next run.

The rule covers the volume alone. A bucket that changed its owner is corrected
at once, with the volume of that instant, however many corrections the day
already holds. A volume a run leaves out is not wrong, only measured again on the
next day, so it counts neither as a correction nor under `stats.deferred`.

## What a run counts as refreshed

Some size members reach Tally through a sync alone. Octavia notifies on a load
balancer and on nothing below it, and the dictionary it publishes names neither
the listeners nor the pools, so the adapter reports `listeners` and `pools` of
every load balancer as members no event carries. Glance's `image.update` is not
booked, so a renamed image, or one whose `os_distro` or `os_version` changed,
reaches Tally through a sync alone, and the adapter reports `name`, `os_distro`
and `os_version` of every image the same way. No notification names the image
of a server booted from a volume, so the adapter reports `image_id` of every
such server the same way too. No notification names a bucket at all, which makes
its `size_gb` another such member. The volumes and the floating IP addresses
report none.

Other members reach Tally through the collector's events, but not through the
events of an older collector. A collector up to v0.9.0 did not book `image_id`
on an instance, so the adapter reports `image_id` of every instance as a member
an older collector did not book. A manila older than 2023.2 names no share type
in its notifications, so the adapter reports `type` of every share the same
way: the sync that books the type of a share such a manila announced counts as
`refreshed`.

The application is the third case. The events of an instance or a volume do carry
it, but neither nova nor cinder sends a notification the collector books when a
user changes a tag. Nova's `compute.instance.update` is not mapped: nova sends it
on every state change of a cloud that sets `notify_on_state_change` and not at
all on any other, and most of those events would say nothing new. A changed tag
therefore reaches Tally with the next event of the resource or with the next
sync, and for a resource nobody touches that is the sync.

An update is counted as `refreshed` rather than `updated` when the observed
state and project match the row, and everything that differs is the application,
a size member no event carries, or one an older collector did not book that the
observation holds and the stored size lacks. Any other member that only one side
holds differs, and so does a member an older collector did not book that the
stored size holds with another value. A state, an owner, or any other member
that differs is something an event could have reported, so such an update stays
`updated`, whatever else it changes, the application included. A row a lost
create left without a size is one of those: the sync that books its whole size
counts as `updated`.

The member an older collector did not book is what an upgrade relies on. The
events it booked carry none of that member, and no stored event is rewritten,
so the first sync after the upgrade books the member on every resource that has
it. Counted as `updated`, those corrections would fire
`TallyReconciliationDriftHigh` on every cloud with more than 50 instances.

Setting the `application_key` of a running cloud does the same. The first sync
after it books the application of every tagged resource no event has named yet
and dates it at its own instant, so the usage of each of them splits there once.
Everything before that instant stays under `untagged`. A tag changed later is
dated the same way, and the time between the change and the sync is billed under
the earlier application. A create is dated at the platform's creation instant, so
a resource no event ever announced is billed under the tag the sync found for the
whole of its life so far.

A `refreshed` count that stays steady, sync after sync, is the sign of two
different keys. The collector reads its key from `TALLY_OSC_APPLICATION_KEY` and
the sync reads its own from the clouds file. Where the two differ, every event
books the value under the one and the next sync puts back the value under the
other, and the usage splits each time. The volume of a bucket counts as
`refreshed` too, at most once per UTC day, at the first sync that sees it
changed. On a cloud with many buckets these syncs spread over the day, so there
the count alone does not tell two keys apart. The `sync.update` events of an
instance or a volume do, because its application changes back with each of them.

The correction itself is the same `sync.update` either way, with the same id
and the same payload. The difference lives in the run's tally alone: `refreshed`
in `stats` of the `sync_runs` row, in the answer of `POST /internal/sync/{cloud}`,
and as `action="refreshed"` on `tally_sync_resources_reconciled_total`. A refresh
is deferred like any other correction, as `transitional` while the load
balancer is in `pending_*` and as `recent` inside the settle window, and a
deferred one is not counted as refreshed.

`TallyReconciliationDriftHigh` sums every action but `refreshed`. A cloud whose
load balancers gain and lose listeners, whose images are renamed, whose buckets
grow, or whose users change the tags of their instances would otherwise fire it
on routine work, and an alert that fires on routine work hides the drift it is
there for. The creates and the deletes of buckets are summed, although no
notification announces them either.
The Reconciliation Drift dashboard still draws `refreshed` as a series of its
own.

## How a run registers the cloud's projects

A cloud whose entry sets `register_projects` has every run read Keystone's
project listing once the resource listings, the volume types and the flavors are
done, and register what it holds in the project registry. A project the registry
does not
hold is registered. A registered one is updated when its name or its facts
changed, and is left alone otherwise, so a run over an unchanged cloud writes
nothing. Each row written carries an audit row under the actor `internal`, the
way a registration by hand carries one under its operator.

The name follows Keystone. A project renamed in Keystone is renamed in the
registry by the next run, and a name an operator set by hand is replaced the
same way. That is why the switch is off unless set: on a cloud whose registry
is curated by hand, the run would undo the curation. The project's domain and
parent are stored under the metadata member `keystone`, and every other member
an operator stored stays. Neither becomes a relation: the registry's relations
say who pays for what, which Keystone's hierarchy does not decide.

A project Keystone no longer lists changes nothing. Its row keeps the usage of
the months it existed in, and an absent project reads the same as one a listing
missed, so a run cannot tell a deletion from an outage and acts on neither.

The listing either registers in full or not at all. One transaction writes
every row, so a row the run cannot read rolls the whole listing back. A listing
that failed, one Keystone cut short at its `list_limit`, and one that names a
project twice or without a name write nothing. Each fails the run with its
reason in `stats.errors`, like the volume types do, and costs no resource type
its completeness: the projects say nothing about the resources the run
compared. `stats.projects` counts what a run registered and updated, and is
zero on a run that wrote nothing.

A collector with `TALLY_OSC_REFRESH_PROJECTS=true` registers a project between
two runs. It passes Keystone's notification of a created or updated project on
to `POST /api/v1/project-refreshes`, and the Reporting API reads that one
project from Keystone with the reconciliation account and applies the same
rule. The collector never holds a Keystone credential, and nothing in the
notification beyond the project's id is stored.

## How a run observes the network

A cloud whose entry sets `observe_network` has every run list its floating IPs,
routers and ports from neutron as the last step, after the corrections are
stored, and keep the result in `network_resources`. The
[network usage report](/how-to/observability/report-network-usage) reads that
table to say which addresses and routers are unbound or idle. The
listing books no event: the corrections a run stores are the same with the
switch on and off, and so are the bills.

The three listings are unfiltered, so an admin account reads the network of
every project, and the adapter joins them by port:

- A floating IP is bound while neutron names a port for it. The instance behind
  it is the one whose port that is, a port with a `compute:` device owner.
- A router is bound while it has an interface on at least one network, and the
  instances behind it are every instance with a port on such a network. Neutron
  names an interface by its device owner: `network:router_interface`, or the
  owner of the interface of a distributed or HA router.
- A port neutron owns itself, the DHCP agent's or the gateway of a router for
  example, holds no traffic of a project's own and counts nowhere.
- Any other port counts as unmeasured: the virtual address of a load balancer, a
  port without an owner that holds an address keepalived moves between
  instances, a trunk's subport. Nothing measures the traffic of such a port,
  so the report cannot call a resource behind it idle.
- A floating IP whose port the listing lacks, created between the two requests,
  is bound with one unmeasured port.

A row keeps the instant its binding began in `binding_since`. A run that finds
the resource bound or unbound as before, on the same port, carries the stored
instant over, and a changed binding or a resource seen for the first time is
stamped with the run's instant. `last_active_day` is the newest day since the
binding began on which one of the instances behind the resource had a busiest
hour of network traffic at or above `TALLY_REPORTING_INSTANCE_IDLE_NETWORK_BPS`,
as the instance usage measurement stored it. It never moves back while the
binding holds, so a deleted instance leaves the day it set.

Each run replaces the rows of the cloud in one transaction and records the
instant in `network_observed_clouds`. A listing that came back empty deletes the
rows, because neutron said the cloud holds nothing. A listing that failed
writes nothing and fails the run with its reason in `stats.errors`, like the
volume types do, and costs no resource type its completeness: the corrections
of the run are kept, and the stored network stays as the last good run left it.
The step is last so that a slow port listing on a large cloud spends the budget
of a run after the corrections, not before them.

## The instants a missed delete is booked at

Two passes book a delete the collector missed, and they date it differently.

The deleted-servers listing asks nova for `deleted=true` bounded by
`changes-since`, at the start of the last completed run less the settle window,
and every server it returns is booked at the `terminated_at` nova reports. The
window is subtracted because a deletion a run deferred happened before that run
started: without it, the next run's listing would no longer name the deletion,
and the absence pass would date it at poll time. A cloud's first run has
no such bound and asks for no deleted servers, because it has no window behind
it to catch up on. The absence pass books what the observation did not name at
poll time, the instant the sync ran.

That window is clamped at 24 hours. A failed run does not move the bound, so a
cloud that has not completed one in a week would otherwise ask nova for a week
of its churn, inside the same budget the live listings share, and time out
before it can complete and move the bound, every following run asking for
more and getting through less. What the clamp leaves out is not lost: those
deletes are booked by the absence pass at poll time, which is the approximation
every other resource type lives with anyway.

The difference between the two instants is what the resource is billed for. A
correction's timestamp is what the lifecycle records as the end of the resource,
so a delete booked at poll time bills every hour between the platform's
termination and the sync that noticed it. The approximation is not corrected
afterwards, because the diff skips a row it already holds as deleted: the first
delete correction of a resource is the one that stands.

That is why a failure of the deleted listing costs the instance type its
completeness even though the live listing succeeded, and the bare-metal server
type with it. The absence pass must not book those deletes at poll time in a run
that could not read the platform's instants, and the failed run leaves the
window to the next one.

A deleted server's entry is not read for its flavor. Where `include_baremetal`
is set, each deletion is reported under `instance` and under `baremetal_server`,
and the run books it for the one the projection holds a live row of.

Nova's servers are the only resources a listing of deletions exists for. A
missed delete of a volume, a volume snapshot, a volume backup, a floating IP, an
image, a load balancer, a file share, or a bucket is found by absence alone and
dated at the poll that found it, so the interval between two syncs of a cloud
bounds how far such a correction can sit past the deletion it records.
