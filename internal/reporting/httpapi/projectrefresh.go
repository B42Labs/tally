package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
)

// projectRefreshBudget is how long one project refresh may take. It covers one
// sign-in to the platform's identity service, one read of the project and the
// few queries that store it, so a platform that stops answering ends the request
// instead of holding the collector's call open.
const projectRefreshBudget = 15 * time.Second

// refreshProjectDetail is what a refresh that failed on this side answers. The
// reason carries platform detail, so it is logged and never answered.
const refreshProjectDetail = "the project refresh failed"

// RefreshProject reads one project of a cloud from its platform and registers
// it, or brings its registry row in line, which is what a collector asks for
// when the platform announces a project it created or changed.
//
// The request names the project and nothing else about it: the name and the
// facts are read from the platform, and the platform the row carries comes from
// the clouds file. That is why an ingest credential is compared by its cloud
// alone, and why a credential may ask for its own cloud and no other.
func (s *server) RefreshProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var body ProjectRefreshRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeInternal(ctx, w, "decoding a project refresh the contract accepted", err, refreshProjectDetail)
		return
	}

	scope, actor := ingestCredential(ctx)
	if scope != nil && scope.Cloud != body.Cloud {
		problem.Write(w, http.StatusForbidden, problem.TypeForbidden,
			"Forbidden", "this credential reports for another cloud")
		return
	}

	refreshCtx, cancel := context.WithTimeout(ctx, projectRefreshBudget)
	defer cancel()

	outcome, stored, err := s.syncer.RefreshProject(refreshCtx, body.Cloud, body.ExternalId, actor)
	switch {
	case errors.Is(err, reconciliation.ErrUnknownCloud):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound,
			"Not found", "the configuration names no such cloud")
		return
	case errors.Is(err, reconciliation.ErrNotRegistering):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound,
			"Not found", "the configuration does not register the projects of this cloud")
		return
	case errors.Is(err, reconciliation.ErrProjectNotFound):
		problem.Write(w, http.StatusNotFound, problem.TypeNotFound,
			"Not found", "the cloud holds no such project")
		return
	case err != nil:
		Logger(ctx).Error("refreshing a project", "error", err, "cloud", body.Cloud,
			"external_id", body.ExternalId)
		problem.Write(w, http.StatusInternalServerError, problem.TypeInternal,
			"Internal error", refreshProjectDetail)
		return
	}

	item, err := projectOf(stored)
	if err != nil {
		writeInternal(ctx, w, "rendering a project", err, refreshProjectDetail)
		return
	}
	writeJSON(w, ProjectRefreshResult{Outcome: ProjectRefreshResultOutcome(outcome), Project: item})
}
