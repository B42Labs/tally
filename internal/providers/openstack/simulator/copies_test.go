package simulator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// billableDigest is the SHA-256 over the billable transitions of seed 1 over
// July 2026 on testCloud that are not a volume snapshot or a volume backup, one
// line per transition in schedule order. It was taken from the generator as it
// stood before the snapshots and the backups joined the month.
const billableDigest = "84657152d3bdaff0d08567410d117d0e91737b3316b70474c67c0b48f4fead01"

// TestCopiesLeaveTheRestOfTheMonthAsItWas is the guard on the two streams the
// copies draw from. Every instant, resource id, and message id the collector
// books for the rest of the month is the one it booked before the copies
// existed, so a deployment that replays a month it already ingested gets the
// same events and deduplicates them.
func TestCopiesLeaveTheRestOfTheMonthAsItWas(t *testing.T) {
	month, err := GenerateMonth(1, july2026, july2026.AddDate(0, 1, 0), testCloud, Faults{})
	if err != nil {
		t.Fatalf("GenerateMonth() error = %v, want nil", err)
	}

	digest := sha256.New()
	copies := 0
	for _, transition := range month.Schedule.Billable() {
		if transition.volumeCopy {
			copies++
			continue
		}
		_, _ = fmt.Fprintf(digest, "%s %s %s %s\n", transition.At.UTC().Format(time.RFC3339),
			transition.EventType, transition.ResourceID, transition.MessageID)
	}

	if got := hex.EncodeToString(digest.Sum(nil)); got != billableDigest {
		t.Errorf("the billable month of seed 1 hashes to %s, want %s: an instant, a resource id, or "+
			"a message id the collector books moved", got, billableDigest)
	}
	// A month without a marked transition would pass the digest while the
	// copies were never generated.
	if copies == 0 {
		t.Error("the month marks no booked transition as a copy, want the snapshots and the backups")
	}
}

// TestCopiesGrowJulyByTheDocumentedFigures pins the figures the guides state
// for seed 1 over July 2026 with every switch off, and what each classic
// project holds: two snapshots and two backups, of which one each is deleted
// inside the month. The snapshot of the spare volume is the accepting
// project's.
func TestCopiesGrowJulyByTheDocumentedFigures(t *testing.T) {
	schedule := generateMonth(t, 1, july2026, testCloud)

	types := map[string]struct{}{}
	for _, transition := range schedule {
		types[transition.EventType] = struct{}{}
	}
	if got, want := len(schedule), 15777; got != want {
		t.Errorf("the month renders %d notifications, want %d", got, want)
	}
	if got, want := len(schedule.Billable()), 2219; got != want {
		t.Errorf("the month books %d notifications, want %d", got, want)
	}
	if got, want := len(types), 95; got != want {
		t.Errorf("the month renders %d distinct event types, want %d", got, want)
	}

	g := buildMonth(t, 1)
	perProject := map[string]map[string]int{}
	for _, transition := range g.schedule {
		if !strings.HasPrefix(transition.EventType, "snapshot.") &&
			!strings.HasPrefix(transition.EventType, "backup.") {
			continue
		}
		if perProject[transition.ProjectID] == nil {
			perProject[transition.ProjectID] = map[string]int{}
		}
		perProject[transition.ProjectID][transition.EventType]++
	}
	want := map[string]int{
		"snapshot.create.start": 2, "snapshot.create.end": 2,
		"snapshot.delete.start": 1, "snapshot.delete.end": 1,
		"backup.create.start": 2, "backup.create.end": 2,
		"backup.delete.start": 1, "backup.delete.end": 1,
	}
	if len(perProject) != len(g.projects) {
		t.Errorf("%d projects hold a copy, want the %d classic ones", len(perProject), len(g.projects))
	}
	for _, p := range g.projects {
		got := perProject[p.id]
		for eventType, count := range want {
			if got[eventType] != count {
				t.Errorf("project %s renders %d %s, want %d", p.id, got[eventType], eventType, count)
			}
		}
	}
}

// TestCopiesFollowTheirVolumes holds the copies of a February against the
// volumes they were taken of. February is the shortest month, which is where
// the first instance's volume is deleted earliest: no earlier than the
// eighteenth day.
func TestCopiesFollowTheirVolumes(t *testing.T) {
	from := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	schedule := generateMonth(t, 1, from, testCloud)

	// What the volumes of the month did, by volume id.
	sizes := map[string]any{}
	deletedAt := map[string]time.Time{}
	acceptedAt := map[string]time.Time{}
	acceptedBy := map[string]string{}
	for _, transition := range schedule {
		switch transition.EventType {
		case "volume.create.end":
			sizes[transition.ResourceID] = transition.Payload["size"]
		case "volume.delete.end":
			deletedAt[transition.ResourceID] = transition.At
		case "volume.transfer.accept.end":
			acceptedAt[transition.ResourceID] = transition.At
			acceptedBy[transition.ResourceID] = transition.ProjectID
		}
	}

	snapshotDeleted := map[string]time.Time{}
	backupDeleted := map[string]bool{}
	var snapshots, backups []Transition
	for _, transition := range schedule {
		isSnapshot := strings.HasPrefix(transition.EventType, "snapshot.")
		isBackup := strings.HasPrefix(transition.EventType, "backup.")
		if !isSnapshot && !isBackup {
			continue
		}
		if transition.At.Before(from) || !transition.At.Before(to) {
			t.Errorf("%s of %s lies at %s, want it inside [%s, %s)", transition.EventType,
				transition.ResourceID, transition.At.Format(time.RFC3339), from.Format(time.RFC3339),
				to.Format(time.RFC3339))
		}
		switch transition.EventType {
		case "snapshot.create.end":
			snapshots = append(snapshots, transition)
		case "backup.create.end":
			backups = append(backups, transition)
		case "snapshot.delete.end":
			snapshotDeleted[transition.ResourceID] = transition.At
		case "backup.delete.end":
			backupDeleted[transition.ResourceID] = true
		}
	}
	if len(snapshots) != 2*projectCount || len(backups) != 2*projectCount {
		t.Fatalf("the month creates %d snapshots and %d backups, want %d of each",
			len(snapshots), len(backups), 2*projectCount)
	}

	for _, s := range snapshots {
		volumeID, _ := s.Payload["volume_id"].(string)
		if got, want := s.Payload["volume_size"], sizes[volumeID]; got != want {
			t.Errorf("snapshot %s is sized %v, want the %v of its volume %s", s.ResourceID, got, want, volumeID)
		}
		if at, deleted := snapshotDeleted[s.ResourceID]; deleted {
			// The snapshot of a volume that is deleted inside the month goes
			// first: cinder refuses to delete a volume that still has one.
			gone, ok := deletedAt[volumeID]
			if !ok || !at.Before(gone) {
				t.Errorf("snapshot %s is deleted at %s and its volume %s at %s, want the snapshot first",
					s.ResourceID, at.Format(time.RFC3339), volumeID, gone.Format(time.RFC3339))
			}
			continue
		}
		// The snapshot that outlives the month is the spare volume's, taken by
		// the project the volume moved to once it moved.
		accepted, ok := acceptedAt[volumeID]
		if !ok || !s.At.After(accepted) {
			t.Errorf("snapshot %s of %s is taken at %s, want it after the transfer at %s", s.ResourceID,
				volumeID, s.At.Format(time.RFC3339), accepted.Format(time.RFC3339))
		}
		if s.ProjectID != acceptedBy[volumeID] {
			t.Errorf("snapshot %s is taken by %s, want the accepting project %s", s.ResourceID,
				s.ProjectID, acceptedBy[volumeID])
		}
	}

	for _, b := range backups {
		volumeID, _ := b.Payload["volume_id"].(string)
		if got, want := b.Payload["size"], sizes[volumeID]; got != want {
			t.Errorf("backup %s is sized %v, want the %v of its volume %s", b.ResourceID, got, want, volumeID)
		}
		if b.Payload["parent_id"] != nil {
			if !backupDeleted[b.ResourceID] {
				t.Errorf("the incremental backup %s is not deleted, want it deleted inside the month", b.ResourceID)
			}
			continue
		}
		// The full backup outlives the volume it was taken of.
		if backupDeleted[b.ResourceID] {
			t.Errorf("the full backup %s is deleted, want it to outlive the month", b.ResourceID)
		}
		if gone, ok := deletedAt[volumeID]; !ok || !gone.After(b.At) {
			t.Errorf("the volume %s of the full backup %s is deleted at %s, want it deleted inside "+
				"the month after the backup", volumeID, b.ResourceID, gone.Format(time.RFC3339))
		}
	}
}

// TestTheFirstSnapshotGoesBeforeItsVolumeInEveryMonth holds the window of the
// first snapshot's delete to the earliest instant its volume is deleted at.
// TestCopiesFollowTheirVolumes checks one seed of one February, and this holds
// the two bounds the draws of every seed and every month lie inside.
func TestTheFirstSnapshotGoesBeforeItsVolumeInEveryMonth(t *testing.T) {
	// A February of a common year is the shortest month, which is where the
	// first instance and its volumes are deleted earliest.
	const shortestMonth = 28 * day
	if earliest := shortestMonth - firstInstanceDeleteLead; firstSnapshotDeletedBy > earliest {
		t.Errorf("the first snapshot is deleted as late as %s into the month and its volume as early "+
			"as %s, want the snapshot deleted first", firstSnapshotDeletedBy, earliest)
	}
}

// TestCopiesReachForNeitherTheShapeNorTheIdentifierStream is the guard on the
// rule copies.go exists for, checked on the file the way the noise is: a draw
// from the shape or the identifier stream moves the rest of the month, and
// every other case here would still pass.
func TestCopiesReachForNeitherTheShapeNorTheIdentifierStream(t *testing.T) {
	const file = "copies.go"

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, filepath.Clean(file), nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}

	draws := map[string]int{}
	ast.Inspect(parsed, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch name := selector.Sel.Name; name {
		case "shape", "identifiers":
			t.Errorf("%s reaches for %s, want the copies to draw from their own two streams",
				fset.Position(selector.Pos()), name)
		case "copyShape", "copyIDs":
			draws[name]++
		}
		return true
	})

	for _, stream := range []string{"copyShape", "copyIDs"} {
		if draws[stream] == 0 {
			t.Errorf("%s takes nothing from %s, want the copies drawn from it: the case is looking "+
				"at the wrong file or at the wrong name", file, stream)
		}
	}
}

// TestCopiesTakeTheirMessageIdsFromTheirOwnStream replays the copy identifier
// stream: four ids per classic project name the copies, and the message ids of
// the booked copies follow in schedule order.
func TestCopiesTakeTheirMessageIdsFromTheirOwnStream(t *testing.T) {
	schedule := generateMonth(t, 1, july2026, testCloud)

	stream := copyIdentifiers(1, testCloud, july2026)
	for range 4 * projectCount {
		stream.nextUUID()
	}

	marked := 0
	for _, transition := range schedule {
		if !transition.volumeCopy {
			continue
		}
		marked++
		if want := stream.nextUUID(); transition.MessageID != want {
			t.Fatalf("copy %d (%s of %s) carries the message id %s, want %s from the copy stream",
				marked, transition.EventType, transition.ResourceID, transition.MessageID, want)
		}
	}
	// Two snapshot creates, one snapshot delete, two backup creates and one
	// backup delete per classic project.
	if want := 6 * projectCount; marked != want {
		t.Errorf("the month marks %d transitions as copies, want %d", marked, want)
	}
}

// TestOracleStatesTheCopiesWithTheirSizes writes the oracle of seed 1 and reads
// it back: a snapshot is stated with its size alone, and a backup with its size
// and whether it is full or incremental.
func TestOracleStatesTheCopiesWithTheirSizes(t *testing.T) {
	month, err := GenerateMonth(1, july2026, july2026.AddDate(0, 1, 0), testCloud, Faults{})
	if err != nil {
		t.Fatalf("GenerateMonth() error = %v, want nil", err)
	}
	path := filepath.Join(t.TempDir(), "oracle.json")
	if err := WriteOracle(path, month.Oracle); err != nil {
		t.Fatalf("WriteOracle() error = %v, want nil", err)
	}
	oracle, err := ReadOracle(path)
	if err != nil {
		t.Fatalf("ReadOracle() error = %v, want nil", err)
	}

	if oracle.Format != 7 {
		t.Errorf("the oracle states format %d, want 7", oracle.Format)
	}
	resources := map[string]int{}
	kinds := map[string]int{}
	for _, resource := range oracle.Resources {
		switch resource.ResourceType {
		case typeVolumeSnapshot, typeVolumeBackup:
		default:
			continue
		}
		resources[resource.ResourceType]++
		for _, interval := range resource.Intervals {
			if interval.State != stateAvailable {
				t.Errorf("%s %s is stated %s, want %s", resource.ResourceType, resource.ResourceID,
					interval.State, stateAvailable)
			}
			if sizeInt(interval.Size, "size_gb") <= 0 {
				t.Errorf("%s %s is stated with size %v, want a size_gb", resource.ResourceType,
					resource.ResourceID, interval.Size)
			}
			members := len(interval.Size)
			if resource.ResourceType == typeVolumeBackup {
				kinds[sizeString(interval.Size, "type")]++
				members--
			}
			if members != 1 {
				t.Errorf("%s %s is stated with size %v, want size_gb and nothing besides it but a "+
					"backup's type", resource.ResourceType, resource.ResourceID, interval.Size)
			}
		}
	}
	for _, resourceType := range []string{typeVolumeSnapshot, typeVolumeBackup} {
		if resources[resourceType] != 2*projectCount {
			t.Errorf("the oracle states %d %s, want %d", resources[resourceType], resourceType, 2*projectCount)
		}
	}
	if kinds["full"] != projectCount || kinds["incremental"] != projectCount || len(kinds) != 2 {
		t.Errorf("the oracle states backups of the types %v, want %d full and %d incremental",
			kinds, projectCount, projectCount)
	}
}
