---
title: Book the late events as a credit note
description: Release the notifications the simulator held back, see the engine find them as late, book them as a correction of the closed month, read the credit notes and close the correction.
quadrant: tutorial
audience: all
---
<!-- Shown output captured on 2026-12-21 from commit f2da5ad with kind v0.33.0, kubectl v1.37.0, Docker Engine 29.10.2, Go 1.27.5 on Ubuntu 24.04.5 LTS. -->

# Book the late events as a credit note

In this lesson you let the simulator publish the 97 notifications it held back,
see the engine find them as late arrivals, book them as a correction of the
month you closed, read the credit notes the correction writes, and close the
correction.

At the end the simulator container has exited after publishing its held share,
the engine database holds one finalized correction of `2026-07` beside the
finalized run, the credit notes are under `~/tally-tutorial/2026-07-notes`, and
`CORRECTION_ID` is in the shell. This is the last lesson of the billing track.

This lesson takes about 5 minutes.

## Before you start

- The state
  [Finalize the month and export it](/tutorials/finalize-the-month-and-export-it)
  leaves:

  - everything Attribute a tenant to its Gardener project left;
  - `2026-07` finalized on `RUN_ID`;
  - the three export directories `~/tally-tutorial/2026-07-final`,
    `2026-07-final-again` and `2026-07-final-csv`;
  - the simulator still holding its 97 notifications.

- The shell that holds the port-forward Meter and rate your first month
  started: a correction meters the month again and reads the egress counter
  from the store through it.
- Docker running, with the three containers of the simulator stack.
- `jq` on the path, which the `make check-tools` of lesson 1 called.

If you closed that shell, restore it with this block:

```sh
export TALLY_ENGINE_DB_URL='postgres://tally:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_engine?sslmode=disable'
export TALLY_ENGINE_REPORTING_DB_URL='postgres://tally_engine:tally-dev-password@db.tally.127-0-0-1.nip.io:5432/tally_reporting?sslmode=disable'
export TALLY_ENGINE_COUNTER_SOURCES=deploy/kubernetes/overlays/dev/counter-sources.yaml
export TALLY_ENGINE_VM_URL=http://127.0.0.1:8428
kubectl --context kind-tally -n tally port-forward svc/victoriametrics 8428:8428 &
export RUN_ID="$(jq -r .run_id ~/tally-tutorial/2026-07-final/run.json)"
```

No registry call follows, so this lesson needs no token and no `tally-ca.crt`.
The correction meters, so it needs the four engine variables and the
port-forward. `RUN_ID` is read back off the finalized export's `run.json`, and
this lesson reads it only to compare it with what `periods list` prints.

A connection error from any `go run` command means the cluster is not up, and
`kind get clusters` then prints nothing. That is cured by
[Set up your local Tally](/tutorials/set-up-your-local-tally).

## Release the held share

1. Read the simulator's clock:

   ```sh
   curl -s http://127.0.0.1:8091/clock
   ```

   ```json
   {"virtual_now":"2026-07-06T10:32:33Z","factor":0,"published":15878,"total":15975,"held":97,"holding":true,"period_from":"2026-07-01T00:00:00Z","period_to":"2026-08-01T00:00:00Z"}
   ```

   `factor` 0, `published` 15878, `total` 15975, `held` 97 and `holding` true
   have to match, the state Simulate a month of OpenStack left the simulator
   in. `virtual_now` is your own.

2. Let the held notifications out:

   ```sh
   curl -s -X POST http://127.0.0.1:8091/release
   ```

   ```json
   {"virtual_now":"2026-07-06T10:32:33Z","factor":0,"published":15878,"total":15975,"held":0,"holding":false,"period_from":"2026-07-01T00:00:00Z","period_to":"2026-08-01T00:00:00Z"}
   ```

   The route answers with the document as it stood the moment before the
   release, with `held` 0 and `holding` false, the two members the release
   changed. `published` 15878, `total` 15975, `held` 0 and `holding` false have
   to match, and `virtual_now` is your own.

   The 97 notifications go onto the bus at once, each under the July timestamp
   it always carried. That is what a late arrival at the Reporting API is: an
   event inside July received after the run that billed July read the month.
   `held-back` is the switch that kept them off the bus:
   [the fault switches](/explanation/the-simulated-openstack-world#the-fault-switches).

   A 409 with `the held-back notifications were already released`, or a refused
   connection, means the release was sent before, because the simulator exits
   once its share is out. A 409 with
   `the month is still publishing; release once /clock reports holding true`
   means
   [Simulate a month of OpenStack](/tutorials/simulate-a-month-of-openstack) did
   not finish.

## Watch the notifications arrive

1. Sum the collector's counters over their `event_type` labels:

   ```sh
   curl -s http://127.0.0.1:8090/metrics | awk '
     /^tally_collector_consumed_total/ { c += $2 }
     /^tally_collector_skipped_total/ { s += $2 }
     /^tally_collector_unparseable_total/ { u += $2 }
     /^tally_collector_buffer_depth/ { d = $2 }
     END { print "consumed", c, "skipped", s, "unparseable", u, "depth", d }'
   ```

   ```text
   consumed 2249 skipped 13726 unparseable 0 depth 0
   ```

   Repeat the read until `depth` reads 0. The four numbers have to match. 2249
   is the 2152 Simulate a month of OpenStack counted plus the 97, 13726 is
   unchanged because the held share carried only billable transitions, and a
   depth of 0 is the outbox drained into the Reporting API.

2. Read the clock once more:

   ```sh
   curl -sS http://127.0.0.1:8091/clock
   ```

   ```text
   curl: (7) Failed to connect to 127.0.0.1 port 8091 after 0 ms: Couldn't connect to server
   ```

   The simulator's run ended once the whole month was out, so the control
   endpoint answers nothing and the container has exited. `-S` shows the error
   that `-s` alone hides, and the wording after `(7)` is your own `curl`'s.

   From now on the `openstack-db-exporter` scrape job has no target, so
   `TallyScrapeTargetDown` fires for it about five minutes later, beside the
   `ceilometer` one Watch the month in Grafana found. That is the designed
   state between simulator runs.

## Ask the month what arrived late

1. Report what reached the reporting database after the finalized run read it:

   ```sh
   go run ./cmd/tally-engine detect-late --period 2026-07
   ```

   ```text
   run 10e18454-9967-42f7-b9ea-412c676b29b9 read 2026-07 at 2026-12-21T22:31:25Z
   os-sim/openstack/floating_ip/c29ed24a-4466-41ec-a969-21793769b2b6: 1 late events, last received 2026-12-21T22:31:40Z
   os-sim/openstack/instance/012bb92d-00e2-4b8c-98ed-acb42e292d0f: 1 late events, last received 2026-12-21T22:31:40Z
   os-sim/openstack/instance/036e1d8b-c9c6-4f38-8afd-cc72837c7a79: 1 late events, last received 2026-12-21T22:31:40Z
   ```

   92 more lines of the same shape follow, one per resource, and the report
   ends with these two lines:

   ```text
   os-sim/openstack/volume/ff0cec9c-b6d1-497f-843d-e60d182114dc: 1 late events, last received 2026-12-21T22:31:40Z
   book them with tally-engine correct --period 2026-07
   ```

   The report names 96 resources, 95 of them with one late event and 1 with two,
   which is the 97: 62 instances, 32 volumes, a floating IP and a share. The
   resource ids and their counts are the seed's and have to match, while the
   run id, which is `RUN_ID`, the snapshot and every `last received` instant
   are your own.

   A late event is one whose `received_at` is after the instant the finalized
   run read the month and whose timestamp is inside July. The report reads and
   changes nothing:
   [corrections](/explanation/billing-period-lifecycle-and-corrections#corrections).

   `no events arrived later` means the collector has not delivered the share
   yet, which the counter read above shows. An error
   `2026-07 has no finalized run, and late events are late against one: tally-engine run --period 2026-07 and tally-engine finalize produce it`
   means Finalize the month and export it was skipped.

## Book them as a correction

1. Meter the month again and diff it against the finalized run:

   ```sh
   go run ./cmd/tally-engine correct --period 2026-07
   ```

   ```text
   run 7415c15b-6f1a-44b5-b145-e86cc7409ef1 completed as a correction of run 10e18454-9967-42f7-b9ea-412c676b29b9 for 2026-07 with pricing model 2026-03
   metered 895 candidates into 1409 usage records and 3702 rated records
   171 deltas and 5 adjustment deltas in 5 credit notes
   warnings recorded in runs.stats: 0 metering, 0 counter, 0 attribution, 0 adjustment, 2 unpriced resource types, 0 unpriced types, 0 unreadable fields, 0 unregistered projects
   ```

   The `metered` line, `171 deltas and 5 adjustment deltas in 5 credit notes`
   and the warnings line have to match. Both run ids are your own, the second
   being `RUN_ID`.

   A correction is a run of its own that names the run it corrects. It meters
   the month again in full with the finalized run's pricing model, diffs the
   amounts against the finalized run per resource, project, dimension and
   application, and stores the non-zero deltas. The finalized run stays as it
   is.

   The counts moved because the 97 notifications changed the histories. There
   are 895 candidates rather than 893: the two new ones are resources whose
   every July notification was held, so the finalized run never saw them, a
   floating IP that outlives the month and a worker of `alpha` that was created
   and deleted within one day. The usage records are 1409 and the rated records
   3702, rather than 1334 and 3519. The warnings line reads `0 metering`: the 35
   `history_starts_without_create` warnings of Meter and rate your first month
   are gone because every create is in the history now. The 171 deltas reach
   five of the six projects, and all five adjustment lines of the month moved
   with their bases, which is the `5 adjustment deltas`.

   Which way a delta goes depends on which notification was held. A held delete
   left the finalized run without the resource's end, so it billed the resource
   to the end of the month, and the correction credits the hours after the
   delete. A held create left it without the resource's start, so it billed
   nothing before the first event it had, and the correction debits the hours
   the resource lived. Both are among the 97: of the CI tenant's 31 runners in
   its note, 18 are credits and 13 are debits, and across all five notes 37
   line items are credits and 28 debits.

2. Put the first id on the first line of your own output in place of this one:

   ```sh
   export CORRECTION_ID=7415c15b-6f1a-44b5-b145-e86cc7409ef1
   ```

   Every command below reads `CORRECTION_ID`.

3. Read what stands there instead if the correction printed something else:

   - An error opening on `the billing period is not finalized` means Finalize
     the month and export it was skipped.
   - `no deltas: the finalized numbers of 2026-07 stand` on the third line
     means the release never reached the database, which the counter read above
     shows.
   - An error opening on `another run of this period is in progress` means
     another `tally-engine correct` of this period is live, in this shell or in
     another one. Let that run end; the hourly tick is not it, because the tick
     leaves a finalized month alone.
   - A non-zero `counter` count on the warnings line means the port-forward
     died before the correction read the store. Start it again and run the
     correction again.

## Read the credit notes

1. Export the correction:

   ```sh
   go run ./cmd/tally-engine export --run "$CORRECTION_ID" --format json --out ~/tally-tutorial/2026-07-notes
   ```

   ```text
   run 7415c15b-6f1a-44b5-b145-e86cc7409ef1 exported for 2026-07 as json into /home/claude/tally-tutorial/2026-07-notes
   wrote run.json and 5 credit notes
   wrote kickbacks.json with 1 kickback deltas
   ```

   `wrote run.json and 5 credit notes` and
   `wrote kickbacks.json with 1 kickback deltas` have to match. The run id and
   the home directory are your own. A correction is exported the way a run is,
   and what it writes is a credit note per project and the kickback deltas
   rather than statements and kickbacks.

2. List what the export wrote:

   ```sh
   ls ~/tally-tutorial/2026-07-notes
   ```

   ```text
   credit-note-garden-sim%2Falpha.json
   credit-note-os-sim%2F018504a6cc10019a40e3f9eef4dae529.json
   credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   credit-note-os-sim%2F34e991db9fc6466f8ca69b43f70fce65.json
   credit-note-os-sim%2Fd5a8024946ddf673277b9e2490643a2c.json
   kickbacks.json
   run.json
   ```

   Five `credit-note-<key>.json` files stand beside `run.json` and
   `kickbacks.json`, one per project a delta reached. `beta` has none, because
   no notification of its tenant was held. The seven names have to match.

3. List every credit note with its total:

   ```sh
   jq -r '.statements[] | "\(.cloud)/\(.project_id)\t\(.total)"' ~/tally-tutorial/2026-07-notes/run.json
   ```

   ```text
   garden-sim/alpha	-804.04
   os-sim/018504a6cc10019a40e3f9eef4dae529	2894.94
   os-sim/10e287d5788957a2a331cabd1b5dccdf	-484.84
   os-sim/34e991db9fc6466f8ca69b43f70fce65	-8.23
   os-sim/d5a8024946ddf673277b9e2490643a2c	-17.79
   ```

   One signed total per note, a negative one a credit and a positive one a
   debit. All five have to match. Each note comes from held transitions of the
   tenant it covers.

   The one debit is that of `018504a6cc10019a40e3f9eef4dae529`, and nearly all
   of it is one bare-metal server. Its create was held, so the finalized run
   knew no size of it and billed it at 0.00, and the correction books 3204.34
   for it before the discount of the group. `alpha`'s credit is the largest and
   the CI tenant's the next.

   `34e991db9fc6466f8ca69b43f70fce65`'s note holds a share among its four line
   items: the delete of the share was held, so the finalized run billed its
   50 GB to the end of the month, and the correction credits the hours after the
   delete, 3.01.

4. Read the head of the CI tenant's note:

   ```sh
   jq '{corrects_run_id, items: (.line_items | length), base_delta, adjustments, net_delta, kickback_delta, total}' ~/tally-tutorial/2026-07-notes/credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   ```

   ```json
   {
     "corrects_run_id": "10e18454-9967-42f7-b9ea-412c676b29b9",
     "items": 31,
     "base_delta": -570.41,
     "adjustments": [
       {
         "type": "discount",
         "relation_type": "managed_by",
         "relation_target": "cloudhouse",
         "relation_id": "4d0b2f92-18eb-446b-88c6-574c32b641fb",
         "scope": "all",
         "rate": 0.150000,
         "old": -87.87,
         "new": -2.30,
         "delta": 85.57
       },
       {
         "type": "kickback",
         "relation_type": "managed_by",
         "relation_target": "cloudhouse",
         "relation_id": "4d0b2f92-18eb-446b-88c6-574c32b641fb",
         "scope": "all",
         "rate": 0.100000,
         "old": 49.79,
         "new": 1.31,
         "delta": -48.48
       }
     ],
     "net_delta": -484.84,
     "kickback_delta": -48.48,
     "total": -484.84
   }
   ```

   `corrects_run_id` is `RUN_ID` and is your own, and the rest has to match.
   The note carries 31 line items and a `base_delta` of -570.41, the corrected
   base cost being 15.36 in place of 585.77. Each `adjustments` entry carries
   `old`, `new` and `delta`: the discount moves from -87.87 to -2.30, fifteen
   percent of the corrected base, so its delta is 85.57; the kickback moves
   from 49.79 to 1.31, ten percent of the corrected net of 13.06, so its delta
   is -48.48. `net_delta` -484.84 is the base delta plus the discount delta,
   `kickback_delta` is the kickback's delta, and `total` is the net delta.

5. Read the first line item of that note:

   ```sh
   jq '.line_items[0]' ~/tally-tutorial/2026-07-notes/credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   ```

   ```json
   {
     "resource_type": "instance",
     "resource_id": "012bb92d-00e2-4b8c-98ed-acb42e292d0f",
     "platform": "openstack",
     "application": "untagged",
     "dimensions": {
       "disk_gb": {
         "old": 11.24,
         "new": 0.01,
         "delta": -11.23
       },
       "ram_gb": {
         "old": 5.62,
         "new": 0.00,
         "delta": -5.62
       },
       "vcpus": {
         "old": 11.24,
         "new": 0.01,
         "delta": -11.23
       }
     },
     "total": -28.08
   }
   ```

   One runner with three `dimensions`, each as `old`, `new` and `delta`, and a
   total of -28.08. The finalized run had this runner's create and not its
   delete, so it billed the runner to the end of the month, and the correction
   credits the hours after the delete. `egress_gb` is absent because its amount
   did not move, and a dimension whose delta is zero is not stored. The
   document has to match.

6. Read what the Gardener project `alpha` gets:

   ```sh
   jq '{project_id, related_costs: [.related_costs[] | {relation_type, project_id, items: (.line_items | length), total}], total}' ~/tally-tutorial/2026-07-notes/credit-note-garden-sim%2Falpha.json
   ```

   ```json
   {
     "project_id": "alpha",
     "related_costs": [
       {
         "relation_type": "infrastructure_tenant",
         "project_id": "005be5adeef3d87e280d03d9d57c38b4",
         "items": 26,
         "total": -804.04
       }
     ],
     "total": -804.04
   }
   ```

   `alpha`'s note carries its tenant's 26 line items under `related_costs` with
   the total -804.04, and the note's total is that. The document has to match. The
   correction attributes the way the run did: the tenant's deltas stand on the
   Gardener project's note and nowhere else.

7. Read what the correction moves for the partner:

   ```sh
   go run ./cmd/tally-engine kickbacks --period 2026-07 --run "$CORRECTION_ID"
   ```

   ```json
   {
     "run_id": "7415c15b-6f1a-44b5-b145-e86cc7409ef1",
     "kind": "correction",
     "corrects_run_id": "10e18454-9967-42f7-b9ea-412c676b29b9",
     "period_from": "2026-07-01T00:00:00Z",
     "period_to": "2026-08-01T00:00:00Z",
     "beneficiaries": [
       {
         "beneficiary": "cloudhouse",
         "currency": "EUR",
         "kickback_total": -48.48,
         "projects": 1,
         "breakdown": [
           {
             "cloud": "os-sim",
             "project_id": "10e287d5788957a2a331cabd1b5dccdf",
             "relation_id": "4d0b2f92-18eb-446b-88c6-574c32b641fb",
             "scope": "all",
             "rate": 0.100000,
             "base": -484.84,
             "amount": -48.48
           }
         ]
       }
     ]
   }
   ```

   `kind` `correction`, `corrects_run_id` naming the finalized run, one
   beneficiary `cloudhouse` with `kickback_total` -48.48, `projects` 1 and one
   `breakdown` entry with `base` -484.84 and `amount` -48.48 have to match. The
   ids are your own. A correction named with `--run` reports the differences to
   the run it corrects, so this is what `cloudhouse` is owed less than the
   settlement of Pay a reseller a kickback said.

## Close the correction

1. Finalize the correction run:

   ```sh
   go run ./cmd/tally-engine finalize --period 2026-07 --run "$CORRECTION_ID"
   ```

   ```text
   correction run 7415c15b-6f1a-44b5-b145-e86cc7409ef1 finalized for 2026-07
   ```

   The line has to match with your own correction id in it. A correction closes
   itself alone.

2. List the periods the engine holds:

   ```sh
   go run ./cmd/tally-engine periods list
   ```

   ```text
   2026-07 finalized finalized_run=10e18454-9967-42f7-b9ea-412c676b29b9 finalized_at=2026-12-21T22:31:30Z
   ```

   `finalized_run` still names `RUN_ID`, the regular run that closed the month,
   and not the correction. `finalized_at` is your own, and so are the further
   months the tick may have listed.

3. Ask the month what arrived late once more:

   ```sh
   go run ./cmd/tally-engine detect-late --period 2026-07
   ```

   ```text
   run 7415c15b-6f1a-44b5-b145-e86cc7409ef1 read 2026-07 at 2026-12-21T22:31:41Z
   no events arrived later
   ```

   The report now holds the events against the correction, whose id and
   snapshot are your own, and answers `no events arrived later`. The next
   correction would diff against this one.

## What you learned

- A closed month is never edited, because its numbers may already stand in an
  ERP:
  [why finalization is a human gate](/explanation/billing-period-lifecycle-and-corrections#why-finalization-is-a-human-gate).
- A correction diffs a full re-meter against the finalized run and stores only
  the non-zero deltas, one credit note per project:
  [corrections](/explanation/billing-period-lifecycle-and-corrections#corrections).
- The re-meter is full rather than a patch because a full one is deterministic
  and reproducible:
  [corrections](/explanation/billing-period-lifecycle-and-corrections#corrections).
- The simulator held one in 20 of the billable transitions back so that a late
  arrival could be produced on demand:
  [the fault switches](/explanation/the-simulated-openstack-world#the-fault-switches).
- The members of a credit note are in
  [credit notes](/reference/formats/exports#credit-notes), and the release
  route in
  [tally-openstack-simulator](/reference/command-line/tally-openstack-simulator).

## Where to go next

[Tear down your local Tally](/tutorials/tear-down-your-local-tally) is the way
back to a clean machine. It removes everything below.

A contributor who wants to hold the corrected export against the simulator's
oracle finds that in
[compare an export against the oracle](/how-to/simulator/compare-an-export).

This is the state the billing track leaves behind:

- everything the core track left, except that the simulator container has
  exited after publishing its held share, so `GET /clock` on
  `http://127.0.0.1:8091/clock` answers nothing;
- the registry holding eight projects (the six `os-sim` tenants,
  `garden-sim/alpha` and `garden-sim/beta`), the meta-project `meta/acme`, the
  partner `partner/cloudhouse` and six relations;
- the engine database holding the period `2026-07` finalized on the attributed
  run and one finalized correction of it;
- the seven export directories `~/tally-tutorial/2026-07-group`,
  `2026-07-reseller`, `2026-07-attributed`, `2026-07-final`,
  `2026-07-final-again`, `2026-07-final-csv` and `2026-07-notes` beside the
  core track's `2026-07`;
- in the shell, beside the seven variables of the core track: `ACME_1_ID`,
  `ACME_2_ID`, `ACME_3_ID`, `ACME_ID`, `CI_ID`, `PARTNER_ID`,
  `ALPHA_TENANT_ID`, `BETA_TENANT_ID`, `ALPHA_ID`, `BETA_ID` and
  `CORRECTION_ID`, with `RUN_ID` on the attributed run.
