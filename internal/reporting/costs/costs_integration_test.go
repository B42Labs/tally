// This file pins what the Reporting API reads out of a real engine database as
// tally_reporting, the role a deployment gives it: which runs it reads at all,
// the values the nullable columns come back as, the sums per resource type and
// per application a stored document is read into, and that a page of records,
// a document and a settlement are what the export reads and renders for the
// same run. Every read runs under the grants of engine migration 4, so a table
// the module reads without a grant fails here. The seeding writes as the owner.
package costs_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/engine/corrections"
	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/engine/statements"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	"github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
)

// reportingPassword is what the fixture sets on tally_reporting.
const reportingPassword = "reporting-test-password"

// The months the fixture holds: March is finalized, April is open.
var (
	marchFrom = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	marchTo   = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	aprilTo   = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	startedAt = time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)
	doneAt    = time.Date(2026, 4, 4, 0, 1, 0, 0, time.UTC)
)

// adjustedDocument is a statement an adjustment reached, with a related cost
// billed under it: two resource types, one of them on two lines, and a base
// cost the net cost is less than. Its lines name no application, the way every
// document stored before engine migration 10 holds them.
const adjustedDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-adj","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","description":"an instance","periods":[],"total":100.00},` +
	`{"resource_type":"volume","resource_id":"v-1","platform":"openstack","description":"a volume","periods":[],"total":20.00}],` +
	`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-1","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-2","platform":"openstack","description":"an instance","periods":[],"total":30.00}],` +
	`"total":30.00}],"base_cost":150.00,"adjustments":[{"type":"discount","relation_type":"member_of",` +
	`"relation_target":"customer-alpha","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
	`"rate":-0.100000,"base":150.00,"amount":-15.00}],"net_cost":135.00,"total":135.00,"currency":"EUR"}`

// creditNote is a correction's credit note of one instance, stored before its
// lines named an application.
const creditNote = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-456","platform":"openstack","corrects_run_id":"%s","line_items":[` +
	`{"resource_type":"instance","resource_id":"abc-123","platform":"openstack","dimensions":` +
	`{"vcpus":{"old":59.52,"new":49.92,"delta":-9.60}},"total":-9.60}],"related_costs":[],` +
	`"total":-9.60,"currency":"EUR"}`

// taggedDocument is a statement whose lines name their application: an instance
// on two lines because its application changed, a volume that names none, and a
// related cost under one of the instance's two. The lines add up to
// 31.00 + 62.00 + 7.00 + 30.00 = 130.00, and a discount of ten percent takes
// 13.00 off.
const taggedDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-tagged","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"billing","description":"an instance","periods":[],"total":31.00},` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"shop","description":"an instance","periods":[],"total":62.00},` +
	`{"resource_type":"volume","resource_id":"v-1","platform":"openstack","application":"untagged","description":"a volume","periods":[],"total":7.00}],` +
	`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-1","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-2","platform":"openstack","application":"shop","description":"an instance","periods":[],"total":30.00}],` +
	`"total":30.00}],"base_cost":130.00,"adjustments":[{"type":"discount","relation_type":"member_of",` +
	`"relation_target":"customer-alpha","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
	`"rate":-0.100000,"base":130.00,"amount":-13.00}],"net_cost":117.00,"total":117.00,"currency":"EUR"}`

// movedNote is the credit note of usage that moved from shop to billing: the
// two lines cancel out, so the related costs alone decide the total. It takes
// the run it corrects, the related costs and the total.
const movedNote = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-moved","platform":"openstack","corrects_run_id":"%s","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"billing","dimensions":` +
	`{"vcpus":{"old":0.00,"new":24.00,"delta":24.00}},"total":24.00},` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"shop","dimensions":` +
	`{"vcpus":{"old":59.52,"new":35.52,"delta":-24.00}},"total":-24.00}],"related_costs":%s,` +
	`"total":%s,"currency":"EUR"}`

// movedNoteRelated is a related cost of such a note, a credit of 6.00 under
// shop.
const movedNoteRelated = `[{"relation_type":"infrastructure_tenant","project_id":"tenant-1","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-2","platform":"openstack","application":"shop","dimensions":` +
	`{"vcpus":{"old":9.00,"new":3.00,"delta":-6.00}},"total":-6.00}],"total":-6.00}]`

// fixture is the seeded engine database and the store under test.
type fixture struct {
	db    storetest.DB
	store *costs.Store
	// regular is the finalized run of March, correction the run that corrects
	// it, and completed a completed run of April that billed nobody.
	regular, correction, completed uuid.UUID
	// The runs no read may serve.
	superseded, failed, running uuid.UUID
}

// newFixture seeds March 2026 and opens the store as tally_reporting.
func newFixture(t *testing.T) fixture {
	t.Helper()

	db := storetest.NewDB(t)
	if _, err := db.Store.EnsureReportingRole(t.Context(), reportingPassword); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	s, err := costs.New(t.Context(),
		storetest.URLAs(t, db.URL, enginestore.ReportingRole, reportingPassword), 4)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(s.Close)

	f := fixture{db: db, store: s}
	f.regular = f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
	f.seedStatement(t, f.regular, "os-prod/proj-adj", adjustedDocument, "135.00")
	f.seedStatement(t, f.regular, "os-dr/proj-789", minimalDocument("proj-789", "volume", "22.32"), "22.32")
	// The instance names an application on the first day and none on the second.
	for i, day := range []struct{ application, dimension string }{
		{"shop", "ram_gb"},
		{application.Untagged, "vcpus"},
	} {
		from := marchFrom.AddDate(0, 0, i)
		usage := f.seedUsage(t, f.regular, "abc-123", day.application, from, from.AddDate(0, 0, 1),
			`{"vcpus": 4, "ram_gb": 8.25}`)
		f.seedRated(t, f.regular, usage, day.dimension, "1.50")
		f.seedRated(t, f.regular, usage, "disk_gb", "0.75")
	}
	f.seedAdjustment(t, f.regular, "os-prod/proj-adj", "partner-corp", "100.00", "10.00")

	f.correction = f.seedRun(t, marchFrom, marchTo, runs.KindCorrection, "completed", f.regular)
	f.seedStatement(t, f.correction, "os-prod/proj-456", fmt.Sprintf(creditNote, f.regular), "-9.60")
	// The two deltas of proj-456 differ in the application alone, so a page that
	// holds one delta ends between them.
	for _, delta := range []struct{ projectID, application string }{
		{"proj-456", "shop"},
		{"proj-456", application.Untagged},
		{"", application.Untagged},
	} {
		f.seedDelta(t, f.correction, f.regular, delta.projectID, "vcpus", delta.application,
			"59.52", "49.92", "-9.60")
	}
	f.seedAdjustment(t, f.correction, "os-prod/proj-adj", "partner-corp", "80.00", "8.00")

	f.finalize(t, f.regular)
	f.completed = f.seedRun(t, marchTo, aprilTo, runs.KindRegular, "completed", uuid.Nil)
	f.superseded = f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "superseded", uuid.Nil)
	f.failed = f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "failed", uuid.Nil)
	f.running = f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "running", uuid.Nil)

	f.exec(t, `INSERT INTO billing_periods (period_from, period_to, status, finalized_run_id, finalized_at)
	           VALUES ($1, $2, 'finalized', $3, $4), ($2, $5, 'open', NULL, NULL)`,
		marchFrom, marchTo, f.regular, doneAt, aprilTo)
	return f
}

func TestTheRunsAStoreServes(t *testing.T) {
	f := newFixture(t)

	t.Run("lists the periods newest first", func(t *testing.T) {
		periods, err := f.store.Periods(t.Context())
		if err != nil {
			t.Fatalf("Periods() error = %v, want nil", err)
		}
		if len(periods) != 2 {
			t.Fatalf("Periods() = %d periods, want 2", len(periods))
		}
		april, march := periods[0], periods[1]
		if !april.From.Equal(marchTo) || april.Status != "open" || april.FinalizedRunID != nil || april.FinalizedAt != nil {
			t.Errorf("the first period = %+v, want April, open, with neither finalization column", april)
		}
		if !march.From.Equal(marchFrom) || march.FinalizedRunID == nil || *march.FinalizedRunID != f.regular ||
			march.FinalizedAt == nil || !march.FinalizedAt.Equal(doneAt) {
			t.Errorf("the second period = %+v, want March finalized by %s at %s", march, f.regular, doneAt)
		}
	})

	t.Run("lists the completed and finalized runs alone", func(t *testing.T) {
		all, err := f.store.Runs(t.Context(), nil)
		if err != nil {
			t.Fatalf("Runs(nil) error = %v, want nil", err)
		}
		// April first, then March's two by their start, the latest first.
		if got, want := runIDs(all), []uuid.UUID{f.completed, f.correction, f.regular}; !equalIDs(got, want) {
			t.Errorf("Runs(nil) = %v, want %v", got, want)
		}

		march, err := f.store.Runs(t.Context(), &marchFrom)
		if err != nil {
			t.Fatalf("Runs(March) error = %v, want nil", err)
		}
		if got, want := runIDs(march), []uuid.UUID{f.correction, f.regular}; !equalIDs(got, want) {
			t.Errorf("Runs(March) = %v, want %v", got, want)
		}

		none, err := f.store.Runs(t.Context(), &aprilTo)
		if err != nil || len(none) != 0 {
			t.Errorf("Runs(May) = %v, %v, want no run and no error", none, err)
		}
	})

	t.Run("reads the nullable columns of a run as nil", func(t *testing.T) {
		id := f.seedRunWithNulls(t)
		run, err := f.store.Run(t.Context(), id)
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
		if run.CorrectsRunID != nil || run.PricingVersion != nil || run.CompletedAt != nil {
			t.Errorf("Run() = %+v, want nil corrects_run_id, pricing_version and completed_at", run)
		}
		if run.Clouds == nil || len(run.Clouds) != 0 {
			t.Errorf("Run().Clouds = %#v, want the empty list", run.Clouds)
		}
	})

	t.Run("answers every read of a run no completed or finalized run is with ErrRunNotFound", func(t *testing.T) {
		for _, id := range []uuid.UUID{uuid.New(), f.superseded, f.failed, f.running} {
			reads := map[string]func() error{
				"Run": func() error { _, err := f.store.Run(t.Context(), id); return err },
				"ProjectCosts": func() error {
					_, err := f.store.ProjectCosts(t.Context(), id, nil, 10)
					return err
				},
				"Document": func() error {
					_, err := f.store.Document(t.Context(), id, "os-prod", "proj-adj")
					return err
				},
				"Settlement": func() error { _, err := f.store.Settlement(t.Context(), id); return err },
				"RatedRecords": func() error {
					_, err := f.store.RatedRecords(t.Context(), id, nil, 10)
					return err
				},
				"Deltas": func() error { _, err := f.store.Deltas(t.Context(), id, nil, 10); return err },
				"StatementTotals": func() error {
					_, err := f.store.StatementTotals(t.Context(), id)
					return err
				},
			}
			for name, read := range reads {
				if err := read(); !errors.Is(err, costs.ErrRunNotFound) {
					t.Errorf("%s(%s) error = %v, want ErrRunNotFound", name, id, err)
				}
			}
		}
	})
}

func TestProjectCosts(t *testing.T) {
	f := newFixture(t)

	t.Run("sums the line items of a statement per resource type", func(t *testing.T) {
		page, err := f.store.ProjectCosts(t.Context(), f.regular, nil, 10)
		if err != nil {
			t.Fatalf("ProjectCosts() error = %v, want nil", err)
		}
		if got := costKeys(page); strings.Join(got, " ") != "os-dr/proj-789 os-prod/proj-adj" {
			t.Fatalf("ProjectCosts() keys = %v, want both statements by key", got)
		}
		adjusted := page[1]
		if adjusted.Cloud != "os-prod" || adjusted.ProjectID != "proj-adj" || adjusted.Currency != "EUR" {
			t.Errorf("the adjusted statement = %+v, want os-prod/proj-adj in EUR", adjusted)
		}
		// The related cost's instance is summed with the project's own.
		if got := renderTypes(adjusted.ResourceTypes); got != "openstack/instance=130.00 openstack/volume=20.00" {
			t.Errorf("ResourceTypes = %s, want the instance lines summed with the related cost's", got)
		}
		if base, total := adjusted.Base.StringFixed(2), adjusted.Total.StringFixed(2); base != "150.00" || total != "135.00" {
			t.Errorf("Base, Total = %s, %s, want the base cost 150.00 and the net cost 135.00", base, total)
		}
	})

	t.Run("sums the line items of a statement per application", func(t *testing.T) {
		id := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
		f.seedStatement(t, id, "os-prod/proj-tagged", taggedDocument, "117.00")

		page, err := f.store.ProjectCosts(t.Context(), id, nil, 10)
		if err != nil || len(page) != 1 {
			t.Fatalf("ProjectCosts() = %v, %v, want the one statement", page, err)
		}
		tagged := page[0]
		// 31.00 under billing, 62.00 and the related cost's 30.00 under shop, and
		// the volume's 7.00, in the order of the names.
		if got := renderApplications(tagged.Applications); got != "billing=31.00 shop=92.00 untagged=7.00" {
			t.Errorf("Applications = %s, want the lines per application with the related cost's", got)
		}
		// The two lines of the instance are one resource type: 31.00 + 62.00 + 30.00.
		if got := renderTypes(tagged.ResourceTypes); got != "openstack/instance=123.00 openstack/volume=7.00" {
			t.Errorf("ResourceTypes = %s, want the instance's lines of both applications summed", got)
		}
		if base, total := tagged.Base.StringFixed(2), tagged.Total.StringFixed(2); base != "130.00" || total != "117.00" {
			t.Errorf("Base, Total = %s, %s, want the base cost 130.00 and the net cost 117.00", base, total)
		}
		assertAddsUp(t, tagged)
	})

	t.Run("counts the lines of a document stored without an application as untagged", func(t *testing.T) {
		// The two documents the export keeps as they were stored before engine
		// migration 10, byte for byte.
		statementRun := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
		f.seedStatement(t, statementRun, "os-prod/proj-456", legacyDocument(t, "power_cycle.json"), "128.45")
		noteRun := f.seedRun(t, marchFrom, marchTo, runs.KindCorrection, "completed", f.regular)
		f.seedStatement(t, noteRun, "os-prod/proj-456",
			legacyDocument(t, "credit_note_power_cycle.json"), "-24.00")

		for _, tc := range []struct {
			name string
			run  uuid.UUID
			want []string
		}{
			// The whole of each base, a related cost included: the volume's 22.32,
			// 100.00 + 20.00 + 30.00, and the instance's -9.60.
			{"the statements of the fixture", f.regular, []string{"untagged=22.32", "untagged=150.00"}},
			{"the credit note of the fixture", f.correction, []string{"untagged=-9.60"}},
			// The periods of the power cycle come to 49.62 + 24.00 + 54.83, and the
			// dimensions of its note to -9.60 - 4.80 - 9.60.
			{"a stored statement", statementRun, []string{"untagged=128.45"}},
			{"a stored credit note", noteRun, []string{"untagged=-24.00"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				page, err := f.store.ProjectCosts(t.Context(), tc.run, nil, 10)
				if err != nil {
					t.Fatalf("ProjectCosts() error = %v, want nil", err)
				}
				got := make([]string, 0, len(page))
				for _, cost := range page {
					got = append(got, renderApplications(cost.Applications))
					assertAddsUp(t, cost)
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("Applications = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("sums a credit note that moves cost between two applications", func(t *testing.T) {
		id := f.seedRun(t, marchFrom, marchTo, runs.KindCorrection, "completed", f.regular)
		f.seedStatement(t, id, "os-prod/proj-moved",
			fmt.Sprintf(movedNote, f.regular, "[]", "0.00"), "0.00")
		f.seedStatement(t, id, "os-prod/proj-moved-related",
			fmt.Sprintf(movedNote, f.regular, movedNoteRelated, "-6.00"), "-6.00")

		page, err := f.store.ProjectCosts(t.Context(), id, nil, 10)
		if err != nil || len(page) != 2 {
			t.Fatalf("ProjectCosts() = %v, %v, want the two credit notes", page, err)
		}
		for i, want := range []struct{ applications, types, total string }{
			// What billing is debited is what shop is credited, so the project owes
			// nothing while the two applications differ.
			{"billing=24.00 shop=-24.00", "openstack/instance=0.00", "0.00"},
			// The related cost is a further credit under shop: -24.00 - 6.00.
			{"billing=24.00 shop=-30.00", "openstack/instance=-6.00", "-6.00"},
		} {
			note := page[i]
			if got := renderApplications(note.Applications); got != want.applications {
				t.Errorf("%s: Applications = %s, want %s", note.Key, got, want.applications)
			}
			if got := renderTypes(note.ResourceTypes); got != want.types {
				t.Errorf("%s: ResourceTypes = %s, want %s", note.Key, got, want.types)
			}
			if base, total := note.Base.StringFixed(2), note.Total.StringFixed(2); base != want.total || total != want.total {
				t.Errorf("%s: Base, Total = %s, %s, want %s for both", note.Key, base, total, want.total)
			}
			assertAddsUp(t, note)
		}
	})

	t.Run("reads a document without line items into two empty breakdowns", func(t *testing.T) {
		id := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
		f.seedStatement(t, id, "os-prod/proj-empty", emptyDocument, "0.00")

		page, err := f.store.ProjectCosts(t.Context(), id, nil, 10)
		if err != nil || len(page) != 1 {
			t.Fatalf("ProjectCosts() = %v, %v, want the one statement", page, err)
		}
		// Empty rather than nil, which the API would serve as null.
		if got := page[0].Applications; got == nil || len(got) != 0 {
			t.Errorf("Applications = %#v, want the empty list", got)
		}
		if got := page[0].ResourceTypes; got == nil || len(got) != 0 {
			t.Errorf("ResourceTypes = %#v, want the empty list", got)
		}
		if !page[0].Base.IsZero() {
			t.Errorf("Base = %s, want 0", page[0].Base)
		}
	})

	t.Run("reads a credit note into negative amounts", func(t *testing.T) {
		page, err := f.store.ProjectCosts(t.Context(), f.correction, nil, 10)
		if err != nil {
			t.Fatalf("ProjectCosts() error = %v, want nil", err)
		}
		if len(page) != 1 || renderTypes(page[0].ResourceTypes) != "openstack/instance=-9.60" ||
			page[0].Base.StringFixed(2) != "-9.60" || page[0].Total.StringFixed(2) != "-9.60" {
			t.Errorf("ProjectCosts() = %+v, want one credit of -9.60 on the instance", page)
		}
	})

	t.Run("pages by statement key", func(t *testing.T) {
		first, err := f.store.ProjectCosts(t.Context(), f.regular, nil, 1)
		if err != nil || len(first) != 1 {
			t.Fatalf("ProjectCosts(limit 1) = %v, %v, want one statement", first, err)
		}
		second, err := f.store.ProjectCosts(t.Context(), f.regular, &first[0].Key, 1)
		if err != nil || len(second) != 1 || second[0].Key != "os-prod/proj-adj" {
			t.Fatalf("ProjectCosts(after %s) = %v, %v, want the second statement", first[0].Key, second, err)
		}
		rest, err := f.store.ProjectCosts(t.Context(), f.regular, &second[0].Key, 1)
		if err != nil || len(rest) != 0 {
			t.Errorf("ProjectCosts(after the last) = %v, %v, want nothing", rest, err)
		}
	})

	t.Run("refuses a document it cannot read whole and a total that is no number", func(t *testing.T) {
		for _, tc := range []struct{ name, document, total string }{
			{"an unknown member", `{"surprise":1,"line_items":[],"related_costs":[],"total":0,"currency":"EUR"}`, "0.00"},
			{"a total that is no number", minimalDocument("proj-nan", "instance", "1.00"), "NaN"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
				f.seedStatement(t, id, "os-prod/proj-broken", tc.document, tc.total)

				_, err := f.store.ProjectCosts(t.Context(), id, nil, 10)
				if err == nil || !strings.Contains(err.Error(), "os-prod/proj-broken") {
					t.Errorf("ProjectCosts() error = %v, want it to name the statement key", err)
				}
			})
		}
	})
}

func TestTheStoreReadsWhatTheExportReads(t *testing.T) {
	f := newFixture(t)

	t.Run("a document is the bytes the export renders", func(t *testing.T) {
		got, err := f.store.Document(t.Context(), f.regular, "os-prod", "proj-adj")
		if err != nil {
			t.Fatalf("Document() error = %v, want nil", err)
		}
		loaded, err := export.Load(t.Context(), f.db.Store.Pool(), f.regular)
		if err != nil {
			t.Fatalf("export.Load() error = %v, want nil", err)
		}
		want, err := export.RenderStatement(f.regular, runs.KindRegular, loaded.Statements[1])
		if err != nil {
			t.Fatalf("export.RenderStatement() error = %v, want nil", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("Document() =\n%s\nwant\n%s", got, want)
		}

		if _, err := f.store.Document(t.Context(), f.regular, "os-prod", "proj-none"); !errors.Is(err, costs.ErrDocumentNotFound) {
			t.Errorf("Document(an unbilled pair) error = %v, want ErrDocumentNotFound", err)
		}
	})

	t.Run("a settlement is the bytes the export renders", func(t *testing.T) {
		for _, id := range []uuid.UUID{f.regular, f.correction, f.completed} {
			got, err := f.store.Settlement(t.Context(), id)
			if err != nil {
				t.Fatalf("Settlement(%s) error = %v, want nil", id, err)
			}
			loaded, err := export.LoadKickbacks(t.Context(), f.db.Store.Pool(), id)
			if err != nil {
				t.Fatalf("export.LoadKickbacks() error = %v, want nil", err)
			}
			want, err := export.KickbacksJSON(loaded)
			if err != nil {
				t.Fatalf("export.KickbacksJSON() error = %v, want nil", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("Settlement(%s) =\n%s\nwant\n%s", id, got, want)
			}
		}
	})

	t.Run("the pages of rated records and deltas are the export's rows", func(t *testing.T) {
		for _, limit := range []int32{1, 5} {
			for _, id := range []uuid.UUID{f.regular, f.correction} {
				loaded, err := export.Load(t.Context(), f.db.Store.Pool(), id)
				if err != nil {
					t.Fatalf("export.Load() error = %v, want nil", err)
				}

				var rated []export.RatedRecord
				var after *costs.RatedKey
				for {
					page, err := f.store.RatedRecords(t.Context(), id, after, limit)
					if err != nil {
						t.Fatalf("RatedRecords() error = %v, want nil", err)
					}
					rated = append(rated, page...)
					if int32(len(page)) < limit {
						break
					}
					last := page[len(page)-1]
					after = &costs.RatedKey{
						Cloud: last.Resource.Cloud, Platform: last.Resource.Platform,
						ResourceType: last.Resource.ResourceType, ResourceID: last.Resource.ResourceID,
						FromTS: last.FromTS, Dimension: last.Dimension,
					}
				}
				if got, want := renderRated(rated), renderRated(loaded.Rated); got != want {
					t.Errorf("the rated records of %s by %d =\n%s\nwant\n%s", id, limit, got, want)
				}

				var deltas []export.Delta
				var afterKey *corrections.Key
				for {
					page, err := f.store.Deltas(t.Context(), id, afterKey, limit)
					if err != nil {
						t.Fatalf("Deltas() error = %v, want nil", err)
					}
					deltas = append(deltas, page...)
					if int32(len(page)) < limit {
						break
					}
					afterKey = &page[len(page)-1].Key
				}
				if got, want := renderDeltas(deltas), renderDeltas(loaded.Deltas); got != want {
					t.Errorf("the deltas of %s by %d =\n%s\nwant\n%s", id, limit, got, want)
				}
			}
		}
	})

	t.Run("the statement totals are the ones the run stored", func(t *testing.T) {
		run, err := f.store.StatementTotals(t.Context(), f.regular)
		if err != nil {
			t.Fatalf("StatementTotals() error = %v, want nil", err)
		}
		var got []string
		for _, statement := range run.Statements {
			got = append(got, statement.Key+"="+statement.Total.StringFixed(2)+" "+statement.Currency)
		}
		if want := "os-dr/proj-789=22.32 EUR os-prod/proj-adj=135.00 EUR"; strings.Join(got, " ") != want {
			t.Errorf("StatementTotals() = %v, want %s", got, want)
		}
		if !run.PeriodFrom.Equal(marchFrom) || !run.PeriodTo.Equal(marchTo) {
			t.Errorf("StatementTotals() period = [%s, %s), want March", run.PeriodFrom, run.PeriodTo)
		}
	})
}

// TestTheStoreRefusesWhatItCannotRead holds the reads of a run's records to the
// rule the package states: a stored amount that is not a number, and a usage
// that is not an object, are errors naming the record rather than a value
// served.
func TestTheStoreRefusesWhatItCannotRead(t *testing.T) {
	f := newFixture(t)

	t.Run("a rated record", func(t *testing.T) {
		for _, tc := range []struct{ name, resourceID, usage, amount string }{
			{"whose amount is not a number", "nan-1", `{"vcpus": 4}`, "NaN"},
			{"whose usage is not an object", "array-1", `[1, 2]`, "1.00"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
				usage := f.seedUsage(t, id, tc.resourceID, application.Untagged, marchFrom, marchTo, tc.usage)
				f.seedRated(t, id, usage, "vcpus", tc.amount)

				records, err := f.store.RatedRecords(t.Context(), id, nil, 10)
				if want := "os-prod/openstack/instance/" + tc.resourceID; err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("RatedRecords() = %v, %v, want an error naming %s", records, err, want)
				}
			})
		}
	})

	t.Run("a delta", func(t *testing.T) {
		for _, tc := range []struct{ name, old, current, delta string }{
			{"whose old amount is not a number", "NaN", "1.00", "1.00"},
			{"whose new amount is not a number", "1.00", "NaN", "-1.00"},
			{"whose difference is not a number", "1.00", "2.00", "NaN"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := f.seedRun(t, marchFrom, marchTo, runs.KindCorrection, "completed", f.regular)
				f.seedDelta(t, id, f.regular, "proj-nan", "vcpus", application.Untagged, tc.old, tc.current, tc.delta)

				deltas, err := f.store.Deltas(t.Context(), id, nil, 10)
				if err == nil || !strings.Contains(err.Error(), "os-prod/openstack/instance/abc-123 under proj-nan") {
					t.Errorf("Deltas() = %v, %v, want an error naming the delta of proj-nan", deltas, err)
				}
			})
		}
	})

	t.Run("a statement total a rollup sums", func(t *testing.T) {
		id := f.seedRun(t, marchFrom, marchTo, runs.KindRegular, "completed", uuid.Nil)
		f.seedStatement(t, id, "os-prod/proj-nan", minimalDocument("proj-nan", "instance", "1.00"), "NaN")

		run, err := f.store.StatementTotals(t.Context(), id)
		if err == nil || !strings.Contains(err.Error(), "os-prod/proj-nan") {
			t.Errorf("StatementTotals() = %+v, %v, want an error naming the statement key", run, err)
		}
	})
}

// emptyDocument is a statement that bills nothing.
const emptyDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-empty","platform":"openstack","line_items":null,"related_costs":[],"total":0.00,"currency":"EUR"}`

// minimalDocument is a statement of one line item, which names no application.
func minimalDocument(projectID, resourceType, total string) string {
	return fmt.Sprintf(`{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},`+
		`"project_id":%q,"platform":"openstack","line_items":[{"resource_type":%q,"resource_id":"r-1",`+
		`"platform":"openstack","description":"a resource","periods":[],"total":%s}],"related_costs":[],`+
		`"total":%s,"currency":"EUR"}`, projectID, resourceType, total, total)
}

// legacyDocument is a document of the engine as it was stored before its lines
// named an application, which internal/engine/export keeps for its own tests.
func legacyDocument(t *testing.T, name string) string {
	t.Helper()

	path := filepath.Join("..", "..", "engine", "export", "testdata", "legacy", name)
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if strings.Contains(string(document), `"application"`) {
		t.Fatalf("%s names an application, want a document from before the member", path)
	}
	return string(document)
}

// exec runs one statement as the owner.
func (f fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()

	if _, err := f.db.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// seedRun writes one priced run with an end and returns its id.
func (f fixture) seedRun(t *testing.T, from, to time.Time, kind, status string, corrects uuid.UUID) uuid.UUID {
	t.Helper()

	var correctsRunID *uuid.UUID
	if corrects != uuid.Nil {
		correctsRunID = &corrects
	}
	// Each run starts a minute after the one before, so the order a period's
	// runs are listed in is decided by the seed order.
	var count int
	if err := f.db.Store.Pool().QueryRow(t.Context(), `SELECT count(*) FROM runs`).Scan(&count); err != nil {
		t.Fatalf("counting the runs: %v", err)
	}
	var id uuid.UUID
	if err := f.db.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO runs (period_from, period_to, kind, corrects_run_id, pricing_version, status,
		                   started_at, completed_at)
		 VALUES ($1, $2, $3, $4, '2026-03', $5, $6, $7)
		 RETURNING id`,
		from, to, kind, correctsRunID, status, startedAt.Add(time.Duration(count)*time.Minute), doneAt,
	).Scan(&id); err != nil {
		t.Fatalf("seeding the %s %s run: %v", status, kind, err)
	}
	return id
}

// seedRunWithNulls writes a completed run whose nullable columns are NULL.
func (f fixture) seedRunWithNulls(t *testing.T) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	if err := f.db.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO runs (period_from, period_to, status) VALUES ($1, $2, 'completed') RETURNING id`,
		aprilTo, aprilTo.AddDate(0, 1, 0)).Scan(&id); err != nil {
		t.Fatalf("seeding the run with NULLs: %v", err)
	}
	return id
}

// finalize closes a run whose rows are seeded.
func (f fixture) finalize(t *testing.T, id uuid.UUID) {
	t.Helper()

	f.exec(t, `UPDATE runs SET status = 'finalized' WHERE id = $1`, id)
}

// seedStatement writes one statement of a run.
func (f fixture) seedStatement(t *testing.T, runID uuid.UUID, key, document, total string) {
	t.Helper()

	f.exec(t, `INSERT INTO project_statements (run_id, project_id, document, total, currency)
	           VALUES ($1, $2, $3::jsonb, $4, 'EUR')`, runID, key, document, numeric(t, total))
}

// seedUsage writes one usage record of the instance under proj-456.
func (f fixture) seedUsage(
	t *testing.T, runID uuid.UUID, resourceID, application string, from, to time.Time, usage string,
) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	if err := f.db.Store.Pool().QueryRow(t.Context(),
		`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
		                            state, from_ts, to_ts, seconds, usage, application)
		 VALUES ($1, 'os-prod', 'openstack', 'instance', $2, 'proj-456', 'active', $3, $4, $5, $6::jsonb, $7)
		 RETURNING id`,
		runID, resourceID, from, to, int64(to.Sub(from)/time.Second), usage, application).Scan(&id); err != nil {
		t.Fatalf("seeding the usage record of %s: %v", resourceID, err)
	}
	return id
}

// seedRated writes one rated amount over a usage record.
func (f fixture) seedRated(t *testing.T, runID, usageID uuid.UUID, dimension, amount string) {
	t.Helper()

	f.exec(t, `INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
	           VALUES ($1, $2, $3, $4, 'EUR')`, runID, usageID, dimension, numeric(t, amount))
}

// seedDelta writes one delta of the instance.
func (f fixture) seedDelta(
	t *testing.T, runID, corrects uuid.UUID, projectID, dimension, application, old, current, delta string,
) {
	t.Helper()

	f.exec(t, `INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform, resource_type,
	                                          resource_id, project_id, dimension, old_amount, new_amount,
	                                          delta, currency, application)
	           VALUES ($1, $2, 'os-prod', 'openstack', 'instance', 'abc-123', $3, $4, $5, $6, $7, 'EUR', $8)`,
		runID, corrects, projectID, dimension, numeric(t, old), numeric(t, current), numeric(t, delta), application)
}

// seedAdjustment writes one kickback a run settles for a partner.
func (f fixture) seedAdjustment(t *testing.T, runID uuid.UUID, key, beneficiary, base, amount string) {
	t.Helper()

	f.exec(t, `INSERT INTO adjustment_records (run_id, project_id, relation_id, relation_type,
	                                           relation_target, beneficiary, type, scope, rate, base,
	                                           amount, currency)
	           VALUES ($1, $2, '22222222-2222-2222-2222-222222222222', 'managed_by', $3, $3, 'kickback',
	                   'all', 0.100000, $4, $5, 'EUR')`,
		runID, key, beneficiary, numeric(t, base), numeric(t, amount))
}

// numeric is an amount on its way into a NUMERIC column, "NaN" included.
func numeric(t *testing.T, amount string) pgtype.Numeric {
	t.Helper()

	var value pgtype.Numeric
	if err := value.Scan(amount); err != nil {
		t.Fatalf("reading the amount %q: %v", amount, err)
	}
	return value
}

// runIDs is the ids of runs, in their order.
func runIDs(list []costs.Run) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(list))
	for _, run := range list {
		ids = append(ids, run.ID)
	}
	return ids
}

// equalIDs reports whether two id lists hold the same ids in the same order.
func equalIDs(a, b []uuid.UUID) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// costKeys is the statement keys of a page, in its order.
func costKeys(page []costs.ProjectCost) []string {
	keys := make([]string, 0, len(page))
	for _, cost := range page {
		keys = append(keys, cost.Key)
	}
	return keys
}

// renderTypes renders a breakdown as platform/type=amount pairs, in its order.
func renderTypes(types []costs.ResourceTypeCost) string {
	parts := make([]string, 0, len(types))
	for _, entry := range types {
		parts = append(parts, entry.Platform+"/"+entry.ResourceType+"="+entry.Amount.StringFixed(2))
	}
	return strings.Join(parts, " ")
}

// renderApplications renders a breakdown as application=amount pairs, in its
// order.
func renderApplications(applications []costs.ApplicationCost) string {
	parts := make([]string, 0, len(applications))
	for _, entry := range applications {
		parts = append(parts, entry.Application+"="+entry.Amount.StringFixed(2))
	}
	return strings.Join(parts, " ")
}

// assertAddsUp checks that the amounts per resource type and the amounts per
// application of one cost each add up to its base.
func assertAddsUp(t *testing.T, cost costs.ProjectCost) {
	t.Helper()

	types, applications := decimal.Zero, decimal.Zero
	for _, entry := range cost.ResourceTypes {
		types = types.Add(entry.Amount)
	}
	for _, entry := range cost.Applications {
		applications = applications.Add(entry.Amount)
	}
	if !types.Equal(cost.Base) || !applications.Equal(cost.Base) {
		t.Errorf("%s adds up to %s per resource type and to %s per application, want the base %s twice",
			cost.Key, types, applications, cost.Base)
	}
}

// renderRated renders rated records one per line, at the scale each column is
// rendered at, so two decimals that are the same number compare equal.
func renderRated(records []export.RatedRecord) string {
	var lines []string
	for _, r := range records {
		lines = append(lines, fmt.Sprintf("%s %s %s %s %s %s %s %s %s %s %s",
			statements.Key(r.Resource.Cloud, r.Resource.ResourceID), r.ProjectID, r.State,
			r.FromTS.Format(time.RFC3339Nano), r.ToTS.Format(time.RFC3339Nano), r.Dimension,
			r.Quantity.StringFixed(4), r.Amount.StringFixed(2), r.Currency, r.Resource.ResourceType, r.Application))
	}
	return strings.Join(lines, "\n")
}

// renderDeltas renders deltas one per line, at the scale they are rendered at.
func renderDeltas(deltas []export.Delta) string {
	var lines []string
	for _, d := range deltas {
		lines = append(lines, fmt.Sprintf("%+v %s %s %s %s",
			d.Key, d.Old.StringFixed(2), d.New.StringFixed(2), d.Delta.Delta.StringFixed(2), d.Currency))
	}
	return strings.Join(lines, "\n")
}
