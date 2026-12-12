package stats_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/reporting/stats"
)

// The window every case is measured against, unless the case names its own. It
// is a day long, so a resource that runs through all of it bills 1440 minutes.
var (
	windowFrom = time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	windowTo   = windowFrom.Add(24 * time.Hour)
)

// summaryProject is the project every fixture belongs to unless the case moves a
// resource out of it, and otherProject is where a transferred resource ends up.
const (
	summaryProject = "p-1"
	otherProject   = "p-2"
)

// ev builds a stored event with the identity every fixture here shares. These
// tests vary only the event type and the timestamps.
func ev(id, eventType string, ts time.Time) event.Stored {
	return event.Stored{
		Event: event.Event{
			EventID:      id,
			Timestamp:    ts,
			EventType:    eventType,
			Platform:     "openstack",
			Cloud:        "os-prod-eu1",
			ResourceType: "instance",
			ResourceID:   "i-1",
			ProjectID:    summaryProject,
			Source:       event.SourceCollector,
		},
		ReceivedAt: ts,
	}
}

// createEvent builds a create, which carries the state and size a create is
// required to.
func createEvent(id string, ts time.Time) event.Stored {
	e := ev(id, "compute.instance.create.end", ts)
	state := "active"
	e.Payload.State = &state
	e.Payload.Size = map[string]any{"vcpus": 2}
	return e
}

// deleteEvent builds a delete, which carries no payload: the fold reads a
// resource's fate from the event type.
func deleteEvent(id string, ts time.Time) event.Stored {
	return ev(id, "compute.instance.delete.end", ts)
}

// transferEvent builds the event that moves a resource to another project. It
// is an ordinary update, so what says the resource changed hands is the project
// it names rather than its type.
func transferEvent(id, projectID string, ts time.Time) event.Stored {
	e := ev(id, "compute.instance.update.end", ts)
	e.ProjectID = projectID
	return e
}

func TestSummarize(t *testing.T) {
	tests := []struct {
		name      string
		histories []stats.History
		// projectID is whose summary this is. It is summaryProject unless the
		// case names another one, which is what the two transfer cases do.
		projectID string
		from      time.Time
		to        time.Time
		now       time.Time
		want      []stats.Activity
	}{
		{
			name:      "nil histories",
			histories: nil,
			from:      windowFrom,
			to:        windowTo,
			now:       windowTo,
			want:      []stats.Activity{},
		},
		{
			name:      "no histories",
			histories: []stats.History{},
			from:      windowFrom,
			to:        windowTo,
			now:       windowTo,
			want:      []stats.Activity{},
		},
		{
			// The history names a resource type but says nothing about it, so
			// there is no row to open for it.
			name:      "a history without events opens no row",
			histories: []stats.History{{ResourceType: "instance"}},
			from:      windowFrom,
			to:        windowTo,
			now:       windowTo,
			want:      []stats.Activity{},
		},
		{
			name: "an interval covering the window bills every minute of it",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom.Add(-time.Hour)),
				},
			}},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			// The create is older than the window, so only the minutes count.
			want: []stats.Activity{{ResourceType: "instance", TotalMinutes: 1440}},
		},
		{
			// Both ends of the half-open window at once: the create sits on from
			// and counts, the delete sits on to and does not, and the interval
			// stops at to rather than reaching past it.
			name: "a create at from is inside the window and a delete at to is not",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom),
					deleteEvent("e2", windowTo),
				},
			}},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance", Created: 1, TotalMinutes: 1440}},
		},
		{
			// The fold takes a resource's fate from its newest lifecycle event,
			// so the comeback leaves the resource created and not deleted. Both
			// lives bill: one hour before the delete, 21 hours after the second
			// create.
			name: "a create after a delete counts one life and bills both intervals",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom.Add(time.Hour)),
					deleteEvent("e2", windowFrom.Add(2*time.Hour)),
					createEvent("e3", windowFrom.Add(3*time.Hour)),
				},
			}},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance", Created: 1, TotalMinutes: 1320}},
		},
		{
			name: "an open interval bills up to now, not to the end of a future window",
			histories: []stats.History{{
				ResourceType: "instance",
				Events:       []event.Stored{createEvent("e1", windowFrom)},
			}},
			from: windowFrom,
			to:   windowFrom.Add(48 * time.Hour),
			now:  windowFrom.Add(24 * time.Hour),
			want: []stats.Activity{{ResourceType: "instance", Created: 1, TotalMinutes: 1440}},
		},
		{
			name: "a window that ends where it starts holds nothing",
			histories: []stats.History{{
				ResourceType: "instance",
				Events:       []event.Stored{createEvent("e1", windowFrom)},
			}},
			from: windowFrom,
			to:   windowFrom,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance"}},
		},
		{
			name: "a window that ends before it starts holds nothing",
			histories: []stats.History{{
				ResourceType: "instance",
				Events:       []event.Stored{createEvent("e1", windowFrom)},
			}},
			from: windowTo,
			to:   windowFrom,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance"}},
		},
		{
			// 119 seconds are one minute and 59 seconds the summary drops: a
			// minute is reported once it has been served in full.
			name: "seconds short of a minute are dropped",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom),
					deleteEvent("e2", windowFrom.Add(119*time.Second)),
				},
			}},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance", Created: 1, Deleted: 1, TotalMinutes: 1}},
		},
		{
			// The volume comes first in the input and second in the result.
			name: "histories of one type add up and the rows come out sorted",
			histories: []stats.History{
				{
					ResourceType: "volume",
					Events:       []event.Stored{createEvent("v1", windowFrom.Add(time.Hour))},
				},
				{
					ResourceType: "instance",
					Events: []event.Stored{
						createEvent("a1", windowFrom),
						deleteEvent("a2", windowFrom.Add(time.Hour)),
					},
				},
				{
					ResourceType: "instance",
					Events: []event.Stored{
						createEvent("b1", windowFrom.Add(2*time.Hour)),
						deleteEvent("b2", windowFrom.Add(3*time.Hour)),
					},
				},
			},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			want: []stats.Activity{
				{ResourceType: "instance", Created: 2, Deleted: 2, TotalMinutes: 120},
				{ResourceType: "volume", Created: 1, TotalMinutes: 1380},
			},
		},
		{
			// The transfer moves the resource six hours into the window. The old
			// owner accrues those six hours and stops there: its own events end at
			// the transfer, and reading them alone would leave an interval that
			// never closes and bills up to now beside the new owner's.
			name: "a resource transferred away stops accruing at the transfer",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom),
					transferEvent("e2", otherProject, windowFrom.Add(6*time.Hour)),
				},
			}},
			from: windowFrom,
			to:   windowTo,
			now:  windowTo,
			want: []stats.Activity{{ResourceType: "instance", Created: 1, TotalMinutes: 360}},
		},
		{
			// The same history read as the new owner: the eighteen hours after the
			// transfer and not one minute before it. The create belongs to the old
			// owner, so it is not counted here even though it falls in the window,
			// and the two summaries together bill the window exactly once.
			name: "a resource transferred in accrues from the transfer",
			histories: []stats.History{{
				ResourceType: "instance",
				Events: []event.Stored{
					createEvent("e1", windowFrom),
					transferEvent("e2", otherProject, windowFrom.Add(6*time.Hour)),
				},
			}},
			projectID: otherProject,
			from:      windowFrom,
			to:        windowTo,
			now:       windowTo,
			want:      []stats.Activity{{ResourceType: "instance", TotalMinutes: 1080}},
		},
		{
			// A history the project never held opens no row, whatever the fold
			// makes of it: the intervals belong to someone else and the lifecycle
			// is not this project's either.
			name: "a history of another project alone opens no row",
			histories: []stats.History{{
				ResourceType: "instance",
				Events:       []event.Stored{createEvent("e1", windowFrom)},
			}},
			projectID: otherProject,
			from:      windowFrom,
			to:        windowTo,
			now:       windowTo,
			want:      []stats.Activity{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			projectID := tc.projectID
			if projectID == "" {
				projectID = summaryProject
			}

			got := stats.Summarize(tc.histories, projectID, tc.from, tc.to, tc.now)

			// A caller encodes the result as a JSON array, which a nil slice
			// would turn into null rather than [].
			if got == nil {
				t.Fatal("Summarize returned nil, want an empty slice")
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Summarize() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The clouds the image report fixtures run in. One image id can exist in two
// of them, which is why a row names both.
const (
	cloudA = "os-a"
	cloudB = "os-b"
)

// instanceEvent builds one event of an instance's history in a cloud, owned by
// summaryProject, with the state and the size it states. A nil size is an event
// that leaves the size as it was.
func instanceEvent(cloud, instance, eventType string, ts time.Time, state string,
	size map[string]any,
) event.Stored {
	e := ev(cloud+"/"+instance+"/"+eventType+"/"+ts.Format(time.RFC3339), eventType, ts)
	e.Cloud = cloud
	e.ResourceID = instance
	if state != "" {
		e.Payload.State = &state
	}
	e.Payload.Size = size
	return e
}

// instanceHistory is one instance's history, in the form Images takes it, in
// the cloud its first event names.
func instanceHistory(events ...event.Stored) stats.History {
	h := stats.History{ResourceType: "instance", Events: events}
	if len(events) > 0 {
		h.Cloud = events[0].Cloud
	}
	return h
}

// flavorOn is the size of an instance on image, with the two members the report
// sums. A float64 is what encoding/json decodes a stored number into.
func flavorOn(image string, vcpus, ramGB float64) map[string]any {
	return map[string]any{"vcpus": vcpus, "ram_gb": ramGB, "disk_gb": 20.0, "image_id": image}
}

// imageRow is one row of the report as a case states it, with the hours in the
// four places the route renders them at.
type imageRow struct {
	cloud, image string
	instances    int
	core, memory string
}

func TestImages(t *testing.T) {
	at := func(hours int) time.Time { return windowFrom.Add(time.Duration(hours) * time.Hour) }
	owners := []stats.Owner{{Cloud: cloudA, ProjectID: summaryProject}}
	bothClouds := []stats.Owner{
		{Cloud: cloudA, ProjectID: summaryProject},
		{Cloud: cloudB, ProjectID: summaryProject},
	}
	const (
		create     = "compute.instance.create.end"
		rebuild    = "compute.instance.rebuild.end"
		resize     = "compute.instance.resize.end"
		syncUpdate = "sync.update"
		powerOff   = "compute.instance.power_off"
		shelve     = "compute.instance.shelve"
		remove     = "compute.instance.delete.end"
	)

	tests := []struct {
		name      string
		histories []stats.History
		owners    []stats.Owner
		from, to  time.Time
		now       time.Time
		want      []imageRow
	}{
		{name: "nil histories", histories: nil, owners: owners, from: windowFrom, to: windowTo, now: windowTo},
		{
			name: "an empty slice of histories", histories: []stats.History{}, owners: owners,
			from: windowFrom, to: windowTo, now: windowTo,
		},
		{
			name:      "a history without events folds into nothing",
			histories: []stats.History{instanceHistory()}, owners: owners,
			from: windowFrom, to: windowTo, now: windowTo,
		},
		{
			name: "a window whose from equals its to",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 4, 8)))},
			owners: owners, from: at(2), to: at(2), now: windowTo,
		},
		{
			name: "a window whose from is after its to",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 4, 8)))},
			owners: owners, from: windowTo, to: windowFrom, now: windowTo,
		},
		{
			name: "two active hours on four vCPUs and eight gibibytes",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 4, 8)),
				instanceEvent(cloudA, "i-1", remove, at(3), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "img-a", 1, "8.0000", "16.0000"}},
		},
		{
			name: "a shutoff or shelved interval counts the instance and adds no hours",
			histories: []stats.History{
				instanceHistory(
					instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 2, 4)),
					instanceEvent(cloudA, "i-1", powerOff, at(2), "shutoff", nil),
					instanceEvent(cloudA, "i-1", shelve, at(3), "shelved", nil),
					instanceEvent(cloudA, "i-1", remove, at(5), "", nil)),
				// Stopped before the window and never started again inside it.
				instanceHistory(
					instanceEvent(cloudA, "i-2", create, at(-2), "active", flavorOn("img-b", 8, 16)),
					instanceEvent(cloudA, "i-2", powerOff, at(-1), "shutoff", nil)),
				// Shelved for the whole window.
				instanceHistory(
					instanceEvent(cloudA, "i-3", create, at(-2), "active", flavorOn("img-c", 8, 16)),
					instanceEvent(cloudA, "i-3", shelve, at(-1), "shelved", nil)),
			},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "2.0000", "4.0000"},
				{cloudA, "img-b", 1, "0.0000", "0.0000"},
				{cloudA, "img-c", 1, "0.0000", "0.0000"},
			},
		},
		{
			name: "a rebuild inside the window splits the instance across two images",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 1, 2)),
				instanceEvent(cloudA, "i-1", rebuild, at(4), "active", flavorOn("img-b", 1, 2)),
				instanceEvent(cloudA, "i-1", remove, at(6), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "3.0000", "6.0000"},
				{cloudA, "img-b", 1, "2.0000", "4.0000"},
			},
		},
		{
			name: "an interval without an image sorts after every named image of its cloud",
			histories: []stats.History{
				instanceHistory(
					instanceEvent(cloudB, "i-3", create, at(1), "active", flavorOn("img-a", 1, 1)),
					instanceEvent(cloudB, "i-3", remove, at(2), "", nil)),
				instanceHistory(
					instanceEvent(cloudA, "i-1", create, at(1), "active",
						map[string]any{"vcpus": 2.0, "ram_gb": 2.0}),
					instanceEvent(cloudA, "i-1", remove, at(2), "", nil)),
				instanceHistory(
					instanceEvent(cloudA, "i-2", create, at(1), "active", flavorOn("img-z", 1, 1)),
					instanceEvent(cloudA, "i-2", remove, at(2), "", nil)),
			},
			owners: bothClouds, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-z", 1, "1.0000", "1.0000"},
				{cloudA, "", 1, "2.0000", "2.0000"},
				{cloudB, "img-a", 1, "1.0000", "1.0000"},
			},
		},
		{
			// Booted from a volume: the create names no image, a sync books the one
			// the root volume records, and the resize names none again.
			name: "a size without an image after one that named one keeps that image",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", map[string]any{"vcpus": 1.0, "ram_gb": 2.0}),
				instanceEvent(cloudA, "i-1", syncUpdate, at(2), "active", flavorOn("img-a", 1, 2)),
				instanceEvent(cloudA, "i-1", resize, at(4), "active", map[string]any{"vcpus": 2.0, "ram_gb": 4.0}),
				instanceEvent(cloudA, "i-1", remove, at(6), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "6.0000", "12.0000"},
				{cloudA, "", 1, "1.0000", "2.0000"},
			},
		},
		{
			// Booted from a volume and rebuilt onto another image: the rebuild names
			// none, and the image it put the instance on is the one the next sync
			// books.
			name: "a rebuild that names no image leaves the image unknown until a sync names it",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", map[string]any{"vcpus": 1.0, "ram_gb": 2.0}),
				instanceEvent(cloudA, "i-1", syncUpdate, at(2), "active", flavorOn("img-a", 1, 2)),
				instanceEvent(cloudA, "i-1", rebuild, at(4), "active", map[string]any{"vcpus": 1.0, "ram_gb": 2.0}),
				instanceEvent(cloudA, "i-1", syncUpdate, at(5), "active", flavorOn("img-b", 1, 2)),
				instanceEvent(cloudA, "i-1", remove, at(6), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "2.0000", "4.0000"},
				{cloudA, "img-b", 1, "1.0000", "2.0000"},
				{cloudA, "", 1, "2.0000", "4.0000"},
			},
		},
		{
			// The resize drops the image the sync booked, and the rebuild books the
			// size the resize left, so the sizes alone do not tell the two apart.
			name: "a rebuild that books the size the instance already had still leaves the image unknown",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active", map[string]any{"vcpus": 1.0, "ram_gb": 2.0}),
				instanceEvent(cloudA, "i-1", syncUpdate, at(2), "active", flavorOn("img-a", 1, 2)),
				instanceEvent(cloudA, "i-1", resize, at(3), "active", map[string]any{"vcpus": 2.0, "ram_gb": 4.0}),
				instanceEvent(cloudA, "i-1", rebuild, at(4), "active", map[string]any{"vcpus": 2.0, "ram_gb": 4.0}),
				instanceEvent(cloudA, "i-1", remove, at(6), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "3.0000", "6.0000"},
				{cloudA, "", 1, "5.0000", "10.0000"},
			},
		},
		{
			name: "an image named before the window is kept by an interval inside it",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(-3), "active", flavorOn("img-a", 1, 1)),
				instanceEvent(cloudA, "i-1", resize, at(-1), "active", map[string]any{"vcpus": 2.0, "ram_gb": 2.0}),
				instanceEvent(cloudA, "i-1", remove, at(2), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "img-a", 1, "4.0000", "4.0000"}},
		},
		{
			name: "a size without vcpus or ram_gb, or with a string for either, adds no hours",
			histories: []stats.History{
				instanceHistory(
					instanceEvent(cloudA, "i-1", create, at(1), "active", map[string]any{"image_id": "img-a"}),
					instanceEvent(cloudA, "i-1", remove, at(3), "", nil)),
				instanceHistory(
					instanceEvent(cloudA, "i-2", create, at(1), "active",
						map[string]any{"vcpus": "4", "ram_gb": "8", "image_id": "img-a"}),
					instanceEvent(cloudA, "i-2", remove, at(3), "", nil)),
				instanceHistory(
					instanceEvent(cloudA, "i-3", create, at(1), "active",
						map[string]any{"vcpus": json.Number("x"), "ram_gb": true, "image_id": "img-a"}),
					instanceEvent(cloudA, "i-3", remove, at(3), "", nil)),
			},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "img-a", 3, "0.0000", "0.0000"}},
		},
		{
			name: "an image id that is not a string is no image",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active",
					map[string]any{"vcpus": 1.0, "ram_gb": 1.0, "image_id": 7.0}),
				instanceEvent(cloudA, "i-1", remove, at(2), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "", 1, "1.0000", "1.0000"}},
		},
		{
			name: "an open interval ends at now",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(1), "active",
					map[string]any{"vcpus": json.Number("2"), "ram_gb": json.Number("0.5"), "image_id": "img-a"}))},
			owners: owners, from: windowFrom, to: windowTo, now: at(4),
			want: []imageRow{{cloudA, "img-a", 1, "6.0000", "1.5000"}},
		},
		{
			name: "an interval only partly inside the window accrues the overlap",
			histories: []stats.History{instanceHistory(
				instanceEvent(cloudA, "i-1", create, at(-2), "active", flavorOn("img-a", 3, 1)),
				instanceEvent(cloudA, "i-1", remove, at(1), "", nil))},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "img-a", 1, "3.0000", "1.0000"}},
		},
		{
			name: "an interval held by a project that is no owner is credited to nobody",
			histories: []stats.History{
				// Moved to another project after two hours.
				instanceHistory(
					instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 1, 1)),
					transferred(instanceEvent(cloudA, "i-1", "compute.instance.update.end", at(3),
						"active", nil), otherProject),
					instanceEvent(cloudA, "i-1", remove, at(5), "", nil)),
				// Another project's instance from the start.
				instanceHistory(
					transferred(instanceEvent(cloudA, "i-2", create, at(1), "active",
						flavorOn("img-b", 1, 1)), otherProject)),
				// A project of the same id in a cloud the owners do not name.
				instanceHistory(
					instanceEvent(cloudB, "i-3", create, at(1), "active", flavorOn("img-c", 1, 1))),
			},
			owners: owners, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{{cloudA, "img-a", 1, "2.0000", "2.0000"}},
		},
		{
			name: "one image id in two clouds is two rows",
			histories: []stats.History{
				instanceHistory(
					instanceEvent(cloudA, "i-1", create, at(1), "active", flavorOn("img-a", 1, 1)),
					instanceEvent(cloudA, "i-1", remove, at(2), "", nil)),
				instanceHistory(
					instanceEvent(cloudB, "i-1", create, at(1), "active", flavorOn("img-a", 2, 2)),
					instanceEvent(cloudB, "i-1", remove, at(2), "", nil)),
			},
			owners: bothClouds, from: windowFrom, to: windowTo, now: windowTo,
			want: []imageRow{
				{cloudA, "img-a", 1, "1.0000", "1.0000"},
				{cloudB, "img-a", 1, "2.0000", "2.0000"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := stats.Images(tc.histories, tc.owners, tc.from, tc.to, tc.now)
			if got == nil {
				t.Fatal("Images() = nil, want a non-nil slice")
			}
			rows := make([]imageRow, 0, len(got))
			for _, activity := range got {
				rows = append(rows, imageRow{
					cloud: activity.Cloud, image: activity.ImageID, instances: activity.Instances,
					core: activity.CoreHours.StringFixed(4), memory: activity.MemoryHours.StringFixed(4),
				})
			}
			want := tc.want
			if want == nil {
				want = []imageRow{}
			}
			if !slices.Equal(rows, want) {
				t.Errorf("Images() = %+v, want %+v", rows, want)
			}
		})
	}
}

// transferred is an event booked to another project, which is how a history
// says the instance ran under that project from then on.
func transferred(e event.Stored, projectID string) event.Stored {
	e.ProjectID = projectID
	return e
}
