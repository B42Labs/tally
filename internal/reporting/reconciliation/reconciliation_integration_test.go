package reconciliation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/ids"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/projects"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// The fixtures every subtest builds its cloud from. The resource types are
// registered in no size schema, so a size a subtest invents is measured against
// nothing; the subtest about a refused correction registers a type of its own
// for exactly that. Migration 0019 seeds openstack/share and 0022
// openstack/bucket, so the share and the bucket of these fixtures are types of
// names no migration seeds.
const (
	platform    = "openstack"
	adapterName = "fake"
	projectA    = "project-a"
	projectB    = "project-b"
	typeShare   = "fake_share"
	typeRouter  = "router"
	typeQuota   = "quota"
	typeBucket  = "fake_bucket"
)

// The statuses a finished run leaves in sync_runs.
const (
	statusCompleted = "completed"
	statusFailed    = "failed"
)

// The instants the fixtures work with. They are whole seconds, so what
// PostgreSQL stores reads back as what the test passed in.
var (
	// createTime and deleteTime are the platform's own instants, which a
	// correction carries whenever the adapter exposes them.
	createTime = time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	deleteTime = time.Date(2026, 4, 2, 9, 0, 0, 0, time.UTC)
	// pollTime is what the injected clock answers. It is what a correction the
	// platform gave no instant for is dated at.
	pollTime = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	// toldTime is the instant a told run is at. It falls past pollTime, so a
	// correction dated at it lands past the rows a seeding run left behind and
	// carries the told instant verbatim rather than the bump correctedAt puts on
	// one the fold would order too early.
	toldTime = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
)

// errManilaDown stands in for whatever a platform client returns when one of
// its services is unreachable.
var errManilaDown = errors.New("connection refused")

// TestSync drives the reconciliation framework against a real database. The
// subtests share one, so each of them works on a cloud of its own: a sync reads
// the projection, the run history, and the advisory lock all by cloud.
func TestSync(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)

	t.Run("creates what the projection does not hold yet", func(t *testing.T) {
		const cloud = "os-sync-create"
		dated := seen(typeShare, "share-dated", projectA, "available", map[string]any{"size_gb": 50})
		dated.CreatedAt = &createTime
		// The platform exposes no creation time for this one, so the correction
		// is dated at the poll instead: the concept's accepted approximation.
		fresh := seen(typeShare, "share-fresh", projectA, "available", nil)
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(dated, fresh)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(2, 0, 0))
		assertRun(t, db, res, statusCompleted)
		want := []correction{
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-dated",
				projectID: projectA, at: rfc(createTime), state: "available",
				size: map[string]any{"size_gb": 50.0},
			},
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-fresh",
				projectID: projectA, at: rfc(pollTime), state: "available",
				// A create reports the size the resource starts with, and the
				// adapter reported none: the event carries the empty object rather
				// than being invalid.
				size: map[string]any{},
			},
		}
		assertCorrections(t, db, cloud, want)
		assertRows(t, db, cloud, []projectionRow{
			{
				resourceType: typeShare, resourceID: "share-dated", projectID: projectA,
				state: "available", size: map[string]any{"size_gb": 50.0}, application: "untagged",
				createdAt: rfc(createTime),
			},
			{
				resourceType: typeShare, resourceID: "share-fresh", projectID: projectA,
				state: "available", size: map[string]any{}, application: "untagged",
				createdAt: rfc(pollTime),
			},
		})
	})

	t.Run("creates a resource the projection holds as deleted again", func(t *testing.T) {
		const cloud = "os-sync-resurrection"
		alive := seen(typeShare, "share-back", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(alive)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		mustSync(t, syncer, cloud)

		// The platform reports the resource as gone, which puts the row into the
		// state a resurrection starts from.
		fake.steps = stream(vanished(typeShare, "share-back", deleteTime))
		mustSync(t, syncer, cloud)
		if row := rowOf(t, db, cloud, typeShare, "share-back"); row.state != "deleted" {
			t.Fatalf("state after the deletion = %q, want %q", row.state, "deleted")
		}

		fake.steps = stream(alive)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(1, 0, 0))
		row := rowOf(t, db, cloud, typeShare, "share-back")
		if row.state != "available" || row.deletedAt != "" {
			t.Errorf("row after the resurrection = %+v, want it live again", row)
		}
		// Three runs, three corrections: the second create is a new life rather
		// than a repeat of the first.
		if got := len(corrections(t, db, cloud)); got != 3 {
			t.Errorf("stored corrections = %d, want the create, the delete and the create, 3", got)
		}
	})

	t.Run("dates a resurrection at the poll rather than at the platform's create", func(t *testing.T) {
		const cloud = "os-sync-resurrection-dated"
		alive := seen(typeShare, "share-back", projectA, "available", map[string]any{"size_gb": 10})
		// This platform exposes the resource's own creation time, and it predates
		// the deletion the projection comes to hold.
		alive.CreatedAt = &createTime
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(alive)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		mustSync(t, syncer, cloud)

		fake.steps = stream(vanished(typeShare, "share-back", deleteTime))
		mustSync(t, syncer, cloud)

		fake.steps = stream(alive)
		res := mustSync(t, syncer, cloud)

		// A create ordered before the delete would revive nothing: the fold takes
		// the state from the last delete whatever precedes it, so the correction
		// would count, change nothing, and be written again by every later run.
		assertStats(t, res.Stats, tally(1, 0, 0))
		row := rowOf(t, db, cloud, typeShare, "share-back")
		if row.state != "available" || row.deletedAt != "" {
			t.Errorf("row after the resurrection = %+v, want it live again", row)
		}
	})

	t.Run("dates a resurrection past a delete the platform dated ahead of the poll", func(t *testing.T) {
		const cloud = "os-sync-resurrection-ahead"
		// A platform whose clock runs ahead of this service's dates its deletion
		// in Tally's future, and the projection takes the instant the platform
		// gave. A create dated at the poll is ordered before that delete, and the
		// fold takes the state from the last delete whatever precedes it: the row
		// would stay deleted and every later run would mint one more event id for
		// the same drift.
		ahead := pollTime.Add(20 * time.Minute)
		alive := seen(typeShare, "share-back", projectA, "available", map[string]any{"size_gb": 10})
		fake, syncer := seedFleet(t, db, pipeline, cloud, alive)

		fake.steps = stream(vanished(typeShare, "share-back", ahead))
		mustSync(t, syncer, cloud)

		fake.steps = stream(alive)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(1, 0, 0))
		row := rowOf(t, db, cloud, typeShare, "share-back")
		if row.state != "available" || row.deletedAt != "" {
			t.Errorf("row after the resurrection = %+v, want it live again", row)
		}
		assertCorrections(t, db, cloud, []correction{
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-back",
				projectID: projectA, at: rfc(pollTime), state: "available",
				size: map[string]any{"size_gb": 10.0},
			},
			{
				eventType: "sync.delete", resourceType: typeShare, resourceID: "share-back",
				projectID: projectA, at: rfc(ahead),
			},
			{
				// One instant past the delete rather than at the poll, which is what
				// makes the correction the row's newest event.
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-back",
				projectID: projectA, at: rfc(ahead.Add(time.Microsecond)), state: "available",
				size: map[string]any{"size_gb": 10.0},
			},
		})

		// The run that follows finds the projection corrected and emits nothing:
		// the resurrection converged rather than repeating for the life of the
		// resource.
		res = mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		if got := len(corrections(t, db, cloud)); got != 3 {
			t.Errorf("stored corrections = %d, want the create, the delete and the create, 3", got)
		}
	})

	t.Run("keeps a resurrection a rebuild folds again", func(t *testing.T) {
		const cloud = "os-sync-resurrection-rebuilt"
		alive := seen(typeShare, "share-back", projectA, "available", map[string]any{"size_gb": 10})
		alive.CreatedAt = &createTime
		fake, syncer := seedFleet(t, db, pipeline, cloud, alive)

		fake.steps = stream(vanished(typeShare, "share-back", deleteTime))
		mustSync(t, syncer, cloud)
		fake.steps = stream(alive)
		mustSync(t, syncer, cloud)

		// The row is derived state: a rebuild folds the same history through the
		// replay path, and what that path writes has to be what the incremental
		// one wrote. A replay that read the resurrection as a deletion would send
		// the next run around the same drift, under one more event id every time.
		if _, err := projection.Rebuild(t.Context(), db.Store,
			projection.Filter{Cloud: cloud}, nil); err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		row := rowOf(t, db, cloud, typeShare, "share-back")
		if row.state != "available" || row.deletedAt != "" {
			t.Errorf("row after the rebuild = %+v, want the resurrection kept", row)
		}

		fake.steps = stream(alive)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		if got := len(corrections(t, db, cloud)); got != 3 {
			t.Errorf("stored corrections = %d, want the create, the delete and the create, 3", got)
		}
	})

	t.Run("updates a resource whose state drifted", func(t *testing.T) {
		const cloud = "os-sync-update-state"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		fake.steps = stream(seen(typeShare, "share-1", projectA, "in-use", map[string]any{"size_gb": 10}))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 1, 0))
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectA, at: rfc(pollTime), state: "in-use",
			size: map[string]any{"size_gb": 10.0},
		})
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "in-use" {
			t.Errorf("state = %q, want the observed %q", row.state, "in-use")
		}
	})

	t.Run("updates a resource whose size drifted", func(t *testing.T) {
		const cloud = "os-sync-update-size"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		fake.steps = stream(seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 20}))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 1, 0))
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectA, at: rfc(pollTime), state: "available",
			size: map[string]any{"size_gb": 20.0},
		})
		if row := rowOf(t, db, cloud, typeShare, "share-1"); !reflect.DeepEqual(row.size, map[string]any{"size_gb": 20.0}) {
			t.Errorf("size = %v, want the observed one", row.size)
		}
	})

	t.Run("updates a resource that changed hands", func(t *testing.T) {
		const cloud = "os-sync-update-owner"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		// A transfer is drift like any other, and the correction names the owner
		// the platform reports rather than the one the row still holds.
		fake.steps = stream(seen(typeShare, "share-1", projectB, "available", map[string]any{"size_gb": 10}))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 1, 0))
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectB, at: rfc(pollTime), state: "available",
			size: map[string]any{"size_gb": 10.0},
		})
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.projectID != projectB {
			t.Errorf("project id = %q, want the observed %q", row.projectID, projectB)
		}
	})

	t.Run("counts an update of unannounced members alone as refreshed", func(t *testing.T) {
		const cloud = "os-sync-refresh"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10, "exports": 0}))

		// No event carries a share's exports here, so the sync is their only
		// source: a correction of them alone delivers them rather than making up
		// for a lost event.
		grown := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10, "exports": 2})
		grown.Unannounced = []string{"exports"}
		fake.steps = stream(grown)
		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Refreshed = 1
		assertStats(t, res.Stats, want)
		assertRun(t, db, res, statusCompleted)
		assertStoredCount(t, db, res, "refreshed", 1)
		// The event is the update any correction of the size is: the run alone
		// tells the two apart.
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectA, at: rfc(pollTime), state: "available",
			size: map[string]any{"size_gb": 10.0, "exports": 2.0},
		})
	})

	t.Run("counts an introduced member the projection did not hold as refreshed", func(t *testing.T) {
		const cloud = "os-sync-refresh-new-member"
		held := map[string]any{"vcpus": 1, "ram_gb": 1, "disk_gb": 10, "flavor": "m1.tiny"}
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", held))

		// The row was built from events of a collector that did not book the
		// member yet, so the sync delivers it for the first time rather than
		// making up for a lost event, even though the observation names nothing
		// unannounced.
		observed := seen(typeShare, "share-1", projectA, "available", maps.Clone(held))
		observed.Size["image_id"] = "image-a"
		observed.Introduced = []string{"image_id"}
		fake.steps = stream(observed)
		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Refreshed = 1
		assertStats(t, res.Stats, want)
		assertRun(t, db, res, statusCompleted)
		assertStoredCount(t, db, res, "refreshed", 1)
		assertStoredCount(t, db, res, "updated", 0)
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectA, at: rfc(pollTime), state: "available",
			size: map[string]any{
				"vcpus": 1.0, "ram_gb": 1.0, "disk_gb": 10.0, "flavor": "m1.tiny", "image_id": "image-a",
			},
		})
	})

	t.Run("counts an update as refreshed only when its whole difference is unannounced", func(t *testing.T) {
		held := map[string]any{"size_gb": 10, "exports": 0}
		grown := map[string]any{"size_gb": 10, "exports": 2}
		exports := []string{"exports"}

		for _, tc := range []struct {
			name     string
			cloud    string
			held     map[string]any
			observed reconciliation.ObservedResource
			want     reconciliation.Stats
			updates  int
		}{
			{
				name:     "a state that differs as well is an update",
				cloud:    "os-sync-refresh-state",
				held:     held,
				observed: observation(seen(typeShare, "share-1", projectA, "in-use", grown), exports, false),
				want:     tally(0, 1, 0),
				updates:  1,
			},
			{
				name:     "an owner that differs as well is an update",
				cloud:    "os-sync-refresh-owner",
				held:     held,
				observed: observation(seen(typeShare, "share-1", projectB, "available", grown), exports, false),
				want:     tally(0, 1, 0),
				updates:  1,
			},
			{
				name:  "a member that is not unannounced and differs is an update",
				cloud: "os-sync-refresh-announced",
				held:  held,
				observed: observation(seen(typeShare, "share-1", projectA, "available",
					map[string]any{"size_gb": 20, "exports": 2}), exports, false),
				want:    tally(0, 1, 0),
				updates: 1,
			},
			{
				name:     "an observation that names nothing unannounced is an update",
				cloud:    "os-sync-refresh-unnamed",
				held:     held,
				observed: observation(seen(typeShare, "share-1", projectA, "available", grown), nil, false),
				want:     tally(0, 1, 0),
				updates:  1,
			},
			{
				name:     "an observation without a size corrects nothing",
				cloud:    "os-sync-refresh-sizeless",
				held:     held,
				observed: observation(seen(typeShare, "share-1", projectA, "available", nil), exports, false),
				want:     tally(0, 0, 0),
				updates:  0,
			},
			{
				name:  "a member the row does not hold yet is a refresh",
				cloud: "os-sync-refresh-empty-row",
				held:  map[string]any{},
				observed: observation(seen(typeShare, "share-1", projectA, "available",
					map[string]any{"exports": 2}), exports, false),
				want:    reconciliation.Stats{Refreshed: 1, Errors: []string{}},
				updates: 1,
			},
			{
				name:     "a refresh of a resource in transition is deferred",
				cloud:    "os-sync-refresh-transitional",
				held:     held,
				observed: observation(seen(typeShare, "share-1", projectA, "available", grown), exports, true),
				want: reconciliation.Stats{
					Deferred: reconciliation.Deferred{Transitional: 1}, Errors: []string{},
				},
				updates: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake, syncer := seedFleet(t, db, pipeline, tc.cloud,
					seen(typeShare, "share-1", projectA, "available", tc.held))

				fake.steps = stream(tc.observed)
				res := mustSync(t, syncer, tc.cloud)

				assertStats(t, res.Stats, tc.want)
				assertRun(t, db, res, statusCompleted)
				assertStoredCount(t, db, res, "refreshed", tc.want.Refreshed)
				var updates int
				for _, got := range corrections(t, db, tc.cloud) {
					if got.eventType == "sync.update" {
						updates++
					}
				}
				if updates != tc.updates {
					t.Errorf("stored sync.update corrections = %d, want %d", updates, tc.updates)
				}
			})
		}
	})

	t.Run("creates a resource with the application it carries", func(t *testing.T) {
		const cloud = "os-sync-application-create"
		size := map[string]any{"size_gb": 10}
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(
			tagged(seen(typeShare, "share-shop", projectA, "available", size), "shop"),
			// A resource without the tag and one whose application was not observed
			// end up with the same row, but only the event of the first names it.
			tagged(seen(typeShare, "share-untagged", projectA, "available", size), ""),
			seen(typeShare, "share-unobserved", projectA, "available", size))}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(3, 0, 0))
		stored := map[string]any{"size_gb": 10.0}
		assertCorrections(t, db, cloud, []correction{
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-shop",
				projectID: projectA, at: rfc(pollTime), state: "available",
				size: stored, application: `"shop"`,
			},
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-unobserved",
				projectID: projectA, at: rfc(pollTime), state: "available",
				size: stored,
			},
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-untagged",
				projectID: projectA, at: rfc(pollTime), state: "available",
				size: stored, application: `""`,
			},
		})
		for id, want := range map[string]string{
			"share-shop": "shop", "share-untagged": "untagged", "share-unobserved": "untagged",
		} {
			if row := rowOf(t, db, cloud, typeShare, id); row.application != want {
				t.Errorf("application of %s = %q, want %q", id, row.application, want)
			}
		}
	})

	t.Run("corrects an application that differs once", func(t *testing.T) {
		size := map[string]any{"size_gb": 10}
		share := seen(typeShare, "share-1", projectA, "available", size)

		for _, tc := range []struct {
			name     string
			cloud    string
			held     reconciliation.ObservedResource
			observed string
			payload  string
			row      string
		}{
			{
				name:  "a tag on a resource that had none",
				cloud: "os-sync-application-set", held: tagged(share, ""),
				observed: "shop", payload: `"shop"`, row: "shop",
			},
			{
				// What the first sync after the key was configured finds.
				name:  "a tag on a resource it was never observed on",
				cloud: "os-sync-application-first", held: share,
				observed: "shop", payload: `"shop"`, row: "shop",
			},
			{
				name:  "a tag with another value",
				cloud: "os-sync-application-changed", held: tagged(share, "shop"),
				observed: "billing", payload: `"billing"`, row: "billing",
			},
			{
				// The event carries the empty string rather than leaving the member
				// out, which would keep the application the row holds.
				name:  "a tag that was removed",
				cloud: "os-sync-application-removed", held: tagged(share, "shop"),
				observed: "", payload: `""`, row: "untagged",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake, syncer := seedFleet(t, db, pipeline, tc.cloud, tc.held)

				fake.steps = stream(tagged(share, tc.observed))
				res := mustSync(t, syncer, tc.cloud)

				want := tally(0, 0, 0)
				want.Refreshed = 1
				assertStats(t, res.Stats, want)
				assertRun(t, db, res, statusCompleted)
				update := correction{
					eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
					projectID: projectA, at: rfc(pollTime), state: "available",
					size: map[string]any{"size_gb": 10.0}, application: tc.payload,
				}
				assertCorrection(t, db, tc.cloud, "sync.update", update)
				if row := rowOf(t, db, tc.cloud, typeShare, "share-1"); row.application != tc.row {
					t.Errorf("application = %q, want %q", row.application, tc.row)
				}

				// The row names the application the platform reports, so the run that
				// follows finds nothing to correct and the one update stays the only
				// one.
				res = mustSync(t, syncer, tc.cloud)

				assertStats(t, res.Stats, tally(0, 0, 0))
				assertCorrection(t, db, tc.cloud, "sync.update", update)
			})
		}
	})

	t.Run("books nothing for an application that does not differ", func(t *testing.T) {
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})

		for _, tc := range []struct {
			name     string
			cloud    string
			held     reconciliation.ObservedResource
			observed reconciliation.ObservedResource
			row      string
		}{
			{
				name:  "the tag the row holds",
				cloud: "os-sync-application-same", held: tagged(share, "shop"),
				observed: tagged(share, "shop"), row: "shop",
			},
			{
				// The platform reports the empty string and the row holds the name of
				// it: compared as they are, the two would differ in every run.
				name:  "no tag on an untagged row",
				cloud: "os-sync-application-untagged", held: tagged(share, ""),
				observed: tagged(share, ""), row: "untagged",
			},
			{
				name:  "no tag on a row no application was ever observed for",
				cloud: "os-sync-application-never", held: share,
				observed: tagged(share, ""), row: "untagged",
			},
			{
				// A tag that is literally this word names the same group.
				name:  "no tag on a row tagged untagged",
				cloud: "os-sync-application-literal", held: tagged(share, "untagged"),
				observed: tagged(share, ""), row: "untagged",
			},
			{
				// No observation is no evidence: it does not say the tag is gone.
				name:  "no observation of a row that holds an application",
				cloud: "os-sync-application-unobserved", held: tagged(share, "shop"),
				observed: share, row: "shop",
			},
			{
				name:  "no observation of an untagged row",
				cloud: "os-sync-application-unobserved-untagged", held: tagged(share, ""),
				observed: share, row: "untagged",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake, syncer := seedFleet(t, db, pipeline, tc.cloud, tc.held)
				before := corrections(t, db, tc.cloud)

				fake.steps = stream(tc.observed)
				res := mustSync(t, syncer, tc.cloud)

				assertStats(t, res.Stats, tally(0, 0, 0))
				assertCorrections(t, db, tc.cloud, before)
				if row := rowOf(t, db, tc.cloud, typeShare, "share-1"); row.application != tc.row {
					t.Errorf("application = %q, want %q", row.application, tc.row)
				}
			})
		}
	})

	t.Run("keeps the application of a resource it corrects for another reason", func(t *testing.T) {
		const cloud = "os-sync-application-kept"
		size := map[string]any{"size_gb": 10}
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			tagged(seen(typeShare, "share-1", projectA, "available", size), "shop"))

		// The state drifted and the adapter did not observe the application, so
		// the event leaves the member out and the row keeps what it holds.
		fake.steps = stream(seen(typeShare, "share-1", projectA, "in-use", size))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 1, 0))
		assertCorrection(t, db, cloud, "sync.update", correction{
			eventType: "sync.update", resourceType: typeShare, resourceID: "share-1",
			projectID: projectA, at: rfc(pollTime), state: "in-use",
			size: map[string]any{"size_gb": 10.0},
		})
		row := rowOf(t, db, cloud, typeShare, "share-1")
		if row.state != "in-use" || row.application != "shop" {
			t.Errorf("row = %+v, want the state %q and the application %q kept", row, "in-use", "shop")
		}
	})

	t.Run("takes the last word of a resource the adapter listed twice", func(t *testing.T) {
		const cloud = "os-sync-duplicate-observation"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		// A resource an adapter lists twice states its final word rather than two
		// facts, so the run corrects the projection to the last report.
		fake.steps = stream(
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}),
			seen(typeShare, "share-1", projectA, "in-use", map[string]any{"size_gb": 10}))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 1, 0))
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "in-use" {
			t.Errorf("state = %q, want the last report %q", row.state, "in-use")
		}
	})

	t.Run("reads two spellings of one size as one size", func(t *testing.T) {
		const cloud = "os-sync-size-equality"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"gb": 100}))

		// The adapter builds the size from an int and the database returns it as
		// a JSON number. Comparing the two documents rather than their bytes is
		// what keeps that from reading as drift.
		fake.steps = stream(seen(typeShare, "share-1", projectA, "available", map[string]any{"gb": 100}))
		res := mustSync(t, syncer, cloud)
		assertStats(t, res.Stats, tally(0, 0, 0))

		// An adapter that reports no size reports no evidence about the size, so
		// the stored one is not drift either.
		fake.steps = stream(seen(typeShare, "share-1", projectA, "available", nil))
		res = mustSync(t, syncer, cloud)
		assertStats(t, res.Stats, tally(0, 0, 0))

		if got := len(corrections(t, db, cloud)); got != 1 {
			t.Errorf("stored corrections = %d, want only the create the fleet was seeded with", got)
		}
	})

	t.Run("deletes what the platform reports as gone", func(t *testing.T) {
		const cloud = "os-sync-observed-delete"
		live := seen(typeShare, "share-live", projectA, "available", map[string]any{"size_gb": 10})
		doomed := seen(typeShare, "share-doomed", projectB, "available", map[string]any{"size_gb": 20})
		// This platform exposes the resource's own creation time, so the deletion
		// it reports falls past the row's create and is carried verbatim.
		doomed.CreatedAt = &createTime
		fake, syncer := seedFleet(t, db, pipeline, cloud, live, doomed)

		fake.steps = stream(live, vanished(typeShare, "share-doomed", deleteTime))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 1))
		assertCorrection(t, db, cloud, "sync.delete", correction{
			eventType: "sync.delete", resourceType: typeShare, resourceID: "share-doomed",
			// The owner is the row's: who held the resource is settled history by
			// the time the platform reports it gone.
			projectID: projectB, at: rfc(deleteTime),
		})
		row := rowOf(t, db, cloud, typeShare, "share-doomed")
		if row.state != "deleted" || row.deletedAt != rfc(deleteTime) {
			t.Errorf("row = %+v, want it deleted at the platform's instant %s", row, rfc(deleteTime))
		}

		// A deletion of a row that already holds one, and one of a resource the
		// projection never held, both correct nothing.
		before := len(corrections(t, db, cloud))
		fake.steps = stream(live,
			vanished(typeShare, "share-doomed", deleteTime),
			vanished(typeShare, "share-unknown", deleteTime))
		res = mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		if got := len(corrections(t, db, cloud)); got != before {
			t.Errorf("stored corrections = %d, want them unchanged at %d", got, before)
		}
	})

	t.Run("dates a deletion the platform put before the row's newest event past it", func(t *testing.T) {
		const cloud = "os-sync-observed-delete-behind"
		// This platform exposes no creation time, so the row's create is dated at
		// the poll. The deletion it reports predates that: a history saying the
		// resource was gone before it existed, which the fold would order the
		// correction underneath, leaving the row live for every later run to
		// correct again under a new event id.
		doomed := seen(typeShare, "share-doomed", projectB, "available", map[string]any{"size_gb": 20})
		fake, syncer := seedFleet(t, db, pipeline, cloud, doomed)

		fake.steps = stream(vanished(typeShare, "share-doomed", deleteTime))
		res := mustSync(t, syncer, cloud)

		corrected := rfc(pollTime.Add(time.Microsecond))
		assertStats(t, res.Stats, tally(0, 0, 1))
		assertCorrection(t, db, cloud, "sync.delete", correction{
			eventType: "sync.delete", resourceType: typeShare, resourceID: "share-doomed",
			projectID: projectB, at: corrected,
		})
		if row := rowOf(t, db, cloud, typeShare, "share-doomed"); row.state != "deleted" ||
			row.deletedAt != corrected {
			t.Errorf("row = %+v, want it deleted at the corrected instant %s", row, corrected)
		}

		// The run that follows finds the projection corrected and emits nothing:
		// the deletion converged rather than repeating for the life of the row.
		fake.steps = stream(vanished(typeShare, "share-doomed", deleteTime))
		res = mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		if got := len(corrections(t, db, cloud)); got != 2 {
			t.Errorf("stored corrections = %d, want the create and the delete, 2", got)
		}
	})

	t.Run("deletes what an enumerated type no longer holds", func(t *testing.T) {
		const cloud = "os-sync-missed-delete"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		missed := seen(typeShare, "share-missed", projectB, "available", map[string]any{"size_gb": 20})
		router := seen(typeRouter, "router-1", projectA, "active", nil)
		fake, syncer := seedFleet(t, db, pipeline, cloud, share, missed, router)

		// Only the shares are enumerated this time, so the router's absence says
		// nothing about the router.
		fake.types, fake.steps = []string{typeShare}, stream(share)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 1))
		assertCorrection(t, db, cloud, "sync.delete", correction{
			eventType: "sync.delete", resourceType: typeShare, resourceID: "share-missed",
			projectID: projectB, at: rfc(pollTime),
		})
		if row := rowOf(t, db, cloud, typeRouter, "router-1"); row.state != "active" {
			t.Errorf("router state = %q, want the unenumerated type left alone", row.state)
		}

		// A type enumerated to its end that holds nothing deletes every live row
		// it has: an empty answer is an answer.
		fake.types, fake.steps = []string{typeShare, typeRouter}, nil
		res = mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 2))
		for _, key := range [][2]string{{typeShare, "share-1"}, {typeRouter, "router-1"}} {
			if row := rowOf(t, db, cloud, key[0], key[1]); row.state != "deleted" {
				t.Errorf("%s %s state = %q, want %q", key[0], key[1], row.state, "deleted")
			}
		}
	})

	t.Run("emits nothing when the platform matches the projection", func(t *testing.T) {
		const cloud = "os-sync-clean"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake, syncer := seedFleet(t, db, pipeline, cloud, share)
		before := len(corrections(t, db, cloud))

		fake.steps = stream(share)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		assertRun(t, db, res, statusCompleted)
		if got := len(corrections(t, db, cloud)); got != before {
			t.Errorf("stored corrections = %d, want them unchanged at %d", got, before)
		}
	})

	t.Run("emits nothing for a cloud that holds nothing", func(t *testing.T) {
		const cloud = "os-sync-empty"
		fake := &fakeAdapter{types: []string{typeShare}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		assertRun(t, db, res, statusCompleted)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none", got)
		}
	})

	t.Run("derives every event id from the run it belongs to", func(t *testing.T) {
		const cloud = "os-sync-event-ids"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(share)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		created := mustSync(t, syncer, cloud)

		fake.steps = stream(seen(typeShare, "share-1", projectA, "in-use", map[string]any{"size_gb": 10}))
		updated := mustSync(t, syncer, cloud)

		fake.steps = nil
		deleted := mustSync(t, syncer, cloud)

		want := []string{
			ids.SyntheticEventID(created.RunID, cloud, typeShare, "share-1", "create"),
			ids.SyntheticEventID(updated.RunID, cloud, typeShare, "share-1", "update"),
			ids.SyntheticEventID(deleted.RunID, cloud, typeShare, "share-1", "delete"),
		}
		slices.Sort(want)
		if got := storedEventIDs(t, db, cloud); !reflect.DeepEqual(got, want) {
			t.Errorf("stored event ids = %v, want the ones the runs derive, %v", got, want)
		}
	})

	t.Run("keeps the rows of a type it could not enumerate", func(t *testing.T) {
		const cloud = "os-sync-enumeration-error"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		router := seen(typeRouter, "router-1", projectA, "active", nil)
		fake, syncer := seedFleet(t, db, pipeline, cloud, share, router)

		// The shares stay unknown, the routers are enumerated to their end: the
		// fleet loses the router that is gone and gains the one that is new,
		// while the share nobody could list is left exactly as it was.
		fresh := seen(typeRouter, "router-2", projectB, "active", nil)
		fake.steps = []step{
			{err: &reconciliation.EnumerationError{ResourceType: typeShare, Err: errManilaDown}},
			{resource: fresh},
		}
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		if res.Stats.Created != 1 || res.Stats.Deleted != 1 || res.Stats.Updated != 0 {
			t.Errorf("stats = %+v, want the create of router-2 and the delete of router-1", res.Stats)
		}
		if len(res.Stats.Errors) != 1 || !strings.Contains(res.Stats.Errors[0], typeShare) {
			t.Errorf("stats errors = %v, want the enumeration failure of %s", res.Stats.Errors, typeShare)
		}
		if !strings.Contains(res.Stats.Errors[0], errManilaDown.Error()) {
			t.Errorf("stats errors = %v, want the platform's own message", res.Stats.Errors)
		}
		assertRun(t, db, res, statusFailed)
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "available" {
			t.Errorf("share state = %q, want the incomplete type left alone", row.state)
		}
		if row := rowOf(t, db, cloud, typeRouter, "router-1"); row.state != "deleted" {
			t.Errorf("router state = %q, want the enumerated type reconciled", row.state)
		}
	})

	t.Run("writes nothing when the stream fails outright", func(t *testing.T) {
		const cloud = "os-sync-stream-error"
		fake := &fakeAdapter{types: []string{typeShare}, steps: []step{
			{resource: seen(typeShare, "share-1", projectA, "available", nil)},
			{err: errManilaDown},
		}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if !errors.Is(err, errManilaDown) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, errManilaDown)
		}
		assertRun(t, db, res, statusFailed)
		if len(res.Stats.Errors) != 1 || !strings.Contains(res.Stats.Errors[0], errManilaDown.Error()) {
			t.Errorf("stats errors = %v, want the error that ended the run", res.Stats.Errors)
		}
		// The resource the stream did report is not a correction: a run that
		// stopped mid-inventory knows nothing about the rest of the fleet.
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none", got)
		}
	})

	t.Run("keeps the fleet when the stream stops without saying why", func(t *testing.T) {
		const cloud = "os-sync-truncated-stream"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		unreached := seen(typeShare, "share-2", projectB, "available", map[string]any{"size_gb": 20})
		fake, syncer := seedFleet(t, db, pipeline, cloud, share, unreached)
		before := len(corrections(t, db, cloud))

		// The adapter returns on the cancelled context without yielding an error,
		// which is what a range-over-func selecting on ctx.Done() does. What it
		// listed is half the fleet, and reading that as the inventory would delete
		// the other half.
		fake.steps, fake.truncates = stream(share), true
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		res, err := syncer.Sync(ctx, cloud, nil)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, context.DeadlineExceeded)
		}
		if len(res.Stats.Errors) != 1 || !strings.Contains(res.Stats.Errors[0], "stream ended early") {
			t.Errorf("stats errors = %v, want one naming the listing that stopped", res.Stats.Errors)
		}
		assertRun(t, db, res, statusFailed)
		if row := rowOf(t, db, cloud, typeShare, "share-2"); row.state != "available" {
			t.Errorf("state = %q, want the resource the run never reached left alone", row.state)
		}
		if got := len(corrections(t, db, cloud)); got != before {
			t.Errorf("stored corrections = %d, want them unchanged at %d", got, before)
		}
	})

	t.Run("writes nothing when the resource types cannot be read", func(t *testing.T) {
		const cloud = "os-sync-types-error"
		fake := &fakeAdapter{
			typesErr: errManilaDown,
			steps:    stream(seen(typeShare, "share-1", projectA, "available", nil)),
		}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if !errors.Is(err, errManilaDown) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, errManilaDown)
		}
		assertRun(t, db, res, statusFailed)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none", got)
		}
	})

	t.Run("skips an observation the adapter reported incompletely", func(t *testing.T) {
		// Each case drops the one field it names, which leaves an item that
		// cannot be diffed. The type it belongs to is treated as incomplete for
		// it, so the row the run failed to see keeps its life.
		cases := []struct {
			name    string
			cloud   string
			broken  reconciliation.ObservedResource
			missing string
		}{
			{
				name: "without a resource id", cloud: "os-sync-invalid-id",
				broken:  seen(typeShare, "", projectA, "available", nil),
				missing: "resource id",
			},
			{
				name: "without a state", cloud: "os-sync-invalid-state",
				broken:  seen(typeShare, "share-broken", projectA, "", nil),
				missing: "state",
			},
			{
				name: "without a project id", cloud: "os-sync-invalid-project",
				broken:  seen(typeShare, "share-broken", "", "available", nil),
				missing: "project id",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
				fake, syncer := seedFleet(t, db, pipeline, tc.cloud, share)
				before := len(corrections(t, db, tc.cloud))

				fake.steps = stream(tc.broken)
				res, err := syncer.Sync(t.Context(), tc.cloud, nil)

				if err == nil {
					t.Fatal("Sync() error = nil, want the run reporting the broken observation")
				}
				assertStats(t, res.Stats, reconciliation.Stats{
					Errors: res.Stats.Errors, ErrorCount: len(res.Stats.Errors),
				})
				if len(res.Stats.Errors) != 1 || !strings.Contains(res.Stats.Errors[0], tc.missing) {
					t.Errorf("stats errors = %v, want one naming the missing %s", res.Stats.Errors, tc.missing)
				}
				assertRun(t, db, res, statusFailed)
				if row := rowOf(t, db, tc.cloud, typeShare, "share-1"); row.state != "available" {
					t.Errorf("state = %q, want the row left alone", row.state)
				}
				if got := len(corrections(t, db, tc.cloud)); got != before {
					t.Errorf("stored corrections = %d, want them unchanged at %d", got, before)
				}
			})
		}
	})

	t.Run("deletes nothing for a run that met an observation without a type", func(t *testing.T) {
		const cloud = "os-sync-invalid-type"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		router := seen(typeRouter, "router-1", projectA, "active", nil)
		fake, syncer := seedFleet(t, db, pipeline, cloud, share, router)

		// An item that names no type is missing information about the inventory
		// as a whole rather than about one type of it: there is no type to hold
		// the missed-delete pass back for, so no type may conclude a deletion.
		fake.steps = stream(share, seen("", "orphan", projectA, "available", nil))
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the broken observation")
		}
		if res.Stats.Deleted != 0 {
			t.Errorf("stats = %+v, want no deletion from a run that lost track of a type", res.Stats)
		}
		assertRun(t, db, res, statusFailed)
		if row := rowOf(t, db, cloud, typeRouter, "router-1"); row.state != "active" {
			t.Errorf("router state = %q, want the unobserved type left alone", row.state)
		}
	})

	t.Run("records a correction the pipeline refused", func(t *testing.T) {
		const cloud = "os-sync-rejected"
		registerSizeSchema(t, db, typeQuota, `{
			"type": "object",
			"required": ["slots"],
			"properties": {"slots": {"type": "integer"}}
		}`)
		strict := ingest.New(registry.New(), true, nil, nil)
		// The second quota is what tells a dead-lettered correction from a batch
		// that was thrown away whole: its siblings have to land.
		fake := &fakeAdapter{
			types: []string{typeQuota},
			steps: stream(
				seen(typeQuota, "quota-1", projectA, "active", map[string]any{"slots": "many"}),
				seen(typeQuota, "quota-2", projectA, "active", map[string]any{"slots": 4})),
		}
		syncer := newSyncer(t, db, strict, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the refused correction")
		}
		// The tally counts what the committed batch carried, and the errors say
		// what became of it: the correction was dead-lettered rather than stored.
		if res.Stats.Created != 2 {
			t.Errorf("stats = %+v, want both emitted creates counted", res.Stats)
		}
		wantPrefix := "event " + ids.SyntheticEventID(res.RunID, cloud, typeQuota, "quota-1", "create") + " rejected: "
		if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], wantPrefix) {
			t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, wantPrefix)
		}
		if !strings.Contains(res.Stats.Errors[0], "size_schema") {
			t.Errorf("stats errors = %v, want the reason the schema gave", res.Stats.Errors)
		}
		assertRun(t, db, res, statusFailed)
		got := rows(t, db, cloud)
		if len(got) != 1 || got[0].resourceID != "quota-2" {
			t.Errorf("projection rows = %+v, want only the accepted correction's", got)
		}
	})

	t.Run("keeps the old row when the create of a move is refused", func(t *testing.T) {
		const cloud = "os-sync-move-refused"
		registerSizeSchema(t, db, typeQuota, `{
			"type": "object",
			"required": ["slots"],
			"properties": {"slots": {"type": "integer"}}
		}`)
		fake := &fakeAdapter{types: []string{typeShare, typeQuota}, steps: stream(
			seen(typeShare, "res-1", projectA, "available", map[string]any{"size_gb": 10}))}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		mustSync(t, syncer, cloud)

		fake.steps = stream(seen(typeQuota, "res-1", projectA, "active", map[string]any{"slots": "many"}))
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the refused create")
		}
		if res.Stats.Deleted != 0 {
			t.Errorf("stats = %+v, want no delete counted for a move that did not land", res.Stats)
		}
		assertRun(t, db, res, statusFailed)
		got := rows(t, db, cloud)
		if len(got) != 1 || got[0].resourceType != typeShare || got[0].state != "available" {
			t.Errorf("projection rows = %+v, want the share still live", got)
		}

		// A size the schema takes moves the resource on the next run.
		fake.steps = stream(seen(typeQuota, "res-1", projectA, "active", map[string]any{"slots": 4}))
		assertStats(t, mustSync(t, syncer, cloud).Stats, tally(1, 0, 1))
	})

	t.Run("records a platform error text a jsonb column cannot hold", func(t *testing.T) {
		const cloud = "os-sync-error-text"
		// An HTTP client hands the response body back verbatim, and a misbehaving
		// proxy puts whatever it likes in one. PostgreSQL holds no NUL in a jsonb
		// document, so an unscreened one would fail the write that records why the
		// run ended and leave the row at 'running' for a run that is over.
		fake := &fakeAdapter{types: []string{typeShare}, steps: []step{{
			err: &reconciliation.EnumerationError{
				ResourceType: typeShare,
				Err:          errors.New("bad gateway: <html>\x00</html>"),
			},
		}}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the enumeration failure")
		}
		assertRun(t, db, res, statusFailed)
		if len(res.Stats.Errors) != 1 || strings.ContainsRune(res.Stats.Errors[0], 0) {
			t.Fatalf("stats errors = %q, want one carrying no NUL", res.Stats.Errors)
		}
		if !strings.Contains(res.Stats.Errors[0], `\x00`) {
			t.Errorf("stats errors = %q, want what the platform sent to stay legible", res.Stats.Errors)
		}
	})

	t.Run("keeps the head of a platform error text nothing bounds", func(t *testing.T) {
		const cloud = "os-sync-error-size"
		// An HTTP client hands the response body back verbatim, and a load
		// balancer answering a paginated listing with an error page makes that
		// body megabytes long. The reason is held for the run, written into a
		// jsonb column, answered to the caller, and logged, so only its head is
		// kept.
		const (
			body = 5 << 20 // what the platform sent
			kept = 4 << 10 // the package's maxErrorBytes
		)
		fake := &fakeAdapter{types: []string{typeShare}, steps: []step{{
			err: &reconciliation.EnumerationError{
				ResourceType: typeShare,
				Err:          errors.New(strings.Repeat("x", body)),
			},
		}}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the enumeration failure")
		}
		if len(res.Stats.Errors) != 1 {
			t.Fatalf("stats errors = %d entries, want one", len(res.Stats.Errors))
		}
		reason := res.Stats.Errors[0]
		if want := kept + len("… (truncated)"); len(reason) != want {
			t.Errorf("recorded reason = %d bytes, want its head and the marker, %d", len(reason), want)
		}
		// What the platform sent stays legible as far as it is kept: the type that
		// failed is named at the front, and the end says the rest was dropped.
		if !strings.HasPrefix(reason, "enumerating "+typeShare) {
			t.Errorf("recorded reason = %q…, want it naming the type that failed", reason[:32])
		}
		if !strings.HasSuffix(reason, "(truncated)") {
			t.Errorf("recorded reason = …%q, want it marked as truncated", reason[len(reason)-32:])
		}
		assertRun(t, db, res, statusFailed)
	})

	t.Run("keeps the first of a flood of reasons and counts them all", func(t *testing.T) {
		const cloud = "os-sync-error-flood"
		// Nothing bounds how many reasons an adapter produces, and they are stored
		// in a jsonb column, answered to the caller, and joined into one string.
		const (
			failures = 250
			kept     = 100 // the package's maxRecordedErrors
		)
		steps := make([]step, failures)
		for i := range steps {
			steps[i] = step{err: &reconciliation.EnumerationError{
				ResourceType: typeShare, Err: fmt.Errorf("listing page %d", i),
			}}
		}
		fake := &fakeAdapter{types: []string{typeShare}, steps: steps}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the enumeration failures")
		}
		if len(res.Stats.Errors) != kept {
			t.Errorf("stats errors = %d entries, want them capped at %d", len(res.Stats.Errors), kept)
		}
		if res.Stats.ErrorCount != failures {
			t.Errorf("error count = %d, want every reason counted, %d", res.Stats.ErrorCount, failures)
		}
		assertRun(t, db, res, statusFailed)
	})

	t.Run("commits a fleet that does not fit in one transaction", func(t *testing.T) {
		const cloud = "os-sync-batched"
		// The first sync of a cloud emits one correction per resource it holds,
		// and the ingest pipeline holds an advisory lock per resource until its
		// transaction commits. More resources than one batch carries is what
		// exercises the chunking that keeps the run off the shared lock table.
		const fleet = 250
		observed := make([]reconciliation.ObservedResource, fleet)
		for i := range observed {
			observed[i] = seen(typeShare, fmt.Sprintf("share-%03d", i), projectA,
				"available", map[string]any{"size_gb": 10})
		}
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(observed...)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(fleet, 0, 0))
		if got := len(corrections(t, db, cloud)); got != fleet {
			t.Errorf("stored corrections = %d, want one per resource, %d", got, fleet)
		}
		if got := len(rows(t, db, cloud)); got != fleet {
			t.Errorf("projection rows = %d, want one per resource, %d", got, fleet)
		}
	})

	t.Run("keeps both halves of a move in one transaction", func(t *testing.T) {
		const cloud = "os-sync-move-boundary"
		fake := &fakeAdapter{types: []string{typeShare, typeQuota}, steps: stream(
			seen(typeShare, "res-move", projectA, "available", map[string]any{"size_gb": 10}))}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		mustSync(t, syncer, cloud)

		if _, err := db.Store.Pool().Exec(t.Context(), `
			CREATE FUNCTION refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'refusing the delete of %', NEW.resource_id; END $$;
			CREATE TRIGGER refuse_delete BEFORE INSERT ON events FOR EACH ROW
			WHEN (NEW.cloud = '`+cloud+`' AND NEW.event_type = 'sync.delete') EXECUTE FUNCTION refuse_delete();`); err != nil {
			t.Fatalf("creating the refusing trigger: %v", err)
		}
		t.Cleanup(func() {
			if _, err := db.Store.Pool().Exec(context.Background(),
				`DROP TRIGGER refuse_delete ON events; DROP FUNCTION refuse_delete();`); err != nil {
				t.Errorf("dropping the refusing trigger: %v", err)
			}
		})

		// The creates of 99 other resources sort ahead of the move, so its create is
		// the last correction one transaction carries.
		fake.steps = stream(append(quotas(99),
			seen(typeQuota, "res-move", projectA, "active", map[string]any{"slots": 4}))...)
		if _, err := syncer.Sync(t.Context(), cloud, nil); err == nil {
			t.Fatal("Sync() error = nil, want the refused delete")
		}

		for _, row := range rows(t, db, cloud) {
			if row.resourceID == "res-move" && row.resourceType == typeQuota {
				t.Errorf("projection holds %+v, want no create without the delete that belongs to it", row)
			}
		}
	})

	t.Run("holds a move back when its resource changed while the run was booking", func(t *testing.T) {
		const cloud = "os-sync-move-overtaken"
		// The hook runs while the first batch of the second run is ingested, which
		// is after that run read the projection. The collector's power-off lands
		// there, under the type the resource still has.
		armed := false
		overtaking := ingest.New(registry.New(), false, hookFunc(func(_ context.Context, e event.Stored) error {
			if !armed || e.Cloud != cloud {
				return nil
			}
			armed = false
			ingestCollected(t, db, pipeline, collected(cloud, typeShare, "res-move", "share.power_off",
				pollTime.Add(time.Hour), "shutoff", nil))
			return nil
		}), nil)
		fake := &fakeAdapter{types: []string{typeShare, typeQuota}, steps: stream(
			seen(typeShare, "res-move", projectA, "available", map[string]any{"size_gb": 10}))}
		syncer := newSyncer(t, db, overtaking, cloud, fake)
		mustSync(t, syncer, cloud)

		armed = true
		moved := append(quotas(100), seen(typeQuota, "res-move", projectA, "active", map[string]any{"slots": 4}))
		fake.steps = stream(moved...)
		res := mustSync(t, syncer, cloud)

		want := tally(100, 0, 0)
		want.Deferred.Recent = 1
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "res-move"); row.state != "shutoff" {
			t.Errorf("share state = %q, want the row left live in the state of the power-off", row.state)
		}

		// The next run dates both halves behind the event.
		assertStats(t, mustSyncAt(t, syncer, cloud, &toldTime).Stats, tally(1, 0, 1))
		if row := rowOf(t, db, cloud, typeShare, "res-move"); row.deletedAt != rfc(toldTime) {
			t.Errorf("share deleted at %s, want %s", row.deletedAt, rfc(toldTime))
		}
	})

	t.Run("refuses a cloud whose adapter is not registered", func(t *testing.T) {
		const cloud = "os-sync-no-adapter"
		// New takes the configuration and the adapters independently, so a cloud
		// naming an adapter nobody registered reaches the run rather than being
		// caught when the configuration was loaded.
		cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
			Cloud: cloud, Platform: platform, Adapter: "absent",
		}}}
		syncer := reconciliation.New(db.Store, pipeline, cfg,
			map[string]reconciliation.Adapter{}, func() time.Time { return pollTime }, 0, nil)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil || !strings.Contains(err.Error(), "absent") {
			t.Errorf("Sync() error = %v, want it naming the adapter that is missing", err)
		}
		if res.RunID != "" {
			t.Errorf("Result = %+v, want the zero one for a cloud that cannot be synced", res)
		}
		if got := runsOf(t, db, cloud); got != 0 {
			t.Errorf("sync_runs rows = %d, want none for a run that never started", got)
		}
	})

	t.Run("takes its own corrections a second time as duplicates", func(t *testing.T) {
		const cloud = "os-sync-replay"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake, syncer := seedFleet(t, db, pipeline, cloud, share)
		items := storedItems(t, db, cloud)
		before := rows(t, db, cloud)

		var out ingest.Outcome
		if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
			var err error
			out, err = pipeline.Ingest(t.Context(), tx, items, event.SourceReconciliation, nil)
			return err
		}); err != nil {
			t.Fatalf("Ingest() error = %v, want nil", err)
		}

		if out.Accepted != 0 || out.Duplicates != len(items) || len(out.Rejected) != 0 {
			t.Errorf("Ingest() = %+v, want the %d corrections as duplicates", out, len(items))
		}
		if after := rows(t, db, cloud); !reflect.DeepEqual(after, before) {
			t.Errorf("projection rows = %+v, want them unchanged at %+v", after, before)
		}

		// The other half of the same guarantee: a run over an unchanged platform
		// has nothing to correct.
		fake.steps = stream(share)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		if after := rows(t, db, cloud); !reflect.DeepEqual(after, before) {
			t.Errorf("projection rows = %+v, want them unchanged at %+v", after, before)
		}
	})

	t.Run("bounds the next run by the last completed one", func(t *testing.T) {
		const cloud = "os-sync-window"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(share)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		first := mustSync(t, syncer, cloud)
		if fake.since != nil {
			// A cloud that never completed a run has no window to start from, so
			// its first run is a full one.
			t.Errorf("since = %s, want none for the first run of a cloud", fake.since)
		}

		fake.steps = stream(share)
		second := mustSync(t, syncer, cloud)
		started := runRow(t, db, first.RunID).StartedAt.Time
		if fake.since == nil || !fake.since.Equal(started) {
			t.Fatalf("since = %v, want the started_at of the completed run, %s", fake.since, started)
		}

		// A failed run does not move the window: what it could not enumerate is
		// exactly what it may have missed, so the next run walks that window
		// again from where the last completed run started.
		fake.steps = []step{{err: errManilaDown}}
		if _, err := syncer.Sync(t.Context(), cloud, nil); err == nil {
			t.Fatal("Sync() error = nil, want the failing run to fail")
		}
		fake.steps = stream(share)
		mustSync(t, syncer, cloud)

		completed := runRow(t, db, second.RunID).StartedAt.Time
		if fake.since == nil || !fake.since.Equal(completed) {
			t.Errorf("since = %v, want the last completed run's start, %s, rather than the failed run's",
				fake.since, completed)
		}
	})

	t.Run("dates the corrections of a told run at the instant it was told", func(t *testing.T) {
		const cloud = "os-sync-told-corrections"
		drifting := seen(typeShare, "share-drift", projectA, "available", map[string]any{"size_gb": 10})
		missed := seen(typeShare, "share-missed", projectB, "available", map[string]any{"size_gb": 20})
		fake, syncer := seedFleet(t, db, pipeline, cloud, drifting, missed)

		// One resource whose state drifted, one the platform no longer lists, and
		// one the projection does not hold. The platform exposes the new share's
		// own creation time, which a create carries whatever clock the run is on.
		fresh := seen(typeShare, "share-new", projectA, "available", map[string]any{"size_gb": 30})
		fresh.CreatedAt = &createTime
		fake.steps = stream(
			seen(typeShare, "share-drift", projectA, "in-use", map[string]any{"size_gb": 10}),
			fresh)
		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		assertStats(t, res.Stats, tally(1, 1, 1))
		// Every correction the platform gave no instant for is dated at the told
		// one rather than at the clock the Syncer was built with.
		assertCorrections(t, db, cloud, []correction{
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-drift",
				projectID: projectA, at: rfc(pollTime), state: "available",
				size: map[string]any{"size_gb": 10.0},
			},
			{
				eventType: "sync.update", resourceType: typeShare, resourceID: "share-drift",
				projectID: projectA, at: rfc(told), state: "in-use",
				size: map[string]any{"size_gb": 10.0},
			},
			{
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-missed",
				projectID: projectB, at: rfc(pollTime), state: "available",
				size: map[string]any{"size_gb": 20.0},
			},
			{
				eventType: "sync.delete", resourceType: typeShare, resourceID: "share-missed",
				projectID: projectB, at: rfc(told),
			},
			{
				// The platform's own instant, which the told one does not replace.
				eventType: "sync.create", resourceType: typeShare, resourceID: "share-new",
				projectID: projectA, at: rfc(createTime), state: "available",
				size: map[string]any{"size_gb": 30.0},
			},
		})
	})

	t.Run("starts a told run at the instant it was told", func(t *testing.T) {
		const cloud = "os-sync-told-instant"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(share)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		first := toldTime
		res := mustSyncAt(t, syncer, cloud, &first)

		// The adapter works from the same instant the run dates its corrections
		// at, so a window it bounds itself by and the corrections that come out of
		// it are measured from one clock.
		if !fake.at.Equal(first) {
			t.Errorf("the instant handed to the adapter = %s, want the told %s",
				rfc(fake.at), rfc(first))
		}
		if started := runRow(t, db, res.RunID).StartedAt.Time; !started.Equal(first) {
			t.Errorf("started at = %s, want the told %s", rfc(started), rfc(first))
		}

		// The window of the run that follows opens where the last completed run
		// started, which for a told run is the instant it was told.
		second := first.Add(time.Hour)
		mustSyncAt(t, syncer, cloud, &second)

		if fake.since == nil || !fake.since.Equal(first) {
			t.Fatalf("since = %v, want the first told run's instant, %s", fake.since, rfc(first))
		}
		if !fake.at.Equal(second) {
			t.Errorf("the instant handed to the adapter = %s, want the told %s",
				rfc(fake.at), rfc(second))
		}
	})

	t.Run("defers a create while the platform is still changing the resource", func(t *testing.T) {
		const cloud = "os-sync-defer-transitional-create"
		building := seen(typeShare, "share-building", projectA, "creating", map[string]any{"size_gb": 10})
		building.CreatedAt = &createTime
		building.Transitional = true
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(building)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1}
		assertStats(t, res.Stats, want)
		assertRun(t, db, res, statusCompleted)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none for a resource in transition", got)
		}
		if got := rows(t, db, cloud); len(got) != 0 {
			t.Errorf("projection rows = %+v, want none for a resource in transition", got)
		}

		// The platform finished the change and the collector's event never came,
		// so the next run books the create at the platform's own instant.
		built := seen(typeShare, "share-building", projectA, "available", map[string]any{"size_gb": 10})
		built.CreatedAt = &createTime
		fake.steps = stream(built)
		res = mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(1, 0, 0))
		assertCorrections(t, db, cloud, []correction{{
			eventType: "sync.create", resourceType: typeShare, resourceID: "share-building",
			projectID: projectA, at: rfc(createTime), state: "available",
			size: map[string]any{"size_gb": 10.0},
		}})
	})

	t.Run("defers an update of a resource in transition", func(t *testing.T) {
		const cloud = "os-sync-defer-transitional-update"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		attaching := seen(typeShare, "share-1", projectA, "attaching", map[string]any{"size_gb": 10})
		attaching.Transitional = true
		fake.steps = stream(attaching)
		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1}
		assertStats(t, res.Stats, want)
		for _, got := range corrections(t, db, cloud) {
			if got.eventType == "sync.update" {
				t.Errorf("stored correction = %+v, want no update of a resource in transition", got)
			}
		}
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "available" {
			t.Errorf("state = %q, want the row's %q kept", row.state, "available")
		}
	})

	t.Run("defers an application that differs on a resource in transition", func(t *testing.T) {
		const cloud = "os-sync-defer-transitional-application"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake, syncer := seedFleet(t, db, pipeline, cloud, tagged(share, "shop"))
		before := corrections(t, db, cloud)

		// The application is the only difference, and it waits like any other.
		busy := tagged(share, "billing")
		busy.Transitional = true
		fake.steps = stream(busy)
		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1}
		assertStats(t, res.Stats, want)
		assertCorrections(t, db, cloud, before)
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.application != "shop" {
			t.Errorf("application = %q, want the row's %q kept", row.application, "shop")
		}

		// The platform finished the change, so the next run books it.
		fake.steps = stream(tagged(share, "billing"))
		res = mustSync(t, syncer, cloud)

		want = tally(0, 0, 0)
		want.Refreshed = 1
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.application != "billing" {
			t.Errorf("application = %q, want the observed %q", row.application, "billing")
		}
	})

	t.Run("counts nothing for a resource in transition that matches its row", func(t *testing.T) {
		const cloud = "os-sync-defer-transitional-same"
		fake, syncer := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))

		// A transitional observation is still an observation, so the absence pass
		// does not read its row as gone either.
		busy := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		busy.Transitional = true
		fake.steps = stream(busy)
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		for _, got := range corrections(t, db, cloud) {
			if got.eventType == "sync.delete" {
				t.Errorf("stored correction = %+v, want no delete of a resource the platform lists", got)
			}
		}
	})

	t.Run("defers a create the platform dated inside the settle window", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-create"
		fresh := seen(typeShare, "share-fresh", projectA, "available", map[string]any{"size_gb": 10})
		changed := toldTime.Add(-30 * time.Second)
		fresh.ChangedAt = &changed
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(fresh)}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none for a change inside the window", got)
		}

		// The same observation a sync interval later lies outside the window.
		later := toldTime.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(1, 0, 0))
		assertCorrections(t, db, cloud, []correction{{
			eventType: "sync.create", resourceType: typeShare, resourceID: "share-fresh",
			projectID: projectA, at: rfc(later), state: "available",
			size: map[string]any{"size_gb": 10.0},
		}})
	})

	t.Run("defers a resurrection of a row a delete just reached", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-resurrection"
		alive := seen(typeShare, "share-gone", projectA, "available", map[string]any{"size_gb": 10})
		fake, seeder := seedFleet(t, db, pipeline, cloud, alive)

		// The delete lands at pollTime, inside the window of the run below.
		fake.steps = stream(vanished(typeShare, "share-gone", pollTime))
		mustSync(t, seeder, cloud)

		// The listing still names the resource, as one taken before the delete
		// landed would, and gives no instant of its own.
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)
		fake.steps = stream(alive)
		told := pollTime.Add(10 * time.Second)
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "share-gone"); row.state != "deleted" {
			t.Errorf("state = %q, want the row kept deleted while the delete settles", row.state)
		}

		later := told.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(1, 0, 0))
	})

	t.Run("defers a delete the platform reported inside the settle window", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-reported-delete"
		doomed := seen(typeShare, "share-doomed", projectA, "available", map[string]any{"size_gb": 10})
		doomed.CreatedAt = &createTime
		fake, _ := seedFleet(t, db, pipeline, cloud, doomed)
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		deletedAt := toldTime.Add(-10 * time.Second)
		fake.steps = stream(vanished(typeShare, "share-doomed", deletedAt))
		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "share-doomed"); row.state != "available" {
			t.Errorf("state = %q, want the row kept live while the delete settles", row.state)
		}

		later := toldTime.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(0, 0, 1))
		assertCorrection(t, db, cloud, "sync.delete", correction{
			eventType: "sync.delete", resourceType: typeShare, resourceID: "share-doomed",
			projectID: projectA, at: rfc(deletedAt),
		})
	})

	t.Run("defers a reported delete of a row an event just reached", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-reported-delete-row"
		fake, _ := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-doomed", projectA, "available", map[string]any{"size_gb": 10}))
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		// The platform dates the deletion a month before the window: the row's
		// newest event, at pollTime, is the only evidence of a change in flight.
		fake.steps = stream(vanished(typeShare, "share-doomed", deleteTime))
		told := pollTime.Add(10 * time.Second)
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "share-doomed"); row.state != "available" {
			t.Errorf("state = %q, want the row kept live while the delete settles", row.state)
		}

		later := told.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(0, 0, 1))
	})

	t.Run("defers a delete by absence of a row an event just reached", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-absence"
		// The seeding run dates both creates at pollTime, so a run told ten
		// seconds later finds both rows changed inside its window.
		fake, _ := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}),
			seen(typeShare, "share-2", projectB, "available", map[string]any{"size_gb": 20}))
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		fake.steps = nil
		told := pollTime.Add(10 * time.Second)
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 2}
		assertStats(t, res.Stats, want)
		for _, got := range corrections(t, db, cloud) {
			if got.eventType == "sync.delete" {
				t.Errorf("stored correction = %+v, want no delete of a row an event just reached", got)
			}
		}

		later := told.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(0, 0, 2))
		var deletes []correction
		for _, got := range corrections(t, db, cloud) {
			if got.eventType == "sync.delete" {
				deletes = append(deletes, got)
			}
		}
		if !reflect.DeepEqual(deletes, []correction{
			{
				eventType: "sync.delete", resourceType: typeShare, resourceID: "share-1",
				projectID: projectA, at: rfc(later),
			},
			{
				eventType: "sync.delete", resourceType: typeShare, resourceID: "share-2",
				projectID: projectB, at: rfc(later),
			},
		}) {
			t.Errorf("stored deletes = %+v, want both dated at the later run, %s", deletes, rfc(later))
		}
	})

	t.Run("defers an update of a row an event just reached", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-update"
		fake, _ := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		// No instant from the platform: the row's newest event is the evidence.
		fake.steps = stream(seen(typeShare, "share-1", projectA, "in-use", map[string]any{"size_gb": 10}))
		told := pollTime.Add(10 * time.Second)
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		for _, got := range corrections(t, db, cloud) {
			if got.eventType == "sync.update" {
				t.Errorf("stored correction = %+v, want no update of a row an event just reached", got)
			}
		}
	})

	t.Run("defers an update the platform dated inside the settle window", func(t *testing.T) {
		const cloud = "os-sync-defer-recent-platform-update"
		fake, _ := seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10}))
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		// The row's newest event is the seeding run's, a month before the window:
		// the platform's instant is the only evidence of the change.
		grown := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 20})
		changed := toldTime.Add(-30 * time.Second)
		grown.ChangedAt = &changed
		fake.steps = stream(grown)
		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)

		later := toldTime.Add(15 * time.Minute)
		res = mustSyncAt(t, syncer, cloud, &later)

		assertStats(t, res.Stats, tally(0, 1, 0))
	})

	t.Run("defers a resource the platform dates after the run", func(t *testing.T) {
		const cloud = "os-sync-defer-future"
		ahead := seen(typeShare, "share-ahead", projectA, "available", map[string]any{"size_gb": 10})
		changed := toldTime.Add(5 * time.Second)
		ahead.ChangedAt = &changed
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(ahead)}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Recent: 1}
		assertStats(t, res.Stats, want)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none for a change dated after the run", got)
		}
	})

	t.Run("books a resource the platform gave no change instant for", func(t *testing.T) {
		const cloud = "os-sync-defer-no-evidence"
		fresh := seen(typeShare, "share-fresh", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(fresh)}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(1, 0, 0))
		assertCorrection(t, db, cloud, "sync.create", correction{
			eventType: "sync.create", resourceType: typeShare, resourceID: "share-fresh",
			projectID: projectA, at: rfc(pollTime), state: "available",
			size: map[string]any{"size_gb": 10.0},
		})
	})

	t.Run("keeps deferring a resource in transition with the window off", func(t *testing.T) {
		const cloud = "os-sync-defer-window-off"
		dated := seen(typeShare, "share-now", projectA, "available", map[string]any{"size_gb": 10})
		changed := toldTime
		dated.ChangedAt = &changed
		busy := seen(typeShare, "share-busy", projectA, "creating", map[string]any{"size_gb": 20})
		busy.Transitional = true
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(dated, busy)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(1, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1}
		assertStats(t, res.Stats, want)
		assertCorrections(t, db, cloud, []correction{{
			eventType: "sync.create", resourceType: typeShare, resourceID: "share-now",
			projectID: projectA, at: rfc(told), state: "available",
			size: map[string]any{"size_gb": 10.0},
		}})
	})

	t.Run("counts a resource in transition that changed inside the window once", func(t *testing.T) {
		const cloud = "os-sync-defer-both-reasons"
		busy := seen(typeShare, "share-busy", projectA, "creating", map[string]any{"size_gb": 10})
		busy.Transitional = true
		changed := toldTime.Add(-30 * time.Second)
		busy.ChangedAt = &changed
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(busy)}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1}
		assertStats(t, res.Stats, want)
	})

	t.Run("reaches back by the settle window for the deleted listing", func(t *testing.T) {
		const cloud = "os-sync-defer-window-reach"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(share)}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		first := mustSync(t, syncer, cloud)
		if fake.since != nil {
			t.Errorf("since = %s, want none for the first run of a cloud", fake.since)
		}

		mustSync(t, syncer, cloud)
		want := runRow(t, db, first.RunID).StartedAt.Time.Add(-time.Minute)
		if fake.since == nil || !fake.since.Equal(want) {
			t.Errorf("since = %v, want the completed run's start less the window, %s", fake.since, want)
		}
	})

	t.Run("stores the deferred counts of a run that deferred nothing", func(t *testing.T) {
		const cloud = "os-sync-defer-nothing"
		fake := &fakeAdapter{types: []string{typeShare}}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		assertStoredDeferred(t, db, res, 0, 0)
	})

	t.Run("records no deferral for a run the stream ended", func(t *testing.T) {
		const cloud = "os-sync-defer-stream-error"
		busy := seen(typeShare, "share-busy", projectA, "creating", nil)
		busy.Transitional = true
		fake := &fakeAdapter{types: []string{typeShare}, steps: []step{
			{resource: busy},
			{err: errManilaDown},
		}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if want := "listing the resources of " + cloud + ": connection refused"; err == nil ||
			err.Error() != want {
			t.Fatalf("Sync() error = %v, want %q", err, want)
		}
		assertRun(t, db, res, statusFailed)
		if res.Stats.Deferred != (reconciliation.Deferred{}) {
			t.Errorf("deferred = %+v, want none for a run that never reached the diff", res.Stats.Deferred)
		}
		assertStoredDeferred(t, db, res, 0, 0)
		if got := corrections(t, db, cloud); len(got) != 0 {
			t.Errorf("stored corrections = %+v, want none", got)
		}
	})

	t.Run("keeps the deferred count of a run that could not enumerate a type", func(t *testing.T) {
		const cloud = "os-sync-defer-enumeration-error"
		busy := seen(typeRouter, "router-busy", projectA, "build", nil)
		busy.Transitional = true
		fake := &fakeAdapter{types: []string{typeShare, typeRouter}, steps: []step{
			{err: &reconciliation.EnumerationError{ResourceType: typeShare, Err: errManilaDown}},
			{resource: busy},
		}}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the enumeration failure")
		}
		assertRun(t, db, res, statusFailed)
		if res.Stats.Deferred != (reconciliation.Deferred{Transitional: 1}) {
			t.Errorf("deferred = %+v, want the router in transition", res.Stats.Deferred)
		}
		if want := []string{"enumerating " + typeShare + ": connection refused"}; !slices.Equal(res.Stats.Errors, want) {
			t.Errorf("stats errors = %q, want %q", res.Stats.Errors, want)
		}
		assertStoredDeferred(t, db, res, 1, 0)
	})

	t.Run("keeps the deferred count of a run whose ingest failed", func(t *testing.T) {
		const cloud = "os-sync-defer-ingest-error"
		// The database refuses every event of this cloud, so the run ends inside
		// the ingest loop, after the diff counted what it deferred.
		if _, err := db.Store.Pool().Exec(t.Context(), `
			CREATE FUNCTION refuse_event() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'refusing the event of %', NEW.resource_id;
			END $$;
			CREATE TRIGGER refuse_event BEFORE INSERT ON events FOR EACH ROW
			WHEN (NEW.cloud = '`+cloud+`') EXECUTE FUNCTION refuse_event();`); err != nil {
			t.Fatalf("creating the refusing trigger: %v", err)
		}
		t.Cleanup(func() {
			if _, err := db.Store.Pool().Exec(context.Background(),
				`DROP TRIGGER refuse_event ON events; DROP FUNCTION refuse_event();`); err != nil {
				t.Errorf("dropping the refusing trigger: %v", err)
			}
		})
		busy := seen(typeShare, "share-busy", projectA, "creating", nil)
		busy.Transitional = true
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(
			busy, seen(typeShare, "share-refused", projectA, "available", nil))}
		syncer := newSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if prefix := "ingesting the corrections of " + cloud + ": "; err == nil ||
			!strings.HasPrefix(err.Error(), prefix) {
			t.Fatalf("Sync() error = %v, want one prefixed %q", err, prefix)
		}
		assertRun(t, db, res, statusFailed)
		if res.Stats.Deferred != (reconciliation.Deferred{Transitional: 1}) {
			t.Errorf("deferred = %+v, want the share in transition", res.Stats.Deferred)
		}
		assertStoredDeferred(t, db, res, 1, 0)
	})

	t.Run("refuses a second sync of a cloud a run is holding", func(t *testing.T) {
		const cloud = "os-sync-lock"
		held := blockingAdapter()
		holder := newSyncer(t, db, pipeline, cloud, held)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := holder.Sync(context.Background(), cloud, nil); err != nil {
				t.Errorf("the holding Sync() error = %v, want nil", err)
			}
		}()
		<-held.entered

		refused := newSyncer(t, db, pipeline, cloud, &fakeAdapter{types: []string{typeShare}})
		res, err := refused.Sync(t.Context(), cloud, nil)

		if !errors.Is(err, reconciliation.ErrAlreadyRunning) {
			t.Errorf("Sync() error = %v, want %v", err, reconciliation.ErrAlreadyRunning)
		}
		if res.RunID != "" {
			t.Errorf("Result = %+v, want the zero one for a refused sync", res)
		}
		// The refused call writes no row at all: the run it stepped aside for is
		// the only one there is.
		if got := runsOf(t, db, cloud); got != 1 {
			t.Errorf("sync_runs rows = %d, want only the holding run's, 1", got)
		}

		close(held.released)
		wg.Wait()
	})

	t.Run("frees the lock after a run that finished, failed, or crashed", func(t *testing.T) {
		const cloud = "os-sync-lock-release"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(share)}
		syncer := newSyncer(t, db, pipeline, cloud, fake)
		mustSync(t, syncer, cloud)

		fake.steps = []step{{err: errManilaDown}}
		if _, err := syncer.Sync(t.Context(), cloud, nil); err == nil {
			t.Fatal("Sync() error = nil, want the failing run to fail")
		}

		fake.steps = []step{{panics: true}}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("Sync() returned, want the adapter's panic to reach the caller")
				}
			}()
			_, _ = syncer.Sync(t.Context(), cloud, nil)
		}()

		// The lock is session-scoped, so a run that ended any of those three ways
		// has to have given it back before the next one asks.
		fake.steps = stream(share)
		if _, err := syncer.Sync(t.Context(), cloud, nil); err != nil {
			t.Fatalf("Sync() error = %v, want the lock free again", err)
		}
	})

	t.Run("records the run and frees the lock when the caller's deadline passes", func(t *testing.T) {
		const cloud = "os-sync-deadline"
		blocked := blockingAdapter()
		syncer := newSyncer(t, db, pipeline, cloud, blocked)

		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		res, err := syncer.Sync(ctx, cloud, nil)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, context.DeadlineExceeded)
		}
		// The completion runs on a context of its own, so the row says the run is
		// over rather than staying at 'running' forever.
		assertRun(t, db, res, statusFailed)

		free := newSyncer(t, db, pipeline, cloud, &fakeAdapter{types: []string{typeShare}})
		if _, err := free.Sync(t.Context(), cloud, nil); err != nil {
			t.Errorf("Sync() error = %v, want the lock free again", err)
		}
	})

	t.Run("refuses a cloud the configuration does not name", func(t *testing.T) {
		syncer := newSyncer(t, db, pipeline, "os-sync-configured", &fakeAdapter{})

		res, err := syncer.Sync(t.Context(), "os-sync-unconfigured", nil)

		if !errors.Is(err, reconciliation.ErrUnknownCloud) {
			t.Errorf("Sync() error = %v, want %v", err, reconciliation.ErrUnknownCloud)
		}
		if res.RunID != "" {
			t.Errorf("Result = %+v, want the zero one for an unknown cloud", res)
		}
	})
}

// The volume types the naming adapter lists: the ids a cinder notification
// carries, and the names its volume listing reports for them.
const (
	ssdTypeID = "7a8b9c0d-1e2f-4a3b-8c4d-5e6f70819203"
	hddTypeID = "8b9c0d1e-2f3a-4b4c-9d5e-6f7081920314"
)

// TestSyncBooksADailySizeOncePerUTCDay follows a bucket whose volume moves
// between any two runs. The runs settle for a minute, the way a deployment's do,
// and each is told the instant it is at.
func TestSyncBooksADailySizeOncePerUTCDay(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)

	// day is midnight of a day after pollTime, which is past every row.
	day := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	measured := func(project string, volume float64) reconciliation.ObservedResource {
		bucket := seen(typeBucket, "tenant/assets", project, "active", map[string]any{"size_gb": volume})
		bucket.Unannounced = []string{"size_gb"}
		bucket.DailySize = true
		return bucket
	}
	booked := func(eventType, project string, at time.Time, volume float64) correction {
		return correction{
			eventType: eventType, resourceType: typeBucket, resourceID: "tenant/assets",
			projectID: project, at: rfc(at), state: "active", size: map[string]any{"size_gb": volume},
		}
	}
	// watch hands back a run of cloud: the platform holds bucket at the instant,
	// and the run is to finish clean with want as its stats.
	watch := func(t *testing.T, cloud string) func(time.Time, reconciliation.ObservedResource, reconciliation.Stats) {
		t.Helper()

		fake := &fakeAdapter{types: []string{typeBucket}}
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)
		return func(at time.Time, bucket reconciliation.ObservedResource, want reconciliation.Stats) {
			t.Helper()

			fake.steps = stream(bucket)
			res := mustSyncAt(t, syncer, cloud, &at)
			assertStats(t, res.Stats, want)
			assertRun(t, db, res, statusCompleted)
		}
	}
	refreshed := tally(0, 0, 0)
	refreshed.Refreshed = 1

	t.Run("books the first volume of a day and leaves the later ones", func(t *testing.T) {
		const cloud = "os-daily-volume"
		run := watch(t, cloud)

		run(day.Add(10*time.Hour), measured(projectA, 100), tally(1, 0, 0))
		run(day.Add(10*time.Hour+10*time.Minute), measured(projectA, 101.25), tally(0, 0, 0))
		run(day.Add(23*time.Hour+50*time.Minute), measured(projectA, 104.5), tally(0, 0, 0))
		assertCorrections(t, db, cloud, []correction{booked("sync.create", projectA, day.Add(10*time.Hour), 100)})

		next := day.Add(24*time.Hour + 10*time.Minute)
		run(next, measured(projectA, 105), refreshed)
		assertCorrections(t, db, cloud, []correction{
			booked("sync.create", projectA, day.Add(10*time.Hour), 100),
			booked("sync.update", projectA, next, 105),
		})

		// The bucket rests on the third day, so the day books nothing.
		run(next.Add(24*time.Hour), measured(projectA, 105), tally(0, 0, 0))
		if got := len(corrections(t, db, cloud)); got != 2 {
			t.Errorf("stored corrections = %d, want the unchanged bucket to add none to the 2", got)
		}
	})

	t.Run("books every owner of a day with the volume of the instant", func(t *testing.T) {
		const cloud = "os-daily-owner"
		run := watch(t, cloud)
		first, second := day.Add(11*time.Hour), day.Add(15*time.Hour)

		run(day.Add(10*time.Hour), measured(projectA, 100), tally(1, 0, 0))
		run(first, measured(projectB, 101), tally(0, 1, 0))
		run(second, measured(projectA, 102), tally(0, 1, 0))
		assertCorrections(t, db, cloud, []correction{
			booked("sync.create", projectA, day.Add(10*time.Hour), 100),
			booked("sync.update", projectB, first, 101),
			booked("sync.update", projectA, second, 102),
		})
	})

	t.Run("waits until the day after an event dated ahead of the run", func(t *testing.T) {
		const cloud = "os-daily-ahead"
		run := watch(t, cloud)

		// The row is written by a run a day ahead of the ones that follow it.
		ahead := day.Add(34 * time.Hour)
		run(ahead, measured(projectA, 100), tally(1, 0, 0))
		run(day.Add(12*time.Hour), measured(projectA, 101), tally(0, 0, 0))
		run(day.Add(47*time.Hour), measured(projectA, 102), tally(0, 0, 0))
		assertCorrections(t, db, cloud, []correction{booked("sync.create", projectA, ahead, 100)})

		run(day.Add(48*time.Hour), measured(projectA, 103), refreshed)
		assertCorrections(t, db, cloud, []correction{
			booked("sync.create", projectA, ahead, 100),
			booked("sync.update", projectA, day.Add(48*time.Hour), 103),
		})
	})

	t.Run("books every change of a size that is no daily measurement", func(t *testing.T) {
		const cloud = "os-daily-off"
		run := watch(t, cloud)
		moving := func(volume float64) reconciliation.ObservedResource {
			bucket := measured(projectA, volume)
			bucket.DailySize = false
			return bucket
		}

		run(day.Add(10*time.Hour), moving(100), tally(1, 0, 0))
		run(day.Add(11*time.Hour), moving(101), refreshed)
		run(day.Add(12*time.Hour), moving(102), refreshed)
		assertCorrections(t, db, cloud, []correction{
			booked("sync.create", projectA, day.Add(10*time.Hour), 100),
			booked("sync.update", projectA, day.Add(11*time.Hour), 101),
			booked("sync.update", projectA, day.Add(12*time.Hour), 102),
		})
	})
}

// TestSyncConfirmsAnAbsenceBeforeItsDelete covers the adapter that checks what
// its listing left out. TestSync holds the adapters that do not to booking such
// a delete unasked.
func TestSyncConfirmsAnAbsenceBeforeItsDelete(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)
	bucket := func(id string) reconciliation.ObservedResource {
		return seen(typeBucket, id, projectA, "active", map[string]any{"size_gb": 10})
	}
	share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
	// seed puts resources into the projection of cloud and hands back the adapter
	// that checks the absences of the runs after it.
	seed := func(t *testing.T, cloud string, resources ...reconciliation.ObservedResource,
	) (*checkingAdapter, *reconciliation.Syncer) {
		t.Helper()

		fake, _ := seedFleet(t, db, pipeline, cloud, resources...)
		checker := &checkingAdapter{fakeAdapter: fake}
		return checker, newSyncer(t, db, pipeline, cloud, checker)
	}

	t.Run("deletes what the check confirms", func(t *testing.T) {
		const cloud = "os-absent-confirmed"
		checker, syncer := seed(t, cloud, bucket("tenant/c"), bucket("tenant/a"), bucket("tenant/b"), share)

		checker.steps = stream(bucket("tenant/b"))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 3))
		// One question per type that misses something, its ids in order.
		want := []absenceCall{
			{resourceType: typeBucket, ids: []string{"tenant/a", "tenant/c"}},
			{resourceType: typeShare, ids: []string{"share-1"}},
		}
		if !reflect.DeepEqual(checker.calls, want) {
			t.Errorf("the run asked %+v, want %+v", checker.calls, want)
		}
		for id, state := range map[string]string{"tenant/a": "deleted", "tenant/b": "active", "tenant/c": "deleted"} {
			if row := rowOf(t, db, cloud, typeBucket, id); row.state != state {
				t.Errorf("%s state = %q, want %q", id, row.state, state)
			}
		}

		// Nothing live is missing from the same answer a second time.
		checker.calls = nil
		assertStats(t, mustSync(t, syncer, cloud).Stats, tally(0, 0, 0))
		if checker.calls != nil {
			t.Errorf("the run asked %+v about rows that are deleted, want nothing", checker.calls)
		}
	})

	t.Run("deletes nothing of a type whose check fails", func(t *testing.T) {
		const cloud = "os-absent-refused"
		checker, syncer := seed(t, cloud, bucket("moved"), bucket("tenant/a"), bucket("tenant/b"),
			bucket("tenant/c"), share)

		// What the listing did name is corrected all the same, and so is the share.
		// A bucket that is now a share waits: its old row cannot be ended.
		grown := bucket("tenant/c")
		grown.Size = map[string]any{"size_gb": 20}
		checker.steps = stream(grown, bucket("tenant/d"),
			seen(typeShare, "moved", projectA, "available", share.Size))
		checker.errs = map[string]error{typeBucket: errors.New("the gateway still holds a bucket")}
		res, err := syncer.Sync(t.Context(), cloud, nil)

		reason := "confirming the absent fake_bucket resources of os-absent-refused: the gateway still holds a bucket"
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("Sync() error = %v, want one that holds %q", err, reason)
		}
		want := tally(1, 1, 1)
		want.Deferred.Recent = 1
		want.Errors, want.ErrorCount = []string{reason}, 1
		assertStats(t, res.Stats, want)
		assertRun(t, db, res, statusFailed)
		// The types after a failed one are asked about all the same.
		calls := []absenceCall{
			{resourceType: typeBucket, ids: []string{"moved", "tenant/a", "tenant/b"}},
			{resourceType: typeShare, ids: []string{"share-1"}},
		}
		if !reflect.DeepEqual(checker.calls, calls) {
			t.Errorf("the run asked %+v, want %+v", checker.calls, calls)
		}
		for _, id := range []string{"moved", "tenant/a", "tenant/b"} {
			if row := rowOf(t, db, cloud, typeBucket, id); row.state != "active" {
				t.Errorf("%s state = %q, want the bucket left alone", id, row.state)
			}
		}
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "deleted" {
			t.Errorf("share state = %q, want %q", row.state, "deleted")
		}
	})

	t.Run("defers what changed while the platform was asked", func(t *testing.T) {
		const cloud = "os-absent-slow"
		checker, _ := seed(t, cloud, bucket("tenant/a"), share)
		syncer, _ := settlingSyncer(t, db, pipeline, cloud, checker, time.Minute)

		// The listing names the share with another size, and the collector reports
		// its end while the check of the bucket runs.
		grown := share
		grown.Size = map[string]any{"size_gb": 20}
		checker.steps = stream(grown)
		checker.meanwhile = func() {
			ingestCollected(t, db, pipeline, collected(cloud, typeShare, "share-1", "share.delete.end",
				toldTime.Add(8*time.Second), "deleted", nil))
		}
		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 1)
		want.Deferred.Recent = 1
		assertStats(t, res.Stats, want)
		if row := rowOf(t, db, cloud, typeShare, "share-1"); row.state != "deleted" {
			t.Errorf("share state = %q, want the end the collector reported to stand", row.state)
		}
	})

	t.Run("asks nothing about what the listing named", func(t *testing.T) {
		const cloud = "os-absent-none"
		checker, syncer := seed(t, cloud, bucket("tenant/a"), bucket("tenant/b"), share)

		// A resource the platform reports as deleted is named as well.
		checker.steps = stream(share, bucket("tenant/a"), vanished(typeBucket, "tenant/b", pollTime))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 1))
		if checker.calls != nil {
			t.Errorf("the run asked %+v, want nothing of a run that misses nothing", checker.calls)
		}
	})

	t.Run("asks nothing about a type the run did not reach the end of", func(t *testing.T) {
		const cloud = "os-absent-incomplete"
		checker, syncer := seed(t, cloud, bucket("tenant/a"), share)

		checker.steps = append(stream(share), step{
			err: &reconciliation.EnumerationError{ResourceType: typeBucket, Err: errManilaDown},
		})
		res, err := syncer.Sync(t.Context(), cloud, nil)
		if err == nil {
			t.Fatal("Sync() error = nil, want the type the run could not enumerate")
		}

		if res.Stats.Deleted != 0 || checker.calls != nil {
			t.Errorf("the run deleted %d and asked %+v, want neither", res.Stats.Deleted, checker.calls)
		}
	})
}

// TestSyncStoresSizeNames holds the sync to the size names an adapter lists: a
// run replaces the cloud's rows with what the listing reported, and a listing
// that failed or that it cannot store leaves them as they were, without
// holding back a single correction.
func TestSyncStoresSizeNames(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)

	ssd := reconciliation.SizeValue{ResourceType: "volume", Member: "type", Value: ssdTypeID}
	hdd := reconciliation.SizeValue{ResourceType: "volume", Member: "type", Value: hddTypeID}

	t.Run("stores the names the adapter lists", func(t *testing.T) {
		const cloud = "os-names-store"
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}},
			names:       map[reconciliation.SizeValue]string{ssd: "ssd", hdd: "hdd"},
		}

		res := mustSync(t, newSyncer(t, db, pipeline, cloud, naming), cloud)

		assertRun(t, db, res, statusCompleted)
		assertSizeNames(t, db, cloud, []sizeName{
			{resourceType: "volume", member: "type", value: ssdTypeID, name: "ssd"},
			{resourceType: "volume", member: "type", value: hddTypeID, name: "hdd"},
		})
	})

	t.Run("replaces the names an earlier run stored", func(t *testing.T) {
		const cloud = "os-names-replace"
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}},
			names:       map[reconciliation.SizeValue]string{ssd: "ssd", hdd: "hdd"},
		}
		syncer := newSyncer(t, db, pipeline, cloud, naming)
		mustSync(t, syncer, cloud)

		naming.names = map[reconciliation.SizeValue]string{ssd: "fast-ssd"}
		res := mustSync(t, syncer, cloud)

		assertRun(t, db, res, statusCompleted)
		assertSizeNames(t, db, cloud, []sizeName{
			{resourceType: "volume", member: "type", value: ssdTypeID, name: "fast-ssd"},
		})
	})

	t.Run("deletes the names of a cloud whose listing is empty", func(t *testing.T) {
		tests := []struct {
			name  string
			names map[reconciliation.SizeValue]string
		}{
			{name: "an empty map", names: map[reconciliation.SizeValue]string{}},
			{name: "a nil map", names: nil},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cloud := "os-names-empty-" + strings.ReplaceAll(tt.name, " ", "-")
				other := cloud + "-other"
				storeSizeName(t, db, cloud, sizeName{"volume", "type", ssdTypeID, "ssd"})
				storeSizeName(t, db, other, sizeName{"volume", "type", ssdTypeID, "ssd"})
				naming := &namingAdapter{fakeAdapter: &fakeAdapter{types: []string{typeShare}}, names: tt.names}

				res := mustSync(t, newSyncer(t, db, pipeline, cloud, naming), cloud)

				assertRun(t, db, res, statusCompleted)
				assertSizeNames(t, db, cloud, nil)
				assertSizeNames(t, db, other, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
			})
		}
	})

	t.Run("leaves the names alone for an adapter that names nothing", func(t *testing.T) {
		const cloud = "os-names-unnamed"
		storeSizeName(t, db, cloud, sizeName{"volume", "type", ssdTypeID, "ssd"})

		res := mustSync(t, newSyncer(t, db, pipeline, cloud, &fakeAdapter{types: []string{typeShare}}), cloud)

		assertRun(t, db, res, statusCompleted)
		assertSizeNames(t, db, cloud, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
	})

	t.Run("keeps the names and the corrections when the listing fails", func(t *testing.T) {
		const cloud = "os-names-listing-error"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		missed := seen(typeShare, "share-missed", projectB, "available", map[string]any{"size_gb": 20})
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}, steps: stream(share, missed)},
			names:       map[reconciliation.SizeValue]string{ssd: "ssd"},
		}
		syncer := newSyncer(t, db, pipeline, cloud, naming)
		mustSync(t, syncer, cloud)

		// The listing of the names breaks, and the inventory drifted twice: a
		// share is new and one is gone. Neither correction depends on the names.
		fresh := seen(typeShare, "share-fresh", projectA, "available", map[string]any{"size_gb": 30})
		naming.steps, naming.namesErr = stream(share, fresh), errManilaDown
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		want := reconciliation.Stats{
			Created: 1, Deleted: 1, ErrorCount: 1,
			Errors: []string{"listing the size names of " + cloud + ": " + errManilaDown.Error()},
		}
		assertStats(t, res.Stats, want)
		assertRun(t, db, res, statusFailed)
		if row := rowOf(t, db, cloud, typeShare, "share-missed"); row.state != "deleted" {
			t.Errorf("share-missed state = %q, want the missed delete booked", row.state)
		}
		assertSizeNames(t, db, cloud, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
	})

	t.Run("leaves the names alone when the listing ends the run", func(t *testing.T) {
		const cloud = "os-names-aborted"
		storeSizeName(t, db, cloud, sizeName{"volume", "type", ssdTypeID, "ssd"})
		// The resource listing is what proves the account's scope, so a run it
		// ended must not read names an account of a lesser scope would see.
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}, steps: []step{{err: errManilaDown}}},
			names:       map[reconciliation.SizeValue]string{hdd: "hdd"},
		}

		res, err := newSyncer(t, db, pipeline, cloud, naming).Sync(t.Context(), cloud, nil)

		if !errors.Is(err, errManilaDown) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, errManilaDown)
		}
		assertRun(t, db, res, statusFailed)
		assertSizeNames(t, db, cloud, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
	})

	t.Run("keeps the stored names when the database refuses one", func(t *testing.T) {
		const cloud = "os-names-refused-write"
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}},
			names:       map[reconciliation.SizeValue]string{ssd: "ssd"},
		}
		syncer := newSyncer(t, db, pipeline, cloud, naming)
		mustSync(t, syncer, cloud)

		// The ssd row sorts first, so its new name is written before the database
		// refuses the NUL in the hdd row's name.
		naming.names = map[reconciliation.SizeValue]string{ssd: "fast-ssd", hdd: "hd\x00d"}
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		assertRun(t, db, res, statusFailed)
		prefix := "storing the size names of " + cloud + ": inserting the name of "
		if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
			t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, prefix)
		}
		assertSizeNames(t, db, cloud, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
	})

	t.Run("refuses an incomplete name and keeps the stored ones", func(t *testing.T) {
		tests := []struct {
			name  string
			value reconciliation.SizeValue
			named string
		}{
			{name: "the name is empty", value: hdd, named: ""},
			{name: "the value is empty", value: reconciliation.SizeValue{ResourceType: "volume", Member: "type"}, named: "hdd"},
			{name: "the member is empty", value: reconciliation.SizeValue{ResourceType: "volume", Value: hddTypeID}, named: "hdd"},
			{name: "the resource type is empty", value: reconciliation.SizeValue{Member: "type", Value: hddTypeID}, named: "hdd"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cloud := "os-names-incomplete-" + strings.ReplaceAll(tt.name, " ", "-")
				naming := &namingAdapter{
					fakeAdapter: &fakeAdapter{types: []string{typeShare}},
					names:       map[reconciliation.SizeValue]string{ssd: "ssd"},
				}
				syncer := newSyncer(t, db, pipeline, cloud, naming)
				mustSync(t, syncer, cloud)

				naming.names = map[reconciliation.SizeValue]string{ssd: "fast-ssd", tt.value: tt.named}
				res, err := syncer.Sync(t.Context(), cloud, nil)

				if err == nil {
					t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
				}
				assertRun(t, db, res, statusFailed)
				prefix := "storing the size names of " + cloud + ": the adapter reported an incomplete size name"
				if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
					t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, prefix)
				}
				assertSizeNames(t, db, cloud, []sizeName{{"volume", "type", ssdTypeID, "ssd"}})
			})
		}
	})

	t.Run("books no correction for a collector event the names resolved", func(t *testing.T) {
		const cloud = "os-names-no-drift"
		naming := &namingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{"volume"}, steps: stream(
				seen("volume", "vol-1", projectA, "available", map[string]any{"size_gb": 100, "type": "ssd"}))},
			names: map[reconciliation.SizeValue]string{ssd: "ssd"},
		}
		syncer := newSyncer(t, db, pipeline, cloud, naming)
		mustSync(t, syncer, cloud)

		// The collector reports a resize the way cinder sends it: under the type's
		// id, which the names the first run stored resolve.
		state := "available"
		resize := event.Event{
			EventID: "vol-1-resize", Timestamp: pollTime.Add(time.Hour), EventType: "volume.resize",
			Platform: platform, Cloud: cloud, ResourceType: "volume", ResourceID: "vol-1",
			ProjectID: projectA, Source: event.SourceCollector,
			Payload: event.PayloadEnvelope{
				State: &state,
				Size:  map[string]any{"size_gb": 200, "type": ssdTypeID},
			},
		}
		raw, err := json.Marshal(resize)
		if err != nil {
			t.Fatalf("marshaling the resize: %v", err)
		}
		if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
			_, err := pipeline.Ingest(t.Context(), tx, []json.RawMessage{raw}, event.SourceCollector, nil)
			return err
		}); err != nil {
			t.Fatalf("Ingest() error = %v, want nil", err)
		}

		naming.steps = stream(
			seen("volume", "vol-1", projectA, "available", map[string]any{"size_gb": 200, "type": "ssd"}))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		assertRun(t, db, res, statusCompleted)
	})
}

// TestSyncStoresTypeRules holds the sync to the type rules an adapter lists: a
// run replaces the cloud's rows with what the listing reported, and a listing
// that failed or that it cannot store leaves them as they were, without
// holding back a single correction.
func TestSyncStoresTypeRules(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)

	rule := func(flavor string) reconciliation.TypeRule {
		return reconciliation.TypeRule{
			ResourceType: "instance", Member: "flavor", Value: flavor, Becomes: "baremetal_server",
		}
	}
	gpu, big := rule("bm1.gpu"), rule("bm1.big")

	const server = "server-1"
	servers := []string{"instance", "baremetal_server"}
	size := func(flavor string) map[string]any {
		return map[string]any{"vcpus": 64, "ram_gb": 512, "disk_gb": 960, "flavor": flavor}
	}
	// metal is the server as the platform's listing tells it, on a flavor that
	// carries its rule. The platform's events name it an instance.
	metal := func(flavor string) reconciliation.ObservedResource {
		carried := rule(flavor)
		typed := size(flavor)
		typed["type"] = flavor
		obs := seen("baremetal_server", server, projectA, "active", typed)
		obs.TypeRule = &carried
		return obs
	}
	powerOff := func(cloud string, at time.Time) event.Event {
		return collected(cloud, "instance", server, "compute.instance.power_off.end", at, "shutoff", nil)
	}

	t.Run("stores the rules the adapter lists and deletes them for an empty list", func(t *testing.T) {
		const cloud, other = "os-rules-store", "os-rules-store-other"
		storeTypeRule(t, db, other, gpu)
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}},
			rules:       []reconciliation.TypeRule{gpu, big},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)

		assertRun(t, db, mustSync(t, syncer, cloud), statusCompleted)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{big, gpu})

		retyping.rules = nil
		assertRun(t, db, mustSync(t, syncer, cloud), statusCompleted)
		assertTypeRules(t, db, cloud, nil)
		assertTypeRules(t, db, other, []reconciliation.TypeRule{gpu})
	})

	t.Run("leaves the rules alone for an adapter that lists none", func(t *testing.T) {
		const cloud = "os-rules-unlisted"
		storeTypeRule(t, db, cloud, gpu)

		res := mustSync(t, newSyncer(t, db, pipeline, cloud, &fakeAdapter{types: []string{typeShare}}), cloud)

		assertRun(t, db, res, statusCompleted)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
	})

	t.Run("keeps the rules and the corrections when the listing fails", func(t *testing.T) {
		const cloud = "os-rules-listing-error"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		missed := seen(typeShare, "share-missed", projectB, "available", map[string]any{"size_gb": 20})
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}, steps: stream(share, missed)},
			rules:       []reconciliation.TypeRule{gpu},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		// The missed delete is what a type that lost its completeness would hold
		// back, so its correction says that none did.
		retyping.steps, retyping.rulesErr = stream(share), errManilaDown
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		assertStats(t, res.Stats, reconciliation.Stats{
			Deleted: 1, ErrorCount: 1,
			Errors: []string{"listing the type rules of " + cloud + ": " + errManilaDown.Error()},
		})
		assertRun(t, db, res, statusFailed)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
	})

	t.Run("keeps the stored rules when the database refuses one", func(t *testing.T) {
		const cloud = "os-rules-refused-write"
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}},
			rules:       []reconciliation.TypeRule{gpu},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		// The big flavor sorts first, so its rule is written before the database
		// refuses the NUL in the other one.
		retyping.rules = []reconciliation.TypeRule{rule("bm1.g\x00pu"), big}
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		assertRun(t, db, res, statusFailed)
		prefix := "storing the type rules of " + cloud + ": inserting the rule for "
		if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
			t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, prefix)
		}
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
	})

	t.Run("refuses an incomplete rule and keeps the stored ones", func(t *testing.T) {
		for name, edit := range map[string]func(*reconciliation.TypeRule){
			"the resource type is empty":     func(r *reconciliation.TypeRule) { r.ResourceType = "" },
			"the member is empty":            func(r *reconciliation.TypeRule) { r.Member = "" },
			"the value is empty":             func(r *reconciliation.TypeRule) { r.Value = "" },
			"the type it becomes is empty":   func(r *reconciliation.TypeRule) { r.Becomes = "" },
			"the type it becomes is its own": func(r *reconciliation.TypeRule) { r.Becomes = r.ResourceType },
		} {
			t.Run(name, func(t *testing.T) {
				cloud := "os-rules-incomplete-" + strings.ReplaceAll(name, " ", "-")
				storeTypeRule(t, db, cloud, gpu)
				broken := big
				edit(&broken)
				retyping := &retypingAdapter{
					fakeAdapter: &fakeAdapter{types: []string{typeShare}},
					rules:       []reconciliation.TypeRule{big, broken},
				}

				res, err := newSyncer(t, db, pipeline, cloud, retyping).Sync(t.Context(), cloud, nil)

				if err == nil {
					t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
				}
				assertRun(t, db, res, statusFailed)
				prefix := "storing the type rules of " + cloud + ": the adapter reported an incomplete type rule"
				if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
					t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, prefix)
				}
				assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
			})
		}
	})

	t.Run("leaves the rules alone when the listing ends the run", func(t *testing.T) {
		const cloud = "os-rules-aborted"
		storeTypeRule(t, db, cloud, gpu)
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: []string{typeShare}, steps: []step{{err: errManilaDown}}},
			rules:       []reconciliation.TypeRule{big},
		}

		res, err := newSyncer(t, db, pipeline, cloud, retyping).Sync(t.Context(), cloud, nil)

		if !errors.Is(err, errManilaDown) {
			t.Fatalf("Sync() error = %v, want it wrapping %v", err, errManilaDown)
		}
		assertRun(t, db, res, statusFailed)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
	})

	t.Run("moves no server before its rules are stored", func(t *testing.T) {
		const cloud = "os-rules-before-move"
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: servers, steps: stream(
				seen("instance", server, projectA, "active", size("bm1.gpu")))},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		retyping.steps, retyping.rulesErr = stream(metal("bm1.gpu")), errManilaDown
		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		assertStats(t, res.Stats, reconciliation.Stats{
			Deferred: reconciliation.Deferred{Recent: 1}, ErrorCount: 1,
			Errors: []string{"listing the type rules of " + cloud + ": " + errManilaDown.Error()},
		})
		if row := rowOf(t, db, cloud, "instance", server); row.state != "active" {
			t.Errorf("instance state = %q, want the server left where its events arrive", row.state)
		}

		// With the rule stored the server moves, and its next event goes with it.
		retyping.rules, retyping.rulesErr = []reconciliation.TypeRule{gpu}, nil
		assertStats(t, mustSync(t, syncer, cloud).Stats, tally(1, 0, 1))
		ingestCollected(t, db, pipeline, powerOff(cloud, pollTime.Add(time.Hour)))
		if row := rowOf(t, db, cloud, "baremetal_server", server); row.state != "shutoff" {
			t.Errorf("bare-metal state = %q, want the power-off booked there", row.state)
		}
	})

	t.Run("keeps the rule a live server carries when the adapter lists it no longer", func(t *testing.T) {
		const cloud = "os-rules-carried"
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: servers, steps: stream(metal("bm1.gpu"))},
			rules:       []reconciliation.TypeRule{gpu, big},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{big, gpu})

		// The operator deletes both flavors while a server still runs on one.
		retyping.rules = nil
		assertRun(t, db, mustSync(t, syncer, cloud), statusCompleted)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})

		ingestCollected(t, db, pipeline, powerOff(cloud, pollTime.Add(time.Hour)))
		if got := rows(t, db, cloud); len(got) != 1 || got[0].resourceType != "baremetal_server" ||
			got[0].state != "shutoff" {
			t.Errorf("projection rows = %+v, want the power-off on the bare-metal server alone", got)
		}

		// A run that did not reach the end of the servers cannot tell which of them
		// still carry a rule, and one that did deletes the rule with the server.
		retyping.steps = []step{{err: &reconciliation.EnumerationError{
			ResourceType: "baremetal_server", Err: errManilaDown,
		}}}
		if _, err := syncer.Sync(t.Context(), cloud, nil); err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the failed listing")
		}
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})
		retyping.steps = nil
		mustSync(t, syncer, cloud)
		assertTypeRules(t, db, cloud, nil)
	})

	t.Run("keeps the rules for a server the last run without one left where it was", func(t *testing.T) {
		const cloud, moved = "os-rules-deferred", "server-2"
		second := metal("bm1.gpu")
		second.ResourceID = moved
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: servers, steps: stream(metal("bm1.gpu"), second)},
			rules:       []reconciliation.TypeRule{gpu},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		// The operator switches the setting off while nova rebuilds one of the two.
		rebuilding := seen("instance", server, projectA, "active", size("bm1.gpu"))
		rebuilding.Transitional = true
		other := seen("instance", moved, projectA, "active", size("bm1.gpu"))
		retyping.rules, retyping.steps = nil, stream(rebuilding, other)
		want := tally(1, 0, 1)
		want.Deferred.Transitional = 1
		assertStats(t, mustSync(t, syncer, cloud).Stats, want)
		assertTypeRules(t, db, cloud, []reconciliation.TypeRule{gpu})

		// The rule sends the events of the server it was kept for to its row, and
		// moves the other one nowhere.
		for _, id := range []string{server, moved} {
			ingestCollected(t, db, pipeline, collected(cloud, "instance", id, "compute.instance.rebuild.end",
				pollTime.Add(time.Hour), "active", size("bm1.gpu")))
		}
		live := map[string]string{}
		for _, row := range rows(t, db, cloud) {
			if row.state != "deleted" {
				live[row.resourceID] += row.resourceType
			}
		}
		if want := map[string]string{server: "baremetal_server", moved: "instance"}; !maps.Equal(live, want) {
			t.Errorf("live rows = %v, want %v", live, want)
		}

		rebuilding.Transitional = false
		retyping.steps = stream(rebuilding, other)
		assertStats(t, mustSync(t, syncer, cloud).Stats, tally(1, 0, 1))
		assertTypeRules(t, db, cloud, nil)
	})

	t.Run("fails the run that cannot delete the rules, and keeps its corrections", func(t *testing.T) {
		const cloud = "os-rules-refused-delete"
		storeTypeRule(t, db, cloud, gpu)
		if _, err := db.Store.Pool().Exec(t.Context(), `
			CREATE FUNCTION refuse_rule_delete() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'refusing the delete of %', OLD.value; END $$;
			CREATE TRIGGER refuse_rule_delete BEFORE DELETE ON type_rules FOR EACH ROW
			WHEN (OLD.cloud = '`+cloud+`') EXECUTE FUNCTION refuse_rule_delete();`); err != nil {
			t.Fatalf("creating the refusing trigger: %v", err)
		}
		retyping := &retypingAdapter{fakeAdapter: &fakeAdapter{types: servers, steps: stream(
			seen("instance", server, projectA, "active", size("m1.large")))}}

		res, err := newSyncer(t, db, pipeline, cloud, retyping).Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting that it did not finish clean")
		}
		assertRun(t, db, res, statusFailed)
		prefix := "deleting the type rules of " + cloud + ": "
		if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
			t.Errorf("stats errors = %v, want one prefixed %q", res.Stats.Errors, prefix)
		}
		if res.Stats.Created != 1 {
			t.Errorf("stats = %+v, want the create booked", res.Stats)
		}
	})

	t.Run("waits for the batch that placed an event before the run moved its server", func(t *testing.T) {
		const cloud = "os-rules-concurrent"
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: servers, steps: stream(
				seen("instance", server, projectA, "active", size("bm1.gpu")))},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		// The run that stores the first rule and moves the server starts once the
		// batch has placed the power-off and before it folds it.
		retyping.rules, retyping.steps = []reconciliation.TypeRule{gpu}, stream(metal("bm1.gpu"))
		type ran struct {
			res reconciliation.Result
			err error
		}
		finished := make(chan ran, 1)
		ingestCollectedThrough(t, db, pipeline, powerOff(cloud, pollTime.Add(time.Hour)), func(tx pgx.Tx) pgx.Tx {
			return &foldInterceptor{Tx: tx, before: func() {
				go func() {
					res, err := syncer.Sync(t.Context(), cloud, nil)
					finished <- ran{res, err}
				}()
				awaitBlockedOr(t, db, func() bool { return len(finished) > 0 })
			}}
		})

		second := <-finished
		if second.err != nil {
			t.Fatalf("Sync() error = %v, want nil", second.err)
		}
		want := tally(0, 0, 0)
		want.Deferred.Recent = 1
		assertStats(t, second.res.Stats, want)
		if got := rows(t, db, cloud); len(got) != 1 || got[0].resourceType != "instance" || got[0].state != "shutoff" {
			t.Errorf("projection rows = %+v, want the instance alone, in the state of the power-off", got)
		}

		// The next run dates both halves behind the event.
		assertStats(t, mustSyncAt(t, syncer, cloud, &toldTime).Stats, tally(1, 0, 1))
	})

	t.Run("books no correction for a collector event the rules moved", func(t *testing.T) {
		const cloud = "os-rules-no-drift"
		retyping := &retypingAdapter{
			fakeAdapter: &fakeAdapter{types: servers, steps: stream(metal("bm1.gpu"))},
			rules:       []reconciliation.TypeRule{gpu, big},
		}
		syncer := newSyncer(t, db, pipeline, cloud, retyping)
		mustSync(t, syncer, cloud)

		// Nova reports the server as an instance and names no type.
		ingestCollected(t, db, pipeline, collected(cloud, "instance", server, "compute.instance.rebuild.end",
			pollTime.Add(time.Hour), "active", size("bm1.big")))

		retyping.steps = stream(metal("bm1.big"))
		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(0, 0, 0))
		assertRun(t, db, res, statusCompleted)
	})
}

// The series a finished run lands in.
const (
	runsSeries       = "tally_sync_runs_total"
	reconciledSeries = "tally_sync_resources_reconciled_total"
	deferredSeries   = "tally_sync_resources_deferred_total"
	errorsSeries     = "tally_sync_errors_total"
)

// syncSeries is all four of them, which the assertions over a sync that
// counted nothing read at once.
var syncSeries = []string{runsSeries, reconciledSeries, deferredSeries, errorsSeries}

// TestSyncCounts holds the framework to what it reports about a run: one count
// per finished run under the status its row carries, the corrections it
// committed under their action, the reasons it recorded, and nothing at all for
// a sync that never wrote a run row.
func TestSyncCounts(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)

	t.Run("counts a finished run and what it reconciled", func(t *testing.T) {
		const cloud = "os-sync-count-clean"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		doomed := seen(typeShare, "share-doomed", projectB, "available", map[string]any{"size_gb": 20})
		// The fleet is seeded through a syncer that counts nothing, so the
		// registry below sees the one run that follows.
		seedFleet(t, db, pipeline, cloud, share, doomed)

		// One resource the projection does not hold, one whose state drifted, and
		// one the platform no longer lists: a run that moves all three actions.
		fresh := seen(typeShare, "share-2", projectA, "available", map[string]any{"size_gb": 30})
		drifted := seen(typeShare, "share-1", projectA, "in-use", map[string]any{"size_gb": 10})
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(fresh, drifted)}
		syncer, reg := meteredSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		assertStats(t, res.Stats, tally(1, 1, 1))
		assertRun(t, db, res, statusCompleted)
		assertSamples(t, reg, runsSeries, map[string]float64{
			fmt.Sprintf("cloud=%q,status=%q", cloud, statusCompleted): 1,
		})
		// A run that refreshed nothing exports the zero it counted, so every
		// finished run makes all four action series appear.
		assertSamples(t, reg, reconciledSeries, map[string]float64{
			reconciledLabels(cloud, "created"):   float64(res.Stats.Created),
			reconciledLabels(cloud, "updated"):   float64(res.Stats.Updated),
			reconciledLabels(cloud, "refreshed"): 0,
			reconciledLabels(cloud, "deleted"):   float64(res.Stats.Deleted),
		})
		// A clean run reports the zero it recorded rather than leaving the series
		// out, so a rate over it reads no errors instead of no data.
		assertSamples(t, reg, errorsSeries, map[string]float64{
			fmt.Sprintf("cloud=%q", cloud): 0,
		})
		assertSamples(t, reg, deferredSeries, map[string]float64{
			deferredLabels(cloud, "transitional"): 0,
			deferredLabels(cloud, "recent"):       0,
		})
	})

	t.Run("counts what a run deferred by reason", func(t *testing.T) {
		const cloud = "os-sync-count-deferred"
		busy := seen(typeShare, "share-busy", projectA, "creating", nil)
		busy.Transitional = true
		changed := toldTime.Add(-10 * time.Second)
		fresh := seen(typeShare, "share-fresh", projectA, "available", nil)
		fresh.ChangedAt = &changed
		other := seen(typeShare, "share-other", projectB, "available", nil)
		other.ChangedAt = &changed
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(busy, fresh, other)}
		syncer, reg := settlingSyncer(t, db, pipeline, cloud, fake, time.Minute)

		told := toldTime
		res := mustSyncAt(t, syncer, cloud, &told)

		want := tally(0, 0, 0)
		want.Deferred = reconciliation.Deferred{Transitional: 1, Recent: 2}
		assertStats(t, res.Stats, want)
		assertSamples(t, reg, deferredSeries, map[string]float64{
			deferredLabels(cloud, "transitional"): 1,
			deferredLabels(cloud, "recent"):       2,
		})
		// A deferred correction is no correction: the drift series stay at zero.
		assertSamples(t, reg, reconciledSeries, map[string]float64{
			reconciledLabels(cloud, "created"):   0,
			reconciledLabels(cloud, "updated"):   0,
			reconciledLabels(cloud, "refreshed"): 0,
			reconciledLabels(cloud, "deleted"):   0,
		})
	})

	t.Run("counts a refresh apart from an update", func(t *testing.T) {
		const cloud = "os-sync-count-refreshed"
		seedFleet(t, db, pipeline, cloud,
			seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10, "exports": 0}))

		grown := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10, "exports": 2})
		grown.Unannounced = []string{"exports"}
		fake := &fakeAdapter{types: []string{typeShare}, steps: stream(grown)}
		syncer, reg := meteredSyncer(t, db, pipeline, cloud, fake)

		res := mustSync(t, syncer, cloud)

		want := tally(0, 0, 0)
		want.Refreshed = 1
		assertStats(t, res.Stats, want)
		// A refresh is no sign of a lost event, so it stays out of the updated
		// series the drift alert reads.
		assertSamples(t, reg, reconciledSeries, map[string]float64{
			reconciledLabels(cloud, "created"):   0,
			reconciledLabels(cloud, "updated"):   0,
			reconciledLabels(cloud, "refreshed"): 1,
			reconciledLabels(cloud, "deleted"):   0,
		})
	})

	t.Run("counts an application that differs as refreshed unless an event could have carried the rest", func(t *testing.T) {
		held := map[string]any{"vcpus": 1, "flavor": "m1.small", "exports": 0}
		// grown differs from held in the member no event carries, imaged in one
		// held does not name, and resized in one every event carries.
		grown := map[string]any{"vcpus": 1, "flavor": "m1.small", "exports": 2}
		imaged := map[string]any{"vcpus": 1, "flavor": "m1.small", "exports": 0, "image_id": "image-a"}
		resized := map[string]any{"vcpus": 1, "flavor": "m1.large", "exports": 0}
		exports, image := []string{"exports"}, []string{"image_id"}

		refreshed := tally(0, 0, 0)
		refreshed.Refreshed = 1
		updated := tally(0, 1, 0)

		for _, tc := range []struct {
			name        string
			cloud       string
			observed    reconciliation.ObservedResource
			unannounced []string
			introduced  []string
			want        reconciliation.Stats
		}{
			{
				// A volume names neither kind of member, so nothing about its size
				// can make the correction a refresh.
				name:     "alone, with no member named",
				cloud:    "os-sync-count-application-alone",
				observed: seen(typeShare, "share-1", projectA, "available", held),
				want:     refreshed,
			},
			{
				name:        "alone, with no size observed",
				cloud:       "os-sync-count-application-sizeless",
				observed:    seen(typeShare, "share-1", projectA, "available", nil),
				unannounced: exports, introduced: image,
				want: refreshed,
			},
			{
				name:        "beside an unannounced member",
				cloud:       "os-sync-count-application-unannounced",
				observed:    seen(typeShare, "share-1", projectA, "available", grown),
				unannounced: exports,
				want:        refreshed,
			},
			{
				name:       "beside an introduced member the row does not hold",
				cloud:      "os-sync-count-application-introduced",
				observed:   seen(typeShare, "share-1", projectA, "available", imaged),
				introduced: image,
				want:       refreshed,
			},
			{
				name:     "beside a state that differs",
				cloud:    "os-sync-count-application-state",
				observed: seen(typeShare, "share-1", projectA, "in-use", held),
				want:     updated,
			},
			{
				name:     "beside a project that differs",
				cloud:    "os-sync-count-application-project",
				observed: seen(typeShare, "share-1", projectB, "available", held),
				want:     updated,
			},
			{
				name:     "beside a flavor that differs, with no member named",
				cloud:    "os-sync-count-application-flavor",
				observed: seen(typeShare, "share-1", projectA, "available", resized),
				want:     updated,
			},
			{
				name:        "beside a flavor that differs, with members named",
				cloud:       "os-sync-count-application-flavor-named",
				observed:    seen(typeShare, "share-1", projectA, "available", resized),
				unannounced: exports, introduced: image,
				want: updated,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				seedFleet(t, db, pipeline, tc.cloud,
					tagged(seen(typeShare, "share-1", projectA, "available", held), "shop"))

				observed := tagged(tc.observed, "billing")
				observed.Unannounced, observed.Introduced = tc.unannounced, tc.introduced
				fake := &fakeAdapter{types: []string{typeShare}, steps: stream(observed)}
				syncer, reg := meteredSyncer(t, db, pipeline, tc.cloud, fake)

				res := mustSync(t, syncer, tc.cloud)

				assertStats(t, res.Stats, tc.want)
				assertSamples(t, reg, reconciledSeries, map[string]float64{
					reconciledLabels(tc.cloud, "created"):   0,
					reconciledLabels(tc.cloud, "updated"):   float64(tc.want.Updated),
					reconciledLabels(tc.cloud, "refreshed"): float64(tc.want.Refreshed),
					reconciledLabels(tc.cloud, "deleted"):   0,
				})
				// However the run counts it, the correction books the application.
				if row := rowOf(t, db, tc.cloud, typeShare, "share-1"); row.application != "billing" {
					t.Errorf("application = %q, want the observed %q", row.application, "billing")
				}
			})
		}
	})

	t.Run("counts a run that did not finish clean as failed", func(t *testing.T) {
		const cloud = "os-sync-count-failed"
		share := seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 10})
		router := seen(typeRouter, "router-1", projectA, "active", nil)
		seedFleet(t, db, pipeline, cloud, share, router)

		// The shares stay unknown and the routers are enumerated to their end, so
		// the run reconciles what it saw and reports the type it could not list.
		fake := &fakeAdapter{types: []string{typeShare, typeRouter}, steps: []step{
			{err: &reconciliation.EnumerationError{ResourceType: typeShare, Err: errManilaDown}},
			{resource: seen(typeRouter, "router-2", projectB, "active", nil)},
		}}
		syncer, reg := meteredSyncer(t, db, pipeline, cloud, fake)

		res, err := syncer.Sync(t.Context(), cloud, nil)

		if err == nil {
			t.Fatal("Sync() error = nil, want the run reporting the enumeration failure")
		}
		if res.Stats.Created != 1 || res.Stats.Updated != 0 || res.Stats.Deleted != 1 {
			t.Fatalf("stats = %+v, want the create of router-2 and the delete of router-1", res.Stats)
		}
		if res.Stats.ErrorCount == 0 {
			t.Fatalf("stats = %+v, want the enumeration failure recorded", res.Stats)
		}
		// The status the row ends at and the one the counter carries are derived
		// from the same tally, so a failed run is failed in both records.
		assertRun(t, db, res, statusFailed)
		assertSamples(t, reg, runsSeries, map[string]float64{
			fmt.Sprintf("cloud=%q,status=%q", cloud, statusFailed): 1,
		})
		// A run that spoiled part of its work keeps what it did reconcile, and the
		// action it never took is exported as the zero it is.
		assertSamples(t, reg, reconciledSeries, map[string]float64{
			reconciledLabels(cloud, "created"):   float64(res.Stats.Created),
			reconciledLabels(cloud, "updated"):   0,
			reconciledLabels(cloud, "refreshed"): 0,
			reconciledLabels(cloud, "deleted"):   float64(res.Stats.Deleted),
		})
		assertSamples(t, reg, errorsSeries, map[string]float64{
			fmt.Sprintf("cloud=%q", cloud): float64(res.Stats.ErrorCount),
		})
	})

	t.Run("counts nothing for a cloud the configuration does not name", func(t *testing.T) {
		syncer, reg := meteredSyncer(t, db, pipeline, "os-sync-count-configured", &fakeAdapter{})

		_, err := syncer.Sync(t.Context(), "os-sync-count-unconfigured", nil)

		if !errors.Is(err, reconciliation.ErrUnknownCloud) {
			t.Fatalf("Sync() error = %v, want %v", err, reconciliation.ErrUnknownCloud)
		}
		assertNoSyncSamples(t, reg, "a cloud that cannot be synced")
	})

	t.Run("counts nothing for a sync a run is already holding", func(t *testing.T) {
		const cloud = "os-sync-count-lock"
		held := blockingAdapter()
		holder := newSyncer(t, db, pipeline, cloud, held)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := holder.Sync(context.Background(), cloud, nil); err != nil {
				t.Errorf("the holding Sync() error = %v, want nil", err)
			}
		}()
		<-held.entered

		refused, reg := meteredSyncer(t, db, pipeline, cloud, &fakeAdapter{types: []string{typeShare}})
		_, err := refused.Sync(t.Context(), cloud, nil)

		if !errors.Is(err, reconciliation.ErrAlreadyRunning) {
			t.Errorf("Sync() error = %v, want %v", err, reconciliation.ErrAlreadyRunning)
		}
		// The refused sync wrote no run row, and a run counts once, when its row
		// is written: the run it stepped aside for is the only one there is.
		assertNoSyncSamples(t, reg, "a sync that stepped aside")

		close(held.released)
		wg.Wait()
	})
}

// factsMember is the metadata member the listing fakes store their facts
// under, the one the OpenStack adapter names.
const factsMember = "keystone"

// TestSyncRegistersProjects holds a sync to the projects a listing adapter
// reports on a cloud whose entry sets register_projects: they are registered,
// a changed one is updated, an absent one is left alone, and a listing the run
// cannot store writes nothing while the resource corrections of the same run
// stay.
func TestSyncRegistersProjects(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)
	facts := keystoneFacts("d-1", "d-1")

	t.Run("registers the listed projects and leaves them alone on the next run", func(t *testing.T) {
		const cloud = "os-projects-register"
		lister := listing(listed("p-1", "alpha", facts), listed("p-2", "beta", facts))
		syncer := registeringSyncer(db, pipeline, cloud, lister)

		res := mustSync(t, syncer, cloud)

		assertRun(t, db, res, statusCompleted)
		assertStoredProjects(t, db, res, 2, 0)
		stored := projectsOf(t, db, cloud)
		if len(stored) != 2 {
			t.Fatalf("the registry holds %d projects of %s, want 2", len(stored), cloud)
		}
		for i, name := range []string{"alpha", "beta"} {
			if stored[i].Platform != platform || stored[i].Name != (pgtype.Text{String: name, Valid: true}) {
				t.Errorf("project %d = (%s, %+v), want (%s, %s)", i, stored[i].Platform, stored[i].Name,
					platform, name)
			}
			assertMetadata(t, stored[i], `{"keystone": {"domain_id": "d-1", "parent_id": "d-1"}}`)
		}
		want := []string{"internal projects.create", "internal projects.create"}
		if got := projectAudits(t, db, cloud); !slices.Equal(got, want) {
			t.Errorf("the audit rows of %s = %v, want %v", cloud, got, want)
		}

		res = mustSync(t, syncer, cloud)

		assertStoredProjects(t, db, res, 0, 0)
		if got := projectAudits(t, db, cloud); !slices.Equal(got, want) {
			t.Errorf("the audit rows of %s after the second run = %v, want %v", cloud, got, want)
		}
	})

	t.Run("replaces a hand-set name and keeps the other metadata members", func(t *testing.T) {
		const cloud = "os-projects-rename"
		insertProject(t, db, cloud, "p-1", "Customer A", `{"contract": "c-7"}`)
		lister := listing(listed("p-1", "alpha", facts))

		res := mustSync(t, registeringSyncer(db, pipeline, cloud, lister), cloud)

		assertStoredProjects(t, db, res, 0, 1)
		stored := projectOf(t, db, cloud, "p-1")
		if stored.Name != (pgtype.Text{String: "alpha", Valid: true}) {
			t.Errorf("the name = %+v, want alpha", stored.Name)
		}
		assertMetadata(t, stored, `{"contract": "c-7", "keystone": {"domain_id": "d-1", "parent_id": "d-1"}}`)
		if got, want := projectAudits(t, db, cloud), []string{"internal projects.update"}; !slices.Equal(got, want) {
			t.Errorf("the audit rows of %s = %v, want %v", cloud, got, want)
		}
	})

	t.Run("updates a project whose parent alone changed", func(t *testing.T) {
		const cloud = "os-projects-parent"
		lister := listing(listed("p-1", "alpha", facts), listed("p-2", "beta", facts))
		syncer := registeringSyncer(db, pipeline, cloud, lister)
		mustSync(t, syncer, cloud)

		lister.projects = []reconciliation.ObservedProject{
			listed("p-1", "alpha", facts), listed("p-2", "beta", keystoneFacts("d-1", "p-1")),
		}
		res := mustSync(t, syncer, cloud)

		assertStoredProjects(t, db, res, 0, 1)
		assertMetadata(t, projectOf(t, db, cloud, "p-2"),
			`{"keystone": {"domain_id": "d-1", "parent_id": "p-1"}}`)
	})

	t.Run("leaves a project the listing no longer names as it is", func(t *testing.T) {
		const cloud = "os-projects-absent"
		insertProject(t, db, cloud, "p-9", "gone", `{"keystone": {"domain_id": "d-1", "parent_id": null}}`)
		before := projectOf(t, db, cloud, "p-9")

		res := mustSync(t, registeringSyncer(db, pipeline, cloud, listing(listed("p-1", "alpha", facts))), cloud)

		assertStoredProjects(t, db, res, 1, 0)
		if after := projectOf(t, db, cloud, "p-9"); !reflect.DeepEqual(after, before) {
			t.Errorf("the row of p-9 = %+v, want it unchanged at %+v", after, before)
		}
	})

	t.Run("writes nothing for an empty listing", func(t *testing.T) {
		const cloud = "os-projects-empty"

		res := mustSync(t, registeringSyncer(db, pipeline, cloud, listing()), cloud)

		assertRun(t, db, res, statusCompleted)
		assertStoredProjects(t, db, res, 0, 0)
		if stored := projectsOf(t, db, cloud); len(stored) != 0 {
			t.Errorf("the registry holds %d projects of %s, want none", len(stored), cloud)
		}
	})

	t.Run("fails the run on a failed listing and keeps its corrections", func(t *testing.T) {
		const cloud = "os-projects-listing-down"
		lister := listing()
		lister.fakeAdapter = &fakeAdapter{
			types: []string{typeShare},
			steps: stream(seen(typeShare, "share-1", projectA, "available", map[string]any{"size_gb": 1})),
		}
		lister.listErr = errors.New("keystone answered 503")

		res, err := registeringSyncer(db, pipeline, cloud, lister).Sync(t.Context(), cloud, nil)
		if err == nil {
			t.Fatal("Sync() error = nil, want the failed listing")
		}

		assertRun(t, db, res, statusFailed)
		want := "listing the projects of " + cloud + ": keystone answered 503"
		if !slices.Contains(res.Stats.Errors, want) {
			t.Errorf("stats.errors = %q, want it to hold %q", res.Stats.Errors, want)
		}
		assertStoredProjects(t, db, res, 0, 0)
		if res.Stats.Created != 1 || len(rows(t, db, cloud)) != 1 {
			t.Errorf("the run created %d resources and the projection holds %d rows, want 1 and 1",
				res.Stats.Created, len(rows(t, db, cloud)))
		}
	})

	t.Run("refuses a listing it cannot store", func(t *testing.T) {
		tests := []struct {
			name     string
			projects []reconciliation.ObservedProject
			want     string
		}{
			{
				name:     "a project without a name",
				projects: []reconciliation.ObservedProject{listed("p-3", "", facts)},
				want:     `the adapter reported an incomplete project (external id "p-3", name "")`,
			},
			{
				name:     "a project listed twice",
				projects: []reconciliation.ObservedProject{listed("p-1", "alpha", facts), listed("p-1", "alpha", facts)},
				want:     `the adapter reported the project "p-1" twice`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cloud := "os-projects-refused-" + strings.ReplaceAll(tt.name, " ", "-")
				lister := listing(tt.projects...)

				res, err := registeringSyncer(db, pipeline, cloud, lister).Sync(t.Context(), cloud, nil)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("Sync() error = %v, want one naming %q", err, tt.want)
				}

				assertRun(t, db, res, statusFailed)
				if stored := projectsOf(t, db, cloud); len(stored) != 0 {
					t.Errorf("the registry holds %d projects of %s, want none", len(stored), cloud)
				}
			})
		}
	})

	t.Run("rolls the whole listing back on a row it cannot read", func(t *testing.T) {
		const cloud = "os-projects-rollback"
		insertProject(t, db, cloud, "p-2", "beta", `[]`)
		lister := listing(listed("p-1", "alpha", facts), listed("p-2", "beta", facts))

		res, err := registeringSyncer(db, pipeline, cloud, lister).Sync(t.Context(), cloud, nil)
		if err == nil {
			t.Fatal("Sync() error = nil, want the unreadable metadata")
		}

		assertRun(t, db, res, statusFailed)
		prefix := "registering the projects of " + cloud + ": reading the metadata of (" + cloud + ", p-2)"
		if len(res.Stats.Errors) != 1 || !strings.HasPrefix(res.Stats.Errors[0], prefix) {
			t.Errorf("stats.errors = %q, want one starting with %q", res.Stats.Errors, prefix)
		}
		assertStoredProjects(t, db, res, 0, 0)
		if got := projectRowsOf(t, db, cloud, "p-1"); got != 0 {
			t.Errorf("the registry holds %d rows of p-1, want none after the rollback", got)
		}
	})

	t.Run("asks nothing of the lister on a cloud without the switch", func(t *testing.T) {
		const cloud = "os-projects-off"
		lister := listing(listed("p-1", "alpha", facts))

		res := mustSync(t, newSyncer(t, db, pipeline, cloud, lister), cloud)

		assertRun(t, db, res, statusCompleted)
		if lister.lists != 0 {
			t.Errorf("ListProjects() was called %d times, want never", lister.lists)
		}
		assertStoredProjects(t, db, res, 0, 0)
	})
}

// TestRefreshProject drives the refresh of one project at a caller's request,
// which the project-refreshes route runs.
func TestRefreshProject(t *testing.T) {
	db := storetest.NewDB(t)
	pipeline := ingest.New(registry.New(), false, nil, nil)
	facts := keystoneFacts("d-1", "d-1")

	t.Run("refuses a cloud it cannot refresh a project of", func(t *testing.T) {
		const cloud = "os-refresh-off"
		lister := listing(listed("p-1", "alpha", facts))

		_, _, err := registeringSyncer(db, pipeline, cloud, lister).RefreshProject(t.Context(),
			"os-refresh-unknown", "p-1", "test")
		if !errors.Is(err, reconciliation.ErrUnknownCloud) {
			t.Errorf("RefreshProject() of an unknown cloud error = %v, want %v", err, reconciliation.ErrUnknownCloud)
		}

		_, _, err = newSyncer(t, db, pipeline, cloud, lister).RefreshProject(t.Context(), cloud, "p-1", "test")
		if !errors.Is(err, reconciliation.ErrNotRegistering) {
			t.Errorf("RefreshProject() without the switch error = %v, want %v", err, reconciliation.ErrNotRegistering)
		}
	})

	t.Run("passes on a project the cloud does not hold", func(t *testing.T) {
		const cloud = "os-refresh-missing"

		_, _, err := registeringSyncer(db, pipeline, cloud, listing()).RefreshProject(t.Context(), cloud, "p-9", "test")
		if !errors.Is(err, reconciliation.ErrProjectNotFound) {
			t.Errorf("RefreshProject() error = %v, want %v", err, reconciliation.ErrProjectNotFound)
		}
		if got := projectRowsOf(t, db, cloud, "p-9"); got != 0 {
			t.Errorf("the registry holds %d rows of p-9, want none", got)
		}
	})

	t.Run("registers a project and then leaves it unchanged", func(t *testing.T) {
		const (
			cloud = "os-refresh-twice"
			actor = "6f0d3c2a-1b4e-4c5d-8e9f-0a1b2c3d4e5f"
		)
		syncer := registeringSyncer(db, pipeline, cloud, listing(listed("p-4", "delta", facts)))

		for _, want := range []projects.Outcome{projects.OutcomeRegistered, projects.OutcomeUnchanged} {
			outcome, stored, err := syncer.RefreshProject(t.Context(), cloud, "p-4", actor)
			if err != nil {
				t.Fatalf("RefreshProject() error = %v, want nil", err)
			}
			if outcome != want || stored.ExternalID != "p-4" {
				t.Errorf("RefreshProject() = (%s, %s), want (%s, p-4)", outcome, stored.ExternalID, want)
			}
		}
		if got, want := projectAudits(t, db, cloud), []string{actor + " projects.create"}; !slices.Equal(got, want) {
			t.Errorf("the audit rows of %s = %v, want %v", cloud, got, want)
		}
	})

	t.Run("refuses an answer for another project", func(t *testing.T) {
		const cloud = "os-refresh-other"
		lister := listing()
		lister.byID = map[string]reconciliation.ObservedProject{"p-5": listed("p-6", "zeta", facts)}

		_, _, err := registeringSyncer(db, pipeline, cloud, lister).RefreshProject(t.Context(), cloud, "p-5", "test")
		if err == nil || !strings.Contains(err.Error(), "incomplete project") {
			t.Errorf("RefreshProject() error = %v, want one naming an incomplete project", err)
		}
		for _, id := range []string{"p-5", "p-6"} {
			if got := projectRowsOf(t, db, cloud, id); got != 0 {
				t.Errorf("the registry holds %d rows of %s, want none", got, id)
			}
		}
	})
}

// step is one entry of a scripted stream: a resource the platform holds, an
// error it answers with, or a crash in the middle of the listing.
type step struct {
	resource reconciliation.ObservedResource
	err      error
	panics   bool
}

// fakeAdapter is the platform half of these tests. What it yields, in which
// order, and what it says about the types it enumerates is scripted per
// subtest, which is what lets one adapter cover a clean inventory, a partial
// enumeration failure, and a run that never gets going.
type fakeAdapter struct {
	steps    []step
	types    []string
	typesErr error

	// truncates makes the stream stop after its steps once the context ends,
	// without yielding an error, which is what a range-over-func selecting on
	// ctx.Done() does. What it listed is then a partial inventory that says
	// nothing about the rest of the fleet.
	truncates bool

	// since is the window the last listing was given, which is what the
	// incremental-window assertions read.
	since *time.Time

	// at is the instant the last listing was told the run is at.
	at time.Time

	// entered is closed when a blocking stream starts and released is what holds
	// it there, so a test can compete with a run it knows is in flight. Both are
	// nil for a fake that does not block.
	entered  chan struct{}
	released chan struct{}
}

// blockingAdapter is a fake whose stream stops before its first step until the
// test releases it or the context ends.
func blockingAdapter() *fakeAdapter {
	return &fakeAdapter{
		types:    []string{typeShare},
		entered:  make(chan struct{}),
		released: make(chan struct{}),
	}
}

func (a *fakeAdapter) Platform() string { return platform }

func (a *fakeAdapter) ResourceTypes(map[string]any) ([]string, error) {
	if a.typesErr != nil {
		return nil, a.typesErr
	}
	return a.types, nil
}

func (a *fakeAdapter) ListResources(ctx context.Context, _ map[string]any, since *time.Time,
	at time.Time,
) iter.Seq2[reconciliation.ObservedResource, error] {
	a.since = since
	a.at = at
	return func(yield func(reconciliation.ObservedResource, error) bool) {
		if a.released != nil {
			close(a.entered)
			select {
			case <-a.released:
			case <-ctx.Done():
				yield(reconciliation.ObservedResource{}, ctx.Err())
				return
			}
		}
		for _, s := range a.steps {
			if s.panics {
				panic("the adapter crashed while listing")
			}
			if !yield(s.resource, s.err) {
				return
			}
		}
		if a.truncates {
			<-ctx.Done()
		}
	}
}

// namingAdapter is a fake that also lists size names, the way the adapter of a
// platform whose events carry a size member under an id does. What it lists,
// and whether the listing fails, is scripted per subtest.
type namingAdapter struct {
	*fakeAdapter
	names    map[reconciliation.SizeValue]string
	namesErr error
}

func (a *namingAdapter) SizeNames(context.Context, map[string]any,
) (map[reconciliation.SizeValue]string, error) {
	return a.names, a.namesErr
}

// checkingAdapter is a fake that also confirms absences, the way the adapter of
// a platform whose listing can end early does. It records what it is asked and
// refuses the types errs names.
type checkingAdapter struct {
	*fakeAdapter
	errs  map[string]error
	calls []absenceCall
	// meanwhile is what happens while a question is out, and nil for nothing.
	meanwhile func()
}

// absenceCall is one question a run asked of a checkingAdapter.
type absenceCall struct {
	resourceType string
	ids          []string
}

var _ reconciliation.AbsenceChecker = (*checkingAdapter)(nil)

func (a *checkingAdapter) CheckAbsent(_ context.Context, _ map[string]any, resourceType string,
	ids []string,
) error {
	a.calls = append(a.calls, absenceCall{resourceType: resourceType, ids: ids})
	if a.meanwhile != nil {
		a.meanwhile()
	}
	return a.errs[resourceType]
}

// hookFunc is an ingest hook that is a function.
type hookFunc func(context.Context, event.Stored) error

func (f hookFunc) OnEvent(ctx context.Context, e event.Stored) error { return f(ctx, e) }

// quotas is n quotas of projectA, whose ids sort ahead of every other one a
// subtest observes under the type.
func quotas(n int) []reconciliation.ObservedResource {
	observed := make([]reconciliation.ObservedResource, n)
	for i := range observed {
		observed[i] = seen(typeQuota, fmt.Sprintf("quota-%03d", i), projectA, "active", map[string]any{"slots": 4})
	}
	return observed
}

// collected is one event of projectA's resource as a collector reports it.
func collected(cloud, resourceType, resourceID, eventType string, at time.Time, state string,
	size map[string]any,
) event.Event {
	return event.Event{
		EventID: cloud + "-" + resourceID + "-" + eventType, Timestamp: at, EventType: eventType,
		Platform: platform, Cloud: cloud, ResourceType: resourceType, ResourceID: resourceID,
		ProjectID: projectA, Source: event.SourceCollector,
		Payload: event.PayloadEnvelope{State: &state, Size: size},
	}
}

// ingestCollected hands one event to the pipeline the way the ingest route does
// and fails the test unless it was stored.
func ingestCollected(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, e event.Event) {
	t.Helper()

	ingestCollectedThrough(t, db, pipeline, e, func(tx pgx.Tx) pgx.Tx { return tx })
}

// ingestCollectedThrough is ingestCollected with the transaction the pipeline
// works through passed to wrap first.
func ingestCollectedThrough(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, e event.Event,
	wrap func(pgx.Tx) pgx.Tx,
) {
	t.Helper()

	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshaling %s: %v", e.EventID, err)
	}
	var out ingest.Outcome
	if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
		var err error
		out, err = pipeline.Ingest(t.Context(), wrap(tx), []json.RawMessage{raw}, event.SourceCollector, nil)
		return err
	}); err != nil {
		t.Fatalf("Ingest() error = %v, want nil", err)
	}
	if out.Accepted != 1 {
		t.Fatalf("Ingest() = %+v, want %s stored", out, e.EventID)
	}
}

// foldInterceptor is a transaction that calls before once, ahead of the first lock
// a batch takes on a resource: its events are placed and none is folded.
type foldInterceptor struct {
	pgx.Tx
	before func()
}

func (i *foldInterceptor) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if before := i.before; before != nil && strings.Contains(sql, "name: LockResource ") {
		i.before = nil
		before()
	}
	return i.Tx.Exec(ctx, sql, args...)
}

// awaitBlockedOr returns once a session of the database waits for an advisory
// lock or done reports true, and fails the test when neither happens.
func awaitBlockedOr(t *testing.T, db storetest.DB, done func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var blocked bool
		if err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&blocked); err != nil {
			t.Fatalf("reading the locks: %v", err)
		}
		if blocked || done() {
			return
		}
	}
	t.Fatal("the run neither finished nor waited for a lock")
}

// retypingAdapter is a fake that also lists type rules, the way the adapter of a
// platform whose events do not tell two kinds of a resource apart does. What it
// lists, and whether the listing fails, is scripted per subtest.
type retypingAdapter struct {
	*fakeAdapter
	rules    []reconciliation.TypeRule
	rulesErr error
}

func (a *retypingAdapter) TypeRules(context.Context, map[string]any) ([]reconciliation.TypeRule, error) {
	return a.rules, a.rulesErr
}

// listingAdapter is a fake that also lists projects, the way the adapter of a
// cloud whose entry sets register_projects does. What it lists, what it answers
// for one id, and whether either fails is scripted per subtest; a project it
// lists is answered for its id unless byID says otherwise.
type listingAdapter struct {
	*fakeAdapter
	projects []reconciliation.ObservedProject
	listErr  error
	byID     map[string]reconciliation.ObservedProject
	getErr   error

	// lists counts the calls of ListProjects, which is how a run that must not
	// ask for the projects is held to that.
	lists int
}

// listing is a listing fake over an empty inventory that lists projects.
func listing(projects ...reconciliation.ObservedProject) *listingAdapter {
	return &listingAdapter{fakeAdapter: &fakeAdapter{types: []string{typeShare}}, projects: projects}
}

func (a *listingAdapter) ProjectFactsMember() string { return factsMember }

func (a *listingAdapter) ListProjects(context.Context, map[string]any,
) ([]reconciliation.ObservedProject, error) {
	a.lists++
	return slices.Clone(a.projects), a.listErr
}

func (a *listingAdapter) Project(_ context.Context, _ map[string]any, externalID string,
) (reconciliation.ObservedProject, error) {
	if a.getErr != nil {
		return reconciliation.ObservedProject{}, a.getErr
	}
	if project, ok := a.byID[externalID]; ok {
		return project, nil
	}
	for _, project := range a.projects {
		if project.ExternalID == externalID {
			return project, nil
		}
	}
	return reconciliation.ObservedProject{}, fmt.Errorf("no project %s: %w", externalID,
		reconciliation.ErrProjectNotFound)
}

// listed is one project as the identity service reports it.
func listed(externalID, name string, facts map[string]any) reconciliation.ObservedProject {
	return reconciliation.ObservedProject{ExternalID: externalID, Name: name, Facts: facts}
}

// keystoneFacts is what the OpenStack adapter reports about a project beside
// its name.
func keystoneFacts(domainID, parentID string) map[string]any {
	return map[string]any{"domain_id": domainID, "parent_id": parentID}
}

// registeringSyncer builds a Syncer like newSyncer does, over a cloud whose
// entry sets register_projects.
func registeringSyncer(db storetest.DB, pipeline *ingest.Pipeline, cloud string,
	fake reconciliation.Adapter,
) *reconciliation.Syncer {
	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
		Cloud: cloud, Platform: platform, Adapter: adapterName, RegisterProjects: true,
	}}}
	return reconciliation.New(db.Store, pipeline, cfg,
		map[string]reconciliation.Adapter{adapterName: fake},
		func() time.Time { return pollTime }, 0, nil)
}

// assertStoredProjects fails the test unless the stored stats document of the
// run carries these project counts.
func assertStoredProjects(t *testing.T, db storetest.DB, res reconciliation.Result, registered, updated int) {
	t.Helper()

	var raw map[string]any
	if err := json.Unmarshal(runRow(t, db, res.RunID).Stats, &raw); err != nil {
		t.Fatalf("decoding the stored stats: %v", err)
	}
	want := map[string]any{"registered": float64(registered), "updated": float64(updated)}
	if !reflect.DeepEqual(raw["projects"], want) {
		t.Errorf("stored projects = %v, want %v", raw["projects"], want)
	}
}

// insertProject writes a registry row past the registration, which is how a
// test stores a project an operator registered by hand or metadata no path of
// the service would write.
func insertProject(t *testing.T, db storetest.DB, cloud, externalID, name, metadata string) {
	t.Helper()

	if _, err := sqlcgen.New(db.Store.Pool()).InsertProject(t.Context(), sqlcgen.InsertProjectParams{
		Platform: platform, Cloud: cloud, ExternalID: externalID,
		Name: pgtype.Text{String: name, Valid: true}, Metadata: []byte(metadata),
	}); err != nil {
		t.Fatalf("InsertProject(%s, %s) error = %v, want nil", cloud, externalID, err)
	}
}

// projectsOf is every registry row of cloud, ordered by external id.
func projectsOf(t *testing.T, db storetest.DB, cloud string) []sqlcgen.Project {
	t.Helper()

	found, err := sqlcgen.New(db.Store.Pool()).ListProjectsOfCloud(t.Context(), cloud)
	if err != nil {
		t.Fatalf("listing the projects of %s: %v", cloud, err)
	}
	return found
}

// projectOf is the registry row of one project, which the subtest expects to
// exist.
func projectOf(t *testing.T, db storetest.DB, cloud, externalID string) sqlcgen.Project {
	t.Helper()

	row, err := sqlcgen.New(db.Store.Pool()).GetProjectByKey(t.Context(),
		sqlcgen.GetProjectByKeyParams{Cloud: cloud, ExternalID: externalID})
	if err != nil {
		t.Fatalf("reading the project (%s, %s): %v", cloud, externalID, err)
	}
	return row
}

// projectRowsOf counts the registry rows of one pair.
func projectRowsOf(t *testing.T, db storetest.DB, cloud, externalID string) int {
	t.Helper()

	var found int
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT count(*) FROM projects WHERE cloud = $1 AND external_id = $2`, cloud, externalID,
	).Scan(&found); err != nil {
		t.Fatalf("counting the rows of (%s, %s): %v", cloud, externalID, err)
	}
	return found
}

// projectAudits is every audit row written about a registry row of cloud, as
// "<actor> <action>", oldest first.
func projectAudits(t *testing.T, db storetest.DB, cloud string) []string {
	t.Helper()

	found, err := db.Store.Pool().Query(t.Context(),
		`SELECT actor || ' ' || action FROM audit_log
		 WHERE object_type = 'projects'
		   AND object_id IN (SELECT id::text FROM projects WHERE cloud = $1)
		 ORDER BY id`, cloud)
	if err != nil {
		t.Fatalf("reading the audit rows of %s: %v", cloud, err)
	}
	defer found.Close()

	var entries []string
	for found.Next() {
		var entry string
		if err := found.Scan(&entry); err != nil {
			t.Fatalf("scanning an audit row: %v", err)
		}
		entries = append(entries, entry)
	}
	if err := found.Err(); err != nil {
		t.Fatalf("reading the audit rows of %s: %v", cloud, err)
	}
	return entries
}

// assertMetadata fails the test unless the row's metadata is the JSON value
// want spells, whatever order and spacing the database stored it in.
func assertMetadata(t *testing.T, row sqlcgen.Project, want string) {
	t.Helper()

	var got, expected any
	if err := json.Unmarshal(row.Metadata, &got); err != nil {
		t.Fatalf("decoding the stored metadata %s: %v", row.Metadata, err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("decoding the wanted metadata %s: %v", want, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("the stored metadata = %s, want %s", row.Metadata, want)
	}
}

// seen is a live resource as the platform reports it.
func seen(resourceType, id, project, state string, size map[string]any) reconciliation.ObservedResource {
	return reconciliation.ObservedResource{
		ResourceType: resourceType,
		ResourceID:   id,
		ProjectID:    project,
		State:        state,
		Size:         size,
	}
}

// observation is resource with the size members no event carries named, and
// reported in transition where transitional says so.
func observation(resource reconciliation.ObservedResource, unannounced []string,
	transitional bool,
) reconciliation.ObservedResource {
	resource.Unannounced = unannounced
	resource.Transitional = transitional
	return resource
}

// tagged is resource observed with application under the configured key. The
// empty string is a resource observed without the tag, which is not the same as
// one whose application was not observed at all.
func tagged(resource reconciliation.ObservedResource, application string) reconciliation.ObservedResource {
	resource.Application = &application
	return resource
}

// vanished is a resource the platform reports as deleted at ts. It carries the
// key and the instant only, which is all an adapter knows about a resource that
// is gone.
func vanished(resourceType, id string, ts time.Time) reconciliation.ObservedResource {
	return reconciliation.ObservedResource{ResourceType: resourceType, ResourceID: id, DeletedAt: &ts}
}

// stream turns resources into the steps a listing that goes well yields.
func stream(resources ...reconciliation.ObservedResource) []step {
	steps := make([]step, len(resources))
	for i, resource := range resources {
		steps[i] = step{resource: resource}
	}
	return steps
}

// newSyncer builds a Syncer serving one cloud through fake, on a clock that
// always answers pollTime so that a correction dated at the poll is one a test
// can name.
func newSyncer(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, cloud string,
	fake reconciliation.Adapter,
) *reconciliation.Syncer {
	t.Helper()

	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
		Cloud: cloud, Platform: platform, Adapter: adapterName,
	}}}
	return reconciliation.New(db.Store, pipeline, cfg,
		map[string]reconciliation.Adapter{adapterName: fake},
		func() time.Time { return pollTime }, 0, nil)
}

// meteredSyncer builds a Syncer like newSyncer does, recording into a registry
// of its own so that what one subtest counts stays out of every other.
func meteredSyncer(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, cloud string,
	fake *fakeAdapter,
) (*reconciliation.Syncer, *prometheus.Registry) {
	t.Helper()

	return settlingSyncer(t, db, pipeline, cloud, fake, 0)
}

// settlingSyncer builds a metered Syncer that leaves a change inside the settle
// window before a run to the collector.
func settlingSyncer(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, cloud string,
	fake reconciliation.Adapter, settle time.Duration,
) (*reconciliation.Syncer, *prometheus.Registry) {
	t.Helper()

	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{{
		Cloud: cloud, Platform: platform, Adapter: adapterName,
	}}}
	reg := prometheus.NewRegistry()
	return reconciliation.New(db.Store, pipeline, cfg,
		map[string]reconciliation.Adapter{adapterName: fake},
		func() time.Time { return pollTime }, settle, metrics.New(reg)), reg
}

// seedFleet puts resources into the projection by running one sync over them,
// which is the shortest route to a projection the next run can drift from. It
// hands back the fake and the syncer so that the subtest scripts what the
// platform holds next.
func seedFleet(t *testing.T, db storetest.DB, pipeline *ingest.Pipeline, cloud string,
	resources ...reconciliation.ObservedResource,
) (*fakeAdapter, *reconciliation.Syncer) {
	t.Helper()

	types := map[string]bool{}
	for _, resource := range resources {
		types[resource.ResourceType] = true
	}
	fake := &fakeAdapter{types: slices.Sorted(maps.Keys(types)), steps: stream(resources...)}
	syncer := newSyncer(t, db, pipeline, cloud, fake)
	if res := mustSync(t, syncer, cloud); res.Stats.Created != len(resources) {
		t.Fatalf("seeding %s created %d resources, want %d", cloud, res.Stats.Created, len(resources))
	}
	return fake, syncer
}

// mustSync runs one sync on the injected clock and fails the test unless it
// finished clean.
func mustSync(t *testing.T, syncer *reconciliation.Syncer, cloud string) reconciliation.Result {
	t.Helper()

	return mustSyncAt(t, syncer, cloud, nil)
}

// mustSyncAt runs one sync told which instant it is at and fails the test
// unless it finished clean.
func mustSyncAt(t *testing.T, syncer *reconciliation.Syncer, cloud string,
	at *time.Time,
) reconciliation.Result {
	t.Helper()

	res, err := syncer.Sync(t.Context(), cloud, at)
	if err != nil {
		t.Fatalf("Sync() error = %v, want nil", err)
	}
	return res
}

// tally is the stats of a run that recorded no error.
func tally(created, updated, deleted int) reconciliation.Stats {
	return reconciliation.Stats{
		Created: created, Updated: updated, Deleted: deleted, Errors: []string{},
	}
}

// assertStats fails the test unless the run did exactly what want describes.
func assertStats(t *testing.T, got, want reconciliation.Stats) {
	t.Helper()

	if !reflect.DeepEqual(got, want) {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
}

// assertRun fails the test unless the stored run row ended at status carrying
// the stats the caller was handed. The two are one record: what an operator
// reads in sync_runs is what the caller of the sync was told.
func assertRun(t *testing.T, db storetest.DB, res reconciliation.Result, status string) {
	t.Helper()

	row := runRow(t, db, res.RunID)
	if row.Status != status {
		t.Errorf("run status = %q, want %q", row.Status, status)
	}
	if !row.CompletedAt.Valid {
		t.Error("completed at = NULL, want the instant the run ended")
	}

	var stored reconciliation.Stats
	if err := json.Unmarshal(row.Stats, &stored); err != nil {
		t.Fatalf("decoding the stored stats: %v", err)
	}
	if !reflect.DeepEqual(stored, res.Stats) {
		t.Errorf("stored stats = %+v, want the ones the caller got, %+v", stored, res.Stats)
	}

	// The stored document says "errors": [] rather than null, so that every run
	// reads the same way whatever it did.
	var raw map[string]any
	if err := json.Unmarshal(row.Stats, &raw); err != nil {
		t.Fatalf("decoding the stored stats: %v", err)
	}
	if errs, ok := raw["errors"].([]any); !ok || len(errs) != len(res.Stats.Errors) {
		t.Errorf("stored errors = %v, want the %d the run recorded, as a list",
			raw["errors"], len(res.Stats.Errors))
	}
}

// assertStoredDeferred fails the test unless the stored stats document of the
// run carries the deferred counts under the keys an operator reads them by.
func assertStoredDeferred(t *testing.T, db storetest.DB, res reconciliation.Result,
	transitional, recent int,
) {
	t.Helper()

	var raw map[string]any
	if err := json.Unmarshal(runRow(t, db, res.RunID).Stats, &raw); err != nil {
		t.Fatalf("decoding the stored stats: %v", err)
	}
	want := map[string]any{"transitional": float64(transitional), "recent": float64(recent)}
	if !reflect.DeepEqual(raw["deferred"], want) {
		t.Errorf("stored deferred = %v, want %v", raw["deferred"], want)
	}
}

// assertStoredCount fails the test unless the stored stats document of the run
// carries want under key, the name an operator reads the count by.
func assertStoredCount(t *testing.T, db storetest.DB, res reconciliation.Result, key string, want int) {
	t.Helper()

	var raw map[string]any
	if err := json.Unmarshal(runRow(t, db, res.RunID).Stats, &raw); err != nil {
		t.Fatalf("decoding the stored stats: %v", err)
	}
	if got, ok := raw[key]; !ok || got != float64(want) {
		t.Errorf("stored %s = %v, want %d", key, got, want)
	}
}

// reconciledLabels is the label set tally_sync_resources_reconciled_total
// carries for one action of cloud, as the exposition format spells it.
func reconciledLabels(cloud, action string) string {
	return fmt.Sprintf("action=%q,cloud=%q", action, cloud)
}

// deferredLabels is the label set tally_sync_resources_deferred_total carries
// for one reason of cloud, as the exposition format spells it.
func deferredLabels(cloud, reason string) string {
	return fmt.Sprintf("cloud=%q,reason=%q", cloud, reason)
}

// assertSamples fails the test unless the registry exports exactly want for the
// named metric. Comparing the whole map also states which series the run left
// alone.
func assertSamples(t *testing.T, reg *prometheus.Registry, name string, want map[string]float64) {
	t.Helper()

	if got := samples(t, reg, name); !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// samples is every sample the registry exports for the named metric, keyed by
// the label set it carries, as the exposition format spells it.
func samples(t *testing.T, reg *prometheus.Registry, name string) map[string]float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}

	found := map[string]float64{}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make([]string, 0, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", label.GetName(), label.GetValue()))
			}
			found[strings.Join(labels, ",")] = metric.GetCounter().GetValue()
		}
	}
	return found
}

// assertNoSyncSamples fails the test unless the registry exports no sync series
// at all. subject names what left them empty.
func assertNoSyncSamples(t *testing.T, reg *prometheus.Registry, subject string) {
	t.Helper()

	count, err := testutil.GatherAndCount(reg, syncSeries...)
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}
	if count != 0 {
		t.Errorf("the registry exports %d sync series, want none for %s", count, subject)
	}
}

// runRow reads the sync_runs row of a run back.
func runRow(t *testing.T, db storetest.DB, runID string) sqlcgen.SyncRun {
	t.Helper()

	id, err := uuid.Parse(runID)
	if err != nil {
		t.Fatalf("parsing the run id %q: %v", runID, err)
	}
	row, err := sqlcgen.New(db.Store.Pool()).GetSyncRun(t.Context(), id)
	if err != nil {
		t.Fatalf("reading sync run %s: %v", runID, err)
	}
	return row
}

// runsOf is how many sync_runs rows cloud has, which is what a refused sync is
// measured against.
func runsOf(t *testing.T, db storetest.DB, cloud string) int {
	t.Helper()

	var found int
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT count(*) FROM sync_runs WHERE cloud = $1`, cloud).Scan(&found); err != nil {
		t.Fatalf("counting the sync runs of %s: %v", cloud, err)
	}
	return found
}

// correction is a stored synthetic event as the assertions compare it. The
// instant is kept as text so that a whole batch compares in one DeepEqual. The
// application is quoted, so `""` is a resource without the tag and an empty
// field is an event that does not name the application.
type correction struct {
	eventType    string
	resourceType string
	resourceID   string
	projectID    string
	at           string
	state        string
	size         map[string]any
	application  string
}

// corrections is every synthetic event stored for cloud, ordered by the
// resource it belongs to and the instant it carries.
func corrections(t *testing.T, db storetest.DB, cloud string) []correction {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT event_type, resource_type, resource_id, project_id, timestamp, payload
		 FROM events
		 WHERE cloud = $1 AND source = 'reconciliation'
		 ORDER BY resource_type, resource_id, timestamp, event_type`, cloud)
	if err != nil {
		t.Fatalf("reading the corrections of %s: %v", cloud, err)
	}
	defer rows.Close()

	var found []correction
	for rows.Next() {
		var (
			got     correction
			ts      time.Time
			payload []byte
		)
		if err := rows.Scan(&got.eventType, &got.resourceType, &got.resourceID,
			&got.projectID, &ts, &payload); err != nil {
			t.Fatalf("scanning a correction: %v", err)
		}

		var envelope event.PayloadEnvelope
		if err := json.Unmarshal(payload, &envelope); err != nil {
			t.Fatalf("decoding the payload of a correction: %v", err)
		}
		if envelope.State != nil {
			got.state = *envelope.State
		}
		if envelope.Application != nil {
			got.application = strconv.Quote(*envelope.Application)
		}
		got.at, got.size = rfc(ts), envelope.Size
		found = append(found, got)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the corrections of %s: %v", cloud, err)
	}
	return found
}

// assertCorrections fails the test unless cloud holds exactly want.
func assertCorrections(t *testing.T, db storetest.DB, cloud string, want []correction) {
	t.Helper()

	if got := corrections(t, db, cloud); !reflect.DeepEqual(got, want) {
		t.Errorf("stored corrections = %+v, want %+v", got, want)
	}
}

// assertCorrection fails the test unless exactly one correction of eventType is
// stored for cloud, and it is want. It is what a subtest that seeded its fleet
// through an earlier run asserts with: the creates of the seeding run are
// stored as well, and only the event type under test is the subject.
func assertCorrection(t *testing.T, db storetest.DB, cloud, eventType string, want correction) {
	t.Helper()

	var found []correction
	for _, got := range corrections(t, db, cloud) {
		if got.eventType == eventType {
			found = append(found, got)
		}
	}
	if len(found) != 1 {
		t.Fatalf("stored %s corrections = %+v, want exactly one", eventType, found)
	}
	if !reflect.DeepEqual(found[0], want) {
		t.Errorf("stored correction = %+v, want %+v", found[0], want)
	}
}

// storedEventIDs is the id of every synthetic event stored for cloud, sorted.
func storedEventIDs(t *testing.T, db storetest.DB, cloud string) []string {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT event_id FROM events WHERE cloud = $1 AND source = 'reconciliation'
		 ORDER BY event_id`, cloud)
	if err != nil {
		t.Fatalf("reading the event ids of %s: %v", cloud, err)
	}
	defer rows.Close()

	var found []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scanning an event id: %v", err)
		}
		found = append(found, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the event ids of %s: %v", cloud, err)
	}
	return found
}

// storedItems is every synthetic event of cloud rendered as the batch items a
// caller re-submitting the run would send.
func storedItems(t *testing.T, db storetest.DB, cloud string) []json.RawMessage {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT event_id, timestamp, event_type, platform, cloud, resource_type, resource_id,
		        project_id, payload
		 FROM events
		 WHERE cloud = $1 AND source = 'reconciliation'
		 ORDER BY event_id`, cloud)
	if err != nil {
		t.Fatalf("reading the corrections of %s: %v", cloud, err)
	}
	defer rows.Close()

	var found []json.RawMessage
	for rows.Next() {
		var (
			e       event.Event
			payload []byte
		)
		if err := rows.Scan(&e.EventID, &e.Timestamp, &e.EventType, &e.Platform, &e.Cloud,
			&e.ResourceType, &e.ResourceID, &e.ProjectID, &payload); err != nil {
			t.Fatalf("scanning a correction: %v", err)
		}
		if err := json.Unmarshal(payload, &e.Payload); err != nil {
			t.Fatalf("decoding the payload of correction %s: %v", e.EventID, err)
		}
		e.Source = event.SourceReconciliation

		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshaling correction %s: %v", e.EventID, err)
		}
		found = append(found, raw)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the corrections of %s: %v", cloud, err)
	}
	return found
}

// projectionRow is a current_resources row as the assertions compare it. The
// instants are kept as text, empty for a column holding NULL, so that a whole
// snapshot compares in one DeepEqual.
type projectionRow struct {
	resourceType string
	resourceID   string
	projectID    string
	state        string
	size         map[string]any
	application  string
	createdAt    string
	deletedAt    string
}

// rows is the projection of cloud, ordered by resource.
func rows(t *testing.T, db storetest.DB, cloud string) []projectionRow {
	t.Helper()

	found, err := db.Store.Pool().Query(t.Context(),
		`SELECT resource_type, resource_id, project_id, state, size, application, created_at, deleted_at
		 FROM current_resources
		 WHERE cloud = $1
		 ORDER BY resource_type, resource_id`, cloud)
	if err != nil {
		t.Fatalf("reading the projection rows of %s: %v", cloud, err)
	}
	defer found.Close()

	var snapshot []projectionRow
	for found.Next() {
		var (
			row                  projectionRow
			size                 []byte
			createdAt, deletedAt pgtype.Timestamptz
		)
		if err := found.Scan(&row.resourceType, &row.resourceID, &row.projectID, &row.state,
			&size, &row.application, &createdAt, &deletedAt); err != nil {
			t.Fatalf("scanning a projection row: %v", err)
		}
		if err := json.Unmarshal(size, &row.size); err != nil {
			t.Fatalf("decoding the size of %s: %v", row.resourceID, err)
		}
		if createdAt.Valid {
			row.createdAt = rfc(createdAt.Time)
		}
		if deletedAt.Valid {
			row.deletedAt = rfc(deletedAt.Time)
		}
		snapshot = append(snapshot, row)
	}
	if err := found.Err(); err != nil {
		t.Fatalf("reading the projection rows of %s: %v", cloud, err)
	}
	return snapshot
}

// assertRows fails the test unless the projection of cloud is exactly want.
func assertRows(t *testing.T, db storetest.DB, cloud string, want []projectionRow) {
	t.Helper()

	if got := rows(t, db, cloud); !reflect.DeepEqual(got, want) {
		t.Errorf("projection rows = %+v, want %+v", got, want)
	}
}

// rowOf is the projection row of one resource. A subtest asking for a row it
// expects to exist gets a failure rather than a zero value when it does not.
func rowOf(t *testing.T, db storetest.DB, cloud, resourceType, resourceID string) projectionRow {
	t.Helper()

	for _, row := range rows(t, db, cloud) {
		if row.resourceType == resourceType && row.resourceID == resourceID {
			return row
		}
	}
	t.Fatalf("no projection row for %s %s in %s, want one", resourceType, resourceID, cloud)
	return projectionRow{}
}

// sizeName is a size_names row as the assertions compare it.
type sizeName struct {
	resourceType string
	member       string
	value        string
	name         string
}

// storeSizeName stores one row of cloud the way a sync stores it, which is how a
// subtest gives a cloud names no run of its own listed.
func storeSizeName(t *testing.T, db storetest.DB, cloud string, row sizeName) {
	t.Helper()

	if err := sqlcgen.New(db.Store.Pool()).InsertSizeName(t.Context(), sqlcgen.InsertSizeNameParams{
		Cloud: cloud, ResourceType: row.resourceType, Member: row.member, Value: row.value, Name: row.name,
	}); err != nil {
		t.Fatalf("storing the size name of %s on %s: %v", row.value, cloud, err)
	}
}

// assertSizeNames fails the test unless cloud holds exactly the rows of want,
// which lists them in the order of their key.
func assertSizeNames(t *testing.T, db storetest.DB, cloud string, want []sizeName) {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT resource_type, member, value, name FROM size_names
		 WHERE cloud = $1
		 ORDER BY resource_type, member, value`, cloud)
	if err != nil {
		t.Fatalf("reading the size names of %s: %v", cloud, err)
	}
	defer rows.Close()

	var got []sizeName
	for rows.Next() {
		var row sizeName
		if err := rows.Scan(&row.resourceType, &row.member, &row.value, &row.name); err != nil {
			t.Fatalf("scanning a size name: %v", err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the size names of %s: %v", cloud, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("size names of %s = %+v, want %+v", cloud, got, want)
	}
}

// storeTypeRule stores one rule of cloud the way a sync stores it, which is how a
// subtest gives a cloud a rule no run of its own listed.
func storeTypeRule(t *testing.T, db storetest.DB, cloud string, rule reconciliation.TypeRule) {
	t.Helper()

	if err := sqlcgen.New(db.Store.Pool()).InsertTypeRule(t.Context(), sqlcgen.InsertTypeRuleParams{
		Cloud: cloud, ResourceType: rule.ResourceType, Member: rule.Member, Value: rule.Value, Becomes: rule.Becomes,
	}); err != nil {
		t.Fatalf("storing the type rule for %s on %s: %v", rule.Value, cloud, err)
	}
}

// assertTypeRules fails the test unless cloud holds exactly the rules of want,
// which lists them in the order of their key.
func assertTypeRules(t *testing.T, db storetest.DB, cloud string, want []reconciliation.TypeRule) {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT resource_type, member, value, becomes FROM type_rules
		 WHERE cloud = $1
		 ORDER BY resource_type, member, value`, cloud)
	if err != nil {
		t.Fatalf("reading the type rules of %s: %v", cloud, err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reconciliation.TypeRule])
	if err != nil {
		t.Fatalf("reading the type rules of %s: %v", cloud, err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("type rules of %s = %+v, want %+v", cloud, got, want)
	}
}

// registerSizeSchema registers raw as the size schema of (platform,
// resourceType), which is what makes the strict pipeline measure a reported
// size against it.
func registerSizeSchema(t *testing.T, db storetest.DB, resourceType, raw string) {
	t.Helper()

	if _, err := sqlcgen.New(db.Store.Pool()).UpsertResourceType(t.Context(),
		sqlcgen.UpsertResourceTypeParams{
			Platform: platform, ResourceType: resourceType, SizeSchema: []byte(raw),
		}); err != nil {
		t.Fatalf("registering the size schema of %s: %v", resourceType, err)
	}
}

// rfc renders an instant the way the assertions compare instants.
func rfc(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339Nano)
}
