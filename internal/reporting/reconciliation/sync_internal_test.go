package reconciliation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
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
