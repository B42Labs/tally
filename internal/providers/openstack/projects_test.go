package openstack

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// refreshCloud is the cloud the refreshers under test report for.
const refreshCloud = "os-prod-eu1"

// newRefresherTest builds a refresher that posts to reportingURL, with metrics
// and a log of its own.
func newRefresherTest(t *testing.T, reportingURL string) (*projectRefresher, *Metrics, *logCapture) {
	t.Helper()

	m := freshMetrics(t)
	logs := &logCapture{}
	refresher := newProjectRefresher(Config{
		ReportingURL:    reportingURL,
		Cloud:           refreshCloud,
		Token:           testToken,
		RefreshProjects: true,
	}, m, slog.New(logs))
	if refresher == nil {
		t.Fatal("newProjectRefresher() = nil with RefreshProjects on, want a refresher")
	}
	return refresher, m, logs
}

// refreshes is what the counter holds for one outcome.
func refreshes(m *Metrics, outcome string) float64 {
	return testutil.ToFloat64(m.projectRefreshes.WithLabelValues(outcome))
}

func TestNewProjectRefresherIsNilWhileTheSwitchIsOff(t *testing.T) {
	if refresher := newProjectRefresher(Config{ReportingURL: "https://tally.example.com"}, nil, slog.Default()); refresher != nil {
		t.Errorf("newProjectRefresher() = %+v with RefreshProjects off, want nil", refresher)
	}
}

func TestRefreshPostsTheProjectAndCountsARefresh(t *testing.T) {
	type seen struct {
		method, path, authorization, contentType, body string
	}
	requests := make(chan seen, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- seen{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"outcome": "registered", "project": {}}`)
	}))
	t.Cleanup(server.Close)
	refresher, m, logs := newRefresherTest(t, server.URL)

	refresher.refresh(t.Context(), "p-1")

	got := <-requests
	want := seen{
		method:        http.MethodPost,
		path:          "/api/v1/project-refreshes",
		authorization: "Bearer " + testToken,
		contentType:   "application/json",
		body:          `{"cloud":"os-prod-eu1","external_id":"p-1"}`,
	}
	if got != want {
		t.Errorf("the request = %+v, want %+v", got, want)
	}
	if n := refreshes(m, refreshOutcomeRefreshed); n != 1 {
		t.Errorf(`tally_collector_project_refreshes_total{outcome="refreshed"} = %v, want 1`, n)
	}
	if len(logs.records) != 0 {
		t.Errorf("a refresh that succeeded logged %v, want nothing", logs.records)
	}
}

func TestRefreshCountsARefusalAndLogsTheAnswer(t *testing.T) {
	const problem = `{"type": "urn:tally:error:not-found", "title": "Not found", "status": 404, ` +
		`"detail": "the configuration does not register the projects of this cloud"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, problem)
	}))
	t.Cleanup(server.Close)
	refresher, m, logs := newRefresherTest(t, server.URL)

	refresher.refresh(t.Context(), "p-1")

	if n := refreshes(m, refreshOutcomeRefused); n != 1 {
		t.Errorf(`tally_collector_project_refreshes_total{outcome="refused"} = %v, want 1`, n)
	}
	warning := logs.only(t, slog.LevelWarn)
	if warning.message != "the Reporting API refused a project refresh" {
		t.Errorf("the warning = %q, want the refusal", warning.message)
	}
	if got := fmt.Sprint(warning.attrs["status"]); got != "404" {
		t.Errorf("the warning's status = %s, want 404", got)
	}
	if got := warning.attrs["answer"]; got != problem {
		t.Errorf("the warning's answer = %v, want %s", got, problem)
	}
	if got := warning.attrs["external_id"]; got != "p-1" {
		t.Errorf("the warning's external_id = %v, want p-1", got)
	}
}

func TestRefreshCountsAFailureOnAServerErrorAndOnNoAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	refresher, m, logs := newRefresherTest(t, server.URL)

	refresher.refresh(t.Context(), "p-1")
	server.Close()
	refresher.refresh(t.Context(), "p-2")

	if n := refreshes(m, refreshOutcomeFailed); n != 2 {
		t.Errorf(`tally_collector_project_refreshes_total{outcome="failed"} = %v, want 2`, n)
	}
	warnings := logs.at(slog.LevelWarn)
	if len(warnings) != 2 {
		t.Fatalf("%d warnings logged, want one per failed refresh: %v", len(warnings), warnings)
	}
	for i, id := range []string{"p-1", "p-2"} {
		if warnings[i].message != "a project refresh failed, the next sync registers the project" {
			t.Errorf("warning %d = %q, want the failure", i, warnings[i].message)
		}
		if got := warnings[i].attrs["external_id"]; got != id {
			t.Errorf("warning %d names %v, want %s", i, got, id)
		}
	}
	if reason := warnings[0].errorAttr(t).Error(); !strings.Contains(reason, "503") {
		t.Errorf("the first warning's error = %q, want it to name the 503", reason)
	}
	if reason := warnings[1].errorAttr(t).Error(); !strings.Contains(reason, "posting the refresh of p-2") {
		t.Errorf("the second warning's error = %q, want it to name the failed post", reason)
	}
}

func TestRefreshGivesUpOnAnAnswerPastTheTimeout(t *testing.T) {
	// The answer never comes. The handler is released once the test is over,
	// before the server closes, because a server that never read the body may
	// not notice the client hang up.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	refresher, m, _ := newRefresherTest(t, server.URL)
	refresher.client.Timeout = 50 * time.Millisecond

	done := make(chan struct{})
	go func() {
		refresher.refresh(t.Context(), "p-1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh() did not return past the client's timeout")
	}

	if n := refreshes(m, refreshOutcomeFailed); n != 1 {
		t.Errorf(`tally_collector_project_refreshes_total{outcome="failed"} = %v, want 1`, n)
	}
}
