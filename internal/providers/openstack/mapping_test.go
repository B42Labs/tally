package openstack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/ids"
	"github.com/b42labs/tally/internal/core/testkit"
)

// goldenCloud is the cloud the golden events were written for.
const goldenCloud = "os-dev"

// notify builds a parsed notification carrying the members the mapping reads, so
// a test states only what it varies. The context ids are empty, which leaves the
// payload as the only project a case does not set them in on purpose.
func notify(eventType string, payload map[string]any) Notification {
	return Notification{
		MessageID: "0d1c2b3a-4958-4677-8695-a4b3c2d1e0f9",
		EventType: eventType,
		Timestamp: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
		Payload:   payload,
	}
}

// canonicalJSON re-encodes a document so that two of them compare equal unless
// they differ in content: Go sorts the keys of a map on the way out, and
// decoding the numbers as literals keeps 0.5 the value it was written as instead
// of turning it into a float that renders differently.
func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("re-encoding %s: %v", raw, err)
	}
	return string(encoded)
}

// TestMapNotificationMatchesGoldenEvents runs every captured notification
// through the mapping and holds the result against the event it is expected to
// become, byte for byte. A fixture with no expected event is one the table is
// meant to skip.
func TestMapNotificationMatchesGoldenEvents(t *testing.T) {
	notificationDir := filepath.Join("testdata", "golden", "notifications")
	eventDir := filepath.Join("testdata", "golden", "events")

	fixtures, err := filepath.Glob(filepath.Join(notificationDir, "*.json"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(fixtures) == 0 {
		t.Fatalf("no notification fixtures in %s", notificationDir)
	}

	for _, fixture := range fixtures {
		name := filepath.Base(fixture)
		t.Run(name, func(t *testing.T) {
			body, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatalf("reading the notification: %v", err)
			}
			parsed, err := ParseEnvelope(body)
			if err != nil {
				t.Fatalf("ParseEnvelope() error = %v, want nil", err)
			}
			got, ok := MapNotification(parsed, goldenCloud)

			want, err := os.ReadFile(filepath.Join(eventDir, name))
			if errors.Is(err, fs.ErrNotExist) {
				if ok {
					t.Fatalf("MapNotification() ok = true, want false: %s has no expected event", name)
				}
				return
			}
			if err != nil {
				t.Fatalf("reading the expected event: %v", err)
			}
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("encoding the event: %v", err)
			}
			if gotJSON, wantJSON := canonicalJSON(t, raw), canonicalJSON(t, want); gotJSON != wantJSON {
				t.Errorf("event = %s, want %s", gotJSON, wantJSON)
			}
			testkit.AssertValidEvent(t, raw)
		})
	}

	t.Run("every expected event has a notification producing it", func(t *testing.T) {
		expected, err := filepath.Glob(filepath.Join(eventDir, "*.json"))
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		for _, path := range expected {
			name := filepath.Base(path)
			if _, err := os.Stat(filepath.Join(notificationDir, name)); err != nil {
				t.Errorf("%s expects an event no fixture produces: %v", name, err)
			}
		}
	})
}

// TestVMStateNormalizesNovaStates covers the map the reconciliation adapter
// shares, including the states it has no entry for: those are the cloud's own
// vocabulary and are recorded as they arrived.
func TestVMStateNormalizesNovaStates(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{name: "active stays active", payload: map[string]any{"state": "active"}, want: "active"},
		{name: "stopped becomes shutoff", payload: map[string]any{"state": "stopped"}, want: "shutoff"},
		{
			name:    "shelved_offloaded becomes shelved",
			payload: map[string]any{"state": "shelved_offloaded"},
			want:    "shelved",
		},
		{name: "resized becomes active", payload: map[string]any{"state": "resized"}, want: "active"},
		{name: "paused stays paused", payload: map[string]any{"state": "paused"}, want: "paused"},
		{name: "suspended stays suspended", payload: map[string]any{"state": "suspended"}, want: "suspended"},
		{name: "error stays error", payload: map[string]any{"state": "error"}, want: "error"},
		{
			name:    "a state the map has no entry for passes through unchanged",
			payload: map[string]any{"state": "rescued"},
			want:    "rescued",
		},
		{name: "a payload without a state yields an empty one", payload: map[string]any{}, want: ""},
		{
			name:    "a state that is not a string yields an empty one",
			payload: map[string]any{"state": json.Number("1")},
			want:    "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := vmState(tc.payload); got != tc.want {
				t.Errorf("vmState() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestVolumeStatusFallsBackToAvailable covers the rule the volume events that
// change a size or an owner, and the detach, rest on: cinder does not always
// repeat the status in them, and an event without a state is dead-lettered by
// the API, so an absent status is read as the state a usable volume is in.
func TestVolumeStatusFallsBackToAvailable(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{
			name:    "a reported status is kept",
			payload: map[string]any{"status": "in-use"},
			want:    "in-use",
		},
		{
			name:    "a payload without a status falls back to available",
			payload: map[string]any{},
			want:    "available",
		},
		{
			name:    "a status that is not a string falls back too",
			payload: map[string]any{"status": json.Number("1")},
			want:    "available",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := volumeStatus(tc.payload); got != tc.want {
				t.Errorf("volumeStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMapNotificationRenamesFinishResize pins the alias: nova finishes a resize
// under a second name, with the new flavor and vm_state resized, and it is
// booked as compute.instance.resize.end with the state active. The oslo name
// survives in the provider data, so the renamed event can still be traced back.
func TestMapNotificationRenamesFinishResize(t *testing.T) {
	got, ok := MapNotification(notify("compute.instance.finish_resize.end", map[string]any{
		"instance_id":   "instance-1",
		"tenant_id":     "project-1",
		"state":         "resized",
		"vcpus":         json.Number("8"),
		"memory_mb":     json.Number("16384"),
		"root_gb":       json.Number("160"),
		"instance_type": "m1.xlarge",
	}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if want := "compute.instance.resize.end"; got.EventType != want {
		t.Errorf("EventType = %q, want %q", got.EventType, want)
	}
	if want := "compute.instance.finish_resize.end"; got.Payload.Provider["oslo_event_type"] != want {
		t.Errorf("provider.oslo_event_type = %v, want %q", got.Payload.Provider["oslo_event_type"], want)
	}
	if got.Payload.State == nil || *got.Payload.State != "active" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "active")
	}
	if want := "m1.xlarge"; got.Payload.Size["flavor"] != want {
		t.Errorf("size[flavor] = %v, want %q", got.Payload.Size["flavor"], want)
	}
}

// TestMapNotificationSkipsResizeEnd covers the half of a resize the source host
// sends. It still carries the flavor the server is leaving, so a full payload is
// skipped like any type the table has no entry for.
func TestMapNotificationSkipsResizeEnd(t *testing.T) {
	got, ok := MapNotification(notify("compute.instance.resize.end", map[string]any{
		"instance_id":   "instance-1",
		"tenant_id":     "project-1",
		"state":         "active",
		"vcpus":         json.Number("1"),
		"memory_mb":     json.Number("512"),
		"root_gb":       json.Number("1"),
		"ephemeral_gb":  json.Number("0"),
		"instance_type": "m1.tiny",
	}), goldenCloud)
	if ok {
		t.Error("MapNotification() ok = true, want false")
	}
	if !reflect.DeepEqual(got, event.Event{}) {
		t.Errorf("event = %+v, want the zero Event", got)
	}
}

// TestMapNotificationEndsTheResize covers the confirm and the revert that end
// nova's wait for the user's decision. Both are booked under their oslo names,
// with the state nova set and the flavor the payload carries, and a payload the
// mapping cannot read still becomes an event the Reporting API dead-letters.
func TestMapNotificationEndsTheResize(t *testing.T) {
	tiny := func(state any) map[string]any {
		return map[string]any{
			"instance_id":   "instance-1",
			"tenant_id":     "project-1",
			"state":         state,
			"vcpus":         json.Number("1"),
			"memory_mb":     json.Number("512"),
			"root_gb":       json.Number("1"),
			"ephemeral_gb":  json.Number("0"),
			"instance_type": "m1.tiny",
		}
	}
	tests := []struct {
		name      string
		payload   map[string]any
		wantState string
		wantSize  map[string]any
	}{
		{
			name:      "a running server is active on the flavor the payload carries",
			payload:   tiny("active"),
			wantState: "active",
			wantSize: map[string]any{
				"vcpus":   json.Number("1"),
				"ram_gb":  json.Number("0.5"),
				"disk_gb": json.Number("1"),
				"flavor":  "m1.tiny",
			},
		},
		{
			name:      "a stopped server is shutoff",
			payload:   tiny("stopped"),
			wantState: "shutoff",
			wantSize: map[string]any{
				"vcpus":   json.Number("1"),
				"ram_gb":  json.Number("0.5"),
				"disk_gb": json.Number("1"),
				"flavor":  "m1.tiny",
			},
		},
		{
			name:      "a state that is not a string yields an empty one",
			payload:   map[string]any{"state": json.Number("1")},
			wantState: "",
			wantSize:  map[string]any{},
		},
		{name: "an empty payload yields an empty state and size", payload: map[string]any{}, wantSize: map[string]any{}},
		{name: "a nil payload yields an empty state and size", payload: nil, wantSize: map[string]any{}},
	}

	for _, eventType := range []string{"compute.instance.resize.confirm.end", "compute.instance.resize.revert.end"} {
		for _, tc := range tests {
			t.Run(eventType+": "+tc.name, func(t *testing.T) {
				got, ok := MapNotification(notify(eventType, tc.payload), goldenCloud)
				if !ok {
					t.Fatal("MapNotification() ok = false, want true")
				}

				if got.EventType != eventType {
					t.Errorf("EventType = %q, want %q", got.EventType, eventType)
				}
				if got.Payload.Provider["oslo_event_type"] != eventType {
					t.Errorf("provider.oslo_event_type = %v, want %q", got.Payload.Provider["oslo_event_type"], eventType)
				}
				if got.Payload.State == nil || *got.Payload.State != tc.wantState {
					t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, tc.wantState)
				}
				if got.Payload.Size == nil || !reflect.DeepEqual(got.Payload.Size, tc.wantSize) {
					t.Errorf("payload.size = %#v, want %#v", got.Payload.Size, tc.wantSize)
				}
			})
		}
	}
}

// TestMapNotificationBooksTheRebuild covers the end of a rebuild, which is the
// one notification that names the image a server was rebuilt onto. It carries
// no create or delete in its type, so it folds as an update, and the size it
// books names the new image: the fold opens an interval there.
func TestMapNotificationBooksTheRebuild(t *testing.T) {
	const eventType = "compute.instance.rebuild.end"
	got, ok := MapNotification(notify(eventType, map[string]any{
		"instance_id":   "instance-1",
		"tenant_id":     "project-1",
		"state":         "active",
		"vcpus":         json.Number("2"),
		"memory_mb":     json.Number("4096"),
		"root_gb":       json.Number("20"),
		"ephemeral_gb":  json.Number("0"),
		"instance_type": "m1.medium",
		"image_ref_url": "http://glance.os-dev.example:9292/images/image-b",
	}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if got.EventType != eventType {
		t.Errorf("EventType = %q, want %q", got.EventType, eventType)
	}
	if category := event.Categorize(got.EventType); category != event.CategoryUpdate {
		t.Errorf("Categorize(%q) = %v, want %v", got.EventType, category, event.CategoryUpdate)
	}
	if got.ResourceType != "instance" || got.ResourceID != "instance-1" || got.ProjectID != "project-1" {
		t.Errorf("resource = (%s, %s, %s), want (instance, instance-1, project-1)",
			got.ResourceType, got.ResourceID, got.ProjectID)
	}
	if got.Payload.State == nil || *got.Payload.State != "active" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "active")
	}
	want := map[string]any{
		"vcpus":    json.Number("2"),
		"ram_gb":   json.Number("4"),
		"disk_gb":  json.Number("20"),
		"flavor":   "m1.medium",
		"image_id": "image-b",
	}
	if !reflect.DeepEqual(got.Payload.Size, want) {
		t.Errorf("payload.size = %#v, want %#v", got.Payload.Size, want)
	}
}

// TestMapNotificationReadsTheImageIDFromTheURL covers where the image of an
// instance comes from. Nova renders it as a glance URL, or as the bare id when
// it finds no glance endpoint, and a server booted from a volume has none. A
// value nothing can be read from leaves the member out, and the four flavor
// members are booked all the same.
func TestMapNotificationReadsTheImageIDFromTheURL(t *testing.T) {
	flavor := map[string]any{
		"vcpus":   json.Number("1"),
		"ram_gb":  json.Number("0.5"),
		"disk_gb": json.Number("1"),
		"flavor":  "m1.tiny",
	}
	payload := func(set bool, ref any) map[string]any {
		p := map[string]any{
			"instance_id":   "instance-1",
			"tenant_id":     "project-1",
			"state":         "active",
			"vcpus":         json.Number("1"),
			"memory_mb":     json.Number("512"),
			"root_gb":       json.Number("1"),
			"ephemeral_gb":  json.Number("0"),
			"instance_type": "m1.tiny",
		}
		if set {
			p["image_ref_url"] = ref
		}
		return p
	}

	tests := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{name: "a glance URL names the image at its end", payload: payload(true, "http://glance:9292/images/X"), want: "X"},
		{name: "a bare id is the image", payload: payload(true, "X"), want: "X"},
		{name: "a URL ending in a slash names no image", payload: payload(true, "http://glance:9292/images/")},
		{name: "an empty value names no image", payload: payload(true, "")},
		{name: "a null names no image", payload: payload(true, nil)},
		{name: "a number names no image", payload: payload(true, json.Number("7"))},
		{name: "an absent member names no image", payload: payload(false, nil)},
	}

	for _, eventType := range []string{
		"compute.instance.create.end",
		"compute.instance.finish_resize.end",
		"compute.instance.resize.confirm.end",
		"compute.instance.resize.revert.end",
		"compute.instance.rebuild.end",
	} {
		for _, tc := range tests {
			t.Run(eventType+": "+tc.name, func(t *testing.T) {
				got, ok := MapNotification(notify(eventType, tc.payload), goldenCloud)
				if !ok {
					t.Fatal("MapNotification() ok = false, want true")
				}

				want := maps.Clone(flavor)
				if tc.want != "" {
					want["image_id"] = tc.want
				}
				if !reflect.DeepEqual(got.Payload.Size, want) {
					t.Errorf("payload.size = %#v, want %#v", got.Payload.Size, want)
				}
			})
		}
	}
}

// TestMapNotificationDescribesTheImage covers the members glance describes an
// image by: its name at the top level of the payload, and the two properties
// that identify an OS release under properties. Each is booked only as a
// non-empty string, which is the rule the reconciliation adapter books them
// under, so neither side books a member the other leaves out.
func TestMapNotificationDescribesTheImage(t *testing.T) {
	payload := func(members map[string]any) map[string]any {
		p := map[string]any{
			"id":    "image-1",
			"owner": "project-1",
			"size":  json.Number("1073741824"),
		}
		maps.Copy(p, members)
		return p
	}
	release := map[string]any{"os_distro": "ubuntu", "os_version": "24.04"}

	tests := []struct {
		name    string
		payload map[string]any
		want    map[string]any
	}{
		{
			name:    "a name and a release are booked",
			payload: payload(map[string]any{"name": "ubuntu-24.04", "properties": release}),
			want: map[string]any{
				"name": "ubuntu-24.04", "os_distro": "ubuntu", "os_version": "24.04",
			},
		},
		{
			name:    "an absent name is left out",
			payload: payload(map[string]any{"properties": release}),
			want:    map[string]any{"os_distro": "ubuntu", "os_version": "24.04"},
		},
		{
			name:    "an empty name is left out",
			payload: payload(map[string]any{"name": "", "properties": release}),
			want:    map[string]any{"os_distro": "ubuntu", "os_version": "24.04"},
		},
		{
			name:    "a name that is not a string is left out",
			payload: payload(map[string]any{"name": json.Number("7"), "properties": release}),
			want:    map[string]any{"os_distro": "ubuntu", "os_version": "24.04"},
		},
		{
			name: "an absent, empty or non-string property is left out",
			payload: payload(map[string]any{"name": "custom", "properties": map[string]any{
				"os_version": "", "os_distro": json.Number("1"),
			}}),
			want: map[string]any{"name": "custom"},
		},
		{
			name:    "a property only one of the two is set for books that one",
			payload: payload(map[string]any{"name": "custom", "properties": map[string]any{"os_distro": "debian"}}),
			want:    map[string]any{"name": "custom", "os_distro": "debian"},
		},
		{
			name:    "absent properties leave both members out",
			payload: payload(map[string]any{"name": "custom"}),
			want:    map[string]any{"name": "custom"},
		},
		{
			name:    "null properties leave both members out",
			payload: payload(map[string]any{"name": "custom", "properties": nil}),
			want:    map[string]any{"name": "custom"},
		},
		{
			name:    "properties that are a string leave both members out",
			payload: payload(map[string]any{"name": "custom", "properties": "os_distro=ubuntu"}),
			want:    map[string]any{"name": "custom"},
		},
	}

	// The upload and a create that arrives with its content are the two
	// notifications an image is booked from.
	for _, eventType := range []string{"image.upload", "image.create"} {
		for _, tc := range tests {
			t.Run(eventType+": "+tc.name, func(t *testing.T) {
				got, ok := MapNotification(notify(eventType, tc.payload), goldenCloud)
				if !ok {
					t.Fatal("MapNotification() ok = false, want true")
				}

				want := maps.Clone(tc.want)
				want["size_gb"] = json.Number("1")
				if !reflect.DeepEqual(got.Payload.Size, want) {
					t.Errorf("payload.size = %#v, want %#v", got.Payload.Size, want)
				}
			})
		}
	}
}

// TestMapNotificationSkipsAnUnmappedType covers the types the table has no entry
// for. Most of what a cloud emits is not a lifecycle fact Tally bills on.
func TestMapNotificationSkipsAnUnmappedType(t *testing.T) {
	got, ok := MapNotification(notify("compute.instance.snapshot.end", map[string]any{
		"instance_id": "instance-1",
		"tenant_id":   "project-1",
	}), goldenCloud)
	if ok {
		t.Errorf("MapNotification() ok = true, want false")
	}
	if got.EventID != "" {
		t.Errorf("event = %+v, want the zero Event", got)
	}
}

// TestMapNotificationSkipsImageCreateWithoutSize covers the gate on glance's
// create: an image is registered before its content exists, and booking it then
// would record an image of no size.
func TestMapNotificationSkipsImageCreateWithoutSize(t *testing.T) {
	tests := []struct {
		name string
		size any
		want bool
	}{
		{name: "a create naming no size is skipped", size: nil, want: false},
		{name: "a create with a zero size is skipped", size: json.Number("0"), want: false},
		{name: "a create with a negative size is skipped", size: json.Number("-1"), want: false},
		{name: "a create whose size is not a number is skipped", size: "1073741824", want: false},
		{name: "a create with a positive size is mapped", size: json.Number("1073741824"), want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"id": "image-1", "owner": "project-1"}
			if tc.size != nil {
				payload["size"] = tc.size
			}

			if _, ok := MapNotification(notify("image.create", payload), goldenCloud); ok != tc.want {
				t.Errorf("MapNotification() ok = %t, want %t", ok, tc.want)
			}
		})
	}
}

// TestMapNotificationProducesAnEventFromAnEmptyPayload covers a notification the
// mapping understands nothing in. It still becomes an event, because the
// Reporting API dead-letters it with the rule it broke, and that record is what
// an operator needs to fix the deployment. Dropping it here would be silent.
//
// The attach and the detach of a volume fall back to the state their type
// implies, because cinder's status is the one member their state is read from.
func TestMapNotificationProducesAnEventFromAnEmptyPayload(t *testing.T) {
	tests := []struct {
		eventType string
		wantState string
		// wantNoMembers holds the size to an object without members. The instance
		// case states only that a size object is there, as it always did.
		wantNoMembers bool
	}{
		{eventType: "compute.instance.create.end", wantState: ""},
		{eventType: "volume.attach.end", wantState: "in-use", wantNoMembers: true},
		{eventType: "volume.detach.end", wantState: "available", wantNoMembers: true},
	}

	for _, tc := range tests {
		t.Run(tc.eventType, func(t *testing.T) {
			got, ok := MapNotification(notify(tc.eventType, map[string]any{}), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			if got.ResourceID != "" {
				t.Errorf("ResourceID = %q, want the empty string", got.ResourceID)
			}
			if got.ProjectID != "" {
				t.Errorf("ProjectID = %q, want the empty string", got.ProjectID)
			}
			if got.Payload.State == nil || *got.Payload.State != tc.wantState {
				t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, tc.wantState)
			}
			if got.Payload.Size == nil {
				t.Error("payload.size = nil, want an empty size object")
			}
			if tc.wantNoMembers && len(got.Payload.Size) != 0 {
				t.Errorf("payload.size = %v, want an object without members", got.Payload.Size)
			}
		})
	}
}

// TestMapNotificationBooksTheAttachState covers the state the attach and the
// detach of a volume are booked under. Cinder sets the status before it
// notifies, so a reported status is kept; an attach without one still attached
// the volume, and a detach without one left it usable. A detach that reports
// in-use is a multiattach volume another attachment still holds.
func TestMapNotificationBooksTheAttachState(t *testing.T) {
	tests := []struct {
		name      string
		eventType string
		payload   map[string]any
		want      string
	}{
		{
			name:      "an attach without a status books in-use",
			eventType: "volume.attach.end",
			payload:   map[string]any{},
			want:      "in-use",
		},
		{
			name:      "a detach without a status books available",
			eventType: "volume.detach.end",
			payload:   map[string]any{},
			want:      "available",
		},
		{
			name:      "a detach whose status is in-use books in-use",
			eventType: "volume.detach.end",
			payload:   map[string]any{"status": "in-use"},
			want:      "in-use",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"volume_id":   "4d5e6f70-8192-4dae-bf20-3b4c5d6e7f80",
				"tenant_id":   "project-1",
				"size":        json.Number("100"),
				"volume_type": "7a8b9c0d-1e2f-4a3b-8c4d-5e6f70819203",
			}
			for key, value := range tc.payload {
				payload[key] = value
			}

			got, ok := MapNotification(notify(tc.eventType, payload), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}
			if got.Payload.State == nil || *got.Payload.State != tc.want {
				t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, tc.want)
			}
		})
	}
}

// TestMapNotificationCopiesNothingOfTheAttachment covers the attachment record
// an attach carries. On a real cloud it holds connection_info with the
// backend's credentials, and the mapping reads the volume's members alone, so
// nothing of the record reaches the event.
func TestMapNotificationCopiesNothingOfTheAttachment(t *testing.T) {
	const secret = "s3cret-probe"

	got, ok := MapNotification(notify("volume.attach.end", map[string]any{
		"volume_id":   "4d5e6f70-8192-4dae-bf20-3b4c5d6e7f80",
		"tenant_id":   "project-1",
		"status":      "in-use",
		"size":        json.Number("100"),
		"volume_type": "7a8b9c0d-1e2f-4a3b-8c4d-5e6f70819203",
		"volume_attachment": []any{map[string]any{
			"id":            "5977caf2-740a-4d51-9b56-f36acbe2e618",
			"volume_id":     "4d5e6f70-8192-4dae-bf20-3b4c5d6e7f80",
			"attach_status": "attached",
			"connection_info": map[string]any{
				"data": map[string]any{"auth_password": secret},
			},
		}},
	}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("encoding the event: %v", err)
	}
	for _, leaked := range []string{"volume_attachment", "connection_info", secret} {
		if bytes.Contains(raw, []byte(leaked)) {
			t.Errorf("event = %s, want no %q in it", raw, leaked)
		}
	}
}

// TestMapNotificationResolvesTheProject covers the order the owning project is
// taken in. The payload wins because it describes the resource, and the context
// members are the fallback because services differ in which one they set.
func TestMapNotificationResolvesTheProject(t *testing.T) {
	tests := []struct {
		name           string
		payloadTenant  string
		contextProject string
		contextTenant  string
		want           string
	}{
		{
			name:           "the payload names the project",
			payloadTenant:  "payload-project",
			contextProject: "context-project",
			contextTenant:  "context-tenant",
			want:           "payload-project",
		},
		{
			name:           "a payload without a project falls back to the request context",
			contextProject: "context-project",
			contextTenant:  "context-tenant",
			want:           "context-project",
		},
		{
			name:          "a context without a project falls back to its tenant",
			contextTenant: "context-tenant",
			want:          "context-tenant",
		},
		{
			name: "a notification naming no project at all produces an empty one",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"instance_id": "instance-1"}
			if tc.payloadTenant != "" {
				payload["tenant_id"] = tc.payloadTenant
			}
			notification := notify("compute.instance.delete.end", payload)
			notification.ContextProjectID = tc.contextProject
			notification.ContextTenantID = tc.contextTenant

			got, ok := MapNotification(notification, goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}
			if got.ProjectID != tc.want {
				t.Errorf("ProjectID = %q, want %q", got.ProjectID, tc.want)
			}
		})
	}
}

// TestMapNotificationRendersQuantitiesExactly holds the converted quantities to
// their exact literals. They travel as JSON numbers rather than as floats, so a
// half gibibyte stays a half gibibyte all the way into the event.
func TestMapNotificationRendersQuantitiesExactly(t *testing.T) {
	tests := []struct {
		name         string
		notification Notification
		member       string
		want         json.Number
	}{
		{
			name: "8192 MB of memory are 8 GiB",
			notification: notify("compute.instance.create.end", map[string]any{
				"memory_mb": json.Number("8192"),
			}),
			member: "ram_gb",
			want:   json.Number("8"),
		},
		{
			name: "512 MB of memory are half a GiB",
			notification: notify("compute.instance.create.end", map[string]any{
				"memory_mb": json.Number("512"),
			}),
			member: "ram_gb",
			want:   json.Number("0.5"),
		},
		{
			name: "1610612736 bytes of image are one and a half GiB",
			notification: notify("image.upload", map[string]any{
				"size": json.Number("1610612736"),
			}),
			member: "size_gb",
			want:   json.Number("1.5"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := MapNotification(tc.notification, goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}
			value, isNumber := got.Payload.Size[tc.member].(json.Number)
			if !isNumber {
				t.Fatalf("size[%s] is %T, want json.Number", tc.member, got.Payload.Size[tc.member])
			}
			if value != tc.want {
				t.Errorf("size[%s] = %q, want %q", tc.member, value, tc.want)
			}
		})
	}
}

// TestMapNotificationSkipsUnreadableSizeMembers covers a payload that names a
// size member in a shape the mapping cannot read. The member is left out rather
// than defaulted, so the event says only what the service reported and the
// server refuses it against the registered size schema.
func TestMapNotificationSkipsUnreadableSizeMembers(t *testing.T) {
	got, ok := MapNotification(notify("compute.instance.create.end", map[string]any{
		"instance_id":   "instance-1",
		"tenant_id":     "project-1",
		"state":         "active",
		"vcpus":         "four",
		"memory_mb":     json.Number("2048"),
		"instance_type": "m1.small",
	}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if _, present := got.Payload.Size["vcpus"]; present {
		t.Errorf("size[vcpus] = %v, want it left out", got.Payload.Size["vcpus"])
	}
	if _, present := got.Payload.Size["disk_gb"]; present {
		t.Errorf("size[disk_gb] = %v, want it left out", got.Payload.Size["disk_gb"])
	}
	if want := json.Number("2"); got.Payload.Size["ram_gb"] != want {
		t.Errorf("size[ram_gb] = %v, want %q", got.Payload.Size["ram_gb"], want)
	}
}

// TestMapNotificationSumsTheInstanceDisks covers nova reporting the two disks of
// an instance separately. An instance without ephemeral storage reports none,
// and that half counts as zero rather than voiding the disk size. A disk that
// arrived as a fractional literal counts too: a deployment whose notification
// path re-serializes the payload numbers sends 20.0 where nova sent 20, and
// dropping that half would book the instance with the ephemeral zero alone.
func TestMapNotificationSumsTheInstanceDisks(t *testing.T) {
	tests := []struct {
		name   string
		disks  map[string]any
		want   any
		absent bool
	}{
		{
			name:  "a root disk alone is the whole disk",
			disks: map[string]any{"root_gb": json.Number("20")},
			want:  json.Number("20"),
		},
		{
			name:  "the two disks are summed",
			disks: map[string]any{"root_gb": json.Number("20"), "ephemeral_gb": json.Number("40")},
			want:  json.Number("60"),
		},
		{
			name:  "a root disk written as a decimal literal still counts",
			disks: map[string]any{"root_gb": json.Number("20.0"), "ephemeral_gb": json.Number("0")},
			want:  json.Number("20"),
		},
		{
			name:   "a payload naming neither disk reports no disk at all",
			disks:  map[string]any{},
			absent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"instance_id": "instance-1",
				"tenant_id":   "project-1",
				"state":       "active",
			}
			for key, value := range tc.disks {
				payload[key] = value
			}

			got, ok := MapNotification(notify("compute.instance.create.end", payload), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			disk, present := got.Payload.Size["disk_gb"]
			if tc.absent {
				if present {
					t.Errorf("size[disk_gb] = %v, want the member left out", disk)
				}
				return
			}
			if disk != tc.want {
				t.Errorf("size[disk_gb] = %v (%T), want %v", disk, disk, tc.want)
			}
		})
	}
}

// TestMapNotificationBoundsWhatAPayloadNumberMayCost covers the magnitude
// encoding/json does not check. A JSON number's syntax is all it validates, so
// 1e2000000000 survives the decode as a json.Number and parses into a decimal
// whose exponent is two billion. The first arithmetic that value takes part in
// expands it into a two-billion-digit integer: roughly 830 MB of heap and
// minutes of CPU inside one Add, from a 25-byte literal anyone who may publish
// on a notification exchange can write. The delivery is never acknowledged, so
// the broker hands the same message to the next process.
//
// A number past the bounds is treated as unreadable, which is what every other
// value this mapping cannot use is treated as: the member is left out and the
// event still goes out.
func TestMapNotificationBoundsWhatAPayloadNumberMayCost(t *testing.T) {
	tests := []struct {
		name   string
		number string
	}{
		{name: "an exponent that would expand into gigabytes", number: "1e2000000000"},
		{name: "a negative exponent of the same size", number: "1e-2000000000"},
		{name: "a mantissa longer than any reported quantity", number: strings.Repeat("9", 41)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Both quantities that reach decimal arithmetic: diskGB sums root_gb,
			// and memory_mb is divided into ram_gb.
			got, ok := MapNotification(notify("compute.instance.create.end", map[string]any{
				"instance_id": "instance-1",
				"tenant_id":   "project-1",
				"state":       "active",
				"root_gb":     json.Number(tc.number),
				"memory_mb":   json.Number(tc.number),
			}), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			for _, member := range []string{"disk_gb", "ram_gb"} {
				if value, present := got.Payload.Size[member]; present {
					t.Errorf("size[%s] = %v, want the unusable number left out", member, value)
				}
			}
		})
	}
}

// TestMapNotificationDerivesAnEventIDWithoutMessageID covers a deployment whose
// notifications carry no message id. The derived id has to be the same on every
// redelivery, or ingestion would store the same fact twice.
func TestMapNotificationDerivesAnEventIDWithoutMessageID(t *testing.T) {
	notification := notify("compute.instance.power_on.end", map[string]any{
		"instance_id": "instance-1",
		"tenant_id":   "project-1",
	})
	notification.MessageID = ""

	got, ok := MapNotification(notification, goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}
	want := ids.DeterministicEventID("openstack", goldenCloud, "instance-1",
		"compute.instance.power_on", notification.Timestamp)
	if got.EventID != want {
		t.Errorf("EventID = %q, want %q", got.EventID, want)
	}

	testkit.AssertDeterministicIDs(t, func() string {
		mapped, _ := MapNotification(notification, goldenCloud)
		return mapped.EventID
	})
}

// TestMapNotificationCountsListenersAndPools covers the size of a load balancer.
// Octavia's worker leaves both collections out of the dictionary it publishes,
// whatever the load balancer holds, so an absent member counts as zero rather
// than as a size the mapping could not read. A member of another shape is left
// out instead, and the
// Reporting API then refuses the event against the schema
// migrations/reporting/0006_seed_loadbalancer_type.sql seeds, which requires
// both counts.
func TestMapNotificationCountsListenersAndPools(t *testing.T) {
	tests := []struct {
		name       string
		collection map[string]any
		want       map[string]any
	}{
		{
			name:       "a payload naming neither collection counts both as zero",
			collection: map[string]any{},
			want:       map[string]any{"listeners": 0, "pools": 0},
		},
		{
			name:       "a collection that is null counts as zero",
			collection: map[string]any{"listeners": nil, "pools": nil},
			want:       map[string]any{"listeners": 0, "pools": 0},
		},
		{
			name:       "an empty array counts as zero",
			collection: map[string]any{"listeners": []any{}, "pools": []any{}},
			want:       map[string]any{"listeners": 0, "pools": 0},
		},
		{
			name: "the elements of both collections are counted",
			collection: map[string]any{
				"listeners": []any{map[string]any{}, map[string]any{}},
				"pools":     []any{map[string]any{}},
			},
			want: map[string]any{"listeners": 2, "pools": 1},
		},
		{
			name:       "a collection that is a string is left out while the other is counted",
			collection: map[string]any{"listeners": "2", "pools": []any{map[string]any{}}},
			want:       map[string]any{"pools": 1},
		},
		{
			name:       "a collection that is a number is left out while the other is counted",
			collection: map[string]any{"listeners": json.Number("2"), "pools": []any{}},
			want:       map[string]any{"pools": 0},
		},
		{
			name:       "a collection that is an object is left out too",
			collection: map[string]any{"listeners": map[string]any{}, "pools": []any{}},
			want:       map[string]any{"pools": 0},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"loadbalancer_id": "5e6f7081-92a3-4b4c-8d5e-6f708192a3b4",
				"project_id":      "project-1",
			}
			for key, value := range tc.collection {
				payload[key] = value
			}

			got, ok := MapNotification(notify("octavia.loadbalancer.create.end", payload), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}
			if len(got.Payload.Size) != len(tc.want) {
				t.Errorf("size = %v, want %v", got.Payload.Size, tc.want)
			}
			for member, want := range tc.want {
				if got.Payload.Size[member] != want {
					t.Errorf("size[%s] = %v (%T), want %v",
						member, got.Payload.Size[member], got.Payload.Size[member], want)
				}
			}
		})
	}
}

// TestMapNotificationBooksNoSizeOnAnOctaviaUpdate covers the update of a load
// balancer. Octavia's worker publishes it without the balancer's listeners and
// pools, so the update states no size whatever its payload holds, and the
// projection keeps the counts the last sync booked. Counting the members here
// would book zero over them on every rename.
func TestMapNotificationBooksNoSizeOnAnOctaviaUpdate(t *testing.T) {
	const loadBalancerID = "5e6f7081-92a3-4b4c-8d5e-6f708192a3b4"

	mapUpdate := func(t *testing.T, payload map[string]any) event.Event {
		t.Helper()

		got, ok := MapNotification(notify("octavia.loadbalancer.update.end", payload), goldenCloud)
		if !ok {
			t.Fatal("MapNotification() ok = false, want true")
		}
		if got.Payload.Size != nil {
			t.Errorf("payload.size = %v, want none", got.Payload.Size)
		}
		if got.Payload.State == nil || *got.Payload.State != "active" {
			t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "active")
		}
		return got
	}

	tests := []struct {
		name       string
		collection map[string]any
	}{
		{
			name:       "a payload naming neither collection",
			collection: map[string]any{},
		},
		{
			name:       "collections that are null",
			collection: map[string]any{"listeners": nil, "pools": nil},
		},
		{
			name:       "collections that are empty arrays",
			collection: map[string]any{"listeners": []any{}, "pools": []any{}},
		},
		{
			name: "two listeners and one pool are not read",
			collection: map[string]any{
				"listeners": []any{map[string]any{}, map[string]any{}},
				"pools":     []any{map[string]any{}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"loadbalancer_id": loadBalancerID,
				"project_id":      "project-1",
			}
			for key, value := range tc.collection {
				payload[key] = value
			}

			got := mapUpdate(t, payload)
			if got.ResourceID != loadBalancerID {
				t.Errorf("ResourceID = %q, want %q", got.ResourceID, loadBalancerID)
			}

			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("encoding the event: %v", err)
			}
			var encoded struct {
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(raw, &encoded); err != nil {
				t.Fatalf("decoding the event: %v", err)
			}
			if size, ok := encoded.Payload["size"]; ok {
				t.Errorf("encoded payload.size = %v, want no such member", size)
			}
			testkit.AssertValidEvent(t, raw)
		})
	}

	// An update the mapping understands nothing in is still an event, and the
	// Reporting API dead-letters it for the id it lacks, as it did when the
	// update stated a size. Nothing the update states is a reason of its own.
	t.Run("an empty payload", func(t *testing.T) {
		got := mapUpdate(t, map[string]any{})
		if got.ResourceID != "" {
			t.Errorf("ResourceID = %q, want the empty string", got.ResourceID)
		}

		err := got.Validate()
		if err == nil || !strings.Contains(err.Error(), "resource_id: must not be empty") {
			t.Fatalf("Validate() = %v, want an error naming the empty resource_id", err)
		}
		if strings.Contains(err.Error(), "payload.") {
			t.Errorf("Validate() = %v, want no reason about the payload", err)
		}
	})
}

// TestMapNotificationFallsBackToTheAdminGuideID covers the two spellings octavia
// publishes a load balancer's own id under. The dictionary its controller passes
// between tasks names it loadbalancer_id, and the one its admin guide records
// names it id. Both are read, and the controller's wins where a payload carries
// both, because that is the shape the running service actually sends.
func TestMapNotificationFallsBackToTheAdminGuideID(t *testing.T) {
	tests := []struct {
		name       string
		identifier map[string]any
		want       string
	}{
		{
			name:       "the controller's own spelling is read",
			identifier: map[string]any{"loadbalancer_id": "lb-1"},
			want:       "lb-1",
		},
		{
			name:       "a payload naming only id falls back to it",
			identifier: map[string]any{"id": "lb-2"},
			want:       "lb-2",
		},
		{
			name:       "a payload carrying both is booked under loadbalancer_id",
			identifier: map[string]any{"loadbalancer_id": "lb-3", "id": "lb-4"},
			want:       "lb-3",
		},
		{
			name:       "a payload naming neither produces an empty resource id",
			identifier: map[string]any{},
			want:       "",
		},
	}

	// Every octavia entry carries the fallback, so every one of them is held to
	// it: a delete that read the id differently from its create would book the
	// end of a resource Tally never started.
	eventTypes := []string{
		"octavia.loadbalancer.create.end",
		"octavia.loadbalancer.update.end",
		"octavia.loadbalancer.delete.end",
	}

	for _, tc := range tests {
		for _, eventType := range eventTypes {
			t.Run(tc.name+" ("+eventType+")", func(t *testing.T) {
				payload := map[string]any{"project_id": "project-1"}
				for key, value := range tc.identifier {
					payload[key] = value
				}

				got, ok := MapNotification(notify(eventType, payload), goldenCloud)
				if !ok {
					t.Fatal("MapNotification() ok = false, want true")
				}
				if got.ResourceID != tc.want {
					t.Errorf("ResourceID = %q, want %q", got.ResourceID, tc.want)
				}
			})
		}
	}
}

// TestMapNotificationProducesAnOctaviaEventFromAnEmptyPayload covers a load
// balancer notification the mapping understands nothing in. It still becomes an
// event, for the reason every unreadable payload does: the Reporting API
// dead-letters it with the rule it broke, and that record is what an operator
// needs to fix the deployment.
func TestMapNotificationProducesAnOctaviaEventFromAnEmptyPayload(t *testing.T) {
	got, ok := MapNotification(notify("octavia.loadbalancer.create.end", map[string]any{}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if got.ResourceID != "" {
		t.Errorf("ResourceID = %q, want the empty string", got.ResourceID)
	}
	if got.ProjectID != "" {
		t.Errorf("ProjectID = %q, want the empty string", got.ProjectID)
	}
	if got.Payload.State == nil || *got.Payload.State != "active" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "active")
	}
	for member, want := range map[string]int{"listeners": 0, "pools": 0} {
		if got.Payload.Size[member] != want {
			t.Errorf("size[%s] = %v, want %d", member, got.Payload.Size[member], want)
		}
	}
}

// TestMapNotificationReadsTheIPVersion covers the one billable property of a
// floating IP. An address the mapping cannot read counts as IPv4, since that is
// what a deployment allocates unless it says otherwise, and skipping the event
// would cost the address its whole billing record.
func TestMapNotificationReadsTheIPVersion(t *testing.T) {
	tests := []struct {
		name       string
		floatingIP map[string]any
		want       int
	}{
		{
			name:       "an IPv4 address is version 4",
			floatingIP: map[string]any{"floating_ip_address": "203.0.113.42"},
			want:       4,
		},
		{
			name:       "an IPv6 address is version 6",
			floatingIP: map[string]any{"floating_ip_address": "2001:db8::1"},
			want:       6,
		},
		{
			name:       "an absent address falls back to version 4",
			floatingIP: map[string]any{},
			want:       4,
		},
		{
			name:       "an unreadable address falls back to version 4",
			floatingIP: map[string]any{"floating_ip_address": "no-address-at-all"},
			want:       4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := MapNotification(notify("floatingip.create.end", map[string]any{
				"floatingip": tc.floatingIP,
			}), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}
			if got.Payload.Size["ip_version"] != tc.want {
				t.Errorf("size[ip_version] = %v, want %d", got.Payload.Size["ip_version"], tc.want)
			}
		})
	}
}

// TestMapNotificationBooksASnapshot covers the create of a volume snapshot: it
// is available from the instant cinder finished taking it, sized by the volume
// it was taken of, and booked to the project cinder names in the payload.
func TestMapNotificationBooksASnapshot(t *testing.T) {
	got, ok := MapNotification(notify("snapshot.create.end", map[string]any{
		"snapshot_id": "5e6f7081-92a3-4beb-8c31-4d5e6f708192",
		"tenant_id":   "project-1",
		"volume_id":   "4d5e6f70-8192-4dae-bf20-3b4c5d6e7f80",
		"volume_size": json.Number("100"),
		"status":      "creating",
	}), goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if got.ResourceType != "volume_snapshot" {
		t.Errorf("ResourceType = %q, want %q", got.ResourceType, "volume_snapshot")
	}
	if got.ResourceID != "5e6f7081-92a3-4beb-8c31-4d5e6f708192" {
		t.Errorf("ResourceID = %q, want the snapshot_id", got.ResourceID)
	}
	if got.ProjectID != "project-1" {
		t.Errorf("ProjectID = %q, want the tenant_id %q", got.ProjectID, "project-1")
	}
	// The state is the one the type implies, whatever status the payload names.
	if got.Payload.State == nil || *got.Payload.State != "available" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "available")
	}
	if want := map[string]any{"size_gb": json.Number("100")}; !reflect.DeepEqual(got.Payload.Size, want) {
		t.Errorf("payload.size = %v, want %v", got.Payload.Size, want)
	}
}

// TestMapNotificationTellsAnIncrementalBackupFromAFullOne covers the one member
// a backup's size carries besides its gigabytes. The notification has no
// is_incremental, so a backup that names a parent is incremental, and every
// other one is full: a parent that is null, empty, or not a string names none.
func TestMapNotificationTellsAnIncrementalBackupFromAFullOne(t *testing.T) {
	tests := []struct {
		name     string
		parentID any
		want     string
	}{
		{name: "a null parent is a full backup", parentID: nil, want: "full"},
		{name: "a parent backup is an incremental one", parentID: "6f708192-a3b4-4cfc-9d42-5e6f708192a3", want: "incremental"},
		{name: "an empty parent is a full backup", parentID: "", want: "full"},
		{name: "a parent that is a number is a full backup", parentID: json.Number("7"), want: "full"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := MapNotification(notify("backup.create.end", map[string]any{
				"backup_id": "708192a3-b4c5-4d0d-8e53-6f708192a3b4",
				"tenant_id": "project-1",
				"size":      json.Number("100"),
				"status":    "available",
				"parent_id": tc.parentID,
			}), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			want := map[string]any{"size_gb": json.Number("100"), "type": tc.want}
			if !reflect.DeepEqual(got.Payload.Size, want) {
				t.Errorf("payload.size = %v, want %v", got.Payload.Size, want)
			}
			if got.ResourceType != "volume_backup" || got.ResourceID != "708192a3-b4c5-4d0d-8e53-6f708192a3b4" {
				t.Errorf("resource = %s %s, want the backup_id as a volume_backup", got.ResourceType, got.ResourceID)
			}
		})
	}
}

// TestMapNotificationSkipsAnAbortedBackup covers the create.end cinder sends for
// a backup a delete aborted. It carries the status the delete set and can
// arrive after the backup's delete.end, where booking it would bring the
// backup back.
func TestMapNotificationSkipsAnAbortedBackup(t *testing.T) {
	tests := []struct {
		status string
		want   bool
	}{
		{status: "deleting", want: false},
		{status: "deleted", want: false},
		{status: "available", want: true},
		{status: "", want: true},
	}

	for _, tc := range tests {
		t.Run("status "+tc.status, func(t *testing.T) {
			got, ok := MapNotification(notify("backup.create.end", map[string]any{
				"backup_id": "8192a3b4-c5d6-4e1e-9f64-708192a3b4c5",
				"tenant_id": "project-1",
				"size":      json.Number("100"),
				"status":    tc.status,
			}), goldenCloud)
			if ok != tc.want {
				t.Fatalf("MapNotification() ok = %t, want %t", ok, tc.want)
			}
			if !ok && !reflect.DeepEqual(got, event.Event{}) {
				t.Errorf("MapNotification() = %+v, want the zero event beside a skip", got)
			}
		})
	}
}

// TestMapNotificationLeavesTheOtherCopyNotificationsUnmapped covers the snapshot
// and backup notifications that change neither the size nor the owner. A sync
// settles the state and the existence they change.
func TestMapNotificationLeavesTheOtherCopyNotificationsUnmapped(t *testing.T) {
	for _, eventType := range []string{
		"snapshot.create.start", "snapshot.delete.start", "snapshot.revert.end",
		"backup.create.start", "backup.delete.start", "backup.restore.end", "backup.reset_status.end",
	} {
		t.Run(eventType, func(t *testing.T) {
			if _, ok := MapNotification(notify(eventType, map[string]any{
				"snapshot_id": "5e6f7081-92a3-4beb-8c31-4d5e6f708192",
				"backup_id":   "708192a3-b4c5-4d0d-8e53-6f708192a3b4",
				"tenant_id":   "project-1",
			}), goldenCloud); ok {
				t.Error("MapNotification() ok = true, want false")
			}
		})
	}
}

// TestMapNotificationProducesACopyEventFromAnEmptyPayload covers a snapshot or a
// backup the mapping understands nothing in. It still becomes an event, which
// the Reporting API dead-letters against the seeded schema, and a backup's size
// still names it full, because no parent is a full backup.
func TestMapNotificationProducesACopyEventFromAnEmptyPayload(t *testing.T) {
	tests := []struct {
		eventType string
		wantSize  map[string]any
	}{
		{eventType: "snapshot.create.end", wantSize: map[string]any{}},
		{eventType: "backup.create.end", wantSize: map[string]any{"type": "full"}},
	}

	for _, tc := range tests {
		t.Run(tc.eventType, func(t *testing.T) {
			got, ok := MapNotification(notify(tc.eventType, map[string]any{}), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			if got.ResourceID != "" || got.ProjectID != "" {
				t.Errorf("resource %q of project %q, want both empty", got.ResourceID, got.ProjectID)
			}
			if got.Payload.State == nil || *got.Payload.State != "available" {
				t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "available")
			}
			if _, ok := got.Payload.Size["size_gb"]; ok {
				t.Errorf("payload.size = %v, want no size_gb", got.Payload.Size)
			}
			if !reflect.DeepEqual(got.Payload.Size, tc.wantSize) {
				t.Errorf("payload.size = %v, want %v", got.Payload.Size, tc.wantSize)
			}
		})
	}
}

// sharePayload is the payload manila builds for a share, at the size and with
// the status given, the share type named default.
func sharePayload(size int, status string) map[string]any {
	return map[string]any{
		"share_id":          "3f2a1b0c-9d8e-4f7a-b6c5-d4e3f2a1b0c9",
		"user_id":           "1f0e9d8c7b6a5948372615043f2e1d0c",
		"project_id":        "project-1",
		"snapshot_id":       nil,
		"share_group_id":    nil,
		"size":              json.Number(strconv.Itoa(size)),
		"name":              "data",
		"description":       nil,
		"proto":             "NFS",
		"is_public":         false,
		"availability_zone": "nova",
		"host":              "storage-01@cephfs#cephfs",
		"status":            status,
		"share_type_id":     "d0c1b2a3-9485-4766-a7b8-c9d0e1f2a3b4",
		"share_type":        "default",
	}
}

// TestMapNotificationBooksAShare covers the create of a file share: it is
// available from the instant manila finished creating it, although the payload
// names the status the share instance had before, sized by its provisioned
// gigabytes and its share type, and booked to the project the payload names.
func TestMapNotificationBooksAShare(t *testing.T) {
	notification := notify("share.create.end", sharePayload(100, "creating"))
	notification.ContextProjectID = "project-ctx"
	got, ok := MapNotification(notification, goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if got.ResourceType != "share" {
		t.Errorf("ResourceType = %q, want %q", got.ResourceType, "share")
	}
	if got.ResourceID != "3f2a1b0c-9d8e-4f7a-b6c5-d4e3f2a1b0c9" {
		t.Errorf("ResourceID = %q, want the share_id", got.ResourceID)
	}
	if got.ProjectID != "project-1" {
		t.Errorf("ProjectID = %q, want the payload's project_id %q", got.ProjectID, "project-1")
	}
	if got.Payload.State == nil || *got.Payload.State != "available" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "available")
	}
	want := map[string]any{"size_gb": json.Number("100"), "type": "default"}
	if !reflect.DeepEqual(got.Payload.Size, want) {
		t.Errorf("payload.size = %v, want %v", got.Payload.Size, want)
	}
}

// TestMapNotificationFollowsAShareThatIsExtendedOrShrunk covers the two resizes.
// Manila notifies once the share holds its new size and is available again, and
// the payload's status is still the one the share instance had while it was
// resized, which the state does not follow.
func TestMapNotificationFollowsAShareThatIsExtendedOrShrunk(t *testing.T) {
	tests := []struct {
		eventType string
		status    string
		size      int
	}{
		{eventType: "share.extend.end", status: "extending", size: 200},
		{eventType: "share.shrink.end", status: "shrinking", size: 150},
	}

	for _, tc := range tests {
		t.Run(tc.eventType, func(t *testing.T) {
			got, ok := MapNotification(notify(tc.eventType, sharePayload(tc.size, tc.status)), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			if got.EventType != tc.eventType || got.ResourceType != "share" {
				t.Errorf("event = %s of %s, want %s of share", got.EventType, got.ResourceType, tc.eventType)
			}
			if got.Payload.State == nil || *got.Payload.State != "available" {
				t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "available")
			}
			want := map[string]any{"size_gb": json.Number(strconv.Itoa(tc.size)), "type": "default"}
			if !reflect.DeepEqual(got.Payload.Size, want) {
				t.Errorf("payload.size = %v, want %v", got.Payload.Size, want)
			}
		})
	}
}

// TestMapNotificationBooksAShareAnOlderManilaNamesNoTypeFor covers the members a
// share's size is read from when they cannot be used. A manila before 2023.2
// sends no share_type, and one that is empty or not a string names no type
// either: the size leaves the member out, and the sync books the type. A size
// that is not a number is left out the same way, and the Reporting API refuses
// the event against the seeded schema.
func TestMapNotificationBooksAShareAnOlderManilaNamesNoTypeFor(t *testing.T) {
	tests := []struct {
		name   string
		change func(payload map[string]any)
		want   map[string]any
	}{
		{
			name:   "no share type",
			change: func(payload map[string]any) { delete(payload, "share_type"); delete(payload, "share_type_id") },
			want:   map[string]any{"size_gb": json.Number("100")},
		},
		{
			name:   "an empty share type",
			change: func(payload map[string]any) { payload["share_type"] = "" },
			want:   map[string]any{"size_gb": json.Number("100")},
		},
		{
			name:   "a null share type",
			change: func(payload map[string]any) { payload["share_type"] = nil },
			want:   map[string]any{"size_gb": json.Number("100")},
		},
		{
			name:   "a share type that is a number",
			change: func(payload map[string]any) { payload["share_type"] = json.Number("7") },
			want:   map[string]any{"size_gb": json.Number("100")},
		},
		{
			name:   "a size that is a string",
			change: func(payload map[string]any) { payload["size"] = "100" },
			want:   map[string]any{"type": "default"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := sharePayload(100, "creating")
			tc.change(payload)
			got, ok := MapNotification(notify("share.create.end", payload), goldenCloud)
			if !ok {
				t.Fatal("MapNotification() ok = false, want true")
			}

			if !reflect.DeepEqual(got.Payload.Size, tc.want) {
				t.Errorf("payload.size = %v, want %v", got.Payload.Size, tc.want)
			}
		})
	}
}

// TestMapNotificationLeavesTheOtherShareNotificationsUnmapped covers the share
// notifications that are not booked. A .start comes before the change it
// announces, and share.consumed.size reports used bytes, which are not metered.
// The collector counts each under tally_collector_skipped_total.
func TestMapNotificationLeavesTheOtherShareNotificationsUnmapped(t *testing.T) {
	for _, eventType := range []string{
		"share.create.start", "share.delete.start", "share.extend.start", "share.shrink.start",
		"share.consumed.size",
	} {
		t.Run(eventType, func(t *testing.T) {
			if _, ok := MapNotification(notify(eventType, sharePayload(100, "available")), goldenCloud); ok {
				t.Error("MapNotification() ok = true, want false")
			}
		})
	}
}

// TestMapNotificationProducesAShareEventFromAnEmptyPayload covers a share the
// mapping understands nothing in. It still becomes an event, booked to the
// project of the request context, which the Reporting API dead-letters against
// the seeded schema.
func TestMapNotificationProducesAShareEventFromAnEmptyPayload(t *testing.T) {
	notification := notify("share.create.end", map[string]any{})
	notification.ContextProjectID = "project-ctx"
	got, ok := MapNotification(notification, goldenCloud)
	if !ok {
		t.Fatal("MapNotification() ok = false, want true")
	}

	if got.ResourceID != "" {
		t.Errorf("ResourceID = %q, want it empty", got.ResourceID)
	}
	if got.ProjectID != "project-ctx" {
		t.Errorf("ProjectID = %q, want the request context's %q", got.ProjectID, "project-ctx")
	}
	if got.Payload.State == nil || *got.Payload.State != "available" {
		t.Errorf("payload.state = %v, want a pointer to %q", got.Payload.State, "available")
	}
	if got.Payload.Size == nil || len(got.Payload.Size) != 0 {
		t.Errorf("payload.size = %#v, want an empty object", got.Payload.Size)
	}
}

// applicationText renders payload.application so that a failure tells a member
// that is not set from one that says the resource has no tag.
func applicationText(application *string) string {
	if application == nil {
		return "none"
	}
	return strconv.Quote(*application)
}

// mappedWithMetadata parses a notification of the given type and maps it. The
// metadata is the JSON of payload.metadata, so the values a test reads are the
// ones the decoder produces, and an empty string leaves the member out. The
// payload names the resource under every id the mapping reads.
func mappedWithMetadata(t *testing.T, eventType, metadata string) (event.Event, Notification) {
	t.Helper()

	member := ""
	if metadata != "" {
		member = `, "metadata": ` + metadata
	}
	notification, err := ParseEnvelope(wrap(t, fmt.Sprintf(`{
		"message_id": "0d1c2b3a-4958-4677-8695-a4b3c2d1e0f9",
		"event_type": %q,
		"timestamp": "2026-03-01 10:00:00.000000",
		"payload": {
			"instance_id": "7c1e9a4b-3d5f-4a2c-8e6b-1f3a5c7e9b0d",
			"volume_id": "1c38e4d1-42db-4271-bd32-9653e80a3603",
			"snapshot_id": "5e6f7081-92a3-4beb-8c31-4d5e6f708192",
			"backup_id": "708192a3-b4c5-4d0d-8e53-6f708192a3b4",
			"share_id": "3f2a1b0c-9d8e-4f7a-b6c5-d4e3f2a1b0c9",
			"tenant_id": "project-1"%s
		}
	}`, eventType, member)))
	if err != nil {
		t.Fatalf("ParseEnvelope() error = %v, want nil", err)
	}
	mapped, ok := MapNotification(notification, goldenCloud)
	if !ok {
		t.Fatalf("MapNotification() ok = false, want true for %s", eventType)
	}
	return mapped, notification
}

// TestSetApplication covers the one member of an event that is not read through
// the mapping table. Nova publishes metadata as an object and cinder as a list
// of objects, and both shapes are read for both resource types. The difference
// between no member and an empty one decides what is billed: without the member
// the resource keeps its application, and an empty one says the tag is gone.
func TestSetApplication(t *testing.T) {
	const key = "application"

	// A create and an update of each type: the first is where a tag usually
	// arrives, the second is how a change to it is learned of.
	eventTypes := []string{
		"compute.instance.create.end", "compute.instance.power_off.end",
		"volume.create.end", "volume.attach.end",
	}

	tests := []struct {
		name     string
		metadata string
		want     string
	}{
		{
			name:     "nova's object holds the key",
			metadata: `{"team": "payments", "application": "web"}`,
			want:     `"web"`,
		},
		{
			name:     "cinder's list holds the key",
			metadata: `[{"key": "team", "value": "payments"}, {"key": "application", "value": "web"}]`,
			want:     `"web"`,
		},
		{
			name:     "the key's entry is not the last of the list",
			metadata: `[{"key": "application", "value": "web"}, {"key": "team", "value": "payments"}]`,
			want:     `"web"`,
		},
		// PostgreSQL stores no NUL and ingest refuses a whole event that carries
		// one, so a tenant could take the resource off the bill with the value.
		{name: "the object's value holds a NUL", metadata: `{"application": "we\u0000b\u0000"}`, want: `"web"`},
		{
			name:     "the list's value holds a NUL",
			metadata: `[{"key": "application", "value": "we\u0000b\u0000"}]`,
			want:     `"web"`,
		},
		{name: "the value is a NUL", metadata: `{"application": "\u0000"}`, want: `""`},
		{name: "the object lacks the key", metadata: `{"team": "payments"}`, want: `""`},
		{name: "the list lacks the key", metadata: `[{"key": "team", "value": "payments"}]`, want: `""`},
		{name: "the object is empty", metadata: `{}`, want: `""`},
		{name: "the list is empty", metadata: `[]`, want: `""`},
		{name: "the object holds an empty value", metadata: `{"application": ""}`, want: `""`},
		{
			name:     "the list holds an empty value",
			metadata: `[{"key": "application", "value": ""}]`,
			want:     `""`,
		},
		{name: "the object holds a number", metadata: `{"application": 7}`, want: `""`},
		{name: "the object holds null", metadata: `{"application": null}`, want: `""`},
		{
			name:     "the list holds a number",
			metadata: `[{"key": "application", "value": 7}]`,
			want:     `""`,
		},
		{name: "the list's entry holds no value", metadata: `[{"key": "application"}]`, want: `""`},
		{
			name:     "the object spells the key in another case",
			metadata: `{"Application": "web", "APPLICATION": "web"}`,
			want:     `""`,
		},
		{
			name:     "the list spells the key in another case",
			metadata: `[{"key": "Application", "value": "web"}]`,
			want:     `""`,
		},
		{
			name:     "an entry that is no object is skipped",
			metadata: `["application", 7, null, {"key": "application", "value": "web"}, ["application", "web"]]`,
			want:     `"web"`,
		},
		{name: "no entry is an object", metadata: `["application", 7, null]`, want: `""`},
		{name: "the metadata is missing", metadata: "", want: "none"},
		{name: "the metadata is null", metadata: `null`, want: "none"},
		{name: "the metadata is a string", metadata: `"application"`, want: "none"},
		{name: "the metadata is an empty string", metadata: `""`, want: "none"},
		{name: "the metadata is a number", metadata: `7`, want: "none"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, eventType := range eventTypes {
				mapped, notification := mappedWithMetadata(t, eventType, tc.metadata)

				setApplication(&mapped, notification, key)

				if got := applicationText(mapped.Payload.Application); got != tc.want {
					t.Errorf("%s: payload.application = %s, want %s", eventType, got, tc.want)
				}
			}
		})
	}

	// The metadata of every case holds the key, in both shapes, so that the
	// reason the member stays unset is the case and not the payload.
	skipped := []struct {
		name      string
		eventType string
		key       string
	}{
		{name: "no key is configured for an instance", eventType: "compute.instance.create.end", key: ""},
		{name: "no key is configured for a volume", eventType: "volume.create.end", key: ""},
		{name: "an instance is deleted", eventType: "compute.instance.delete.end", key: key},
		{name: "a volume is deleted", eventType: "volume.delete.end", key: key},
		{name: "the event is a volume snapshot's", eventType: "snapshot.create.end", key: key},
		{name: "the event is a volume backup's", eventType: "backup.create.end", key: key},
		{name: "the event is a share's", eventType: "share.create.end", key: key},
	}

	for _, tc := range skipped {
		t.Run(tc.name, func(t *testing.T) {
			for _, metadata := range []string{
				// The empty name is one a metadata object can hold, and an empty
				// setting must not read it.
				`{"application": "web", "": "web"}`,
				`[{"key": "application", "value": "web"}, {"key": "", "value": "web"}]`,
			} {
				mapped, notification := mappedWithMetadata(t, tc.eventType, metadata)

				setApplication(&mapped, notification, tc.key)

				if got := applicationText(mapped.Payload.Application); got != "none" {
					t.Errorf("metadata %s: payload.application = %s, want none", metadata, got)
				}
			}
		})
	}
}
