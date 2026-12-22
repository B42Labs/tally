package reconciliation

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// TestChangedRecently pins where the settle window ends. A change on its edge
// has settled, one a nanosecond later has not, and a change dated after the run
// cannot be placed before it.
func TestChangedRecently(t *testing.T) {
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	edge := at.Add(-time.Minute)
	justIn := edge.Add(time.Nanosecond)
	ahead := at.Add(time.Second)

	for name, tc := range map[string]struct {
		windowStart *time.Time
		instants    []*time.Time
		want        bool
	}{
		"an instant on the window's edge is not recent": {
			windowStart: &edge, instants: []*time.Time{&edge}, want: false,
		},
		"an instant just inside the window is recent": {
			windowStart: &edge, instants: []*time.Time{&justIn}, want: true,
		},
		"an instant after the run is recent": {
			windowStart: &edge, instants: []*time.Time{&ahead}, want: true,
		},
		"no instant is no evidence": {
			windowStart: &edge, instants: []*time.Time{nil, nil}, want: false,
		},
		"a later instant holds when an earlier one is absent": {
			windowStart: &edge, instants: []*time.Time{nil, &justIn}, want: true,
		},
		"the window off holds nothing": {
			windowStart: nil, instants: []*time.Time{&justIn}, want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var d Deferred
			got := d.changedRecently(tc.windowStart, tc.instants...)

			want := Deferred{}
			if tc.want {
				want.Recent = 1
			}
			if got != tc.want || d != want {
				t.Errorf("changedRecently() = %t, counts %+v, want %t, counts %+v", got, d, tc.want, want)
			}
		})
	}
}

// TestRefreshOnly pins when an update is a refresh: every member the two sizes
// differ in is one no platform event carries, or one an older collector did not
// book that only the observation holds. Any other member only one side holds
// differs, and a stored document that is not an object makes no refresh.
func TestRefreshOnly(t *testing.T) {
	counts := []string{"listeners", "pools"}
	image := []string{"image_id"}

	for name, tc := range map[string]struct {
		observed    map[string]any
		stored      string
		unannounced []string
		introduced  []string
		want        bool
	}{
		"no unannounced member makes no refresh": {
			observed: map[string]any{"listeners": 3}, stored: `{"listeners": 2}`,
			unannounced: nil, want: false,
		},
		"an empty list of unannounced members makes no refresh": {
			observed: map[string]any{"listeners": 3}, stored: `{"listeners": 2}`,
			unannounced: []string{}, want: false,
		},
		"a difference in unannounced members alone is a refresh": {
			observed:    map[string]any{"listeners": 3, "pools": 2, "flavor": "small"},
			stored:      `{"listeners": 2, "pools": 1, "flavor": "small"}`,
			unannounced: counts, want: true,
		},
		"a difference in one member that is not unannounced is no refresh": {
			observed:    map[string]any{"listeners": 3, "flavor": "large"},
			stored:      `{"listeners": 2, "flavor": "small"}`,
			unannounced: counts, want: false,
		},
		"a member only the observation holds differs": {
			observed:    map[string]any{"listeners": 2, "flavor": "small"},
			stored:      `{"listeners": 2}`,
			unannounced: counts, want: false,
		},
		"a member only the row holds differs": {
			observed:    map[string]any{"listeners": 2},
			stored:      `{"listeners": 2, "flavor": "small"}`,
			unannounced: counts, want: false,
		},
		"an unannounced member only one side holds is a refresh": {
			observed:    map[string]any{"listeners": 2, "pools": 1},
			stored:      `{"listeners": 2}`,
			unannounced: counts, want: true,
		},
		"an unannounced member only the row holds is a refresh": {
			observed:    map[string]any{"listeners": 2},
			stored:      `{"listeners": 2, "pools": 1}`,
			unannounced: counts, want: true,
		},
		"an introduced member the row does not hold is a refresh": {
			observed:   map[string]any{"vcpus": 1, "image_id": "A"},
			stored:     `{"vcpus": 1}`,
			introduced: image, want: true,
		},
		"an introduced member whose value changed is no refresh": {
			observed:   map[string]any{"vcpus": 1, "image_id": "B"},
			stored:     `{"vcpus": 1, "image_id": "A"}`,
			introduced: image, want: false,
		},
		"an introduced member the observation dropped is no refresh": {
			observed:   map[string]any{"vcpus": 1},
			stored:     `{"vcpus": 1, "image_id": "A"}`,
			introduced: image, want: false,
		},
		"a member the row does not hold differs unless it is introduced": {
			observed:   map[string]any{"vcpus": 1, "flavor": "small", "image_id": "A"},
			stored:     `{"vcpus": 1}`,
			introduced: image, want: false,
		},
		// A lost create followed by an event that carries no size leaves the row
		// without members. The size the sync then books makes up for that event.
		"a row without members is no refresh of a whole size": {
			observed:   map[string]any{"vcpus": 1, "flavor": "small", "image_id": "A"},
			stored:     `{}`,
			introduced: image, want: false,
		},
		"a stored null reads as a size without members": {
			observed: map[string]any{"listeners": 2}, stored: `null`,
			unannounced: counts, want: true,
		},
		"a stored null against a member that is not unannounced is no refresh": {
			observed: map[string]any{"flavor": "small"}, stored: `null`,
			unannounced: counts, want: false,
		},
		"a stored document that is not an object makes no refresh": {
			observed: map[string]any{"listeners": 2}, stored: `[1]`,
			unannounced: counts, want: false,
		},
		"an int and the JSON number it is stored as are one value": {
			observed:    map[string]any{"listeners": 3, "size_gb": 10},
			stored:      `{"listeners": 2, "size_gb": 10}`,
			unannounced: counts, want: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := refreshOnly(tc.observed, []byte(tc.stored), tc.unannounced, tc.introduced)
			if err != nil {
				t.Fatalf("refreshOnly() error = %v, want nil", err)
			}
			if got != tc.want {
				t.Errorf("refreshOnly() = %t, want %t", got, tc.want)
			}
		})
	}

	t.Run("empty lists decode nothing", func(t *testing.T) {
		// The stored document does not parse, so a nil error says the function
		// answered before it decoded anything.
		got, err := refreshOnly(map[string]any{"listeners": 3}, []byte(`{`), nil, nil)
		if err != nil || got {
			t.Errorf("refreshOnly() = %t, %v, want false, nil", got, err)
		}
	})

	for name, lists := range map[string][2][]string{
		"with unannounced members": {counts, nil},
		"with introduced members":  {nil, image},
	} {
		t.Run("a stored document that does not parse is an error "+name, func(t *testing.T) {
			_, err := refreshOnly(map[string]any{"listeners": 3}, []byte(`{`), lists[0], lists[1])

			const prefix = "decoding the stored size:"
			if err == nil || !strings.HasPrefix(err.Error(), prefix) {
				t.Fatalf("refreshOnly() error = %v, want one starting %q", err, prefix)
			}
			var syntax *json.SyntaxError
			if !errors.As(err, &syntax) {
				t.Errorf("refreshOnly() error = %v, want a *json.SyntaxError in its chain", err)
			}
		})
	}

	t.Run("an observed member JSON cannot hold is an error", func(t *testing.T) {
		_, err := refreshOnly(map[string]any{"listeners": make(chan int)}, []byte(`{}`), counts, nil)

		const prefix = "marshaling the observed size:"
		if err == nil || !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("refreshOnly() error = %v, want one starting %q", err, prefix)
		}
	})
}

// TestDiffMovesAResourceBetweenTypes holds the diff to booking a resource the
// platform reports under another type than the projection holds it under once:
// one create and one delete at one instant, or neither.
func TestDiffMovesAResourceBetweenTypes(t *testing.T) {
	const (
		instance  = "instance"
		bareMetal = "baremetal_server"
		server    = "server-1"
	)
	var (
		at       = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		booted   = at.Add(-40 * 24 * time.Hour)
		lastSeen = at.Add(-time.Hour)
		size     = map[string]any{"vcpus": 64, "flavor": "bm1.gpu", "type": "bm1.gpu"}
		both     = map[string]bool{instance: true, bareMetal: true}
	)
	row := func(resourceType, state string, lastEvent time.Time) sqlcgen.ListCurrentResourcesByCloudRow {
		return sqlcgen.ListCurrentResourcesByCloudRow{
			ResourceType: resourceType, ResourceID: server, ProjectID: "owner-of-" + resourceType, State: state,
			Size: []byte(`{"vcpus": 64, "flavor": "bm1.gpu"}`), LastEventAt: pgtype.Timestamptz{Time: lastEvent, Valid: true},
		}
	}
	observed := func(resourceType string, edit func(*ObservedResource)) ObservedResource {
		obs := ObservedResource{
			ResourceType: resourceType, ResourceID: server, ProjectID: "project-now", State: "active",
			Size: size, CreatedAt: &booted,
		}
		if edit != nil {
			edit(&obs)
		}
		return obs
	}
	// booking is one correction as the cases compare it.
	type booking struct {
		eventType, resourceType, projectID string
		at                                 time.Time
	}
	pair := func(from, to string, ts time.Time) []booking {
		return []booking{
			{"sync.create", to, "project-now", ts},
			{"sync.delete", from, "owner-of-" + from, ts},
		}
	}

	for name, tc := range map[string]struct {
		rows       []sqlcgen.ListCurrentResourcesByCloudRow
		observed   []ObservedResource
		enumerated map[string]bool
		// unruled says that the run could not store the type rules of the cloud.
		unruled  bool
		settle   time.Duration
		want     []booking
		deferred Deferred
	}{
		"a live row of the other type makes a pair at poll time": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", lastSeen)},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want:       pair(instance, bareMetal, at),
		},
		"the move goes the other way as well": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(bareMetal, "active", lastSeen)},
			observed:   []ObservedResource{observed(instance, nil)},
			enumerated: both,
			want:       pair(bareMetal, instance, at),
		},
		"a deleted row of the other type dates the create at poll time": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, stateDeleted, lastSeen)},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want:       []booking{{"sync.create", bareMetal, "project-now", at}},
		},
		"no row of another type leaves the create at the platform's instant": {
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want:       []booking{{"sync.create", bareMetal, "project-now", booted}},
		},
		"an event of the other row after the poll moves both past it": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", at.Add(time.Minute))},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want:       pair(instance, bareMetal, at.Add(time.Minute+time.Microsecond)),
		},
		"a later delete held under the observed type moves both past it": {
			rows: []sqlcgen.ListCurrentResourcesByCloudRow{
				row(instance, "active", at.Add(time.Minute)),
				row(bareMetal, stateDeleted, at.Add(time.Hour)),
			},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want:       pair(instance, bareMetal, at.Add(time.Hour+time.Microsecond)),
		},
		"a recent event of the other row defers both once": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", at.Add(-time.Minute))},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both, settle: 5 * time.Minute,
			deferred: Deferred{Recent: 1},
		},
		"a resource in transition defers both once": {
			rows: []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", at.Add(-time.Minute))},
			observed: []ObservedResource{
				observed(bareMetal, func(o *ObservedResource) { o.Transitional = true }),
			},
			enumerated: both, settle: 5 * time.Minute,
			deferred: Deferred{Transitional: 1},
		},
		"a type that stayed incomplete holds the pair back": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", lastSeen)},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: map[string]bool{bareMetal: true, instance: false},
			deferred:   Deferred{Recent: 1},
		},
		"type rules the run could not store hold the pair back": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", lastSeen)},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both, unruled: true,
			deferred: Deferred{Recent: 1},
		},
		"type rules the run could not store hold the move back to an instance back": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(bareMetal, "active", lastSeen)},
			observed:   []ObservedResource{observed(instance, nil)},
			enumerated: both, unruled: true,
			deferred: Deferred{Recent: 1},
		},
		"type rules the run could not store hold a create that needs one back": {
			observed: []ObservedResource{
				observed(bareMetal, func(o *ObservedResource) { o.TypeRule = &TypeRule{Becomes: bareMetal} }),
			},
			enumerated: both, unruled: true,
			deferred: Deferred{Recent: 1},
		},
		"type rules the run could not store cost no other create": {
			observed:   []ObservedResource{observed(instance, nil)},
			enumerated: both, unruled: true,
			want: []booking{{"sync.create", instance, "project-now", booted}},
		},
		"a row of a type the adapter does not list moves nothing": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row("licence", "active", lastSeen)},
			observed:   []ObservedResource{observed(instance, nil)},
			enumerated: both,
			want:       []booking{{"sync.create", instance, "project-now", booted}},
		},
		"a server live under both types loses the row the platform does not name": {
			rows: []sqlcgen.ListCurrentResourcesByCloudRow{
				row(instance, "active", lastSeen),
				row(bareMetal, "active", lastSeen),
			},
			observed: []ObservedResource{observed(instance, func(o *ObservedResource) {
				o.ProjectID = "owner-of-" + instance
				o.Size = map[string]any{"vcpus": 64, "flavor": "bm1.gpu"}
			})},
			enumerated: both,
			want:       []booking{{"sync.delete", bareMetal, "owner-of-" + bareMetal, at}},
		},
		"an observation without a size holds the pair back": {
			rows:       []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", lastSeen)},
			observed:   []ObservedResource{observed(bareMetal, func(o *ObservedResource) { o.Size = nil })},
			enumerated: both,
			deferred:   Deferred{Recent: 1},
		},
		"a row the observation names under both types is no pair": {
			rows: []sqlcgen.ListCurrentResourcesByCloudRow{row(instance, "active", lastSeen)},
			observed: []ObservedResource{
				observed(bareMetal, nil),
				{ResourceType: instance, ResourceID: server, DeletedAt: &lastSeen},
			},
			enumerated: both,
			want: []booking{
				{"sync.create", bareMetal, "project-now", at},
				{"sync.delete", instance, "owner-of-" + instance, lastSeen},
			},
		},
		"another resource's row is left to the absence pass": {
			rows: []sqlcgen.ListCurrentResourcesByCloudRow{func() sqlcgen.ListCurrentResourcesByCloudRow {
				other := row(instance, "active", lastSeen)
				other.ResourceID = "server-2"
				return other
			}()},
			observed:   []ObservedResource{observed(bareMetal, nil)},
			enumerated: both,
			want: []booking{
				{"sync.create", bareMetal, "project-now", booted},
				{"sync.delete", instance, "owner-of-" + instance, at},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			inventory := map[resourceKey]ObservedResource{}
			for _, obs := range tc.observed {
				inventory[resourceKey{ResourceType: obs.ResourceType, ResourceID: obs.ResourceID}] = obs
			}

			found, err := diff("run-1", CloudConfig{Cloud: "os-move", Platform: "openstack"},
				inventory, tc.rows, tc.enumerated, !tc.unruled, func() time.Time { return at }, at, tc.settle)
			if err != nil {
				t.Fatalf("diff() error = %v, want nil", err)
			}

			// The delete of a move is listed behind the create it is booked with.
			var events []event.Event
			for _, e := range found.events {
				events = append(events, e)
				if left, ok := found.leaving[e.EventID]; ok {
					events = append(events, left)
				}
			}
			var got []booking
			for _, e := range events {
				got = append(got, booking{e.EventType, e.ResourceType, e.ProjectID, e.Timestamp})
				if want := (event.PayloadEnvelope{}); e.EventType == "sync.delete" && !reflect.DeepEqual(e.Payload, want) {
					t.Errorf("the delete carries the payload %+v, want none", e.Payload)
				}
				if e.EventType == "sync.create" && !reflect.DeepEqual(e.Payload.Size, size) {
					t.Errorf("the create carries the size %v, want %v", e.Payload.Size, size)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("diff() booked %+v, want %+v", got, tc.want)
			}
			if found.deferred != tc.deferred {
				t.Errorf("diff() deferred %+v, want %+v", found.deferred, tc.deferred)
			}
			if len(found.refreshes) != 0 {
				t.Errorf("diff() counted %v as refreshes, want none", found.refreshes)
			}
		})
	}
}

// TestDiffBooksADailySizeOncePerUTCDay holds the refresh of a measured size to
// one per UTC day. Every case runs with the settle window on: a refresh the day
// has no room for is counted nowhere, the deferred count included, and with the
// window off the order of the two rules would not show.
func TestDiffBooksADailySizeOncePerUTCDay(t *testing.T) {
	const (
		bucket = "bucket"
		assets = "tenant-1/assets"
		owner  = "project-now"
	)
	var (
		midnight = time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
		noon     = midnight.Add(-12 * time.Hour)
		newYork  = time.FixedZone("UTC-5", -5*60*60)
		tokyo    = time.FixedZone("UTC+9", 9*60*60)
	)
	grown := func(edit func(*ObservedResource)) ObservedResource {
		obs := ObservedResource{
			ResourceType: bucket, ResourceID: assets, ProjectID: owner, State: "active",
			Size: map[string]any{"size_gb": 12.5}, Unannounced: []string{"size_gb"}, DailySize: true,
		}
		if edit != nil {
			edit(&obs)
		}
		return obs
	}

	for name, tc := range map[string]struct {
		lastEvent time.Time
		at        time.Time
		observed  ObservedResource
		// want is the instant the update is dated at, and nil where the run books
		// none.
		want    *time.Time
		refresh bool
		// deferred is what the settle window holds back, which is never a refresh
		// the day has no room for.
		deferred Deferred
	}{
		"a day that holds an event gets no refresh": {
			lastEvent: noon.Add(-2 * time.Hour), at: noon, observed: grown(nil),
		},
		"a refresh the day has no room for is not deferred": {
			lastEvent: noon.Add(-10 * time.Second), at: noon, observed: grown(nil),
		},
		"the last instant of the day is still the day": {
			lastEvent: noon, at: midnight.Add(-time.Microsecond), observed: grown(nil),
		},
		"the first instant of the next day is another day": {
			lastEvent: noon, at: midnight, observed: grown(nil),
			want: &midnight, refresh: true,
		},
		"a new day inside the settle window waits like any correction": {
			lastEvent: midnight.Add(-10 * time.Second), at: midnight.Add(10 * time.Second), observed: grown(nil),
			deferred: Deferred{Recent: 1},
		},
		"an unchanged size on a new day books nothing": {
			lastEvent: noon.Add(-24 * time.Hour), at: noon,
			observed: grown(func(o *ObservedResource) { o.Size = map[string]any{"size_gb": 10} }),
		},
		"a row whose instant reads as the day before in its zone is of the UTC day": {
			lastEvent: midnight.Add(-23 * time.Hour).In(newYork), at: noon, observed: grown(nil),
		},
		"a row whose instant reads as the same day in its zone is of the UTC day before": {
			lastEvent: midnight.Add(-25 * time.Hour).In(tokyo), at: noon, observed: grown(nil),
			want: &noon, refresh: true,
		},
		"a row dated tomorrow leaves today and tomorrow without a refresh": {
			lastEvent: noon.Add(24 * time.Hour), at: noon, observed: grown(nil),
		},
		"a change of the owner is booked on a day that holds an event": {
			lastEvent: noon.Add(-2 * time.Hour), at: noon,
			observed: grown(func(o *ObservedResource) { o.ProjectID = "project-next" }),
			want:     &noon,
		},
		"a change of the state is booked on a day that holds an event": {
			lastEvent: noon.Add(-2 * time.Hour), at: noon,
			observed: grown(func(o *ObservedResource) { o.State = "suspended" }),
			want:     &noon,
		},
		"a size an event carries is booked on a day that holds an event": {
			lastEvent: noon.Add(-2 * time.Hour), at: noon,
			observed: grown(func(o *ObservedResource) { o.Unannounced = nil }),
			want:     &noon,
		},
		"a size that is no daily measurement is refreshed on a day that holds an event": {
			lastEvent: noon.Add(-2 * time.Hour), at: noon,
			observed: grown(func(o *ObservedResource) { o.DailySize = false }),
			want:     &noon, refresh: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			key := resourceKey{ResourceType: bucket, ResourceID: assets}
			found, err := diff("run-1", CloudConfig{Cloud: "os-daily", Platform: "openstack"},
				map[resourceKey]ObservedResource{key: tc.observed},
				[]sqlcgen.ListCurrentResourcesByCloudRow{{
					ResourceType: bucket, ResourceID: assets, ProjectID: owner, State: "active",
					Size: []byte(`{"size_gb": 10}`), LastEventAt: pgtype.Timestamptz{Time: tc.lastEvent, Valid: true},
				}},
				map[string]bool{bucket: true}, true, func() time.Time { return tc.at }, tc.at, time.Minute)
			if err != nil {
				t.Fatalf("diff() error = %v, want nil", err)
			}

			if found.deferred != tc.deferred {
				t.Errorf("diff() deferred %+v, want %+v", found.deferred, tc.deferred)
			}
			if tc.want == nil {
				if len(found.events) != 0 {
					t.Errorf("diff() booked %+v, want nothing", found.events)
				}
				return
			}
			if len(found.events) != 1 {
				t.Fatalf("diff() booked %+v, want one update", found.events)
			}
			update := found.events[0]
			if update.EventType != "sync.update" || !update.Timestamp.Equal(*tc.want) {
				t.Errorf("diff() booked %s at %s, want sync.update at %s", update.EventType, update.Timestamp, tc.want)
			}
			if !reflect.DeepEqual(update.Payload.Size, tc.observed.Size) {
				t.Errorf("the update carries the size %v, want the observed %v", update.Payload.Size, tc.observed.Size)
			}
			if got := found.refreshes[update.EventID]; got != tc.refresh {
				t.Errorf("diff() counts the update as a refresh = %t, want %t", got, tc.refresh)
			}
		})
	}
}

// TestUnobserved holds the ids a run asks its adapter to confirm to the live
// rows of one type the observation does not name.
func TestUnobserved(t *testing.T) {
	const bucket = "bucket"
	gone := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	row := func(resourceType, id, state string) sqlcgen.ListCurrentResourcesByCloudRow {
		return sqlcgen.ListCurrentResourcesByCloudRow{ResourceType: resourceType, ResourceID: id, State: state}
	}
	rows := []sqlcgen.ListCurrentResourcesByCloudRow{
		row(bucket, "t/missing-b", "active"),
		row(bucket, "t/named", "active"),
		row(bucket, "t/named-as-deleted", "active"),
		row(bucket, "t/ended", stateDeleted),
		row("share", "t/missing-of-another-type", "available"),
		row(bucket, "t/named-under-another-type", "active"),
		row(bucket, "t/missing-a", "active"),
	}
	observed := map[resourceKey]ObservedResource{
		{ResourceType: bucket, ResourceID: "t/named"}:                     {},
		{ResourceType: bucket, ResourceID: "t/named-as-deleted"}:          {DeletedAt: &gone},
		{ResourceType: "share", ResourceID: "t/named-under-another-type"}: {},
	}

	want := []string{"t/missing-a", "t/missing-b", "t/named-under-another-type"}
	if got := unobserved(bucket, rows, observed); !reflect.DeepEqual(got, want) {
		t.Errorf("unobserved() = %v, want %v", got, want)
	}
	if got := unobserved("volume", rows, observed); len(got) != 0 {
		t.Errorf("unobserved() of a type without a row = %v, want none", got)
	}
}
