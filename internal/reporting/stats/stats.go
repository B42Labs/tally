// Package stats aggregates folded resource histories into the per-window
// activity the project summary reports: per resource type, how many resources
// began or ended their life inside the window, and how many minutes they ran
// within it. It also aggregates instance histories into the usage per image the
// image report answers with. It folds through internal/core/timeline, so both
// reports count the same intervals every other consumer of a history counts.
//
// The package does no I/O. Loading the histories is the caller's job, which
// keeps the arithmetic answerable without a database.
//
// The normative specification is roadmap/02-phase-2-reporting-dashboards.md,
// WP 2.1.
package stats

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/core/timeline"
)

// secondsPerMinute converts the second sums the intervals add up to into the
// minutes the summary reports.
const secondsPerMinute = 60

// secondsPerHour converts the second sums the image report adds up into the
// hours it reports.
var secondsPerHour = decimal.NewFromInt(3600)

// History is one resource's stored events together with the cloud that holds
// the resource and the type of resource they describe. Each resource folds on
// its own, so a caller passes one History per resource rather than one merged
// event slice.
type History struct {
	Cloud        string
	ResourceType string
	Events       []event.Stored
}

// Owner is one project the image report credits usage to: its id as the cloud
// that holds it names it.
type Owner struct {
	Cloud     string
	ProjectID string
}

// ImageActivity is what the instances of one image did inside a window.
type ImageActivity struct {
	Cloud string
	// ImageID is the image the instances ran, or the empty string for the
	// intervals whose size names none.
	ImageID string
	// Instances counts the instances that ran the image for any part of the
	// window, whatever state they were in.
	Instances int
	// CoreHours and MemoryHours are the vCPU-hours and the gibibyte-hours the
	// instances ran the image while active, rounded to four places.
	CoreHours   decimal.Decimal
	MemoryHours decimal.Decimal
}

// Activity is what one resource type did inside a window.
type Activity struct {
	ResourceType string
	// Created and Deleted count the resources of the type whose life began or
	// ended inside the window.
	Created int
	Deleted int
	// TotalMinutes is the time every resource of the type ran within the window,
	// truncated to whole minutes.
	TotalMinutes int64
}

// Summarize folds each history and aggregates the results per resource type
// over the half-open window [from, to), for the project projectID names. A
// create or a delete counts when the folded timestamp falls inside the window.
// An interval contributes the seconds it overlaps the window, whatever state the
// resource was in: what a state is worth is a rating question, and rating is
// Phase 3. An interval still open ends at now, so a window reaching into the
// future bills no time that has not been served yet.
//
// The histories are whole ones, and projectID is what says which part of each
// belongs to this summary. A resource that changed hands accrues its seconds
// here only over the intervals it carried this project through: the transfer
// closes the interval the resource ran under the old owner and opens one under
// the new, so a resource is billed to one project at a time rather than to both
// for the rest of its life. What a project created and deleted is read off its
// own events instead, because a transfer moves a resource rather than its birth.
//
// A resource type gets a row once one of the project's histories of it folds
// into a life or an interval, even when the window holds nothing of it. A
// history the project has no event in folds into nothing and gets no row.
//
// The result is sorted by resource type and is never nil.
func Summarize(histories []History, projectID string, from, to, now time.Time) []Activity {
	type totals struct {
		created int
		deleted int
		seconds int64
	}

	byType := make(map[string]totals, len(histories))
	for _, h := range histories {
		tl := timeline.Build(h.Events)
		own := timeline.Build(eventsOf(h.Events, projectID))
		if own.CreatedAt == nil && own.DeletedAt == nil && len(own.Intervals) == 0 {
			continue
		}

		t := byType[h.ResourceType]
		if inWindow(own.CreatedAt, from, to) {
			t.created++
		}
		if inWindow(own.DeletedAt, from, to) {
			t.deleted++
		}
		for _, interval := range tl.Intervals {
			if interval.ProjectID != projectID {
				continue
			}
			t.seconds += overlapSeconds(interval, from, to, now)
		}
		byType[h.ResourceType] = t
	}

	activities := make([]Activity, 0, len(byType))
	for resourceType, t := range byType {
		activities = append(activities, Activity{
			ResourceType: resourceType,
			Created:      t.created,
			Deleted:      t.deleted,
			TotalMinutes: t.seconds / secondsPerMinute,
		})
	}
	slices.SortFunc(activities, func(a, b Activity) int {
		return strings.Compare(a.ResourceType, b.ResourceType)
	})
	return activities
}

// activeState is the state an instance accrues core-hours and memory-hours in.
const activeState = "active"

// Images folds each instance history and aggregates its intervals per image
// over the half-open window [from, to). An interval counts when the project it
// ran under is one of owners in the history's cloud and it overlaps the window
// by at least a second, and it is credited to the image its size names under
// image_id. A size that names none keeps the image of the size before it
// (withCarriedImages), unless a rebuild booked it. An interval left without an
// image is credited to the empty image id, so an instance whose image was never
// recorded still counts.
//
// An instance counts once per image it ran inside the window, in any state, so
// a rebuild to another image inside the window counts it under both. Core-hours
// and memory-hours accrue only over the intervals in which the instance was
// active, as vcpus and ram_gb times the seconds the interval overlaps the
// window. A member that is absent, or that holds no number, counts as zero. An
// interval still open ends at now, as it does in Summarize.
//
// The rows are sorted by cloud, then by image id with the empty one last, and
// the result is never nil.
func Images(histories []History, owners []Owner, from, to, now time.Time) []ImageActivity {
	type imageKey struct{ cloud, imageID string }
	type totals struct {
		instances     map[string]bool
		coreSeconds   decimal.Decimal
		memorySeconds decimal.Decimal
	}

	owned := make(map[Owner]bool, len(owners))
	for _, owner := range owners {
		owned[owner] = true
	}

	byImage := make(map[imageKey]*totals)
	for _, h := range histories {
		if len(h.Events) == 0 {
			continue
		}
		instance := h.Events[0].ResourceID
		for _, interval := range timeline.Build(withCarriedImages(h.Events)).Intervals {
			imageID, _ := interval.Size["image_id"].(string)
			if !owned[Owner{Cloud: h.Cloud, ProjectID: interval.ProjectID}] {
				continue
			}
			seconds := overlapSeconds(interval, from, to, now)
			if seconds <= 0 {
				continue
			}

			key := imageKey{cloud: h.Cloud, imageID: imageID}
			t, ok := byImage[key]
			if !ok {
				t = &totals{instances: make(map[string]bool)}
				byImage[key] = t
			}
			t.instances[instance] = true
			if interval.State != activeState {
				continue
			}
			elapsed := decimal.NewFromInt(seconds)
			t.coreSeconds = t.coreSeconds.Add(sizeQuantity(interval.Size, "vcpus").Mul(elapsed))
			t.memorySeconds = t.memorySeconds.Add(sizeQuantity(interval.Size, "ram_gb").Mul(elapsed))
		}
	}

	activities := make([]ImageActivity, 0, len(byImage))
	for key, t := range byImage {
		activities = append(activities, ImageActivity{
			Cloud:       key.cloud,
			ImageID:     key.imageID,
			Instances:   len(t.instances),
			CoreHours:   money.RoundQuantity(money.Div(t.coreSeconds, secondsPerHour)),
			MemoryHours: money.RoundQuantity(money.Div(t.memorySeconds, secondsPerHour)),
		})
	}
	// The intervals without an image sort after every named image of their cloud.
	unnamed := func(activity ImageActivity) int {
		if activity.ImageID == "" {
			return 1
		}
		return 0
	}
	slices.SortFunc(activities, func(a, b ImageActivity) int {
		return cmp.Or(
			strings.Compare(a.Cloud, b.Cloud),
			cmp.Compare(unnamed(a), unnamed(b)),
			strings.Compare(a.ImageID, b.ImageID),
		)
	})
	return activities
}

// rebuildEventType is the type a rebuild of an instance is booked under.
const rebuildEventType = "compute.instance.rebuild.end"

// withCarriedImages is events in the order timeline.Build folds them, with every
// size that names no image_id given the one the size before it named. Nova names
// no image for a server booted from a volume, so every resize of one books a
// size without the image a sync booked before. A rebuild that names no image
// carries none: nova also rebuilds a server booted from a volume onto another
// image, so its image is unknown until a sync books it. Nova sends an
// evacuation as a rebuild, so the intervals after one are without an image
// until that sync as well, although the instance runs the image it ran.
//
// The image is carried across every event, so an interval outside the window
// or under another owner still names the image of the ones after it. The sizes
// it fills in are copies, so the events passed in are left as they are.
func withCarriedImages(events []event.Stored) []event.Stored {
	ordered := slices.Clone(events)
	slices.SortStableFunc(ordered, timeline.Compare)
	lastImage := ""
	for i, e := range ordered {
		if e.Payload.Size == nil {
			continue
		}
		if imageID, _ := e.Payload.Size["image_id"].(string); imageID != "" {
			lastImage = imageID
			continue
		}
		if e.EventType == rebuildEventType {
			lastImage = ""
			continue
		}
		if lastImage == "" {
			continue
		}
		size := maps.Clone(e.Payload.Size)
		size["image_id"] = lastImage
		ordered[i].Payload.Size = size
	}
	return ordered
}

// sizeQuantity reads one numeric member of an interval's size. A size decoded
// with encoding/json holds a float64 and one decoded under UseNumber a
// json.Number; a float never reaches decimal.NewFromFloat, but goes through the
// shortest text that round-trips it, as rating.QuantityOf reads one. A member
// that is absent, of another type, or that does not parse is zero.
func sizeQuantity(size map[string]any, member string) decimal.Decimal {
	var text string
	switch value := size[member].(type) {
	case json.Number:
		text = value.String()
	case float64:
		text = strconv.FormatFloat(value, 'g', -1, 64)
	default:
		return decimal.Zero
	}
	quantity, err := decimal.NewFromString(text)
	if err != nil {
		return decimal.Zero
	}
	return quantity
}

// eventsOf is the part of a history one project wrote, which is what its own
// lifecycle is folded from: a transfer carries the new project on the event that
// moves the resource, so an event names the project that held it when it
// happened.
func eventsOf(events []event.Stored, projectID string) []event.Stored {
	own := make([]event.Stored, 0, len(events))
	for _, e := range events {
		if e.ProjectID == projectID {
			own = append(own, e)
		}
	}
	return own
}

// inWindow reports whether a lifecycle timestamp falls inside the half-open
// window [from, to). A nil timestamp is a life that never began or has not
// ended, and neither happened in any window.
func inWindow(ts *time.Time, from, to time.Time) bool {
	return ts != nil && !ts.Before(from) && ts.Before(to)
}

// overlapSeconds is the whole seconds an interval ran inside [from, to). An open
// interval ends at now, which is as far as it has accrued; clipping it to a
// later to would bill time the resource has not spent yet.
func overlapSeconds(interval timeline.Interval, from, to, now time.Time) int64 {
	start, end := interval.Start, now
	if interval.End != nil {
		end = *interval.End
	}
	if start.Before(from) {
		start = from
	}
	if to.Before(end) {
		end = to
	}
	if !end.After(start) {
		return 0
	}
	return int64(end.Sub(start) / time.Second)
}
