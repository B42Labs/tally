---
title: Book the late events as a credit note
description: Release the notifications the simulator held back, see the engine find them as late, book them as a correction of the closed month, read the credit notes and close the correction.
quadrant: tutorial
audience: all
---
<!-- Shown output captured on 2026-12-21 from commit ac41a84 with kind v0.33.0, kubectl v1.37.0, Docker Engine 29.10.2, Go 1.27.5 on Ubuntu 24.04.5 LTS. -->

# Book the late events as a credit note

In this lesson you let the simulator publish the 96 notifications it held back,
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
  - the simulator still holding its 96 notifications.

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
   {"virtual_now":"2026-07-06T01:45:07Z","factor":0,"published":15711,"total":15807,"held":96,"holding":true,"period_from":"2026-07-01T00:00:00Z","period_to":"2026-08-01T00:00:00Z"}
   ```

   `factor` 0, `published` 15711, `total` 15807, `held` 96 and `holding` true
   have to match, the state Simulate a month of OpenStack left the simulator
   in. `virtual_now` is your own.

2. Let the held notifications out:

   ```sh
   curl -s -X POST http://127.0.0.1:8091/release
   ```

   ```json
   {"virtual_now":"2026-07-06T01:45:07Z","factor":0,"published":15711,"total":15807,"held":0,"holding":false,"period_from":"2026-07-01T00:00:00Z","period_to":"2026-08-01T00:00:00Z"}
   ```

   The route answers with the document as it stood the moment before the
   release, with `held` 0 and `holding` false, the two members the release
   changed. `published` 15711, `total` 15807, `held` 0 and `holding` false have
   to match, and `virtual_now` is your own.

   The 96 notifications go onto the bus at once, each under the July timestamp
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
   consumed 2234 skipped 13573 unparseable 0 depth 0
   ```

   Repeat the read until `depth` reads 0. The four numbers have to match. 2234
   is the 2138 Simulate a month of OpenStack counted plus the 96, 13573 is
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
   run 53b61277-4853-401a-85b6-7e2bd85b8b62 read 2026-07 at 2026-12-21T13:35:22Z
   os-sim/openstack/floating_ip/c29ed24a-4466-41ec-a969-21793769b2b6: 1 late events, last received 2026-12-21T13:36:32Z
   os-sim/openstack/instance/002fe687-35b1-4830-8aff-dea749520371: 1 late events, last received 2026-12-21T13:36:32Z
   os-sim/openstack/instance/01ee63bb-0246-4e1f-89c6-cdf554991409: 1 late events, last received 2026-12-21T13:36:32Z
   ```

   87 more lines of the same shape follow, one per resource, and the report
   ends with these two lines:

   ```text
   os-sim/openstack/volume_snapshot/e554db59-ce61-4df5-8a6d-aa38a3f84903: 1 late events, last received 2026-12-21T13:36:32Z
   book them with tally-engine correct --period 2026-07
   ```

   The report names 91 resources, 87 of them with one late event, 3 with two
   and 1 with three, which is the 96: 65 instances, 21 volumes, 2 volume
   snapshots, a floating IP, a load balancer and a share. The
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
   run 39468d00-1c2b-4bd6-9926-2aaad49ef33e completed as a correction of run 53b61277-4853-401a-85b6-7e2bd85b8b62 for 2026-07 with pricing model 2026-03
   metered 889 candidates into 1397 usage records and 3654 rated records
   194 deltas and 5 adjustment deltas in 6 credit notes
   warnings recorded in runs.stats: 0 metering, 0 counter, 0 attribution, 0 adjustment, 2 unpriced resource types, 0 unreadable fields, 0 unregistered projects
   ```

   The `metered` line, `194 deltas and 5 adjustment deltas in 6 credit notes`
   and the warnings line have to match. Both run ids are your own, the second
   being `RUN_ID`.

   A correction is a run of its own that names the run it corrects. It meters
   the month again in full with the finalized run's pricing model, diffs the
   amounts against the finalized run per resource, project, dimension and
   application, and stores the non-zero deltas. The finalized run stays as it
   is.

   The counts moved because the 96 notifications changed the histories. There
   are 889 candidates rather than 887: the two new ones are resources whose
   one July notification, their create, was held, so the finalized run never
   saw them, a floating IP and a volume snapshot. The usage records are 1397
   and the rated records 3654, rather than 1331 and 3468. The warnings line
   reads `0 metering`: the 28 `history_starts_without_create` warnings of Meter
   and rate your first month are gone because every create is in the history
   now. The 194 deltas reach all six projects, and all five adjustment lines of
   the month moved with their bases, which is the `5 adjustment deltas`.

   Which way a delta goes depends on which notification was held. A held delete
   left the finalized run without the resource's end, so it billed the resource
   to the end of the month, and the correction credits the hours after the
   delete. A held create left it without the resource's start, so it billed
   nothing before the first event it had, and the correction debits the hours
   the resource lived. Both are among the 96: of the CI tenant's 41 runners in
   its note, 26 are credits and 15 are debits, and across all six notes 45
   line items are credits and 27 debits.

2. Put the first id on the first line of your own output in place of this one:

   ```sh
   export CORRECTION_ID=39468d00-1c2b-4bd6-9926-2aaad49ef33e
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
   run 39468d00-1c2b-4bd6-9926-2aaad49ef33e exported for 2026-07 as json into /home/claude/tally-tutorial/2026-07-notes
   wrote run.json and 6 credit notes
   wrote kickbacks.json with 1 kickback deltas
   ```

   `wrote run.json and 6 credit notes` and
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
   credit-note-garden-sim%2Fbeta.json
   credit-note-os-sim%2F018504a6cc10019a40e3f9eef4dae529.json
   credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   credit-note-os-sim%2F34e991db9fc6466f8ca69b43f70fce65.json
   credit-note-os-sim%2Fd5a8024946ddf673277b9e2490643a2c.json
   kickbacks.json
   run.json
   ```

   Six `credit-note-<key>.json` files stand beside `run.json` and
   `kickbacks.json`, one per project a delta reached. The eight names have to
   match.

3. List every credit note with its total:

   ```sh
   jq -r '.statements[] | "\(.cloud)/\(.project_id)\t\(.total)"' ~/tally-tutorial/2026-07-notes/run.json
   ```

   ```text
   garden-sim/alpha	-324.10
   garden-sim/beta	-206.73
   os-sim/018504a6cc10019a40e3f9eef4dae529	-3.71
   os-sim/10e287d5788957a2a331cabd1b5dccdf	-663.70
   os-sim/34e991db9fc6466f8ca69b43f70fce65	2.62
   os-sim/d5a8024946ddf673277b9e2490643a2c	-7.70
   ```

   One signed total per note, a negative one a credit and a positive one a
   debit. All six have to match. The CI tenant's is the largest credit,
   `alpha`'s the next and `beta`'s the third, and one of the three Acme
   members carries a debit. Each note comes from held transitions of the
   tenant it covers. `d5a8024946ddf673277b9e2490643a2c`'s note holds a share among its
   four line items: the extend that took the share from 100 to 200 GB was
   held, so the finalized run billed 100 GB until the shrink a week later, and
   the correction debits the difference, 2.04.

4. Read the head of the CI tenant's note:

   ```sh
   jq '{corrects_run_id, items: (.line_items | length), base_delta, adjustments, net_delta, kickback_delta, total}' ~/tally-tutorial/2026-07-notes/credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   ```

   ```json
   {
     "corrects_run_id": "53b61277-4853-401a-85b6-7e2bd85b8b62",
     "items": 41,
     "base_delta": -780.83,
     "adjustments": [
       {
         "type": "discount",
         "relation_type": "managed_by",
         "relation_target": "cloudhouse",
         "relation_id": "6b2db3e3-5b41-4de9-8c43-100dc78ef654",
         "scope": "all",
         "rate": 0.150000,
         "old": -119.43,
         "new": -2.30,
         "delta": 117.13
       },
       {
         "type": "kickback",
         "relation_type": "managed_by",
         "relation_target": "cloudhouse",
         "relation_id": "6b2db3e3-5b41-4de9-8c43-100dc78ef654",
         "scope": "all",
         "rate": 0.100000,
         "old": 67.68,
         "new": 1.31,
         "delta": -66.37
       }
     ],
     "net_delta": -663.70,
     "kickback_delta": -66.37,
     "total": -663.70
   }
   ```

   `corrects_run_id` is `RUN_ID` and is your own, and the rest has to match.
   The note carries 41 line items and a `base_delta` of -780.83, the corrected
   base cost being 15.36 in place of 796.19. Each `adjustments` entry carries
   `old`, `new` and `delta`: the discount moves from -119.43 to -2.30, fifteen
   percent of the corrected base, so its delta is 117.13; the kickback moves
   from 67.68 to 1.31, ten percent of the corrected net of 13.06, so its delta
   is -66.37. `net_delta` -663.70 is the base delta plus the discount delta,
   `kickback_delta` is the kickback's delta, and `total` is the net delta.

5. Read the first line item of that note:

   ```sh
   jq '.line_items[0]' ~/tally-tutorial/2026-07-notes/credit-note-os-sim%2F10e287d5788957a2a331cabd1b5dccdf.json
   ```

   ```json
   {
     "resource_type": "instance",
     "resource_id": "01ee63bb-0246-4e1f-89c6-cdf554991409",
     "platform": "openstack",
     "application": "untagged",
     "dimensions": {
       "disk_gb": {
         "old": 14.60,
         "new": 0.01,
         "delta": -14.59
       },
       "ram_gb": {
         "old": 7.30,
         "new": 0.00,
         "delta": -7.30
       },
       "vcpus": {
         "old": 14.60,
         "new": 0.01,
         "delta": -14.59
       }
     },
     "total": -36.48
   }
   ```

   One runner with three `dimensions`, each as `old`, `new` and `delta`, and a
   total of -36.48. The finalized run had this runner's create and not its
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
         "items": 17,
         "total": -324.10
       }
     ],
     "total": -324.10
   }
   ```

   `alpha`'s note carries its tenant's 17 line items under `related_costs` with
   the total -324.10, and the note's total is that. The document has to match. The
   correction attributes the way the run did: the tenant's deltas stand on the
   Gardener project's note and nowhere else.

7. Read what the correction moves for the partner:

   ```sh
   go run ./cmd/tally-engine kickbacks --period 2026-07 --run "$CORRECTION_ID"
   ```

   ```json
   {
     "run_id": "39468d00-1c2b-4bd6-9926-2aaad49ef33e",
     "kind": "correction",
     "corrects_run_id": "53b61277-4853-401a-85b6-7e2bd85b8b62",
     "period_from": "2026-07-01T00:00:00Z",
     "period_to": "2026-08-01T00:00:00Z",
     "beneficiaries": [
       {
         "beneficiary": "cloudhouse",
         "currency": "EUR",
         "kickback_total": -66.37,
         "projects": 1,
         "breakdown": [
           {
             "cloud": "os-sim",
             "project_id": "10e287d5788957a2a331cabd1b5dccdf",
             "relation_id": "6b2db3e3-5b41-4de9-8c43-100dc78ef654",
             "scope": "all",
             "rate": 0.100000,
             "base": -663.70,
             "amount": -66.37
           }
         ]
       }
     ]
   }
   ```

   `kind` `correction`, `corrects_run_id` naming the finalized run, one
   beneficiary `cloudhouse` with `kickback_total` -66.37, `projects` 1 and one
   `breakdown` entry with `base` -663.70 and `amount` -66.37 have to match. The
   ids are your own. A correction named with `--run` reports the differences to
   the run it corrects, so this is what `cloudhouse` is owed less than the
   settlement of Pay a reseller a kickback said.

## Close the correction

1. Finalize the correction run:

   ```sh
   go run ./cmd/tally-engine finalize --period 2026-07 --run "$CORRECTION_ID"
   ```

   ```text
   correction run 39468d00-1c2b-4bd6-9926-2aaad49ef33e finalized for 2026-07
   ```

   The line has to match with your own correction id in it. A correction closes
   itself alone.

2. List the periods the engine holds:

   ```sh
   go run ./cmd/tally-engine periods list
   ```

   ```text
   2026-07 finalized finalized_run=53b61277-4853-401a-85b6-7e2bd85b8b62 finalized_at=2026-12-21T13:36:10Z
   ```

   `finalized_run` still names `RUN_ID`, the regular run that closed the month,
   and not the correction. `finalized_at` is your own, and so are the further
   months the tick may have listed.

3. Ask the month what arrived late once more:

   ```sh
   go run ./cmd/tally-engine detect-late --period 2026-07
   ```

   ```text
   run 39468d00-1c2b-4bd6-9926-2aaad49ef33e read 2026-07 at 2026-12-21T13:36:58Z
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
