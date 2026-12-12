package httpapi

// This file drives the rollup of a run, the one rated cost operation that reads
// both databases: the statement totals out of the engine database, and the
// projects and relations they are grouped by out of the registry when the
// request runs. The registry here is the one the rollup golden files of
// internal/engine/export were written over.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// rollupMembershipsFrom is when every membership of the fixture registry
// starts, before the golden month, so each overlaps it.
var rollupMembershipsFrom = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// rollupGroup is a group as a case compares it, every amount as the digits it
// was rendered with.
type rollupGroup struct {
	ProjectID string         `json:"project_id"`
	Platform  string         `json:"platform"`
	Members   []rollupMember `json:"members"`
	Total     any            `json:"total"`
	Currency  string         `json:"currency"`
}

// rollupMember is one member of such a group.
type rollupMember struct {
	Cloud     string `json:"cloud"`
	ProjectID string `json:"project_id"`
	Total     any    `json:"total"`
	Currency  string `json:"currency"`
}

// String renders a group on one line, so two groups compare as text.
func (g rollupGroup) String() string {
	members := make([]string, 0, len(g.Members))
	for _, member := range g.Members {
		members = append(members, fmt.Sprintf("%s/%s=%v %s", member.Cloud, member.ProjectID, member.Total, member.Currency))
	}
	return fmt.Sprintf("%s(%s) [%s] %v %s", g.ProjectID, g.Platform, strings.Join(members, " "), g.Total, g.Currency)
}

func TestGetRunRollup(t *testing.T) {
	f := newCostFixture(t)

	alpha := seedMetaProject(t, f.api, "customer-alpha")
	beta := seedMetaProject(t, f.api, "customer-beta")
	gamma := seedMetaProject(t, f.api, "customer-gamma")
	prod := seedProject(t, f.api, "os-prod", "proj-456")
	dr := seedProject(t, f.api, "os-dr", "proj-789")
	idle := seedProject(t, f.api, "os-prod", "proj-999")
	seedMembership(t, f.api, prod, alpha, rollupMembershipsFrom, nil)
	seedMembership(t, f.api, prod, beta, rollupMembershipsFrom, nil)
	seedMembership(t, f.api, dr, beta, rollupMembershipsFrom, nil)
	seedMembership(t, f.api, idle, gamma, rollupMembershipsFrom, nil)
	var partner uuid.UUID
	if err := f.store.Pool().QueryRow(t.Context(),
		`INSERT INTO projects (platform, cloud, external_id) VALUES ('partner', 'partner', 'partner-corp')
		 RETURNING id`).Scan(&partner); err != nil {
		t.Fatalf("inserting the partner partner-corp: %v", err)
	}
	seedRelation(t, f.api, prod, partner, "managed_by")
	seedRelation(t, f.api, dr, partner, "managed_by")

	rollupPath := runPath(goldenRegularRunID, "/rollup?relation_type=member_of")
	goldenAlpha := goldenRollupGroup(t, "rollup-meta%2Fcustomer-alpha.json")
	goldenBeta := goldenRollupGroup(t, "rollup-meta%2Fcustomer-beta.json")

	t.Run("sums the run under every meta-project as the export does", func(t *testing.T) {
		got := f.rollupOf(t, rollupPath)
		if want := []string{goldenAlpha, goldenBeta}; !slices.Equal(got, want) {
			t.Errorf("groups =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})

	t.Run("sums the run under every partner", func(t *testing.T) {
		got := f.rollupOf(t, runPath(goldenRegularRunID, "/rollup?relation_type=managed_by"))
		want := []string{"partner-corp(partner) [os-dr/proj-789=22.32 EUR os-prod/proj-456=128.45 EUR] 150.77 EUR"}
		if !slices.Equal(got, want) {
			t.Errorf("groups = %v, want %v", got, want)
		}
	})

	t.Run("sums the run under one target", func(t *testing.T) {
		got := f.rollupOf(t, rollupPath+"&target_id="+alpha.String())
		if want := []string{goldenAlpha}; !slices.Equal(got, want) {
			t.Errorf("groups = %v, want %v", got, want)
		}

		if got := f.rollupOf(t, rollupPath+"&target_id="+gamma.String()); len(got) != 0 {
			t.Errorf("the groups of a meta-project none of whose members the run billed = %v, want none", got)
		}

		rec := f.get(t, rollupPath+"&target_id="+uuid.NewString())
		assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
		if got := problemDetail(t, rec); got != unknownProjectDetail {
			t.Errorf("detail = %q, want %q", got, unknownProjectDetail)
		}
	})

	t.Run("refuses a relation type no rollup follows", func(t *testing.T) {
		for _, path := range []string{
			runPath(goldenRegularRunID, "/rollup"),
			runPath(goldenRegularRunID, "/rollup?relation_type=infrastructure_tenant"),
		} {
			assertProblem(t, f.get(t, path), http.StatusBadRequest, problem.TypeValidation)
		}
	})

	t.Run("refuses a group billed in two currencies", func(t *testing.T) {
		mixed := seedCostRun(t, f.engine, costRun{from: costSept, status: "completed"})
		seedCostStatement(t, f.engine, mixed, goldenProdKey, statementDocument("proj-456", "instance", "10.00"),
			"10.00", "EUR")
		seedCostStatement(t, f.engine, mixed, goldenDRKey, statementDocument("proj-789", "volume", "5.00"),
			"5.00", "USD")
		logs := &lockedBuffer{}
		a := newCostAPI(t, f.store, f.costs, logs)

		rec := a.call(t, http.MethodGet, runPath(mixed, "/rollup?relation_type=member_of"), f.readAll, nil)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeRollupRefused)
		if got := problemDetail(t, rec); got != rollupRefusedDetail {
			t.Errorf("detail = %q, want %q", got, rollupRefusedDetail)
		}
		line := logs.lineWith(t, "refusing a rollup")
		if line == nil || line["level"] != "WARN" ||
			!strings.Contains(fmt.Sprint(line["error"]), "the rollup of meta/customer-beta holds statements in") {
			t.Errorf("the log line = %v, want a warning carrying the engine's message", line)
		}
	})

	t.Run("refuses a target that owns resources of its own", func(t *testing.T) {
		relation := seedRelation(t, f.api, dr, idle, "member_of")
		// t.Context is cancelled by the time a cleanup runs.
		t.Cleanup(func() {
			if _, err := f.store.Pool().Exec(context.Background(),
				`DELETE FROM project_relations WHERE id = $1`, relation); err != nil {
				t.Errorf("deleting the membership of proj-789 in proj-999: %v", err)
			}
		})
		logs := &lockedBuffer{}
		a := newCostAPI(t, f.store, f.costs, logs)

		rec := a.call(t, http.MethodGet, rollupPath, f.readAll, nil)
		assertProblem(t, rec, http.StatusUnprocessableEntity, problem.TypeRollupRefused)
		if got := problemDetail(t, rec); got != rollupRefusedDetail {
			t.Errorf("detail = %q, want %q", got, rollupRefusedDetail)
		}
		line := logs.lineWith(t, "refusing a rollup")
		if line == nil || line["level"] != "WARN" ||
			!strings.Contains(fmt.Sprint(line["error"]), `reaches os-prod/proj-999, whose platform "openstack" is not meta or partner`) {
			t.Errorf("the log line = %v, want a warning carrying the engine's message", line)
		}
	})

	// Last, because it changes the registry the cases above read.
	t.Run("follows a membership closed after the run was finalized", func(t *testing.T) {
		if _, err := f.store.Pool().Exec(t.Context(),
			`UPDATE project_relations SET valid_to = $1 WHERE source_id = $2 AND target_id = $3`,
			time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), dr, beta); err != nil {
			t.Fatalf("closing the membership of proj-789 in customer-beta: %v", err)
		}

		got := f.rollupOf(t, rollupPath+"&target_id="+beta.String())
		want := []string{"customer-beta(meta) [os-prod/proj-456=128.45 EUR] 128.45 EUR"}
		if !slices.Equal(got, want) {
			t.Errorf("groups = %v, want %v", got, want)
		}
	})
}

// rollupOf requests a rollup and renders its groups one per line.
func (f costFixture) rollupOf(t *testing.T, path string) []string {
	t.Helper()

	requested, err := url.Parse(path)
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	relationType := requested.Query().Get("relation_type")

	rec := f.get(t, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d %s, want 200", path, rec.Code, rec.Body)
	}
	var rollup struct {
		RelationType string        `json:"relation_type"`
		Groups       []rollupGroup `json:"groups"`
	}
	numbers(t, rec.Body.Bytes(), &rollup)
	if rollup.RelationType != relationType || rollup.Groups == nil {
		t.Errorf("the rollup = %s, want %s with a groups array", rec.Body, relationType)
	}
	groups := make([]string, 0, len(rollup.Groups))
	for _, group := range rollup.Groups {
		groups = append(groups, group.String())
	}
	return groups
}

// seedRelation records a relation of relationType from source to target, valid
// over the whole of the golden month and after, and returns its id.
func seedRelation(t *testing.T, a api, source, target uuid.UUID, relationType string) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	if err := a.store.Pool().QueryRow(t.Context(),
		`INSERT INTO project_relations (source_id, target_id, relation_type, valid_from)
		 VALUES ($1, $2, $3, $4) RETURNING id`,
		source, target, relationType, rollupMembershipsFrom).Scan(&id); err != nil {
		t.Fatalf("inserting the %s relation of %s to %s: %v", relationType, source, target, err)
	}
	return id
}

// goldenRollupGroup reads a group the export wrote and renders it the way
// rollupOf does.
func goldenRollupGroup(t *testing.T, name string) string {
	t.Helper()

	var group rollupGroup
	numbers(t, readFile(t, filepath.Join(goldenDir, "rollup", name)), &group)
	return group.String()
}
