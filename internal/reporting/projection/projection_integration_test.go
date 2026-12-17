package projection_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/reporting/metrics"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// The fixtures all report one platform and two clouds, which is what lets a
// filtered rebuild be told apart from a full one.
const (
	platform   = "openstack"
	cloud      = "os-projection"
	otherCloud = "os-projection-second"
	projectA   = "project-a"
	projectB   = "project-b"
)

// The instants the fixtures use. They are whole seconds, so what Postgres stores
// compares equal to what the test passed in.
var (
	createTime = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	resizeTime = createTime.Add(time.Hour)
	deleteTime = createTime.Add(2 * time.Hour)
)

// projectionRow is a current_resources row as the assertions read it back
// through the pool, which is the way an operator would read it.
type projectionRow struct {
	platform      string
	projectID     string
	state         string
	size          map[string]any
	createdAt     pgtype.Timestamptz
	deletedAt     pgtype.Timestamptz
	lastEventType string
	lastEventAt   pgtype.Timestamptz
	lastPayload   map[string]any
	firstEventAt  pgtype.Timestamptz
	application   string
}

// want is the row a step is expected to leave behind. A nil createdAt or
// deletedAt is the NULL column; firstEventAt has none, because a row is written
// only where there is a history to derive it from. An empty application is the
// row of a resource whose events name none, which reads untagged.
type want struct {
	state         string
	size          map[string]any
	projectID     string
	createdAt     *time.Time
	deletedAt     *time.Time
	lastEventType string
	lastEventAt   time.Time
	firstEventAt  time.Time
	application   string
}

func TestApply(t *testing.T) {
	db := storetest.NewDB(t)

	t.Run("folds an in-order create, resize, and delete", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-in-order"}

		ingest(t, db, key, resourceEvent(key, "vol-in-order-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		assertRow(t, db, key, want{
			state:         "available",
			size:          sizeGB(10),
			projectID:     projectA,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			lastEventType: "volume.create",
			lastEventAt:   createTime,
		})

		// The row also keeps the payload the event carried, which is what the
		// lifecycle endpoint reports as the last thing the platform said.
		row, _ := readRow(t, db, key)
		if state, _ := row.lastPayload["state"].(string); state != "available" {
			t.Errorf("last payload = %v, want it to carry the state of the create", row.lastPayload)
		}

		// The resize hands the volume to another project, which the row follows:
		// the top-level project id of an event is always authoritative.
		resize := resourceEvent(key, "vol-in-order-resize", "volume.resize",
			resizeTime, payloadOf("available", sizeGB(20)))
		resize.ProjectID = projectB
		ingest(t, db, key, resize)
		assertRow(t, db, key, want{
			state:         "available",
			size:          sizeGB(20),
			projectID:     projectB,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			lastEventType: "volume.resize",
			lastEventAt:   resizeTime,
		})

		// A delete carries no payload at all: the core sets the state itself.
		remove := resourceEvent(key, "vol-in-order-delete", "volume.delete",
			deleteTime, event.PayloadEnvelope{})
		remove.ProjectID = projectB
		ingest(t, db, key, remove)
		assertRow(t, db, key, want{
			state:         "deleted",
			size:          sizeGB(20),
			projectID:     projectB,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			deletedAt:     &deleteTime,
			lastEventType: "volume.delete",
			lastEventAt:   deleteTime,
		})
	})

	t.Run("keeps the row of a deleted resource", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-deleted"}

		ingest(t, db, key, resourceEvent(key, "vol-deleted-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		ingest(t, db, key, resourceEvent(key, "vol-deleted-delete", "volume.delete",
			deleteTime, event.PayloadEnvelope{}))

		row, ok := readRow(t, db, key)
		if !ok {
			t.Fatal("the deleted resource lost its projection row, want it kept")
		}
		if row.state != "deleted" {
			t.Errorf("state = %q, want %q", row.state, "deleted")
		}
		if !row.deletedAt.Valid || !row.deletedAt.Time.Equal(deleteTime) {
			t.Errorf("deleted at = %#v, want %s", row.deletedAt, deleteTime)
		}
		// The size the resource had when it went away stays readable, because
		// metering bills the interval that ends at the delete.
		if !reflect.DeepEqual(row.size, sizeGB(10)) {
			t.Errorf("size = %v, want the size the resource was deleted with, %v", row.size, sizeGB(10))
		}
	})

	t.Run("replays when an event arrives after the delete it precedes", func(t *testing.T) {
		late := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-late"}
		reference := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-reference"}

		ingest(t, db, late, resourceEvent(late, "vol-late-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		ingest(t, db, late, resourceEvent(late, "vol-late-delete", "volume.delete",
			deleteTime, event.PayloadEnvelope{}))
		// The resize belongs between the two events already folded, so Apply cannot
		// fold it on top and has to rebuild the row from the history.
		ingest(t, db, late, resourceEvent(late, "vol-late-resize", "volume.resize",
			resizeTime, payloadOf("available", sizeGB(20))))

		assertRow(t, db, late, want{
			state:         "deleted",
			size:          sizeGB(20),
			projectID:     projectA,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			deletedAt:     &deleteTime,
			lastEventType: "volume.delete",
			lastEventAt:   deleteTime,
		})

		ingest(t, db, reference, resourceEvent(reference, "vol-reference-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		ingest(t, db, reference, resourceEvent(reference, "vol-reference-resize", "volume.resize",
			resizeTime, payloadOf("available", sizeGB(20))))
		ingest(t, db, reference, resourceEvent(reference, "vol-reference-delete", "volume.delete",
			deleteTime, event.PayloadEnvelope{}))

		rows := snapshots(t, db)
		if rows[late] != rows[reference] {
			t.Errorf("row of the late arrival = %s, want the row of in-order ingestion, %s",
				rows[late], rows[reference])
		}
	})

	t.Run("counts the replay a late event causes and nothing else", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-late-counted"}

		meteredIngest(t, db, key, resourceEvent(key, "vol-late-counted-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))), m)
		meteredIngest(t, db, key, resourceEvent(key, "vol-late-counted-delete", "volume.delete",
			deleteTime, event.PayloadEnvelope{}), m)
		// Both events arrived in order, so both folds took the incremental path
		// and the counter has no sample at all.
		assertReplays(t, reg, map[string]float64{})

		meteredIngest(t, db, key, resourceEvent(key, "vol-late-counted-resize", "volume.resize",
			resizeTime, payloadOf("available", sizeGB(20))), m)
		assertReplays(t, reg, map[string]float64{cloud: 1})
	})

	t.Run("follows the application and keeps the state's start", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-application"}

		for i, step := range []struct {
			eventType string
			payload   event.PayloadEnvelope
			want      string
		}{
			{"volume.create", payloadNaming("billing", payloadOf("available", sizeGB(10))), "billing"},
			// The application is the one member the update carries, so the row
			// takes it from an event that reports no size.
			{"sync.update", payloadNaming("shop", event.PayloadEnvelope{}), "shop"},
			{"volume.update", payloadOf("available", nil), "shop"},
			{"sync.update", payloadNaming("", event.PayloadEnvelope{}), "untagged"},
		} {
			at := createTime.Add(time.Duration(i) * time.Minute)
			meteredIngest(t, db, key, resourceEvent(key, fmt.Sprintf("vol-application-%d", i),
				step.eventType, at, step.payload), m)

			assertRow(t, db, key, want{
				state:         "available",
				size:          sizeGB(10),
				projectID:     projectA,
				createdAt:     &createTime,
				firstEventAt:  createTime,
				lastEventType: step.eventType,
				lastEventAt:   at,
				application:   step.want,
			})
			// The volume has been available since its create, whoever it is
			// reported under.
			assertTime(t, "state_since", stateSince(t, db, key), &createTime)
		}
		// Every event arrived in order, so it is the incremental fold that wrote
		// each of these rows.
		assertReplays(t, reg, map[string]float64{})
	})

	t.Run("ignores the application a delete names", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-delete-names"}

		meteredIngest(t, db, key, resourceEvent(key, "vol-delete-names-create", "volume.create",
			createTime, payloadNaming("billing", payloadOf("available", sizeGB(10)))), m)
		meteredIngest(t, db, key, resourceEvent(key, "vol-delete-names-delete", "volume.delete",
			deleteTime, payloadNaming("shop", event.PayloadEnvelope{})), m)

		// The usage up to the delete is billed under the application of the
		// create, so the row of the deleted volume keeps that name.
		assertRow(t, db, key, want{
			state:         "deleted",
			size:          sizeGB(10),
			projectID:     projectA,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			deletedAt:     &deleteTime,
			lastEventType: "volume.delete",
			lastEventAt:   deleteTime,
			application:   "billing",
		})
		assertReplays(t, reg, map[string]float64{})
	})

	t.Run("replays when an application arrives after an event it precedes", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-late-application"}

		meteredIngest(t, db, key, resourceEvent(key, "vol-late-application-create", "volume.create",
			createTime, payloadNaming("billing", payloadOf("available", sizeGB(10)))), m)
		meteredIngest(t, db, key, resourceEvent(key, "vol-late-application-resize", "volume.resize",
			deleteTime, payloadOf("available", sizeGB(20))), m)
		// The resize names no application, so the name this event brings is the
		// newest one although the event is not.
		meteredIngest(t, db, key, resourceEvent(key, "vol-late-application-sync", "sync.update",
			resizeTime, payloadNaming("shop", event.PayloadEnvelope{})), m)

		assertRow(t, db, key, want{
			state:         "available",
			size:          sizeGB(20),
			projectID:     projectA,
			createdAt:     &createTime,
			firstEventAt:  createTime,
			lastEventType: "volume.resize",
			lastEventAt:   deleteTime,
			application:   "shop",
		})
		assertTime(t, "state_since", stateSince(t, db, key), &createTime)
		assertReplays(t, reg, map[string]float64{cloud: 1})
	})

	t.Run("lets the batch applied last win a timestamp tie", func(t *testing.T) {
		for _, order := range [][2]string{{"paused", "active"}, {"active", "paused"}} {
			first, second := order[0], order[1]

			t.Run(first+" then "+second, func(t *testing.T) {
				key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-tie-" + first}

				ingest(t, db, key, resourceEvent(key, key.ResourceID+"-create", "volume.create",
					createTime, payloadOf("available", sizeGB(10))))
				// Both updates report the same instant, so only the received_at the
				// database assigns tells them apart.
				ingest(t, db, key, resourceEvent(key, key.ResourceID+"-first", "volume.update",
					resizeTime, payloadOf(first, nil)))
				ingest(t, db, key, resourceEvent(key, key.ResourceID+"-second", "volume.update",
					resizeTime, payloadOf(second, nil)))

				assertRow(t, db, key, want{
					state:         second,
					size:          sizeGB(10),
					projectID:     projectA,
					createdAt:     &createTime,
					firstEventAt:  createTime,
					lastEventType: "volume.update",
					lastEventAt:   resizeTime,
				})
			})
		}
	})
}

func TestReplay(t *testing.T) {
	db := storetest.NewDB(t)

	t.Run("projects a history that never saw the create", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-without-create"}

		record(t, db, resourceEvent(key, "vol-without-create-first", "volume.update",
			createTime, payloadOf("available", sizeGB(10))))
		record(t, db, resourceEvent(key, "vol-without-create-second", "volume.update",
			resizeTime, payloadOf("paused", nil)))

		replay(t, db, key)

		row, ok := readRow(t, db, key)
		if !ok {
			t.Fatal("no projection row, want one for the history without a create")
		}
		// When the create was missed, the resource's start is unknown rather than
		// the first event's timestamp.
		if row.createdAt.Valid {
			t.Errorf("created at = %s, want NULL", row.createdAt.Time)
		}
		// The first event is known either way, which is what places such a
		// resource in time at all.
		if !row.firstEventAt.Valid || !row.firstEventAt.Time.Equal(createTime) {
			t.Errorf("first event at = %v, want %s, the timestamp of the update the history opens with",
				row.firstEventAt, createTime)
		}
		if row.state != "paused" {
			t.Errorf("state = %q, want %q", row.state, "paused")
		}
		if !reflect.DeepEqual(row.size, sizeGB(10)) {
			t.Errorf("size = %v, want the size carried forward, %v", row.size, sizeGB(10))
		}
	})

	t.Run("writes no row for a key without history", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-without-history"}

		meteredReplay(t, db, key, metrics.New(reg))

		if _, ok := readRow(t, db, key); ok {
			t.Error("Replay() wrote a projection row, want none for a key without events")
		}
		// The counter reports how often the replay path was taken, so this run
		// counts although it wrote nothing.
		assertReplays(t, reg, map[string]float64{cloud: 1})
	})

	t.Run("keeps the size and the application of a resource created and deleted at one instant", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-instantaneous"}

		// A platform reporting whole seconds gives a short-lived resource a
		// create and a delete at the same instant. The interval between them
		// bills nothing and is dropped, but the size the history reported is
		// still what the row has to carry: it is what the resource was billed
		// for, and the events cannot un-lose it once the fold has dropped it.
		// The same holds for the application it named.
		ingest(t, db, key, resourceEvent(key, "vol-instantaneous-create", "volume.create",
			createTime, payloadNaming("billing", payloadOf("available", sizeGB(10)))))
		ingest(t, db, key, resourceEvent(key, "vol-instantaneous-delete", "volume.delete",
			createTime, event.PayloadEnvelope{}))
		folded, ok := readRow(t, db, key)
		if !ok {
			t.Fatal("no projection row after ingestion, want one")
		}

		replay(t, db, key)

		replayed, ok := readRow(t, db, key)
		if !ok {
			t.Fatal("no projection row after the replay, want one")
		}
		if !reflect.DeepEqual(replayed.size, sizeGB(10)) {
			t.Errorf("size after the replay = %v, want the %v the history reported",
				replayed.size, sizeGB(10))
		}
		if replayed.application != "billing" {
			t.Errorf("application after the replay = %q, want the %q the history named",
				replayed.application, "billing")
		}
		if !reflect.DeepEqual(replayed, folded) {
			t.Errorf("row after the replay = %+v, want the %+v the incremental fold wrote",
				replayed, folded)
		}
	})

	type step struct {
		eventType string
		at        time.Time
		payload   event.PayloadEnvelope
	}
	// foldBothWays writes one history for two keys, one folded event by event
	// through Apply and one recorded and folded through Replay.
	foldBothWays := func(t *testing.T, history []step) (applied, replayed projection.Key) {
		t.Helper()

		_, name, _ := strings.Cut(t.Name(), "/")
		applied = projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-applied-" + name}
		replayed = projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-replayed-" + name}
		for i, st := range history {
			ingest(t, db, applied, resourceEvent(applied,
				fmt.Sprintf("%s-%d", applied.ResourceID, i), st.eventType, st.at, st.payload))
			record(t, db, resourceEvent(replayed,
				fmt.Sprintf("%s-%d", replayed.ResourceID, i), st.eventType, st.at, st.payload))
		}
		replay(t, db, replayed)
		return applied, replayed
	}
	// assertNamed holds the row of key to an application and to the instant its
	// state began. Two paths can agree on a wrong name, so comparing them is not
	// enough.
	assertNamed := func(t *testing.T, key projection.Key, name string, since time.Time) {
		t.Helper()

		row, ok := readRow(t, db, key)
		if !ok {
			t.Fatalf("no projection row for %s, want one", key.ResourceID)
		}
		if row.application != name {
			t.Errorf("application of %s = %q, want %q", key.ResourceID, row.application, name)
		}
		assertTime(t, "state_since of "+key.ResourceID, stateSince(t, db, key), &since)
	}
	var (
		untaggedCreate = step{"volume.create", createTime, payloadOf("available", sizeGB(10))}
		taggedCreate   = step{"volume.create", createTime, payloadNaming("billing", payloadOf("available", sizeGB(10)))}
		remove         = step{"volume.delete", deleteTime, event.PayloadEnvelope{}}
		namingRemove   = step{"volume.delete", deleteTime, payloadNaming("shop", event.PayloadEnvelope{})}
	)
	for _, tc := range []struct {
		name        string
		history     []step
		application string
		stateSince  time.Time
	}{
		{
			name:        "no application",
			history:     []step{untaggedCreate, {"volume.resize", resizeTime, payloadOf("available", sizeGB(20))}},
			application: "untagged",
			stateSince:  createTime,
		},
		{
			name:        "an application set after the create",
			history:     []step{untaggedCreate, {"sync.update", resizeTime, payloadNaming("billing", event.PayloadEnvelope{})}},
			application: "billing",
			stateSince:  createTime,
		},
		{
			name:        "an application changed",
			history:     []step{taggedCreate, {"sync.update", resizeTime, payloadNaming("shop", event.PayloadEnvelope{})}},
			application: "shop",
			stateSince:  createTime,
		},
		{
			name:        "an application removed",
			history:     []step{taggedCreate, {"sync.update", resizeTime, payloadNaming("", event.PayloadEnvelope{})}},
			application: "untagged",
			stateSince:  createTime,
		},
		{
			name:        "an application no later event names",
			history:     []step{taggedCreate, {"volume.resize", resizeTime, payloadOf("available", sizeGB(20))}},
			application: "billing",
			stateSince:  createTime,
		},
		{
			name:        "a delete naming another application",
			history:     []step{taggedCreate, namingRemove},
			application: "billing",
			stateSince:  deleteTime,
		},
		{
			name:        "a delete naming the only application",
			history:     []step{untaggedCreate, namingRemove},
			application: "untagged",
			stateSince:  deleteTime,
		},
	} {
		t.Run("writes the row of the incremental fold for "+tc.name, func(t *testing.T) {
			applied, replayed := foldBothWays(t, tc.history)

			assertNamed(t, applied, tc.application, tc.stateSince)
			assertNamed(t, replayed, tc.application, tc.stateSince)
			rows := snapshots(t, db)
			if rows[replayed] != rows[applied] {
				t.Errorf("row of the replay = %s, want the row of the incremental fold, %s",
					rows[replayed], rows[applied])
			}
		})
	}

	// A create brings the resource back under the application it had, as it does
	// for a state and a size it leaves out. The two rows are not compared as a
	// whole here: created_at is the last create through Apply and the first one
	// through Replay, whatever application the history names.
	recreateTime := deleteTime.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		remove step
	}{
		{"a delete", remove},
		{"a delete naming another application", namingRemove},
	} {
		t.Run("keeps the application past "+tc.name+" and a create", func(t *testing.T) {
			applied, replayed := foldBothWays(t, []step{
				taggedCreate, tc.remove, {"volume.create", recreateTime, payloadOf("available", sizeGB(10))},
			})

			assertNamed(t, applied, "billing", recreateTime)
			assertNamed(t, replayed, "billing", recreateTime)
		})
	}
}

func TestRebuild(t *testing.T) {
	db := storetest.NewDB(t)

	liveVolume := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-live"}
	goneVolume := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-gone"}
	instance := projection.Key{Cloud: otherCloud, ResourceType: "instance", ResourceID: "inst-live"}

	ingest(t, db, liveVolume, resourceEvent(liveVolume, "vol-live-create", "volume.create",
		createTime, payloadOf("available", sizeGB(10))))

	// The deleted volume is the tagged one: no event and no sync names its
	// application again, so a rebuild is all that can repair it.
	ingest(t, db, goneVolume, resourceEvent(goneVolume, "vol-gone-create", "volume.create",
		createTime, payloadNaming("billing", payloadOf("available", sizeGB(10)))))
	ingest(t, db, goneVolume, resourceEvent(goneVolume, "vol-gone-resize", "volume.resize",
		resizeTime, payloadOf("available", sizeGB(20))))
	ingest(t, db, goneVolume, resourceEvent(goneVolume, "vol-gone-delete", "volume.delete",
		deleteTime, event.PayloadEnvelope{}))

	ingest(t, db, instance, resourceEvent(instance, "inst-live-create", "instance.create",
		createTime, payloadOf("active", map[string]any{"vcpus": float64(2)})))
	ingest(t, db, instance, resourceEvent(instance, "inst-live-pause", "instance.pause",
		resizeTime, payloadOf("paused", nil)))

	// What ingestion folded is the result every rebuild has to reproduce.
	ingested := snapshots(t, db)
	if len(ingested) != 3 {
		t.Fatalf("projection rows after the seed = %d, want 3", len(ingested))
	}

	t.Run("rebuilds every key when the filter is empty", func(t *testing.T) {
		corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store, projection.Filter{}, nil)
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		if rebuilt != len(ingested) {
			t.Errorf("Rebuild() = %d, want %d", rebuilt, len(ingested))
		}
		assertSnapshots(t, snapshots(t, db), ingested)
	})

	t.Run("rebuilds only the cloud the filter names", func(t *testing.T) {
		broken := corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store, projection.Filter{Cloud: cloud}, nil)
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		if rebuilt != 2 {
			t.Errorf("Rebuild() = %d, want the 2 keys of cloud %s", rebuilt, cloud)
		}

		// The cloud outside the filter keeps the state the corruption gave it.
		assertSnapshots(t, snapshots(t, db), map[projection.Key]string{
			liveVolume: ingested[liveVolume],
			goneVolume: ingested[goneVolume],
			instance:   broken[instance],
		})
	})

	t.Run("rebuilds only the resource type the filter names", func(t *testing.T) {
		broken := corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store,
			projection.Filter{ResourceType: "volume"}, nil)
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		if rebuilt != 2 {
			t.Errorf("Rebuild() = %d, want the 2 volume keys", rebuilt)
		}

		// The instance is of another type and keeps the state the corruption
		// gave it, whatever cloud it lives in.
		assertSnapshots(t, snapshots(t, db), map[projection.Key]string{
			liveVolume: ingested[liveVolume],
			goneVolume: ingested[goneVolume],
			instance:   broken[instance],
		})
	})

	t.Run("writes nothing for a filter no key matches", func(t *testing.T) {
		broken := corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store,
			projection.Filter{Cloud: cloud, ResourceType: "black_hole"}, nil)
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		if rebuilt != 0 {
			t.Errorf("Rebuild() = %d, want 0", rebuilt)
		}
		assertSnapshots(t, snapshots(t, db), broken)
	})

	t.Run("counts one replay per key it walks", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		// Every key the run reaches is one replay, under the cloud it belongs to,
		// so the rows the fleet holds say what the counter has to hold. The
		// fixtures span two clouds, which is what makes the labels tell them apart.
		fleet := snapshots(t, db)
		want := map[string]float64{}
		for key := range fleet {
			want[key.Cloud]++
		}

		rebuilt, err := projection.Rebuild(t.Context(), db.Store, projection.Filter{}, metrics.New(reg))
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}
		if rebuilt != len(fleet) {
			t.Errorf("Rebuild() = %d, want %d", rebuilt, len(fleet))
		}
		assertReplays(t, reg, want)
	})

	t.Run("replays a fleet that spans more than one transaction", func(t *testing.T) {
		// Rebuild replays the keys in transactions of 100. Everything above
		// takes the multi-transaction path, which is the only one a real fleet
		// ever takes and the one the accumulated count comes from.
		const (
			batched = "os-projection-batched"
			keys    = 101
		)
		want := map[projection.Key]string{}
		for i := range keys {
			key := projection.Key{
				Cloud:        batched,
				ResourceType: "volume",
				ResourceID:   fmt.Sprintf("vol-batched-%03d", i),
			}
			ingest(t, db, key, resourceEvent(key, key.ResourceID+"-create", "volume.create",
				createTime, payloadOf("available", sizeGB(10))))
			want[key] = ""
		}
		for key, snapshot := range snapshots(t, db) {
			if _, seeded := want[key]; seeded {
				want[key] = snapshot
			}
		}
		corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store, projection.Filter{Cloud: batched}, nil)
		if err != nil {
			t.Fatalf("Rebuild() error = %v, want nil", err)
		}

		if rebuilt != keys {
			t.Errorf("Rebuild() = %d, want the %d keys of cloud %s", rebuilt, keys, batched)
		}
		got := snapshots(t, db)
		for key, snapshot := range want {
			if got[key] != snapshot {
				t.Errorf("row of %s = %s, want %s", key.ResourceID, got[key], snapshot)
			}
		}
	})

	t.Run("replays past a key whose history names a virtual platform", func(t *testing.T) {
		// Both literals were free-form text in platform until migration 0010, so
		// a deployment may hold events written under one. current_resources
		// refuses the row such a history folds into, and the failed statement
		// takes its transaction with it: without a savepoint per key the run
		// would abandon every key sorted after this one and roll back every key
		// of the batch it had already folded, leaving a fleet nothing enumerates
		// as stale.
		const poisonedCloud = "os-projection-poisoned"
		var (
			first    = projection.Key{Cloud: poisonedCloud, ResourceType: "volume", ResourceID: "vol-a-before"}
			poisoned = projection.Key{Cloud: poisonedCloud, ResourceType: "volume", ResourceID: "vol-b-virtual"}
			last     = projection.Key{Cloud: poisonedCloud, ResourceType: "volume", ResourceID: "vol-c-after"}
		)
		for _, key := range []projection.Key{first, last} {
			ingest(t, db, key, resourceEvent(key, key.ResourceID+"-create", "volume.create",
				createTime, payloadOf("available", sizeGB(10))))
		}
		// Recorded rather than ingested: the fold this event asks for is the one
		// current_resources refuses, so the row it would write is what the
		// rebuild has to run into.
		virtual := resourceEvent(poisoned, "vol-b-virtual-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10)))
		virtual.Platform = "meta"
		record(t, db, virtual)

		healthy := map[projection.Key]string{}
		for key, snapshot := range snapshots(t, db) {
			if key == first || key == last {
				healthy[key] = snapshot
			}
		}
		corrupt(t, db)

		rebuilt, err := projection.Rebuild(t.Context(), db.Store,
			projection.Filter{Cloud: poisonedCloud}, nil)
		if err == nil {
			t.Fatalf("Rebuild() error = nil, want the run to name %s", poisoned.ResourceID)
		}
		if !strings.Contains(err.Error(), poisoned.ResourceID) {
			t.Errorf("Rebuild() error = %v, want it to name %s", err, poisoned.ResourceID)
		}
		if rebuilt != len(healthy) {
			t.Errorf("Rebuild() = %d, want the %d keys the run could fold", rebuilt, len(healthy))
		}

		got := snapshots(t, db)
		for key, snapshot := range healthy {
			if got[key] != snapshot {
				t.Errorf("row of %s = %s, want %s: the key was abandoned over another key's history",
					key.ResourceID, got[key], snapshot)
			}
		}
		if _, written := got[poisoned]; written {
			t.Errorf("the history of %s folded into a row, so a resource under a virtual platform is projected",
				poisoned.ResourceID)
		}
	})
}

func TestStateSince(t *testing.T) {
	db := storetest.NewDB(t)

	attachTime := createTime.Add(time.Hour)
	detachTime := createTime.Add(2 * time.Hour)
	recreateTime := createTime.Add(3 * time.Hour)

	// step is one event of a history, which the test writes for two keys: one
	// folded event by event through Apply, one recorded and folded through
	// Replay.
	type step struct {
		eventType string
		at        time.Time
		payload   event.PayloadEnvelope
		projectID string
	}
	transfer := step{"volume.update", attachTime, payloadOf("available", nil), projectB}

	for _, tc := range []struct {
		name    string
		history []step
		want    time.Time
	}{
		{
			name:    "a create starts the state",
			history: []step{{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""}},
			want:    createTime,
		},
		{
			name: "a detach restarts it",
			history: []step{
				{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""},
				{"volume.attach", attachTime, payloadOf("in-use", nil), ""},
				{"volume.detach", detachTime, payloadOf("available", nil), ""},
			},
			want: detachTime,
		},
		{
			name: "a resize inside the state keeps it",
			history: []step{
				{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""},
				{"volume.resize", attachTime, payloadOf("available", sizeGB(20)), ""},
			},
			want: createTime,
		},
		{
			name: "a transfer inside the state keeps it",
			history: []step{
				{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""},
				transfer,
			},
			want: createTime,
		},
		{
			name: "an application change inside the state keeps it",
			history: []step{
				{"volume.create", createTime, payloadNaming("billing", payloadOf("available", sizeGB(10))), ""},
				{"sync.update", attachTime, payloadNaming("shop", payloadOf("available", nil)), ""},
			},
			want: createTime,
		},
		{
			name: "a delete starts the deleted state",
			history: []step{
				{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""},
				{"volume.delete", detachTime, event.PayloadEnvelope{}, ""},
			},
			want: detachTime,
		},
		{
			name: "a create after a delete restarts it",
			history: []step{
				{"volume.create", createTime, payloadOf("available", sizeGB(10)), ""},
				{"volume.delete", detachTime, event.PayloadEnvelope{}, ""},
				{"volume.create", recreateTime, payloadOf("available", sizeGB(10)), ""},
			},
			want: recreateTime,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := strings.ReplaceAll(tc.name, " ", "-")
			applied := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-applied-" + name}
			replayed := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-replayed-" + name}

			for i, st := range tc.history {
				for _, key := range []projection.Key{applied, replayed} {
					e := resourceEvent(key, fmt.Sprintf("%s-%d", key.ResourceID, i), st.eventType, st.at, st.payload)
					if st.projectID != "" {
						e.ProjectID = st.projectID
					}
					if key == applied {
						ingest(t, db, key, e)
					} else {
						record(t, db, e)
					}
				}
			}
			replay(t, db, replayed)

			assertTime(t, "state_since through Apply", stateSince(t, db, applied), &tc.want)
			assertTime(t, "state_since through Replay", stateSince(t, db, replayed), &tc.want)
		})
	}

	t.Run("replays a change at the instant the state began", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-same-instant"}

		meteredIngest(t, db, key, resourceEvent(key, "vol-same-instant-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))), m)
		meteredIngest(t, db, key, resourceEvent(key, "vol-same-instant-attach", "volume.attach",
			attachTime, payloadOf("in-use", nil)), m)
		assertReplays(t, reg, map[string]float64{})

		// The attach is undone at its own instant, so the timeline drops the
		// in-use interval and the volume has been available since its create,
		// which the incremental fold cannot see.
		meteredIngest(t, db, key, resourceEvent(key, "vol-same-instant-detach", "volume.detach",
			attachTime, payloadOf("available", nil)), m)

		assertTime(t, "state_since", stateSince(t, db, key), &createTime)
		assertReplays(t, reg, map[string]float64{cloud: 1})
	})

	t.Run("replays a row without a state_since", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-without-state-since"}

		ingest(t, db, key, resourceEvent(key, "vol-without-state-since-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		forgetStateSince(t, db, key)

		meteredIngest(t, db, key, resourceEvent(key, "vol-without-state-since-resize", "volume.resize",
			attachTime, payloadOf("available", sizeGB(20))), metrics.New(reg))

		assertTime(t, "state_since", stateSince(t, db, key), &createTime)
		assertReplays(t, reg, map[string]float64{cloud: 1})
	})

	t.Run("leaves state_since alone for an empty batch", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-empty-batch"}

		ingest(t, db, key, resourceEvent(key, "vol-empty-batch-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
			return projection.Apply(t.Context(), tx, key, nil, nil)
		}); err != nil {
			t.Fatalf("Apply() error = %v, want nil", err)
		}

		assertTime(t, "state_since", stateSince(t, db, key), &createTime)
	})

	t.Run("takes the last instant of a history on one instant", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-one-instant"}

		record(t, db, resourceEvent(key, "vol-one-instant-first", "volume.update",
			detachTime, payloadOf("available", sizeGB(10))))
		record(t, db, resourceEvent(key, "vol-one-instant-second", "volume.attach",
			detachTime, payloadOf("in-use", nil)))
		replay(t, db, key)

		assertTime(t, "state_since", stateSince(t, db, key), &detachTime)
	})

	t.Run("leaves a history on one instant folded through Apply to the next pass", func(t *testing.T) {
		key := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-one-instant-applied"}

		ingest(t, db, key, resourceEvent(key, "vol-one-instant-applied-first", "volume.update",
			detachTime, payloadOf("available", sizeGB(10))))
		ingest(t, db, key, resourceEvent(key, "vol-one-instant-applied-second", "volume.attach",
			detachTime, payloadOf("in-use", nil)))
		// The replay the second event sends Apply to writes a new state with the
		// instant the row already held, which the guard of migration 0014 cannot
		// tell from a writer that leaves the column alone.
		assertTime(t, "state_since after Apply", stateSince(t, db, key), nil)

		if _, _, err := projection.FillStateSince(t.Context(), db.Store, nil); err != nil {
			t.Fatalf("FillStateSince() error = %v, want nil", err)
		}
		assertTime(t, "state_since after the pass", stateSince(t, db, key), &detachTime)
	})
}

func TestFillStateSince(t *testing.T) {
	db := storetest.NewDB(t)

	keys := make([]projection.Key, 3)
	for i := range keys {
		keys[i] = projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: fmt.Sprintf("vol-fill-%d", i)}
		ingest(t, db, keys[i], resourceEvent(keys[i], keys[i].ResourceID+"-create", "volume.create",
			createTime, payloadOf("available", sizeGB(10))))
		ingest(t, db, keys[i], resourceEvent(keys[i], keys[i].ResourceID+"-attach", "volume.attach",
			resizeTime, payloadOf("in-use", nil)))
	}

	t.Run("replays every row without a state_since", func(t *testing.T) {
		for _, key := range keys {
			forgetStateSince(t, db, key)
		}

		replayed, left, err := projection.FillStateSince(t.Context(), db.Store, nil)
		if err != nil {
			t.Fatalf("FillStateSince() error = %v, want nil", err)
		}
		if replayed != 3 || left != 0 {
			t.Errorf("FillStateSince() = %d, %d, want 3 replayed and 0 left", replayed, left)
		}
		for _, key := range keys {
			assertTime(t, "state_since of "+key.ResourceID, stateSince(t, db, key), &resizeTime)
		}
	})

	t.Run("replays nothing when every row has one", func(t *testing.T) {
		reg := prometheus.NewRegistry()

		replayed, left, err := projection.FillStateSince(t.Context(), db.Store, metrics.New(reg))
		if err != nil {
			t.Fatalf("FillStateSince() error = %v, want nil", err)
		}
		if replayed != 0 || left != 0 {
			t.Errorf("FillStateSince() = %d, %d, want 0 and 0", replayed, left)
		}
		assertReplays(t, reg, map[string]float64{})
	})

	t.Run("replays a key once when two passes list it", func(t *testing.T) {
		for _, key := range keys {
			forgetStateSince(t, db, key)
		}
		// The first key's lock is held until both passes wait for it, so both
		// have listed every key before either replays one.
		hold, err := db.Store.Pool().Begin(t.Context())
		if err != nil {
			t.Fatalf("opening the transaction that holds the lock: %v", err)
		}
		t.Cleanup(func() { _ = hold.Rollback(context.WithoutCancel(t.Context())) })
		if err := sqlcgen.New(hold).LockResource(t.Context(), sqlcgen.LockResourceParams{
			Column1: keys[0].Cloud, Column2: keys[0].ResourceType, Column3: keys[0].ResourceID,
		}); err != nil {
			t.Fatalf("locking %s: %v", keys[0].ResourceID, err)
		}

		reg := prometheus.NewRegistry()
		m := metrics.New(reg)
		type pass struct {
			replayed int
			err      error
		}
		passes := make(chan pass, 2)
		for range 2 {
			go func() {
				replayed, _, err := projection.FillStateSince(t.Context(), db.Store, m)
				passes <- pass{replayed, err}
			}()
		}
		waitForLockWaiters(t, db, 2)
		if err := hold.Rollback(t.Context()); err != nil {
			t.Fatalf("releasing the lock: %v", err)
		}

		replayed := 0
		for range 2 {
			select {
			case p := <-passes:
				if p.err != nil {
					t.Errorf("FillStateSince() error = %v, want nil", p.err)
				}
				replayed += p.replayed
			case <-time.After(time.Minute):
				t.Fatal("FillStateSince() did not return within a minute")
			}
		}
		if replayed != len(keys) {
			t.Errorf("keys the two passes replayed = %d, want each of the %d once", replayed, len(keys))
		}
		assertReplays(t, reg, map[string]float64{cloud: float64(len(keys))})
		for _, key := range keys {
			assertTime(t, "state_since of "+key.ResourceID, stateSince(t, db, key), &resizeTime)
		}
	})

	t.Run("goes on past a key whose replay fails", func(t *testing.T) {
		broken := make([]projection.Key, 3)
		for i := range broken {
			broken[i] = projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: fmt.Sprintf("vol-broken-%d", i)}
			ingest(t, db, broken[i], resourceEvent(broken[i], broken[i].ResourceID+"-create", "volume.create",
				createTime, payloadOf("available", sizeGB(10))))
			forgetStateSince(t, db, broken[i])
		}
		// The middle key's history gains an event whose state is not a string,
		// which Replay cannot decode. The three keys share one batch.
		bad := broken[1]
		if _, err := db.Store.Pool().Exec(t.Context(),
			`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
			                     resource_type, resource_id, project_id, payload)
			 VALUES ($1, $2, 'volume.update', $3, $4, $5, $6, $7, '{"state": 5}')`,
			bad.ResourceID+"-undecodable", resizeTime, platform, bad.Cloud, bad.ResourceType, bad.ResourceID,
			projectA); err != nil {
			t.Fatalf("seeding the undecodable event: %v", err)
		}
		// The key stays NULL for good, so it goes once the case is done and
		// leaves the count of the cases after it alone.
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			for _, table := range []string{"events", "current_resources"} {
				if _, err := db.Store.Pool().Exec(ctx,
					`DELETE FROM `+table+` WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3`,
					bad.Cloud, bad.ResourceType, bad.ResourceID); err != nil {
					t.Errorf("deleting %s from %s: %v", bad.ResourceID, table, err)
				}
			}
		})

		replayed, left, err := projection.FillStateSince(t.Context(), db.Store, nil)
		const prefix = "filling the state_since of " + cloud + ":volume:vol-broken-1: "
		if err == nil || !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("FillStateSince() error = %v, want one starting with %q", err, prefix)
		}
		if replayed != 2 || left != 1 {
			t.Errorf("FillStateSince() = %d, %d, want 2 replayed and the 1 that failed left", replayed, left)
		}
		assertTime(t, "state_since of "+broken[0].ResourceID, stateSince(t, db, broken[0]), &createTime)
		assertTime(t, "state_since of "+bad.ResourceID, stateSince(t, db, bad), nil)
		assertTime(t, "state_since of "+broken[2].ResourceID, stateSince(t, db, broken[2]), &createTime)
	})

	t.Run("pages past the first thousand rows", func(t *testing.T) {
		// One more key than a page holds, written straight into both tables:
		// the pass has to resume after the first page to reach the last one.
		const paged = "os-projection-paged"
		if _, err := db.Store.Pool().Exec(t.Context(),
			`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
			                     resource_type, resource_id, project_id, payload)
			 SELECT 'paged-' || n, $1, 'volume.create', $2, $3, 'volume', 'vol-paged-' || n,
			        $4, '{"state": "available"}'
			 FROM generate_series(1, 1001) n`,
			createTime, platform, paged, projectA); err != nil {
			t.Fatalf("seeding the events: %v", err)
		}
		if _, err := db.Store.Pool().Exec(t.Context(),
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
			                                state, last_event_type, last_event_at, first_event_at)
			 SELECT $1, $2, 'volume', 'vol-paged-' || n, $3, 'available', 'volume.create', $4, $4
			 FROM generate_series(1, 1001) n`,
			paged, platform, projectA, createTime); err != nil {
			t.Fatalf("seeding the projection rows: %v", err)
		}

		replayed, left, err := projection.FillStateSince(t.Context(), db.Store, nil)
		if err != nil {
			t.Fatalf("FillStateSince() error = %v, want nil", err)
		}
		if replayed != 1001 || left != 0 {
			t.Errorf("FillStateSince() = %d, %d, want 1001 replayed and 0 left", replayed, left)
		}
	})

	t.Run("ends the pass at a row whose history is gone", func(t *testing.T) {
		gone := keys[0]
		forgetStateSince(t, db, gone)
		if _, err := db.Store.Pool().Exec(t.Context(),
			`DELETE FROM events WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3`,
			gone.Cloud, gone.ResourceType, gone.ResourceID); err != nil {
			t.Fatalf("deleting the history of %s: %v", gone.ResourceID, err)
		}

		_, left, err := projection.FillStateSince(t.Context(), db.Store, nil)
		if err != nil {
			t.Fatalf("FillStateSince() error = %v, want nil", err)
		}
		if left != 1 {
			t.Errorf("FillStateSince() left = %d, want the 1 row without a history", left)
		}
		assertTime(t, "state_since of "+gone.ResourceID, stateSince(t, db, gone), nil)
	})

	t.Run("names the list when the database fails", func(t *testing.T) {
		closed, err := store.New(t.Context(), db.URL, 1)
		if err != nil {
			t.Fatalf("store.New() error = %v, want nil", err)
		}
		closed.Close()

		_, _, err = projection.FillStateSince(t.Context(), closed, nil)
		const prefix = "listing the resources without a state_since: "
		if err == nil || !strings.HasPrefix(err.Error(), prefix) {
			t.Fatalf("FillStateSince() error = %v, want one starting with %q", err, prefix)
		}
		if errors.Unwrap(err) == nil {
			t.Errorf("FillStateSince() error = %v, want it to wrap the pool's error", err)
		}
	})
}

// TestFillStateSinceOnAReadOnlyDatabase holds a pass to ending at the first
// batch the database refuses key by key, the way a database that turned
// read-only after a failover refuses every write while the rows still list.
func TestFillStateSinceOnAReadOnlyDatabase(t *testing.T) {
	db := storetest.NewDB(t)
	// One and a half batches of rows without a state_since, each with a history
	// Replay can fold.
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
		                     resource_type, resource_id, project_id, payload)
		 SELECT 'read-only-' || n, $1, 'volume.create', $2, $3, 'volume', 'vol-read-only-' || n,
		        $4, '{"state": "available"}'
		 FROM generate_series(1, 150) n`,
		createTime, platform, cloud, projectA); err != nil {
		t.Fatalf("seeding the events: %v", err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
		                                state, last_event_type, last_event_at, first_event_at)
		 SELECT $1, $2, 'volume', 'vol-read-only-' || n, $3, 'available', 'volume.create', $4, $4
		 FROM generate_series(1, 150) n`,
		cloud, platform, projectA, createTime); err != nil {
		t.Fatalf("seeding the projection rows: %v", err)
	}
	readOnly, err := store.New(t.Context(), db.URL+"&default_transaction_read_only=on", 1)
	if err != nil {
		t.Fatalf("store.New() error = %v, want nil", err)
	}
	t.Cleanup(readOnly.Close)

	replayed, left, err := projection.FillStateSince(t.Context(), readOnly, nil)
	const prefix = "every key of a batch of 100 failed on its own: "
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Fatalf("FillStateSince() error = %v, want one starting with %q", err, prefix)
	}
	if named := strings.Count(err.Error(), "filling the state_since of "); named != 20 {
		t.Errorf("keys the error names = %d, want the first 20", named)
	}
	if !strings.Contains(err.Error(), "80 more keys failed") {
		t.Errorf("FillStateSince() error = %v, want it to count the other 80 keys of the batch", err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Errorf("FillStateSince() error = %v, want it to wrap the PgError 25006 of a read-only transaction", err)
	}
	if replayed != 0 || left != 0 {
		t.Errorf("FillStateSince() = %d, %d, want 0 replayed and no count of the rows left", replayed, left)
	}
}

// TestFillStateSincePastABatchOfUndecodableHistories holds a pass to going on
// past a batch whose every key fails on its own history: those are the rows a
// pass leaves NULL, and the database refuses none of the writes.
func TestFillStateSincePastABatchOfUndecodableHistories(t *testing.T) {
	db := storetest.NewDB(t)
	// A whole batch of keys whose one event has a state that is not a string,
	// which Replay cannot decode, and after them one key it can fold.
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
		                     resource_type, resource_id, project_id, payload)
		 SELECT 'undecodable-' || n, $1::timestamptz, 'volume.create', $2, $3, 'volume', 'vol-undecodable-' || n,
		        $4, '{"state": 5}'::jsonb
		 FROM generate_series(1, 100) n
		 UNION ALL
		 SELECT 'valid', $1::timestamptz, 'volume.create', $2, $3, 'volume', 'vol-valid', $4, '{"state": "available"}'`,
		createTime, platform, cloud, projectA); err != nil {
		t.Fatalf("seeding the events: %v", err)
	}
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id,
		                                state, last_event_type, last_event_at, first_event_at)
		 SELECT cloud, platform, resource_type, resource_id, project_id, 'available', event_type,
		        timestamp, timestamp
		 FROM events`); err != nil {
		t.Fatalf("seeding the projection rows: %v", err)
	}

	replayed, left, err := projection.FillStateSince(t.Context(), db.Store, nil)
	const prefix = "filling the state_since of " + cloud + ":volume:vol-undecodable-"
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("FillStateSince() error = %v, want one starting with %q", err, prefix)
	}
	if replayed != 1 || left != 100 {
		t.Errorf("FillStateSince() = %d, %d, want 1 replayed and the 100 that failed left", replayed, left)
	}
	valid := projection.Key{Cloud: cloud, ResourceType: "volume", ResourceID: "vol-valid"}
	assertTime(t, "state_since of "+valid.ResourceID, stateSince(t, db, valid), &createTime)
}

// resourceEvent builds one event of key. It reports the project the fixtures
// start from; a test that hands the resource on overwrites the project id.
func resourceEvent(key projection.Key, id, eventType string, ts time.Time, payload event.PayloadEnvelope) event.Event {
	return event.Event{
		EventID:      id,
		Timestamp:    ts,
		EventType:    eventType,
		Platform:     platform,
		Cloud:        key.Cloud,
		ResourceType: key.ResourceType,
		ResourceID:   key.ResourceID,
		ProjectID:    projectA,
		Source:       event.SourceCollector,
		Payload:      payload,
	}
}

// payloadOf is the payload of an event reporting a state and, when size is not
// nil, a new size. A nil size means the size did not change.
func payloadOf(state string, size map[string]any) event.PayloadEnvelope {
	return event.PayloadEnvelope{State: &state, Size: size}
}

// payloadNaming is p naming an application, where the empty string is a resource
// without the tag. A payload that does not go through it names none, which means
// the application did not change.
func payloadNaming(name string, p event.PayloadEnvelope) event.PayloadEnvelope {
	p.Application = &name
	return p
}

// sizeGB is the size of a volume of gb gigabytes. The number is a float64
// because that is what it comes back as once it has been through JSON.
func sizeGB(gb float64) map[string]any {
	return map[string]any{"size_gb": gb}
}

// record writes e to the events table and pairs it with the received_at the
// database assigned, which is the tie-breaker the fold orders equal timestamps
// by.
func record(t *testing.T, db storetest.DB, e event.Event) event.Stored {
	t.Helper()

	payload, err := json.Marshal(e.Payload)
	if err != nil {
		t.Fatalf("marshaling the payload of event %s: %v", e.EventID, err)
	}

	var receivedAt pgtype.Timestamptz
	if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
		var err error
		receivedAt, err = sqlcgen.New(tx).InsertEvent(t.Context(), sqlcgen.InsertEventParams{
			EventID:      e.EventID,
			Timestamp:    pgtype.Timestamptz{Time: e.Timestamp, Valid: true},
			EventType:    e.EventType,
			Platform:     e.Platform,
			Cloud:        e.Cloud,
			ResourceType: e.ResourceType,
			ResourceID:   e.ResourceID,
			ProjectID:    e.ProjectID,
			Source:       string(e.Source),
			Payload:      payload,
		})
		return err
	}); err != nil {
		t.Fatalf("inserting event %s: %v", e.EventID, err)
	}
	return event.Stored{Event: e, ReceivedAt: receivedAt.Time}
}

// ingest records e and folds it into the projection, which is the way one event
// travels through the pipeline. It records no metrics, which is what a test
// asserting on rows alone needs.
func ingest(t *testing.T, db storetest.DB, key projection.Key, e event.Event) {
	t.Helper()

	meteredIngest(t, db, key, e, nil)
}

// meteredIngest is ingest with m recording what the fold counts.
func meteredIngest(t *testing.T, db storetest.DB, key projection.Key, e event.Event, m *metrics.Metrics) {
	t.Helper()

	stored := record(t, db, e)
	if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
		return projection.Apply(t.Context(), tx, key, []event.Stored{stored}, m)
	}); err != nil {
		t.Fatalf("Apply() error = %v, want nil", err)
	}
}

// replay folds the whole history of key in a transaction of its own.
func replay(t *testing.T, db storetest.DB, key projection.Key) {
	t.Helper()

	meteredReplay(t, db, key, nil)
}

// meteredReplay is replay with m recording what the fold counts.
func meteredReplay(t *testing.T, db storetest.DB, key projection.Key, m *metrics.Metrics) {
	t.Helper()

	if err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
		return projection.Replay(t.Context(), tx, key, m)
	}); err != nil {
		t.Fatalf("Replay() error = %v, want nil", err)
	}
}

// assertReplays fails the test unless the registry exports exactly want for
// tally_projection_replays_total. Comparing the whole map also states which
// clouds counted nothing.
func assertReplays(t *testing.T, reg *prometheus.Registry, want map[string]float64) {
	t.Helper()

	if got := replays(t, reg); !reflect.DeepEqual(got, want) {
		t.Errorf("tally_projection_replays_total = %v, want %v", got, want)
	}
}

// replays is every sample the registry exports for
// tally_projection_replays_total, keyed by the cloud it counts.
func replays(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}

	found := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "tally_projection_replays_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "cloud" {
					found[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
	}
	return found
}

// corrupt overwrites the state and the application of every projection row,
// which is the drift a rebuild has to remove. It returns the rows as they stand
// afterwards, so a test can assert that a filtered run left the rows outside its
// filter alone.
func corrupt(t *testing.T, db storetest.DB) map[projection.Key]string {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`UPDATE current_resources SET state = 'corrupt', application = 'corrupt'`); err != nil {
		t.Fatalf("corrupting the projection rows: %v", err)
	}
	return snapshots(t, db)
}

// snapshots reads every projection row as the JSON document Postgres renders it
// as, without the three key columns. What is left is everything the fold
// derived, so two rows folded from the same history compare as one string.
func snapshots(t *testing.T, db storetest.DB) map[projection.Key]string {
	t.Helper()

	rows, err := db.Store.Pool().Query(t.Context(),
		`SELECT cloud, resource_type, resource_id,
		        (to_jsonb(c) - 'cloud'::text - 'resource_type'::text - 'resource_id'::text)::text
		 FROM current_resources c`)
	if err != nil {
		t.Fatalf("reading the projection rows: %v", err)
	}
	defer rows.Close()

	found := map[projection.Key]string{}
	for rows.Next() {
		var (
			key      projection.Key
			snapshot string
		)
		if err := rows.Scan(&key.Cloud, &key.ResourceType, &key.ResourceID, &snapshot); err != nil {
			t.Fatalf("scanning a projection row: %v", err)
		}
		found[key] = snapshot
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the projection rows: %v", err)
	}
	return found
}

// assertSnapshots fails the test for every projection row that differs from the
// one want holds for it.
func assertSnapshots(t *testing.T, got, want map[projection.Key]string) {
	t.Helper()

	if len(got) != len(want) {
		t.Errorf("projection rows = %d, want %d", len(got), len(want))
	}
	for key, snapshot := range want {
		if got[key] != snapshot {
			t.Errorf("row of %s = %s, want %s", key.ResourceID, got[key], snapshot)
		}
	}
}

// readRow returns the projection row of key and whether there is one.
func readRow(t *testing.T, db storetest.DB, key projection.Key) (projectionRow, bool) {
	t.Helper()

	var row projectionRow
	err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT platform, project_id, state, size, created_at, deleted_at,
		        last_event_type, last_event_at, last_payload, first_event_at, application
		 FROM current_resources
		 WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3`,
		key.Cloud, key.ResourceType, key.ResourceID,
	).Scan(&row.platform, &row.projectID, &row.state, &row.size, &row.createdAt, &row.deletedAt,
		&row.lastEventType, &row.lastEventAt, &row.lastPayload, &row.firstEventAt, &row.application)
	if errors.Is(err, pgx.ErrNoRows) {
		return projectionRow{}, false
	}
	if err != nil {
		t.Fatalf("reading the projection row of %s: %v", key.ResourceID, err)
	}
	return row, true
}

// stateSince reads the state_since column of key's row.
func stateSince(t *testing.T, db storetest.DB, key projection.Key) pgtype.Timestamptz {
	t.Helper()

	var since pgtype.Timestamptz
	if err := db.Store.Pool().QueryRow(t.Context(),
		`SELECT state_since FROM current_resources
		 WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3`,
		key.Cloud, key.ResourceType, key.ResourceID,
	).Scan(&since); err != nil {
		t.Fatalf("reading the state_since of %s: %v", key.ResourceID, err)
	}
	return since
}

// waitForLockWaiters waits until n requests for an advisory lock of the test's
// database are queued behind a holder, and fails the test after half a minute.
func waitForLockWaiters(t *testing.T, db storetest.DB, n int) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		if err := db.Store.Pool().QueryRow(t.Context(),
			`SELECT count(*) FROM pg_locks
			 WHERE locktype = 'advisory' AND NOT granted
			   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		).Scan(&waiting); err != nil {
			t.Fatalf("counting the advisory lock waiters: %v", err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("advisory lock waiters = %d after 30s, want %d", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// forgetStateSince sets the state_since of key's row to NULL, which is what a
// row written before migration 0014 carries.
func forgetStateSince(t *testing.T, db storetest.DB, key projection.Key) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`UPDATE current_resources SET state_since = NULL
		 WHERE cloud = $1 AND resource_type = $2 AND resource_id = $3`,
		key.Cloud, key.ResourceType, key.ResourceID); err != nil {
		t.Fatalf("emptying the state_since of %s: %v", key.ResourceID, err)
	}
}

// assertRow fails the test for every column of key's row that w does not
// describe.
func assertRow(t *testing.T, db storetest.DB, key projection.Key, w want) {
	t.Helper()

	got, ok := readRow(t, db, key)
	if !ok {
		t.Fatalf("no projection row for %s, want one", key.ResourceID)
	}
	if got.state != w.state {
		t.Errorf("state = %q, want %q", got.state, w.state)
	}
	if !reflect.DeepEqual(got.size, w.size) {
		t.Errorf("size = %v, want %v", got.size, w.size)
	}
	if got.projectID != w.projectID {
		t.Errorf("project id = %q, want %q", got.projectID, w.projectID)
	}
	// Every fixture reports the same platform, so a row carrying another one did
	// not take it from its events.
	if got.platform != platform {
		t.Errorf("platform = %q, want %q", got.platform, platform)
	}
	assertTime(t, "first event at", got.firstEventAt, &w.firstEventAt)
	assertTime(t, "created at", got.createdAt, w.createdAt)
	assertTime(t, "deleted at", got.deletedAt, w.deletedAt)
	if got.lastEventType != w.lastEventType {
		t.Errorf("last event type = %q, want %q", got.lastEventType, w.lastEventType)
	}
	assertTime(t, "last event at", got.lastEventAt, &w.lastEventAt)
	wantApplication := w.application
	if wantApplication == "" {
		wantApplication = application.Untagged
	}
	if got.application != wantApplication {
		t.Errorf("application = %q, want %q", got.application, wantApplication)
	}
}

// assertTime fails the test unless got holds want, where a nil want is the NULL
// column.
func assertTime(t *testing.T, name string, got pgtype.Timestamptz, want *time.Time) {
	t.Helper()

	switch {
	case want == nil && got.Valid:
		t.Errorf("%s = %s, want NULL", name, got.Time)
	case want != nil && !got.Valid:
		t.Errorf("%s = NULL, want %s", name, *want)
	case want != nil && !got.Time.Equal(*want):
		t.Errorf("%s = %s, want %s", name, got.Time, *want)
	}
}
