---
title: Clouds file
description: The YAML file that names the clouds the Reporting API can reconcile, and the settings of the OpenStack adapter.
quadrant: reference
audience: operator
---

# Clouds file

`TALLY_REPORTING_CLOUDS_CONFIG` names the file the Reporting API reads its
clouds from. The file is read once at startup, in
[`cmd/tally-reporting/main.go`](https://github.com/B42Labs/tally/blob/main/cmd/tally-reporting/main.go),
so a file that does not parse or an entry that does not hold refuses the process
rather than failing every request that reaches the sync endpoint.

The variable unset means no clouds are configured. `POST /internal/sync/{cloud}`
then answers 404 with `the configuration names no such cloud` for every cloud.

## Entries

The document holds one key, `clouds:`, whose value is a list of entries in file
order. One entry configures one cloud.

### The entry

<!-- refdoc:begin entry -->
#### `CloudConfig`

CloudConfig is one syncable cloud: which platform it belongs to, which adapter observes it, and the settings that adapter needs.

| Member | Type | Presence | Description |
| --- | --- | --- | --- |
| `cloud` | string | always | Cloud is the cloud name. It is the same name the events carry and the same one the internal sync endpoint takes as its path segment. |
| `platform` | string | always | Platform is the platform the cloud belongs to. It is stated here as well as implied by the adapter, so that a cloud wired to the wrong adapter is caught when the file is read rather than when the events land. |
| `adapter` | string | always | Adapter is the key of the adapter in the registry the process passes to LoadConfig. |
| `adapter_config` | object | always | AdapterConfig is handed to the adapter unchanged. It stays uninterpreted here because only the adapter knows what belongs in it, which is what lets a new provider add settings without touching the framework. |
| `register_projects` | boolean | always | RegisterProjects has every sync of this cloud register the projects the platform lists, and lets the cloud's collector ask for one project at a time. It is off unless set, because a registered name then follows the platform's and replaces a name an operator set by hand. |
| `observe_network` | boolean | always | ObserveNetwork has every sync of this cloud list its floating IPs, routers and ports, and store which address and router is bound and which instances are behind it, for the network usage report. It is off unless set, because the listing of every port costs the platform work on each sync. The events and the bills are the same either way. |
<!-- refdoc:end entry -->

## What is checked at startup

`LoadConfig` in
[`internal/reporting/reconciliation/config.go`](https://github.com/B42Labs/tally/blob/main/internal/reporting/reconciliation/config.go)
checks that:

- the file is readable and parses as YAML.
- `cloud` is set on every entry.
- no cloud name is configured twice.
- `platform` is set.
- `adapter` is set and names an adapter the process registers. The registry
  carries `openstack`.
- the named adapter observes the platform the entry declares.
- an entry that sets `register_projects: true` names an adapter that lists
  projects. Otherwise the error reads
  `cloud "<name>": adapter "<key>" cannot register projects`. The `openstack`
  adapter lists them.
- an entry that sets `observe_network: true` names an adapter that lists the
  network. Otherwise the error reads
  `cloud "<name>": adapter "<key>" cannot list the network`. The `openstack`
  adapter lists it.

An entry is named in the error by its cloud, or by its position as `clouds[0]`
while it carries none.

`adapter_config` is not checked at startup. The framework hands it to the
adapter unchanged and has no hook for what an adapter makes of its own
settings, so a mistake in one surfaces on the first sync run of that cloud. That
run leaves a `sync_runs` row at status `failed` whose `stats.errors` names the
setting, and the endpoint answers 500. The response carries no reason: these
errors carry platform detail. The run's log line and the row are where the
reason is read back.

## The OpenStack adapter

`adapter: openstack` takes six settings, parsed in
[`internal/reporting/reconciliation/adapters/openstack.go`](https://github.com/B42Labs/tally/blob/main/internal/reporting/reconciliation/adapters/openstack.go).

`os_cloud` is required and is a non-empty string. It is the entry in
`clouds.yaml` this cloud authenticates with, and it is unrelated to the `cloud`
of the entry above.

`include_octavia` is optional, is a boolean, and is false by default. True adds
`loadbalancer` to the resource types the adapter enumerates. It is also what
gives a load balancer its listener and pool counts, which octavia's
notifications leave out.

`include_manila` is optional, is a boolean, and is false by default. True adds
`share` to the resource types the adapter enumerates: a sync lists every
project's file shares from manila, those in its recycle bin included, at
microversion 2.69. A cloud without manila leaves it unset, because a sync of an
entry that sets it fails the type where the catalog holds no shared file
system service. A value that is not a boolean is refused with
`include_manila must be a boolean, got <type>`. The example below sets it,
because the simulator serves manila.

`include_baremetal` is optional, is a boolean, and is false by default. True has
a sync observe a server on a bare-metal flavor as `baremetal_server` instead of
`instance`, and store the names of the cloud's bare-metal flavors, by which the
Reporting API moves the collector's events of such a server to the same type. A
flavor is a bare-metal one when its extra spec `resources:VCPU` is `0` and one
that starts with `resources:CUSTOM_` is a positive integer. The setting needs
compute microversion 2.61 and a credential nova shows the extra specs of a
flavor to. Without either, a sync fails `instance` and `baremetal_server` and
observes no server. A value that is not a boolean is refused with
`include_baremetal must be a boolean, got <type>`.
[Meter bare-metal servers](/how-to/openstack/meter-bare-metal-servers) has the
steps.

`include_rgw` is optional, is a boolean, and is false by default. True adds
`bucket` to the resource types the adapter enumerates: a sync lists every bucket
of the cloud's Ceph Object Gateway through its admin API, with the volume each
one stores. The gateway is in no Keystone catalog, so its address and its key
pair are in the `clouds.yaml` entry, as
[the gateway credential](#the-gateway-credential) describes. A value that is not
a boolean is refused with `include_rgw must be a boolean, got <type>`.
[Meter object storage](/how-to/openstack/meter-object-storage) has the steps.

`application_key` is optional and is a string. It is the metadata key a sync
reads off every instance and every volume, and the value under it is the
`application` the resource is reported and billed under. The key is matched
exactly, case included. Whitespace around it is trimmed, and a key that is blank
is refused with `application_key must not be empty`. A line without a value is
refused as well, with `application_key must be a string, got <nil>`. Without the
setting a sync observes no application and corrects none.

`application_key` and the `TALLY_OSC_APPLICATION_KEY` of the cloud's
[collector](/reference/configuration/tally-openstack-collector#the-application-key)
have to name the same key. Nothing compares the two. With two different keys,
the events and the syncs of the cloud overwrite each other's value, and every
overwrite splits the usage of the resource. The symptom is a steady `refreshed`
count: sync after sync corrects the application of resources nobody retagged. The
volume of a bucket counts there as well, at most once per bucket and UTC day. A
key set on the collector alone shows no such count, because the sync then
corrects no application.

Removing the key from both places clears nothing. A resource keeps the
application it was last reported under until it is deleted.
[Report cost by application](/how-to/openstack/report-cost-by-application) has
the steps for setting the key.

Any other key is refused with `unknown setting` and the key named. A key whose
value is of the wrong type is refused with the type it holds.

On an entry that sets `register_projects: true`, the adapter reads the cloud's
projects from Keystone with the same `clouds.yaml` entry: a sync lists them
with `GET /v3/projects`, and a refresh the collector asks for reads one with
`GET /v3/projects/{id}`. Keystone's name replaces whatever name the registry
row held, a name set by hand included. The project's `domain_id` and
`parent_id` are stored under the metadata member `keystone`, and every other
member of the row stays. A listing Keystone cut short at its `list_limit` fails
the run instead of registering part of the cloud.

On an entry that sets `observe_network: true`, every sync lists the floating
IPs, routers and ports of the cloud from Neutron with the same `clouds.yaml`
entry, after the corrections are stored: `GET /v2.0/floatingips`,
`GET /v2.0/routers` and `GET /v2.0/ports`, each unfiltered and followed through
every page. The rows of the cloud in `network_resources` are replaced in one
transaction. An instance is behind a port whose device owner starts with
`compute:`. A port whose device owner starts with `network:` counts nowhere, and
any other port is unmeasured. A failed listing fails the run and leaves the
stored rows as they were.

`OS_CLIENT_CONFIG_FILE` names the `clouds.yaml` gophercloud reads. It is not a
Tally variable; the
[Reporting API settings](/reference/configuration/tally-reporting) page states
what leaving it unset costs.

### The gateway credential

A cloud that sets `include_rgw` has one more member in its `clouds.yaml` entry,
beside `auth`:

```yaml
clouds:
  os-prod-eu1:
    # auth, region_name and interface stay as they are
    rgw_admin:
      endpoint: https://rgw.example.com/admin
      access_key: EXAMPLEACCESSKEY
      secret_key: example-secret-key
```

| Member | Value |
| --- | --- |
| `endpoint` | The http or https URL of the gateway's admin API. It includes the admin path, `rgw_admin_entry` in the gateway's configuration and `admin` by default. |
| `access_key` | The access key of a gateway user with the capability `buckets=read`. |
| `secret_key` | The secret key that belongs to it. |

All three are required. Only Tally reads `rgw_admin`, and every other client of
the file ignores it, an earlier release of the Reporting API included. It is
read from the file `OS_CLIENT_CONFIG_FILE` names and never from the search path,
so a cloud that sets `include_rgw` needs the variable set. A `secure.yaml` beside
that file overrides each member it gives a value. The `cacert` and `verify` of
the entry apply to the gateway as well.

A credential that cannot be used costs a run its buckets and no other type. The
`stats.errors` of the run then hold one of these, behind `enumerating bucket: `:

- `include_rgw needs OS_CLIENT_CONFIG_FILE to name the clouds.yaml that holds rgw_admin`
- `the rgw_admin of the clouds.yaml entry "<name>" lacks <member>`
- `the rgw_admin endpoint of the clouds.yaml entry "<name>" is no http or https URL with a host`
- `listing the bucket names: GET <path> answered 403 <code>`, where the gateway
  refuses the key pair: `InvalidAccessKeyId` for an access key it does not know,
  `SignatureDoesNotMatch` for a wrong secret key, and `AccessDenied` for a user
  without `buckets=read`

## Example

[`deploy/kubernetes/overlays/dev/reconciliation/clouds-config.yaml`](https://github.com/B42Labs/tally/blob/main/deploy/kubernetes/overlays/dev/reconciliation/clouds-config.yaml)
configures the one cloud the development cluster reconciles.

<!-- refdoc:begin example -->
```yaml
# The clouds this dev cluster can reconcile: the one the compose stack's
# simulator serves. The name matches the cloud the simulated month's events are
# booked under, so the sync endpoint and the metering rows meet under os-sim.
clouds:
  - cloud: os-sim
    platform: openstack
    adapter: openstack
    adapter_config:
      # Which entry of the mounted clouds.yaml the adapter authenticates with.
      os_cloud: os-sim
      # The simulator serves Octavia, so the load balancers it reports are part
      # of what a drill compares against the oracle.
      include_octavia: true
      # The simulator serves manila as well, so the file shares it reports are
      # part of what a drill compares against the oracle.
      include_manila: true
      # The simulator serves the extra specs of its flavors, so a sync tells the
      # bare-metal servers of the month from its instances.
      include_baremetal: true
      # The simulator serves the admin API of an object gateway, so a sync books
      # the buckets of the month, which no notification announces. The gateway
      # and its keys are the rgw_admin of the entry in clouds.yaml.
      include_rgw: true
    # The simulator serves the routers and ports of the month, so every sync
    # stores the addresses and routers the network usage report reads.
    observe_network: true
```
<!-- refdoc:end example -->
