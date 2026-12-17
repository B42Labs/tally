package httpapi

// This file drives the rated cost operations through the full router, over a
// reporting database for the tokens and an engine database the router reads as
// tally_reporting, the role a deployment gives it. The engine database holds
// the month the golden files of internal/engine/export were written from, so
// an answer is compared against the bytes and rows tally-engine export writes
// for the same run. Every 200 is validated against the contract.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/statements"
	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// goldenDir is where internal/engine/export keeps the files its writers are
// pinned to.
var goldenDir = filepath.Join("..", "..", "engine", "export", "testdata", "golden")

// The two runs the golden files were written from. The documents and the
// settlements name them, so the fixture seeds them under these ids.
var (
	goldenRegularRunID    = uuid.MustParse("3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4")
	goldenCorrectionRunID = uuid.MustParse("4b9d2c17-6e85-4f3a-8a01-c5d4e6f7a8b9")
)

// The months the fixture bills. March is the golden month; every other run
// sits in a month of its own, so a listing by period names it alone.
var (
	costMarch    = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	costApril    = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	costMay      = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	costJune     = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	costJuly     = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	costAugust   = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	costSept     = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	costOctober  = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	costNovember = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
)

// costRolePassword is what the fixture sets on tally_reporting.
const costRolePassword = "reporting-api-test-password"

// The two statements of the golden month, the files the export writes them to,
// and the totals its run.json lists them with.
const (
	goldenProdKey   = "os-prod/proj-456"
	goldenDRKey     = "os-dr/proj-789"
	goldenProdTotal = "128.45"
	goldenDRTotal   = "22.32"
)

// goldenDRDocument is what the statements package stored for the second
// project of the golden month, the drDocument of internal/engine/export.
const goldenDRDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-789","platform":"openstack",` +
	`"line_items":[{"resource_type":"volume","resource_id":"vol-789","platform":"openstack",` +
	`"application":"untagged","description":"200 GB volume","periods":[{"state":"in-use","hours":744.00,` +
	`"usage":{"disk_gb":200.0000},"cost":{"disk_gb":22.32,"total":22.32},"state_modifier":1.0000}],` +
	`"total":22.32}],"related_costs":[],"total":22.32,"currency":"EUR"}`

// adjustedKey is a third statement of the golden run, one an adjustment
// reached, with a related cost billed under it. The golden files do not name
// it, and nothing they hold changes with it there.
const adjustedKey = "os-prod/proj-adj"

// adjustedDocument is that statement: two resource types, one of them on two
// lines, a base cost of 150.00 and a net cost of 135.00. Its lines name no
// application, the way every document stored before engine migration 10 holds
// them.
const adjustedDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-adj","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","description":"an instance","periods":[],"total":100.00},` +
	`{"resource_type":"volume","resource_id":"v-1","platform":"openstack","description":"a volume","periods":[],"total":20.00}],` +
	`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-1","platform":"openstack","line_items":[` +
	`{"resource_type":"instance","resource_id":"i-2","platform":"openstack","description":"an instance","periods":[],"total":30.00}],` +
	`"total":30.00}],"base_cost":150.00,"adjustments":[{"type":"discount","relation_type":"member_of",` +
	`"relation_target":"customer-alpha","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
	`"rate":-0.100000,"base":150.00,"amount":-15.00}],"net_cost":135.00,"total":135.00,"currency":"EUR"}`

// The documents of the month seedTaggedMonth bills.
const (
	// taggedDocument is a statement whose lines name their application: an
	// instance on two lines because its application changed, a volume that names
	// none, and a related cost under one of the instance's two. The lines add up
	// to 31.00 + 62.00 + 7.00 + 30.00 = 130.00, and a discount of ten percent
	// takes 13.00 off.
	taggedDocument = `{"billing_period":{"from":"2026-09-01T00:00:00Z","to":"2026-10-01T00:00:00Z"},` +
		`"project_id":"proj-tagged","platform":"openstack","line_items":[` +
		`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"billing","description":"an instance","periods":[],"total":31.00},` +
		`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"shop","description":"an instance","periods":[],"total":62.00},` +
		`{"resource_type":"volume","resource_id":"v-1","platform":"openstack","application":"untagged","description":"a volume","periods":[],"total":7.00}],` +
		`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-1","platform":"openstack","line_items":[` +
		`{"resource_type":"instance","resource_id":"i-2","platform":"openstack","application":"shop","description":"an instance","periods":[],"total":30.00}],` +
		`"total":30.00}],"base_cost":130.00,"adjustments":[{"type":"discount","relation_type":"member_of",` +
		`"relation_target":"customer-alpha","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
		`"rate":-0.100000,"base":130.00,"amount":-13.00}],"net_cost":117.00,"total":117.00,"currency":"EUR"}`

	// emptyDocument is a statement that bills nothing.
	emptyDocument = `{"billing_period":{"from":"2026-09-01T00:00:00Z","to":"2026-10-01T00:00:00Z"},` +
		`"project_id":"proj-empty","platform":"openstack","line_items":null,"related_costs":[],"total":0.00,"currency":"EUR"}`

	// movedNote is the credit note of five days that moved from shop to billing.
	// What one line debits the other credits, 5.00 + 10.50 = 15.50, so it is a
	// note over 0.00. It takes the id of the run it corrects.
	movedNote = `{"billing_period":{"from":"2026-09-01T00:00:00Z","to":"2026-10-01T00:00:00Z"},` +
		`"project_id":"proj-tagged","platform":"openstack","corrects_run_id":"%s","line_items":[` +
		`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"billing","dimensions":` +
		`{"ram_gb":{"old":10.00,"new":15.00,"delta":5.00},"vcpus":{"old":21.00,"new":31.50,"delta":10.50}},"total":15.50},` +
		`{"resource_type":"instance","resource_id":"i-1","platform":"openstack","application":"shop","dimensions":` +
		`{"ram_gb":{"old":20.00,"new":15.00,"delta":-5.00},"vcpus":{"old":42.00,"new":31.50,"delta":-10.50}},"total":-15.50}],"related_costs":[],` +
		`"total":0.00,"currency":"EUR"}`
)

// slashedProjectID is a project id that holds a slash, which a client sends
// percent-encoded.
const slashedProjectID = "team/a"

// costFixture is the router over both databases and the runs the cases read.
type costFixture struct {
	api
	engine enginestoretest.DB
	costs  *costs.Store
	logs   *lockedBuffer
	// readAll is a token of the role every rated cost operation takes.
	readAll string

	// empty is a completed run of April that billed nobody, owes nobody and
	// carries NULL in every nullable column. emptyCorrection corrects it and
	// holds no delta.
	empty, emptyCorrection uuid.UUID
	// crowded is a run of May that billed 101 projects.
	crowded uuid.UUID
	// unknownMember is a run of June whose one document holds a member the
	// statement type does not, and notANumber one of July whose total is NaN.
	unknownMember, notANumber uuid.UUID
	// slashed is a run of August that billed a project whose id holds a slash.
	slashed uuid.UUID
	// The March runs no operation serves.
	superseded, failed, running uuid.UUID
}

// newCostFixture seeds the engine database and builds the router over it.
func newCostFixture(t *testing.T) costFixture {
	t.Helper()

	reporting := storetest.NewDB(t)
	engine := enginestoretest.NewDB(t)
	if _, err := engine.Store.EnsureReportingRole(t.Context(), costRolePassword); err != nil {
		t.Fatalf("creating the login role tally_reporting: %v", err)
	}
	reader, err := costs.New(t.Context(),
		enginestoretest.URLAs(t, engine.URL, enginestore.ReportingRole, costRolePassword), 4)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(reader.Close)

	logs := &lockedBuffer{}
	f := costFixture{
		api:    newCostAPI(t, reporting.Store, reader, logs),
		engine: engine,
		costs:  reader,
		logs:   logs,
	}
	_, f.readAll = seedAPIToken(t, f.queries, auth.RoleReadAll, nil)

	seedGoldenMonth(t, engine)
	f.superseded = seedCostRun(t, engine, costRun{from: costMarch, status: "superseded"})
	f.failed = seedCostRun(t, engine, costRun{from: costMarch, status: "failed"})
	f.running = seedCostRun(t, engine, costRun{from: costMarch, status: "running"})

	f.empty = seedCostRun(t, engine, costRun{from: costApril, status: "completed", nulls: true})
	f.emptyCorrection = seedCostRun(t, engine, costRun{
		from: costApril, status: "completed", kind: "correction", corrects: f.empty,
		startedAt: costMay.Add(2 * time.Hour),
	})

	f.crowded = seedCostRun(t, engine, costRun{from: costMay, status: "completed"})
	execEngine(t, engine,
		`INSERT INTO project_statements (run_id, project_id, document, total, currency)
		 SELECT $1, 'os-prod/p-' || lpad(n::text, 3, '0'), $2::jsonb, 1.00, 'EUR'
		 FROM generate_series(1, 101) AS n`,
		f.crowded, statementDocument("p", "volume", "1.00"))

	f.unknownMember = seedCostRun(t, engine, costRun{from: costJune, status: "completed"})
	seedCostStatement(t, engine, f.unknownMember, "os-prod/proj-odd",
		strings.Replace(statementDocument("proj-odd", "volume", "1.00"), `"currency"`, `"surprise":1,"currency"`, 1),
		"1.00", "EUR")

	f.notANumber = seedCostRun(t, engine, costRun{from: costJuly, status: "completed"})
	seedCostStatement(t, engine, f.notANumber, "os-prod/proj-nan",
		statementDocument("proj-nan", "volume", "1.00"), "NaN", "EUR")

	f.slashed = seedCostRun(t, engine, costRun{from: costAugust, status: "completed"})
	seedCostStatement(t, engine, f.slashed, statements.Key("os-prod", slashedProjectID),
		statementDocument(slashedProjectID, "volume", "5.00"), "5.00", "EUR")
	return f
}

// newCostAPI builds the full router over a reporting database, reading rated
// cost through reader, which may be nil, and logging into logs.
func newCostAPI(t *testing.T, s *store.Store, reader *costs.Store, logs io.Writer) api {
	t.Helper()

	return newCostAPIAt(t, s, reader, logs, nil)
}

// newCostAPIAt is newCostAPI with its clock pinned to now, or on the wall
// clock where now is nil.
func newCostAPIAt(t *testing.T, s *store.Store, reader *costs.Store, logs io.Writer, now func() time.Time) api {
	t.Helper()

	q := sqlcgen.New(s.Pool())
	handler, err := NewRouter(Options{
		Logger:             slog.New(slog.NewJSONHandler(logs, nil)),
		DB:                 s,
		UnhealthyThreshold: time.Minute,
		Now:                now,
		Queries:            q,
		Store:              s,
		AuthMode:           auth.ModeEnforced,
		InternalToken:      internalToken,
		Authenticator:      auth.NewStaticTokenAuthenticator(q),
		Pipeline:           ingest.New(registry.New(), false, nil, nil),
		Syncer: reconciliation.New(s, ingest.New(registry.New(), false, nil, nil),
			reconciliation.Config{}, map[string]reconciliation.Adapter{}, time.Now, 0, nil),
		Costs: reader,
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	return api{store: s, queries: q, handler: handler}
}

// seedGoldenMonth writes the March the golden files of internal/engine/export
// were written from: the finalized regular run with its two statements, its
// twelve rated records and the kickbacks of golden/kickbacks/regular.json, and
// the finalized correction with its credit note, its three deltas and the
// kickbacks whose difference to the regular run's is
// golden/kickbacks/correction.json. March is finalized by the regular run and
// April is open.
func seedGoldenMonth(t *testing.T, engine enginestoretest.DB) {
	t.Helper()

	regular := seedCostRun(t, engine, costRun{
		id: goldenRegularRunID, from: costMarch, status: "completed",
		startedAt: time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC),
	})
	seedCostStatement(t, engine, regular, goldenDRKey, goldenDRDocument, goldenDRTotal, "EUR")
	seedCostStatement(t, engine, regular, goldenProdKey,
		string(readFile(t, filepath.Join("..", "..", "engine", "statements", "testdata", "power_cycle.json"))),
		goldenProdTotal, "EUR")
	seedCostStatement(t, engine, regular, adjustedKey, adjustedDocument, "135.00", "EUR")

	// The power cycle of the golden month: three usage periods of one instance,
	// each rated on four dimensions.
	poweredOff := time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC)
	poweredOn := time.Date(2026, 3, 21, 0, 0, 0, 0, time.UTC)
	for _, period := range []struct {
		from, to time.Time
		state    string
		usage    string
		amounts  []string
	}{
		{
			costMarch, poweredOff, "active", `{"disk_gb": 80, "egress_gb": 18, "ram_gb": 8, "vcpus": 4}`,
			[]string{"19.20", "1.62", "9.60", "19.20"},
		},
		{
			poweredOff, poweredOn, "shutoff", `{"disk_gb": 80, "egress_gb": 0, "ram_gb": 8, "vcpus": 4}`,
			[]string{"9.60", "0.00", "4.80", "9.60"},
		},
		{
			poweredOn, costApril, "active", `{"disk_gb": 80, "egress_gb": 22.5, "ram_gb": 8, "vcpus": 4}`,
			[]string{"21.12", "2.03", "10.56", "21.12"},
		},
	} {
		var usageID uuid.UUID
		if err := engine.Store.Pool().QueryRow(t.Context(),
			`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
			                            state, from_ts, to_ts, seconds, usage)
			 VALUES ($1, 'os-prod', 'openstack', 'instance', 'abc-123', 'proj-456', $2, $3, $4, $5, $6::jsonb)
			 RETURNING id`,
			regular, period.state, period.from, period.to, int64(period.to.Sub(period.from)/time.Second),
			period.usage).Scan(&usageID); err != nil {
			t.Fatalf("seeding the usage from %s: %v", period.from, err)
		}
		for i, dimension := range []string{"disk_gb", "egress_gb", "ram_gb", "vcpus"} {
			execEngine(t, engine,
				`INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
				 VALUES ($1, $2, $3, $4, 'EUR')`,
				regular, usageID, dimension, costNumeric(t, period.amounts[i]))
		}
	}

	regularKickbacks := []costKickback{
		{
			"partner-corp", "os-dr/customer-proj-1", "33333333-3333-3333-3333-333333333333",
			"openstack.instance", "0.05", "200.00", "10.00",
		},
		{
			"partner-corp", "os-prod/customer-proj-1", "11111111-1111-1111-1111-111111111111",
			"all", "0.10", "1020.00", "102.00",
		},
		{
			"partner-corp", "os-prod/customer-proj-2", "22222222-2222-2222-2222-222222222222",
			"all", "0.10", "500.00", "50.00",
		},
		{
			"partner-corp", "os-prod/customer-proj-2", "55555555-5555-5555-5555-555555555555",
			"openstack.volume", "0.10", "100.00", "10.00",
		},
		{
			"partner-two", "os-prod/customer-proj-2", "44444444-4444-4444-4444-444444444444",
			"all", "0.02", "500.00", "10.00",
		},
	}
	for _, kickback := range regularKickbacks {
		seedCostKickback(t, engine, regular, kickback)
	}

	correction := seedCostRun(t, engine, costRun{
		id: goldenCorrectionRunID, from: costMarch, status: "completed",
		kind: "correction", corrects: regular,
		startedAt: time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC),
	})
	seedCostStatement(t, engine, correction, goldenProdKey,
		string(readFile(t, filepath.Join("..", "..", "engine", "corrections", "testdata",
			"credit_note_power_cycle.json"))),
		"-24.00", "EUR")
	for _, delta := range [][4]string{
		{"disk_gb", "59.52", "49.92", "-9.60"},
		{"ram_gb", "29.76", "24.96", "-4.80"},
		{"vcpus", "59.52", "49.92", "-9.60"},
	} {
		execEngine(t, engine,
			`INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform, resource_type,
			                                resource_id, project_id, dimension, old_amount, new_amount,
			                                delta, currency)
			 VALUES ($1, $2, 'os-prod', 'openstack', 'instance', 'abc-123', 'proj-456', $3, $4, $5, $6, 'EUR')`,
			correction, regular, delta[0], costNumeric(t, delta[1]), costNumeric(t, delta[2]),
			costNumeric(t, delta[3]))
	}
	// The correction re-rates the first relation down by 20.40 and drops the
	// second, which is the difference golden/kickbacks/correction.json holds;
	// the other three it settles as the regular run did.
	for _, kickback := range regularKickbacks {
		switch kickback.relation {
		case "11111111-1111-1111-1111-111111111111":
			kickback.base, kickback.amount = "999.60", "99.96"
		case "22222222-2222-2222-2222-222222222222":
			continue
		}
		seedCostKickback(t, engine, correction, kickback)
	}

	// The two runs are closed after their rows are written: the records of a
	// finalized run are immutable, and a delta names the run it corrects.
	execEngine(t, engine, `UPDATE runs SET status = 'finalized' WHERE id IN ($1, $2)`, regular, correction)
	execEngine(t, engine,
		`INSERT INTO billing_periods (period_from, period_to, status, finalized_run_id, finalized_at)
		 VALUES ($1, $2, 'finalized', $3, $4), ($2, $5, 'open', NULL, NULL)`,
		costMarch, costApril, regular, time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC), costMay)
}

// seedTaggedMonth writes a September that is billed per application and returns
// its regular run and the correction of it.
//
// The regular run holds taggedDocument and emptyDocument, and the rated records
// of the instance on both sides of the change: ten days under billing, then
// twenty under shop. The correction dates the change five days later. It holds
// movedNote and the four deltas of the instance, which come in pairs that agree
// in everything but the application and the amounts.
func seedTaggedMonth(t *testing.T, engine enginestoretest.DB) (regular, correction uuid.UUID) {
	t.Helper()

	regular = seedCostRun(t, engine, costRun{from: costSept, status: "completed"})
	seedCostStatement(t, engine, regular, "os-prod/proj-empty", emptyDocument, "0.00", "EUR")
	seedCostStatement(t, engine, regular, "os-prod/proj-tagged", taggedDocument, "117.00", "EUR")
	changed := time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC)
	for _, period := range []struct {
		from, to                  time.Time
		application, ramGB, vcpus string
	}{
		{costSept, changed, "billing", "10.00", "21.00"},
		{changed, costOctober, "shop", "20.00", "42.00"},
	} {
		var usageID uuid.UUID
		if err := engine.Store.Pool().QueryRow(t.Context(),
			`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
			                            state, from_ts, to_ts, seconds, usage, application)
			 VALUES ($1, 'os-prod', 'openstack', 'instance', 'i-1', 'proj-tagged', 'active', $2, $3, $4,
			         '{"ram_gb": 8, "vcpus": 4}'::jsonb, $5)
			 RETURNING id`,
			regular, period.from, period.to, int64(period.to.Sub(period.from)/time.Second),
			period.application).Scan(&usageID); err != nil {
			t.Fatalf("seeding the usage from %s: %v", period.from, err)
		}
		execEngine(t, engine,
			`INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
			 VALUES ($1, $2, 'ram_gb', $3, 'EUR'), ($1, $2, 'vcpus', $4, 'EUR')`,
			regular, usageID, costNumeric(t, period.ramGB), costNumeric(t, period.vcpus))
	}

	correction = seedCostRun(t, engine, costRun{
		from: costSept, status: "completed", kind: "correction", corrects: regular,
		startedAt: costOctober.Add(2 * time.Hour),
	})
	seedCostStatement(t, engine, correction, "os-prod/proj-tagged", fmt.Sprintf(movedNote, regular), "0.00", "EUR")
	// Seeded out of the order they are served in, which is by dimension and then
	// by application.
	for _, delta := range []struct{ dimension, application, old, current, delta string }{
		{"vcpus", "shop", "42.00", "31.50", "-10.50"},
		{"ram_gb", "shop", "20.00", "15.00", "-5.00"},
		{"vcpus", "billing", "21.00", "31.50", "10.50"},
		{"ram_gb", "billing", "10.00", "15.00", "5.00"},
	} {
		execEngine(t, engine,
			`INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform, resource_type,
			                                resource_id, project_id, dimension, old_amount, new_amount,
			                                delta, currency, application)
			 VALUES ($1, $2, 'os-prod', 'openstack', 'instance', 'i-1', 'proj-tagged', $3, $4, $5, $6, 'EUR', $7)`,
			correction, regular, delta.dimension, costNumeric(t, delta.old), costNumeric(t, delta.current),
			costNumeric(t, delta.delta), delta.application)
	}
	return regular, correction
}

// costRun is one run a case seeds. A zero id is generated, a zero start is the
// start of the month after the period, and nulls leaves every nullable column
// NULL.
type costRun struct {
	id        uuid.UUID
	from      time.Time
	status    string
	kind      string
	corrects  uuid.UUID
	startedAt time.Time
	nulls     bool
}

// seedCostRun writes one run of the month that starts at run.from.
func seedCostRun(t *testing.T, engine enginestoretest.DB, run costRun) uuid.UUID {
	t.Helper()

	if run.id == uuid.Nil {
		run.id = uuid.New()
	}
	if run.kind == "" {
		run.kind = "regular"
	}
	to := run.from.AddDate(0, 1, 0)
	if run.startedAt.IsZero() {
		run.startedAt = to.Add(time.Hour)
	}
	var corrects *uuid.UUID
	if run.corrects != uuid.Nil {
		corrects = &run.corrects
	}
	version, completedAt := new(string), new(time.Time)
	*version, *completedAt = "2026-03", run.startedAt.Add(time.Minute)
	if run.nulls {
		version, completedAt = nil, nil
	}

	execEngine(t, engine,
		`INSERT INTO runs (id, period_from, period_to, kind, corrects_run_id, pricing_version, status,
		                   started_at, completed_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		run.id, run.from, to, run.kind, corrects, version, run.status, run.startedAt, completedAt)
	return run.id
}

// seedCostStatement writes one statement of a run.
func seedCostStatement(t *testing.T, engine enginestoretest.DB, runID uuid.UUID, key, document, total, currency string) {
	t.Helper()

	execEngine(t, engine,
		`INSERT INTO project_statements (run_id, project_id, document, total, currency)
		 VALUES ($1, $2, $3::jsonb, $4, $5)`, runID, key, document, costNumeric(t, total), currency)
}

// costKickback is one kickback a run settles for a partner.
type costKickback struct {
	beneficiary, key, relation, scope, rate, base, amount string
}

// seedCostKickback writes one kickback of a run.
func seedCostKickback(t *testing.T, engine enginestoretest.DB, runID uuid.UUID, kickback costKickback) {
	t.Helper()

	execEngine(t, engine,
		`INSERT INTO adjustment_records (run_id, project_id, relation_id, relation_type, relation_target,
		                                 beneficiary, type, scope, rate, base, amount, currency)
		 VALUES ($1, $2, $3, 'managed_by', $4, $4, 'kickback', $5, $6, $7, $8, 'EUR')`,
		runID, kickback.key, uuid.MustParse(kickback.relation), kickback.beneficiary, kickback.scope,
		costNumeric(t, kickback.rate), costNumeric(t, kickback.base), costNumeric(t, kickback.amount))
}

// statementDocument is a statement of one line item.
func statementDocument(projectID, resourceType, total string) string {
	return fmt.Sprintf(`{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},`+
		`"project_id":%q,"platform":"openstack","line_items":[{"resource_type":%q,"resource_id":"r-1",`+
		`"platform":"openstack","description":"a resource","periods":[],"total":%s}],"related_costs":[],`+
		`"total":%s,"currency":"EUR"}`, projectID, resourceType, total, total)
}

// execEngine runs one statement on the engine database as its owner.
func execEngine(t *testing.T, engine enginestoretest.DB, sql string, args ...any) {
	t.Helper()

	if _, err := engine.Store.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// costNumeric is an amount on its way into a NUMERIC column, NaN included.
func costNumeric(t *testing.T, amount string) pgtype.Numeric {
	t.Helper()

	var value pgtype.Numeric
	if err := value.Scan(amount); err != nil {
		t.Fatalf("reading the amount %q: %v", amount, err)
	}
	return value
}

// readFile reads a file a case compares against or seeds from.
func readFile(t *testing.T, path string) []byte {
	t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return body
}

// get requests one rated cost path and validates a 200 against the response
// schema the contract declares for the operation.
func (f costFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()

	rec := f.call(t, http.MethodGet, path, f.readAll, nil)
	if rec.Code == http.StatusOK {
		assertMatchesContract(t, path, rec)
	}
	return rec
}

// assertMatchesContract validates the 200 a path was answered with against the
// response the contract declares for its operation.
func assertMatchesContract(t *testing.T, path string, rec *httptest.ResponseRecorder) {
	t.Helper()

	assertMatchesContractFor(t, http.MethodGet, path, rec)
}

// assertMatchesContractFor is assertMatchesContract for an operation of any
// method. The request is rebuilt without its body, which response validation
// does not read.
func assertMatchesContractFor(t *testing.T, method, path string, rec *httptest.ResponseRecorder) {
	t.Helper()

	spec, err := loadSpec(GetSpec)
	if err != nil {
		t.Fatalf("loading the contract: %v", err)
	}
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		t.Fatalf("building the contract router: %v", err)
	}
	r := httptest.NewRequest(method, path, nil)
	route, pathParams, err := router.FindRoute(r)
	if err != nil {
		t.Fatalf("finding the operation of %s: %v", path, err)
	}

	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request:    r,
			PathParams: pathParams,
			Route:      route,
		},
		Status:  rec.Code,
		Header:  rec.Header(),
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	input.SetBodyBytes(rec.Body.Bytes())
	if err := openapi3filter.ValidateResponse(t.Context(), input); err != nil {
		t.Errorf("the answer of %s does not match the contract: %v\nbody %s", path, err, rec.Body)
	}
}

// runPath is the path of a run, with a suffix such as /costs.
func runPath(runID uuid.UUID, suffix string) string {
	return "/api/v1/runs/" + runID.String() + suffix
}

// ratedCostPaths are the nine operations, each over the golden regular run
// where it reads one.
func ratedCostPaths() []string {
	return []string{
		"/api/v1/billing-periods",
		"/api/v1/runs",
		runPath(goldenRegularRunID, ""),
		runPath(goldenRegularRunID, "/costs"),
		runPath(goldenRegularRunID, "/documents/os-prod/proj-456"),
		runPath(goldenRegularRunID, "/rollup?relation_type=member_of"),
		runPath(goldenRegularRunID, "/kickbacks"),
		runPath(goldenRegularRunID, "/rated-records"),
		runPath(goldenRegularRunID, "/deltas"),
	}
}

// numbers decodes a body keeping every number as the text it was sent as, so
// a case reads the scale an amount was rendered at.
func numbers(t *testing.T, body []byte, into any) {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
}

// page is one page of a list, its items kept as decoded maps.
type page struct {
	Items      []map[string]any `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

// pageOf decodes the 200 of a list.
func pageOf(t *testing.T, rec *httptest.ResponseRecorder) page {
	t.Helper()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var p page
	numbers(t, rec.Body.Bytes(), &p)
	return p
}

// walk follows the cursors of a list from its first page to its last, and
// returns every item in the order served and how many pages there were.
func (f costFixture) walk(t *testing.T, path string) ([]map[string]any, int) {
	t.Helper()

	var items []map[string]any
	pages := 0
	next := path
	for {
		p := pageOf(t, f.get(t, next))
		pages++
		items = append(items, p.Items...)
		if p.NextCursor == nil {
			return items, pages
		}
		if pages > 50 {
			t.Fatalf("%s did not end after 50 pages", path)
		}
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		next = path + separator + "cursor=" + *p.NextCursor
	}
}

// csvItems reads a golden CSV file into one map per row, keyed by the header,
// over the columns named.
func csvItems(t *testing.T, path string, columns ...string) []map[string]any {
	t.Helper()

	rows, err := csv.NewReader(bytes.NewReader(readFile(t, path))).ReadAll()
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	index := make(map[string]int, len(rows[0]))
	for i, name := range rows[0] {
		index[name] = i
	}
	items := make([]map[string]any, 0, len(rows)-1)
	for _, row := range rows[1:] {
		item := make(map[string]any, len(columns))
		for _, column := range columns {
			item[column] = row[index[column]]
		}
		items = append(items, item)
	}
	return items
}

// textual renders the members named of every item as text, a JSON number as
// the digits it was sent with, so it compares equal to a CSV cell.
func textual(items []map[string]any, columns ...string) []string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		cells := make([]string, 0, len(columns))
		for _, column := range columns {
			cells = append(cells, fmt.Sprint(item[column]))
		}
		lines = append(lines, strings.Join(cells, ","))
	}
	return lines
}

// The columns of rated.csv and deltas.csv the two record lists serve.
var (
	ratedColumns = []string{
		"cloud", "platform", "resource_type", "resource_id", "project_id", "state",
		"from_ts", "to_ts", "dimension", "quantity", "amount", "currency", "application",
	}
	deltaColumns = []string{
		"cloud", "platform", "resource_type", "resource_id", "project_id", "dimension",
		"old_amount", "new_amount", "delta", "currency", "application",
	}
)

func TestRatedCost(t *testing.T) {
	f := newCostFixture(t)

	t.Run("answers every operation by the role of the token", func(t *testing.T) {
		_, project := seedAPIToken(t, f.queries, auth.RoleProject, []uuid.UUID{uuid.New()})
		_, admin := seedAPIToken(t, f.queries, auth.RoleAdmin, nil)

		for _, path := range ratedCostPaths() {
			t.Run(path, func(t *testing.T) {
				rec := f.call(t, http.MethodGet, path, "", nil)
				assertProblem(t, rec, http.StatusUnauthorized, problem.TypeUnauthorized)

				rec = f.call(t, http.MethodGet, path, project, nil)
				assertProblem(t, rec, http.StatusForbidden, problem.TypeForbidden)

				for _, token := range []string{f.readAll, admin} {
					rec = f.call(t, http.MethodGet, path, token, nil)
					if rec.Code != http.StatusOK {
						t.Errorf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
					}
				}
			})
		}
	})

	t.Run("answers every operation 404 without an engine database", func(t *testing.T) {
		bare := newCostAPI(t, f.store, nil, io.Discard)
		for _, path := range ratedCostPaths() {
			rec := bare.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
			if got := problemDetail(t, rec); got != noRatedCostDetail {
				t.Errorf("%s detail = %q, want %q", path, got, noRatedCostDetail)
			}
		}
	})

	t.Run("answers the same bytes twice for a finalized run", func(t *testing.T) {
		for _, path := range ratedCostPaths() {
			if strings.Contains(path, "/rollup") {
				continue
			}
			first, second := f.get(t, path), f.get(t, path)
			if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) {
				t.Errorf("%s answered %d %s, then %d %s", path, first.Code, first.Body, second.Code, second.Body)
			}
		}
	})

	t.Run("lists the billing periods newest first", func(t *testing.T) {
		p := pageOf(t, f.get(t, "/api/v1/billing-periods"))

		want := []string{
			"2026-04-01T00:00:00Z,2026-05-01T00:00:00Z,open,<nil>,<nil>",
			"2026-03-01T00:00:00Z,2026-04-01T00:00:00Z,finalized," + goldenRegularRunID.String() +
				",2026-04-05T00:00:00Z",
		}
		got := textual(p.Items, "period_from", "period_to", "status", "finalized_run_id", "finalized_at")
		if !slices.Equal(got, want) || p.NextCursor != nil {
			t.Errorf("periods = %v, cursor %v, want %v and no cursor", got, p.NextCursor, want)
		}
	})

	t.Run("lists no billing period of an engine database without one", func(t *testing.T) {
		empty := f.engine.NewSiblingDB(t, "no_billing_periods")
		if _, err := enginestore.Migrate(t.Context(), empty); err != nil {
			t.Fatalf("migrating the sibling database: %v", err)
		}
		reader, err := costs.New(t.Context(),
			enginestoretest.URLAs(t, empty, enginestore.ReportingRole, costRolePassword), 2)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		t.Cleanup(reader.Close)
		a := newCostAPI(t, f.store, reader, io.Discard)

		rec := a.call(t, http.MethodGet, "/api/v1/billing-periods", f.readAll, nil)
		assertMatchesContract(t, "/api/v1/billing-periods", rec)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != `{"items":[],"next_cursor":null}` {
			t.Errorf(`billing periods = %d %s, want 200 {"items":[],"next_cursor":null}`, rec.Code, got)
		}
	})

	t.Run("lists the runs a caller can bill from", func(t *testing.T) {
		march := pageOf(t, f.get(t, "/api/v1/runs?period_from="+instant(costMarch)))
		if got, want := idsOf(march.Items), []string{
			goldenCorrectionRunID.String(), goldenRegularRunID.String(),
		}; !slices.Equal(got, want) {
			t.Errorf("the runs of March = %v, want the correction and the regular run %v", got, want)
		}

		every := pageOf(t, f.get(t, "/api/v1/runs"))
		want := []string{
			f.slashed.String(), f.notANumber.String(), f.unknownMember.String(), f.crowded.String(),
			f.emptyCorrection.String(), f.empty.String(),
			goldenCorrectionRunID.String(), goldenRegularRunID.String(),
		}
		if got := idsOf(every.Items); !slices.Equal(got, want) || every.NextCursor != nil {
			t.Errorf("every run = %v, cursor %v, want %v and no cursor", got, every.NextCursor, want)
		}

		none := pageOf(t, f.get(t, "/api/v1/runs?period_from="+instant(costSept)))
		if len(none.Items) != 0 {
			t.Errorf("the runs of a period without runs = %v, want none", none.Items)
		}
	})

	t.Run("reads one run with its NULL columns as null", func(t *testing.T) {
		var run map[string]any
		rec := f.get(t, runPath(f.empty, ""))
		numbers(t, rec.Body.Bytes(), &run)

		if run["status"] != "completed" || run["corrects_run_id"] != nil || run["pricing_version"] != nil ||
			run["completed_at"] != nil {
			t.Errorf("the run = %v, want completed with null corrects_run_id, pricing_version, completed_at", run)
		}
		if got := fmt.Sprint(run["clouds"]); got != "[]" {
			t.Errorf("clouds = %s, want []", got)
		}
	})

	t.Run("answers every run it does not serve alike", func(t *testing.T) {
		for _, suffix := range []string{
			"", "/costs", "/documents/os-prod/proj-456", "/rollup?relation_type=member_of",
			"/kickbacks", "/rated-records", "/deltas",
		} {
			unknown := f.get(t, runPath(uuid.New(), suffix))
			assertProblem(t, unknown, http.StatusNotFound, problem.TypeNotFound)
			if got := problemDetail(t, unknown); got != unknownRunDetail {
				t.Errorf("%q detail = %q, want %q", suffix, got, unknownRunDetail)
			}
			for _, id := range []uuid.UUID{f.superseded, f.failed, f.running} {
				if rec := f.get(t, runPath(id, suffix)); !bytes.Equal(rec.Body.Bytes(), unknown.Body.Bytes()) ||
					rec.Code != unknown.Code {
					t.Errorf("%s = %d %s, want the %d %s of an unknown id",
						runPath(id, suffix), rec.Code, rec.Body, unknown.Code, unknown.Body)
				}
			}
		}

		assertProblem(t, f.get(t, "/api/v1/runs/not-a-uuid"), http.StatusBadRequest, problem.TypeValidation)
	})

	t.Run("sums the cost of every project of a regular run", func(t *testing.T) {
		p := pageOf(t, f.get(t, runPath(goldenRegularRunID, "/costs")))

		got := textual(p.Items, "cloud", "project_id", "base", "total", "currency")
		want := []string{
			"os-dr,proj-789," + goldenDRTotal + "," + goldenDRTotal + ",EUR",
			"os-prod,proj-456," + goldenProdTotal + "," + goldenProdTotal + ",EUR",
			"os-prod,proj-adj,150.00,135.00,EUR",
		}
		if !slices.Equal(got, want) {
			t.Errorf("costs = %v, want %v", got, want)
		}
		for _, item := range p.Items {
			assertAddsUp(t, item)
		}
		adjusted := p.Items[2]["resource_types"]
		if got := fmt.Sprint(adjusted); got != "[map[amount:130.00 platform:openstack resource_type:instance] "+
			"map[amount:20.00 platform:openstack resource_type:volume]]" {
			t.Errorf("the resource types of %s = %s, want instance 130.00 and volume 20.00", adjustedKey, got)
		}
		// The lines of the two golden statements name untagged, and the ones of the
		// adjusted one, which was stored before they named any, count as it.
		for i, want := range []string{goldenDRTotal, goldenProdTotal, "150.00"} {
			if got := applicationsOf(p.Items[i]); got != "untagged="+want {
				t.Errorf("the applications of %v = %s, want untagged=%s", p.Items[i]["project_id"], got, want)
			}
		}
	})

	t.Run("sums the credit note of a correction", func(t *testing.T) {
		p := pageOf(t, f.get(t, runPath(goldenCorrectionRunID, "/costs")))

		if got, want := textual(p.Items, "cloud", "project_id", "base", "total"),
			[]string{"os-prod,proj-456,-24.00,-24.00"}; !slices.Equal(got, want) {
			t.Errorf("costs = %v, want %v", got, want)
		}
		for _, item := range p.Items {
			assertAddsUp(t, item)
		}
	})

	// A month of its own, after the cases that list every run there is.
	taggedRun, taggedCorrection := seedTaggedMonth(t, f.engine)

	t.Run("sums the cost of a project per application", func(t *testing.T) {
		rec := f.get(t, runPath(taggedRun, "/costs"))
		p := pageOf(t, rec)
		if got, want := textual(p.Items, "project_id", "base", "total"),
			[]string{"proj-empty,0.00,0.00", "proj-tagged,130.00,117.00"}; !slices.Equal(got, want) {
			t.Fatalf("costs = %v, want %v", got, want)
		}
		// The raw body for the statement that bills nothing: a client iterates the
		// two arrays without a nil check, which null would break and [] does not.
		for _, member := range []string{`"applications":[]`, `"resource_types":[]`} {
			if body := rec.Body.String(); !strings.Contains(body, member) {
				t.Errorf("body = %s, want it to carry %s", body, member)
			}
		}
		// 62.00 of the instance and the related cost's 30.00 under shop, by name.
		tagged := p.Items[1]
		if got, want := applicationsOf(tagged), "billing=31.00 shop=92.00 untagged=7.00"; got != want {
			t.Errorf("the applications of proj-tagged = %s, want %s", got, want)
		}
		assertAddsUp(t, tagged)

		// The note over 0.00 says what each application is debited or credited.
		p = pageOf(t, f.get(t, runPath(taggedCorrection, "/costs")))
		if got, want := textual(p.Items, "project_id", "base", "total"),
			[]string{"proj-tagged,0.00,0.00"}; !slices.Equal(got, want) {
			t.Fatalf("costs of the correction = %v, want %v", got, want)
		}
		if got, want := applicationsOf(p.Items[0]), "billing=15.50 shop=-15.50"; got != want {
			t.Errorf("the applications of the credit note = %s, want %s", got, want)
		}
		assertAddsUp(t, p.Items[0])

		// The documents themselves, which get holds to the contract: a line item
		// may carry no member the contract does not name.
		for _, run := range []uuid.UUID{taggedRun, taggedCorrection} {
			rec := f.get(t, runPath(run, "/documents/os-prod/proj-tagged"))
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `"application": "shop"`) {
				t.Errorf("the document of %s = %d %s, want 200 and a line under shop", run, rec.Code, body)
			}
		}
	})

	t.Run("pages the costs of a run", func(t *testing.T) {
		items, pages := f.walk(t, runPath(goldenRegularRunID, "/costs?limit=1"))
		if got, want := textual(items, "cloud", "project_id"),
			[]string{"os-dr,proj-789", "os-prod,proj-456", "os-prod,proj-adj"}; !slices.Equal(got, want) || pages != 3 {
			t.Errorf("the walk served %v over %d pages, want %v over 3", got, pages, want)
		}

		first := pageOf(t, f.get(t, runPath(f.crowded, "/costs")))
		if len(first.Items) != 100 || first.NextCursor == nil {
			t.Fatalf("the first page holds %d items, cursor %v, want 100 and a cursor", len(first.Items), first.NextCursor)
		}
		rest := pageOf(t, f.get(t, runPath(f.crowded, "/costs?cursor="+*first.NextCursor)))
		if got := textual(rest.Items, "project_id"); !slices.Equal(got, []string{"p-101"}) || rest.NextCursor != nil {
			t.Errorf("the second page = %v, cursor %v, want p-101 alone and no cursor", got, rest.NextCursor)
		}

		if empty := pageOf(t, f.get(t, runPath(f.empty, "/costs"))); len(empty.Items) != 0 {
			t.Errorf("the costs of a run that billed nobody = %v, want none", empty.Items)
		}
	})

	t.Run("refuses a page it cannot serve", func(t *testing.T) {
		for _, query := range []string{"?limit=0", "?limit=201"} {
			assertProblem(t, f.get(t, runPath(goldenRegularRunID, "/costs"+query)),
				http.StatusBadRequest, problem.TypeValidation)
		}
		for _, suffix := range []string{"/costs", "/rated-records", "/deltas"} {
			rec := f.get(t, runPath(goldenRegularRunID, suffix+"?cursor=bm90LWEtY3Vyc29y"))
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			if got := problemDetail(t, rec); got != badCursorDetail {
				t.Errorf("%s detail = %q, want %q", suffix, got, badCursorDetail)
			}
		}
		for _, query := range []string{"?limit=0", "?limit=1001"} {
			for _, suffix := range []string{"/rated-records", "/deltas"} {
				assertProblem(t, f.get(t, runPath(goldenRegularRunID, suffix+query)),
					http.StatusBadRequest, problem.TypeValidation)
			}
		}
	})

	t.Run("answers 500 over a stored document it cannot read", func(t *testing.T) {
		for _, c := range []struct {
			run uuid.UUID
			key string
		}{
			{f.unknownMember, "os-prod/proj-odd"},
			{f.notANumber, "os-prod/proj-nan"},
		} {
			logs := &lockedBuffer{}
			a := newCostAPI(t, f.store, f.costs, logs)

			rec := a.call(t, http.MethodGet, runPath(c.run, "/costs"), f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != ratedCostDetail {
				t.Errorf("detail = %q, want %q", got, ratedCostDetail)
			}
			line := logs.lineWith(t, "listing the costs of a run")
			if line == nil || !strings.Contains(fmt.Sprint(line["error"]), c.key) {
				t.Errorf("the log line = %v, want one naming %s", line, c.key)
			}
		}
	})

	t.Run("serves the documents the export writes", func(t *testing.T) {
		for _, c := range []struct {
			path, golden string
		}{
			{runPath(goldenRegularRunID, "/documents/os-prod/proj-456"), "regular/statement-os-prod%2Fproj-456.json"},
			{runPath(goldenRegularRunID, "/documents/os-dr/proj-789"), "regular/statement-os-dr%2Fproj-789.json"},
			{runPath(goldenCorrectionRunID, "/documents/os-prod/proj-456"), "correction/credit-note-os-prod%2Fproj-456.json"},
		} {
			rec := f.get(t, c.path)
			want := readFile(t, filepath.Join(goldenDir, c.golden))
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
				t.Errorf("%s = %d\n%s\nwant the bytes of %s\n%s", c.path, rec.Code, rec.Body, c.golden, want)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("%s Content-Type = %q, want application/json", c.path, got)
			}
		}

		// The adjusted statement is no golden file, and is what holds the
		// members of an adjustment for the contract to be checked against.
		if rec := f.get(t, runPath(goldenRegularRunID, "/documents/os-prod/proj-adj")); rec.Code != http.StatusOK {
			t.Errorf("the adjusted statement = %d %s, want 200", rec.Code, rec.Body)
		}

		rec := f.get(t, runPath(f.slashed, "/documents/os-prod/team%2Fa"))
		var document map[string]any
		numbers(t, rec.Body.Bytes(), &document)
		if document["project_id"] != slashedProjectID {
			t.Errorf("the document of %s = %s, want its own", slashedProjectID, rec.Body)
		}

		for _, path := range []string{
			runPath(goldenRegularRunID, "/documents/os-prod/proj-nobody"),
			runPath(goldenRegularRunID, "/documents/os-moon/proj-456"),
		} {
			rec := f.get(t, path)
			assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
			if got := problemDetail(t, rec); got != unknownDocumentDetail {
				t.Errorf("%s detail = %q, want %q", path, got, unknownDocumentDetail)
			}
		}
	})

	t.Run("serves the settlement the export writes", func(t *testing.T) {
		for _, c := range []struct {
			run    uuid.UUID
			golden string
		}{
			{goldenRegularRunID, "kickbacks/regular.json"},
			{goldenCorrectionRunID, "kickbacks/correction.json"},
		} {
			rec := f.get(t, runPath(c.run, "/kickbacks"))
			want := readFile(t, filepath.Join(goldenDir, c.golden))
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
				t.Errorf("the settlement of %s = %d\n%s\nwant the bytes of %s\n%s", c.run, rec.Code, rec.Body, c.golden, want)
			}
		}

		var settlement map[string]any
		numbers(t, f.get(t, runPath(f.empty, "/kickbacks")).Body.Bytes(), &settlement)
		if got := fmt.Sprint(settlement["beneficiaries"]); got != "[]" {
			t.Errorf("the beneficiaries of a run that owes nobody = %s, want []", got)
		}
	})

	t.Run("serves the rated records of rated.csv", func(t *testing.T) {
		want := textual(csvItems(t, filepath.Join(goldenDir, "regular", "rated.csv"), ratedColumns...),
			ratedColumns...)

		p := pageOf(t, f.get(t, runPath(goldenRegularRunID, "/rated-records")))
		if got := textual(p.Items, ratedColumns...); !slices.Equal(got, want) || p.NextCursor != nil {
			t.Errorf("rated records =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}

		items, pages := f.walk(t, runPath(goldenRegularRunID, "/rated-records?limit=2"))
		if got := textual(items, ratedColumns...); !slices.Equal(got, want) || pages != 6 {
			t.Errorf("the walk served %d pages of\n%s\nwant 6 of\n%s",
				pages, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}

		if empty := pageOf(t, f.get(t, runPath(f.empty, "/rated-records"))); len(empty.Items) != 0 {
			t.Errorf("the rated records of a run without any = %v, want none", empty.Items)
		}

		// A usage period that starts inside a second: the cursor carries the
		// microseconds, so the page after the first dimension resumes at the
		// second one rather than serving the first again.
		subSecond := seedCostRun(t, f.engine, costRun{from: costNovember, status: "completed"})
		from := time.Date(2026, 11, 3, 4, 5, 6, 123456000, time.UTC)
		var usageID uuid.UUID
		if err := f.engine.Store.Pool().QueryRow(t.Context(),
			`INSERT INTO usage_records (run_id, cloud, platform, resource_type, resource_id, project_id,
			                            state, from_ts, to_ts, seconds, usage)
			 VALUES ($1, 'os-prod', 'openstack', 'instance', 'abc-123', 'proj-456', 'active', $2, $3, 3600,
			         '{"ram_gb": 8, "vcpus": 4}'::jsonb)
			 RETURNING id`,
			subSecond, from, from.Add(time.Hour)).Scan(&usageID); err != nil {
			t.Fatalf("seeding the usage from %s: %v", from, err)
		}
		for _, dimension := range []string{"ram_gb", "vcpus"} {
			execEngine(t, f.engine,
				`INSERT INTO rated_records (run_id, usage_record_id, dimension, amount, currency)
				 VALUES ($1, $2, $3, 1.00, 'EUR')`, subSecond, usageID, dimension)
		}
		items, pages = f.walk(t, runPath(subSecond, "/rated-records?limit=1"))
		if got, want := textual(items, "from_ts", "dimension"), []string{
			"2026-11-03T04:05:06.123456Z,ram_gb", "2026-11-03T04:05:06.123456Z,vcpus",
		}; !slices.Equal(got, want) || pages != 2 {
			t.Errorf("the walk served %v over %d pages, want %v over 2", got, pages, want)
		}

		// A resource whose application changed: the records on either side of the
		// change name their own.
		items, pages = f.walk(t, runPath(taggedRun, "/rated-records?limit=1"))
		if got, want := textual(items, "from_ts", "dimension", "amount", "application"), []string{
			"2026-09-01T00:00:00Z,ram_gb,10.00,billing",
			"2026-09-01T00:00:00Z,vcpus,21.00,billing",
			"2026-09-11T00:00:00Z,ram_gb,20.00,shop",
			"2026-09-11T00:00:00Z,vcpus,42.00,shop",
		}; !slices.Equal(got, want) || pages != 4 {
			t.Errorf("the walk served %v over %d pages, want %v over 4", got, pages, want)
		}

		cursor := encodeCursor([]string{"os-prod", "openstack", "instance", "abc-123", "yesterday", "vcpus"})
		rec := f.get(t, runPath(goldenRegularRunID, "/rated-records?cursor="+cursor))
		assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
		if got := problemDetail(t, rec); got != badCursorDetail {
			t.Errorf("detail = %q, want %q", got, badCursorDetail)
		}
	})

	t.Run("serves the deltas of deltas.csv", func(t *testing.T) {
		want := textual(csvItems(t, filepath.Join(goldenDir, "correction", "deltas.csv"), deltaColumns...),
			deltaColumns...)

		p := pageOf(t, f.get(t, runPath(goldenCorrectionRunID, "/deltas")))
		if got := textual(p.Items, deltaColumns...); !slices.Equal(got, want) || p.NextCursor != nil {
			t.Errorf("deltas =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}

		items, pages := f.walk(t, runPath(goldenCorrectionRunID, "/deltas?limit=1"))
		if got := textual(items, deltaColumns...); !slices.Equal(got, want) || pages != 3 {
			t.Errorf("the walk served %d pages of %v, want 3 of %v", pages, got, want)
		}

		for _, run := range []uuid.UUID{goldenRegularRunID, f.emptyCorrection} {
			if p := pageOf(t, f.get(t, runPath(run, "/deltas"))); len(p.Items) != 0 {
				t.Errorf("the deltas of %s = %v, want none", run, p.Items)
			}
		}

		// A delta of a resource no registered project owned carries an empty
		// project id, which the cursor carries as the statement key os-prod/.
		orphaned := seedCostRun(t, f.engine, costRun{from: costOctober, status: "completed"})
		orphanCorrection := seedCostRun(t, f.engine, costRun{
			from: costOctober, status: "completed", kind: "correction", corrects: orphaned,
			startedAt: costNovember.Add(2 * time.Hour),
		})
		for _, projectID := range []string{"proj-456", ""} {
			execEngine(t, f.engine,
				`INSERT INTO correction_deltas (run_id, corrects_run_id, cloud, platform, resource_type,
				                                resource_id, project_id, dimension, old_amount, new_amount,
				                                delta, currency)
				 VALUES ($1, $2, 'os-prod', 'openstack', 'instance', 'abc-123', $3, 'vcpus', 2.00, 1.00, -1.00, 'EUR')`,
				orphanCorrection, orphaned, projectID)
		}
		items, pages = f.walk(t, runPath(orphanCorrection, "/deltas?limit=1"))
		if got := textual(items, "project_id"); !slices.Equal(got, []string{"", "proj-456"}) || pages != 2 {
			t.Errorf("the walk served %v over %d pages, want the orphaned delta, then proj-456, over 2", got, pages)
		}

		// Deltas that agree in everything but the application and the amounts: a
		// page that ends on the first of such a pair resumes at the second, so each
		// of the four is served exactly once, by dimension and then by application.
		items, pages = f.walk(t, runPath(taggedCorrection, "/deltas?limit=1"))
		if got, want := textual(items, "dimension", "application", "old_amount", "new_amount", "delta"), []string{
			"ram_gb,billing,10.00,15.00,5.00",
			"ram_gb,shop,20.00,15.00,-5.00",
			"vcpus,billing,21.00,31.50,10.50",
			"vcpus,shop,42.00,31.50,-10.50",
		}; !slices.Equal(got, want) || pages != 4 {
			t.Errorf("the walk served %v over %d pages, want %v over 4", got, pages, want)
		}

		// A position of this list has seven parts. Both refusals below differ from
		// it in one place, so it being served is what says which place they are
		// refused for.
		position := []string{"os-prod", "openstack", "instance", "abc-123", "os-prod/proj-456", "disk_gb", "untagged"}
		rest := pageOf(t, f.get(t, runPath(goldenCorrectionRunID, "/deltas?cursor="+encodeCursor(position))))
		if got := textual(rest.Items, "dimension"); !slices.Equal(got, []string{"ram_gb", "vcpus"}) {
			t.Errorf("the deltas after disk_gb = %v, want ram_gb and vcpus", got)
		}
		// The project travels as its statement key, and a key under another
		// cloud is no position a page of this API ended on.
		otherCloud := slices.Clone(position)
		otherCloud[4] = "os-dr/proj-456"
		for name, keys := range map[string][]string{
			"a project under another cloud": otherCloud,
			// A cursor issued before the application was part of the order.
			"six keys": position[:6],
		} {
			rec := f.get(t, runPath(goldenCorrectionRunID, "/deltas?cursor="+encodeCursor(keys)))
			assertProblem(t, rec, http.StatusBadRequest, problem.TypeValidation)
			if got := problemDetail(t, rec); got != badCursorDetail {
				t.Errorf("%s: detail = %q, want %q", name, got, badCursorDetail)
			}
		}
	})

	t.Run("answers 500 over an engine database below version 4", func(t *testing.T) {
		behind := f.engine.NewSiblingDB(t, "below_reporting_reader")
		if _, err := enginestore.Migrate(t.Context(), behind); err != nil {
			t.Fatalf("migrating the sibling database: %v", err)
		}
		if _, err := enginestore.MigrateDownTo(t.Context(), behind, 3); err != nil {
			t.Fatalf("rolling the sibling database back to version 3: %v", err)
		}
		// tally_reporting is a role of the server, so it logs in here as well,
		// and finds no grant on any table of this database.
		reader, err := costs.New(t.Context(),
			enginestoretest.URLAs(t, behind, enginestore.ReportingRole, costRolePassword), 2)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		t.Cleanup(reader.Close)
		logs := &lockedBuffer{}
		a := newCostAPI(t, f.store, reader, logs)

		for _, path := range ratedCostPaths() {
			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
		}
		if !strings.Contains(logs.String(), "permission denied") {
			t.Errorf("the log holds no permission denied:\n%s", logs)
		}
	})

	// Last, because it stops the engine database every case above reads.
	t.Run("answers 500 while the engine database is down and stays ready", func(t *testing.T) {
		stopTimeout := 10 * time.Second
		if err := f.engine.Container.Stop(t.Context(), &stopTimeout); err != nil {
			t.Fatalf("stopping the engine database: %v", err)
		}

		for _, path := range ratedCostPaths() {
			logs := &lockedBuffer{}
			a := newCostAPI(t, f.store, f.costs, logs)

			rec := a.call(t, http.MethodGet, path, f.readAll, nil)
			assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
			if got := problemDetail(t, rec); got != ratedCostDetail {
				t.Errorf("%s detail = %q, want %q", path, got, ratedCostDetail)
			}
			line := errorLine(t, logs)
			if line == nil || line["request_id"] == nil || line["error"] == nil {
				t.Errorf("%s logged %v, want an error line with the request id and the cause", path, line)
			}
		}

		if rec := f.call(t, http.MethodGet, "/readyz", "", nil); rec.Code != http.StatusOK {
			t.Errorf("/readyz = %d %s, want 200: the engine database is not what readiness reads", rec.Code, rec.Body)
		}
	})
}

// assertAddsUp checks that the amounts per resource type and the amounts per
// application of one cost item each add up to its base.
func assertAddsUp(t *testing.T, item map[string]any) {
	t.Helper()

	base := decimal.RequireFromString(fmt.Sprint(item["base"]))
	for _, member := range []string{"resource_types", "applications"} {
		entries, ok := item[member].([]any)
		if !ok || len(entries) == 0 {
			t.Fatalf("the item %v holds no %s", item, member)
		}
		sum := decimal.Zero
		for _, entry := range entries {
			sum = sum.Add(decimal.RequireFromString(fmt.Sprint(entry.(map[string]any)["amount"])))
		}
		if !sum.Equal(base) {
			t.Errorf("the %s of %v add up to %s, want the base %s", member, item, sum, base)
		}
	}
}

// applicationsOf renders the applications of one cost item as name=amount
// pairs, in the order served.
func applicationsOf(item map[string]any) string {
	entries, _ := item["applications"].([]any)
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		application := entry.(map[string]any)
		parts = append(parts, fmt.Sprintf("%v=%v", application["application"], application["amount"]))
	}
	return strings.Join(parts, " ")
}

// idsOf is the id member of every item, in order.
func idsOf(items []map[string]any) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, fmt.Sprint(item["id"]))
	}
	return ids
}

// errorLine is the first log line at level ERROR, or nil.
func errorLine(t *testing.T, logs *lockedBuffer) map[string]any {
	t.Helper()

	for raw := range strings.SplitSeq(logs.String(), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("decoding the log line %q: %v", raw, err)
		}
		if line["level"] == "ERROR" {
			return line
		}
	}
	return nil
}
