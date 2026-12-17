package timeline_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/timeline"
)

var (
	t0 = time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	t1 = time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)
	t2 = time.Date(2026, time.March, 3, 0, 0, 0, 0, time.UTC)
)

type option func(*event.Stored)

func withState(state string) option {
	return func(s *event.Stored) { s.Payload.State = &state }
}

func withSize(size map[string]any) option {
	return func(s *event.Stored) { s.Payload.Size = size }
}

// withApplication reports the application an event names. The empty string is a
// resource without the tag, where leaving the option out is an event that names
// no application at all.
func withApplication(value string) option {
	return func(s *event.Stored) { s.Payload.Application = &value }
}

func withProject(id string) option {
	return func(s *event.Stored) { s.ProjectID = id }
}

func withReceivedAt(ts time.Time) option {
	return func(s *event.Stored) { s.ReceivedAt = ts }
}

// ev builds a stored event. Defaults keep each test to the one dimension it
// exercises: same project, receipt at the event time.
func ev(id, eventType string, ts time.Time, opts ...option) event.Stored {
	s := event.Stored{
		Event: event.Event{
			EventID:      id,
			Timestamp:    ts,
			EventType:    eventType,
			Platform:     "openstack",
			Cloud:        "os-prod-eu1",
			ResourceType: "instance",
			ResourceID:   "i-1",
			ProjectID:    "p-1",
			Source:       event.SourceCollector,
		},
		ReceivedAt: ts,
	}
	for _, opt := range opts {
		opt(&s)
	}
	return s
}

func TestBuildEmptyHistory(t *testing.T) {
	tests := []struct {
		name   string
		events []event.Stored
	}{
		{name: "nil", events: nil},
		{name: "empty slice", events: []event.Stored{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := timeline.Build(tc.events)

			if len(got.Intervals) != 0 {
				t.Errorf("Intervals = %v, want none", got.Intervals)
			}
			if got.CreatedAt != nil {
				t.Errorf("CreatedAt = %v, want nil", got.CreatedAt)
			}
			if got.DeletedAt != nil {
				t.Errorf("DeletedAt = %v, want nil", got.DeletedAt)
			}
			if len(got.Warnings) != 0 {
				t.Errorf("Warnings = %v, want none", got.Warnings)
			}
		})
	}
}

func TestBuildSingleCreateStaysOpen(t *testing.T) {
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 4})),
	})

	if len(got.Intervals) != 1 {
		t.Fatalf("got %d intervals, want 1: %+v", len(got.Intervals), got.Intervals)
	}
	if got.Intervals[0].End != nil {
		t.Errorf("End = %v, want nil for a live resource", got.Intervals[0].End)
	}
	if !got.Intervals[0].Start.Equal(t0) {
		t.Errorf("Start = %v, want %v", got.Intervals[0].Start, t0)
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(t0) {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, t0)
	}
}

func TestBuildCreateThenDelete(t *testing.T) {
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 4})),
		ev("e2", "compute.instance.delete.end", t1),
	})

	if len(got.Intervals) != 1 {
		t.Fatalf("got %d intervals, want 1: %+v", len(got.Intervals), got.Intervals)
	}
	if got.Intervals[0].End == nil || !got.Intervals[0].End.Equal(t1) {
		t.Errorf("End = %v, want %v", got.Intervals[0].End, t1)
	}
	if got.DeletedAt == nil || !got.DeletedAt.Equal(t1) {
		t.Errorf("DeletedAt = %v, want %v", got.DeletedAt, t1)
	}
	// A deleted resource accrues nothing, so the delete opens no interval.
	for _, interval := range got.Intervals {
		if interval.State == "deleted" {
			t.Errorf("found an interval in state deleted: %+v", interval)
		}
	}
}

func TestBuildCreateResizeDelete(t *testing.T) {
	small := map[string]any{"vcpus": 2}
	large := map[string]any{"vcpus": 4}

	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(small)),
		ev("e2", "compute.instance.resize.end", t1, withState("active"), withSize(large)),
		ev("e3", "compute.instance.delete.end", t2),
	})

	if len(got.Intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %+v", len(got.Intervals), got.Intervals)
	}
	if got.Intervals[0].End == nil || !got.Intervals[0].End.Equal(t1) {
		t.Errorf("first interval End = %v, want the resize timestamp %v", got.Intervals[0].End, t1)
	}
	if !got.Intervals[1].Start.Equal(t1) {
		t.Errorf("second interval Start = %v, want the resize timestamp %v", got.Intervals[1].Start, t1)
	}
	if !reflect.DeepEqual(got.Intervals[0].Size, small) {
		t.Errorf("first interval Size = %v, want %v", got.Intervals[0].Size, small)
	}
	if !reflect.DeepEqual(got.Intervals[1].Size, large) {
		t.Errorf("second interval Size = %v, want %v", got.Intervals[1].Size, large)
	}
}

func TestBuildResizeToAnEqualSizeIsNotBillable(t *testing.T) {
	// Deep equality, not identity: a second map with the same contents is the
	// same size and must not split the interval.
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 2})),
		ev("e2", "compute.instance.resize.end", t1, withState("active"), withSize(map[string]any{"vcpus": 2})),
	})

	if len(got.Intervals) != 1 {
		t.Fatalf("got %d intervals, want 1: %+v", len(got.Intervals), got.Intervals)
	}
}

func TestBuildOrdersEqualTimestampsByReceivedAt(t *testing.T) {
	early := t1.Add(-time.Hour)
	late := t1.Add(time.Hour)

	// Both changes carry the same event timestamp; the receipt order decides
	// which state the resource ends in.
	got := timeline.Build([]event.Stored{
		ev("e3", "compute.instance.power_on.end", t1, withState("second"), withReceivedAt(late)),
		ev("e2", "compute.instance.power_off.end", t1, withState("first"), withReceivedAt(early)),
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 2})),
	})

	last := got.Intervals[len(got.Intervals)-1]
	if last.State != "second" {
		t.Errorf("final state = %q, want %q (received_at breaks the tie)", last.State, "second")
	}
}

func TestBuildOrdersEqualTimestampsAndReceiptsByEventID(t *testing.T) {
	// Same timestamp and same receipt: only the event id is left to order by.
	got := timeline.Build([]event.Stored{
		ev("e-b", "compute.instance.power_on.end", t1, withState("second")),
		ev("e-a", "compute.instance.power_off.end", t1, withState("first")),
		ev("e-0", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 2})),
	})

	last := got.Intervals[len(got.Intervals)-1]
	if last.State != "second" {
		t.Errorf("final state = %q, want %q (event_id breaks the tie)", last.State, "second")
	}
}

func TestBuildIgnoresNonBillableEvent(t *testing.T) {
	size := map[string]any{"vcpus": 2}

	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size)),
		// Same state, same size, same project: nothing billable changed.
		ev("e2", "compute.instance.metadata.update.end", t1, withState("active"), withSize(size)),
	})

	if len(got.Intervals) != 1 {
		t.Fatalf("got %d intervals, want 1: %+v", len(got.Intervals), got.Intervals)
	}
	if got.Intervals[0].End != nil {
		t.Errorf("End = %v, want nil: a no-op event must not close the interval", got.Intervals[0].End)
	}
}

func TestBuildDropsZeroLengthIntervals(t *testing.T) {
	// Two billable changes at one instant leave an interval of no duration
	// between them, which bills nothing and must not appear.
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 2})),
		ev("e2", "compute.instance.power_off.end", t1, withState("shutoff"), withReceivedAt(t1)),
		ev("e3", "compute.instance.power_on.end", t1, withState("active"), withReceivedAt(t1.Add(time.Second))),
	})

	for _, interval := range got.Intervals {
		if interval.End != nil && !interval.End.After(interval.Start) {
			t.Errorf("zero-length interval survived: %+v", interval)
		}
	}
	if len(got.Intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %+v", len(got.Intervals), got.Intervals)
	}
}

func TestBuildProjectTransferSplitsInterval(t *testing.T) {
	size := map[string]any{"vcpus": 2}

	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size)),
		ev("e2", "volume.transfer.accept.end", t1, withState("active"), withSize(size), withProject("p-2")),
	})

	if len(got.Intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %+v", len(got.Intervals), got.Intervals)
	}
	if got.Intervals[0].ProjectID != "p-1" || got.Intervals[1].ProjectID != "p-2" {
		t.Errorf("project ids = %q then %q, want p-1 then p-2",
			got.Intervals[0].ProjectID, got.Intervals[1].ProjectID)
	}
}

func TestBuildApplicationChangeSplitsInterval(t *testing.T) {
	size := map[string]any{"vcpus": 2}

	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size), withApplication("billing")),
		// The application is the one member the update carries, so nothing else
		// can be what splits the interval.
		ev("e2", "sync.update", t1, withApplication("shop")),
	})

	if len(got.Intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %+v", len(got.Intervals), got.Intervals)
	}
	first, second := got.Intervals[0], got.Intervals[1]
	if first.Application != "billing" || second.Application != "shop" {
		t.Errorf("applications = %q then %q, want billing then shop", first.Application, second.Application)
	}
	if !first.Start.Equal(t0) || first.End == nil || !first.End.Equal(t1) {
		t.Errorf("first interval = [%v, %v), want it closed at the timestamp of the change, [%v, %v)",
			first.Start, first.End, t0, t1)
	}
	if !second.Start.Equal(t1) || second.End != nil {
		t.Errorf("second interval = [%v, %v), want it open from the change at %v", second.Start, second.End, t1)
	}
	for i, interval := range got.Intervals {
		if interval.State != "active" || interval.ProjectID != "p-1" || !reflect.DeepEqual(interval.Size, size) {
			t.Errorf("interval %d = %+v, want the state, size and project of the create", i, interval)
		}
	}
}

func TestBuildCarriesTheApplication(t *testing.T) {
	small := map[string]any{"vcpus": 2}
	large := map[string]any{"vcpus": 4}
	create := ev("e1", "compute.instance.create.end", t0,
		withState("active"), withSize(small), withApplication("billing"))

	tests := []struct {
		name string
		// later is the history after the create that names billing.
		later []event.Stored
		// want is the application of every interval, in order.
		want []string
	}{
		{
			name:  "an event without the member does not split",
			later: []event.Stored{ev("e2", "compute.instance.metadata.update.end", t1, withState("active"))},
			want:  []string{"billing"},
		},
		{
			name:  "an event repeating the value does not split",
			later: []event.Stored{ev("e2", "sync.update", t1, withApplication("billing"))},
			want:  []string{"billing"},
		},
		{
			name:  "a resize that names none keeps it",
			later: []event.Stored{ev("e2", "compute.instance.resize.end", t1, withSize(large))},
			want:  []string{"billing", "billing"},
		},
		{
			name:  "a transfer that names none keeps it",
			later: []event.Stored{ev("e2", "volume.transfer.accept.end", t1, withProject("p-2"))},
			want:  []string{"billing", "billing"},
		},
		{
			name: "a create after a delete keeps it",
			later: []event.Stored{
				ev("e2", "compute.instance.delete.end", t1),
				ev("e3", "compute.instance.create.end", t2, withState("active"), withSize(small)),
			},
			want: []string{"billing", "billing"},
		},
		// A delete opens no interval, so nothing it carries describes one: not
		// the interval it closes, and not the one a later create opens.
		{
			name: "a delete that names another does not change it",
			later: []event.Stored{
				ev("e2", "compute.instance.delete.end", t1, withApplication("shop")),
				ev("e3", "compute.instance.create.end", t2, withState("active"), withSize(small)),
			},
			want: []string{"billing", "billing"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := timeline.Build(append([]event.Stored{create}, tc.later...))

			if names := applications(got); !slices.Equal(names, tc.want) {
				t.Errorf("applications = %q, want %q: %+v", names, tc.want, got.Intervals)
			}
		})
	}
}

func TestBuildWithoutApplication(t *testing.T) {
	size := map[string]any{"vcpus": 2}

	tests := []struct {
		name   string
		events []event.Stored
		// want is the application of every interval, in order.
		want []string
	}{
		{
			name: "a history that never names one",
			events: []event.Stored{
				ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size)),
				ev("e2", "compute.instance.power_off.end", t1, withState("shutoff")),
				ev("e3", "compute.instance.delete.end", t2),
				ev("e4", "compute.instance.create.end", t2.Add(time.Hour), withState("active"), withSize(size)),
			},
			want: []string{"untagged", "untagged", "untagged"},
		},
		// The tag is missing in both, once because nobody looked and once because
		// the resource has none, and both are one name.
		{
			name: "an empty value after events that name none",
			events: []event.Stored{
				ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size)),
				ev("e2", "sync.update", t1, withApplication("")),
			},
			want: []string{"untagged"},
		},
		{
			name: "an empty value after a value",
			events: []event.Stored{
				ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size), withApplication("billing")),
				ev("e2", "sync.update", t1, withApplication("")),
			},
			want: []string{"billing", "untagged"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := timeline.Build(tc.events)

			if names := applications(got); !slices.Equal(names, tc.want) {
				t.Errorf("applications = %q, want %q: %+v", names, tc.want, got.Intervals)
			}
		})
	}
}

// applications is the application of every interval of tl, in order.
func applications(tl timeline.Timeline) []string {
	names := make([]string, 0, len(tl.Intervals))
	for _, interval := range tl.Intervals {
		names = append(names, interval.Application)
	}
	return names
}

func TestBuildHistoryStartingWithoutCreate(t *testing.T) {
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.power_off.end", t0, withState("shutoff"), withSize(map[string]any{"vcpus": 2})),
	})

	if len(got.Intervals) != 1 {
		t.Fatalf("got %d intervals, want 1: %+v", len(got.Intervals), got.Intervals)
	}
	if !got.Intervals[0].Start.Equal(t0) {
		t.Errorf("Start = %v, want the first event %v", got.Intervals[0].Start, t0)
	}
	if got.CreatedAt != nil {
		t.Errorf("CreatedAt = %v, want nil: the create was never seen", got.CreatedAt)
	}
	if !slices.Contains(got.Warnings, timeline.WarningHistoryStartsWithoutCreate) {
		t.Errorf("Warnings = %v, want %q", got.Warnings, timeline.WarningHistoryStartsWithoutCreate)
	}
}

func TestBuildLoneDelete(t *testing.T) {
	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.delete.end", t1),
	})

	if len(got.Intervals) != 0 {
		t.Errorf("Intervals = %+v, want none", got.Intervals)
	}
	if got.DeletedAt == nil || !got.DeletedAt.Equal(t1) {
		t.Errorf("DeletedAt = %v, want %v", got.DeletedAt, t1)
	}
	if !slices.Contains(got.Warnings, timeline.WarningHistoryStartsWithoutCreate) {
		t.Errorf("Warnings = %v, want %q", got.Warnings, timeline.WarningHistoryStartsWithoutCreate)
	}
}

func TestBuildCreateAfterDeleteStartsASecondLife(t *testing.T) {
	size := map[string]any{"vcpus": 2}

	got := timeline.Build([]event.Stored{
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(size)),
		ev("e2", "compute.instance.delete.end", t1),
		ev("e3", "compute.instance.create.end", t2, withState("active"), withSize(size)),
	})

	// The resource is back, so the delete it superseded is history rather than
	// what the timeline reports. A fold that kept it would tell the projection's
	// replay path that a resource its incremental path holds live is deleted.
	if got.DeletedAt != nil {
		t.Errorf("DeletedAt = %v, want nil: the resource came back at %v", got.DeletedAt, t2)
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(t0) {
		t.Errorf("CreatedAt = %v, want the first create %v", got.CreatedAt, t0)
	}
	if len(got.Intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %+v", len(got.Intervals), got.Intervals)
	}
	if !got.Intervals[1].Start.Equal(t2) || got.Intervals[1].End != nil {
		t.Errorf("second interval = %+v, want one open from the second create %v",
			got.Intervals[1], t2)
	}
}

func TestBuildDoesNotMutateInput(t *testing.T) {
	events := []event.Stored{
		ev("e2", "compute.instance.delete.end", t1),
		ev("e1", "compute.instance.create.end", t0, withState("active"), withSize(map[string]any{"vcpus": 2})),
	}

	timeline.Build(events)

	if events[0].EventID != "e2" {
		t.Errorf("Build sorted the caller's slice in place: %q is first", events[0].EventID)
	}
}
