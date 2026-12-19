package export_test

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"

	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/statements"
)

// soloStatementKey is the project of the workbook fixture that is a member of
// no meta-project.
var soloStatementKey = statements.Key("os-prod", "proj-solo")

// soloDocument is what the statements package stored for that project: a
// volume of its own, an instance of a project attributed to it, and a discount
// of a partner. It is the one document of the fixture with a related cost and
// an adjustment, so a column built from the line items alone, and a base read
// off the total, both show up in its row.
const soloDocument = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-solo","platform":"openstack",` +
	`"line_items":[{"resource_type":"volume","resource_id":"vol-solo","platform":"openstack",` +
	`"application":"untagged","description":"100 GB volume","periods":[],"total":10.00}],` +
	`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-solo","platform":"openstack",` +
	`"line_items":[{"resource_type":"instance","resource_id":"vm-solo","platform":"openstack",` +
	`"application":"untagged","description":"m1.small instance","periods":[],"total":30.00}],"total":30.00}],` +
	`"base_cost":40.00,"adjustments":[{"type":"project_discount","relation_type":"managed_by",` +
	`"relation_target":"partner-corp","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
	`"rate":0.100000,"base":40.00,"amount":-4.00}],` +
	`"net_cost":36.00,"kickback_total":0.00,"total":36.00,"currency":"EUR"}`

// workbookRun is the month of rollupRun with a third project that is a member
// of no meta-project, so every sheet of a workbook has a row to show: two
// groups that share a member, and the sheet of the projects in none.
func workbookRun(t *testing.T) export.Run {
	t.Helper()

	run := rollupRun(t)
	// Last, which is where ListProjectStatements returns it: os-prod/proj-solo
	// sorts after os-prod/proj-456.
	run.Statements = append(run.Statements, statements.Statement{
		Key:      soloStatementKey,
		Document: []byte(soloDocument),
		Total:    decimal.RequireFromString("36.00"),
		Currency: currency,
	})
	return run
}

// workbookCorrectionRun is the correction of that month with its one credit
// note a member of customer-alpha.
func workbookCorrectionRun(t *testing.T) export.Run {
	t.Helper()

	run := correctionRun(t)
	run.Rollup = &export.Rollup{
		RelationType: "member_of",
		Groups: []export.RollupGroup{{
			Key:       statements.Key("meta", "customer-alpha"),
			Cloud:     "meta",
			ProjectID: "customer-alpha",
			Platform:  "meta",
			Members: []export.RollupMember{{
				StatementKey: statementKey,
				Cloud:        "os-prod",
				ProjectID:    projectID,
				Total:        decimal.RequireFromString("-24.00"),
				Currency:     currency,
			}},
			Total:    decimal.RequireFromString("-24.00"),
			Currency: currency,
		}},
	}
	return run
}

// adjustedCreditNote is the credit note of a discounted project with an
// attributed instance, the way corrections stores one: a volume line item of
// -10.00, a related cost whose instance line item is -20.00, a base delta of
// -30.00, and a discount that shrank with it by 3.00, so the note settles
// -27.00. It is the one credit note of the tests whose base is not its total.
const adjustedCreditNote = `{"billing_period":{"from":"2026-03-01T00:00:00Z","to":"2026-04-01T00:00:00Z"},` +
	`"project_id":"proj-456","platform":"openstack","corrects_run_id":"3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4",` +
	`"line_items":[{"resource_type":"volume","resource_id":"vol-456","platform":"openstack",` +
	`"application":"untagged","dimensions":{"size_gb":{"old":20.00,"new":10.00,"delta":-10.00}},"total":-10.00}],` +
	`"related_costs":[{"relation_type":"infrastructure_tenant","project_id":"tenant-456","platform":"openstack",` +
	`"line_items":[{"resource_type":"instance","resource_id":"vm-456","platform":"openstack",` +
	`"application":"untagged","dimensions":{"vcpus":{"old":40.00,"new":20.00,"delta":-20.00}},"total":-20.00}],` +
	`"total":-20.00}],` +
	`"base_delta":-30.00,"adjustments":[{"type":"project_discount","relation_type":"managed_by",` +
	`"relation_target":"partner-corp","relation_id":"11111111-1111-1111-1111-111111111111","scope":"all",` +
	`"rate":0.100000,"old":-10.00,"new":-7.00,"delta":3.00}],` +
	`"net_delta":-27.00,"kickback_delta":0.00,"total":-27.00,"currency":"EUR"}`

// TestWorkbookGolden pins every sheet of the workbook of a regular run and of a
// correction, each rendered row by row as comma-separated text. The sheets and
// their columns are what a controlling colleague reads a customer's month off,
// so a change to a column, a label or a sum has to show up here.
func TestWorkbookGolden(t *testing.T) {
	cases := []struct {
		name   string
		run    func(t *testing.T) export.Run
		golden string
		sheets []string
		files  []string
	}{
		{
			name:   "a regular run",
			run:    workbookRun,
			golden: "workbook",
			sheets: []string{"Summary", "customer-alpha", "customer-beta", "No meta-project"},
			files:  []string{"summary.csv", "customer-alpha.csv", "customer-beta.csv", "no-meta-project.csv"},
		},
		{
			name:   "a correction",
			run:    workbookCorrectionRun,
			golden: "workbook-correction",
			sheets: []string{"Summary", "customer-alpha", "No meta-project"},
			files:  []string{"summary.csv", "customer-alpha.csv", "no-meta-project.csv"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := workbookOf(t, c.run(t))
			if got := f.GetSheetList(); !slices.Equal(got, c.sheets) {
				t.Fatalf("GetSheetList() = %q, want %q", got, c.sheets)
			}
			for i, sheet := range c.sheets {
				got := sheetCSV(t, f, sheet)
				want := read(t, filepath.Join("testdata", "golden", c.golden, c.files[i]))
				if !bytes.Equal(got, want) {
					t.Errorf("the sheet %s =\n%s\nwant\n%s", sheet, got, want)
				}
			}
		})
	}

	t.Run("a statement of two meta-projects is listed on both", func(t *testing.T) {
		f := workbookOf(t, workbookRun(t))
		for _, sheet := range []string{"customer-alpha", "customer-beta"} {
			if !slices.ContainsFunc(sheetRows(t, f, sheet), func(row []string) bool {
				return len(row) > 1 && row[0] == "os-prod" && row[1] == projectID
			}) {
				t.Errorf("the sheet %s lists no row for os-prod/%s, want one", sheet, projectID)
			}
		}
	})

	t.Run("the run total counts every statement once", func(t *testing.T) {
		f := workbookOf(t, workbookRun(t))
		total := rowStartingWith(t, sheetRows(t, f, "Summary"), "Run total")
		if total[3] != "3" || total[6] != "186.77" {
			t.Errorf("the Run total row = %q, want 3 projects and a total of 186.77", total)
		}

		// The three sheets list proj-456 twice, so their totals add up to more.
		sheets := decimal.Zero
		for _, sheet := range []string{"customer-alpha", "customer-beta", "No meta-project"} {
			rows := sheetRows(t, f, sheet)
			sheets = sheets.Add(amountAt(t, rows, "Total", "Total"))
		}
		if want := decimal.RequireFromString("315.22"); !sheets.Equal(want) {
			t.Errorf("the Total rows of the three sheets add up to %s, want %s", sheets, want)
		}
	})

	t.Run("a correction says so and sums its deltas", func(t *testing.T) {
		f := workbookOf(t, workbookCorrectionRun(t))
		rows := sheetRows(t, f, "Summary")
		if got := rows[1]; !slices.Equal(got, []string{"Kind", "correction"}) {
			t.Errorf("row 2 = %q, want Kind and correction", got)
		}
		if got := rows[2]; !slices.Equal(got, []string{"Corrects run", regularRunID.String()}) {
			t.Errorf("row 3 = %q, want Corrects run and %s", got, regularRunID)
		}
		if got := rows[8][4:7]; !slices.Equal(got, []string{"Base delta", "Adjustment delta", "Total delta"}) {
			t.Errorf("the amount headers = %q, want the three delta headers", got)
		}

		// What the credit notes sum to is what deltas.csv of the same run sums to.
		deltas := readCSV(t, filepath.Join("testdata", "golden", "correction", "deltas.csv"))
		column := slices.Index(deltas[0], "delta")
		want := decimal.Zero
		for _, row := range deltas[1:] {
			want = want.Add(decimal.RequireFromString(row[column]))
		}
		if got := amountAt(t, rows, "Run total", "Total delta"); !got.Equal(want) || got.StringFixed(2) != "-24.00" {
			t.Errorf("the Total delta of the Run total row = %s, want %s, the sum of deltas.csv", got, want)
		}
	})
}

// TestWorkbookCorrectionOfAnAdjustedProject pins the row of a credit note an
// adjustment change reached: the line items of its related cost are in the
// columns beside its own, its base delta is the base rather than its total, and
// the change of the discount is the adjustment delta.
func TestWorkbookCorrectionOfAnAdjustedProject(t *testing.T) {
	run := workbookCorrectionRun(t)
	total := decimal.RequireFromString("-27.00")
	run.Statements[0].Document = []byte(adjustedCreditNote)
	run.Statements[0].Total = total
	run.Rollup.Groups[0].Members[0].Total = total
	run.Rollup.Groups[0].Total = total

	f := workbookOf(t, run)
	assertTable(t, f, "customer-alpha", ""+
		"Cloud,Project,openstack.instance,openstack.volume,Base delta,Adjustment delta,Total delta,Currency\n"+
		"os-prod,proj-456,-20.00,-10.00,-30.00,3.00,-27.00,EUR\n"+
		"Total,,-20.00,-10.00,-30.00,3.00,-27.00,EUR\n")
}

// TestWorkbookRendersTheSameBytesTwice pins that a workbook is a function of
// the run: nothing in it records when it was rendered, so exporting one
// finalized run twice yields the same file.
func TestWorkbookRendersTheSameBytesTwice(t *testing.T) {
	first, err := export.Workbook(workbookRun(t))
	if err != nil {
		t.Fatalf("Workbook() error = %v, want nil", err)
	}
	// Go randomizes the order of every range over a map, so a part written in
	// map order shows up across many renders rather than reliably across two.
	for i := range 20 {
		again, err := export.Workbook(workbookRun(t))
		if err != nil {
			t.Fatalf("Workbook() error = %v, want nil", err)
		}
		if !bytes.Equal(first, again) {
			t.Fatalf("Workbook() rendered %d bytes and on render %d %d different ones, want the same bytes every time",
				len(first), i+2, len(again))
		}
	}

	props, err := workbookOf(t, workbookRun(t)).GetDocProps()
	if err != nil {
		t.Fatalf("GetDocProps() error = %v, want nil", err)
	}
	// The run's start, which is a value of the run rather than of the export.
	const started = "2026-04-04T00:00:00Z"
	if props.Creator != "tally-engine" || props.Created != started || props.Modified != started {
		t.Errorf("GetDocProps() = creator %q, created %q, modified %q, want tally-engine and %s twice",
			props.Creator, props.Created, props.Modified, started)
	}
}

// TestWorkbookWithoutStatements pins the workbook of a run that billed nobody:
// it is written, with sums of zero and no currency, rather than refused.
func TestWorkbookWithoutStatements(t *testing.T) {
	run := regularRun(t)
	run.Statements, run.Rated = nil, nil
	run.Rollup = &export.Rollup{RelationType: "member_of", Groups: []export.RollupGroup{}}

	f := workbookOf(t, run)
	if got, want := f.GetSheetList(), []string{"Summary", "No meta-project"}; !slices.Equal(got, want) {
		t.Fatalf("GetSheetList() = %q, want %q", got, want)
	}
	assertTable(t, f, "Summary", ""+
		"Sheet,Cloud,Meta-project,Projects,Base cost,Adjustments,Total,Currency\n"+
		"No meta-project,,,0,0.00,0.00,0.00\n"+
		"Run total,,,0,0.00,0.00,0.00\n"+
		"\n"+
		"A project that belongs to several meta-projects is listed on each of their sheets. "+
		"The run total counts every project once.\n")
	assertTable(t, f, "No meta-project", ""+
		"Cloud,Project,Base cost,Adjustments,Total,Currency\n"+
		"Total,,0.00,0.00,0.00\n")
}

// TestWorkbookWithoutGroups pins the workbook of a run none of whose projects
// is a member of a meta-project: every statement is on No meta-project, and
// there is no sheet beside it.
func TestWorkbookWithoutGroups(t *testing.T) {
	run := regularRun(t)
	run.Rollup = &export.Rollup{RelationType: "member_of", Groups: []export.RollupGroup{}}

	f := workbookOf(t, run)
	if got, want := f.GetSheetList(), []string{"Summary", "No meta-project"}; !slices.Equal(got, want) {
		t.Fatalf("GetSheetList() = %q, want %q", got, want)
	}
	assertTable(t, f, "No meta-project", ""+
		"Cloud,Project,openstack.instance,openstack.volume,Base cost,Adjustments,Total,Currency\n"+
		"os-dr,proj-789,0.00,22.32,22.32,0.00,22.32,EUR\n"+
		"os-prod,proj-456,128.45,0.00,128.45,0.00,128.45,EUR\n"+
		"Total,,128.45,22.32,150.77,0.00,150.77,EUR\n")
	if got := rowStartingWith(t, sheetRows(t, f, "Summary"), "No meta-project"); got[3] != "2" {
		t.Errorf("the No meta-project row of Summary = %q, want 2 projects", got)
	}
}

// TestWorkbookRefusals pins what a workbook is refused over: each refusal
// returns an error and no bytes, so the writer behind it leaves no file.
func TestWorkbookRefusals(t *testing.T) {
	id := regularRunID.String()
	cases := []struct {
		name   string
		change func(run *export.Run)
		want   string
	}{
		{
			name:   "a run without a rollup",
			change: func(run *export.Run) { run.Rollup = nil },
			want:   "the workbook of run " + id + " needs the member_of rollup",
		},
		{
			name:   "a run summed under the partners",
			change: func(run *export.Run) { run.Rollup.RelationType = "managed_by" },
			want:   "the workbook of run " + id + " needs the member_of rollup",
		},
		{
			name: "a member the run holds no statement for",
			change: func(run *export.Run) {
				group := &run.Rollup.Groups[0]
				group.Members = append(group.Members, export.RollupMember{StatementKey: "os-prod/proj-missing"})
			},
			want: "the rollup of meta/customer-alpha names the member os-prod/proj-missing, " +
				"which run " + id + " holds no statement for",
		},
		{
			name: "a key that is not cloud/project",
			change: func(run *export.Run) {
				run.Statements = append(run.Statements, statements.Statement{
					Key: "no-slash", Document: []byte(drDocument), Total: decimal.RequireFromString("22.32"), Currency: currency,
				})
			},
			want: "the statement no-slash of run " + id + `: the statement key "no-slash" is not cloud/project`,
		},
		{
			name: "a document holding a field the type does not have",
			change: func(run *export.Run) {
				run.Statements[1].Document = []byte(`{"project_id":"proj-456","invoice_number":"x"}`)
			},
			want: "decoding the stored document of statement " + statementKey + " of run " + id + ":",
		},
		{
			name:   "line items that do not add up to the base",
			change: func(run *export.Run) { run.Statements[0].Total = decimal.RequireFromString("30.00") },
			want: "the line items of statement " + drStatementKey + " of run " + id +
				" add up to 22.32, and its base is 30.00",
		},
		{
			name:   "statements in two currencies",
			change: func(run *export.Run) { run.Statements[2].Currency = "USD" },
			want:   "run " + id + " holds statements in EUR and in USD, and a workbook sums one currency",
		},
		{
			// strings.ToLower holds the two apart, and excelize, which matches a
			// sheet name under strings.EqualFold, would list both on one sheet.
			name: "two meta-projects excelize holds to be one sheet",
			change: func(run *export.Run) {
				run.Rollup.Groups[0].ProjectID = "s"
				run.Rollup.Groups[1].ProjectID = "ſ"
			},
			want: "rendering run.xlsx of run " + id + `: the sheet name "ſ" folds onto the name of another sheet`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := workbookRun(t)
			c.change(&r)

			body, err := export.Workbook(r)
			if err == nil {
				t.Fatalf("Workbook() error = nil, want %q", c.want)
			}
			if !strings.HasPrefix(err.Error(), c.want) {
				t.Errorf("Workbook() error = %v, want it to start with %q", err, c.want)
			}
			if body != nil {
				t.Errorf("Workbook() = %d bytes, want none", len(body))
			}
		})
	}
}

// TestSheetNames pins the names the sheets of the meta-projects take. A
// project id is free text, and Excel refuses a name with some characters, a
// long one, and one that another sheet holds in any case, so each of those is
// changed into a name it accepts. The Sheet column of Summary names the sheet
// beside its meta-project, which is what resolves a changed name.
func TestSheetNames(t *testing.T) {
	ps := func(n int) string { return strings.Repeat("p", n) }
	cases := []struct {
		name      string
		ids, want []string
	}{
		{name: "refused characters", ids: []string{"a/b:c"}, want: []string{"a_b_c"}},
		{name: "every refused character", ids: []string{`:\/?*[]`}, want: []string{"_______"}},
		{name: "a long id", ids: []string{ps(40)}, want: []string{ps(31)}},
		{name: "a surrogate pair at the cut", ids: []string{ps(30) + "😀"}, want: []string{ps(30)}},
		{name: "an apostrophe the cut exposes", ids: []string{ps(30) + "'x"}, want: []string{ps(30) + "_"}},
		{name: "a second case", ids: []string{"team", "Team", "TEAM"}, want: []string{"team", "Team (2)", "TEAM (3)"}},
		{
			name: "the names the workbook holds",
			ids:  []string{"Summary", "No meta-project", "History"},
			want: []string{"Summary (2)", "No meta-project (2)", "History (2)"},
		},
		{name: "an empty id", ids: []string{""}, want: []string{"_"}},
		{name: "an apostrophe", ids: []string{"'"}, want: []string{"_"}},
		{name: "apostrophes around an id", ids: []string{"'x'"}, want: []string{"_x_"}},
		{name: "a long id twice", ids: []string{ps(31), ps(31)}, want: []string{ps(31), ps(27) + " (2)"}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := workbookOf(t, groupedRun(t, c.ids))
			sheets := f.GetSheetList()
			want := slices.Concat([]string{"Summary"}, c.want, []string{"No meta-project"})
			if !slices.Equal(sheets, want) {
				t.Fatalf("GetSheetList() = %q, want %q", sheets, want)
			}

			folded := make(map[string]bool, len(sheets))
			for _, name := range sheets {
				if units := len(utf16.Encode([]rune(name))); units > excelize.MaxSheetNameLength {
					t.Errorf("the sheet %q is %d UTF-16 units long, want at most %d",
						name, units, excelize.MaxSheetNameLength)
				}
				if _, err := excelize.NewFile().NewSheet(name); err != nil {
					t.Errorf("NewSheet(%q) error = %v, want nil", name, err)
				}
				if folded[strings.ToLower(name)] {
					t.Errorf("the sheet %q folds onto another one", name)
				}
				folded[strings.ToLower(name)] = true
			}

			// The Sheet column names each sheet beside the meta-project it lists.
			rows := sheetRows(t, f, "Summary")
			for i, id := range c.ids {
				if got := rows[headerRowIndex+1+i]; got[0] != c.want[i] || got[2] != id {
					t.Errorf("Summary row %d = %q, want the sheet %q beside %q", headerRowIndex+2+i, got, c.want[i], id)
				}
			}
		})
	}
}

// TestWorkbookKeepsAFormulaAsText pins that an identifier is a text cell. A
// project id is text an event carried in, and one that starts with = would
// otherwise reach HYPERLINK on the finance workstation; a string cell is never
// evaluated, so it needs none of the apostrophe the CSV writer puts in front.
func TestWorkbookKeepsAFormulaAsText(t *testing.T) {
	const id = `=HYPERLINK("http://x","y")`
	run := regularRun(t)
	run.Statements = []statements.Statement{{
		Key: statements.Key("os-prod", id), Document: []byte(drDocument),
		Total: decimal.RequireFromString("22.32"), Currency: currency,
	}}
	run.Rollup = &export.Rollup{RelationType: "member_of", Groups: []export.RollupGroup{}}

	f := workbookOf(t, run)
	const sheet, cell = "No meta-project", "B10"
	kind, err := f.GetCellType(sheet, cell)
	if err != nil {
		t.Fatalf("GetCellType() error = %v, want nil", err)
	}
	if kind != excelize.CellTypeSharedString && kind != excelize.CellTypeInlineString {
		t.Errorf("GetCellType(%s) = %v, want a string type", cell, kind)
	}
	if formula, err := f.GetCellFormula(sheet, cell); err != nil || formula != "" {
		t.Errorf("GetCellFormula(%s) = %q, %v, want no formula", cell, formula, err)
	}
	if value, err := f.GetCellValue(sheet, cell); err != nil || value != id {
		t.Errorf("GetCellValue(%s) = %q, %v, want %q without a prefix", cell, value, err, id)
	}
}

// TestWorkbookStylesTheHeaderAndTheTotals pins the two style rules of the
// reference: the header row and the Total and Run total rows are bold, and an
// amount on a total row is formatted #,##0.00 like any other.
func TestWorkbookStylesTheHeaderAndTheTotals(t *testing.T) {
	f := workbookOf(t, workbookRun(t))
	cases := []struct {
		name, sheet, cell string
		numFmt            int
		bold              bool
	}{
		{name: "a member row", sheet: "customer-alpha", cell: "C10", numFmt: 4},
		{name: "the Total row", sheet: "customer-alpha", cell: "C11", numFmt: 4, bold: true},
		{name: "the Run total row", sheet: "Summary", cell: "G13", numFmt: 4, bold: true},
		{name: "the header", sheet: "Summary", cell: "A9", bold: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, err := f.GetCellStyle(c.sheet, c.cell)
			if err != nil {
				t.Fatalf("GetCellStyle() error = %v, want nil", err)
			}
			style, err := f.GetStyle(id)
			if err != nil {
				t.Fatalf("GetStyle() error = %v, want nil", err)
			}
			if style.NumFmt != c.numFmt {
				t.Errorf("the number format of %s!%s = %d, want %d", c.sheet, c.cell, style.NumFmt, c.numFmt)
			}
			if bold := style.Font != nil && style.Font.Bold; bold != c.bold {
				t.Errorf("%s!%s is bold = %t, want %t", c.sheet, c.cell, bold, c.bold)
			}
		})
	}
}

// TestWorkbookWritesAmountsAsNumbers pins that an amount is a number cell
// holding the two-place decimal it was billed at, formatted #,##0.00, so a
// spreadsheet sums the column, and a credit keeps its sign.
func TestWorkbookWritesAmountsAsNumbers(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T) export.Run
		want string
	}{
		{name: "a statement", run: workbookRun, want: "128.45"},
		{name: "a credit note", run: workbookCorrectionRun, want: "-24.00"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := workbookOf(t, c.run(t))
			const sheet, cell = "customer-alpha", "C10"
			kind, err := f.GetCellType(sheet, cell)
			if err != nil {
				t.Fatalf("GetCellType() error = %v, want nil", err)
			}
			if kind != excelize.CellTypeUnset && kind != excelize.CellTypeNumber {
				t.Errorf("GetCellType(%s) = %v, want a number", cell, kind)
			}
			if value, err := f.GetCellValue(sheet, cell, excelize.Options{RawCellValue: true}); err != nil ||
				value != c.want {
				t.Errorf("GetCellValue(%s) = %q, %v, want %q", cell, value, err, c.want)
			}

			id, err := f.GetCellStyle(sheet, cell)
			if err != nil {
				t.Fatalf("GetCellStyle() error = %v, want nil", err)
			}
			style, err := f.GetStyle(id)
			if err != nil {
				t.Fatalf("GetStyle() error = %v, want nil", err)
			}
			if style.NumFmt != 4 {
				t.Errorf("the number format of %s = %d, want 4, #,##0.00", cell, style.NumFmt)
			}
		})
	}
}

// TestXLSXFilesWritesTheWorkbookAlone pins what the workbook writer leaves in
// its directory: run.xlsx, holding the bytes Workbook renders, and no kickbacks
// file, because the partner settlement stays in kickbacks.json and
// kickbacks.csv. A run the renderer refuses leaves no directory at all.
func TestXLSXFilesWritesTheWorkbookAlone(t *testing.T) {
	t.Run("a run with the member_of rollup", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "out")
		if err := xlsxFiles(dir).Export(t.Context(), workbookRun(t)); err != nil {
			t.Fatalf("Export() error = %v, want nil", err)
		}
		assertNames(t, dir, []string{"run.xlsx"})

		want, err := export.Workbook(workbookRun(t))
		if err != nil {
			t.Fatalf("Workbook() error = %v, want nil", err)
		}
		if got := read(t, filepath.Join(dir, "run.xlsx")); !bytes.Equal(got, want) {
			t.Errorf("run.xlsx holds %d bytes, want the %d Workbook renders", len(got), len(want))
		}
	})

	t.Run("a run without a rollup", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "out")
		err := xlsxFiles(dir).Export(t.Context(), regularRun(t))
		if err == nil || !strings.Contains(err.Error(), "needs the member_of rollup") {
			t.Fatalf("Export() error = %v, want the run refused", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%s) error = %v, want the directory never created", dir, err)
		}
	})
}

// headerRowIndex is the index GetRows returns the header row of every sheet
// under: row 9.
const headerRowIndex = 8

// groupedRun is a run of one statement per id, each the one member of a
// meta-project of that id, in the order of the ids.
func groupedRun(t *testing.T, ids []string) export.Run {
	t.Helper()

	run := regularRun(t)
	run.Statements = nil
	run.Rollup = &export.Rollup{RelationType: "member_of", Groups: []export.RollupGroup{}}
	for i, id := range ids {
		key := statements.Key("os-prod", fmt.Sprintf("proj-%d", i))
		total := decimal.RequireFromString("22.32")
		run.Statements = append(run.Statements, statements.Statement{
			Key: key, Document: []byte(drDocument), Total: total, Currency: currency,
		})
		run.Rollup.Groups = append(run.Rollup.Groups, export.RollupGroup{
			Key: statements.Key("meta", id), Cloud: "meta", ProjectID: id, Platform: "meta",
			Members: []export.RollupMember{{
				StatementKey: key, Cloud: "os-prod", ProjectID: fmt.Sprintf("proj-%d", i),
				Total: total, Currency: currency,
			}},
			Total: total, Currency: currency,
		})
	}
	return run
}

// workbookOf renders a run's workbook and opens it the way a reader does.
func workbookOf(t *testing.T, run export.Run) *excelize.File {
	t.Helper()

	body, err := export.Workbook(run)
	if err != nil {
		t.Fatalf("Workbook() error = %v, want nil", err)
	}
	return openWorkbook(t, body)
}

// openWorkbook opens a rendered workbook.
func openWorkbook(t *testing.T, body []byte) *excelize.File {
	t.Helper()

	f, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("opening the workbook: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// sheetRows is one sheet's rows as their cells hold them: an amount as the
// decimal literal rather than as its format renders it. A row ends at its last
// cell with a value, and an empty row is an empty one.
func sheetRows(t *testing.T, f *excelize.File, sheet string) [][]string {
	t.Helper()

	rows, err := f.GetRows(sheet, excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatalf("reading the sheet %s: %v", sheet, err)
	}
	return rows
}

// sheetCSV is one sheet rendered row by row as comma-separated text, which is
// what the golden files hold.
func sheetCSV(t *testing.T, f *excelize.File, sheet string) []byte {
	t.Helper()

	var body bytes.Buffer
	if err := csv.NewWriter(&body).WriteAll(sheetRows(t, f, sheet)); err != nil {
		t.Fatalf("rendering the sheet %s as CSV: %v", sheet, err)
	}
	return body.Bytes()
}

// assertTable holds the rows of a sheet from its header on to want.
func assertTable(t *testing.T, f *excelize.File, sheet, want string) {
	t.Helper()

	rows := sheetRows(t, f, sheet)
	var body bytes.Buffer
	if err := csv.NewWriter(&body).WriteAll(rows[headerRowIndex:]); err != nil {
		t.Fatalf("rendering the sheet %s as CSV: %v", sheet, err)
	}
	if got := body.String(); got != want {
		t.Errorf("the sheet %s from its header on =\n%s\nwant\n%s", sheet, got, want)
	}
}

// rowStartingWith is the first row whose first cell is first.
func rowStartingWith(t *testing.T, rows [][]string, first string) []string {
	t.Helper()

	for _, row := range rows {
		if len(row) > 0 && row[0] == first {
			return row
		}
	}
	t.Fatalf("no row starts with %q", first)
	return nil
}

// amountAt is the amount in the column under header of the row that starts
// with first.
func amountAt(t *testing.T, rows [][]string, first, header string) decimal.Decimal {
	t.Helper()

	column := slices.Index(rows[headerRowIndex], header)
	if column < 0 {
		t.Fatalf("the header %q holds no column %s", rows[headerRowIndex], header)
	}
	amount, err := decimal.NewFromString(rowStartingWith(t, rows, first)[column])
	if err != nil {
		t.Fatalf("the %s of the row %s: %v", header, first, err)
	}
	return amount
}
