---
title: Pricing model file
description: "The YAML file a pricing catalog is imported from: its schema, its versioning and how a price is written."
quadrant: reference
audience: operator
---

# Pricing model file

A pricing catalog is a YAML file imported once with
`tally-engine pricing import <file>` and referred to afterwards by its
`version`, which every rated record carries. A price change is a new version and
a new import, so what an earlier run billed is never rewritten.

A price is written as a string or as a number. Either way it keeps the digits
the file spells and reaches `decimal.NewFromString` as that text, so nothing
between the file and the amount goes through a float. `valid_from` is an RFC
3339 timestamp; `ParseDocument` in
[`internal/engine/pricing/pricing.go`](https://github.com/B42Labs/tally/blob/main/internal/engine/pricing/pricing.go)
parses it and stores it as UTC, so a file that writes an offset selects the same
periods as one that writes `Z`.

## Schema

The file is held to
[`internal/engine/pricing/pricing.schema.json`](https://github.com/B42Labs/tally/blob/main/internal/engine/pricing/pricing.schema.json),
which is embedded in the binary. `pricing` is keyed by platform and then by
resource type.

### The objects

<!-- refdoc:begin schema -->
`Tally pricing model`, an object.

#### `root`

| Property | Type | Required | Constraints |
| --- | --- | --- | --- |
| `version` | string | yes | minLength 1 |
| `valid_from` | string | yes | none |
| `currency` | string | yes | `^[A-Z]{3}$` |
| `pricing` | object | yes | minProperties 1; values object (minProperties 1; values [resource](#resource)) |

No other property is allowed.

#### `resource`

| Property | Type | Required | Constraints |
| --- | --- | --- | --- |
| `dimensions` | array of [dimension](#dimension) | yes | minItems 1 |
| `state_modifiers` | object | no | values [price](#price) |
| `type_modifiers` | object | no | values [price](#price) |

No other property is allowed.

#### `dimension`

| Property | Type | Required | Constraints |
| --- | --- | --- | --- |
| `metric` | string | yes | minLength 1 |
| `type` | enum | yes | `time_gauge`, `counter` |
| `price_per_unit_hour` | [price](#price) | no | none |
| `price_per_unit_hour_by_type` | object | no | minProperties 1; values [price](#price) |
| `price_per_unit` | [price](#price) | no | none |

No other property is allowed.

Exactly one of these alternatives holds:

- `price_per_unit_hour` is required, `price_per_unit` is absent, `type` is `time_gauge`
- `price_per_unit_hour_by_type` is required, `price_per_unit` is absent, `type` is `time_gauge`
- `price_per_unit` is required, `price_per_unit_hour` is absent, `type` is `counter`

#### `price`

A number at least 0, or a string matching `^[0-9]+(\.[0-9]+)?$`.
<!-- refdoc:end schema -->

## Semantics

A `time_gauge` dimension is priced per unit and hour. The usage record carries
`minutes`; the hours are those minutes divided by 60, and the amount is the
hours times the quantity times `price_per_unit_hour`, times the state modifier
and the type modifier.

A `time_gauge` dimension carries one price, or one price per type under
`price_per_unit_hour_by_type`. The second form takes the price the usage's
`type` names, exactly as it is spelled, and multiplies it by the hours, the
quantity and the state modifier. A usage that carries no type, or one the map
does not name, is billed at `0.00` for that dimension and counted per platform,
resource type and type as `unpriced_types` in the run's stats. A resource type
that sets `type_modifiers` beside such a dimension is refused, because a type is
priced once.

A `counter` dimension is priced per unit. The amount is the counter's value
times `price_per_unit`, whatever state the resource was in. Neither modifier
applies to a counter: a gigabyte of egress costs what it costs however the
resource it left was running. A counter carries neither
`price_per_unit_hour` nor `price_per_unit_hour_by_type`.

`state_modifiers` is keyed by the state a usage record was in. A state the map
does not name is billed at `1`, and so is every state where the entry names no
modifier at all. The factor is rounded to four places before anything is billed
at it, which is the scale a statement prints it at.

`type_modifiers` is keyed by the value the usage carries under `type`, the size
member a volume and some servers carry. A resource that reports no type is
billed unmodified. For an OpenStack volume the value is the volume type's name
on a cloud a reconciliation run reads, and the type's id on a cloud nothing
reconciles, because cinder's notifications carry the id and only a run stores
the names the Reporting API resolves it by
([Size names](/reference/formats/canonical-event#size-names)). For an OpenStack
volume backup the value is `full` or `incremental`, which the collector and a
reconciliation run both report as it is. For an OpenStack share the value is the
name of its share type, which manila names on the bus from 2023.2 on and in its
listing on every release; a share an older manila announced is billed
unmodified until the first sync books its type.

A resource type the model does not price is not billed as free. Its resources
are skipped and counted per platform and resource type, and the count reaches an
operator as `unpriced` in the run's stats.

A model carries one currency, and every amount a run rates with it is in that
currency.

The parser refuses a file before it becomes a version. It names the line, and it
refuses:

- a file holding more than one YAML document, because the model belongs in the
  first and a second one would be stored under a version that prices none of it.
- a mapping key that is not a string, and a key set twice.
- a scalar that is neither a string nor a number. An unquoted
  `2026-03-01T00:00:00Z` is a timestamp and an unquoted `true` is a boolean, and
  the message says which scalar to quote.
- a document nested more than 64 levels deep, one expanding to more than
  1048576 values, and one expanding to more than 16777216 bytes, which is what
  nested anchors do.
- an anchor that holds itself.

The reader that follows the parser refuses a document the schema rejects, a
`valid_from` that is not RFC 3339, a resource type that prices one metric twice,
which would bill that metric twice under one name, and a resource type that sets
`type_modifiers` beside a dimension priced by type. The refusals live in
[`internal/engine/pricing/parse.go`](https://github.com/B42Labs/tally/blob/main/internal/engine/pricing/parse.go)
and the file beside it.

## Example

[`pricing/2026-03.yaml`](https://github.com/B42Labs/tally/blob/main/pricing/2026-03.yaml)
is the model the repository ships.

<!-- refdoc:begin example -->
```yaml
# The pricing model of the concept's worked examples
# (docs/explanation/worked-examples.md). A price may be written as a number or as a string: either
# way it keeps the digits spelled here and is read with decimal.NewFromString,
# never through a float. `tally-engine pricing import` loads this file.
# The volume_snapshot, volume_backup, share, baremetal_server and bucket entries
# are not part of the worked examples.
version: "2026-03"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"

pricing:
  openstack:
    instance:
      dimensions:
        - metric: "vcpus"
          type: "time_gauge"
          price_per_unit_hour: "0.02"
        - metric: "ram_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.005"
        - metric: "disk_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.001"
        - metric: "egress_gb"
          type: "counter"
          price_per_unit: "0.09"
      state_modifiers:
        shelved: "0.0"
        shutoff: "0.5"
    volume:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0001"
      type_modifiers:
        ssd: "1.0"
        hdd: "0.5"
    volume_snapshot:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.00008"
    volume_backup:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.00006"
      type_modifiers:
        full: "1.0"
        incremental: "0.5"
    share:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.00012"
      type_modifiers:
        default: "1.0"
        replicated: "2.0"
    baremetal_server:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour_by_type:
            bm1.gpu: "12.50"
    bucket:
      dimensions:
        - metric: "size_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0001"
    floating_ip:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour: "0.005"

  hetzner:
    server:
      dimensions:
        - metric: "vcpus"
          type: "time_gauge"
          price_per_unit_hour: "0.015"
        - metric: "ram_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.004"
        - metric: "disk_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0008"
      state_modifiers:
        "off": "0.5"

  stackit:
    server:
      dimensions:
        - metric: "vcpus"
          type: "time_gauge"
          price_per_unit_hour: "0.025"
        - metric: "ram_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.006"
        - metric: "disk_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.0012"

  ionos:
    server:
      dimensions:
        - metric: "cores"
          type: "time_gauge"
          price_per_unit_hour: "0.022"
        - metric: "ram_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.005"

  gardener:
    shoot:
      dimensions:
        - metric: "worker_count"
          type: "time_gauge"
          price_per_unit_hour: "0.10"
      state_modifiers:
        hibernated: "0.0"

  harbor:
    repository:
      dimensions:
        - metric: "storage_gb"
          type: "time_gauge"
          price_per_unit_hour: "0.00005"
        - metric: "egress_gb"
          type: "counter"
          price_per_unit: "0.12"
        - metric: "pulls"
          type: "counter"
          price_per_unit: "0.0"
```
<!-- refdoc:end example -->

## See also

The [metering separated from rating](/explanation/metering-separated-from-rating)
page states why usage and price are two passes, and
[money and rounding](/explanation/money-and-rounding) states the arithmetic every
amount above is computed with. A client reads the rates of the version that
prices a month through the [Reporting API](/reference/api/reporting-api).
