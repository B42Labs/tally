// Package costs is the Reporting API's read-only seam over the engine
// database: the billing periods, the runs and the rated cost of one run, the
// cost snapshots of the running month the cost gauges read, what the current
// state run of a resource was rated, which the unattached-volume report reads,
// what a resource was rated within a window, which the instance usage report
// reads, the egress the run of each billing period billed, which the network
// usage report reads, and the pricing model that rates a billing period, which
// the rates and the price estimate read. Roadmap decision D1 has the engine
// read the reporting database directly, and this is the mirror of it:
// tally-reporting opens the engine database rather than holding a copy of what
// the engine billed. Nothing in this package writes: queries.sql holds SELECTs
// alone, the pricing model is read through pricing.ForPeriod over the engine's
// own SELECT, and the connection is meant to be tally_reporting, a member of
// tally_reporting_reader, which engine migrations 4, 6, 7, 8 and 9 grant
// SELECT on twelve tables and nothing else, so the database refuses a write as
// well.
//
// Every amount comes from the engine's own code. A document is the bytes
// export.RenderStatement renders, a settlement the bytes export.KickbacksJSON
// renders, the quantity of a rated record is export.Quantity's, and a stored
// amount is read by export.Amount, so an answer and the export of the same run
// hold the same numbers.
//
// Only a completed or a finalized run is read, the rule of export.Exportable: a
// superseded, failed or running run is ErrRunNotFound, the answer an unknown id
// gets. A read that names a run reads the run row and its rows in one REPEATABLE
// READ, read-only transaction, so what comes back belongs to the run at one
// instant.
package costs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/application"
	"github.com/b42labs/tally/internal/engine/corrections"
	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/runs"
	"github.com/b42labs/tally/internal/engine/source"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/costs/sqlcgen"
)

// statementTimeout is how long the engine database runs one statement of this
// pool before it ends it. A page of rated records sorts the rows of its run
// again, and the bound is what keeps one request from holding a connection and
// a snapshot of the engine database for longer than a client waits.
const statementTimeout = "30000" // milliseconds

// ErrRunNotFound is what a read that names a run returns when no completed or
// finalized run carries the id.
var ErrRunNotFound = errors.New("no completed or finalized run carries this id")

// ErrDocumentNotFound is what Document returns for a cloud and project id the
// run billed nothing under.
var ErrDocumentNotFound = errors.New("the run billed no project under this cloud and project id")

// Store owns the connection pool the Reporting API reads the engine database
// through.
type Store struct {
	pool *pgxpool.Pool
	q    *sqlcgen.Queries

	// toDate is the view the last successful ToDate read, nil where there is
	// none; toDateMu guards it.
	toDateMu sync.Mutex
	toDate   *ToDate
}

// New parses dbURL and prepares a pool of at most maxConns connections for it.
// Connections are established lazily, so an engine database that is down does
// not keep the Reporting API from starting: it fails the requests that read
// rated cost.
func New(ctx context.Context, dbURL string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, fmt.Errorf("parsing the engine database url: %w", err)
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = statementTimeout

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("opening the engine database pool: %w", err)
	}
	return &Store{pool: pool, q: sqlcgen.New(pool)}, nil
}

// Close releases every connection the pool holds and waits for in-flight ones
// to be returned.
func (s *Store) Close() {
	s.pool.Close()
}

// Period is one billing month. FinalizedRunID and FinalizedAt are nil for a
// period that is not finalized, which is the pairing the schema admits.
type Period struct {
	From, To       time.Time
	Status         string
	FinalizedRunID *uuid.UUID
	FinalizedAt    *time.Time
}

// Run is one completed or finalized run. CorrectsRunID is nil for a regular
// run, PricingVersion for a run of a period no model priced, and CompletedAt for
// a run no end was written for.
type Run struct {
	ID             uuid.UUID
	Kind           string
	CorrectsRunID  *uuid.UUID
	PeriodFrom     time.Time
	PeriodTo       time.Time
	Status         string
	PricingVersion *string
	// Clouds is what the run was restricted to, empty for a run over every
	// cloud. It is never nil.
	Clouds      []string
	StartedAt   time.Time
	CompletedAt *time.Time
	// Stats is the run's stats object as it is stored.
	Stats json.RawMessage
}

// ProjectCost is what a run billed one project: the total its statement
// carries and what the line items of that statement add up to, per resource
// type and per application.
type ProjectCost struct {
	// Key is the statement key, statements.Key(Cloud, ProjectID).
	Key              string
	Cloud, ProjectID string
	Currency         string
	// Base is the sum of every line item of the document, the related costs
	// included: what the statement shows before adjustments.
	Base decimal.Decimal
	// Total is the total the run stored with the statement.
	Total decimal.Decimal
	// ResourceTypes holds one entry per platform and resource type the line
	// items name, ordered by both. Their amounts add up to Base.
	ResourceTypes []ResourceTypeCost
	// Applications holds one entry per application the line items are billed
	// under, ordered by name. Their amounts add up to Base as well.
	Applications []ApplicationCost
}

// ResourceTypeCost is what the line items of one platform and resource type
// add up to on one statement.
type ResourceTypeCost struct {
	Platform, ResourceType string
	Amount                 decimal.Decimal
}

// ApplicationCost is what the line items of one application add up to on one
// statement. The line items of a document stored before they named one count as
// application.Untagged.
type ApplicationCost struct {
	Application string
	Amount      decimal.Decimal
}

// RatedKey is the position a page of rated records resumes after: the six
// columns the records are ordered by.
type RatedKey struct {
	Cloud, Platform, ResourceType, ResourceID string
	FromTS                                    time.Time
	Dimension                                 string
}

// Periods returns every billing period, newest month first.
func (s *Store) Periods(ctx context.Context) ([]Period, error) {
	rows, err := s.q.ListBillingPeriods(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the billing periods: %w", err)
	}

	periods := make([]Period, 0, len(rows))
	for _, row := range rows {
		period := Period{
			From:   row.PeriodFrom.Time.UTC(),
			To:     row.PeriodTo.Time.UTC(),
			Status: row.Status,
		}
		if row.FinalizedRunID.Valid {
			id := uuid.UUID(row.FinalizedRunID.Bytes)
			period.FinalizedRunID = &id
		}
		if row.FinalizedAt.Valid {
			at := row.FinalizedAt.Time.UTC()
			period.FinalizedAt = &at
		}
		periods = append(periods, period)
	}
	return periods, nil
}

// Runs returns the completed and finalized runs, newest period first and the
// latest start first inside a period. A nil periodFrom lists the runs of every
// period, and a period without such a run has none.
func (s *Store) Runs(ctx context.Context, periodFrom *time.Time) ([]Run, error) {
	var from pgtype.Timestamptz
	if periodFrom != nil {
		from = pgtype.Timestamptz{Time: *periodFrom, Valid: true}
	}
	rows, err := s.q.ListExportableRuns(ctx, from)
	if err != nil {
		return nil, fmt.Errorf("listing the runs: %w", err)
	}

	list := make([]Run, 0, len(rows))
	for _, row := range rows {
		list = append(list, runOf(row))
	}
	return list, nil
}

// Run returns one completed or finalized run, and ErrRunNotFound for an id no
// such run carries.
func (s *Store) Run(ctx context.Context, id uuid.UUID) (Run, error) {
	row, err := s.q.GetExportableRun(ctx, pgUUID(id))
	if err != nil {
		return Run{}, runError(id, err)
	}
	return runOf(row), nil
}

// ProjectCosts returns at most limit of the projects a run billed, ordered by
// statement key and starting after the key after names, or at the first when
// after is nil.
//
// Each stored document is decoded into the type the run's kind renders, a
// statement or a credit note, with unknown fields refused the way
// export.RenderStatement refuses them. A document that does not decode and a
// stored total that is not a number are errors naming the statement key.
func (s *Store) ProjectCosts(ctx context.Context, runID uuid.UUID, after *string, limit int32) ([]ProjectCost, error) {
	var costs []ProjectCost
	err := s.inRun(ctx, runID, func(q *sqlcgen.Queries, run sqlcgen.Run) error {
		var afterKey pgtype.Text
		if after != nil {
			afterKey = pgtype.Text{String: *after, Valid: true}
		}
		rows, err := q.ListStatementsPage(ctx, sqlcgen.ListStatementsPageParams{
			RunID:    run.ID,
			AfterKey: afterKey,
			PageSize: limit,
		})
		if err != nil {
			return fmt.Errorf("reading the statements of run %s: %w", runID, err)
		}

		costs = make([]ProjectCost, 0, len(rows))
		for _, row := range rows {
			cost, err := projectCostOf(runID, run.Kind, row)
			if err != nil {
				return err
			}
			costs = append(costs, cost)
		}
		return nil
	})
	return costs, err
}

// Document returns the document a run stored for one cloud and project id, in
// the bytes export.RenderStatement renders: the statement of a regular run or
// the credit note of a correction, byte for byte the file the JSON export
// writes. A pair the run billed nothing under is ErrDocumentNotFound.
func (s *Store) Document(ctx context.Context, runID uuid.UUID, cloud, projectID string) ([]byte, error) {
	key := statements.Key(cloud, projectID)

	var body []byte
	err := s.inRun(ctx, runID, func(q *sqlcgen.Queries, run sqlcgen.Run) error {
		row, err := q.GetStatement(ctx, sqlcgen.GetStatementParams{RunID: run.ID, ProjectID: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: run %s, statement %s", ErrDocumentNotFound, runID, key)
		}
		if err != nil {
			return fmt.Errorf("reading the statement %s of run %s: %w", key, runID, err)
		}
		body, err = export.RenderStatement(runID, run.Kind, statements.Statement{Key: key, Document: row.Document})
		return err
	})
	return body, err
}

// Settlement returns what a run settles for its partners, in the bytes
// export.KickbacksJSON renders from export.LoadKickbacks: byte for byte the
// kickbacks.json the JSON export writes.
func (s *Store) Settlement(ctx context.Context, runID uuid.UUID) ([]byte, error) {
	run, err := export.LoadKickbacks(ctx, s.pool, runID)
	if errors.Is(err, runs.ErrRunNotFound) || errors.Is(err, export.ErrRunNotExportable) {
		return nil, fmt.Errorf("%w: %w", ErrRunNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	return export.KickbacksJSON(run)
}

// RatedRecords returns at most limit of a run's rated records, in the order of
// rated.csv and starting after the position after names, or at the first when
// after is nil. The quantity is export.Quantity's. A stored amount that is not a
// number and a usage object that does not decode are errors naming the record.
func (s *Store) RatedRecords(ctx context.Context, runID uuid.UUID, after *RatedKey, limit int32) (
	[]export.RatedRecord, error,
) {
	var records []export.RatedRecord
	err := s.inRun(ctx, runID, func(q *sqlcgen.Queries, run sqlcgen.Run) error {
		params := sqlcgen.ListRatedRecordsPageParams{RunID: run.ID, PageSize: limit}
		if after != nil {
			params.AfterCloud = text(after.Cloud)
			params.AfterPlatform = text(after.Platform)
			params.AfterResourceType = text(after.ResourceType)
			params.AfterResourceID = text(after.ResourceID)
			params.AfterFromTs = pgtype.Timestamptz{Time: after.FromTS, Valid: true}
			params.AfterDimension = text(after.Dimension)
		}
		rows, err := q.ListRatedRecordsPage(ctx, params)
		if err != nil {
			return fmt.Errorf("reading the rated records of run %s: %w", runID, err)
		}

		records = make([]export.RatedRecord, 0, len(rows))
		for _, row := range rows {
			resource := source.Resource{
				Cloud:        row.Cloud,
				Platform:     row.Platform,
				ResourceType: row.ResourceType,
				ResourceID:   row.ResourceID,
			}
			from, to := row.FromTs.Time.UTC(), row.ToTs.Time.UTC()
			amount, number := export.Amount(row.Amount)
			if !number {
				return fmt.Errorf("the rated amount of %s under %s for %s from %s of run %s is not a number",
					resourceName(resource), row.ProjectID, row.Dimension, from.Format(time.RFC3339Nano), runID)
			}
			quantity, err := export.Quantity(row.Usage, row.Dimension)
			if err != nil {
				return fmt.Errorf("decoding the usage of %s over [%s, %s) of run %s: %w",
					resourceName(resource), from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano), runID, err)
			}
			records = append(records, export.RatedRecord{
				Resource:    resource,
				ProjectID:   row.ProjectID,
				State:       row.State,
				Application: row.Application,
				FromTS:      from,
				ToTS:        to,
				Dimension:   row.Dimension,
				Quantity:    quantity,
				Amount:      amount,
				Currency:    row.Currency,
			})
		}
		return nil
	})
	return records, err
}

// Deltas returns at most limit of a run's correction deltas, in the order of
// deltas.csv and starting after the key after names, or at the first when after
// is nil. A regular run has none. A stored amount that is not a number is an
// error naming the delta.
func (s *Store) Deltas(ctx context.Context, runID uuid.UUID, after *corrections.Key, limit int32) (
	[]export.Delta, error,
) {
	var deltas []export.Delta
	err := s.inRun(ctx, runID, func(q *sqlcgen.Queries, run sqlcgen.Run) error {
		var rows []sqlcgen.CorrectionDelta
		var err error
		if after == nil {
			rows, err = q.ListCorrectionDeltasFirstPage(ctx, sqlcgen.ListCorrectionDeltasFirstPageParams{
				RunID:    run.ID,
				PageSize: limit,
			})
		} else {
			rows, err = q.ListCorrectionDeltasPageAfter(ctx, sqlcgen.ListCorrectionDeltasPageAfterParams{
				RunID:             run.ID,
				AfterCloud:        after.Cloud,
				AfterPlatform:     after.Platform,
				AfterResourceType: after.ResourceType,
				AfterResourceID:   after.ResourceID,
				AfterProjectID:    after.ProjectID,
				AfterDimension:    after.Dimension,
				AfterApplication:  after.Application,
				PageSize:          limit,
			})
		}
		if err != nil {
			return fmt.Errorf("reading the deltas of run %s: %w", runID, err)
		}

		deltas = make([]export.Delta, 0, len(rows))
		for _, row := range rows {
			key := corrections.Key{
				Cloud:        row.Cloud,
				Platform:     row.Platform,
				ResourceType: row.ResourceType,
				ResourceID:   row.ResourceID,
				ProjectID:    row.ProjectID,
				Dimension:    row.Dimension,
				Application:  row.Application,
			}
			old, oldNumber := export.Amount(row.OldAmount)
			current, currentNumber := export.Amount(row.NewAmount)
			difference, differenceNumber := export.Amount(row.Delta)
			if !oldNumber || !currentNumber || !differenceNumber {
				return fmt.Errorf("the delta of %s/%s/%s/%s under %s for %s of run %s is not a number",
					key.Cloud, key.Platform, key.ResourceType, key.ResourceID, key.ProjectID, key.Dimension, runID)
			}
			deltas = append(deltas, export.Delta{
				Delta:    corrections.Delta{Key: key, Old: old, New: current, Delta: difference},
				Currency: row.Currency,
			})
		}
		return nil
	})
	return deltas, err
}

// StatementTotals returns a run with the key, the total and the currency of
// every statement it billed, ordered by key, and without the documents: what
// export.BuildRollup sums. A stored total that is not a number is an error
// naming the statement key.
func (s *Store) StatementTotals(ctx context.Context, runID uuid.UUID) (export.Run, error) {
	var result export.Run
	err := s.inRun(ctx, runID, func(q *sqlcgen.Queries, run sqlcgen.Run) error {
		rows, err := q.ListStatementTotals(ctx, run.ID)
		if err != nil {
			return fmt.Errorf("reading the statement totals of run %s: %w", runID, err)
		}

		result = export.Run{
			ID:         runID,
			Kind:       run.Kind,
			PeriodFrom: run.PeriodFrom.Time.UTC(),
			PeriodTo:   run.PeriodTo.Time.UTC(),
			Status:     run.Status,
			Statements: make([]statements.Statement, 0, len(rows)),
		}
		for _, row := range rows {
			total, number := export.Amount(row.Total)
			if !number {
				return fmt.Errorf("the total of statement %s of run %s is not a number", row.ProjectID, runID)
			}
			result.Statements = append(result.Statements, statements.Statement{
				Key:      row.ProjectID,
				Total:    total,
				Currency: row.Currency,
			})
		}
		return nil
	})
	return result, err
}

// inRun reads the completed or finalized run runID and hands it to read inside
// one REPEATABLE READ, read-only transaction, so the run row and the rows read
// after it belong to one instant. An id no such run carries is ErrRunNotFound.
func (s *Store) inRun(ctx context.Context, runID uuid.UUID, read func(*sqlcgen.Queries, sqlcgen.Run) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("reading the run %s: %w", runID, err)
	}
	// The rollback that ends the snapshot, on a context no cancellation
	// reaches, the way export.Load ends its own. A failed rollback of a
	// read-only transaction changes nothing, so its error is dropped.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	q := s.q.WithTx(tx)
	run, err := q.GetExportableRun(ctx, pgUUID(runID))
	if err != nil {
		return runError(runID, err)
	}
	return read(q, run)
}

// projectCostOf sums one stored statement per platform and resource type, and
// per application.
func projectCostOf(runID uuid.UUID, kind string, row sqlcgen.ListStatementsPageRow) (ProjectCost, error) {
	total, number := export.Amount(row.Total)
	if !number {
		return ProjectCost{}, fmt.Errorf("the total of statement %s of run %s is not a number", row.ProjectID, runID)
	}
	cloud, projectID, err := statements.ParseKey(row.ProjectID)
	if err != nil {
		return ProjectCost{}, fmt.Errorf("reading the statement %s of run %s: %w", row.ProjectID, runID, err)
	}
	items, err := lineItemsOf(kind, row.Document)
	if err != nil {
		return ProjectCost{}, fmt.Errorf("decoding the stored document of statement %s of run %s: %w",
			row.ProjectID, runID, err)
	}

	type resourceType struct{ platform, resourceType string }
	sums := make(map[resourceType]decimal.Decimal)
	applications := make(map[string]decimal.Decimal)
	base := decimal.Zero
	for _, item := range items {
		key := resourceType{item.platform, item.resourceType}
		sums[key] = sums[key].Add(item.total)
		name := application.Name(item.application)
		applications[name] = applications[name].Add(item.total)
		base = base.Add(item.total)
	}

	cost := ProjectCost{
		Key:           row.ProjectID,
		Cloud:         cloud,
		ProjectID:     projectID,
		Currency:      row.Currency,
		Base:          base,
		Total:         total,
		ResourceTypes: make([]ResourceTypeCost, 0, len(sums)),
		Applications:  make([]ApplicationCost, 0, len(applications)),
	}
	for key, amount := range sums {
		cost.ResourceTypes = append(cost.ResourceTypes, ResourceTypeCost{
			Platform: key.platform, ResourceType: key.resourceType, Amount: amount,
		})
	}
	slices.SortFunc(cost.ResourceTypes, func(a, b ResourceTypeCost) int {
		return cmp.Or(cmp.Compare(a.Platform, b.Platform), cmp.Compare(a.ResourceType, b.ResourceType))
	})
	for _, name := range slices.Sorted(maps.Keys(applications)) {
		cost.Applications = append(cost.Applications, ApplicationCost{Application: name, Amount: applications[name]})
	}
	return cost, nil
}

// lineItem is one line of a stored document, a statement's or a credit note's,
// as far as the sums per resource type and per application read it.
type lineItem struct {
	platform, resourceType, application string
	total                               decimal.Decimal
}

// lineItemsOf decodes a stored document into the type the run's kind renders
// and returns its line items, those of its related costs included. Unknown
// fields are refused, the way export.RenderStatement refuses them.
func lineItemsOf(kind string, document []byte) ([]lineItem, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()

	var items []lineItem
	if kind == runs.KindCorrection {
		var note corrections.CreditNote
		if err := decoder.Decode(&note); err != nil {
			return nil, err
		}
		add := func(lines []corrections.LineItem) {
			for _, line := range lines {
				items = append(items, lineItem{line.Platform, line.ResourceType, line.Application, line.Total.Decimal})
			}
		}
		add(note.LineItems)
		for _, related := range note.RelatedCosts {
			add(related.LineItems)
		}
		return items, nil
	}

	var statement statements.Document
	if err := decoder.Decode(&statement); err != nil {
		return nil, err
	}
	add := func(lines []statements.LineItem) {
		for _, line := range lines {
			items = append(items, lineItem{line.Platform, line.ResourceType, line.Application, line.Total.Decimal})
		}
	}
	add(statement.LineItems)
	for _, related := range statement.RelatedCosts {
		add(related.LineItems)
	}
	return items, nil
}

// runOf converts a run row at the edge of this package.
func runOf(row sqlcgen.Run) Run {
	run := Run{
		ID:         uuid.UUID(row.ID.Bytes),
		Kind:       row.Kind,
		PeriodFrom: row.PeriodFrom.Time.UTC(),
		PeriodTo:   row.PeriodTo.Time.UTC(),
		Status:     row.Status,
		Clouds:     row.Clouds,
		StartedAt:  row.StartedAt.Time.UTC(),
		Stats:      json.RawMessage(row.Stats),
	}
	if row.CorrectsRunID.Valid {
		id := uuid.UUID(row.CorrectsRunID.Bytes)
		run.CorrectsRunID = &id
	}
	if row.PricingVersion.Valid {
		version := row.PricingVersion.String
		run.PricingVersion = &version
	}
	if row.CompletedAt.Valid {
		at := row.CompletedAt.Time.UTC()
		run.CompletedAt = &at
	}
	if run.Clouds == nil {
		run.Clouds = []string{}
	}
	return run
}

// runError maps the error of reading one run row: no row is ErrRunNotFound.
func runError(runID uuid.UUID, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	return fmt.Errorf("reading the run %s: %w", runID, err)
}

// resourceName identifies a resource in an error.
func resourceName(resource source.Resource) string {
	return fmt.Sprintf("%s/%s/%s/%s", resource.Cloud, resource.Platform, resource.ResourceType, resource.ResourceID)
}

// pgUUID wraps an id for a query parameter.
func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

// text wraps a value for a nullable text parameter the caller sets.
func text(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: true}
}
