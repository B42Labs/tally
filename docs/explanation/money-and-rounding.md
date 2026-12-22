---
title: Money and rounding
description: "Why money is decimal end to end, rounded once per dimension, and never summed across currencies."
quadrant: explanation
audience: all
---

# Money and rounding

A statement is checked against an invoice by hand, so the arithmetic behind it
has to be reproducible to the cent. Three rules get that: decimals everywhere,
one rounding step per dimension, and one currency per pricing model version. The
normative text is section 6 of
[the roadmap conventions](https://github.com/B42Labs/tally/blob/main/roadmap/00-conventions.md),
and the single implementation is
[`internal/core/money`](https://github.com/B42Labs/tally/blob/main/internal/core/money/money.go).

## Why decimals end to end

A binary float cannot hold 0.01, so a chain of float multiplications drifts away
from the number a customer can recompute. Money, prices and usage quantities are
therefore decimals from end to end, and a decimal is constructed from a string
or an integer only.

Floats are kept out of the money paths by the `forbidigo` rules in
[`.golangci.yml`](https://github.com/B42Labs/tally/blob/main/.golangci.yml),
which refuse `decimal.NewFromFloat` and `InexactFloat64`. The database stores
money as `NUMERIC`, never as `real` or `double precision`. Every division runs
through the money helpers at an explicit working precision of 28 places, so no
result depends on a package-level default somewhere else.

## Why rounding happens once

A per-dimension cost is computed at full precision and rounded once, half away
from zero, to two decimal places per dimension per usage record. Every aggregate
above it, per resource, per project and per period, is a sum of already-rounded
values. A total therefore always equals the sum of the line items shown beside
it, which is what makes a statement checkable line by line.

`money.Round2` is the single rounding entry point. The three scales the package
fixes are `AmountPlaces` at 2 for a monetary value, `QuantityPlaces` at 4 for a
usage quantity such as `minutes` or a counter, and `RatePlaces` at 6 for the
rate of a pricing adjustment.

An adjustment follows the same rule one level up: each adjustment line is
rounded once, and the chain applies those rounded amounts, so the net a kickback
is computed on is the net the statement prints (decision D7 of
[the commercial pricing roadmap](https://github.com/B42Labs/tally/blob/main/roadmap/05-phase-5-commercial-pricing.md),
see [commercial pricing on relations](/explanation/commercial-pricing-on-relations)).

## What a split does to a total

A usage record is what gets rounded, so every split adds a rounding step. A
resource that keeps one configuration for the whole month is rounded once per
dimension. Change its application in the middle of the month and it is rounded
twice per dimension, once for each part. Two parts worth 0.005 EUR each are
billed at 0.01 EUR each and come to 0.02 EUR, where the unsplit record comes to
0.01 EUR. Every split rounds on its own, so a tag that changes often can shift a
total, the way a state that changes often does.

The volume of a bucket is split by design. A sync books a change of the volume
alone at most once per UTC day, so a bucket whose volume changes every day has
one usage record per day, and each is rounded on its own. At the 0.0001 EUR per
GiB and hour of the shipped model, a day at 1 GiB is worth 0.0024 EUR and is
billed at 0.00 EUR. Below about 2.08 GiB such a bucket is billed nothing.
Between about 2.08 and 4.17 GiB a day is worth between half a cent and a cent,
and is billed at 0.01 EUR.
[Meter object storage](/how-to/openstack/meter-object-storage) says what else to
expect of the daily volume.

A split can cost time as well. A record bills the whole seconds of its interval
and drops the fraction. Where an interval is split at a fraction of a second, both
parts drop what they have left over, and the two together can bill up to a second
less than the one did. A reconciliation run dates its corrections at the instant
it looked, which is hardly ever a whole second, so a tag change a sync books is
such a split.

A total still equals the sum of the line items beside it, per application as well
as per resource, because each of them is a sum of the same rounded values. What
shifts is the total of a month with the split against the total the same month
would have had without it.

## One currency per model version

The currency is defined per pricing model version, and it is EUR today. Values
in different currencies are never aggregated: a sum over two currencies has no
meaning without a rate, and the rate is not something a billing run is allowed
to invent.

## How amounts are rendered

An export keeps the two decimal places a money value was rounded to, so `19.20`
never reaches a customer as `19.2`. A bare decimal drops the trailing zero, so
the money package wraps a monetary value in a type whose JSON marshaller writes
it at exactly two places. A usage quantity is wrapped the same way at four
places, and an adjustment rate at six.
