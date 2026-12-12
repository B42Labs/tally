package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// The window every image report is asked for, and the instant the server takes
// as now. An interval still open accrues up to now, so the hours the answer
// reports are only hand-computable when the clock is pinned.
var (
	imagesFrom = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	imagesTo   = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	imagesNow  = time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
)

// imagesStart is when the instances of the fixtures start running: a day into
// the window, so each of them runs inside it from its create on.
var imagesStart = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// The images the fixtures run. imageA and imageB have projection rows that
// describe them, and imageUnknown has none.
const (
	imageA       = "6c5b4a39-2817-4e6d-b0a5-9f8e7d6c5b4a"
	imageB       = "7d6c5b4a-3928-4e7f-a1b6-0a9f8e7d6c5b"
	imageUnknown = "8e7d6c5b-4a39-4f80-b2c7-1b0a9f8e7d6c"
)

// TestGetProjectImageUsageOverHTTP drives GET /api/v1/projects/{id}/images
// through the whole stack: the registry lookup, the project scope, the members
// of a meta-project, the fold of the instance histories, and the projection rows
// that describe the images.
//
// The subtests share one database, and each of them works in a cloud of its
// own, so no history reaches another's answer.
func TestGetProjectImageUsageOverHTTP(t *testing.T) {
	db := storetest.NewDB(t)
	logs := &lockedBuffer{}
	a := newAPIAtInstantLogging(t, db.Store, imagesNow, logs)

	_, adminToken := seedAPIToken(t, a.queries, auth.RoleAdmin, nil)

	t.Run("reports the hours a project's instances ran an image", func(t *testing.T) {
		const cloud, projectID = "os-images-single", "images-single"
		subject := seedProject(t, a, cloud, projectID)
		describeImage(t, a, cloud, projectID, imageA, "debian-13-golden", "debian", "13")
		runInstance(t, a, cloud, projectID, "inst-single", imageA, imagesStart, imagesStart.Add(6*time.Hour))

		rec := a.call(t, http.MethodGet, projectImagesPath(subject, imagesFrom, imagesTo), adminToken, nil)
		got := imageUsageOf(t, rec)

		if got.Project.Id != subject || got.Project.Cloud != cloud || got.Project.ExternalId != projectID {
			t.Errorf("project = %+v, want (%s, %s, %s)", got.Project, subject, cloud, projectID)
		}
		if len(got.Members) != 0 {
			t.Errorf("members = %+v, want none for a project that is not a meta-project", got.Members)
		}
		// Six active hours on two vCPUs and four gibibytes.
		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), name: ptr("debian-13-golden"),
			osDistro: ptr("debian"), osVersion: ptr("13"), instances: 1,
			coreHours: "12.0000", memoryHours: "24.0000",
		}})
		// The hours travel with four places, whatever the value.
		for _, member := range []string{`"core_hours":12.0000`, `"memory_hours":24.0000`} {
			if body := rec.Body.String(); !strings.Contains(body, member) {
				t.Errorf("body = %s, want it to carry %s", body, member)
			}
		}
	})

	t.Run("splits an instance rebuilt to another image into two rows", func(t *testing.T) {
		const cloud, projectID = "os-images-rebuild", "images-rebuild"
		subject := seedProject(t, a, cloud, projectID)
		describeImage(t, a, cloud, projectID, imageA, "debian-13-golden", "debian", "13")
		describeImage(t, a, cloud, projectID, imageB, "ubuntu-24.04", "ubuntu", "24.04")
		instance := fixture{cloud: cloud, resourceType: "instance", id: "inst-rebuild"}
		ingestEvents(t, a, fixturePlatform, cloud,
			inProject(instance.event("images-rebuild-create", "compute.instance.create.end",
				imagesStart, payloadOf("active", instanceSizeOn(imageA))), projectID),
			inProject(instance.event("images-rebuild-rebuild", "compute.instance.rebuild.end",
				imagesStart.Add(3*time.Hour), payloadOf("active", instanceSizeOn(imageB))), projectID),
			inProject(instance.event("images-rebuild-delete", "compute.instance.delete.end",
				imagesStart.Add(5*time.Hour), event.PayloadEnvelope{}), projectID))

		// The rebuild changes the size, so it opens an interval of its own.
		lifecycle := lifecycleOf(t, a.call(t, http.MethodGet,
			resourceLifecyclePath(cloud, "instance", "inst-rebuild"), adminToken, nil))
		if len(lifecycle.Intervals) != 2 {
			t.Fatalf("lifecycle intervals = %+v, want two, split at the rebuild", lifecycle.Intervals)
		}

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(subject, imagesFrom, imagesTo), adminToken, nil))
		assertImageRows(t, got.Images, []imageRowWant{
			{
				cloud: cloud, imageID: ptr(imageA), name: ptr("debian-13-golden"),
				osDistro: ptr("debian"), osVersion: ptr("13"), instances: 1,
				coreHours: "6.0000", memoryHours: "12.0000",
			},
			{
				cloud: cloud, imageID: ptr(imageB), name: ptr("ubuntu-24.04"),
				osDistro: ptr("ubuntu"), osVersion: ptr("24.04"), instances: 1,
				coreHours: "4.0000", memoryHours: "8.0000",
			},
		})
	})

	t.Run("covers the members of a meta-project over the window", func(t *testing.T) {
		const cloud = "os-images-meta"
		current := seedProject(t, a, cloud, "images-meta-current")
		former := seedProject(t, a, cloud, "images-meta-former")
		meta := seedMetaProject(t, a, "images-meta")
		// The former member left two weeks before the window opened.
		seedMembership(t, a, current, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		left := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
		seedMembership(t, a, former, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), &left)
		runInstance(t, a, cloud, "images-meta-current", "inst-meta-current", imageA,
			imagesStart, imagesStart.Add(2*time.Hour))
		runInstance(t, a, cloud, "images-meta-former", "inst-meta-former", imageA,
			imagesStart, imagesStart.Add(3*time.Hour))

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(meta, imagesFrom, imagesTo), adminToken, nil))

		if got.Project.Id != meta {
			t.Errorf("project id = %s, want the meta-project %s", got.Project.Id, meta)
		}
		wantMembers := []ProjectRef{{Id: current, Cloud: cloud, ExternalId: "images-meta-current"}}
		if !reflect.DeepEqual(got.Members, wantMembers) {
			t.Errorf("members = %+v, want %+v", got.Members, wantMembers)
		}
		// Two hours of the current member alone. The projection holds no row of
		// the image in this cloud, so nothing describes it.
		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), instances: 1,
			coreHours: "4.0000", memoryHours: "8.0000",
		}})

		t.Run("answers an empty window with no member and no row", func(t *testing.T) {
			rec := a.call(t, http.MethodGet, projectImagesPath(meta, imagesStart, imagesStart), adminToken, nil)

			got := imageUsageOf(t, rec)
			if len(got.Members) != 0 || len(got.Images) != 0 {
				t.Errorf("members = %+v, images = %+v, want neither", got.Members, got.Images)
			}
			if body := rec.Body.String(); !strings.Contains(body, `"members":[],`) ||
				!strings.Contains(body, `"images":[]`) {
				t.Errorf("body = %s, want it to carry both arrays empty", body)
			}
		})
	})

	t.Run("names each member whose membership overlaps the window once, in order", func(t *testing.T) {
		const firstCloud, secondCloud = "os-images-members-a", "os-images-members-b"
		meta := seedMetaProject(t, a, "images-members")
		january := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		march := func(day int) time.Time { return time.Date(2026, 3, day, 0, 0, 0, 0, time.UTC) }
		// One left at the instant the window opens and one joined at the instant
		// it closes: neither overlaps [from, to).
		left := imagesFrom
		seedMembership(t, a, seedProject(t, a, firstCloud, "images-members-left"), meta, january, &left)
		seedMembership(t, a, seedProject(t, a, firstCloud, "images-members-joined"), meta, imagesTo, nil)
		// Seeded before the members it sorts after.
		otherCloud := seedProject(t, a, secondCloud, "images-members-a")
		seedMembership(t, a, otherCloud, meta, march(10), nil)
		joined := seedProject(t, a, firstCloud, "images-members-z")
		seedMembership(t, a, joined, meta, march(10), nil)
		// A member twice inside the window is one member.
		twice := seedProject(t, a, firstCloud, "images-members-m")
		firstLeft, secondLeft := march(5), march(25)
		seedMembership(t, a, twice, meta, march(2), &firstLeft)
		seedMembership(t, a, twice, meta, march(20), &secondLeft)

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(meta, imagesFrom, imagesTo), adminToken, nil))

		want := []ProjectRef{
			{Id: twice, Cloud: firstCloud, ExternalId: "images-members-m"},
			{Id: joined, Cloud: firstCloud, ExternalId: "images-members-z"},
			{Id: otherCloud, Cloud: secondCloud, ExternalId: "images-members-a"},
		}
		if !reflect.DeepEqual(got.Members, want) {
			t.Errorf("members = %+v, want %+v", got.Members, want)
		}
	})

	t.Run("counts an instance moved between two members once", func(t *testing.T) {
		const cloud = "os-images-meta-moved"
		gave := seedProject(t, a, cloud, "images-moved-gave")
		took := seedProject(t, a, cloud, "images-moved-took")
		meta := seedMetaProject(t, a, "images-moved")
		seedMembership(t, a, gave, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		seedMembership(t, a, took, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		// Both members hold an event of the instance, so it is part of the
		// history of each of them.
		instance := fixture{cloud: cloud, resourceType: "instance", id: "inst-moved"}
		ingestEvents(t, a, fixturePlatform, cloud,
			inProject(instance.event("images-moved-create", "compute.instance.create.end",
				imagesStart, payloadOf("active", instanceSizeOn(imageA))), "images-moved-gave"),
			inProject(instance.event("images-moved-transfer", "compute.instance.update",
				imagesStart.Add(2*time.Hour), payloadOf("active", instanceSizeOn(imageA))), "images-moved-took"),
			inProject(instance.event("images-moved-delete", "compute.instance.delete.end",
				imagesStart.Add(5*time.Hour), event.PayloadEnvelope{}), "images-moved-took"))

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(meta, imagesFrom, imagesTo), adminToken, nil))

		// Five hours on two vCPUs and four gibibytes, two of them under the member
		// that gave the instance away and three under the one that took it.
		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), instances: 1,
			coreHours: "10.0000", memoryHours: "20.0000",
		}})
	})

	t.Run("answers a meta-project without a membership in the window with nothing", func(t *testing.T) {
		const cloud = "os-images-meta-empty"
		member := seedProject(t, a, cloud, "images-meta-empty-member")
		meta := seedMetaProject(t, a, "images-meta-empty")
		left := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		seedMembership(t, a, member, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), &left)
		runInstance(t, a, cloud, "images-meta-empty-member", "inst-meta-empty", imageA,
			imagesStart, imagesStart.Add(time.Hour))

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(meta, imagesFrom, imagesTo), adminToken, nil))

		if len(got.Members) != 0 || len(got.Images) != 0 {
			t.Errorf("members = %+v, images = %+v, want neither", got.Members, got.Images)
		}
	})

	t.Run("describes an image the projection holds no row of with nulls", func(t *testing.T) {
		const cloud, projectID = "os-images-unknown", "images-unknown"
		subject := seedProject(t, a, cloud, projectID)
		runInstance(t, a, cloud, projectID, "inst-unknown-image", imageUnknown,
			imagesStart, imagesStart.Add(time.Hour))
		// Booted from a volume before a sync booked its image: the size names none.
		runInstance(t, a, cloud, projectID, "inst-volume-booted", "",
			imagesStart, imagesStart.Add(2*time.Hour))

		rec := a.call(t, http.MethodGet, projectImagesPath(subject, imagesFrom, imagesTo), adminToken, nil)
		got := imageUsageOf(t, rec)

		assertImageRows(t, got.Images, []imageRowWant{
			{cloud: cloud, imageID: ptr(imageUnknown), instances: 1, coreHours: "2.0000", memoryHours: "4.0000"},
			{cloud: cloud, instances: 1, coreHours: "4.0000", memoryHours: "8.0000"},
		})
		// Null, rather than left out: every row carries every member.
		if body := rec.Body.String(); !strings.Contains(body, `"image_id":null`) ||
			!strings.Contains(body, `"name":null`) {
			t.Errorf("body = %s, want the members it has nothing for as null", body)
		}
	})

	t.Run("describes an image another project owns to a project token", func(t *testing.T) {
		const cloud, projectID = "os-images-public", "images-public"
		subject := seedProject(t, a, cloud, projectID)
		// A public image, uploaded by a project the token does not reach.
		describeImage(t, a, cloud, "images-public-admin", imageA, "debian-13-golden", "debian", "13")
		runInstance(t, a, cloud, projectID, "inst-public", imageA, imagesStart, imagesStart.Add(time.Hour))
		_, token := seedAPIToken(t, a.queries, auth.RoleProject, []uuid.UUID{subject})

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(subject, imagesFrom, imagesTo), token, nil))

		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), name: ptr("debian-13-golden"),
			osDistro: ptr("debian"), osVersion: ptr("13"), instances: 1,
			coreHours: "2.0000", memoryHours: "4.0000",
		}})
	})

	t.Run("describes an image deleted since an instance ran it", func(t *testing.T) {
		const cloud, projectID = "os-images-deleted", "images-deleted"
		subject := seedProject(t, a, cloud, projectID)
		describeImage(t, a, cloud, projectID, imageA, "debian-13-golden", "debian", "13")
		runInstance(t, a, cloud, projectID, "inst-deleted-image", imageA, imagesStart, imagesStart.Add(time.Hour))
		image := fixture{cloud: cloud, resourceType: "image", id: imageA}
		ingestEvents(t, a, fixturePlatform, cloud,
			inProject(image.event("images-deleted-delete", "image.delete",
				imagesStart.Add(2*time.Hour), event.PayloadEnvelope{}), projectID))

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(subject, imagesFrom, imagesTo), adminToken, nil))

		// The row keeps the size the image last had.
		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), name: ptr("debian-13-golden"),
			osDistro: ptr("debian"), osVersion: ptr("13"), instances: 1,
			coreHours: "2.0000", memoryHours: "4.0000",
		}})
	})

	t.Run("answers a project token for its own project and nothing else", func(t *testing.T) {
		const cloud = "os-images-scope"
		own := seedProject(t, a, cloud, "images-scope-own")
		foreign := seedProject(t, a, cloud, "images-scope-foreign")
		meta := seedMetaProject(t, a, "images-scope-meta")
		seedMembership(t, a, own, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		runInstance(t, a, cloud, "images-scope-own", "inst-scope-own", imageA,
			imagesStart, imagesStart.Add(time.Hour))
		_, token := seedAPIToken(t, a.queries, auth.RoleProject, []uuid.UUID{own})
		// Even a scope that names the meta-project reaches none of its members.
		_, metaToken := seedAPIToken(t, a.queries, auth.RoleProject, []uuid.UUID{meta})

		got := imageUsageOf(t, a.call(t, http.MethodGet,
			projectImagesPath(own, imagesFrom, imagesTo), token, nil))
		assertImageRows(t, got.Images, []imageRowWant{{
			cloud: cloud, imageID: ptr(imageA), instances: 1, coreHours: "2.0000", memoryHours: "4.0000",
		}})

		unknown := a.call(t, http.MethodGet, projectImagesPath(uuid.New(), imagesFrom, imagesTo), token, nil)
		refused := map[string]*httptest.ResponseRecorder{
			"a project outside the token's scope": a.call(t, http.MethodGet,
				projectImagesPath(foreign, imagesFrom, imagesTo), token, nil),
			"a meta-project": a.call(t, http.MethodGet,
				projectImagesPath(meta, imagesFrom, imagesTo), token, nil),
			"a meta-project the token's scope names": a.call(t, http.MethodGet,
				projectImagesPath(meta, imagesFrom, imagesTo), metaToken, nil),
			"an unknown id": unknown,
		}
		for name, rec := range refused {
			assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
			if !bytes.Equal(rec.Body.Bytes(), unknown.Body.Bytes()) {
				t.Errorf("the body of %s = %s, want the %s of an unknown id", name, rec.Body, unknown.Body)
			}
		}
	})

	t.Run("refuses an instance history longer than one report folds", func(t *testing.T) {
		const cloud = "os-images-long"
		first := seedProject(t, a, cloud, "images-long-first")
		second := seedProject(t, a, cloud, "images-long-second")
		meta := seedMetaProject(t, a, "images-long")
		seedMembership(t, a, first, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		seedMembership(t, a, second, meta, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		// One event past the bound across the two members, each below it on its
		// own, written through the pool for the reason the summary's test gives.
		half := (maxImageReportEvents + 1) / 2
		for _, member := range []struct {
			projectID string
			events    int
		}{
			{"images-long-first", half},
			{"images-long-second", maxImageReportEvents + 1 - half},
		} {
			if _, err := a.store.Pool().Exec(t.Context(),
				`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
				                     resource_type, resource_id, project_id, source, payload)
				 SELECT $4 || '-' || n, $1::timestamptz + (n * INTERVAL '1 second'),
				        'compute.instance.update', $2, $3, 'instance', 'inst-' || $4, $4, 'collector',
				        '{"state": "active"}'::jsonb
				 FROM generate_series(1, $5::int) AS n`,
				imagesFrom, fixturePlatform, cloud, member.projectID, member.events); err != nil {
				t.Fatalf("writing an instance history of %s: %v", member.projectID, err)
			}
		}

		rec := a.call(t, http.MethodGet, projectImagesPath(meta, imagesFrom, imagesTo), adminToken, nil)

		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeHistoryTooLong)
		line := logs.lineWith(t, "refusing an instance history above the bound")
		if line == nil {
			t.Fatalf("log = %s, want a line refusing the history", logs)
		}
		if line["level"] != "WARN" || line["project_id"] != "images-long" ||
			line["bound"] != float64(maxImageReportEvents) {
			t.Errorf("log line = %v, want a WARN naming the meta-project and the bound", line)
		}
	})

	t.Run("refuses a request without a window", func(t *testing.T) {
		subject := seedProject(t, a, "os-images-window", "images-window")
		for _, query := range []string{
			"?from=" + instant(imagesFrom),
			"?to=" + instant(imagesTo),
			"",
		} {
			rec := a.call(t, http.MethodGet, projectPath(subject)+"/images"+query, adminToken, nil)
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
		}
	})

	t.Run("refuses a request this API cannot authenticate", func(t *testing.T) {
		subject := seedProject(t, a, "os-images-anonymous", "images-anonymous")

		rec := a.call(t, http.MethodGet, projectImagesPath(subject, imagesFrom, imagesTo), "", nil)

		assertChallenged(t, rec)
	})

	t.Run("answers a stored size that is not an object with a 500", func(t *testing.T) {
		const cloud, projectID = "os-images-undecodable", "images-undecodable"
		subject := seedProject(t, a, cloud, projectID)
		runInstance(t, a, cloud, projectID, "inst-undecodable", imageA, imagesStart, imagesStart.Add(time.Hour))
		if _, err := a.store.Pool().Exec(t.Context(),
			`UPDATE events SET payload = '{"state": "active", "size": 1}'
			 WHERE cloud = $1 AND event_id = $2`, cloud, "inst-undecodable-create"); err != nil {
			t.Fatalf("writing a size that is not an object: %v", err)
		}

		rec := a.call(t, http.MethodGet, projectImagesPath(subject, imagesFrom, imagesTo), adminToken, nil)

		assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
		if got, want := problemDetail(t, rec), "the image usage could not be read"; got != want {
			t.Errorf("detail = %q, want %q", got, want)
		}
	})
}

// instanceSizeOn is a size the seeded (openstack, instance) schema accepts: two
// vCPUs and four gibibytes, on image when it is not empty.
func instanceSizeOn(image string) map[string]any {
	size := map[string]any{"vcpus": 2, "ram_gb": 4, "disk_gb": 20, "flavor": "m1.small"}
	if image != "" {
		size["image_id"] = image
	}
	return size
}

// runInstance ingests one instance of a project that ran image from start to
// end, active the whole time. Its events are named after the instance, so a
// test can address one of them.
func runInstance(t *testing.T, a api, cloud, projectID, id, image string, start, end time.Time) {
	t.Helper()

	instance := fixture{cloud: cloud, resourceType: "instance", id: id}
	ingestEvents(t, a, fixturePlatform, cloud,
		inProject(instance.event(id+"-create", "compute.instance.create.end", start,
			payloadOf("active", instanceSizeOn(image))), projectID),
		inProject(instance.event(id+"-delete", "compute.instance.delete.end", end,
			event.PayloadEnvelope{}), projectID))
}

// describeImage ingests the upload of one image of a project, which is what
// gives the image the projection row the report describes it by.
func describeImage(t *testing.T, a api, cloud, projectID, id, name, osDistro, osVersion string) {
	t.Helper()

	image := fixture{cloud: cloud, resourceType: "image", id: id}
	ingestEvents(t, a, fixturePlatform, cloud,
		inProject(image.event(cloud+"-"+id+"-upload", "image.create", imagesFrom.AddDate(0, -1, 0),
			payloadOf("active", map[string]any{
				"size_gb": 2, "name": name, "os_distro": osDistro, "os_version": osVersion,
			})), projectID))
}

// seedMetaProject registers one meta-project, which carries its platform as its
// cloud (migrations/reporting/0010_reserve_virtual_platforms.sql).
func seedMetaProject(t *testing.T, a api, externalID string) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	if err := a.store.Pool().QueryRow(t.Context(),
		`INSERT INTO projects (platform, cloud, external_id) VALUES ('meta', 'meta', $1) RETURNING id`,
		externalID).Scan(&id); err != nil {
		t.Fatalf("inserting the meta-project %s: %v", externalID, err)
	}
	return id
}

// seedMembership records that member was a member_of meta over [from, to), or
// from on when to is nil.
func seedMembership(t *testing.T, a api, member, meta uuid.UUID, from time.Time, to *time.Time) {
	t.Helper()

	if _, err := a.store.Pool().Exec(t.Context(),
		`INSERT INTO project_relations (source_id, target_id, relation_type, valid_from, valid_to)
		 VALUES ($1, $2, 'member_of', $3, $4)`, member, meta, from, to); err != nil {
		t.Fatalf("inserting the membership of %s in %s: %v", member, meta, err)
	}
}

// projectImagesPath is the image report of one project over one window, as the
// query string carries it.
func projectImagesPath(id uuid.UUID, from, to time.Time) string {
	return projectPath(id) + "/images?from=" + instant(from) + "&to=" + instant(to)
}

// imageUsageOf decodes the answer of an image report call, which the contract
// promises is a 200 carrying the project, its members, and the rows.
func imageUsageOf(t *testing.T, rec *httptest.ResponseRecorder) ProjectImageUsage {
	t.Helper()

	if got := rec.Code; got != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %q)", got, http.StatusOK, rec.Body)
	}
	if got, want := rec.Header().Get("Content-Type"), "application/json"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}

	var got ProjectImageUsage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding the body %q: %v", rec.Body.String(), err)
	}
	if got.Members == nil || got.Images == nil {
		t.Errorf("body %q carries members or images as null, want arrays", rec.Body)
	}
	return got
}

// imageRowWant is one row of the report as a test expects it, with the hours in
// the four places the answer renders them at. A nil member is one the answer
// carries as null.
type imageRowWant struct {
	cloud                              string
	imageID, name, osDistro, osVersion *string
	instances                          int
	coreHours, memoryHours             string
}

// assertImageRows holds the rows of an answer against what a test expects, in
// order and in full.
func assertImageRows(t *testing.T, got []ImageUsage, want []imageRowWant) {
	t.Helper()

	rows := make([]imageRowWant, 0, len(got))
	for _, row := range got {
		rows = append(rows, imageRowWant{
			cloud: row.Cloud, imageID: row.ImageId, name: row.Name,
			osDistro: row.OsDistro, osVersion: row.OsVersion, instances: row.Instances,
			coreHours: row.CoreHours.StringFixed(4), memoryHours: row.MemoryHours.StringFixed(4),
		})
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("images = %s, want %s", renderImageRows(rows), renderImageRows(want))
	}
}

// renderImageRows spells rows out with their pointers followed, so a failure
// says what differs.
func renderImageRows(rows []imageRowWant) string {
	text := func(value *string) string {
		if value == nil {
			return "null"
		}
		return *value
	}
	var b strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&b, "\n\t%s %s name=%s os=%s/%s instances=%d core=%s memory=%s",
			row.cloud, text(row.imageID), text(row.name), text(row.osDistro), text(row.osVersion),
			row.instances, row.coreHours, row.memoryHours)
	}
	return b.String()
}

// ptr is a pointer to value, the form the answer carries a nullable member in.
func ptr(value string) *string {
	return &value
}
