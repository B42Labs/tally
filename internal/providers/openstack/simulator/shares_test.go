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

// billableDigestBeforeShares is the SHA-256 over the billable transitions of
// seed 1 over July 2026 on testCloud that are not a file share, one line per
// transition in schedule order. It was taken from the generator as it stood
// before the shares joined the month, so it holds the snapshots and the backups
// that billableDigest leaves out.
const billableDigestBeforeShares = "319e2468c00b4571be5307f1efa638cfe3e434c59ffd2c1b084b110a0eaaaef6"

// TestSharesLeaveTheRestOfTheMonthAsItWas is the guard on every stream the
// month drew from before the shares joined it. Every instant, resource id, and
// message id the collector books for the rest of the month, the copies
// included, is the one it booked before, so a deployment that replays a month
// it already ingested gets the same events and deduplicates them.
func TestSharesLeaveTheRestOfTheMonthAsItWas(t *testing.T) {
	month, err := GenerateMonth(1, july2026, july2026.AddDate(0, 1, 0), testCloud, Faults{})
	if err != nil {
		t.Fatalf("GenerateMonth() error = %v, want nil", err)
	}

	digest := sha256.New()
	shares := 0
	for _, transition := range month.Schedule.Billable() {
		if transition.share {
			shares++
			continue
		}
		_, _ = fmt.Fprintf(digest, "%s %s %s %s\n", transition.At.UTC().Format(time.RFC3339),
			transition.EventType, transition.ResourceID, transition.MessageID)
	}

	if got := hex.EncodeToString(digest.Sum(nil)); got != billableDigestBeforeShares {
		t.Errorf("the billable month of seed 1 hashes to %s, want %s: an instant, a resource id, or "+
			"a message id the collector books moved", got, billableDigestBeforeShares)
	}
	// A month without a marked transition would pass the digest while the
	// shares were never generated.
	if shares == 0 {
		t.Error("the month marks no booked transition as a share's, want the shares of every " +
			"classic project")
	}
}

// TestSharesGrowJulyByTheDocumentedFigures pins the figures the guides state
// for seed 1 over July 2026 with every switch off, what the shares add to them
// as noise, and what each classic project holds: two shares, of which one is
// extended, shrunk and kept and the other deleted inside the month.
func TestSharesGrowJulyByTheDocumentedFigures(t *testing.T) {
	schedule := generateMonth(t, 1, july2026, testCloud)

	rendered := map[string]int{}
	for _, transition := range schedule {
		rendered[transition.EventType]++
	}

	// The .start of every operation is noise: the collector skips it, and the
	// two shares of every project each start a create.
	for eventType, want := range map[string]int{
		"share.create.start": 2 * projectCount,
		"share.extend.start": projectCount,
		"share.shrink.start": projectCount,
		"share.delete.start": projectCount,
	} {
		if got := rendered[eventType]; got != want {
			t.Errorf("the month renders %d %s, want %d", got, eventType, want)
		}
	}
	for _, transition := range schedule {
		if strings.HasPrefix(transition.EventType, "share.") &&
			strings.HasSuffix(transition.EventType, ".start") && !transition.noise {
			t.Errorf("%s of %s is booked, want every .start of a share rendered as noise",
				transition.EventType, transition.ResourceID)
		}
	}

	g := buildMonth(t, 1)
	perProject := map[string]map[string]int{}
	for _, transition := range g.schedule {
		if !strings.HasPrefix(transition.EventType, "share.") || transition.noise {
			continue
		}
		if perProject[transition.ProjectID] == nil {
			perProject[transition.ProjectID] = map[string]int{}
		}
		perProject[transition.ProjectID][transition.EventType]++
	}
	want := map[string]int{
		"share.create.end": 2, "share.extend.end": 1, "share.shrink.end": 1, "share.delete.end": 1,
	}
	if len(perProject) != len(g.projects) {
		t.Errorf("%d projects hold a share, want the %d classic ones", len(perProject), len(g.projects))
	}
	for _, p := range g.projects {
		if len(p.shares) != 2 {
			t.Errorf("project %s holds %d shares, want 2", p.id, len(p.shares))
		}
		got := perProject[p.id]
		for eventType, count := range want {
			if got[eventType] != count {
				t.Errorf("project %s books %d %s, want %d", p.id, got[eventType], eventType, count)
			}
		}
	}
}

// shareSteps is what the schedule of a month says about one share, in schedule
// order: each booked transition, and the .start that went before it.
type shareSteps struct {
	booked []Transition
	starts []Transition
}

// TestSharesAreExtendedShrunkAndDeletedInEveryMonth holds the shares of every
// month of a year against the life shares.go gives them. February is the
// shortest month, which is where the delete of the scratch share lies closest
// to the month's end.
func TestSharesAreExtendedShrunkAndDeletedInEveryMonth(t *testing.T) {
	for month := time.January; month <= time.December; month++ {
		from := time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 1, 0)
		t.Run(month.String(), func(t *testing.T) {
			schedule := generateMonth(t, 1, from, testCloud)

			steps := map[string]*shareSteps{}
			var order []string
			for _, transition := range schedule {
				if !strings.HasPrefix(transition.EventType, "share.") {
					continue
				}
				if transition.At.Before(from) || !transition.At.Before(to) {
					t.Errorf("%s of %s lies at %s, want it inside [%s, %s)", transition.EventType,
						transition.ResourceID, transition.At.Format(time.RFC3339),
						from.Format(time.RFC3339), to.Format(time.RFC3339))
				}
				s := steps[transition.ResourceID]
				if s == nil {
					s = &shareSteps{}
					steps[transition.ResourceID] = s
					order = append(order, transition.ResourceID)
				}
				if transition.noise {
					s.starts = append(s.starts, transition)
				} else {
					s.booked = append(s.booked, transition)
				}
			}
			if len(steps) != 2*projectCount {
				t.Fatalf("the month names %d shares, want %d", len(steps), 2*projectCount)
			}

			kept, deleted := 0, 0
			for _, id := range order {
				s := steps[id]
				switch payloadName(s.booked[0]) {
				case "data":
					kept++
					checkShareLife(t, id, s, shareTypeDefault,
						[]string{"share.create.end", "share.extend.end", "share.shrink.end"},
						[]int{100, 200, 150}, []int{100, 100, 200})
				case "scratch":
					deleted++
					checkShareLife(t, id, s, shareTypeReplicated,
						[]string{"share.create.end", "share.delete.end"},
						[]int{50, 50}, []int{50, 50})
				default:
					t.Errorf("share %s is named %v, want data or scratch", id, s.booked[0].Payload["name"])
				}
			}
			if kept != projectCount || deleted != projectCount {
				t.Errorf("the month holds %d data and %d scratch shares, want %d of each", kept, deleted,
					projectCount)
			}
		})
	}
}

// checkShareLife holds the steps of one share to the booked types in their
// order, the size each of them states, and the size the .start before each of
// them states. Every step names the share's type, and every .start goes before
// the step it starts.
func checkShareLife(t *testing.T, id string, s *shareSteps, shareType string, types []string,
	sizes, startSizes []int,
) {
	t.Helper()

	if len(s.booked) != len(types) || len(s.starts) != len(types) {
		t.Errorf("share %s books %d steps and starts %d, want %d of each", id, len(s.booked),
			len(s.starts), len(types))
		return
	}
	for i, step := range s.booked {
		start := s.starts[i]
		if step.EventType != types[i] {
			t.Errorf("step %d of share %s is %s, want %s", i, id, step.EventType, types[i])
		}
		if want := strings.TrimSuffix(types[i], ".end") + ".start"; start.EventType != want {
			t.Errorf("the start before step %d of share %s is %s, want %s", i, id, start.EventType, want)
		}
		if !start.At.Before(step.At) {
			t.Errorf("%s of share %s lies at %s and its start at %s, want the start first", step.EventType,
				id, step.At.Format(time.RFC3339), start.At.Format(time.RFC3339))
		}
		if i > 0 && !s.booked[i-1].At.Before(start.At) {
			t.Errorf("%s of share %s starts at %s, want it after %s at %s", step.EventType, id,
				start.At.Format(time.RFC3339), s.booked[i-1].EventType,
				s.booked[i-1].At.Format(time.RFC3339))
		}
		if got := step.Payload["size"]; got != sizes[i] {
			t.Errorf("%s of share %s states size %v, want %d", step.EventType, id, got, sizes[i])
		}
		if got := start.Payload["size"]; got != startSizes[i] {
			t.Errorf("%s of share %s states size %v, want %d", start.EventType, id, got, startSizes[i])
		}
		for _, transition := range []Transition{start, step} {
			if got := transition.Payload["share_type"]; got != shareType {
				t.Errorf("%s of share %s names the type %v, want %s", transition.EventType, id, got,
					shareType)
			}
		}
	}
}

// payloadName is the name a share's notification states.
func payloadName(transition Transition) string {
	name, _ := transition.Payload["name"].(string)
	return name
}

// TestSharesReachForNoOtherStream is the guard on the rule shares.go exists
// for, checked on the file the way the copies are: a draw from the shape, the
// identifier or a copy stream moves the rest of the month, and every other case
// here would still pass.
func TestSharesReachForNoOtherStream(t *testing.T) {
	const file = "shares.go"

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
		case "shape", "identifiers", "copyShape", "copyIDs":
			t.Errorf("%s reaches for %s, want the shares to draw from their own two streams",
				fset.Position(selector.Pos()), name)
		case "shareShape", "shareIDs":
			draws[name]++
		}
		return true
	})

	for _, stream := range []string{"shareShape", "shareIDs"} {
		if draws[stream] == 0 {
			t.Errorf("%s takes nothing from %s, want the shares drawn from it: the case is looking "+
				"at the wrong file or at the wrong name", file, stream)
		}
	}
}

// TestSharesTakeTheirMessageIdsFromTheirOwnStream replays the share identifier
// stream: two ids per classic project name the shares, and the message ids of
// the booked share transitions follow in schedule order.
func TestSharesTakeTheirMessageIdsFromTheirOwnStream(t *testing.T) {
	schedule := generateMonth(t, 1, july2026, testCloud)

	stream := shareIdentifiers(1, testCloud, july2026)
	for range 2 * projectCount {
		stream.nextUUID()
	}

	marked := 0
	for _, transition := range schedule {
		if !transition.share {
			continue
		}
		marked++
		if want := stream.nextUUID(); transition.MessageID != want {
			t.Fatalf("share transition %d (%s of %s) carries the message id %s, want %s from the "+
				"share stream", marked, transition.EventType, transition.ResourceID, transition.MessageID,
				want)
		}
	}
	// Two creates, an extend, a shrink and a delete per classic project.
	if want := 5 * projectCount; marked != want {
		t.Errorf("the month marks %d transitions as a share's, want %d", marked, want)
	}
}

// TestOracleStatesTheSharesWithTheirSizes writes the oracle of seed 1 and reads
// it back: a share is stated with its size and its share type, and the data
// share of every project with the three sizes it held.
func TestOracleStatesTheSharesWithTheirSizes(t *testing.T) {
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

	if oracle.Format != oracleFormat {
		t.Errorf("the oracle states format %d, want %d", oracle.Format, oracleFormat)
	}
	byType := map[string]int{}
	resized := 0
	for _, resource := range oracle.Resources {
		if resource.ResourceType != typeShare {
			continue
		}
		var sizes []int
		for _, interval := range resource.Intervals {
			if interval.State != stateAvailable {
				t.Errorf("share %s is stated %s, want %s", resource.ResourceID, interval.State, stateAvailable)
			}
			if len(interval.Size) != 2 {
				t.Errorf("share %s is stated with size %v, want size_gb and type", resource.ResourceID,
					interval.Size)
			}
			sizes = append(sizes, sizeInt(interval.Size, "size_gb"))
		}
		shareType := sizeString(resource.Intervals[0].Size, "type")
		byType[shareType]++
		switch shareType {
		case shareTypeDefault:
			if fmt.Sprint(sizes) != "[100 200 150]" {
				t.Errorf("share %s is stated at the sizes %v, want [100 200 150]", resource.ResourceID, sizes)
			}
			resized++
		case shareTypeReplicated:
			if fmt.Sprint(sizes) != "[50]" {
				t.Errorf("share %s is stated at the sizes %v, want [50]", resource.ResourceID, sizes)
			}
		}
	}
	if byType[shareTypeDefault] != projectCount || byType[shareTypeReplicated] != projectCount ||
		len(byType) != 2 {
		t.Errorf("the oracle states shares of the types %v, want %d %s and %d %s", byType, projectCount,
			shareTypeDefault, projectCount, shareTypeReplicated)
	}
	if resized != projectCount {
		t.Errorf("the oracle states %d resized shares, want %d", resized, projectCount)
	}
}
