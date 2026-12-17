package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/corrections"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// The details the rated cost operations answer with. Each is the same sentence
// for every request it answers, so two refusals of one kind are identical byte
// for byte whatever made them.
const (
	// noRatedCostDetail answers every rated cost operation of a deployment that
	// sets no TALLY_REPORTING_ENGINE_DB_URL.
	noRatedCostDetail = "this deployment serves no rated cost"
	// unknownRunDetail answers an id no completed or finalized run carries, a
	// superseded, a failed and a running run included.
	unknownRunDetail = "no completed or finalized run carries this id"
	// unknownDocumentDetail answers a cloud and project id the run billed
	// nothing under.
	unknownDocumentDetail = "the run billed no project under this cloud and project id"
	// ratedCostDetail answers every failure of the engine database a caller can
	// do nothing about, an unreachable database and a missing grant included.
	ratedCostDetail = "the rated cost could not be read"
)

// The number of parts the sort key of each paged rated cost list has, in the
// order its ORDER BY names them.
const (
	// projectCostCursorKeys is the statement key.
	projectCostCursorKeys = 1
	// ratedRecordCursorKeys are the cloud, the platform, the resource type, the
	// resource id, the start of the usage period and the dimension.
	ratedRecordCursorKeys = 6
	// deltaCursorKeys are the cloud, the platform, the resource type, the
	// resource id, the project, the dimension and the application. The project is
	// carried as its statement key, because a delta of a resource no registered
	// project owned carries an empty project id, which a cursor key cannot be.
	// The application is never empty.
	deltaCursorKeys = 7
)

// servesRatedCost reports whether this deployment reads rated cost at all, and
// answers the request 404 when it does not, the way a disabled scrape route
// answers.
func (s *server) servesRatedCost(w http.ResponseWriter) bool {
	if s.costs == nil {
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", noRatedCostDetail)
		return false
	}
	return true
}

// writeCostError answers a failed read of the engine database. The two misses
// the store names are the 404s the contract promises; anything else is logged
// against the request under message and answered 500.
func writeCostError(ctx context.Context, w http.ResponseWriter, message string, err error) {
	switch {
	case errors.Is(err, costs.ErrRunNotFound):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", unknownRunDetail)
	case errors.Is(err, costs.ErrDocumentNotFound):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound, "Not found", unknownDocumentDetail)
	default:
		writeInternal(ctx, w, message, err, ratedCostDetail)
	}
}

// writeDocument sends bytes the engine rendered as they are. Decoding them into
// the generated types and encoding them again would reorder their members and
// respell their amounts, and the promise of these operations is the bytes
// tally-engine export writes.
func writeDocument(w http.ResponseWriter, document []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(document)
}

// ListBillingPeriods answers every billing period, newest first. A deployment
// holds twelve a year, so the list is not paged and its cursor is always null.
func (s *server) ListBillingPeriods(w http.ResponseWriter, r *http.Request) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	periods, err := s.costs.Periods(ctx)
	if err != nil {
		writeCostError(ctx, w, "listing the billing periods", err)
		return
	}

	items := make([]BillingPeriod, len(periods))
	for i, period := range periods {
		items[i] = BillingPeriod{
			PeriodFrom:     period.From,
			PeriodTo:       period.To,
			Status:         BillingPeriodStatus(period.Status),
			FinalizedRunId: period.FinalizedRunID,
			FinalizedAt:    period.FinalizedAt,
		}
	}
	writeJSON(w, BillingPeriodList{Items: items})
}

// ListRuns answers the completed and finalized runs, of one period when the
// request names its start. A period holds one regular run and its corrections,
// so the list is not paged and its cursor is always null.
func (s *server) ListRuns(w http.ResponseWriter, r *http.Request, params ListRunsParams) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	runs, err := s.costs.Runs(ctx, params.PeriodFrom)
	if err != nil {
		writeCostError(ctx, w, "listing the runs", err)
		return
	}

	items := make([]Run, len(runs))
	for i, run := range runs {
		items[i] = runOf(run)
	}
	writeJSON(w, RunList{Items: items})
}

// GetRun answers one completed or finalized run.
func (s *server) GetRun(w http.ResponseWriter, r *http.Request, runID RunID) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	run, err := s.costs.Run(ctx, runID)
	if err != nil {
		writeCostError(ctx, w, "reading a run", err)
		return
	}
	writeJSON(w, runOf(run))
}

// ListRunCosts answers one page of what a run billed each project, ordered by
// statement key. The page is read one item longer than it is served, which is
// what trimPage turns into the cursor decision.
func (s *server) ListRunCosts(w http.ResponseWriter, r *http.Request, runID RunID, params ListRunCostsParams) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	var after *string
	if params.Cursor != nil {
		keys, err := decodeCursor(*params.Cursor, projectCostCursorKeys)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &keys[0]
	}

	limit := pageLimit(params.Limit)
	page, err := s.costs.ProjectCosts(ctx, runID, after, int32(limit)+1)
	if err != nil {
		writeCostError(ctx, w, "listing the costs of a run", err)
		return
	}

	page, more := trimPage(page, limit)
	items := make([]ProjectCost, len(page))
	for i, cost := range page {
		resourceTypes := make([]ResourceTypeCost, len(cost.ResourceTypes))
		for j, resourceType := range cost.ResourceTypes {
			resourceTypes[j] = ResourceTypeCost{
				Platform:     resourceType.Platform,
				ResourceType: resourceType.ResourceType,
				Amount:       money.NewAmount(resourceType.Amount),
			}
		}
		applications := make([]ApplicationCost, len(cost.Applications))
		for j, application := range cost.Applications {
			applications[j] = ApplicationCost{
				Application: application.Application,
				Amount:      money.NewAmount(application.Amount),
			}
		}
		items[i] = ProjectCost{
			Cloud:         cost.Cloud,
			ProjectId:     cost.ProjectID,
			Currency:      cost.Currency,
			Base:          money.NewAmount(cost.Base),
			Total:         money.NewAmount(cost.Total),
			ResourceTypes: resourceTypes,
			Applications:  applications,
		}
	}

	list := ProjectCostList{Items: items}
	if more {
		cursor := encodeCursor([]string{page[len(page)-1].Key})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// GetRunDocument answers the statement or the credit note a run stored for one
// project, as the bytes tally-engine export writes for it. The router hands the
// project id over unescaped, so one that holds a slash arrives here whole when
// the client sent the slash percent-encoded.
func (s *server) GetRunDocument(w http.ResponseWriter, r *http.Request, runID RunID, cloud, projectID string) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	document, err := s.costs.Document(ctx, runID, cloud, projectID)
	if err != nil {
		writeCostError(ctx, w, "reading a document of a run", err)
		return
	}
	writeDocument(w, document)
}

// GetRunKickbacks answers what a run owes each partner, as the bytes of the
// kickbacks.json tally-engine export writes for it.
func (s *server) GetRunKickbacks(w http.ResponseWriter, r *http.Request, runID RunID) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	settlement, err := s.costs.Settlement(ctx, runID)
	if err != nil {
		writeCostError(ctx, w, "reading the settlement of a run", err)
		return
	}
	writeDocument(w, settlement)
}

// ListRunRatedRecords answers one page of a run's rated records, in the order
// and with the values of rated.csv.
func (s *server) ListRunRatedRecords(
	w http.ResponseWriter, r *http.Request, runID RunID, params ListRunRatedRecordsParams,
) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	var after *costs.RatedKey
	if params.Cursor != nil {
		key, err := ratedRecordCursor(*params.Cursor)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &key
	}

	limit := pageLimit(params.Limit)
	records, err := s.costs.RatedRecords(ctx, runID, after, int32(limit)+1)
	if err != nil {
		writeCostError(ctx, w, "listing the rated records of a run", err)
		return
	}

	records, more := trimPage(records, limit)
	items := make([]RatedRecord, len(records))
	for i, record := range records {
		items[i] = RatedRecord{
			Cloud:        record.Resource.Cloud,
			Platform:     record.Resource.Platform,
			ResourceType: record.Resource.ResourceType,
			ResourceId:   record.Resource.ResourceID,
			ProjectId:    record.ProjectID,
			State:        record.State,
			FromTs:       record.FromTS,
			ToTs:         record.ToTS,
			Dimension:    record.Dimension,
			Quantity:     money.NewQuantity(record.Quantity),
			Amount:       money.NewAmount(record.Amount),
			Currency:     record.Currency,
			Application:  record.Application,
		}
	}

	list := RatedRecordList{Items: items}
	if more {
		// RFC3339Nano carries the microseconds a TIMESTAMPTZ holds, which is
		// what makes the round trip of the start exact.
		last := records[len(records)-1]
		cursor := encodeCursor([]string{
			last.Resource.Cloud,
			last.Resource.Platform,
			last.Resource.ResourceType,
			last.Resource.ResourceID,
			last.FromTS.Format(time.RFC3339Nano),
			last.Dimension,
		})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// ratedRecordCursor reads the position a rated records cursor resumes from. The
// start is parsed here rather than handed to the query, so a cursor whose fifth
// key is not an instant is refused as a cursor instead of failing in the
// database.
func ratedRecordCursor(cursor string) (costs.RatedKey, error) {
	keys, err := decodeCursor(cursor, ratedRecordCursorKeys)
	if err != nil {
		return costs.RatedKey{}, err
	}
	from, err := time.Parse(time.RFC3339Nano, keys[4])
	if err != nil {
		return costs.RatedKey{}, fmt.Errorf("the start of the cursor is not RFC 3339: %w", err)
	}
	return costs.RatedKey{
		Cloud:        keys[0],
		Platform:     keys[1],
		ResourceType: keys[2],
		ResourceID:   keys[3],
		FromTS:       from,
		Dimension:    keys[5],
	}, nil
}

// ListRunDeltas answers one page of a correction run's deltas, in the order and
// with the values of deltas.csv. A regular run holds none.
func (s *server) ListRunDeltas(w http.ResponseWriter, r *http.Request, runID RunID, params ListRunDeltasParams) {
	if !s.servesRatedCost(w) {
		return
	}
	ctx := r.Context()

	var after *corrections.Key
	if params.Cursor != nil {
		key, err := deltaCursor(*params.Cursor)
		if err != nil {
			refuseCursor(ctx, w, err)
			return
		}
		after = &key
	}

	limit := pageLimit(params.Limit)
	deltas, err := s.costs.Deltas(ctx, runID, after, int32(limit)+1)
	if err != nil {
		writeCostError(ctx, w, "listing the deltas of a run", err)
		return
	}

	deltas, more := trimPage(deltas, limit)
	items := make([]CostDelta, len(deltas))
	for i, delta := range deltas {
		items[i] = CostDelta{
			Cloud:        delta.Cloud,
			Platform:     delta.Platform,
			ResourceType: delta.ResourceType,
			ResourceId:   delta.ResourceID,
			ProjectId:    delta.ProjectID,
			Dimension:    delta.Dimension,
			OldAmount:    money.NewAmount(delta.Old),
			NewAmount:    money.NewAmount(delta.New),
			Delta:        money.NewAmount(delta.Delta.Delta),
			Currency:     delta.Currency,
			Application:  delta.Application,
		}
	}

	list := CostDeltaList{Items: items}
	if more {
		last := deltas[len(deltas)-1]
		cursor := encodeCursor([]string{
			last.Cloud,
			last.Platform,
			last.ResourceType,
			last.ResourceID,
			statements.Key(last.Cloud, last.ProjectID),
			last.Dimension,
			last.Application,
		})
		list.NextCursor = &cursor
	}
	writeJSON(w, list)
}

// deltaCursor reads the position a deltas cursor resumes from. The project is
// read back out of the statement key it travels as, and a key whose cloud is
// not the cursor's own is refused, because no page this API served ends on
// such a pair.
func deltaCursor(cursor string) (corrections.Key, error) {
	keys, err := decodeCursor(cursor, deltaCursorKeys)
	if err != nil {
		return corrections.Key{}, err
	}
	cloud, projectID, err := statements.ParseKey(keys[4])
	if err != nil {
		return corrections.Key{}, fmt.Errorf("the project of the cursor: %w", err)
	}
	if cloud != keys[0] {
		return corrections.Key{}, fmt.Errorf("the project of the cursor is under %q, not under %q", cloud, keys[0])
	}
	return corrections.Key{
		Cloud:        keys[0],
		Platform:     keys[1],
		ResourceType: keys[2],
		ResourceID:   keys[3],
		ProjectID:    projectID,
		Dimension:    keys[5],
		Application:  keys[6],
	}, nil
}

// runOf renders one run as the contract states it, every instant in UTC.
func runOf(run costs.Run) Run {
	return Run{
		Id:             run.ID,
		Kind:           RunKind(run.Kind),
		CorrectsRunId:  run.CorrectsRunID,
		PeriodFrom:     run.PeriodFrom,
		PeriodTo:       run.PeriodTo,
		Status:         RunStatus(run.Status),
		PricingVersion: run.PricingVersion,
		Clouds:         run.Clouds,
		StartedAt:      run.StartedAt,
		CompletedAt:    run.CompletedAt,
		Stats:          run.Stats,
	}
}
