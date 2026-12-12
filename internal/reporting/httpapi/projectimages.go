package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/core/project"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/stats"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

// imageResourceType is the resource type whose projection rows describe the
// images the instances ran.
const imageResourceType = "image"

// maxImageReportEvents is how many stored instance events one image report
// folds, over every owner together. It is the summary's bound, maxSummaryEvents,
// so a change to that one moves this one too. The rows carry three members of
// each size besides what the summary reads (ListOwnersInstanceFoldEvents).
const maxImageReportEvents = maxSummaryEvents

// imageUsageDetail answers every failure of the image report a caller can do
// nothing about.
const imageUsageDetail = "the image usage could not be read"

// longImageHistoryDetail answers a project whose instances have a stored
// history longer than one image report folds. The bound is
// maxImageReportEvents, and it counts the events of every member of a
// meta-project together.
const longImageHistoryDetail = "this project and its members have more stored instance events " +
	"than one image report folds at once"

// GetProjectImageUsage answers with one project, or one meta-project and its
// members, and what the instances of the projects ran per image inside the
// window.
//
// The numbers come from folding the instance histories of the projects with
// internal/core/timeline, the fold every other read of a history runs, and
// stats.Images credits each interval to the image its size names. A
// meta-project covers the projects that were a member_of source of it at any
// instant of the window, one hop deep and without proration, which is the rule
// the engine's rollup follows (internal/engine/export/rollup.go).
//
// A meta-project is answered the 404 an unknown id gets for every filtered
// scope: its members are projects the scope need not reach, so a filtered
// token would otherwise read the usage of projects it may not read. A partner
// is folded as itself, and holds no instance of its own.
func (s *server) GetProjectImageUsage(w http.ResponseWriter, r *http.Request, id Uuid,
	params GetProjectImageUsageParams,
) {
	ctx := r.Context()

	scope, ok := s.queryScope(w, r)
	if !ok {
		return
	}

	subject, err := s.queries.GetProject(ctx, id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeInternal(ctx, w, "reading a project", err, imageUsageDetail)
		return
	}
	// An unknown id, a project outside the token's scope and a meta-project
	// under a filtered scope leave through the same write, so the three
	// responses are identical byte for byte.
	if err != nil || (!scope.Unfiltered &&
		(subject.Platform == project.PlatformMeta ||
			!reachesPair(scope, subject.Cloud, subject.ExternalID))) {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", unknownProjectDetail)
		return
	}

	answer := ProjectImageUsage{
		Project: ProjectRef{
			Id:         subject.ID,
			Cloud:      subject.Cloud,
			ExternalId: subject.ExternalID,
		},
		Members: []ProjectRef{},
		Images:  []ImageUsage{},
	}
	// An empty window holds no member and no interval, so nothing is read.
	if !params.From.Before(params.To) {
		writeJSON(w, answer)
		return
	}

	owners, members, ok := s.imageOwners(w, r, subject, params.From, params.To)
	if !ok {
		return
	}
	answer.Members = members

	histories, ok := s.instanceHistories(w, r, subject, owners, params.To)
	if !ok {
		return
	}
	activities := stats.Images(histories, owners, params.From, params.To, s.now())

	descriptions, ok := s.imageDescriptions(w, r, activities)
	if !ok {
		return
	}
	for _, activity := range activities {
		usage := ImageUsage{
			Cloud:       activity.Cloud,
			Instances:   activity.Instances,
			CoreHours:   money.NewQuantity(activity.CoreHours),
			MemoryHours: money.NewQuantity(activity.MemoryHours),
		}
		if activity.ImageID != "" {
			imageID := activity.ImageID
			size := descriptions[projection.Key{
				Cloud: activity.Cloud, ResourceType: imageResourceType, ResourceID: imageID,
			}]
			usage.ImageId = &imageID
			usage.Name = describedAs(size, "name")
			usage.OsDistro = describedAs(size, "os_distro")
			usage.OsVersion = describedAs(size, "os_version")
		}
		answer.Images = append(answer.Images, usage)
	}
	writeJSON(w, answer)
}

// imageOwners resolves the projects whose instances the report folds, and the
// members the answer names. A meta-project's owners are its members over the
// window; any other project is its own one owner and names no member.
func (s *server) imageOwners(w http.ResponseWriter, r *http.Request, subject sqlcgen.Project,
	from, to time.Time,
) ([]stats.Owner, []ProjectRef, bool) {
	if subject.Platform != project.PlatformMeta {
		return []stats.Owner{{Cloud: subject.Cloud, ProjectID: subject.ExternalID}}, []ProjectRef{}, true
	}

	ctx := r.Context()
	rows, err := s.queries.ListMemberProjectsInWindow(ctx, sqlcgen.ListMemberProjectsInWindowParams{
		TargetID:     subject.ID,
		RelationType: project.RelationMemberOf,
		FromTs:       pgtype.Timestamptz{Time: from, Valid: true},
		ToTs:         pgtype.Timestamptz{Time: to, Valid: true},
	})
	if err != nil {
		writeInternal(ctx, w, "listing the members of a meta-project", err, imageUsageDetail)
		return nil, nil, false
	}
	owners := make([]stats.Owner, 0, len(rows))
	members := make([]ProjectRef, 0, len(rows))
	for _, row := range rows {
		owners = append(owners, stats.Owner{Cloud: row.Cloud, ProjectID: row.ExternalID})
		members = append(members, ProjectRef{Id: row.ID, Cloud: row.Cloud, ExternalId: row.ExternalID})
	}
	return owners, members, true
}

// instanceHistories reads the instance histories of every owner, and answers the
// request itself when it has no report to serve.
//
// The read is bounded the way the summary's is (projectHistory), by counting
// first and by asking for one row past the bound, over the owners together. One
// read covers every owner, so an instance moved between two members of a
// meta-project is read, and counted against the bound, once.
func (s *server) instanceHistories(w http.ResponseWriter, r *http.Request, subject sqlcgen.Project,
	owners []stats.Owner, to time.Time,
) ([]stats.History, bool) {
	ctx := r.Context()
	bound := pgtype.Timestamptz{Time: to, Valid: true}
	clouds := make([]string, len(owners))
	projectIDs := make([]string, len(owners))
	for i, owner := range owners {
		clouds[i], projectIDs[i] = owner.Cloud, owner.ProjectID
	}

	count, err := s.queries.CountOwnersInstanceFoldEvents(ctx, sqlcgen.CountOwnersInstanceFoldEventsParams{
		Clouds:     clouds,
		ProjectIds: projectIDs,
		ToTs:       bound,
		ProbeLimit: maxImageReportEvents + 1,
	})
	if err != nil {
		writeInternal(ctx, w, "counting the instance histories of a project", err, imageUsageDetail)
		return nil, false
	}
	if count > maxImageReportEvents {
		refuseLongImageHistory(ctx, w, subject, to)
		return nil, false
	}

	rows, err := s.queries.ListOwnersInstanceFoldEvents(ctx, sqlcgen.ListOwnersInstanceFoldEventsParams{
		Clouds:     clouds,
		ProjectIds: projectIDs,
		ToTs:       bound,
		PageSize:   maxImageReportEvents + 1,
	})
	if err != nil {
		writeInternal(ctx, w, "listing the instance histories of a project", err, imageUsageDetail)
		return nil, false
	}
	if len(rows) > maxImageReportEvents {
		refuseLongImageHistory(ctx, w, subject, to)
		return nil, false
	}

	var keys []projection.Key
	histories := make(map[projection.Key][]event.Stored)
	for _, row := range rows {
		key := projection.Key{Cloud: row.Cloud, ResourceType: row.ResourceType, ResourceID: row.ResourceID}
		stored, err := instanceFoldEvent(row)
		if err != nil {
			writeInternal(ctx, w, "decoding the payload of a stored event", err, imageUsageDetail)
			return nil, false
		}
		if _, seen := histories[key]; !seen {
			keys = append(keys, key)
		}
		histories[key] = append(histories[key], stored)
	}

	folded := make([]stats.History, 0, len(keys))
	for _, key := range keys {
		folded = append(folded, stats.History{Cloud: key.Cloud, ResourceType: key.ResourceType, Events: histories[key]})
	}
	return folded, true
}

// instanceFoldEvent renders one read row as the stored event the fold reads.
// The row carries the state of the payload and the members of its size the
// report reads, and nothing else of it, and a member the event lacks decodes as
// absent.
func instanceFoldEvent(row sqlcgen.ListOwnersInstanceFoldEventsRow) (event.Stored, error) {
	stored := event.Stored{
		Event: event.Event{
			EventID:      row.EventID,
			Timestamp:    row.Timestamp.Time,
			EventType:    row.EventType,
			Platform:     row.Platform,
			Cloud:        row.Cloud,
			ResourceType: row.ResourceType,
			ResourceID:   row.ResourceID,
			ProjectID:    row.ProjectID,
			Source:       event.Source(row.Source),
		},
		ReceivedAt: row.ReceivedAt.Time,
	}
	if err := json.Unmarshal(row.FoldPayload, &stored.Payload); err != nil {
		return event.Stored{}, fmt.Errorf("decoding the payload of event %s: %w", row.EventID, err)
	}
	return stored, nil
}

// refuseLongImageHistory answers a project the image report does not fold, and
// logs which project it was about, as refuseLongProjectHistory does for the
// summary.
func refuseLongImageHistory(ctx context.Context, w http.ResponseWriter,
	subject sqlcgen.Project, to time.Time,
) {
	Logger(ctx).Warn("refusing an instance history above the bound",
		"cloud", subject.Cloud, "project_id", subject.ExternalID, "to", to,
		"bound", maxImageReportEvents)
	problem.Write(w, http.StatusUnprocessableEntity, problem.TypeHistoryTooLong,
		"History too long", longImageHistoryDetail)
}

// imageDescriptions reads the projection rows of the images the report names,
// one read per cloud. A cloud the report names no image of is not read, and an
// image the projection holds no row of is absent from the answer.
func (s *server) imageDescriptions(w http.ResponseWriter, r *http.Request,
	activities []stats.ImageActivity,
) (map[projection.Key]map[string]any, bool) {
	ctx := r.Context()

	var clouds []string
	byCloud := make(map[string][]string)
	for _, activity := range activities {
		if activity.ImageID == "" {
			continue
		}
		if _, seen := byCloud[activity.Cloud]; !seen {
			clouds = append(clouds, activity.Cloud)
		}
		byCloud[activity.Cloud] = append(byCloud[activity.Cloud], activity.ImageID)
	}

	descriptions := make(map[projection.Key]map[string]any)
	for _, cloud := range clouds {
		rows, err := s.queries.ListImageDescriptions(ctx, sqlcgen.ListImageDescriptionsParams{
			Cloud:        cloud,
			ResourceType: imageResourceType,
			ImageIds:     byCloud[cloud],
		})
		if err != nil {
			writeInternal(ctx, w, "reading the descriptions of the images of a cloud", err, imageUsageDetail)
			return nil, false
		}
		for _, row := range rows {
			var size map[string]any
			if err := json.Unmarshal(row.Size, &size); err != nil {
				writeInternal(ctx, w, "decoding the size of an image", err, imageUsageDetail)
				return nil, false
			}
			descriptions[projection.Key{
				Cloud: cloud, ResourceType: imageResourceType, ResourceID: row.ResourceID,
			}] = size
		}
	}
	return descriptions, true
}

// describedAs is one member of an image's size as the answer carries it: the
// string the size holds, or nil where it holds none or an empty one.
func describedAs(size map[string]any, member string) *string {
	value, _ := size[member].(string)
	if value == "" {
		return nil
	}
	return &value
}
