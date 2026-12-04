package openstack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// projectRefreshPath is the Reporting API route a project notification is
// passed on to.
const projectRefreshPath = "/api/v1/project-refreshes"

// projectRefreshTimeout bounds one call of that route. The consumer waits for
// the call before it acknowledges the notification, so a Reporting API that does
// not answer holds the consumer for this long per project notification and no
// longer.
const projectRefreshTimeout = 10 * time.Second

// The outcomes tally_collector_project_refreshes_total counts.
const (
	// refreshOutcomeRefreshed is a refresh the Reporting API carried out.
	refreshOutcomeRefreshed = "refreshed"
	// refreshOutcomeRefused is a refresh the Reporting API answered with a 4xx,
	// which a second attempt would be answered with again.
	refreshOutcomeRefused = "refused"
	// refreshOutcomeFailed is a refresh that never got an answer, or got one of
	// any other status.
	refreshOutcomeFailed = "failed"
)

// projectRefreshTypes are the keystone notifications a refresh is asked for.
// A deleted project is not one of them: nothing in the registry follows a
// deletion.
var projectRefreshTypes = map[string]bool{
	"identity.project.created": true,
	"identity.project.updated": true,
}

// projectRefresher passes keystone's project notifications on to the Reporting
// API, which reads the project from keystone itself. The notification names the
// project and nothing else is taken from it.
//
// It is best effort: a call that fails is counted and logged, and the
// notification is acknowledged all the same. Nothing is buffered, because the
// next sync of a cloud whose entry sets register_projects registers whatever a
// lost call missed.
type projectRefresher struct {
	endpoint string
	cloud    string
	token    string
	client   *http.Client
	metrics  *Metrics
	logger   *slog.Logger
}

// newProjectRefresher builds the refresher cfg asks for, or nil when
// TALLY_OSC_REFRESH_PROJECTS is off. m may be nil, which records nothing.
func newProjectRefresher(cfg Config, m *Metrics, logger *slog.Logger) *projectRefresher {
	if !cfg.RefreshProjects {
		return nil
	}
	return &projectRefresher{
		endpoint: cfg.ReportingURL + projectRefreshPath,
		cloud:    cfg.Cloud,
		token:    cfg.Token,
		client:   &http.Client{Timeout: projectRefreshTimeout},
		metrics:  m,
		logger:   logger,
	}
}

// refresh asks the Reporting API to refresh one project of the collector's
// cloud, and counts and logs how that went. It returns once the call is
// answered or has failed.
func (r *projectRefresher) refresh(ctx context.Context, externalID string) {
	status, answer, err := r.post(ctx, externalID)
	switch {
	case err != nil:
		r.metrics.ProjectRefreshed(refreshOutcomeFailed)
		r.logger.Warn("a project refresh failed, the next sync registers the project",
			"external_id", externalID, "error", err)
	case status == http.StatusOK:
		r.metrics.ProjectRefreshed(refreshOutcomeRefreshed)
	case status >= 400 && status < 500:
		r.metrics.ProjectRefreshed(refreshOutcomeRefused)
		r.logger.Warn("the Reporting API refused a project refresh",
			"external_id", externalID, "status", status, "answer", answer)
	default:
		r.metrics.ProjectRefreshed(refreshOutcomeFailed)
		r.logger.Warn("a project refresh failed, the next sync registers the project",
			"external_id", externalID,
			"error", fmt.Errorf("the Reporting API answered %d: %s", status, answer))
	}
}

// post sends one refresh request and returns the status of the answer and the
// first errorBodyMax bytes of its body.
func (r *projectRefresher) post(ctx context.Context, externalID string) (int, string, error) {
	body, err := json.Marshal(map[string]string{"cloud": r.cloud, "external_id": externalID})
	if err != nil {
		return 0, "", fmt.Errorf("encoding the refresh of %s: %w", externalID, err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "", fmt.Errorf("building the refresh request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+r.token)
	request.Header.Set("Content-Type", "application/json")

	response, err := r.client.Do(request)
	if err != nil {
		return 0, "", fmt.Errorf("posting the refresh of %s: %w", externalID, err)
	}
	// Reading the rest of the answer before closing it is what lets the
	// connection be used again.
	defer func() {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}()

	answer, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyMax))
	return response.StatusCode, string(answer), nil
}
