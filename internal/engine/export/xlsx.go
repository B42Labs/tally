package export

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/core/project"
	"github.com/b42labs/tally/internal/engine/corrections"
	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/engine/statements"
)

// WorkbookFileName is the one file an XLSX export writes.
const WorkbookFileName = "run.xlsx"

// The two sheets every workbook holds beside the sheets of its meta-projects,
// and the row the column headers of every sheet stand in: seven rows of labels
// and an empty one are above it.
const (
	summarySheet   = "Summary"
	ungroupedSheet = "No meta-project"
	headerRow      = 9
)

// summaryNote is the text under the table of the Summary sheet.
const summaryNote = "A project that belongs to several meta-projects is listed on each of their sheets. " +
	"The run total counts every project once."

// The widths of the columns of every sheet: the identifiers in A to C, the
// amounts in the columns after them.
const (
	identifierWidth = 28
	amountWidth     = 18
)

// amountFormat is the built-in number format #,##0.00 every amount carries.
const amountFormat = 4

// sheetNameReplacer replaces the characters Excel refuses in a sheet name.
var sheetNameReplacer = strings.NewReplacer(
	":", "_", `\`, "_", "/", "_", "?", "_", "*", "_", "[", "_", "]", "_")

// totals is what one statement carries, or what a set of statements adds up
// to: the sum of its line items per resource type key, <platform>.<resource_type>,
// its base, its adjustments and its total.
type totals struct {
	amounts                  map[string]decimal.Decimal
	base, adjustments, total decimal.Decimal
}

// add adds other to t.
func (t *totals) add(other totals) {
	for key, amount := range other.amounts {
		t.amounts[key] = t.amounts[key].Add(amount)
	}
	t.base = t.base.Add(other.base)
	t.adjustments = t.adjustments.Add(other.adjustments)
	t.total = t.total.Add(other.total)
}

// workbookRow is one statement as a sheet lists it: the key it is stored
// under, the two halves of that key, and its amounts.
type workbookRow struct {
	key, cloud, project string
	totals
}

// sumOf is what rows add up to. Every amount is a two-place decimal, so the
// sums are exact and are never rounded again.
func sumOf(rows []workbookRow) totals {
	sum := totals{amounts: map[string]decimal.Decimal{}}
	for _, row := range rows {
		sum.add(row.totals)
	}
	return sum
}

// workbookSheet is one sheet that lists statements: a meta-project's, or the
// one of the statements that are members of none, which names no meta-project.
type workbookSheet struct {
	name, cloud, projectID string
	rows                   []workbookRow
}

// XLSXFiles writes a run as one workbook into a directory, run.xlsx, rendered
// by Workbook from the statements and the member_of rollup. It writes no
// kickbacks file: what a partner is paid stays in kickbacks.json and
// kickbacks.csv. It is the BillingExporter the finance team's spreadsheet is fed
// from. The workbook lists the statements of every meta-project of the run and
// of every project in none, so it is the finance team's view of the whole run
// and not a file to hand to one customer.
type XLSXFiles struct {
	// Dir is where the file is written. It is created, with every parent it
	// needs, when the export has rendered the workbook.
	Dir string
}

// Export writes run.xlsx into Dir. The workbook is rendered before the
// directory is touched, so a run Workbook refuses leaves no directory and no
// file behind, and a write that fails takes the file with it.
//
// The context is not read, for the reason JSONFiles.Export gives.
func (x XLSXFiles) Export(_ context.Context, run Run) error {
	body, err := Workbook(run)
	if err != nil {
		return err
	}
	if err := prepareDir(x.Dir); err != nil {
		return err
	}
	return writeFiles(x.Dir, []artifact{{name: WorkbookFileName, body: body}})
}

// Workbook renders run.xlsx for a run that carries the member_of rollup: a
// Summary sheet, one sheet per group in the order the rollup holds them, and
// the No meta-project sheet. A sheet lists one row per statement with one
// column per resource type, the base, the adjustments and the total. It reads
// the statements and the rollup alone, and every amount is a static value: a
// sum of decimals rather than a formula.
//
// A run without the member_of rollup, a member the run holds no statement for,
// a statement whose key or whose stored document is refused, line items that do
// not add up to the base, and statements in two currencies are refused, and so
// is a failure of excelize, each with no bytes.
//
// The writer is excelize (author's decision of 2026-12-19, named here per
// guardrail 10 of roadmap/00-conventions.md), through its in-memory API alone:
// its StreamWriter writes its parts in map order, and an export of one run
// yields the same bytes every time.
func Workbook(run Run) ([]byte, error) {
	if run.Rollup == nil || run.Rollup.RelationType != project.RelationMemberOf {
		return nil, fmt.Errorf("the workbook of run %s needs the member_of rollup", run.ID)
	}
	rows, currency, err := workbookRows(run)
	if err != nil {
		return nil, err
	}
	sheets, err := workbookSheets(run, rows)
	if err != nil {
		return nil, err
	}

	body, err := renderWorkbook(run, rows, sheets, currency)
	if err != nil {
		return nil, fmt.Errorf("rendering %s of run %s: %w", WorkbookFileName, run.ID, err)
	}
	return body, nil
}

// workbookRows derives one row per statement, in the order the run holds them,
// and the one currency they are in, which is empty for a run that billed
// nobody.
func workbookRows(run Run) ([]workbookRow, string, error) {
	rows := make([]workbookRow, 0, len(run.Statements))
	currency := ""
	for i, statement := range run.Statements {
		row, err := workbookRowOf(run, statement)
		if err != nil {
			return nil, "", err
		}
		// A sum over two currencies is not a total anybody reads, and the Summary
		// sheet sums every statement of the run.
		if i == 0 {
			currency = statement.Currency
		} else if statement.Currency != currency {
			return nil, "", fmt.Errorf("run %s holds statements in %s and in %s, and a workbook sums one currency",
				run.ID, currency, statement.Currency)
		}
		rows = append(rows, row)
	}
	return rows, currency, nil
}

// workbookRowOf derives the row of one statement. The amount of a resource type
// is the sum of the line items of that type, on the document and on every
// related cost: an attributed project has no statement of its own, so its costs
// are in the columns of the statement that bills them. The base is the
// document's base cost, or a credit note's base delta, where it carries one,
// and the total otherwise, which is what a document no adjustment reached
// carries; the adjustments are the total minus the base. A kickback is owed to
// a partner beside the total rather than as part of it, so it is in neither.
//
// The workbook of a correction run holds the deltas of its credit notes in the
// layout a regular run's statements take (author's decision of 2026-12-19,
// named here per guardrail 10 of roadmap/00-conventions.md): the amounts are
// the credit note's, negative for a credit.
func workbookRowOf(run Run, statement statements.Statement) (workbookRow, error) {
	cloud, projectID, err := statements.ParseKey(statement.Key)
	if err != nil {
		return workbookRow{}, fmt.Errorf("the statement %s of run %s: %w", statement.Key, run.ID, err)
	}
	document, err := decodeDocument(run.ID, run.Kind, statement)
	if err != nil {
		return workbookRow{}, err
	}

	row := workbookRow{
		key:     statement.Key,
		cloud:   cloud,
		project: projectID,
		totals: totals{
			amounts: map[string]decimal.Decimal{},
			base:    statement.Total,
			total:   statement.Total,
		},
	}
	add := func(platform, resourceType string, amount money.Amount) {
		key := platform + "." + resourceType
		row.amounts[key] = row.amounts[key].Add(amount.Decimal)
	}
	switch document := document.(type) {
	case *statements.Document:
		for _, item := range document.LineItems {
			add(item.Platform, item.ResourceType, item.Total)
		}
		for _, cost := range document.RelatedCosts {
			for _, item := range cost.LineItems {
				add(item.Platform, item.ResourceType, item.Total)
			}
		}
		if document.BaseCost != nil {
			row.base = document.BaseCost.Decimal
		}
	case *corrections.CreditNote:
		for _, item := range document.LineItems {
			add(item.Platform, item.ResourceType, item.Total)
		}
		for _, cost := range document.RelatedCosts {
			for _, item := range cost.LineItems {
				add(item.Platform, item.ResourceType, item.Total)
			}
		}
		if document.BaseDelta != nil {
			row.base = document.BaseDelta.Decimal
		}
	}

	// The columns of a row add up to its base, which is what a reader of the
	// sheet checks a row by: a document whose line items say otherwise is one
	// the workbook cannot lay out without a column that does not add up.
	items := decimal.Zero
	for _, amount := range row.amounts {
		items = items.Add(amount)
	}
	if !items.Equal(row.base) {
		return workbookRow{}, fmt.Errorf("the line items of statement %s of run %s add up to %s, and its base is %s",
			statement.Key, run.ID, items.StringFixed(money.AmountPlaces), row.base.StringFixed(money.AmountPlaces))
	}
	row.adjustments = statement.Total.Sub(row.base)
	return row, nil
}

// workbookSheets lays the rows out on the sheets that list statements: one per
// group, in the order the rollup holds them, with its members in the order the
// group holds them, and the No meta-project sheet last.
//
// A statement that is a member of no meta-project is listed on a sheet of its
// own, No meta-project, which is written for every run, and a statement that is
// a member of several is listed on each of their sheets with its full amounts,
// the way BuildRollup sums it (author's decisions of 2026-12-19, named here per
// guardrail 10 of roadmap/00-conventions.md).
func workbookSheets(run Run, rows []workbookRow) ([]workbookSheet, error) {
	byKey := make(map[string]workbookRow, len(rows))
	for _, row := range rows {
		byKey[row.key] = row
	}

	names := sheetNames(run.Rollup.Groups)
	sheets := make([]workbookSheet, 0, len(run.Rollup.Groups)+1)
	grouped := make(map[string]bool, len(rows))
	for i, group := range run.Rollup.Groups {
		sheet := workbookSheet{name: names[i], cloud: group.Cloud, projectID: group.ProjectID}
		for _, member := range group.Members {
			row, held := byKey[member.StatementKey]
			if !held {
				return nil, fmt.Errorf("the rollup of %s names the member %s, which run %s holds no statement for",
					group.Key, member.StatementKey, run.ID)
			}
			sheet.rows = append(sheet.rows, row)
			grouped[member.StatementKey] = true
		}
		sheets = append(sheets, sheet)
	}

	ungrouped := workbookSheet{name: ungroupedSheet}
	for _, row := range rows {
		if !grouped[row.key] {
			ungrouped.rows = append(ungrouped.rows, row)
		}
	}
	return append(sheets, ungrouped), nil
}

// sheetNames names one sheet per group after its ProjectID, in the order of the
// groups. Excel refuses a sheet name that holds one of :\/?*[], that starts or
// ends with an apostrophe, or that is longer than 31 UTF-16 code units, and it
// holds two names that differ in case alone to be one sheet. So the refused
// characters become an underscore, the name is cut to 31 units without
// splitting a surrogate pair, a leading or a trailing apostrophe becomes an
// underscore (after the cut, which can expose one), and an empty name is an
// underscore. A name that is taken, lower-cased, gets " (2)", " (3)" and so on
// in place of its tail. Summary, No meta-project and History, which Excel
// reserves, are taken from the start. The Sheet column of the Summary sheet,
// beside the meta-project, is what resolves a shortened or a numbered name.
func sheetNames(groups []RollupGroup) []string {
	taken := map[string]bool{
		strings.ToLower(summarySheet):   true,
		strings.ToLower(ungroupedSheet): true,
		"history":                       true,
	}
	names := make([]string, 0, len(groups))
	for _, group := range groups {
		stem := unquoted(cutUnits(sheetNameReplacer.Replace(group.ProjectID), excelize.MaxSheetNameLength))
		if stem == "" {
			stem = "_"
		}
		name := stem
		for n := 2; taken[strings.ToLower(name)]; n++ {
			suffix := fmt.Sprintf(" (%d)", n)
			name = cutUnits(stem, excelize.MaxSheetNameLength-len(suffix)) + suffix
		}
		taken[strings.ToLower(name)] = true
		names = append(names, name)
	}
	return names
}

// cutUnits cuts name to at most limit UTF-16 code units, which is how Excel
// counts the length of a sheet name, without splitting a surrogate pair.
func cutUnits(name string, limit int) string {
	units := 0
	for i, r := range name {
		units += utf16.RuneLen(r)
		if units > limit {
			return name[:i]
		}
	}
	return name
}

// unquoted replaces a leading and a trailing apostrophe with an underscore.
func unquoted(name string) string {
	if strings.HasPrefix(name, "'") {
		name = "_" + name[1:]
	}
	if strings.HasSuffix(name, "'") {
		name = name[:len(name)-1] + "_"
	}
	return name
}

// amountHeaders are the three amount columns of every sheet. A correction's
// workbook says on every sheet that it holds deltas, and its Kind and Corrects
// run rows name the run it corrects (author's decision of 2026-12-19, named
// here per guardrail 10 of roadmap/00-conventions.md).
func amountHeaders(kind string) []string {
	if kind == runs.KindCorrection {
		return []string{"Base delta", "Adjustment delta", "Total delta"}
	}
	return []string{"Base cost", "Adjustments", "Total"}
}

// renderWorkbook writes the sheets. Every value is written in a fixed order,
// and the document properties carry the run's start rather than the time of
// the export, so one run renders the same bytes every time.
func renderWorkbook(run Run, rows []workbookRow, sheets []workbookSheet, currency string) ([]byte, error) {
	f := excelize.NewFile()
	// A file built in memory holds no temporary file, so there is nothing a
	// failed close would leave behind.
	defer func() { _ = f.Close() }()

	w := &workbookWriter{file: f}
	started := run.StartedAt.UTC().Format(time.RFC3339)
	w.do(func() error { return f.SetSheetName("Sheet1", summarySheet) })
	w.do(func() error {
		return f.SetDocProps(&excelize.DocProperties{Creator: "tally-engine", Created: started, Modified: started})
	})
	w.bold = w.style(&excelize.Style{Font: &excelize.Font{Bold: true}})
	w.amount = w.style(&excelize.Style{NumFmt: amountFormat})
	w.boldAmount = w.style(&excelize.Style{NumFmt: amountFormat, Font: &excelize.Font{Bold: true}})

	w.summary(run, rows, sheets, currency)
	for _, sheet := range sheets {
		w.do(func() error {
			// NewSheet hands back a sheet whose name equals this one under
			// strings.EqualFold rather than creating a second one, and sheetNames
			// holds the names apart under strings.ToLower: a pair the two disagree
			// on would list two meta-projects on one sheet.
			index, err := f.GetSheetIndex(sheet.name)
			if err != nil {
				return err
			}
			if index != -1 {
				return fmt.Errorf("the sheet name %q folds onto the name of another sheet", sheet.name)
			}
			_, err = f.NewSheet(sheet.name)
			return err
		})
		w.sheet(run, sheet, currency)
	}
	if w.err != nil {
		return nil, w.err
	}

	buffer, err := f.WriteToBuffer()
	if err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// workbookWriter writes cells into one file and keeps the first error a call
// returned: every call after it is skipped, and the caller reads err once.
type workbookWriter struct {
	file                     *excelize.File
	bold, amount, boldAmount int
	err                      error
}

// do runs one call unless an earlier one failed.
func (w *workbookWriter) do(call func() error) {
	if w.err == nil {
		w.err = call()
	}
}

// style registers one cell style and returns its id.
func (w *workbookWriter) style(style *excelize.Style) int {
	var id int
	w.do(func() (err error) {
		id, err = w.file.NewStyle(style)
		return err
	})
	return id
}

// set writes one cell at a column and a row, and gives it a style unless the
// style is 0, the default.
func (w *workbookWriter) set(sheet string, col, row, style int, write func(cell string) error) {
	w.do(func() error {
		cell, err := excelize.CoordinatesToCellName(col, row)
		if err != nil {
			return err
		}
		if err := write(cell); err != nil {
			return err
		}
		if style == 0 {
			return nil
		}
		return w.file.SetCellStyle(sheet, cell, cell, style)
	})
}

// text writes a string cell, which a spreadsheet never evaluates as a formula,
// so an identifier that starts with = needs no apostrophe in front. An empty
// value writes no cell, which is what a reader reads as an empty one.
func (w *workbookWriter) text(sheet string, col, row int, value string, bold bool) {
	if value == "" {
		return
	}
	style := 0
	if bold {
		style = w.bold
	}
	w.set(sheet, col, row, style, func(cell string) error { return w.file.SetCellStr(sheet, cell, value) })
}

// amountCell writes an amount as a number cell holding the two-place decimal
// literal, never as a float: section 6 of roadmap/00-conventions.md keeps money
// in decimal form.
func (w *workbookWriter) amountCell(sheet string, col, row int, value decimal.Decimal, bold bool) {
	style := w.amount
	if bold {
		style = w.boldAmount
	}
	w.set(sheet, col, row, style, func(cell string) error {
		return w.file.SetCellDefault(sheet, cell, value.StringFixed(money.AmountPlaces))
	})
}

// count writes a number of statements.
func (w *workbookWriter) count(sheet string, col, row, n int, bold bool) {
	style := 0
	if bold {
		style = w.bold
	}
	w.set(sheet, col, row, style, func(cell string) error { return w.file.SetCellInt(sheet, cell, int64(n)) })
}

// labels writes the label and value pairs of rows 1 to 7 into columns A and B.
func (w *workbookWriter) labels(sheet string, pairs [][2]string) {
	for i, pair := range pairs {
		w.text(sheet, 1, i+1, pair[0], false)
		w.text(sheet, 2, i+1, pair[1], false)
	}
}

// header writes the bold header row and the widths of the columns under it.
func (w *workbookWriter) header(sheet string, names []string) {
	for i, name := range names {
		w.text(sheet, i+1, headerRow, name, true)
	}
	w.do(func() error { return w.file.SetColWidth(sheet, "A", "C", identifierWidth) })
	w.do(func() error {
		last, err := excelize.ColumnNumberToName(len(names))
		if err != nil {
			return err
		}
		return w.file.SetColWidth(sheet, "D", last, amountWidth)
	})
}

// summary writes the Summary sheet: the run, then one row per sheet that lists
// statements, and the run total. A statement that is a member of several
// meta-projects is in the row of each, and the run total counts every
// statement of the run once (author's decision of 2026-12-19, named here per
// guardrail 10 of roadmap/00-conventions.md), so the rows above it add up to
// more than it where the meta-projects share a member.
func (w *workbookWriter) summary(run Run, rows []workbookRow, sheets []workbookSheet, currency string) {
	w.labels(summarySheet, [][2]string{
		{"Run", run.ID.String()},
		{"Kind", run.Kind},
		{"Corrects run", correctsOf(run)},
		{"Period from", instant(run.PeriodFrom)},
		{"Period to", instant(run.PeriodTo)},
		{"Status", run.Status},
		{"Pricing version", run.PricingVersion},
	})
	w.header(summarySheet, slices.Concat(
		[]string{"Sheet", "Cloud", "Meta-project", "Projects"}, amountHeaders(run.Kind), []string{"Currency"}))

	row := headerRow + 1
	for _, sheet := range sheets {
		w.summaryLine(row, false, sheet.name, sheet.cloud, sheet.projectID, len(sheet.rows), sumOf(sheet.rows), currency)
		row++
	}
	w.summaryLine(row, true, "Run total", "", "", len(rows), sumOf(rows), currency)
	w.text(summarySheet, 1, row+2, summaryNote, false)
}

// summaryLine writes one row of the table of the Summary sheet.
func (w *workbookWriter) summaryLine(row int, bold bool, name, cloud, projectID string, n int, sum totals,
	currency string,
) {
	w.text(summarySheet, 1, row, name, bold)
	w.text(summarySheet, 2, row, cloud, bold)
	w.text(summarySheet, 3, row, projectID, bold)
	w.count(summarySheet, 4, row, n, bold)
	w.amountCell(summarySheet, 5, row, sum.base, bold)
	w.amountCell(summarySheet, 6, row, sum.adjustments, bold)
	w.amountCell(summarySheet, 7, row, sum.total, bold)
	w.text(summarySheet, 8, row, currency, bold)
}

// sheet writes one sheet that lists statements: the meta-project and the run,
// one row per statement with one column per resource type of the sheet's
// statements in ascending order, and the Total row. The No meta-project sheet
// names no meta-project, and without a statement it holds no resource type
// column.
func (w *workbookWriter) sheet(run Run, sheet workbookSheet, currency string) {
	w.labels(sheet.name, [][2]string{
		{"Meta-project", sheet.projectID},
		{"Cloud", sheet.cloud},
		{"Run", run.ID.String()},
		{"Kind", run.Kind},
		{"Corrects run", correctsOf(run)},
		{"Period from", instant(run.PeriodFrom)},
		{"Period to", instant(run.PeriodTo)},
	})
	sum := sumOf(sheet.rows)
	keys := slices.Sorted(maps.Keys(sum.amounts))
	w.header(sheet.name, slices.Concat(
		[]string{"Cloud", "Project"}, keys, amountHeaders(run.Kind), []string{"Currency"}))

	row := headerRow + 1
	for _, statement := range sheet.rows {
		w.sheetLine(sheet.name, row, false, statement.cloud, statement.project, keys, statement.totals, currency)
		row++
	}
	w.sheetLine(sheet.name, row, true, "Total", "", keys, sum, currency)
}

// sheetLine writes one row of a sheet that lists statements. A resource type
// the row has no line item of reads 0.00.
func (w *workbookWriter) sheetLine(sheet string, row int, bold bool, cloud, projectID string, keys []string,
	line totals, currency string,
) {
	w.text(sheet, 1, row, cloud, bold)
	w.text(sheet, 2, row, projectID, bold)
	col := 3
	for _, key := range keys {
		w.amountCell(sheet, col, row, line.amounts[key], bold)
		col++
	}
	w.amountCell(sheet, col, row, line.base, bold)
	w.amountCell(sheet, col+1, row, line.adjustments, bold)
	w.amountCell(sheet, col+2, row, line.total, bold)
	w.text(sheet, col+3, row, currency, bold)
}
