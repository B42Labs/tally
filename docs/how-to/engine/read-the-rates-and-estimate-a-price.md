---
title: Read the rates and estimate a monthly price
description: Read the rates of the pricing model that prices a month, and estimate what a flavor, a volume or a floating IP costs over that month, through the Reporting API.
quadrant: how-to
audience: integrator
---

# Read the rates and estimate a monthly price

This guide reads the rates of the pricing model through the Reporting API and
estimates what one resource costs over a whole month at them, the way a tenant
portal or a cost calculator does before a resource is created. Every operation
and every member of its answer is on the
[Reporting API](/reference/api/reporting-api) and the
[schemas](/reference/api/reporting-api-schemas) pages.

An estimate is a list price: the base rated amount of the resource held in one
state and one size over the whole calendar month, before the discounts,
surcharges and kickbacks a statement applies. It is computed by the code a
billing run rates with, so it is the amount a run rates for the same resource
over the same month.

## Before you start

- A Reporting API that reads the engine database: its
  `TALLY_REPORTING_ENGINE_DB_URL` names the engine database as
  `tally_reporting`, the role `tally-engine ensure-reporting-role` sets up. A
  deployment without the variable answers both calls below 404 with the detail
  `this deployment serves no pricing model`.
- The engine database at migration 8, which grants `tally_reporting` the read
  of the pricing model. `tally-engine migrate` applies it and
  `tally-engine migrate-status` prints `migration 8 applied`, as
  [Migrate both databases](/how-to/engine/migrate-both-databases) shows. Below
  it, both calls answer 500 with the detail
  `the pricing model could not be read`.
- A pricing model imported, as
  [Import a pricing model](/how-to/engine/import-a-pricing-model) shows. The
  answers below are those of `pricing/2026-03.yaml`.
- A token of any role, `project` included: a price list has no project to
  scope it by. Issue one as
  [Issue and revoke credentials](/how-to/openstack/issue-and-revoke-credentials)
  shows, and keep it in `TALLY_API_TOKEN`.
- `curl` and `jq` 1.7 or later on the machine. An older `jq` drops the
  trailing zeros of an amount, and prints 148.8 where the API wrote 148.80.

## Read the rates

1. Name the API and the header every call below sends:

   ```sh
   export TALLY_API=https://api.tally.example.com
   auth="Authorization: Bearer $TALLY_API_TOKEN"
   ```

2. Read which model prices the month of an instant, and how many resource
   types it prices:

   ```sh
   curl -sS -H "$auth" "$TALLY_API/api/v1/pricing/rates?at=2026-03-15T12:00:00Z" \
     | jq -c '{pricing_version, currency, period_from, period_to, resource_types: (.resource_types | length)}'
   ```

   ```json
   {"pricing_version":"2026-03","currency":"EUR","period_from":"2026-03-01T00:00:00Z","period_to":"2026-04-01T00:00:00Z","resource_types":12}
   ```

   `at` names an instant, and the answer is the model of the UTC calendar month
   it falls in: the newest version whose `valid_from` is at or before the
   start of that month. A version valid from an instant inside a month
   therefore prices the month after. Leaving `at` out reads the month the
   server's clock is in.

3. Read the prices of one resource type. `platform` and `resource_type`
   narrow the answer, and the dimensions come in the order of the model:

   ```sh
   curl -sS -H "$auth" \
     "$TALLY_API/api/v1/pricing/rates?at=2026-03-15T12:00:00Z&platform=openstack&resource_type=instance" \
     | jq -c '.resource_types[] | .dimensions[], .state_modifiers'
   ```

   ```json
   {"metric":"vcpus","price_per_unit_hour":0.02,"type":"time_gauge"}
   {"metric":"ram_gb","price_per_unit_hour":0.005,"type":"time_gauge"}
   {"metric":"disk_gb","price_per_unit_hour":0.001,"type":"time_gauge"}
   {"metric":"egress_gb","price_per_unit":0.09,"type":"counter"}
   [{"factor":0,"name":"shelved"},{"factor":0.5,"name":"shutoff"}]
   ```

   A `time_gauge` dimension is priced per unit and hour held, a `counter`
   dimension per unit measured. A state modifier multiplies the `time_gauge`
   amounts of a resource in that state, and a state the list does not name is
   priced unmodified.

4. Read the prices of a resource type that is priced by type. Its `time_gauge`
   dimension carries `price_per_unit_hour_by_type` in place of
   `price_per_unit_hour`, one price per `type`:

   ```sh
   curl -sS -H "$auth" \
     "$TALLY_API/api/v1/pricing/rates?at=2026-03-15T12:00:00Z&platform=openstack&resource_type=baremetal_server" \
     | jq -c '.resource_types[] | .dimensions[]'
   ```

   ```json
   {"metric":"count","price_per_unit_hour_by_type":[{"name":"bm1.gpu","price_per_unit_hour":12.5}],"type":"time_gauge"}
   ```

## Estimate a monthly price

1. Estimate a flavor by sending its three quantities under the metric names
   of the model. A member no dimension prices, such as a flavor name, is
   ignored:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"instance","state":"active","usage":{"vcpus":4,"ram_gb":8,"disk_gb":80},"at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '(.dimensions[] | {metric, quantity, amount}), {state_modifier, total, currency}'
   ```

   ```json
   {"metric":"vcpus","quantity":4.0000,"amount":59.52}
   {"metric":"ram_gb","quantity":8.0000,"amount":29.76}
   {"metric":"disk_gb","quantity":80.0000,"amount":59.52}
   {"metric":"egress_gb","quantity":0.0000,"amount":0.00}
   {"state_modifier":1.0000,"total":148.80,"currency":"EUR"}
   ```

   March has 744 hours. A priced metric the usage leaves out, `egress_gb`
   here, is listed at 0.00, and a counter is rated from the quantity the usage
   carries under its metric.

2. Estimate the same flavor shut off. The state modifier halves every
   `time_gauge` amount:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"instance","state":"shutoff","usage":{"vcpus":4,"ram_gb":8,"disk_gb":80},"at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{state_modifier, total}'
   ```

   ```json
   {"state_modifier":0.5000,"total":74.40}
   ```

3. Estimate a 100 GB volume of the type `hdd`. `type` selects a type
   modifier:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"volume","state":"in-use","usage":{"size_gb":100,"type":"hdd"},"at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{total, currency}'
   ```

   ```json
   {"total":3.72,"currency":"EUR"}
   ```

4. Estimate a floating IP. It is priced by its existence, so the request
   carries no usage:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"floating_ip","at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{total, currency}'
   ```

   ```json
   {"total":3.72,"currency":"EUR"}
   ```

5. Estimate a bare-metal server, which the model prices by its flavor. The
   request names the flavor under `type`:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"baremetal_server","usage":{"type":"bm1.gpu"},"at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{total, currency}'
   ```

   ```json
   {"total":9300.00,"currency":"EUR"}
   ```

   A usage without a `type`, or with one the model does not name, is refused
   with the detail `the pricing model does not price this type`.

6. A resource type the model does not price is refused rather than priced at
   zero:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"image","at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{status, detail, errors}'
   ```

   ```json
   {"status":422,"detail":"the pricing model does not price this resource type","errors":[{"loc":"body.resource_type","msg":"is not priced on this platform"}]}
   ```

   A usage that carries `minutes` or `count`, which the engine derives, a
   value no quantity is read from, such as a flavor name under `vcpus`, and a
   negative quantity are refused the same way, with the error at
   `body.usage.<member>`.

## Check the result

1. The total is the sum of the amounts, each rounded to two places before it
   is added:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"instance","state":"active","usage":{"vcpus":4,"ram_gb":8,"disk_gb":80},"at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq '([.dimensions[].amount] | add * 100 | round) == (.total * 100 | round)'
   ```

   ```text
   true
   ```

2. The estimate names the version and the month of the rates it was priced
   at:

   ```sh
   curl -sS -H "$auth" -H 'Content-Type: application/json' \
     -d '{"platform":"openstack","resource_type":"floating_ip","at":"2026-03-15T12:00:00Z"}' \
     "$TALLY_API/api/v1/pricing/estimates" \
     | jq -c '{pricing_version, period_from, period_to}'
   ```

   ```json
   {"pricing_version":"2026-03","period_from":"2026-03-01T00:00:00Z","period_to":"2026-04-01T00:00:00Z"}
   ```
