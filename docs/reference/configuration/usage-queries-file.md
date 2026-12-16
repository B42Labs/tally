---
title: Usage queries file
description: The YAML file that holds the four MetricsQL expressions the Reporting API measures the daily usage of OpenStack instances with.
quadrant: reference
audience: operator
---

# Usage queries file

`TALLY_REPORTING_USAGE_QUERIES` names the file the Reporting API and
`tally-reporting-admin measure-instance-usage` read the expressions of the
instance measurement from. Left empty, both use the file embedded in the
binary, which is printed below. A path that cannot be read and a file that
breaks one of the rules below are refused at start, with an error that names
the variable.

[`internal/reporting/instanceusage/queries.go`](https://github.com/B42Labs/tally/blob/main/internal/reporting/instanceusage/queries.go)
reads the file and checks every expression.

## Keys

The file is one YAML document with exactly these four keys:

| Key | Unit of the value |
| --- | --- |
| `cpu` | vCPUs in use |
| `memory` | GiB in use |
| `network` | bytes per second, in and out together |
| `disk` | bytes per second, read and written together |

Each value is a MetricsQL expression that yields one series per instance. The
label `instance_id` of a series carries the instance id the lifecycle events
carry as `resource_id`. A series without the label is ignored. Two series of one
instance in one answer fail the measurement of that cloud.

`{cloud}` is replaced with the name of the cloud that is measured. A cloud name
that holds a character outside the ASCII letters, the digits and `.`, `_`, `:`,
`/`, `@` and `-` is refused, and the cloud is not measured.

## What is refused

Every error starts with the path of the file and names the key or the document:

- a key that is missing or holds an empty expression
- a key other than the four
- a second YAML document
- a placeholder other than `{cloud}`
- an expression without `{cloud}`, which would measure every cloud at once
- `{cloud}` matched with `=~` or `!~`, which would read the cloud name as a
  pattern

`label_replace` is allowed beside `{cloud}`. The
[counter sources file](/reference/configuration/counter-sources-file) refuses
it, because its placeholders take identities from ingested event data.

## What the expressions are wrapped in

The measurement of a day that ends at the instant E runs seven instant queries
at E. `Q` stands for one of the four expressions:

| Value | Query |
| --- | --- |
| mean of `cpu` and of `memory` over the day | `sum_over_time((Q)[1d:5m]) / 288` |
| busiest hour of each of the four | `max_over_time(avg_over_time((Q)[1h:5m])[23h30m:1h])` |
| samples of `cpu` | `count_over_time((Q)[1d:5m])` |

`288` is the number of five-minute steps in a day, so a step without a sample
counts as zero in the mean. `[23h30m:1h]` selects the 24 hours that end inside
the day, and not the one that ends at its start.

## The embedded file

The series names are the ones `tally-openstack-simulator` pushes. A deployment
whose Ceilometer publishes other names, such as `cpu` and `memory_usage`, sets
the variable to a file with those names. Which `resource_id` each meter carries
is on
[the OpenStack metrics pipeline page](/explanation/the-openstack-metrics-pipeline#what-the-resource-id-names).

<!-- refdoc:begin queries -->
```yaml
# The four expressions the daily instance measurement runs against
# VictoriaMetrics, in MetricsQL. TALLY_REPORTING_USAGE_QUERIES names a file that
# replaces this one. Such a file carries the same four keys and no other.
#
# Each expression yields one series per instance, labelled instance_id with the
# instance id the lifecycle events carry. A series without that label is
# ignored, and two series of one instance fail the measurement.
#
# {cloud} is the one placeholder, and every expression has to use it: it becomes
# the cloud that is measured. Match it with = or !=, because =~ and !~ would
# read the cloud name as a pattern.
#
# The series names are the ones the Tally simulator pushes, and a Ceilometer
# that names its meters so is read as it is. One whose own publisher names them
# cpu and memory_usage needs a file with those names.
#
# Ceilometer names the series of the four meters in different ways. cpu and
# memory.usage carry the instance id as resource_id, disk.device.* the instance
# id and a device behind it, and network.* a name, the instance id and a tap
# device. label_replace reads the id out of each of those forms. A network
# series named by a Neutron port id holds no instance id and is not matched.

# vCPUs in use. The counter is in nanoseconds of CPU time.
cpu: |
  sum by (instance_id) (label_replace(
    rate(ceilometer_cpu_total{cloud="{cloud}"}[15m]),
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  )) / 1e9

# GiB in use. The gauge is in MiB.
memory: |
  sum by (instance_id) (label_replace(
    ceilometer_memory_usage{cloud="{cloud}"},
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  )) / 1024

# Bytes per second, in and out together.
network: |
  sum by (instance_id) (label_replace(
    rate(ceilometer_network_incoming_bytes_total{cloud="{cloud}"}[15m]),
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  ))
  +
  sum by (instance_id) (label_replace(
    rate(ceilometer_network_outgoing_bytes_total{cloud="{cloud}"}[15m]),
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  ))

# Bytes per second, read and written together.
disk: |
  sum by (instance_id) (label_replace(
    rate(ceilometer_disk_device_read_bytes_total{cloud="{cloud}"}[15m]),
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  ))
  +
  sum by (instance_id) (label_replace(
    rate(ceilometer_disk_device_write_bytes_total{cloud="{cloud}"}[15m]),
    "instance_id", "$1", "resource_id",
    "(?:.*[^0-9a-f])?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})(?:[^0-9a-f].*)?"
  ))
```
<!-- refdoc:end queries -->
