package httpui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/console/metrics"
	"github.com/b42labs/tally/internal/console/reporting"
	"github.com/b42labs/tally/internal/console/signin"
	"github.com/b42labs/tally/internal/console/store"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/engine/export"
	"github.com/b42labs/tally/internal/engine/pricing"
	"github.com/b42labs/tally/internal/engine/statements"
	"github.com/b42labs/tally/internal/reporting/httpapi"
	apiproblem "github.com/b42labs/tally/internal/reporting/httpapi/problem"
)

// testNow is the instant every page under test is rendered at, so a windowed
// read asks for the same window on every run.
var testNow = time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)

// fakeAPI answers every Reporting API call from a canned value and records what
// it was asked, so a test can assert on the arguments a page passed down.
type fakeAPI struct {
	projects      httpapi.ProjectList
	projectsErr   error
	projectsQuery reporting.ProjectsQuery
	// projectPages answers ListProjects by the cursor it was asked with ahead
	// of projects, and projectsQueries holds every project read a page asked
	// for, in order; projectsQuery is the last of them.
	projectPages    map[string]httpapi.ProjectList
	projectsQueries []reporting.ProjectsQuery

	project    httpapi.Project
	projectErr error
	// members answers GetProject for the projects a membership names, and
	// memberErr fails every such read; any other id is answered with project.
	members   map[uuid.UUID]httpapi.Project
	memberErr error

	relations    httpapi.RelationList
	relationsErr error
	// relationsQueries is every relation read a page asked for, in order. A
	// read at an instant is answered from memberships, keyed by the instant as
	// the client sends it, and a read at no instant from relations.
	relationsQueries []reporting.RelationsQuery
	memberships      map[string][]httpapi.Relation
	membershipsErr   error

	related    httpapi.RelatedProjectList
	relatedErr error

	summary     httpapi.ProjectSummary
	summaryErr  error
	summaryFrom time.Time
	summaryTo   time.Time

	resources      httpapi.ResourceList
	resourcesErr   error
	resourcesQuery reporting.ResourcesQuery

	lifecycle      httpapi.Lifecycle
	lifecycleErr   error
	lifecycleParts []string

	resourceStats    httpapi.ResourceStatsList
	resourceStatsErr error

	eventStats    httpapi.EventStatsList
	eventStatsErr error

	rejected    httpapi.DeadLetterList
	rejectedErr error
}

func (f *fakeAPI) ListProjects(
	_ context.Context, q reporting.ProjectsQuery,
) (httpapi.ProjectList, reporting.Request, error) {
	f.projectsQuery = q
	f.projectsQueries = append(f.projectsQueries, q)

	query := url.Values{
		"platform":    nonEmpty(q.Platform),
		"cloud":       nonEmpty(q.Cloud),
		"external_id": nonEmpty(q.ExternalID),
		"cursor":      nonEmpty(q.Cursor),
	}
	if q.Limit > 0 {
		query.Set("limit", strconv.Itoa(q.Limit))
	}
	request := apiRequest("/api/v1/projects", query)
	if f.projectPages != nil {
		return f.projectPages[q.Cursor], request, f.projectsErr
	}
	return f.projects, request, f.projectsErr
}

func (f *fakeAPI) GetProject(_ context.Context, id uuid.UUID) (httpapi.Project, reporting.Request, error) {
	request := apiRequest("/api/v1/projects/"+id.String(), nil)
	if member, held := f.members[id]; held {
		return member, request, f.memberErr
	}
	return f.project, request, f.projectErr
}

func (f *fakeAPI) ListProjectRelations(
	_ context.Context, id uuid.UUID, q reporting.RelationsQuery,
) (httpapi.RelationList, reporting.Request, error) {
	f.relationsQueries = append(f.relationsQueries, q)

	// The query is encoded the way the client encodes it: a filter that was not
	// set does not travel, and the instant keeps its fraction.
	query := url.Values{}
	if q.Direction != "" {
		query.Set("direction", q.Direction)
	}
	if q.RelationType != "" {
		query.Set("relation_type", q.RelationType)
	}
	at := ""
	if !q.At.IsZero() {
		at = q.At.UTC().Format(time.RFC3339Nano)
		query.Set("at", at)
	}
	request := apiRequest("/api/v1/projects/"+id.String()+"/relations", query)
	if at != "" {
		return httpapi.RelationList{Items: f.memberships[at]}, request, f.membershipsErr
	}
	return f.relations, request, f.relationsErr
}

func (f *fakeAPI) ListRelatedProjects(
	_ context.Context, id uuid.UUID,
) (httpapi.RelatedProjectList, reporting.Request, error) {
	return f.related, apiRequest("/api/v1/projects/"+id.String()+"/related", nil), f.relatedErr
}

func (f *fakeAPI) GetProjectSummary(
	_ context.Context, id uuid.UUID, from, to time.Time,
) (httpapi.ProjectSummary, reporting.Request, error) {
	f.summaryFrom, f.summaryTo = from, to
	request := apiRequest("/api/v1/projects/"+id.String()+"/summary", url.Values{
		"from": {from.UTC().Format(time.RFC3339)},
		"to":   {to.UTC().Format(time.RFC3339)},
	})
	return f.summary, request, f.summaryErr
}

func (f *fakeAPI) ListResources(
	_ context.Context, q reporting.ResourcesQuery,
) (httpapi.ResourceList, reporting.Request, error) {
	f.resourcesQuery = q
	return f.resources, apiRequest("/api/v1/resources", url.Values{
		"cloud":         nonEmpty(q.Cloud),
		"project_id":    nonEmpty(q.ProjectID),
		"resource_type": nonEmpty(q.ResourceType),
		"state":         nonEmpty(q.State),
		"status":        nonEmpty(q.Status),
		"cursor":        nonEmpty(q.Cursor),
		"limit":         nonEmpty(strconv.Itoa(q.Limit)),
	}), f.resourcesErr
}

func (f *fakeAPI) GetLifecycle(
	_ context.Context, cloud, resourceType, resourceID string,
) (httpapi.Lifecycle, reporting.Request, error) {
	f.lifecycleParts = []string{cloud, resourceType, resourceID}
	route := "/api/v1/resources/" + url.PathEscape(cloud) +
		"/" + url.PathEscape(resourceType) + "/" + url.PathEscape(resourceID) + "/lifecycle"
	return f.lifecycle, apiRequest(route, nil), f.lifecycleErr
}

func (f *fakeAPI) ResourceStats(
	_ context.Context, groupBy []string, status string,
) (httpapi.ResourceStatsList, reporting.Request, error) {
	request := apiRequest("/api/v1/stats/resources", url.Values{
		"group_by": {strings.Join(groupBy, ",")},
		"status":   nonEmpty(status),
	})
	return f.resourceStats, request, f.resourceStatsErr
}

func (f *fakeAPI) EventStats(
	_ context.Context, groupBy []string, interval string, from, to time.Time,
) (httpapi.EventStatsList, reporting.Request, error) {
	request := apiRequest("/api/v1/stats/events", url.Values{
		"group_by": {strings.Join(groupBy, ",")},
		"interval": {interval},
		"from":     {from.UTC().Format(time.RFC3339)},
		"to":       {to.UTC().Format(time.RFC3339)},
	})
	return f.eventStats, request, f.eventStatsErr
}

func (f *fakeAPI) ListRejectedEvents(_ context.Context, limit int) (httpapi.DeadLetterList, reporting.Request, error) {
	request := apiRequest("/api/v1/rejected-events", url.Values{"limit": {strconv.Itoa(limit)}})
	return f.rejected, request, f.rejectedErr
}

// apiRequest builds the request line a fake call reports, the way the client
// builds the one it made.
func apiRequest(route string, query url.Values) reporting.Request {
	if len(query) > 0 {
		route += "?" + query.Encode()
	}
	return reporting.Request{Method: http.MethodGet, Path: route}
}

// nonEmpty carries a filter into a query only when it was set, so a fake
// request line reads like the one the client would have sent.
func nonEmpty(value string) []string {
	if value == "" {
		return nil
	}
	return []string{value}
}

// fakeStore answers every engine read from a canned value and records the ids
// it was asked for.
type fakeStore struct {
	periods    []store.Period
	periodsErr error

	// The three reads of a period page. periodAsked holds the instant each of
	// them was asked for, in the order they were asked.
	period      store.Period
	periodErr   error
	periodAsked []time.Time

	periodRuns    []store.Run
	periodRunsErr error

	runTotals    []store.RunTotal
	runTotalsErr error

	runExport    export.Run
	runExportErr error
	// runExports answers LoadRunExport per run ahead of runExport, and
	// runExportErrs fails the run it names; runExportsAsked holds every run
	// LoadRunExport was asked for, in order.
	runExports      map[uuid.UUID]export.Run
	runExportErrs   map[uuid.UUID]error
	runExportsAsked []uuid.UUID

	runs      []store.Run
	runsErr   error
	runsLimit int32

	run    store.Run
	runErr error
	runID  uuid.UUID

	statements    []store.StatementRow
	statementsErr error

	statement    store.Statement
	statementErr error
	statementRun uuid.UUID
	statementKey string

	projectStatements    []store.ProjectStatementRow
	projectStatementsErr error
	projectStatementsKey string

	kickbacks            []store.Kickback
	kickbacksErr         error
	kickbacksBeneficiary string

	pricingModels    []store.PricingModel
	pricingModelsErr error

	pricingDocument    store.PricingDocument
	pricingDocumentErr error
	pricingVersion     string

	latestRun      uuid.UUID
	latestRunFound bool
	latestRunErr   error

	segments    []store.Segment
	segmentsErr error
	segmentsRun uuid.UUID

	deltas    []store.Delta
	deltasErr error
}

func (f *fakeStore) ListPeriods(context.Context) ([]store.Period, error) {
	return f.periods, f.periodsErr
}

func (f *fakeStore) GetPeriod(_ context.Context, from time.Time) (store.Period, error) {
	f.periodAsked = append(f.periodAsked, from)
	return f.period, f.periodErr
}

func (f *fakeStore) ListRunsForPeriod(_ context.Context, from time.Time) ([]store.Run, error) {
	f.periodAsked = append(f.periodAsked, from)
	return f.periodRuns, f.periodRunsErr
}

func (f *fakeStore) ListRunTotalsForPeriod(_ context.Context, from time.Time) ([]store.RunTotal, error) {
	f.periodAsked = append(f.periodAsked, from)
	return f.runTotals, f.runTotalsErr
}

func (f *fakeStore) ListRuns(_ context.Context, limit int32) ([]store.Run, error) {
	f.runsLimit = limit
	return f.runs, f.runsErr
}

func (f *fakeStore) GetRun(_ context.Context, id uuid.UUID) (store.Run, error) {
	f.runID = id
	return f.run, f.runErr
}

func (f *fakeStore) ListStatements(context.Context, uuid.UUID) ([]store.StatementRow, error) {
	return f.statements, f.statementsErr
}

func (f *fakeStore) GetStatement(_ context.Context, runID uuid.UUID, key string) (store.Statement, error) {
	f.statementRun, f.statementKey = runID, key
	return f.statement, f.statementErr
}

func (f *fakeStore) ListStatementsForProject(_ context.Context, key string) ([]store.ProjectStatementRow, error) {
	f.projectStatementsKey = key
	return f.projectStatements, f.projectStatementsErr
}

func (f *fakeStore) ListKickbacksForBeneficiary(_ context.Context, beneficiary string) ([]store.Kickback, error) {
	f.kickbacksBeneficiary = beneficiary
	return f.kickbacks, f.kickbacksErr
}

func (f *fakeStore) ListPricingModels(context.Context) ([]store.PricingModel, error) {
	return f.pricingModels, f.pricingModelsErr
}

func (f *fakeStore) GetPricingModel(_ context.Context, version string) (store.PricingDocument, error) {
	f.pricingVersion = version
	return f.pricingDocument, f.pricingDocumentErr
}

func (f *fakeStore) LatestRunWithResource(context.Context, string, string, string) (uuid.UUID, bool, error) {
	return f.latestRun, f.latestRunFound, f.latestRunErr
}

func (f *fakeStore) ListResourceSegments(
	_ context.Context, runID uuid.UUID, _, _, _ string,
) ([]store.Segment, error) {
	f.segmentsRun = runID
	return f.segments, f.segmentsErr
}

func (f *fakeStore) ListCorrectionDeltas(context.Context, uuid.UUID) ([]store.Delta, error) {
	return f.deltas, f.deltasErr
}

func (f *fakeStore) LoadRunExport(_ context.Context, id uuid.UUID) (export.Run, error) {
	f.runExportsAsked = append(f.runExportsAsked, id)
	if err := f.runExportErrs[id]; err != nil {
		return export.Run{}, err
	}
	if run, held := f.runExports[id]; held {
		return run, nil
	}
	return f.runExport, f.runExportErr
}

// testOperator is who the admitting sign-in says signed in.
const testOperator = "test-operator"

// admit is a sign-in that lets every request through.
func admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(signin.WithOperator(r.Context(), testOperator)))
	})
}

// refuse is a sign-in that lets nothing through.
func refuse(http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
}

// serve builds the console over two fakes and hands back the log it writes, so
// a test can assert that a failed page reached the operator as well as the
// viewer.
func serve(t *testing.T, api API, engine Store, now time.Time) (http.Handler, *bytes.Buffer) {
	t.Helper()

	logged := &bytes.Buffer{}
	handler, err := NewRouter(Options{
		Logger: slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelDebug})),
		SignIn: admit,
		API:    api,
		Store:  engine,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("building the console: %v", err)
	}
	return handler, logged
}

// get asks the console for one page and reads the whole answer.
func get(t *testing.T, handler http.Handler, path string) (status int, body, contentType string) {
	t.Helper()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

	result := recorder.Result()
	defer func() { _ = result.Body.Close() }()

	read, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("reading the answer of %s: %v", path, err)
	}
	return result.StatusCode, string(read), result.Header.Get("Content-Type")
}

func TestTemplatesParse(t *testing.T) {
	t.Parallel()

	handler, err := NewRouter(Options{SignIn: admit, API: &fakeAPI{}, Store: &fakeStore{}})
	if err != nil {
		t.Fatalf("parsing the console templates: %v", err)
	}
	if handler == nil {
		t.Fatal("NewRouter returned no handler")
	}
}

func TestNewRouterRefusesToBuildWithoutASignIn(t *testing.T) {
	t.Parallel()

	_, err := NewRouter(Options{API: &fakeAPI{}, Store: &fakeStore{}})
	if err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Fatalf("NewRouter error = %v, want one naming the sign-in", err)
	}
}

// assertLoggedOnly checks a page answered 500 or above: it names the failed side
// and says where the details are, and it carries none of hidden.
func assertLoggedOnly(t *testing.T, label, body, heading string, hidden ...string) {
	t.Helper()

	for _, want := range []string{heading, loggedNotice} {
		if !strings.Contains(body, want) {
			t.Errorf("%s: the page does not carry %q:\n%s", label, want, body)
		}
	}
	for _, unwanted := range hidden {
		if strings.Contains(body, unwanted) {
			t.Errorf("%s: the page carries %q:\n%s", label, unwanted, body)
		}
	}
}

// statusFor sends one request with no body and returns the status it answered.
func statusFor(handler http.Handler, method, path string) int {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder.Code
}

// TestEveryRouteSitsBehindTheSignIn walks what the router registered, so a route
// added later is covered without touching this test.
func TestEveryRouteSitsBehindTheSignIn(t *testing.T) {
	t.Parallel()

	handler, err := NewRouter(Options{SignIn: refuse, API: &fakeAPI{}, Store: &fakeStore{}})
	if err != nil {
		t.Fatalf("building the console: %v", err)
	}
	routes, ok := handler.(chi.Routes)
	if !ok {
		t.Fatalf("the router is a %T, which does not list its routes", handler)
	}

	visited := map[string]bool{}
	walk := func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		visited[method+" "+route] = true
		if status := statusFor(handler, method, route); status != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want %d", method, route, status, http.StatusUnauthorized)
		}
		return nil
	}
	if err := chi.Walk(routes, walk); err != nil {
		t.Fatalf("walking the routes: %v", err)
	}

	// The two the walk could not pass without: the one asset, which a page needs
	// before anybody looks at it, and the one route that is not a GET.
	for _, want := range []string{"GET /static/console.css", "POST " + themeRoute} {
		if !visited[want] {
			t.Errorf("the walk did not visit %s", want)
		}
	}
}

func TestPathsTheRouterDoesNotServeSitBehindTheSignIn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		path         string
		wantAdmitted int
	}{
		{name: "an unknown path", path: "/nowhere", wantAdmitted: http.StatusNotFound},
		{name: "a wrong method", path: themeRoute, wantAdmitted: http.StatusMethodNotAllowed},
	}

	refusing, err := NewRouter(Options{SignIn: refuse, API: &fakeAPI{}, Store: &fakeStore{}})
	if err != nil {
		t.Fatalf("building the console: %v", err)
	}
	admitting, _ := serve(t, &fakeAPI{}, &fakeStore{}, testNow)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			if status := statusFor(refusing, http.MethodGet, c.path); status != http.StatusUnauthorized {
				t.Errorf("through a refusing sign-in = %d, want %d", status, http.StatusUnauthorized)
			}
			if status := statusFor(admitting, http.MethodGet, c.path); status != c.wantAdmitted {
				t.Errorf("through an admitting sign-in = %d, want %d", status, c.wantAdmitted)
			}
		})
	}
}

// requestLines are the access-log lines of a log, one per request logged.
func requestLines(logged string) []string {
	var lines []string
	for line := range strings.Lines(logged) {
		if strings.Contains(line, "msg=request") {
			lines = append(lines, line)
		}
	}
	return lines
}

// panickingAPI fails the projects page the one way that does not reach fail.
type panickingAPI struct{ *fakeAPI }

func (panickingAPI) ListProjects(
	context.Context, reporting.ProjectsQuery,
) (httpapi.ProjectList, reporting.Request, error) {
	panic("the API client broke")
}

func TestAccessLog(t *testing.T) {
	t.Parallel()

	t.Run("a served page is one line with the values of its request", func(t *testing.T) {
		t.Parallel()

		handler, logged := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, "/projects?platform=openstack")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}

		lines := requestLines(logged.String())
		if len(lines) != 1 {
			t.Fatalf("logged %d request lines, want 1:\n%s", len(lines), logged)
		}
		for _, want := range []string{
			"operator=" + testOperator,
			"method=GET",
			"path=/projects",
			`query="platform=openstack"`,
			"status=200",
			"duration_ms=",
		} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("the line does not carry %q:\n%s", want, lines[0])
			}
		}
	})

	t.Run("a page that fails logs the status it answered", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.pricingDocument.Document = []byte(`{"nope":true}`)
		handler, logged := serve(t, fullAPI(t), engine, testNow)

		if status := statusFor(handler, http.MethodGet, "/catalog?version=2026-03"); status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", status, http.StatusServiceUnavailable)
		}

		lines := requestLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "status=503") {
			t.Errorf("want one request line with status=503:\n%s", logged)
		}
	})

	t.Run("a panicking handler logs the 500 it was answered with", func(t *testing.T) {
		t.Parallel()

		handler, logged := serve(t, panickingAPI{fakeAPI: &fakeAPI{}}, &fakeStore{}, testNow)

		if status := statusFor(handler, http.MethodGet, "/projects"); status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", status, http.StatusInternalServerError)
		}

		lines := requestLines(logged.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "status=500") {
			t.Errorf("want one request line with status=500:\n%s", logged)
		}
	})

	t.Run("a refused request is no access-log line", func(t *testing.T) {
		t.Parallel()

		logged := &bytes.Buffer{}
		handler, err := NewRouter(Options{
			Logger: slog.New(slog.NewTextHandler(logged, nil)),
			SignIn: refuse,
			API:    &fakeAPI{},
			Store:  &fakeStore{},
		})
		if err != nil {
			t.Fatalf("building the console: %v", err)
		}

		statusFor(handler, http.MethodGet, "/projects")

		if lines := requestLines(logged.String()); len(lines) != 0 {
			t.Errorf("logged a request line for a refused request:\n%s", logged)
		}
	})
}

func TestUnknownPathIs404(t *testing.T) {
	t.Parallel()

	handler, logged := serve(t, &fakeAPI{}, &fakeStore{}, testNow)

	status, body, contentType := get(t, handler, "/nowhere")
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", status, http.StatusNotFound)
	}
	if contentType != htmlContentType {
		t.Errorf("content type = %q, want %q", contentType, htmlContentType)
	}
	for _, want := range []string{"no such page", "/nowhere", "this page read nothing"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not carry %q:\n%s", want, body)
		}
	}
	// The failure's own text, because the access-log line names the path too.
	if !strings.Contains(logged.String(), "the path /nowhere is not part of the console") {
		t.Errorf("the log does not name the path:\n%s", logged.String())
	}
}

func TestBarWidth(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		value, max string
		want       int64
	}{
		{name: "a table of zeros draws nothing", value: "0", max: "0", want: 0},
		{name: "the largest value fills the chart", value: "12.50", max: "12.50", want: chartWidth},
		{name: "half of it fills half", value: "6.25", max: "12.50", want: chartWidth / 2},
		{name: "a negative value draws nothing", value: "-1.00", max: "12.50", want: 0},
		{name: "a zero value draws nothing", value: "0", max: "12.50", want: 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			if got := barWidth(mustDecimal(t, c.value), mustDecimal(t, c.max)); got != c.want {
				t.Errorf("barWidth(%s, %s) = %d, want %d", c.value, c.max, got, c.want)
			}
		})
	}
}

func TestBuildTimeline(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	t.Run("an open interval reaches the right edge", func(t *testing.T) {
		t.Parallel()

		line := buildTimeline([]httpapi.LifecycleInterval{
			{From: start, To: pointerTo(start.Add(2 * time.Hour)), State: "active"},
			{From: start.Add(2 * time.Hour), To: nil, State: "shutoff"},
		}, nil, start.Add(4*time.Hour))

		if len(line.Upper) != 2 {
			t.Fatalf("the lifecycle lane holds %d rectangles, want 2", len(line.Upper))
		}
		open := line.Upper[1]
		if !open.Open {
			t.Error("the open interval is not flagged open")
		}
		if open.Label != "still open" {
			t.Errorf("the open interval is labelled %q, want %q", open.Label, "still open")
		}
		if open.X+open.W != chartWidth {
			t.Errorf("the open interval ends at %d, want %d", open.X+open.W, chartWidth)
		}
	})

	t.Run("a span of one second divides", func(t *testing.T) {
		t.Parallel()

		line := buildTimeline([]httpapi.LifecycleInterval{
			{From: start, To: pointerTo(start.Add(time.Second)), State: "active"},
		}, nil, start)

		if len(line.Upper) != 1 {
			t.Fatalf("the lifecycle lane holds %d rectangles, want 1", len(line.Upper))
		}
		if line.Upper[0].W != chartWidth {
			t.Errorf("the only interval is %d wide, want %d", line.Upper[0].W, chartWidth)
		}
	})

	t.Run("a short segment group stays visible", func(t *testing.T) {
		t.Parallel()

		line := buildTimeline([]httpapi.LifecycleInterval{
			{From: start, To: pointerTo(start.Add(24 * time.Hour)), State: "active"},
		}, []segmentGroup{
			{State: "active", From: start, To: start.Add(time.Second), Amount: mustDecimal(t, "0.01")},
		}, start)

		if len(line.Lower) != 1 {
			t.Fatalf("the metered lane holds %d rectangles, want 1", len(line.Lower))
		}
		if line.Lower[0].W < 1 {
			t.Errorf("the segment group is %d wide, want at least 1", line.Lower[0].W)
		}
		if line.Lower[0].Label != "0.01" {
			t.Errorf("the segment group is labelled %q, want %q", line.Lower[0].Label, "0.01")
		}
	})

	t.Run("nothing to draw is an empty picture", func(t *testing.T) {
		t.Parallel()

		line := buildTimeline(nil, nil, start)
		if line.Width != chartWidth {
			t.Errorf("width = %d, want %d", line.Width, chartWidth)
		}
		if len(line.Upper) != 0 || len(line.Lower) != 0 {
			t.Errorf("an empty picture holds %d and %d rectangles", len(line.Upper), len(line.Lower))
		}
	})
}

// mustDecimal parses a decimal a test wrote as text. Money never comes from a
// float, in a test as much as in the code under test.
func mustDecimal(t *testing.T, text string) decimal.Decimal {
	t.Helper()

	d, err := decimal.NewFromString(text)
	if err != nil {
		t.Fatalf("parsing the decimal %q: %v", text, err)
	}
	return d
}

// pointerTo addresses a value the API models carry as a pointer.
func pointerTo[T any](value T) *T {
	return &value
}

// The world every full page is rendered from. One project, one resource, one
// run, one statement: enough for every section of every page to hold a row.
var (
	testProjectID = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	testRunID     = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	// testSourceID is the project a relation reaching testProjectID leaves and
	// testTargetID the one a relation leaving it reaches, which are the two ends
	// the relations table links to.
	testSourceID = uuid.MustParse("55555555-5555-4555-8555-555555555555")
	testTargetID = uuid.MustParse("66666666-6666-4666-8666-666666666666")
	// The other runs of the period testRunID closed: a regular run that failed,
	// the regular run testRunID replaced, and the correction booked against it.
	testFailedRunID     = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	testSupersededRunID = uuid.MustParse("77777777-7777-4777-8777-777777777777")
	testCorrectionRunID = uuid.MustParse("88888888-8888-4888-8888-888888888888")
	testKey             = statements.Key("os-sim", "p-1")
	testPeriod          = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
)

// fullAPI answers every Reporting API call of every page.
func fullAPI(t *testing.T) *fakeAPI {
	t.Helper()

	name := "the first project"
	created := testPeriod
	ended := testPeriod.Add(24 * time.Hour)
	state := "active"

	project := httpapi.Project{
		Id:         testProjectID,
		Cloud:      "os-sim",
		ExternalId: "p-1",
		Platform:   "openstack",
		Name:       &name,
		Metadata:   map[string]interface{}{"owner": "demo"},
		CreatedAt:  created,
	}
	resource := httpapi.Resource{
		Cloud:         "os-sim",
		Platform:      "openstack",
		ProjectId:     "p-1",
		ResourceId:    "vm-1",
		ResourceType:  "instance",
		State:         "active",
		Size:          map[string]interface{}{"vcpus": 4},
		CreatedAt:     &created,
		FirstEventAt:  created,
		LastEventAt:   created,
		LastEventType: "instance.create.end",
		LastPayload:   &map[string]interface{}{"state": "active"},
	}

	return &fakeAPI{
		projects: httpapi.ProjectList{Items: []httpapi.Project{project}},
		project:  project,
		relations: httpapi.RelationList{Items: []httpapi.Relation{{
			Id:           uuid.MustParse("33333333-3333-4333-8333-333333333333"),
			RelationType: "infrastructure_tenant",
			SourceId:     testProjectID,
			TargetId:     testTargetID,
			ValidFrom:    created,
			Metadata:     map[string]interface{}{},
			CreatedAt:    created,
		}, {
			Id:           uuid.MustParse("55555555-5555-4555-8555-555555555555"),
			RelationType: "managed_by",
			SourceId:     testSourceID,
			TargetId:     testProjectID,
			ValidFrom:    created,
			Metadata: map[string]interface{}{"pricing_adjustments": []interface{}{
				map[string]interface{}{
					"type": "discount", "rate": "0.150000", "scope": "all",
					"description": "reseller end-customer discount",
				},
				map[string]interface{}{"type": "kickback", "rate": "0.100000", "scope": "openstack.instance"},
			}},
			CreatedAt: created,
		}}},
		related: httpapi.RelatedProjectList{Items: []httpapi.RelatedProject{{
			Project:      project,
			RelationType: "infrastructure_tenant",
			Depth:        1,
		}}},
		summary: httpapi.ProjectSummary{
			Project: httpapi.ProjectRef{Id: testProjectID, Cloud: "os-sim", ExternalId: "p-1"},
			ResourceTypes: []httpapi.ProjectActivity{{
				ResourceType: "instance", Created: 1, Deleted: 0, ActiveNow: 1, TotalMinutes: 1440,
			}},
		},
		resources: httpapi.ResourceList{Items: []httpapi.Resource{resource}},
		lifecycle: httpapi.Lifecycle{
			Resource: resource,
			Events: []httpapi.StoredEvent{{
				Cloud: "os-sim", EventId: "e-1", EventType: "instance.create.end", Platform: "openstack",
				ProjectId: "p-1", ReceivedAt: created, ResourceId: "vm-1", ResourceType: "instance",
				Source: "collector", Timestamp: created,
			}},
			Intervals: []httpapi.LifecycleInterval{{
				From: created, To: &ended, ProjectId: "p-1", State: "active",
				Size: map[string]interface{}{"vcpus": 4},
			}},
			Warnings: []string{},
		},
		resourceStats: httpapi.ResourceStatsList{Items: []httpapi.ResourceStatsItem{
			{Cloud: "os-sim", ResourceType: "instance", State: &state, Count: 3},
			{Cloud: "os-sim", ResourceType: "volume", State: &state, Count: 1},
		}},
		eventStats: httpapi.EventStatsList{Items: []httpapi.EventStatsItem{
			{Bucket: created, Cloud: "os-sim", EventType: "instance.create.end", Count: 2},
		}},
		rejected: httpapi.DeadLetterList{Items: []httpapi.DeadLetteredEvent{{
			Id:         uuid.MustParse("44444444-4444-4444-8444-444444444444"),
			Reason:     "schema: 'vcpus' is a required property",
			ReceivedAt: created,
			Raw:        map[string]interface{}{"event_id": "e-2"},
		}}},
	}
}

// fullStore answers every engine read of every page.
func fullStore(t *testing.T) *fakeStore {
	t.Helper()

	run := store.Run{
		ID:             testRunID,
		PeriodFrom:     testPeriod,
		PeriodTo:       testPeriod.AddDate(0, 1, 0),
		Kind:           "regular",
		PricingVersion: "2026-03",
		Status:         "completed",
		Clouds:         []string{"os-sim"},
		Stats:          []byte(allStatsFixture),
		StartedAt:      testPeriod.AddDate(0, 1, 0),
		CompletedAt:    testPeriod.AddDate(0, 1, 0).Add(time.Minute),
	}

	return &fakeStore{
		periods: []store.Period{{
			From: testPeriod, To: testPeriod.AddDate(0, 1, 0), Status: "open",
		}},
		// March as its period page reads it: closed by testRunID, and holding a
		// run that failed, the run testRunID replaced, and the correction booked
		// against testRunID.
		period: store.Period{
			From:           testPeriod,
			To:             testPeriod.AddDate(0, 1, 0),
			Status:         "finalized",
			FinalizedRunID: testRunID,
			FinalizedAt:    time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC),
		},
		periodRuns: []store.Run{
			{
				ID:             testFailedRunID,
				Kind:           "regular",
				Status:         "failed",
				PricingVersion: "2026-03",
				StartedAt:      time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			},
			{
				ID:             testSupersededRunID,
				Kind:           "regular",
				Status:         "superseded",
				PricingVersion: "2026-03",
				StartedAt:      time.Date(2026, 4, 1, 6, 0, 0, 0, time.UTC),
				CompletedAt:    time.Date(2026, 4, 1, 6, 1, 0, 0, time.UTC),
			},
			{
				ID:             testRunID,
				Kind:           "regular",
				Status:         "finalized",
				PricingVersion: "2026-03",
				StartedAt:      time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
				CompletedAt:    time.Date(2026, 4, 2, 0, 1, 0, 0, time.UTC),
			},
			{
				ID:             testCorrectionRunID,
				Kind:           "correction",
				CorrectsRunID:  testRunID,
				Status:         "finalized",
				PricingVersion: "2026-03",
				StartedAt:      time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC),
				CompletedAt:    time.Date(2026, 4, 10, 0, 1, 0, 0, time.UTC),
			},
		},
		runTotals: []store.RunTotal{
			{RunID: testSupersededRunID, Currency: "EUR", Statements: 2, Total: mustDecimal(t, "150.00")},
			{RunID: testRunID, Currency: "EUR", Statements: 2, Total: mustDecimal(t, "192.45")},
			{RunID: testCorrectionRunID, Currency: "EUR", Statements: 1, Total: mustDecimal(t, "-2.55")},
		},
		// What an export of testRunID renders from: its one statement, and the
		// kickback the partner cloudhouse is owed for it.
		runExport: export.Run{
			ID:             testRunID,
			Kind:           "regular",
			PeriodFrom:     testPeriod,
			PeriodTo:       testPeriod.AddDate(0, 1, 0),
			Status:         "completed",
			PricingVersion: "2026-03",
			Clouds:         []string{"os-sim"},
			StartedAt:      testPeriod.AddDate(0, 1, 0),
			CompletedAt:    testPeriod.AddDate(0, 1, 0).Add(time.Minute),
			Stats:          json.RawMessage("{}"),
			Statements: []statements.Statement{{
				Key:      testKey,
				Document: goldenStatement(t),
				Total:    mustDecimal(t, "128.45"),
				Currency: "EUR",
			}},
			Kickbacks: []export.Kickback{{
				Beneficiary:  "cloudhouse",
				Currency:     "EUR",
				StatementKey: testKey,
				Cloud:        "os-sim",
				ProjectID:    "p-1",
				RelationID:   testSourceID,
				Scope:        "all",
				Rate:         mustDecimal(t, "0.100000"),
				Base:         mustDecimal(t, "128.45"),
				Amount:       mustDecimal(t, "12.85"),
			}},
		},
		runs:   []store.Run{run},
		run:    run,
		runErr: nil,
		statements: []store.StatementRow{
			{Key: testKey, Total: mustDecimal(t, "128.45"), Currency: "EUR"},
			{Key: "os-sim/p-2", Total: mustDecimal(t, "64.00"), Currency: "EUR"},
		},
		statement: store.Statement{
			Document: goldenStatement(t),
			Total:    mustDecimal(t, "128.45"),
			Currency: "EUR",
		},
		// One month as a period accumulates it: the run that was replaced, the
		// run that closed it, and the correction booked against that one.
		projectStatements: []store.ProjectStatementRow{
			{
				RunID: testSupersededRunID, PeriodFrom: testPeriod, Kind: "regular", Status: "superseded",
				Total: mustDecimal(t, "150.00"), Currency: "EUR",
			},
			{
				RunID: testRunID, PeriodFrom: testPeriod, Kind: "regular", Status: "finalized",
				Total: mustDecimal(t, "128.45"), Currency: "EUR",
			},
			{
				RunID: testCorrectionRunID, PeriodFrom: testPeriod, Kind: "correction", Status: "finalized",
				Total: mustDecimal(t, "-2.55"), Currency: "EUR",
			},
		},
		pricingModels: []store.PricingModel{{
			Version: "2026-03", ValidFrom: testPeriod, Currency: "EUR", ImportedAt: testPeriod,
		}},
		pricingDocument: store.PricingDocument{
			PricingModel: store.PricingModel{
				Version: "2026-03", ValidFrom: testPeriod, Currency: "EUR", ImportedAt: testPeriod,
			},
			Document: shippedCatalog(t),
		},
		latestRun:      testRunID,
		latestRunFound: true,
		segments: []store.Segment{
			{
				State: "active", From: testPeriod, To: testPeriod.Add(24 * time.Hour), Seconds: 86400,
				Dimension: "vcpus", Amount: mustDecimal(t, "1.92"), Currency: "EUR", Application: "shop",
			},
			{
				State: "active", From: testPeriod, To: testPeriod.Add(24 * time.Hour), Seconds: 86400,
				Dimension: "ram_gb", Amount: mustDecimal(t, "0.96"), Currency: "EUR", Application: "shop",
			},
		},
		deltas: []store.Delta{{
			Cloud: "os-sim", Platform: "openstack", ResourceType: "instance", ResourceID: "vm-1",
			ProjectID: "p-1", Dimension: "vcpus",
			OldAmount: mustDecimal(t, "1.92"), NewAmount: mustDecimal(t, "2.88"),
			Delta: mustDecimal(t, "0.96"), Currency: "EUR", Application: "shop",
		}},
	}
}

// goldenStatement is the document the engine's export golden holds, so the page
// is tested against a statement a run really wrote.
func goldenStatement(t *testing.T) []byte {
	t.Helper()

	path := filepath.Join("..", "..", "engine", "export", "testdata", "golden", "regular",
		"statement-os-prod%2Fproj-456.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the golden statement: %v", err)
	}
	return raw
}

// goldenCreditNote is the credit note the engine's export golden holds for the
// correction of that month.
func goldenCreditNote(t *testing.T) []byte {
	t.Helper()

	path := filepath.Join("..", "..", "engine", "export", "testdata", "golden", "correction",
		"credit-note-os-prod%2Fproj-456.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the golden credit note: %v", err)
	}
	return raw
}

// shippedCatalog is the catalog the repository ships, parsed into the document
// form a version is stored in.
func shippedCatalog(t *testing.T) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "pricing", "2026-03.yaml"))
	if err != nil {
		t.Fatalf("reading the shipped catalog: %v", err)
	}
	return catalogDocument(t, raw)
}

// catalogDocument turns a catalog file into the JSON document the store holds.
func catalogDocument(t *testing.T, file []byte) []byte {
	t.Helper()

	_, document, err := pricing.Parse(file)
	if err != nil {
		t.Fatalf("parsing the catalog: %v", err)
	}
	return document
}

// pagePaths is every page route with the parameters it needs.
func pagePaths() []string {
	return []string{
		"/",
		"/projects",
		"/project?id=" + testProjectID.String(),
		"/resources",
		"/resource?cloud=os-sim&type=instance&id=vm-1",
		"/pricing",
		"/catalog?version=2026-03",
		"/run?id=" + testRunID.String(),
		"/statement?run=" + testRunID.String() + "&key=" + url.QueryEscape(testKey),
		"/period?month=2026-03",
	}
}

// assetPattern finds every URL a page tells the browser to load or follow.
var assetPattern = regexp.MustCompile(`(?:href|src)="([^"]*)"`)

func TestEveryRouteRendersWithoutScripts(t *testing.T) {
	t.Parallel()

	handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

	for _, path := range pagePaths() {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			status, body, contentType := get(t, handler, path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
			}
			if contentType != htmlContentType {
				t.Errorf("content type = %q, want %q", contentType, htmlContentType)
			}
			if strings.Contains(body, "<script") {
				t.Error("the page carries a script element")
			}
			for _, match := range assetPattern.FindAllStringSubmatch(body, -1) {
				reference := match[1]
				if strings.HasPrefix(reference, "http://") || strings.HasPrefix(reference, "https://") {
					t.Errorf("the page loads the external URL %q", reference)
				}
				if strings.HasPrefix(reference, "/static/") && reference != "/static/console.css" {
					t.Errorf("the page loads the asset %q beside the stylesheet", reference)
				}
			}
			if !strings.Contains(body, `href="/static/console.css"`) {
				t.Error("the page does not load the stylesheet")
			}
		})
	}

	t.Run("the stylesheet", func(t *testing.T) {
		t.Parallel()

		status, body, contentType := get(t, handler, "/static/console.css")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if contentType != "text/css; charset=utf-8" {
			t.Errorf("content type = %q, want text/css; charset=utf-8", contentType)
		}
		if !strings.Contains(body, ".bar") {
			t.Error("the stylesheet defines no bar colour")
		}
	})
}

func TestOverviewPage(t *testing.T) {
	t.Parallel()

	t.Run("nothing was refused", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.rejected = httpapi.DeadLetterList{Items: nil}
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if !strings.Contains(body, "nothing was refused") {
			t.Error("the page does not say that nothing was refused")
		}
		if strings.Contains(body, "The ingest path refused these events") {
			t.Error("the page holds the refused-items heading with nothing under it")
		}
	})

	t.Run("an engine that has run nothing", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.periods = nil
		engine.runs = nil
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		for _, want := range []string{"no period is opened", "no run has been recorded", "instance", "volume"} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q", want)
			}
		}
	})

	t.Run("five reads in the footer", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/")
		if got := strings.Count(body, "<li><span>"); got != 5 {
			t.Errorf("the footer lists %d reads, want 5:\n%s", got, body)
		}
		wanted := []string{
			"GET /api/v1/stats/resources?group_by=cloud%2Cresource_type%2Cstate",
			"GET /api/v1/stats/events?",
			"GET /api/v1/rejected-events?limit=5",
			"ListPeriods",
			"ListRuns",
		}
		for _, want := range wanted {
			if !strings.Contains(body, want) {
				t.Errorf("the footer does not name %q", want)
			}
		}
	})

	t.Run("a period links its page and the run that closed it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/")
		periods := section(t, body, "Billing periods", "Metering runs")
		if !strings.Contains(periods, `<a href="/period?month=2026-03">2026-03-01T00:00:00Z</a>`) {
			t.Errorf("the period does not link its page:\n%s", periods)
		}
		if !strings.Contains(periods, "<td>none</td>") {
			t.Errorf("the open period names a run that closed it:\n%s", periods)
		}

		engine := fullStore(t)
		engine.periods = []store.Period{engine.period}
		handler, _ = serve(t, fullAPI(t), engine, testNow)

		_, body, _ = get(t, handler, "/")
		periods = section(t, body, "Billing periods", "Metering runs")
		if !strings.Contains(periods, `<a href="/run?id=`+testRunID.String()+`">`+testRunID.String()+`</a>`) {
			t.Errorf("the finalized period does not link the run that closed it:\n%s", periods)
		}
	})
}

func TestProjectsPage(t *testing.T) {
	t.Parallel()

	t.Run("no project matched", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects = httpapi.ProjectList{Items: nil}
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/projects")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if !strings.Contains(body, "<th>") {
			t.Error("the empty page drops the table header")
		}
		if !strings.Contains(body, "no project matched") {
			t.Error("the empty page does not say that nothing matched")
		}
	})

	t.Run("the last page carries no next link", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/projects")
		if strings.Contains(body, "next page") {
			t.Error("the last page offers a next page")
		}
	})

	t.Run("a cursor is carried into the next link", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.NextCursor = pointerTo("abc")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/projects?platform=openstack")
		if !strings.Contains(body, "cursor=abc") {
			t.Errorf("the next link carries no cursor:\n%s", body)
		}
		if !strings.Contains(body, "platform=openstack") {
			t.Error("the next link drops the filter the page was read with")
		}
		if api.projectsQuery.Platform != "openstack" {
			t.Errorf("the API was asked for platform %q, want openstack", api.projectsQuery.Platform)
		}
	})

	t.Run("a project without a name", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items[0].Name = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/projects")
		if strings.Contains(body, "the first project") {
			t.Error("the page still shows the name of a project that has none")
		}
		if got := strings.Count(body, "p-1"); got < 2 {
			t.Errorf("the external id stands in the name column %d times, want it twice", got)
		}
	})
}

func TestProjectPage(t *testing.T) {
	t.Parallel()

	t.Run("the API holds no such project", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projectErr = &reporting.ProblemError{
			Status: http.StatusNotFound,
			Type:   "urn:tally:error:not_found",
			Title:  "Not found",
			Detail: "no project with that id",
		}
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", status, http.StatusNotFound)
		}
		for _, want := range []string{"urn:tally:error:not_found", "Not found", "no project with that id"} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q from the problem document", want)
			}
		}
	})

	t.Run("the API refuses the token", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projectErr = &reporting.ProblemError{
			Status: http.StatusUnauthorized,
			Type:   "urn:tally:error:unauthorized",
			Title:  "Unauthorized",
		}
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if status != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", status, http.StatusBadGateway)
		}
		if !strings.Contains(body, "refused the configured token") {
			t.Errorf("the page does not name the credential:\n%s", body)
		}
	})

	t.Run("the API cannot be reached", func(t *testing.T) {
		t.Parallel()

		endpoint := "http://127.0.0.1:1/api/v1/projects/" + testProjectID.String()
		api := fullAPI(t)
		api.projectErr = fmt.Errorf("calling %s: %w", endpoint, errors.New("connection refused"))
		handler, logged := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if status != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", status, http.StatusBadGateway)
		}
		assertLoggedOnly(t, "the project page", body, "the Reporting API call failed", endpoint, "connection refused")
		if !strings.Contains(logged.String(), "connection refused") {
			t.Errorf("the log does not carry the wrapped error:\n%s", logged.String())
		}
	})

	t.Run("a full project page", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		wanted := []string{
			"GET /api/v1/projects/" + testProjectID.String(),
			"/relations",
			"/related",
			"from=2026-03-01T00%3A00%3A00Z",
			"to=2026-04-01T00%3A00%3A00Z",
			"ListStatementsForProject",
		}
		for _, want := range wanted {
			if !strings.Contains(body, want) {
				t.Errorf("the footer does not name %q:\n%s", want, body)
			}
		}
		if engine.projectStatementsKey != testKey {
			t.Errorf("the statements were read under %q, want %q", engine.projectStatementsKey, testKey)
		}
		if !strings.Contains(body, "key=os-sim%2Fp-1") {
			t.Error("the statement row does not link to the stored key")
		}
		if !strings.Contains(body, "run="+testRunID.String()) {
			t.Error("the statement row does not link to its run")
		}
		relations := section(t, body, "Relations", "Related projects")
		for _, end := range []uuid.UUID{testSourceID, testTargetID} {
			if !strings.Contains(relations, `<a href="/project?id=`+end.String()+`">`+end.String()+"</a>") {
				t.Errorf("the relations do not link the project %s:\n%s", end, relations)
			}
		}
		if strings.Contains(relations, `<a href="/project?id=`+testProjectID.String()+`">`) {
			t.Errorf("a relation links this project back to the page it is printed on:\n%s", relations)
		}
	})

	t.Run("a relation folds open into the adjustments it carries", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		relations := section(t, body, "Relations", "Related projects")
		for _, want := range []string{
			`<details class="cell"><summary>managed_by</summary>`,
			"<td>discount</td>",
			"<td>reseller end-customer discount</td>",
			`<td class="number">0.150000</td>`,
			"<td>openstack.instance</td>",
			// The relation that carries none is drawn without a fold.
			"<td>infrastructure_tenant</td>",
		} {
			if !strings.Contains(relations, want) {
				t.Errorf("the relations lack %q:\n%s", want, relations)
			}
		}
	})

	t.Run("the relations filter finds a relation by its adjustments", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String()+"&relations.q=kickback")
		relations := section(t, body, "Relations", "Related projects")
		if !strings.Contains(relations, "1 of 2 rows match") || !strings.Contains(relations, ">managed_by</summary>") {
			t.Errorf("the filter does not match a relation on what it grants:\n%s", relations)
		}
	})

	t.Run("an adjustments document the console cannot read is reported in the row", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.relations.Items[1].Metadata = map[string]interface{}{"pricing_adjustments": "not an array"}
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if status != http.StatusOK {
			t.Fatalf("status = %d, want the page anyway", status)
		}
		if !strings.Contains(body, "adjustments unreadable") {
			t.Errorf("the row does not say the document could not be read:\n%s", body)
		}
	})

	t.Run("a period adds up the statements that stand", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		statements := section(t, body, "Statements", "")
		for _, want := range []string{
			// 128.45 of the run that closed the month less the 2.55 the
			// correction credits; the 150.00 that was replaced counts for
			// nothing.
			`<td class="number">125.90 EUR</td>`,
			`<td class="number">3</td>`,
			"<td>finalized</td>",
			`<details class="cell"><summary>2026-03-01T00:00:00Z</summary>`,
			`<tr class="muted">`,
			"<td>superseded, replaced</td>",
			`<a href="/statement?key=os-sim%2Fp-1&amp;run=` + testCorrectionRunID.String() + `">open</a>`,
		} {
			if !strings.Contains(statements, want) {
				t.Errorf("the statements lack %q:\n%s", want, statements)
			}
		}
		if strings.Contains(statements, "150.00 EUR</td>\n<td>") {
			t.Error("the replaced run is counted")
		}
	})

	t.Run("a period whose runs were all replaced is charged nothing", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		for i := range engine.projectStatements {
			engine.projectStatements[i].Status = "superseded"
		}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		statements := section(t, body, "Statements", "")
		if !strings.Contains(statements, "<td>none</td>") || !strings.Contains(statements, ">none</td>") {
			t.Errorf("a period standing at nothing says otherwise:\n%s", statements)
		}
	})

	t.Run("the statements filter finds a period by what it holds", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String()+"&statements.q=correction")
		statements := section(t, body, "Statements", "")
		if !strings.Contains(statements, "1 of 1 row match") ||
			!strings.Contains(statements, "2026-03-01T00:00:00Z") {
			t.Errorf("the filter does not match a period on the statements under it:\n%s", statements)
		}
	})

	t.Run("a partner is shown what every period settles for it", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.project.Platform = "partner"
		api.project.Cloud = "partner"
		api.project.ExternalId = "cloudhouse"
		engine := fullStore(t)
		engine.kickbacks = []store.Kickback{
			{
				RunID: testRunID, PeriodFrom: testPeriod, Kind: "regular", Status: "finalized",
				StatementKey: testKey, Cloud: "os-sim", ProjectID: "p-1", Scope: "all",
				Rate: mustDecimal(t, "0.10"), Base: mustDecimal(t, "593.55"),
				Amount: mustDecimal(t, "59.36"), Currency: "EUR",
			},
			{
				RunID: testCorrectionRunID, PeriodFrom: testPeriod, Kind: "correction", Status: "finalized",
				StatementKey: testKey, Cloud: "os-sim", ProjectID: "p-1", Scope: "all",
				Rate: mustDecimal(t, "0.10"), Base: mustDecimal(t, "-2.55"),
				Amount: mustDecimal(t, "-0.26"), Currency: "EUR",
			},
		}
		handler, _ := serve(t, api, engine, testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if engine.kickbacksBeneficiary != "cloudhouse" {
			t.Errorf("the settlement was read for %q, want the partner", engine.kickbacksBeneficiary)
		}
		kickbacks := section(t, body, "Kickbacks", "Statements")
		for _, want := range []string{
			// 59.36 the run owes less the 0.26 the correction takes back.
			`<td class="number">59.10 EUR</td>`,
			`<td class="number">2</td>`,
			"<td>finalized</td>",
			`<details class="cell"><summary>2026-03-01T00:00:00Z</summary>`,
			"<td>correction</td>",
			`<a href="/statement?key=os-sim%2Fp-1&amp;run=` + testRunID.String() + `">open</a>`,
		} {
			if !strings.Contains(kickbacks, want) {
				t.Errorf("the settlement lacks %q:\n%s", want, kickbacks)
			}
		}
	})

	t.Run("a project that is no partner reads no settlement", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if engine.kickbacksBeneficiary != "" {
			t.Errorf("a project of platform openstack was read as a beneficiary: %q", engine.kickbacksBeneficiary)
		}
		if strings.Contains(body, "<h2>Kickbacks</h2>") {
			t.Error("a project that settles nothing carries a settlement table")
		}
	})

	t.Run("the activity opens on this month", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if !api.summaryFrom.Equal(testPeriod) || !api.summaryTo.Equal(testPeriod.AddDate(0, 1, 0)) {
			t.Errorf("the summary was read over %s to %s, want this month", api.summaryFrom, api.summaryTo)
		}
		for _, want := range []string{
			`name="from" value="2026-03-01T00:00"`,
			`name="to" value="2026-04-01T00:00"`,
			`aria-current="true">this month</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a window is read over what it names", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler,
			"/project?id="+testProjectID.String()+"&from=2026-02-01T00:00&to=2026-02-15T00:00:00Z")
		if !api.summaryFrom.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) ||
			!api.summaryTo.Equal(time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("the summary was read over %s to %s, want the window of the request",
				api.summaryFrom, api.summaryTo)
		}
		for _, want := range []string{
			`name="from" value="2026-02-01T00:00"`,
			`name="to" value="2026-02-15T00:00"`,
			"2026-02-01T00:00:00Z to 2026-02-15T00:00:00Z",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, `aria-current="true">this month</a>`) {
			t.Error("a window of its own is marked as this month")
		}
	})

	t.Run("the window presets carry the project and mark the one in effect", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		id := testProjectID.String()
		_, body, _ := get(t, handler, "/project?id="+id+"&activity.sort=minutes")
		for _, want := range []string{
			`<a href="/project?activity.sort=minutes&amp;from=2026-02-01T00%3A00%3A00Z&amp;id=` + id +
				`&amp;to=2026-03-01T00%3A00%3A00Z">last month</a>`,
			`<input type="hidden" name="id" value="` + id + `">`,
			`<input type="hidden" name="activity.sort" value="minutes">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a resource type folds open into its resources", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if api.resourcesQuery.Cloud != "os-sim" || api.resourcesQuery.ProjectID != "p-1" ||
			api.resourcesQuery.Status != "all" {
			t.Errorf("the resources were read with %+v, want every status of this project", api.resourcesQuery)
		}
		for _, want := range []string{
			`<details class="cell"><summary>instance</summary>`,
			`<a href="/resource?cloud=os-sim&amp;id=vm-1&amp;type=instance">vm-1</a>`,
			`<td class="number">348.00</td>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a page of resources says the folds are not the whole list", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.NextCursor = pointerTo("abc")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		if !strings.Contains(body, "a type may have run resources this list does not name") {
			t.Errorf("a partial list is not said to be one:\n%s", body)
		}

		_, body, _ = get(t, handler, "/resources")
		if strings.Contains(body, "a type may have run resources this list does not name") {
			t.Error("the note is on a page that folds nothing")
		}
	})

	t.Run("a type folds only what lived in the window", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		// vm-1 was created in March, so a February window holds none of it and
		// the row the summary still counts is drawn without a fold.
		_, body, _ := get(t, handler,
			"/project?id="+testProjectID.String()+"&from=2026-02-01T00:00&to=2026-02-15T00:00")
		activity := section(t, body, "What this project ran", "Statements")
		if strings.Contains(activity, ">vm-1</a>") || !strings.Contains(activity, "<td>instance</td>") {
			t.Errorf("a window before the resource existed folds it open:\n%s", activity)
		}
	})

	t.Run("the activity filter finds the type a resource sits in", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String()+"&activity.q=vm-1")
		activity := section(t, body, "What this project ran", "Statements")
		if !strings.Contains(activity, ">instance</summary>") || !strings.Contains(activity, "1 of 1 row match") {
			t.Errorf("the filter does not match a row on the resources under it:\n%s", activity)
		}
	})

	t.Run("half a window and a window that ends before it starts are refused", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		cases := []struct {
			query  string
			reason string
		}{
			{"&from=2026-03-01T00:00", "the parameter to is missing"},
			{"&to=2026-03-01T00:00", "the parameter from is missing"},
			{"&from=2026-03-08T00:00&to=2026-03-02T00:00", "the parameter to is not after from"},
			{"&from=whenever&to=2026-03-02T00:00", "the parameter from is not an instant"},
		}
		for _, tc := range cases {
			status, body, _ := get(t, handler, "/project?id="+testProjectID.String()+tc.query)
			if status != http.StatusBadRequest || !strings.Contains(body, tc.reason) {
				t.Errorf("%s: status = %d, body:\n%s", tc.query, status, body)
			}
		}
	})
}

// section is what one page prints between two of its headings, so an assertion
// about one table reads that table alone and not a link another table drew. from
// is a heading of either level, and an empty one reads from the top of the page,
// which is where a page without headings holds its table. An empty to reads to
// the end of the page, which is where the last section ends.
func section(t *testing.T, body, from, to string) string {
	t.Helper()

	after, found := body, from == ""
	for _, level := range []string{"h2", "h3"} {
		if !found {
			_, after, found = strings.Cut(body, "<"+level+">"+from+"</"+level+">")
		}
	}
	if !found {
		t.Fatalf("the page has no %q heading:\n%s", from, body)
	}
	if to == "" {
		return after
	}
	before, _, found := strings.Cut(after, "<h2>"+to+"</h2>")
	if !found {
		t.Fatalf("the page has no %q heading:\n%s", to, body)
	}
	return before
}

// The markup of a table as every page draws it. Neither a heading nor a cell of
// the tables read with these holds a table of its own, so the first closing tag
// is the one that ends it.
var (
	headingPattern = regexp.MustCompile(`(?s)<th(?: [^>]*)?>(?:<a [^>]*>)?(.*?)(?:</a>)?</th>`)
	rowPattern     = regexp.MustCompile(`(?s)<tr(?: [^>]*)?>(.*?)</tr>`)
	cellPattern    = regexp.MustCompile(`(?s)<td(?: [^>]*)?>(.*?)</td>`)
	spanPattern    = regexp.MustCompile(`<td colspan="(\d+)">`)
)

// firstTable is the first table the page draws under one of its headings: the
// words of its column headings, and the markup of its body.
func firstTable(t *testing.T, body, under string) (headings []string, rows string) {
	t.Helper()

	_, table, found := strings.Cut(section(t, body, under, ""), "<table>")
	if !found {
		t.Fatalf("the page draws no table under %q:\n%s", under, body)
	}
	table, _, _ = strings.Cut(table, "</table>")
	head, rows, found := strings.Cut(table, "</thead>")
	if !found {
		t.Fatalf("the table under %q has no head:\n%s", under, table)
	}
	for _, match := range headingPattern.FindAllStringSubmatch(head, -1) {
		headings = append(headings, match[1])
	}
	return headings, rows
}

// cellsUnder is what the first table under one heading of the page prints in
// one column: a cell per row, in the order of the rows and as the page spells
// it, markup included. A row with more or fewer cells than the table has
// columns fails the test, because its values stand under the wrong names.
func cellsUnder(t *testing.T, body, under, columnHeading string) []string {
	t.Helper()

	headings, rows := firstTable(t, body, under)
	index := slices.Index(headings, columnHeading)
	if index < 0 {
		t.Fatalf("the table under %q has the columns %q, want one named %q", under, headings, columnHeading)
	}
	var cells []string
	for _, row := range rowPattern.FindAllStringSubmatch(rows, -1) {
		drawn := cellPattern.FindAllStringSubmatch(row[1], -1)
		if len(drawn) != len(headings) {
			t.Fatalf("a row under %q has %d cells, want one for each of %q:\n%s", under, len(drawn), headings, row[1])
		}
		cells = append(cells, drawn[index][1])
	}
	return cells
}

// assertApplications asks for a page and checks which applications the first
// table under one of its headings prints, row by row, and that each stands in a
// cell of the class the stylesheet lets a long name break in.
func assertApplications(t *testing.T, handler http.Handler, path, under string, want ...string) {
	t.Helper()

	status, body, _ := get(t, handler, path)
	if status != http.StatusOK {
		t.Fatalf("status of %s = %d, want %d:\n%s", path, status, http.StatusOK, body)
	}
	if got := cellsUnder(t, body, under, "application"); !slices.Equal(got, want) {
		t.Errorf("%s prints the applications %q, want %q", path, got, want)
	}
	_, rows := firstTable(t, body, under)
	if got := strings.Count(rows, `<td class="application">`); got != len(want) {
		t.Errorf("%s draws %d cells of the class application, want %d", path, got, len(want))
	}
}

// assertEmptiedRow asks for a page whose filter leaves the first table under
// one of its headings without a row, and checks that the row which says so
// spans every column the table has.
func assertEmptiedRow(t *testing.T, handler http.Handler, path, under string) {
	t.Helper()

	_, body, _ := get(t, handler, path)
	headings, rows := firstTable(t, body, under)
	if !strings.Contains(rows, "no row matches the filter") {
		t.Fatalf("the filter of %s left rows behind:\n%s", path, rows)
	}
	span := spanPattern.FindStringSubmatch(rows)
	if span == nil {
		t.Fatalf("the emptied row of %s spans no columns:\n%s", path, rows)
	}
	if want := strconv.Itoa(len(headings)); span[1] != want {
		t.Errorf("the emptied row of %s spans %s columns, want the table's %s", path, span[1], want)
	}
}

// An application is the value of a tag a tenant writes, so it can hold markup.
// markedApplication is such a value, and escapedApplication is the text a page
// has to print for it.
const (
	markedApplication  = "<script>alert(1)</script>"
	escapedApplication = "&lt;script&gt;alert(1)&lt;/script&gt;"
)

// The two member_of relations of the meta-project world: one valid all of
// March, and one opened in the middle of it, which only the read at the end of
// the month finds.
var (
	testMemberRelationID     = uuid.MustParse("99999999-9999-4999-8999-999999999999")
	testLateMemberRelationID = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
)

// The instants the membership of a month is read at, as the client sends them
// and the fake API keys its answers: the first instant and the last
// microsecond of March and of April.
const (
	marchFirst = "2026-03-01T00:00:00Z"
	marchLast  = "2026-03-31T23:59:59.999999Z"
	aprilFirst = "2026-04-01T00:00:00Z"
	aprilLast  = "2026-04-30T23:59:59.999999Z"
)

// metaProjectAPI is the Reporting API of the meta-project acme, whose members
// p-1 and p-2 are billed on statements of their own: p-1 is a member all of
// March, p-2 from the middle of it.
func metaProjectAPI(t *testing.T) *fakeAPI {
	t.Helper()

	api := fullAPI(t)
	api.project = httpapi.Project{
		Id:         testProjectID,
		Cloud:      "meta",
		ExternalId: "acme",
		Platform:   "meta",
		Name:       pointerTo("acme"),
		Metadata:   map[string]interface{}{},
		CreatedAt:  testPeriod,
	}

	opened := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
	member := httpapi.Relation{
		Id: testMemberRelationID, RelationType: "member_of", SourceId: testSourceID, TargetId: testProjectID,
		ValidFrom: testPeriod, Metadata: map[string]interface{}{}, CreatedAt: testPeriod,
	}
	late := httpapi.Relation{
		Id: testLateMemberRelationID, RelationType: "member_of", SourceId: testTargetID, TargetId: testProjectID,
		ValidFrom: opened, Metadata: map[string]interface{}{}, CreatedAt: opened,
	}
	api.memberships = map[string][]httpapi.Relation{
		marchFirst: {member},
		marchLast:  {late, member},
	}
	api.members = map[uuid.UUID]httpapi.Project{
		testSourceID: {
			Id: testSourceID, Cloud: "os-sim", ExternalId: "p-1", Platform: "openstack",
			Metadata: map[string]interface{}{}, CreatedAt: testPeriod,
		},
		testTargetID: {
			Id: testTargetID, Cloud: "os-sim", ExternalId: "p-2", Platform: "openstack",
			Metadata: map[string]interface{}{}, CreatedAt: testPeriod,
		},
	}
	return api
}

// metaProjectStore is the engine side of that world: March, closed by
// testRunID, which billed p-1, p-2 and p-3, a project that is no member, and
// the correction booked against it, which credits p-1. The failed and the
// superseded run of the month stay among its runs.
func metaProjectStore(t *testing.T) *fakeStore {
	t.Helper()

	engine := fullStore(t)
	engine.periods = []store.Period{{
		From:           testPeriod,
		To:             testPeriod.AddDate(0, 1, 0),
		Status:         "finalized",
		FinalizedRunID: testRunID,
		FinalizedAt:    time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC),
	}}
	engine.projectStatements = nil
	engine.runExports = map[uuid.UUID]export.Run{
		testRunID: billedRun(t, testRunID, "regular",
			billedLine{"os-sim/p-1", "128.45", "EUR"},
			billedLine{"os-sim/p-2", "64.00", "EUR"},
			billedLine{"os-sim/p-3", "10.00", "EUR"}),
		testCorrectionRunID: billedRun(t, testCorrectionRunID, "correction",
			billedLine{"os-sim/p-1", "-2.55", "EUR"}),
	}
	return engine
}

// billedLine is one statement of a run's export as the rollup reads it: the key
// it is stored under, its total and its currency.
type billedLine struct{ key, total, currency string }

// billedRun is the export of one finalized March run holding the statements
// given.
func billedRun(t *testing.T, id uuid.UUID, kind string, lines ...billedLine) export.Run {
	t.Helper()

	run := export.Run{
		ID:         id,
		Kind:       kind,
		Status:     "finalized",
		PeriodFrom: testPeriod,
		PeriodTo:   testPeriod.AddDate(0, 1, 0),
	}
	for _, line := range lines {
		run.Statements = append(run.Statements, statements.Statement{
			Key: line.key, Total: mustDecimal(t, line.total), Currency: line.currency,
		})
	}
	return run
}

// servedRollup serves one page of the console and hands back the whole page and
// what its rollup section prints, failing the test on any status but 200.
func servedRollup(t *testing.T, api API, engine Store, path string) (body, rollup string) {
	t.Helper()

	handler, _ := serve(t, api, engine, testNow)
	status, body, _ := get(t, handler, path)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
	}
	return body, section(t, body, "Rollup", "Statements")
}

// TestMetaProjectRollup pins what a meta-project's page shows of its members:
// one row per period, summed by the engine's own rollup over the runs that
// stand, with the membership read at the first and the last instant of the
// period.
func TestMetaProjectRollup(t *testing.T) {
	t.Parallel()

	page := "/project?id=" + testProjectID.String()
	noMember := "no run has billed a member of this meta-project"

	t.Run("a period sums what the runs that stand billed its members", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		for _, want := range []string{
			`<details class="cell"><summary>2026-03-01T00:00:00Z</summary>`,
			"<td>finalized</td>",
			`<td class="number">2</td>`,
			// The 128.45 and 64.00 the regular run billed p-1 and p-2, less the
			// 2.55 the correction credits p-1.
			`<td class="number">189.90 EUR</td>`,
		} {
			if !strings.Contains(rollup, want) {
				t.Errorf("the rollup lacks %q:\n%s", want, rollup)
			}
		}
	})

	t.Run("a period folds open into every member of every run", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		for _, want := range []string{
			`<a href="/project?cloud=os-sim&amp;external_id=p-1">p-1</a>`,
			`<a href="/project?cloud=os-sim&amp;external_id=p-2">p-2</a>`,
			`<a href="/statement?key=os-sim%2Fp-1&amp;run=` + testRunID.String() + `">open</a>`,
			`<a href="/statement?key=os-sim%2Fp-2&amp;run=` + testRunID.String() + `">open</a>`,
			`<a href="/statement?key=os-sim%2Fp-1&amp;run=` + testCorrectionRunID.String() + `">open</a>`,
			"<td>regular</td>",
			"<td>correction</td>",
			`<td class="number">128.45 EUR</td>`,
			`<td class="number">64.00 EUR</td>`,
			`<td class="number">-2.55 EUR</td>`,
		} {
			if !strings.Contains(rollup, want) {
				t.Errorf("the rollup lacks %q:\n%s", want, rollup)
			}
		}
		if got := strings.Count(rollup, ">open</a>"); got != 3 {
			t.Errorf("the period folds open into %d member rows, want 3:\n%s", got, rollup)
		}
		if strings.Contains(rollup, "p-3") {
			t.Errorf("a project that is no member is summed:\n%s", rollup)
		}
	})

	t.Run("the membership is read at the first and the last instant of the period", func(t *testing.T) {
		t.Parallel()

		api := metaProjectAPI(t)
		servedRollup(t, api, metaProjectStore(t), page)

		want := []reporting.RelationsQuery{
			{},
			{Direction: "incoming", RelationType: "member_of", At: testPeriod},
			{
				Direction:    "incoming",
				RelationType: "member_of",
				At:           time.Date(2026, 3, 31, 23, 59, 59, 999999000, time.UTC),
			},
		}
		if len(api.relationsQueries) != len(want) {
			t.Fatalf("the page made %d relation reads, want %d: %+v",
				len(api.relationsQueries), len(want), api.relationsQueries)
		}
		for i, got := range api.relationsQueries {
			if got.Direction != want[i].Direction || got.RelationType != want[i].RelationType ||
				!got.At.Equal(want[i].At) {
				t.Errorf("relation read %d = %+v, want %+v", i, got, want[i])
			}
		}
	})

	t.Run("a member both instants read is counted once per run", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		if got := strings.Count(rollup, ">p-1</a>"); got != 2 {
			t.Errorf("p-1 is listed %d times, want once under each of the two runs:\n%s", got, rollup)
		}
	})

	t.Run("a member only the last instant reads is counted", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		if !strings.Contains(rollup, ">p-2</a>") || !strings.Contains(rollup, `<td class="number">64.00 EUR</td>`) {
			t.Errorf("the member of the second half of the month is missing:\n%s", rollup)
		}
	})

	t.Run("only the runs that stand are loaded", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		servedRollup(t, metaProjectAPI(t), engine, page)
		if got, want := fmt.Sprint(engine.runExportsAsked), fmt.Sprint([]uuid.UUID{testRunID, testCorrectionRunID}); got != want {
			t.Errorf("the exports of %s were loaded, want %s", got, want)
		}
	})

	t.Run("the panel names every read the rollup made", func(t *testing.T) {
		t.Parallel()

		body, _ := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		for _, want := range []string{
			"relation_type=member_of",
			"at=2026-03-31T23%3A59%3A59.999999Z",
			"GET /api/v1/projects/" + testSourceID.String(),
			"ListPeriods",
			"ListRunsForPeriod",
			"LoadRunExport",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the panel does not name %q:\n%s", want, body)
			}
		}
	})

	t.Run("the page says what the membership read misses", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		if !strings.Contains(rollup, "a membership that began and ended inside a period is not counted here") {
			t.Errorf("the rollup does not say what it misses:\n%s", rollup)
		}
	})

	t.Run("the filter finds a period by the members under it", func(t *testing.T) {
		t.Parallel()

		_, rollup := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page+"&rollup.q=p-2")
		if !strings.Contains(rollup, "1 of 1 row match") {
			t.Errorf("the filter does not match a period on a member under it:\n%s", rollup)
		}
		_, rollup = servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page+"&rollup.q=nomatch")
		if !strings.Contains(rollup, "no row matches the filter") {
			t.Errorf("the emptied table does not say so:\n%s", rollup)
		}
	})

	t.Run("every table carries its form and no script is loaded", func(t *testing.T) {
		t.Parallel()

		body, _ := servedRollup(t, metaProjectAPI(t), metaProjectStore(t), page)
		if tables, forms := strings.Count(body, "<table>"), strings.Count(body, `<form class="tools"`); tables != forms {
			t.Errorf("%d tables and %d filter forms", tables, forms)
		}
		if strings.Contains(body, "<script") {
			t.Error("the page carries a script element")
		}
	})

	t.Run("no billing period reads no membership", func(t *testing.T) {
		t.Parallel()

		api, engine := metaProjectAPI(t), metaProjectStore(t)
		engine.periods = nil
		_, rollup := servedRollup(t, api, engine, page)
		if !strings.Contains(rollup, noMember) {
			t.Errorf("an empty rollup does not say so:\n%s", rollup)
		}
		if len(api.relationsQueries) != 1 || api.relationsQueries[0] != (reporting.RelationsQuery{}) {
			t.Errorf("the page read the relations %+v, want the relations table's read alone", api.relationsQueries)
		}
		if len(engine.runExportsAsked) != 0 {
			t.Errorf("the exports of %v were loaded, want none", engine.runExportsAsked)
		}
	})

	t.Run("a membership neither instant reads leaves the runs unread", func(t *testing.T) {
		t.Parallel()

		api, engine := metaProjectAPI(t), metaProjectStore(t)
		api.memberships = nil
		_, rollup := servedRollup(t, api, engine, page)
		if !strings.Contains(rollup, noMember) {
			t.Errorf("an empty rollup does not say so:\n%s", rollup)
		}
		if len(engine.periodAsked) != 0 || len(engine.runExportsAsked) != 0 {
			t.Errorf("the runs of %v and the exports of %v were read, want none",
				engine.periodAsked, engine.runExportsAsked)
		}
	})

	t.Run("a month no relation reaches is read no further", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		april := testPeriod.AddDate(0, 1, 0)
		engine.periods = append([]store.Period{{From: april, To: april.AddDate(0, 1, 0), Status: "open"}},
			engine.periods...)
		_, rollup := servedRollup(t, metaProjectAPI(t), engine, page)
		if len(engine.periodAsked) != 1 || !engine.periodAsked[0].Equal(testPeriod) {
			t.Errorf("the runs of %v were read, want those of March alone", engine.periodAsked)
		}
		if !strings.Contains(rollup, "<summary>2026-03-01T00:00:00Z</summary>") ||
			strings.Contains(rollup, "2026-04-01T00:00:00Z") {
			t.Errorf("the rollup does not hold March alone:\n%s", rollup)
		}
	})

	t.Run("the periods are listed oldest first", func(t *testing.T) {
		t.Parallel()

		api, engine := metaProjectAPI(t), metaProjectStore(t)
		april := testPeriod.AddDate(0, 1, 0)
		engine.periods = append([]store.Period{{From: april, To: april.AddDate(0, 1, 0), Status: "open"}},
			engine.periods...)
		api.memberships[aprilFirst] = api.memberships[marchFirst]
		api.memberships[aprilLast] = api.memberships[marchLast]
		_, rollup := servedRollup(t, api, engine, page)
		march := strings.Index(rollup, "<summary>2026-03-01T00:00:00Z</summary>")
		later := strings.Index(rollup, "<summary>2026-04-01T00:00:00Z</summary>")
		if march < 0 || later < 0 || march > later {
			t.Errorf("March does not come before April:\n%s", rollup)
		}
	})

	t.Run("a period whose runs all stopped standing has no row", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		for i := range engine.periodRuns {
			if engine.periodRuns[i].Status != "failed" {
				engine.periodRuns[i].Status = "superseded"
			}
		}
		body, rollup := servedRollup(t, metaProjectAPI(t), engine, page)
		if !strings.Contains(rollup, noMember) {
			t.Errorf("a period standing at nothing has a row:\n%s", rollup)
		}
		if strings.Contains(body, "GET /api/v1/projects/"+testSourceID.String()) {
			t.Error("a member was read for a period no run stands in")
		}
		if len(engine.runExportsAsked) != 0 {
			t.Errorf("the exports of %v were loaded, want none", engine.runExportsAsked)
		}
	})

	t.Run("a run that billed no member adds nothing", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		engine.runExports[testCorrectionRunID] = billedRun(t, testCorrectionRunID, "correction",
			billedLine{"os-sim/p-3", "-2.55", "EUR"})
		_, rollup := servedRollup(t, metaProjectAPI(t), engine, page)
		if !strings.Contains(rollup, `<td class="number">192.45 EUR</td>`) {
			t.Errorf("the correction of a project that is no member moved the group:\n%s", rollup)
		}
		if got := strings.Count(rollup, ">open</a>"); got != 2 {
			t.Errorf("the period folds open into %d member rows, want 2:\n%s", got, rollup)
		}
	})

	t.Run("a project that is no meta-project reads no rollup", func(t *testing.T) {
		t.Parallel()

		partner := fullAPI(t)
		partner.project.Platform, partner.project.Cloud, partner.project.ExternalId = "partner", "partner", "cloudhouse"
		for _, api := range []*fakeAPI{fullAPI(t), partner} {
			engine := fullStore(t)
			handler, _ := serve(t, api, engine, testNow)
			status, body, _ := get(t, handler, page)
			if status != http.StatusOK {
				t.Fatalf("%s: status = %d, want %d", api.project.Platform, status, http.StatusOK)
			}
			if strings.Contains(body, "<h2>Rollup</h2>") || strings.Contains(body, "ListPeriods") {
				t.Errorf("%s: the page reads a rollup", api.project.Platform)
			}
			if len(api.relationsQueries) != 1 || api.relationsQueries[0] != (reporting.RelationsQuery{}) {
				t.Errorf("%s: the page read the relations %+v, want the relations table's read alone",
					api.project.Platform, api.relationsQueries)
			}
			if len(engine.runExportsAsked) != 0 {
				t.Errorf("%s: the exports of %v were loaded, want none", api.project.Platform, engine.runExportsAsked)
			}
		}
	})

	t.Run("a read the rollup cannot make fails the page", func(t *testing.T) {
		t.Parallel()

		refused := errors.New("connection refused")
		endpoint := "http://127.0.0.1:1/api/v1/projects/"
		cases := []struct {
			name    string
			fail    func(api *fakeAPI, engine *fakeStore)
			status  int
			heading string
			logged  string
			wants   []string
		}{
			{
				name:    "the billing periods",
				fail:    func(_ *fakeAPI, engine *fakeStore) { engine.periodsErr = errors.New("ListPeriods: connection refused") },
				status:  http.StatusServiceUnavailable,
				heading: "the engine database could not be read",
				logged:  "ListPeriods: connection refused",
			},
			{
				name: "the membership",
				fail: func(api *fakeAPI, _ *fakeStore) {
					api.membershipsErr = fmt.Errorf("calling %s: %w", endpoint+testProjectID.String()+"/relations", refused)
				},
				status:  http.StatusBadGateway,
				heading: "the Reporting API call failed",
				logged:  "connection refused",
				wants:   []string{"relation_type=member_of"},
			},
			{
				name: "a member project",
				fail: func(api *fakeAPI, _ *fakeStore) {
					api.memberErr = fmt.Errorf("calling %s: %w", endpoint+testSourceID.String(), refused)
				},
				status:  http.StatusBadGateway,
				heading: "the Reporting API call failed",
				logged:  "connection refused",
				wants:   []string{"GET /api/v1/projects/" + testSourceID.String()},
			},
			{
				name: "the runs of the period",
				fail: func(_ *fakeAPI, engine *fakeStore) {
					engine.periodRunsErr = errors.New("ListRunsForPeriod: connection refused")
				},
				status:  http.StatusServiceUnavailable,
				heading: "the engine database could not be read",
				logged:  "ListRunsForPeriod: connection refused",
			},
			{
				name: "the export of a run",
				fail: func(_ *fakeAPI, engine *fakeStore) {
					engine.runExportErrs = map[uuid.UUID]error{testRunID: errors.New("LoadRunExport: connection refused")}
				},
				status:  http.StatusServiceUnavailable,
				heading: "the engine database could not be read",
				logged:  "LoadRunExport: connection refused",
			},
		}
		for _, tc := range cases {
			api, engine := metaProjectAPI(t), metaProjectStore(t)
			tc.fail(api, engine)
			handler, logged := serve(t, api, engine, testNow)

			status, body, _ := get(t, handler, page)
			if status != tc.status {
				t.Errorf("%s: status = %d, want %d:\n%s", tc.name, status, tc.status, body)
			}
			for _, want := range tc.wants {
				if !strings.Contains(body, want) {
					t.Errorf("%s: the page does not name %q:\n%s", tc.name, want, body)
				}
			}
			assertLoggedOnly(t, tc.name, body, tc.heading, tc.logged)
			if !strings.Contains(logged.String(), tc.logged) {
				t.Errorf("%s: the log does not carry %q:\n%s", tc.name, tc.logged, logged.String())
			}
		}
	})

	t.Run("a run that stopped standing is left out", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		engine.runExportErrs = map[uuid.UUID]error{
			testCorrectionRunID: fmt.Errorf("LoadRunExport: %w: run %s is superseded",
				export.ErrRunNotExportable, testCorrectionRunID),
		}
		_, rollup := servedRollup(t, metaProjectAPI(t), engine, page)
		if !strings.Contains(rollup, `<td class="number">192.45 EUR</td>`) {
			t.Errorf("the run that stopped standing is counted:\n%s", rollup)
		}
	})

	t.Run("the engine's refusal stands in place of the table", func(t *testing.T) {
		t.Parallel()

		engine := metaProjectStore(t)
		engine.runExports[testRunID] = billedRun(t, testRunID, "regular",
			billedLine{"os-sim/p-1", "128.45", "EUR"},
			billedLine{"os-sim/p-2", "64.00", "USD"})
		_, rollup := servedRollup(t, metaProjectAPI(t), engine, page)
		want := "the engine refuses the rollup of run " + testRunID.String() +
			": the rollup of meta/acme holds statements in EUR and in USD"
		if !strings.Contains(rollup, want) {
			t.Errorf("the rollup does not carry the refusal %q:\n%s", want, rollup)
		}
		if strings.Contains(rollup, "<table") {
			t.Errorf("a refused rollup draws a table:\n%s", rollup)
		}
		if !strings.Contains(rollup, "is not counted here") {
			t.Errorf("a refused rollup drops the membership note:\n%s", rollup)
		}
	})
}

func TestPricingPage(t *testing.T) {
	t.Parallel()

	handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

	status, body, _ := get(t, handler, "/pricing")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if !strings.Contains(body, "ListPricingModels") {
		t.Error("the footer does not name the query the page read")
	}
	if strings.Contains(body, kindAPI) {
		t.Error("the page claims to have read the Reporting API")
	}
}

// movedUsageStore is the engine of a correction that moved 0.72 of the vcpus of
// vm-1 from the application shop to another one, and 0.04 of the ram of the
// same instance under no application. The rows come in the order the store reads
// them in, by dimension and then by application.
func movedUsageStore(t *testing.T, to string) *fakeStore {
	t.Helper()

	delta := func(dimension, application, old, current, difference string) store.Delta {
		return store.Delta{
			Cloud: "os-sim", Platform: "openstack", ResourceType: "instance", ResourceID: "vm-1",
			ProjectID: "p-1", Dimension: dimension, Application: application,
			OldAmount: mustDecimal(t, old), NewAmount: mustDecimal(t, current),
			Delta: mustDecimal(t, difference), Currency: "EUR",
		}
	}
	engine := fullStore(t)
	engine.deltas = []store.Delta{
		delta("ram_gb", "untagged", "0.96", "1.00", "0.04"),
		delta("vcpus", to, "0.00", "0.72", "0.72"),
		delta("vcpus", "shop", "1.92", "1.20", "-0.72"),
	}
	return engine
}

func TestRunPage(t *testing.T) {
	t.Parallel()

	t.Run("no such run", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runErr = fmt.Errorf("GetRun: %w", pgx.ErrNoRows)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusNotFound, body)
		}
	})

	t.Run("a run that billed nothing", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statements = nil
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if !strings.Contains(body, "this run produced no statement") {
			t.Error("the page does not say that the run billed nothing")
		}
	})

	t.Run("a run that moved nothing", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.deltas = nil
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if strings.Contains(body, "What this run moved") {
			t.Error("the page holds the corrections heading with nothing under it")
		}
	})

	t.Run("a correction run", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if !strings.Contains(body, "What this run moved") {
			t.Error("the page drops the corrections heading")
		}
		for _, want := range []string{"vcpus", "1.92", "2.88", "0.96"} {
			if !strings.Contains(body, want) {
				t.Errorf("the corrections table does not carry %q", want)
			}
		}
		if got := cellsUnder(t, body, "What this run moved", "application"); !slices.Equal(got, []string{"shop"}) {
			t.Errorf("the corrections table prints the applications %q, want shop", got)
		}
	})

	t.Run("a correction that moved usage between two applications", func(t *testing.T) {
		t.Parallel()

		runPath := "/run?id=" + testRunID.String()
		handler, _ := serve(t, fullAPI(t), movedUsageStore(t, "billing"), testNow)

		_, body, _ := get(t, handler, runPath)
		// The two vcpus rows agree in every column but the application and the
		// amounts, so the application is what says which of them is the credit.
		for heading, want := range map[string][]string{
			"dimension":   {"ram_gb", "vcpus", "vcpus"},
			"resource":    {"vm-1", "vm-1", "vm-1"},
			"application": {"untagged", "billing", "shop"},
			"old":         {"0.96", "0.00", "1.92"},
			"new":         {"1.00", "0.72", "1.20"},
			"delta":       {"0.04 EUR", "0.72 EUR", "-0.72 EUR"},
		} {
			if got := cellsUnder(t, body, "What this run moved", heading); !slices.Equal(got, want) {
				t.Errorf("the column %s prints %q, want %q", heading, got, want)
			}
		}
		want := `<th><a href="/run?deltas.sort=application&amp;id=` + testRunID.String() + `">application</a></th>`
		if !strings.Contains(body, want) {
			t.Errorf("the table cannot be sorted by the application, want %q:\n%s", want, body)
		}

		assertApplications(t, handler, runPath+"&deltas.sort=application", "What this run moved",
			"billing", "shop", "untagged")
		assertApplications(t, handler, runPath+"&deltas.sort=-application", "What this run moved",
			"untagged", "shop", "billing")
		assertApplications(t, handler, runPath+"&deltas.q=billing", "What this run moved", "billing")
		assertApplications(t, handler, runPath+"&deltas.q=untagged", "What this run moved", "untagged")
		assertEmptiedRow(t, handler, runPath+"&deltas.q=nomatch", "What this run moved")
	})

	t.Run("an application with markup in it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), movedUsageStore(t, markedApplication), testNow)

		runPath := "/run?id=" + testRunID.String()
		_, body, _ := get(t, handler, runPath)
		if strings.Contains(body, "<script") {
			t.Errorf("the page carries the application as markup:\n%s", body)
		}
		assertApplications(t, handler, runPath, "What this run moved", "untagged", escapedApplication, "shop")
	})

	t.Run("the statements cannot be read", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statementsErr = fmt.Errorf("ListStatements: %w", errors.New("connection refused"))
		handler, logged := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", status, http.StatusServiceUnavailable)
		}
		if !strings.Contains(body, "ListStatements") {
			t.Errorf("the page does not name the query that failed:\n%s", body)
		}
		if !strings.Contains(logged.String(), "ListStatements: connection refused") {
			t.Errorf("the log does not carry the wrapped error:\n%s", logged.String())
		}
	})

	t.Run("a run whose totals are all zero", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statements = []store.StatementRow{
			{Key: testKey, Total: decimal.Zero, Currency: "EUR"},
			{Key: "os-sim/p-2", Total: decimal.Zero, Currency: "EUR"},
		}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/run?id="+testRunID.String())
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		widths := regexp.MustCompile(`<rect[^>]*width="(\d+)"`).FindAllStringSubmatch(body, -1)
		if len(widths) != 2 {
			t.Fatalf("the page draws %d bars, want 2", len(widths))
		}
		for _, width := range widths {
			if width[1] != "0" {
				t.Errorf("a bar of a zero total is %s wide, want 0", width[1])
			}
		}
	})
}

func TestPeriodPage(t *testing.T) {
	t.Parallel()

	const periodPath = "/period?month=2026-03"

	t.Run("a finalized month", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, periodPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<title>tally console: Billing period 2026-03</title>",
			"<dt>status</dt><dd>finalized</dd>",
			"<dt>finalized at</dt><dd>2026-04-05T00:00:00Z</dd>",
			`<dt>finalized by</dt><dd><a href="/run?id=` + testRunID.String() + `">`,
			"<dt>billed</dt><dd>189.90 EUR</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
		// The failed run billed nothing and the superseded one was replaced, so
		// neither is added up: 192.45 and -2.55 are, and 150.00 is not.
		if strings.Contains(body, "339.90") {
			t.Error("the page adds the superseded run up as well")
		}
	})

	t.Run("every run of the month in the order it started", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, periodPath)
		runs := section(t, body, "Runs", "Where this page came from")
		last := -1
		for _, id := range []uuid.UUID{testFailedRunID, testSupersededRunID, testRunID, testCorrectionRunID} {
			at := strings.Index(runs, `<a href="/run?id=`+id.String()+`"><code>`+id.String()+`</code></a>`)
			if at < 0 {
				t.Fatalf("the run table does not link the run %s:\n%s", id, runs)
			}
			if at < last {
				t.Errorf("the run %s is listed before the run that started ahead of it", id)
			}
			last = at
		}
		if got := strings.Count(body, `<tr class="muted">`); got != 2 {
			t.Errorf("the page mutes %d rows, want the failed and the superseded run", got)
		}
		if got := strings.Count(body, "counts for nothing"); got != 2 {
			t.Errorf("the page says %d times that a run counts for nothing, want 2", got)
		}
		for _, want := range []string{"150.00 EUR", "192.45 EUR", "-2.55 EUR"} {
			if !strings.Contains(runs, want) {
				t.Errorf("the run table does not carry %q", want)
			}
		}
		failed := periodRunOf(t, runs, testFailedRunID)
		if !strings.Contains(failed, "<td>none</td>") || !strings.Contains(failed, `<td class="number">none</td>`) {
			t.Errorf("the failed run does not print none as its completion and as its total:\n%s", failed)
		}
	})

	t.Run("a month billed in two currencies", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runTotals = append(engine.runTotals,
			store.RunTotal{RunID: testRunID, Currency: "USD", Statements: 1, Total: mustDecimal(t, "10.00")})
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, periodPath)
		if !strings.Contains(body, "<dt>billed</dt><dd>189.90 EUR + 10.00 USD</dd>") {
			t.Errorf("the head does not add each currency up on its own:\n%s", body)
		}
		regular := periodRunOf(t, section(t, body, "Runs", "Where this page came from"), testRunID)
		if !strings.Contains(regular, "192.45 EUR + 10.00 USD") || !strings.Contains(regular, `<td class="number">3</td>`) {
			t.Errorf("the regular run does not carry both currencies and three statements:\n%s", regular)
		}
	})

	t.Run("a total whose run the listing does not hold", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runTotals = append(engine.runTotals, store.RunTotal{
			RunID:      uuid.MustParse("99999999-9999-4999-8999-999999999999"),
			Currency:   "EUR",
			Statements: 1,
			Total:      mustDecimal(t, "1000.00"),
		})
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, periodPath)
		if !strings.Contains(body, "<dt>billed</dt><dd>189.90 EUR</dd>") {
			t.Errorf("a total of a run the page does not show changed what the month bills:\n%s", body)
		}
	})

	t.Run("an open month", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.period = store.Period{From: testPeriod, To: testPeriod.AddDate(0, 1, 0), Status: "open"}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, periodPath)
		for _, want := range []string{"<dt>finalized at</dt><dd>none</dd>", "<dt>finalized by</dt><dd>none</dd>"} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
	})

	t.Run("a month without a run", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.periodRuns, engine.runTotals = nil, nil
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, periodPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		for _, want := range []string{"no run has been recorded for this period", "<dt>billed</dt><dd>none</dd>"} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "<table>") {
			t.Error("the page draws a run table with nothing in it")
		}
	})

	t.Run("a month whose every run was replaced", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.periodRuns = []store.Run{engine.periodRuns[1]}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, periodPath)
		if !strings.Contains(body, "<dt>billed</dt><dd>none</dd>") {
			t.Errorf("a month whose runs were all replaced bills something:\n%s", body)
		}
		if got := strings.Count(body, `<tr class="muted">`); got != 1 {
			t.Errorf("the page mutes %d rows, want the superseded run", got)
		}
	})

	t.Run("the run table filters", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, periodPath+"&runs.q=correction")
		if !strings.Contains(body, "1 of 4 rows match") {
			t.Errorf("the filter does not say what matched:\n%s", body)
		}
	})

	t.Run("no such month", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.periodErr = fmt.Errorf("GetPeriod: %w", pgx.ErrNoRows)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		if status, body, _ := get(t, handler, periodPath); status != http.StatusNotFound {
			t.Errorf("status = %d, want %d:\n%s", status, http.StatusNotFound, body)
		}
	})

	t.Run("a read that fails", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			query string
			set   func(f *fakeStore, err error)
		}{
			{query: "GetPeriod", set: func(f *fakeStore, err error) { f.periodErr = err }},
			{query: "ListRunsForPeriod", set: func(f *fakeStore, err error) { f.periodRunsErr = err }},
			{query: "ListRunTotalsForPeriod", set: func(f *fakeStore, err error) { f.runTotalsErr = err }},
		}
		for _, c := range cases {
			engine := fullStore(t)
			c.set(engine, fmt.Errorf("%s: %w", c.query, errors.New("connection refused")))
			handler, _ := serve(t, fullAPI(t), engine, testNow)

			status, body, _ := get(t, handler, periodPath)
			if status != http.StatusServiceUnavailable {
				t.Errorf("%s: status = %d, want %d", c.query, status, http.StatusServiceUnavailable)
			}
			if !strings.Contains(body, c.query) {
				t.Errorf("%s: the page does not name the read that failed:\n%s", c.query, body)
			}
		}
	})

	t.Run("three reads in the footer", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, periodPath)
		if got := strings.Count(body, "<li><span>"); got != 3 {
			t.Errorf("the footer lists %d reads, want 3:\n%s", got, body)
		}
		for _, want := range []string{"GetPeriod", "ListRunsForPeriod", "ListRunTotalsForPeriod"} {
			if !strings.Contains(body, want) {
				t.Errorf("the footer does not name %q", want)
			}
		}
		if len(engine.periodAsked) != 3 {
			t.Fatalf("the page asked for %d months, want 3", len(engine.periodAsked))
		}
		for _, asked := range engine.periodAsked {
			if !asked.Equal(testPeriod) {
				t.Errorf("the page asked for %s, want %s", stamp(asked), stamp(testPeriod))
			}
		}
	})

	t.Run("a month the page cannot read", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		for _, month := range []string{"2026-13", "2026-3", "july"} {
			status, body, _ := get(t, handler, "/period?month="+month)
			if status != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want %d", month, status, http.StatusBadRequest)
			}
			if !strings.Contains(body, "the parameter month is not a YYYY-MM month") {
				t.Errorf("%s: the page does not say what is wrong with the month:\n%s", month, body)
			}
		}
	})
}

// periodRunOf is the row the run table of a period page draws for one run,
// from the link to the run to the end of the row.
func periodRunOf(t *testing.T, runs string, id uuid.UUID) string {
	t.Helper()

	start := strings.Index(runs, `<a href="/run?id=`+id.String()+`">`)
	if start < 0 {
		t.Fatalf("the run table holds no row of %s:\n%s", id, runs)
	}
	end := strings.Index(runs[start:], "</tr>")
	if end < 0 {
		t.Fatalf("the row of %s does not end:\n%s", id, runs)
	}
	return runs[start : start+end]
}

func TestStatementPage(t *testing.T) {
	t.Parallel()

	statementPath := "/statement?run=" + testRunID.String() + "&key=" + url.QueryEscape(testKey)

	t.Run("no such statement", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statementErr = fmt.Errorf("GetStatement: %w", pgx.ErrNoRows)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, _, _ := get(t, handler, statementPath)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", status, http.StatusNotFound)
		}
	})

	t.Run("a document that is no statement", func(t *testing.T) {
		t.Parallel()

		for _, document := range []string{`{}`, `{"currency":"EUR"}`, `not json at all`} {
			engine := fullStore(t)
			engine.statement = store.Statement{Document: []byte(document), Currency: "EUR"}
			handler, logged := serve(t, fullAPI(t), engine, testNow)

			status, body, _ := get(t, handler, statementPath)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d for %s, want %d", status, document, http.StatusServiceUnavailable)
			}
			assertLoggedOnly(t, document, body, "the stored document could not be read", "reading the statement of")
			if !strings.Contains(logged.String(), "reading the statement of") {
				t.Errorf("the log for %s does not carry the failure:\n%s", document, logged.String())
			}
		}
	})

	t.Run("the golden statement", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, statementPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{"128.45", "240.00", "80.0000", "1.0000", "0.5000", "EUR"} {
			if !strings.Contains(body, want) {
				t.Errorf("the bill does not carry %q", want)
			}
		}
		for _, unwanted := range []string{"base cost", "net cost", "kickback total", "Adjustments"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("the bill carries %q, which this statement holds none of", unwanted)
			}
		}
		if !strings.Contains(body, "os-sim") || !strings.Contains(body, "p-1") {
			t.Error("the bill does not name the pair its key was built from")
		}
	})

	t.Run("a statement carrying a related cost", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement = store.Statement{
			Document: relatedCostDocument(t),
			Total:    mustDecimal(t, "12.00"),
			Currency: "EUR",
		}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, statementPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "Related cost of <code>p-2</code>") {
			t.Errorf("the bill does not name the attributed project:\n%s", body)
		}
		for _, want := range []string{"12.00", "vm-2", "24.00"} {
			if !strings.Contains(body, want) {
				t.Errorf("the related block does not carry %q", want)
			}
		}
	})
}

// creditNoteDocument is a credit note carrying what the golden one does not: a
// second item, a related cost, an adjustment and the three deltas. Its items
// are listed in an order that is not their order by total, so the page shows
// whether it keeps the note's order.
const creditNoteDocument = `{
  "billing_period": {"from": "2026-03-01T00:00:00Z", "to": "2026-04-01T00:00:00Z"},
  "project_id": "p-1",
  "platform": "openstack",
  "corrects_run_id": "22222222-2222-4222-8222-222222222222",
  "line_items": [
    {
      "resource_type": "instance", "resource_id": "vm-5", "platform": "openstack",
      "dimensions": {
        "vcpus": {"old": 16.98, "new": 15.83, "delta": -1.15},
        "ram_gb": {"old": 8.50, "new": 7.93, "delta": -0.57}
      },
      "total": -1.72
    },
    {
      "resource_type": "instance", "resource_id": "vm-7", "platform": "openstack",
      "dimensions": {"vcpus": {"old": 1.00, "new": 1.50, "delta": 0.50}},
      "total": 0.50
    }
  ],
  "related_costs": [
    {
      "relation_type": "infrastructure_tenant", "project_id": "p-2", "platform": "openstack",
      "line_items": [
        {
          "resource_type": "instance", "resource_id": "vm-6", "platform": "openstack",
          "dimensions": {"vcpus": {"old": 2.00, "new": 1.64, "delta": -0.36}},
          "total": -0.36
        }
      ],
      "total": -0.36
    }
  ],
  "base_delta": -1.58,
  "adjustments": [
    {
      "type": "project_discount", "relation_type": "member_of", "relation_target": "acme",
      "relation_id": "99999999-9999-4999-8999-999999999999", "scope": "all",
      "rate": 0.100000, "old": -87.66, "new": -87.50, "delta": 0.16
    }
  ],
  "net_delta": -1.42,
  "kickback_delta": 0.00,
  "total": -1.42,
  "currency": "EUR"
}`

// noteLine is one line item of a credit note over the vcpus of one resource. An
// empty application leaves the member out, which is how a note written before
// its lines named one is stored.
func noteLine(id, application, old, current, delta string) string {
	member := ""
	if application != "" {
		member = fmt.Sprintf(`"application": %q,`, application)
	}
	return fmt.Sprintf(`{"resource_type": "instance", "resource_id": %q, "platform": "openstack", %s
		"dimensions": {"vcpus": {"old": %s, "new": %s, "delta": %s}}, "total": %s}`,
		id, member, old, current, delta, delta)
}

// noteOf is a credit note over the given line items.
func noteOf(total string, lines ...string) string {
	return fmt.Sprintf(`{"billing_period": {"from": "2026-03-01T00:00:00Z", "to": "2026-04-01T00:00:00Z"},
		"project_id": "p-1", "platform": "openstack",
		"corrects_run_id": "22222222-2222-4222-8222-222222222222",
		"line_items": [%s], "related_costs": [], "total": %s, "currency": "EUR"}`,
		strings.Join(lines, ","), total)
}

// TestCreditNote reads a statement of a correction run, which is a credit note.
// The export block of the page prints the same numbers as JSON, so every value
// is looked for as the bill's own markup or inside the bill's sections, which
// the export block stands above.
func TestCreditNote(t *testing.T) {
	t.Parallel()

	notePath := "/statement?run=" + testCorrectionRunID.String() + "&key=" + url.QueryEscape(testKey)

	noteStore := func(t *testing.T, document string) *fakeStore {
		t.Helper()

		engine := fullStore(t)
		engine.run = store.Run{
			ID:            testCorrectionRunID,
			PeriodFrom:    testPeriod,
			PeriodTo:      testPeriod.AddDate(0, 1, 0),
			Kind:          "correction",
			CorrectsRunID: testRunID,
			Status:        "finalized",
		}
		engine.statement = store.Statement{Document: []byte(document), Currency: "EUR"}
		return engine
	}

	t.Run("the golden credit note shows its dimensions", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, string(goldenCreditNote(t))), testNow)

		status, body, _ := get(t, handler, notePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<h1>Credit note os-sim/p-1</h1>",
			`href="/run?id=3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
		bill := section(t, body, "Line items", "")
		for _, want := range []string{
			"<td>disk_gb</td>", `<td class="number">59.52</td>`, `<td class="number">49.92</td>`,
			`<td class="number">-9.60</td>`,
			"<td>ram_gb</td>", `<td class="number">29.76</td>`, `<td class="number">24.96</td>`,
			`<td class="number">-4.80</td>`,
			"<td>vcpus</td>", "-24.00 EUR",
		} {
			if !strings.Contains(bill, want) {
				t.Errorf("the bill does not carry %q:\n%s", want, bill)
			}
		}
	})

	t.Run("a note without adjustments shows none of their terms", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, string(goldenCreditNote(t))), testNow)

		_, body, _ := get(t, handler, notePath)
		for _, unwanted := range []string{
			">hours<", "<dt>base delta</dt>", "<dt>net delta</dt>", "<dt>kickback delta</dt>", "<h2>Adjustments</h2>",
		} {
			if strings.Contains(body, unwanted) {
				t.Errorf("the page carries %q, which this credit note holds none of", unwanted)
			}
		}
	})

	t.Run("the deltas and the adjustment changes", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		status, body, _ := get(t, handler, notePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<dt>base delta</dt><dd>-1.58</dd>",
			"<dt>net delta</dt><dd>-1.42</dd>",
			"<dt>kickback delta</dt><dd>0.00</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the head does not carry %q", want)
			}
		}
		adjustments := section(t, body, "Adjustments", "Line items")
		for _, want := range []string{
			"<td>project_discount</td>", `<td class="number">0.100000</td>`,
			`<td class="number">-87.66</td>`, `<td class="number">-87.50</td>`, `<td class="number">0.16</td>`,
		} {
			if !strings.Contains(adjustments, want) {
				t.Errorf("the adjustments do not carry %q:\n%s", want, adjustments)
			}
		}
	})

	t.Run("a related cost", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		_, body, _ := get(t, handler, notePath)
		related := section(t, body, "Related cost of <code>p-2</code>", "")
		for _, want := range []string{"<code>vm-6</code>", `<td class="number">-0.36</td>`} {
			if !strings.Contains(related, want) {
				t.Errorf("the related cost does not carry %q:\n%s", want, related)
			}
		}
	})

	t.Run("the items keep the note's order until one is asked for", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		_, body, _ := get(t, handler, notePath)
		if strings.Contains(body, "aria-sort") {
			t.Error("a table opens sorted")
		}
		items := section(t, body, "Line items", "Related cost of <code>p-2</code>")
		first, second := strings.Index(items, "<code>vm-5</code>"), strings.Index(items, "<code>vm-7</code>")
		if first < 0 || second < 0 || first > second {
			t.Errorf("the items are not in the note's order:\n%s", items)
		}

		_, body, _ = get(t, handler, notePath+"&items.sort=-total")
		items = section(t, body, "Line items", "Related cost of <code>p-2</code>")
		first, second = strings.Index(items, "<code>vm-7</code>"), strings.Index(items, "<code>vm-5</code>")
		if first < 0 || second < 0 || first > second {
			t.Errorf("the items are not sorted by total:\n%s", items)
		}
		if !strings.Contains(items, `aria-sort="descending"`) {
			t.Error("the sorted heading does not say so")
		}
	})

	t.Run("a note written before its lines named an application", func(t *testing.T) {
		t.Parallel()

		if strings.Contains(creditNoteDocument, "application") {
			t.Fatal("the note names an application, so it is not one written before the member existed")
		}
		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		assertApplications(t, handler, notePath, "Line items", "untagged", "untagged")
		assertApplications(t, handler, notePath, "Related cost of <code>p-2</code>", "untagged")
		// The filter reads what the table prints and not what the note stores,
		// which is nothing.
		assertApplications(t, handler, notePath+"&items.q=untagged", "Line items", "untagged", "untagged")
		assertApplications(t, handler, notePath+"&rc-0.q=untagged", "Related cost of <code>p-2</code>", "untagged")

		_, body, _ := get(t, handler, notePath)
		want := `<summary><span>instance <code>vm-5</code></span> <span class="muted">untagged</span>` +
			`<span class="total">-1.72 EUR</span></summary>`
		if !strings.Contains(body, want) {
			t.Errorf("the block does not name the application, want %q:\n%s", want, body)
		}
	})

	t.Run("usage moved between two applications of one resource", func(t *testing.T) {
		t.Parallel()

		// The debit and the credit cancel out, 1.72 - 1.72 = 0.00, so the two
		// lines are all the note has to say what it is for.
		handler, _ := serve(t, fullAPI(t), noteStore(t, noteOf("0.00",
			noteLine("vm-5", "billing", "0.00", "1.72", "1.72"),
			noteLine("vm-5", "shop", "1.72", "0.00", "-1.72"))), testNow)

		assertApplications(t, handler, notePath, "Line items", "billing", "shop")
		_, body, _ := get(t, handler, notePath)
		for _, want := range []string{
			"<dt>total</dt><dd>0.00 EUR</dd>",
			`<details class="item" id="li-0">` + "\n" +
				`<summary><span>instance <code>vm-5</code></span> <span class="muted">billing</span>` +
				`<span class="total">1.72 EUR</span></summary>`,
			`<details class="item" id="li-1">` + "\n" +
				`<summary><span>instance <code>vm-5</code></span> <span class="muted">shop</span>` +
				`<span class="total">-1.72 EUR</span></summary>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the note lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("the application column sorts and filters", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, noteOf("0.50",
			noteLine("vm-5", "billing", "0.00", "1.72", "1.72"),
			noteLine("vm-5", "shop", "1.72", "0.00", "-1.72"),
			noteLine("vm-4", "", "1.00", "1.50", "0.50"))), testNow)

		_, body, _ := get(t, handler, notePath)
		want := `<th><a href="/statement?items.sort=application&amp;key=os-sim%2Fp-1&amp;run=` +
			testCorrectionRunID.String() + `">application</a></th>`
		if !strings.Contains(body, want) {
			t.Errorf("the summary cannot be sorted by the application, want %q:\n%s", want, body)
		}
		assertApplications(t, handler, notePath+"&items.sort=application", "Line items",
			"billing", "shop", "untagged")
		assertApplications(t, handler, notePath+"&items.sort=-application", "Line items",
			"untagged", "shop", "billing")
		assertApplications(t, handler, notePath+"&items.q=shop", "Line items", "shop")
		assertApplications(t, handler, notePath+"&items.q=untagged", "Line items", "untagged")
		assertEmptiedRow(t, handler, notePath+"&items.q=nomatch", "Line items")
	})

	t.Run("an application with markup in it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, noteOf("0.50",
			noteLine("vm-5", markedApplication, "1.00", "1.50", "0.50"))), testNow)

		_, body, _ := get(t, handler, notePath)
		if strings.Contains(body, "<script") {
			t.Errorf("the page carries the application as markup:\n%s", body)
		}
		assertApplications(t, handler, notePath, "Line items", escapedApplication)
		want := `<summary><span>instance <code>vm-5</code></span> <span class="muted">` + escapedApplication +
			`</span><span class="total">0.50 EUR</span></summary>`
		if !strings.Contains(body, want) {
			t.Errorf("the block's heading does not print the application as text, want %q:\n%s", want, body)
		}
	})

	t.Run("the summary leads to an unfolded block", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		_, body, _ := get(t, handler, notePath)
		want := `href="/statement?key=os-sim%2Fp-1&amp;open=li-0&amp;run=` + testCorrectionRunID.String() + `#li-0"`
		if !strings.Contains(body, want) {
			t.Errorf("the summary does not lead to the block:\n%s", body)
		}
		if strings.Contains(body, " open>") {
			t.Error("a block starts unfolded")
		}

		_, body, _ = get(t, handler, notePath+"&open=li-0")
		if !strings.Contains(body, `<details class="item" id="li-0" open>`) {
			t.Errorf("the block the link names is not unfolded:\n%s", body)
		}
	})

	t.Run("a note without items", func(t *testing.T) {
		t.Parallel()

		document := `{"billing_period": {"from": "2026-03-01T00:00:00Z", "to": "2026-04-01T00:00:00Z"},
			"project_id": "p-1", "platform": "openstack",
			"corrects_run_id": "22222222-2222-4222-8222-222222222222",
			"line_items": [], "related_costs": [], "total": 0.00, "currency": "EUR"}`
		handler, _ := serve(t, fullAPI(t), noteStore(t, document), testNow)

		status, body, _ := get(t, handler, notePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "this section holds no line item") {
			t.Errorf("the page does not say the note holds no item:\n%s", body)
		}
	})

	t.Run("an item without dimensions", func(t *testing.T) {
		t.Parallel()

		document := `{"billing_period": {"from": "2026-03-01T00:00:00Z", "to": "2026-04-01T00:00:00Z"},
			"project_id": "p-1", "platform": "openstack",
			"corrects_run_id": "22222222-2222-4222-8222-222222222222",
			"line_items": [{"resource_type": "instance", "resource_id": "vm-5", "platform": "openstack",
				"dimensions": {}, "total": 0.00}],
			"related_costs": [], "total": 0.00, "currency": "EUR"}`
		handler, _ := serve(t, fullAPI(t), noteStore(t, document), testNow)

		_, body, _ := get(t, handler, notePath)
		if !strings.Contains(body, "this item holds no dimension") {
			t.Errorf("the block does not say the item holds no dimension:\n%s", body)
		}
	})

	t.Run("a statement stored under a correction run", func(t *testing.T) {
		t.Parallel()

		handler, logged := serve(t, fullAPI(t), noteStore(t, string(goldenStatement(t))), testNow)

		status, body, _ := get(t, handler, notePath)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusServiceUnavailable, body)
		}
		assertLoggedOnly(t, "the credit note", body, "the stored document could not be read",
			"reading the credit note of", "not a credit note document")
		if !strings.Contains(logged.String(), "not a credit note document") {
			t.Errorf("the log does not carry the failure:\n%s", logged.String())
		}
	})

	t.Run("a document that is no JSON", func(t *testing.T) {
		t.Parallel()

		handler, logged := serve(t, fullAPI(t), noteStore(t, "not json at all"), testNow)

		status, body, _ := get(t, handler, notePath)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusServiceUnavailable, body)
		}
		assertLoggedOnly(t, "the credit note", body, "the stored document could not be read",
			"reading the credit note of", "invalid character")
		for _, want := range []string{"reading the credit note of", "invalid character"} {
			if !strings.Contains(logged.String(), want) {
				t.Errorf("the log does not carry %q:\n%s", want, logged.String())
			}
		}
	})

	t.Run("the run cannot be read", func(t *testing.T) {
		t.Parallel()

		engine := noteStore(t, creditNoteDocument)
		engine.runErr = fmt.Errorf("GetRun: %w", errors.New("connection refused"))
		handler, _ := serve(t, fullAPI(t), engine, testNow)
		status, body, _ := get(t, handler, notePath)
		if status != http.StatusServiceUnavailable || !strings.Contains(body, "GetRun") {
			t.Errorf("status = %d, want %d naming GetRun:\n%s", status, http.StatusServiceUnavailable, body)
		}

		engine = noteStore(t, creditNoteDocument)
		engine.runErr = fmt.Errorf("GetRun: %w", pgx.ErrNoRows)
		handler, _ = serve(t, fullAPI(t), engine, testNow)
		if status, _, _ := get(t, handler, notePath); status != http.StatusNotFound {
			t.Errorf("status = %d, want %d", status, http.StatusNotFound)
		}
	})

	t.Run("every table of the note carries its form", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), noteStore(t, creditNoteDocument), testNow)

		_, body, _ := get(t, handler, notePath)
		forms := strings.Count(body, `<form class="tools"`)
		// The dimension tables inside the items sort and carry no form, the
		// way the metric tables of a statement do.
		sections := strings.Count(body, "<h2>Adjustments</h2>") + strings.Count(body, "<h2>Line items</h2>") +
			strings.Count(body, "<h2>Related cost of")
		if forms != 3 || sections != 3 {
			t.Errorf("%d filter forms for %d sections, want 3 of each", forms, sections)
		}
	})
}

// allStatsFixture holds one entry in every list a run's stats carry, so the
// run page draws each of its tables. fullStore's run carries it.
const allStatsFixture = `{
  "snapshot_at": "2026-04-04T00:00:00Z",
  "candidates": 12,
  "usage_records": 10,
  "rated_records": 30,
  "statements": 2,
  "adjustment_records": 1,
  "warnings": [{"code": "period_not_ended", "detail": "the period has not ended"}],
  "metering_warnings": [
    {"cloud": "os-sim", "resource_type": "instance", "resource_id": "vm-9", "code": "history_starts_without_create"}
  ],
  "counter_warnings": [
    {
      "cloud": "os-sim", "resource_type": "instance", "resource_id": "vm-8", "metric": "egress_gb",
      "from_ts": "2026-03-01T00:00:00Z", "to_ts": "2026-04-01T00:00:00Z",
      "code": "counter_source_failed", "detail": "connection refused"
    }
  ],
  "attribution_warnings": [{"code": "attribution_cycle", "project_id": "11111111-1111-4111-8111-111111111111"}],
  "adjustment_warnings": [
    {
      "code": "adjustment_kickback_target_not_partner", "relation_id": "99999999-9999-4999-8999-999999999999",
      "target_platform": "openstack", "target_id": "p-7"
    }
  ],
  "unpriced": [{"platform": "openstack", "resource_type": "image", "count": 9}],
  "unpriced_types": [
    {"platform": "openstack", "resource_type": "baremetal_server", "type": "bm1.hpc", "count": 2}
  ],
  "unreadable": [{"platform": "openstack", "resource_type": "volume", "field": "size_gb", "count": 2}],
  "unregistered_projects": [{"cloud": "os-sim", "project_id": "p-9", "resources": 3}],
  "violations": [
    {
      "cloud": "os-sim", "resource_type": "volume", "resource_id": "vol-1",
      "violations": [{"invariant": "coverage", "detail": "an interval is missing"}]
    }
  ]
}`

// TestRunStats reads what a run stored about itself on its page.
func TestRunStats(t *testing.T) {
	t.Parallel()

	runPath := "/run?id=" + testRunID.String()

	withStats := func(t *testing.T, kind string, stats []byte) *fakeStore {
		t.Helper()

		engine := fullStore(t)
		engine.run.Kind = kind
		engine.run.Stats = stats
		return engine
	}
	// listOf is the part of a page under one list's heading, up to the next
	// heading of either level.
	listOf := func(t *testing.T, body, heading string) string {
		t.Helper()

		_, after, found := strings.Cut(body, "<h3>"+heading+"</h3>")
		if !found {
			t.Fatalf("the page has no %q list:\n%s", heading, body)
		}
		if end := strings.Index(after, "<h"); end >= 0 {
			return after[:end]
		}
		return after
	}

	t.Run("every list is drawn with its rows", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", []byte(allStatsFixture)), testNow)

		status, body, _ := get(t, handler, runPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<dt>snapshot</dt><dd>2026-04-04T00:00:00Z</dd>",
			"<dt>candidates</dt><dd>12</dd>",
			"<dt>usage records</dt><dd>10</dd>",
			"<dt>rated records</dt><dd>30</dd>",
			"<dt>adjustment records</dt><dd>1</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the counts do not carry %q", want)
			}
		}
		lists := map[string]string{
			"Run warnings":            "<td>period_not_ended</td>",
			"Metering warnings":       "<td>history_starts_without_create</td>",
			"Counter warnings":        "<td>counter_source_failed</td>",
			"Attribution warnings":    "<td>attribution_cycle</td>",
			"Adjustment warnings":     "<td>adjustment_kickback_target_not_partner</td>",
			"Unpriced resource types": "<td>image</td>",
			"Unpriced types":          "<td>bm1.hpc</td>",
			"Unreadable quantities":   "<td>size_gb</td>",
			"Unregistered projects":   "<code>p-9</code>",
			"Invariant violations":    "<td>coverage</td>",
		}
		for heading, row := range lists {
			if list := listOf(t, body, heading); !strings.Contains(list, row) {
				t.Errorf("the %s list does not carry %q:\n%s", heading, row, list)
			}
		}
		if got := strings.Count(body, "<h3>"); got != len(lists) {
			t.Errorf("the page draws %d lists, want %d", got, len(lists))
		}
		if strings.Contains(body, "this run reported no finding") {
			t.Error("the page says the run found nothing")
		}
	})

	t.Run("a type without a price is a finding of its own", func(t *testing.T) {
		t.Parallel()

		unpriced := []byte(`{"candidates": 1, "usage_records": 2, "rated_records": 2, "statements": 1,
			"unpriced_types": [
				{"platform": "openstack", "resource_type": "baremetal_server", "type": "", "count": 1},
				{"platform": "openstack", "resource_type": "baremetal_server", "type": "bm1.hpc", "count": 2}
			]}`)
		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", unpriced), testNow)

		_, body, _ := get(t, handler, runPath)
		// The drafts that carry no type are a row too, which a blank cell would
		// leave a reader guessing about.
		for heading, want := range map[string][]string{
			"platform":      {"openstack", "openstack"},
			"resource type": {"baremetal_server", "baremetal_server"},
			"type":          {"none", "bm1.hpc"},
			"count":         {"1", "2"},
		} {
			if got := cellsUnder(t, body, "Unpriced types", heading); !slices.Equal(got, want) {
				t.Errorf("the column %s prints %q, want %q", heading, got, want)
			}
		}
		if got := strings.Count(body, "<h3>"); got != 1 {
			t.Errorf("the page draws %d lists, want the unpriced types alone", got)
		}
		if strings.Contains(body, "this run reported no finding") {
			t.Error("the page says the run found nothing")
		}
		// The filter reads the word the page prints for them.
		_, filtered, _ := get(t, handler, runPath+"&unpriced_types.q=none")
		if got, want := cellsUnder(t, filtered, "Unpriced types", "type"), []string{"none"}; !slices.Equal(got, want) {
			t.Errorf("the filter none leaves the types %q, want %q", got, want)
		}
		assertEmptiedRow(t, handler, runPath+"&unpriced_types.q=nomatch", "Unpriced types")
	})

	t.Run("a run that priced every type draws no such list", func(t *testing.T) {
		t.Parallel()

		clean := []byte(`{"candidates": 1, "usage_records": 1, "rated_records": 1, "statements": 1}`)
		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", clean), testNow)

		_, body, _ := get(t, handler, runPath)
		if strings.Contains(body, "Unpriced types") {
			t.Error("the page draws the list without a row")
		}
		if !strings.Contains(body, "this run reported no finding") {
			t.Error("the page does not say the run found nothing")
		}
	})

	t.Run("every finding links what it is about", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", []byte(allStatsFixture)), testNow)

		_, body, _ := get(t, handler, runPath)
		for _, want := range []string{
			`href="/resource?cloud=os-sim&amp;id=vm-9&amp;type=instance"`,
			`href="/resource?cloud=os-sim&amp;id=vm-8&amp;type=instance"`,
			`href="/resource?cloud=os-sim&amp;id=vol-1&amp;type=volume"`,
			`href="/project?id=11111111-1111-4111-8111-111111111111"`,
			`href="/resources?cloud=os-sim&amp;project_id=p-9&amp;status=all"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q", want)
			}
		}
		if list := listOf(t, body, "Attribution warnings"); !strings.Contains(list, "<td>none</td>") {
			t.Errorf("a warning without a relation does not say so:\n%s", list)
		}
	})

	t.Run("a filter empties one list and leaves the others", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", []byte(allStatsFixture)), testNow)

		_, body, _ := get(t, handler, runPath+"&metering_warnings.q=nomatch")
		if list := listOf(t, body, "Metering warnings"); !strings.Contains(list, "no row matches the filter") {
			t.Errorf("the emptied list does not say so:\n%s", list)
		}
		if list := listOf(t, body, "Unpriced resource types"); !strings.Contains(list, "<td>image</td>") {
			t.Errorf("the filter of one list emptied another:\n%s", list)
		}
	})

	t.Run("a regular run counts statements and a correction credit notes and deltas", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", []byte(allStatsFixture)), testNow)
		_, body, _ := get(t, handler, runPath)
		if !strings.Contains(body, "<dt>statements</dt><dd>2</dd>") {
			t.Error("a regular run does not count its statements")
		}
		for _, unwanted := range []string{"<dt>credit notes</dt>", "<dt>deltas</dt>", "<dt>adjustment deltas</dt>"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("a regular run carries %q", unwanted)
			}
		}

		correction := []byte(`{"candidates": 1, "usage_records": 1, "rated_records": 1, "statements": 6,
			"deltas": 184, "adjustment_deltas": 5}`)
		handler, _ = serve(t, fullAPI(t), withStats(t, "correction", correction), testNow)
		_, body, _ = get(t, handler, runPath)
		for _, want := range []string{
			"<dt>credit notes</dt><dd>6</dd>", "<dt>deltas</dt><dd>184</dd>", "<dt>adjustment deltas</dt><dd>5</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("a correction does not carry %q:\n%s", want, body)
			}
		}
	})

	t.Run("a failed run says why", func(t *testing.T) {
		t.Parallel()

		failed := []byte(`{"candidates": 3, "usage_records": 0, "rated_records": 0, "statements": 0,
			"error": "metering the period: boom"}`)
		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", failed), testNow)

		_, body, _ := get(t, handler, runPath)
		for _, want := range []string{
			`<p class="error">this run failed: metering the period: boom</p>`, "this run reported no finding",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
	})

	t.Run("a clean run says it found nothing", func(t *testing.T) {
		t.Parallel()

		clean := []byte(`{"candidates": 1, "usage_records": 1, "rated_records": 1, "statements": 1}`)
		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", clean), testNow)

		_, body, _ := get(t, handler, runPath)
		if !strings.Contains(body, "this run reported no finding") {
			t.Errorf("the page does not say the run found nothing:\n%s", body)
		}
		if strings.Contains(body, "<h3>") {
			t.Error("the page draws a list the run did not report")
		}
	})

	t.Run("a run that stored no stats", func(t *testing.T) {
		t.Parallel()

		for _, stats := range [][]byte{[]byte("{}"), []byte("null"), nil} {
			handler, _ := serve(t, fullAPI(t), withStats(t, "regular", stats), testNow)

			status, body, _ := get(t, handler, runPath)
			if status != http.StatusOK {
				t.Fatalf("status = %d for %q, want %d", status, stats, http.StatusOK)
			}
			if !strings.Contains(body, "this run stored no stats") || strings.Contains(body, "<h3>") {
				t.Errorf("the page for %q does not say the run stored no stats:\n%s", stats, body)
			}
		}
	})

	t.Run("stats that are no JSON", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), withStats(t, "regular", []byte("not json")), testNow)

		status, body, _ := get(t, handler, runPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"the console cannot read the stats this run stored:", "invalid character", "<h2>Statements</h2>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
	})

	t.Run("stats holding a member the engine does not have", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t),
			withStats(t, "regular", []byte(`{"candidates": 1, "surprise": true}`)), testNow)

		status, body, _ := get(t, handler, runPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "json: unknown field &#34;surprise&#34;") {
			t.Errorf("the page does not name the member it cannot read:\n%s", body)
		}
		_, stored, _ := strings.Cut(body, "<pre>")
		if stored, _, _ = strings.Cut(stored, "</pre>"); !strings.Contains(stored, "&#34;surprise&#34;: true") {
			t.Errorf("the page does not show what was stored:\n%s", body)
		}
	})
}

func TestStatementExport(t *testing.T) {
	t.Parallel()

	query := "?run=" + testRunID.String() + "&key=" + url.QueryEscape(testKey)
	statementPath := "/statement" + query
	exportPath := "/statement.json" + query

	t.Run("the page shows the file the export writes", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, statementPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		golden := goldenStatement(t)
		for _, want := range []string{
			"<code>statement-os-sim%2Fp-1.json</code>, " + strconv.Itoa(len(golden)) + " bytes",
			`<a href="/statement.json?key=os-sim%2Fp-1&amp;run=` + testRunID.String() + `">open</a>`,
			`<a href="/statement.json?download=1&amp;key=os-sim%2Fp-1&amp;run=` + testRunID.String() +
				`">download</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
		if got := exportedDocument(t, body); got != string(golden) {
			t.Errorf("the page shows\n%s\nwant the golden statement\n%s", got, golden)
		}
	})

	t.Run("the route serves the bytes the export writes", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		for _, c := range []struct{ path, disposition string }{
			{path: exportPath, disposition: "inline"},
			{path: exportPath + "&download=1", disposition: "attachment"},
		} {
			status, header, body := fetch(t, handler, c.path)
			if status != http.StatusOK {
				t.Fatalf("%s: status = %d, want %d:\n%s", c.path, status, http.StatusOK, body)
			}
			if got := header.Get("Content-Type"); got != "application/json" {
				t.Errorf("%s: content type = %q, want application/json", c.path, got)
			}
			want := c.disposition + "; filename=statement-os-sim%2Fp-1.json; " +
				"filename*=UTF-8''statement-os-sim%252Fp-1.json"
			if got := header.Get("Content-Disposition"); got != want {
				t.Errorf("%s: content disposition = %q, want %q", c.path, got, want)
			}
			if golden := goldenStatement(t); !bytes.Equal(body, golden) {
				t.Errorf("%s: body =\n%s\nwant the golden statement\n%s", c.path, body, golden)
			}
		}
	})

	t.Run("a document stored in another member order", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement.Document = reorderedDocument(t, goldenStatement(t))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		golden := goldenStatement(t)
		if _, _, body := fetch(t, handler, exportPath); !bytes.Equal(body, golden) {
			t.Errorf("the route serves\n%s\nwant the golden statement\n%s", body, golden)
		}
		_, page, _ := get(t, handler, statementPath)
		if got := exportedDocument(t, page); got != string(golden) {
			t.Errorf("the page shows\n%s\nwant the golden statement\n%s", got, golden)
		}
	})

	t.Run("the credit note of a correction", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.run = store.Run{
			ID:            testCorrectionRunID,
			PeriodFrom:    testPeriod,
			PeriodTo:      testPeriod.AddDate(0, 1, 0),
			Kind:          "correction",
			CorrectsRunID: testRunID,
			Status:        "finalized",
		}
		engine.statement = store.Statement{
			Document: goldenCreditNote(t),
			Total:    mustDecimal(t, "-24.00"),
			Currency: "EUR",
		}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		correction := "?run=" + testCorrectionRunID.String() + "&key=" + url.QueryEscape(testKey)
		status, header, body := fetch(t, handler, "/statement.json"+correction)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if golden := goldenCreditNote(t); !bytes.Equal(body, golden) {
			t.Errorf("body =\n%s\nwant the golden credit note\n%s", body, golden)
		}
		if got := header.Get("Content-Disposition"); !strings.HasSuffix(got, "credit-note-os-sim%252Fp-1.json") {
			t.Errorf("content disposition = %q, want it to name the credit note", got)
		}
		if _, page, _ := get(t, handler, "/statement"+correction); !strings.Contains(page,
			"<code>credit-note-os-sim%2Fp-1.json</code>") {
			t.Errorf("the page does not name the credit note:\n%s", page)
		}
	})

	t.Run("a run the export does not read", func(t *testing.T) {
		t.Parallel()

		for _, status := range []string{"superseded", "failed"} {
			engine := fullStore(t)
			engine.run.Status = status
			handler, _ := serve(t, fullAPI(t), engine, testNow)

			want := "is " + status + ", and only a completed or finalized run is exported"
			code, page, _ := get(t, handler, statementPath)
			if code != http.StatusOK {
				t.Fatalf("%s: page status = %d, want %d", status, code, http.StatusOK)
			}
			if !strings.Contains(page, want) || strings.Contains(page, `<details class="export">`) {
				t.Errorf("%s: the page does not say its run is not exported, or shows a file:\n%s", status, page)
			}
			code, body, _ := get(t, handler, exportPath)
			if code != http.StatusNotFound {
				t.Errorf("%s: route status = %d, want %d", status, code, http.StatusNotFound)
			}
			if !strings.Contains(body, want) {
				t.Errorf("%s: the route does not say why:\n%s", status, body)
			}
		}
	})

	t.Run("a document the export refuses", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		golden := goldenStatement(t)
		engine.statement.Document = append([]byte(`{"invoice_number":"2026-03-0001",`), golden[1:]...)
		handler, logged := serve(t, fullAPI(t), engine, testNow)

		code, page, _ := get(t, handler, statementPath)
		if code != http.StatusOK {
			t.Fatalf("page status = %d, want %d: the bill stands without the file", code, http.StatusOK)
		}
		if !strings.Contains(page, "the export refuses this statement") || !strings.Contains(page, "invoice_number") {
			t.Errorf("the page does not carry the export's refusal:\n%s", page)
		}
		code, body, _ := get(t, handler, exportPath)
		if code != http.StatusServiceUnavailable {
			t.Errorf("route status = %d, want %d", code, http.StatusServiceUnavailable)
		}
		assertLoggedOnly(t, "the export route", body, "the stored document could not be read", "invoice_number")
		if !strings.Contains(logged.String(), "invoice_number") {
			t.Errorf("the refusal did not reach the log:\n%s", logged.String())
		}
	})

	t.Run("no such statement", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statementErr = fmt.Errorf("GetStatement: %w", pgx.ErrNoRows)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		if code, _, _ := get(t, handler, exportPath); code != http.StatusNotFound {
			t.Errorf("status = %d, want %d", code, http.StatusNotFound)
		}
	})
}

// fetch asks the console for one route and reads the whole answer, headers
// included, for a route whose headers are part of what it serves.
func fetch(t *testing.T, handler http.Handler, path string) (status int, header http.Header, body []byte) {
	t.Helper()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

	result := recorder.Result()
	defer func() { _ = result.Body.Close() }()

	read, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("reading the answer of %s: %v", path, err)
	}
	return result.StatusCode, result.Header, read
}

// exportPattern finds the document the export section of a statement page
// shows.
var exportPattern = regexp.MustCompile(
	`(?s)<details class="export">\s*<summary>the document</summary>\s*<pre>(.*?)</pre>`)

// exportedDocument is the document a statement page shows as the export's
// file, with the escaping the template put on it taken off again.
func exportedDocument(t *testing.T, body string) string {
	t.Helper()

	match := exportPattern.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("the page shows no exported document:\n%s", body)
	}
	return html.UnescapeString(match[1])
}

// reorderedDocument is a document with its members in another order and
// without its whitespace, the way JSONB hands a stored one back in an order of
// its own: here the keys of every object sorted by their bytes. The numbers
// keep the text they were stored as.
func reorderedDocument(t *testing.T, document []byte) []byte {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decoding the document: %v", err)
	}
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding the document: %v", err)
	}
	if bytes.Equal(body, document) {
		t.Fatal("the document came back in the order it was stored in")
	}
	return body
}

// relatedCostDocument is a statement whose costs are one attributed project's,
// which the golden statement holds none of.
func relatedCostDocument(t *testing.T) []byte {
	t.Helper()

	item := statements.LineItem{
		ResourceType: "instance",
		ResourceID:   "vm-2",
		Platform:     "openstack",
		Description:  "m1.small instance",
		Periods: []statements.Period{{
			State:         "active",
			Hours:         money.NewAmount(mustDecimal(t, "24")),
			Usage:         map[string]money.Quantity{"vcpus": money.NewQuantity(mustDecimal(t, "2"))},
			Cost:          map[string]money.Amount{"vcpus": money.NewAmount(mustDecimal(t, "12"))},
			StateModifier: money.NewQuantity(mustDecimal(t, "1")),
		}},
		Total: money.NewAmount(mustDecimal(t, "12")),
	}
	document := statements.Document{
		BillingPeriod: statements.BillingPeriod{From: "2026-03-01T00:00:00Z", To: "2026-04-01T00:00:00Z"},
		ProjectID:     "p-1",
		Platform:      "openstack",
		RelatedCosts: []statements.RelatedCost{{
			RelationType: "infrastructure_tenant",
			ProjectID:    "p-2",
			Platform:     "openstack",
			LineItems:    []statements.LineItem{item},
			Total:        money.NewAmount(mustDecimal(t, "12")),
		}},
		Total:    money.NewAmount(mustDecimal(t, "12")),
		Currency: "EUR",
	}

	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("building the statement document: %v", err)
	}
	return raw
}

func TestRunExport(t *testing.T) {
	t.Parallel()

	runPath := "/run?id=" + testRunID.String()
	query := "?run=" + testRunID.String()
	routes := []string{"/run.json", "/kickbacks.json"}

	t.Run("the page shows the two files the export writes", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, runPath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<code>run.json</code>",
			"<code>kickbacks.json</code>",
			`<a href="/run.json?run=` + testRunID.String() + `">open</a>`,
			`<a href="/run.json?download=1&amp;run=` + testRunID.String() + `">download</a>`,
			`<a href="/kickbacks.json?run=` + testRunID.String() + `">open</a>`,
			`<a href="/kickbacks.json?download=1&amp;run=` + testRunID.String() + `">download</a>`,
			`<a href="/period?month=2026-03">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %q:\n%s", want, body)
			}
		}
		if got := strings.Count(body, "<li><span>"); got != 4 {
			t.Errorf("the footer lists %d reads, want 4:\n%s", got, body)
		}
		for _, want := range []string{"GetRun", "ListStatements", "ListCorrectionDeltas", "LoadRunExport"} {
			if !strings.Contains(body, want) {
				t.Errorf("the footer does not name %q", want)
			}
		}
	})

	t.Run("the settlement of a run", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, runPath)
		settles := section(t, body, "What this run settles", "What this run moved")
		for _, want := range []string{
			`href="/project?cloud=partner&amp;external_id=cloudhouse"`,
			"<code>cloudhouse</code>",
			`<td class="number">1</td>`,
			"12.85 EUR",
		} {
			if !strings.Contains(settles, want) {
				t.Errorf("the settlement does not carry %q:\n%s", want, settles)
			}
		}
		if strings.Contains(body, "a correction settles the difference") {
			t.Error("a regular run's settlement says it is a difference")
		}
	})

	t.Run("the settlement is read off the rendered document", func(t *testing.T) {
		t.Parallel()

		if owed, err := readSettlement([]byte("not json")); err == nil || owed != nil {
			t.Errorf("readSettlement() = %v, %v, want no rows and an error", owed, err)
		}
		owed, err := readSettlement([]byte(`{"beneficiaries":[]}`))
		if err != nil || len(owed) != 0 {
			t.Errorf("readSettlement() = %v, %v, want no rows and no error", owed, err)
		}
	})

	t.Run("the files of a regular run are the export's", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.run, engine.runExport = goldenRegularExport(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		golden := "?run=" + engine.run.ID.String()
		for _, name := range []string{"run.json", "kickbacks.json"} {
			want := exportGolden(t, "regular", name)
			status, header, body := fetch(t, handler, "/"+name+golden)
			if status != http.StatusOK {
				t.Fatalf("%s: status = %d, want %d:\n%s", name, status, http.StatusOK, body)
			}
			if got := header.Get("Content-Type"); got != "application/json" {
				t.Errorf("%s: content type = %q, want application/json", name, got)
			}
			if got, disposition := header.Get("Content-Disposition"),
				"inline; filename="+name+"; filename*=UTF-8''"+name; got != disposition {
				t.Errorf("%s: content disposition = %q, want %q", name, got, disposition)
			}
			if !bytes.Equal(body, want) {
				t.Errorf("%s: body =\n%s\nwant the golden\n%s", name, body, want)
			}

			_, header, _ = fetch(t, handler, "/"+name+golden+"&download=1")
			if got := header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment; filename="+name) {
				t.Errorf("%s: content disposition = %q, want an attachment", name, got)
			}
		}

		_, page, _ := get(t, handler, "/run?id="+engine.run.ID.String())
		documents := exportPattern.FindAllStringSubmatch(page, -1)
		if len(documents) != 2 {
			t.Fatalf("the page folds %d documents, want run.json and kickbacks.json:\n%s", len(documents), page)
		}
		for i, name := range []string{"run.json", "kickbacks.json"} {
			want := exportGolden(t, "regular", name)
			if got := html.UnescapeString(documents[i][1]); got != string(want) {
				t.Errorf("the page shows\n%s\nwant the golden %s\n%s", got, name, want)
			}
			if size := "<code>" + name + "</code>, " + strconv.Itoa(len(want)) + " bytes"; !strings.Contains(page, size) {
				t.Errorf("the page does not carry %q", size)
			}
		}
	})

	t.Run("the files of a correction are the export's", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.run, engine.runExport = goldenCorrectionExport(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		golden := "?run=" + engine.run.ID.String()
		for _, name := range []string{"run.json", "kickbacks.json"} {
			want := exportGolden(t, "correction", name)
			if _, _, body := fetch(t, handler, "/"+name+golden); !bytes.Equal(body, want) {
				t.Errorf("%s: body =\n%s\nwant the golden\n%s", name, body, want)
			}
		}

		_, page, _ := get(t, handler, "/run?id="+engine.run.ID.String())
		for _, want := range []string{
			"a correction settles the difference to the run it corrects",
			"this run settles nothing for a partner",
		} {
			if !strings.Contains(page, want) {
				t.Errorf("the page does not carry %q:\n%s", want, page)
			}
		}
	})

	t.Run("a run that billed and settles nothing", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runExport.Statements, engine.runExport.Kickbacks = nil, nil
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		if _, _, body := fetch(t, handler, "/run.json"+query); !bytes.Contains(body, []byte(`"statements": []`)) {
			t.Errorf("run.json does not list an empty statement list:\n%s", body)
		}
		if _, _, body := fetch(t, handler, "/kickbacks.json"+query); !bytes.Contains(body, []byte(`"beneficiaries": []`)) {
			t.Errorf("kickbacks.json does not list an empty beneficiary list:\n%s", body)
		}
		if _, page, _ := get(t, handler, runPath); !strings.Contains(page, "this run settles nothing for a partner") {
			t.Errorf("the page does not say the run settles nothing:\n%s", page)
		}
	})

	t.Run("a run the export does not read", func(t *testing.T) {
		t.Parallel()

		for _, status := range []string{"superseded", "failed", "running"} {
			engine := fullStore(t)
			engine.run.Status = status
			handler, _ := serve(t, fullAPI(t), engine, testNow)

			want := "is " + status + ", and only a completed or finalized run is exported"
			code, page, _ := get(t, handler, runPath)
			if code != http.StatusOK {
				t.Fatalf("%s: page status = %d, want %d", status, code, http.StatusOK)
			}
			if !strings.Contains(page, want) {
				t.Errorf("%s: the page does not say its run is not exported:\n%s", status, page)
			}
			for _, unwanted := range []string{`<details class="export">`, "What this run settles", "LoadRunExport"} {
				if strings.Contains(page, unwanted) {
					t.Errorf("%s: the page carries %q", status, unwanted)
				}
			}
			for _, route := range routes {
				code, body, _ := get(t, handler, route+query)
				if code != http.StatusNotFound {
					t.Errorf("%s: %s status = %d, want %d", status, route, code, http.StatusNotFound)
				}
				if !strings.Contains(body, want) {
					t.Errorf("%s: %s does not say why:\n%s", status, route, body)
				}
			}
		}
	})

	t.Run("a statement the export refuses", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		golden := goldenStatement(t)
		engine.runExport.Statements[0].Document = append([]byte(`{"invoice_number":"2026-03-0001",`), golden[1:]...)
		handler, logged := serve(t, fullAPI(t), engine, testNow)

		code, page, _ := get(t, handler, runPath)
		if code != http.StatusOK {
			t.Fatalf("page status = %d, want %d: the run page stands without the files", code, http.StatusOK)
		}
		if !strings.Contains(page, "the export refuses this run") || !strings.Contains(page, "invoice_number") {
			t.Errorf("the page does not carry the export's refusal:\n%s", page)
		}
		if strings.Contains(page, `<details class="export">`) {
			t.Error("the page shows a file of a run the export refuses")
		}
		for _, route := range routes {
			code, body, _ := get(t, handler, route+query)
			if code != http.StatusServiceUnavailable {
				t.Errorf("%s status = %d, want %d", route, code, http.StatusServiceUnavailable)
			}
			assertLoggedOnly(t, route, body, "the stored document could not be read", "invoice_number")
		}
		if !strings.Contains(logged.String(), "invoice_number") {
			t.Errorf("the refusal did not reach the log:\n%s", logged.String())
		}
	})

	t.Run("the export cannot be read", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runExportErr = fmt.Errorf("LoadRunExport: %w", errors.New("connection refused"))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		for _, path := range []string{runPath, "/run.json" + query, "/kickbacks.json" + query} {
			code, body, _ := get(t, handler, path)
			if code != http.StatusServiceUnavailable {
				t.Errorf("%s: status = %d, want %d", path, code, http.StatusServiceUnavailable)
			}
			if !strings.Contains(body, "LoadRunExport") {
				t.Errorf("%s: the page does not name the read that failed:\n%s", path, body)
			}
		}
	})

	t.Run("a run that moved while it was read", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.runExportErr = fmt.Errorf("LoadRunExport: %w", fmt.Errorf(
			"%w: run %s is superseded, and only a completed or finalized run is exported",
			export.ErrRunNotExportable, testRunID))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		code, page, _ := get(t, handler, runPath)
		if code != http.StatusOK || !strings.Contains(page, "is superseded, and only") {
			t.Errorf("page status = %d, want %d and the reason:\n%s", code, http.StatusOK, page)
		}
		for _, route := range routes {
			if code, body, _ := get(t, handler, route+query); code != http.StatusNotFound {
				t.Errorf("%s status = %d, want %d:\n%s", route, code, http.StatusNotFound, body)
			}
		}
	})

	t.Run("no such run", func(t *testing.T) {
		t.Parallel()

		for _, c := range []struct {
			err  error
			want int
		}{
			{err: fmt.Errorf("GetRun: %w", pgx.ErrNoRows), want: http.StatusNotFound},
			{err: fmt.Errorf("GetRun: %w", errors.New("connection refused")), want: http.StatusServiceUnavailable},
		} {
			engine := fullStore(t)
			engine.runErr = c.err
			handler, _ := serve(t, fullAPI(t), engine, testNow)

			if code, body, _ := get(t, handler, "/run.json"+query); code != c.want {
				t.Errorf("%v: status = %d, want %d:\n%s", c.err, code, c.want, body)
			}
		}
	})
}

// goldenRegularExport is the export package's regular golden run as the run page
// reads it: the run row, and the run the export renders run.json and
// kickbacks.json from, whose two files are that run's goldens.
func goldenRegularExport(t *testing.T) (store.Run, export.Run) {
	t.Helper()

	id := uuid.MustParse("3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4")
	started := time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)
	row := store.Run{
		ID: id, PeriodFrom: testPeriod, PeriodTo: testPeriod.AddDate(0, 1, 0),
		Kind: "regular", PricingVersion: "2026-03", Status: "finalized",
		Stats: []byte("{}"), StartedAt: started, CompletedAt: started.Add(time.Minute),
	}
	return row, export.Run{
		ID: id, Kind: "regular", PeriodFrom: testPeriod, PeriodTo: testPeriod.AddDate(0, 1, 0),
		Status: "finalized", PricingVersion: "2026-03", Clouds: []string{},
		StartedAt: started, CompletedAt: started.Add(time.Minute), Stats: json.RawMessage("{}"),
		// In the order the export reads them, which is by key: os-dr sorts before
		// os-prod.
		Statements: []statements.Statement{{
			Key:      "os-dr/proj-789",
			Document: exportGolden(t, "regular", "statement-os-dr%2Fproj-789.json"),
			Total:    mustDecimal(t, "22.32"),
			Currency: "EUR",
		}, {
			Key:      "os-prod/proj-456",
			Document: goldenStatement(t),
			Total:    mustDecimal(t, "128.45"),
			Currency: "EUR",
		}},
	}
}

// goldenCorrectionExport is the correction of that run, the same way.
func goldenCorrectionExport(t *testing.T) (store.Run, export.Run) {
	t.Helper()

	id := uuid.MustParse("4b9d2c17-6e85-4f3a-8a01-c5d4e6f7a8b9")
	corrects := uuid.MustParse("3f1e6a58-9c24-4d0b-8f77-2a5c1b93e0d4")
	started := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	row := store.Run{
		ID: id, PeriodFrom: testPeriod, PeriodTo: testPeriod.AddDate(0, 1, 0),
		Kind: "correction", CorrectsRunID: corrects, PricingVersion: "2026-03", Status: "finalized",
		Stats: []byte("{}"), StartedAt: started, CompletedAt: started.Add(time.Minute),
	}
	return row, export.Run{
		ID: id, Kind: "correction", CorrectsRunID: corrects,
		PeriodFrom: testPeriod, PeriodTo: testPeriod.AddDate(0, 1, 0),
		Status: "finalized", PricingVersion: "2026-03", Clouds: []string{},
		StartedAt: started, CompletedAt: started.Add(time.Minute), Stats: json.RawMessage("{}"),
		Statements: []statements.Statement{{
			Key:      "os-prod/proj-456",
			Document: goldenCreditNote(t),
			Total:    mustDecimal(t, "-24.00"),
			Currency: "EUR",
		}},
	}
}

// exportGolden reads one golden file of the export package, which is what an
// export of that run wrote.
func exportGolden(t *testing.T, run, name string) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "engine", "export", "testdata", "golden", run, name))
	if err != nil {
		t.Fatalf("reading the golden %s of the %s run: %v", name, run, err)
	}
	return raw
}

func TestCatalogPage(t *testing.T) {
	t.Parallel()

	t.Run("a document that is no catalog", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.pricingDocument.Document = []byte(`{"nope":true}`)
		handler, logged := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/catalog?version=2026-03")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", status, http.StatusServiceUnavailable)
		}
		assertLoggedOnly(t, "the catalog", body, "the stored document could not be read", "reading the pricing catalog 2026-03")
		if !strings.Contains(logged.String(), "reading the pricing catalog") {
			t.Errorf("the log does not carry the failure:\n%s", logged.String())
		}
	})

	t.Run("the shipped catalog", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/catalog?version=2026-03")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if engine.pricingVersion != "2026-03" {
			t.Errorf("the store was asked for %q, want 2026-03", engine.pricingVersion)
		}
		// The harbor repository's storage is priced at five hundredths of a
		// millicent per gigabyte hour, which only the catalog's own scale shows.
		if !strings.Contains(body, "0.00005") {
			t.Errorf("the smallest price is not rendered as it was imported:\n%s", body)
		}
		if !strings.Contains(body, "0.5") {
			t.Error("the shutoff modifier of an instance is missing")
		}
	})

	t.Run("a price per type", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		const path = "/catalog?version=2026-03"
		_, body, _ := get(t, handler, path+"&dimensions.q=baremetal_server")
		for heading, want := range map[string]string{
			"resource type": "baremetal_server", "metric": "count", "type": "time_gauge",
			"per type": "bm1.gpu", "price": "12.5",
		} {
			if got := cellsUnder(t, body, "", heading); !slices.Equal(got, []string{want}) {
				t.Errorf("the column %s prints %q, want %q", heading, got, want)
			}
		}

		// A dimension with one price says nothing about a type.
		_, body, _ = get(t, handler, path+"&dimensions.q=floating_ip")
		if got := cellsUnder(t, body, "", "per type"); !slices.Equal(got, []string{""}) {
			t.Errorf("the column per type prints %q on a floating IP, want it empty", got)
		}
		assertEmptiedRow(t, handler, path+"&dimensions.q=nomatch", "")
	})

	t.Run("one row per type in the order of their names", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.pricingDocument.Document = catalogDocument(t, []byte(`
version: "test"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    baremetal_server:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour_by_type:
            bm2.gpu: "20"
            bm1.cpu: "3.10"
`))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, "/catalog?version=test")
		if got, want := cellsUnder(t, body, "", "per type"), []string{"bm1.cpu", "bm2.gpu"}; !slices.Equal(got, want) {
			t.Errorf("the column per type prints %q, want %q", got, want)
		}
		if got, want := cellsUnder(t, body, "", "price"), []string{"3.1", "20"}; !slices.Equal(got, want) {
			t.Errorf("the column price prints %q, want %q", got, want)
		}
	})

	t.Run("an entry without modifiers", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.pricingDocument.Document = catalogDocument(t, []byte(`
version: "test"
valid_from: "2026-03-01T00:00:00Z"
currency: "EUR"
pricing:
  openstack:
    floating_ip:
      dimensions:
        - metric: "count"
          type: "time_gauge"
          price_per_unit_hour: "0.005"
`))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, "/catalog?version=test")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if got := strings.Count(body, "<td>none</td>"); got != 2 {
			t.Errorf("the row holds %d empty modifier columns, want 2:\n%s", got, body)
		}
	})
}

func TestRequiredParameters(t *testing.T) {
	t.Parallel()

	handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

	cases := []struct {
		path      string
		parameter string
	}{
		{path: "/project", parameter: "id"},
		{path: "/project?id=not-a-uuid", parameter: "id"},
		{path: "/resource?type=instance&id=vm-1", parameter: "cloud"},
		{path: "/resource?cloud=os-sim&id=vm-1", parameter: "type"},
		{path: "/resource?cloud=os-sim&type=instance", parameter: "id"},
		{path: "/resource?cloud=os-sim&type=instance&id=vm-1&run=not-a-uuid", parameter: "run"},
		{path: "/catalog", parameter: "version"},
		{path: "/run", parameter: "id"},
		{path: "/run?id=not-a-uuid", parameter: "id"},
		{path: "/statement?key=os-sim%2Fp-1", parameter: "run"},
		{path: "/statement?run=" + testRunID.String(), parameter: "key"},
		{path: "/statement?run=not-a-uuid&key=os-sim%2Fp-1", parameter: "run"},
		{path: "/statement.json?key=os-sim%2Fp-1", parameter: "run"},
		{path: "/statement.json?run=" + testRunID.String(), parameter: "key"},
		{path: "/period", parameter: "month"},
		{path: "/period?month=2026-13", parameter: "month"},
		{path: "/period?month=2026-3", parameter: "month"},
		{path: "/period?month=july", parameter: "month"},
		{path: "/run.json", parameter: "run"},
		{path: "/run.json?run=not-a-uuid", parameter: "run"},
		{path: "/kickbacks.json", parameter: "run"},
		{path: "/kickbacks.json?run=not-a-uuid", parameter: "run"},
	}

	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			t.Parallel()

			status, body, _ := get(t, handler, c.path)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d:\n%s", status, http.StatusBadRequest, body)
			}
			if !strings.Contains(body, "the parameter "+c.parameter) {
				t.Errorf("the page does not name the parameter %q:\n%s", c.parameter, body)
			}
		})
	}
}

// retaggedStore is the engine of an instance that ran one day unchanged but for
// its application: untagged for eight hours, shop for the next eight, and the
// given one for the last. Its 1.92 for the vcpus of the day is 0.64 for each.
func retaggedStore(t *testing.T, last string) *fakeStore {
	t.Helper()

	const part = 8 * time.Hour
	engine := fullStore(t)
	engine.segments = nil
	for index, application := range []string{"untagged", "shop", last} {
		from := testPeriod.Add(time.Duration(index) * part)
		engine.segments = append(engine.segments, store.Segment{
			State: "active", From: from, To: from.Add(part), Seconds: int64(part / time.Second),
			Dimension: "vcpus", Amount: mustDecimal(t, "0.64"), Currency: "EUR", Application: application,
		})
	}
	return engine
}

func TestResourcePage(t *testing.T) {
	t.Parallel()

	resourcePath := "/resource?cloud=os-sim&type=instance&id=vm-1"

	t.Run("no run holds usage", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.latestRun, engine.latestRunFound = uuid.Nil, false
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, body, _ := get(t, handler, resourcePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "no run holds usage for this resource") {
			t.Error("the page does not say that no run metered the resource")
		}
		if !strings.Contains(body, `class="lane state-active"`) {
			t.Errorf("the lifecycle lane is missing:\n%s", body)
		}
		if !strings.Contains(body, "instance.create.end") {
			t.Error("the events are missing")
		}
		if strings.Contains(body, "/catalog?version=") {
			t.Error("the page links a catalog although no run rated the resource")
		}
	})

	t.Run("a metered resource", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, resourcePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if !strings.Contains(body, `href="/catalog?version=2026-03"`) {
			t.Errorf("the page does not link the catalog the run rated with:\n%s", body)
		}
		for _, want := range []string{"vcpus", "1.92", "ram_gb", "0.96", "86400"} {
			if !strings.Contains(body, want) {
				t.Errorf("the segment table does not carry %q", want)
			}
		}
		// The two dimensions of one interval are drawn as one rectangle
		// labelled with what they add up to.
		if !strings.Contains(body, ">2.88<") {
			t.Errorf("the metered lane is not labelled with the sum of its dimensions:\n%s", body)
		}
	})

	t.Run("a resource whose application changed", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), retaggedStore(t, "billing"), testNow)

		_, body, _ := get(t, handler, resourcePath)
		// The three segments agree in the state, the dimension and the length,
		// so the application is what says why the interval was split.
		for heading, want := range map[string][]string{
			"state":       {"active", "active", "active"},
			"application": {"untagged", "shop", "billing"},
			"from":        {"2026-03-01T00:00:00Z", "2026-03-01T08:00:00Z", "2026-03-01T16:00:00Z"},
			"seconds":     {"28800", "28800", "28800"},
			"amount":      {"0.64", "0.64", "0.64"},
		} {
			if got := cellsUnder(t, body, "Timeline", heading); !slices.Equal(got, want) {
				t.Errorf("the column %s prints %q, want %q", heading, got, want)
			}
		}
		want := `<th><a href="/resource?cloud=os-sim&amp;id=vm-1&amp;segments.sort=application&amp;type=instance">` +
			`application</a></th>`
		if !strings.Contains(body, want) {
			t.Errorf("the segments cannot be sorted by the application, want %q:\n%s", want, body)
		}

		assertApplications(t, handler, resourcePath+"&segments.sort=application", "Timeline",
			"billing", "shop", "untagged")
		assertApplications(t, handler, resourcePath+"&segments.sort=-application", "Timeline",
			"untagged", "shop", "billing")
		assertApplications(t, handler, resourcePath+"&segments.q=shop", "Timeline", "shop")
		assertApplications(t, handler, resourcePath+"&segments.q=untagged", "Timeline", "untagged")
		assertEmptiedRow(t, handler, resourcePath+"&segments.q=nomatch", "Timeline")
	})

	t.Run("an application with markup in it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), retaggedStore(t, markedApplication), testNow)

		_, body, _ := get(t, handler, resourcePath)
		if strings.Contains(body, "<script") {
			t.Errorf("the page carries the application as markup:\n%s", body)
		}
		assertApplications(t, handler, resourcePath, "Timeline", "untagged", "shop", escapedApplication)
	})

	t.Run("a run the viewer named", func(t *testing.T) {
		t.Parallel()

		asked := uuid.MustParse("55555555-5555-4555-8555-555555555555")
		engine := fullStore(t)
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		status, _, _ := get(t, handler, resourcePath+"&run="+asked.String())
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if engine.runID != asked {
			t.Errorf("the run %s was read, want the one the viewer named, %s", engine.runID, asked)
		}
		if engine.segmentsRun != asked {
			t.Errorf("the segments of run %s were read, want those of %s", engine.segmentsRun, asked)
		}
	})

	t.Run("an interval that has not ended", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.lifecycle.Intervals = []httpapi.LifecycleInterval{{
			From: testPeriod, To: nil, ProjectId: "p-1", State: "active",
		}}
		engine := fullStore(t)
		engine.latestRun, engine.latestRunFound = uuid.Nil, false
		handler, _ := serve(t, api, engine, testNow)

		_, body, _ := get(t, handler, resourcePath)
		if !strings.Contains(body, `x="0" y="16" width="640"`) {
			t.Errorf("the open interval does not reach the right edge:\n%s", body)
		}
		if !strings.Contains(body, "still open") {
			t.Error("the open interval is not labelled")
		}
	})

	t.Run("a resource the projection holds little of", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.lifecycle.Resource.CreatedAt = nil
		api.lifecycle.Resource.DeletedAt = nil
		api.lifecycle.Resource.LastPayload = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, resourcePath)
		if got := strings.Count(body, "<dd>none</dd>"); got != 1 {
			t.Errorf("the page renders %d absent timestamps, want the deletion alone:\n%s", got, body)
		}
		if !strings.Contains(body, "<dt>created</dt><dd>unknown, the history starts with") {
			t.Error("the page does not say the creation is unknown")
		}
		if !strings.Contains(body, "<pre>none</pre>") {
			t.Error("the page does not render the absent payload")
		}
	})
}

// post sends one form to the console and reads the whole answer, cookies
// included.
func post(t *testing.T, handler http.Handler, path string, form url.Values) *http.Response {
	t.Helper()

	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	result := recorder.Result()
	t.Cleanup(func() { _ = result.Body.Close() })
	return result
}

// getWithCookie asks for one page as a viewer who chose a theme.
func getWithCookie(t *testing.T, handler http.Handler, path, theme string) string {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.AddCookie(&http.Cookie{Name: themeCookie, Value: theme})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	result := recorder.Result()
	defer func() { _ = result.Body.Close() }()
	read, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("reading the answer of %s: %v", path, err)
	}
	return string(read)
}

// themeCookieOf finds the theme cookie an answer set.
func themeCookieOf(t *testing.T, result *http.Response) *http.Cookie {
	t.Helper()

	for _, cookie := range result.Cookies() {
		if cookie.Name == themeCookie {
			return cookie
		}
	}
	t.Fatal("the answer set no theme cookie")
	return nil
}

func TestTheme(t *testing.T) {
	t.Parallel()

	t.Run("a page without a cookie follows the system", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/projects?platform=openstack")
		if strings.Contains(body, "data-theme") {
			t.Error("the page pins a theme nobody chose")
		}
		if !strings.Contains(body, `value="auto" aria-pressed="true"`) {
			t.Error("the auto button is not pressed")
		}
		if !strings.Contains(body, `name="back" value="/projects?platform=openstack"`) {
			t.Errorf("the form does not carry the page it stands on:\n%s", body)
		}
	})

	t.Run("a choice is kept in a cookie and the viewer goes back", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		result := post(t, handler, themeRoute, url.Values{"theme": {"dark"}, "back": {"/pricing?models.sort=version"}})
		if result.StatusCode != http.StatusSeeOther {
			t.Fatalf("status = %d, want %d", result.StatusCode, http.StatusSeeOther)
		}
		if location := result.Header.Get("Location"); location != "/pricing?models.sort=version" {
			t.Errorf("location = %q, want the page the form was on", location)
		}
		cookie := themeCookieOf(t, result)
		if cookie.Value != "dark" || cookie.MaxAge != themeCookieAge || cookie.Path != "/" {
			t.Errorf("cookie = %s, want dark for a year on /", cookie)
		}
	})

	t.Run("the page renders the choice", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		body := getWithCookie(t, handler, "/", "dark")
		if !strings.Contains(body, `<html lang="en" data-theme="dark">`) {
			t.Error("the page does not carry the chosen theme")
		}
		if !strings.Contains(body, `value="dark" aria-pressed="true"`) {
			t.Error("the dark button is not pressed")
		}
		if strings.Contains(body, `value="auto" aria-pressed="true"`) {
			t.Error("the auto button is still pressed")
		}

		body = getWithCookie(t, handler, "/nowhere", "light")
		if !strings.Contains(body, `data-theme="light"`) {
			t.Error("the error page ignores the chosen theme")
		}
	})

	t.Run("a cookie holding nonsense is no choice", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		if body := getWithCookie(t, handler, "/", "purple"); strings.Contains(body, "data-theme") {
			t.Error("the page pins a theme the stylesheet does not know")
		}
	})

	t.Run("auto deletes the cookie", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		result := post(t, handler, themeRoute, url.Values{"theme": {"auto"}, "back": {"/"}})
		if result.StatusCode != http.StatusSeeOther {
			t.Fatalf("status = %d, want %d", result.StatusCode, http.StatusSeeOther)
		}
		if cookie := themeCookieOf(t, result); cookie.MaxAge >= 0 || cookie.Value != "" {
			t.Errorf("cookie = %s, want it deleted", cookie)
		}
	})

	t.Run("a back path off the console lands on the front page", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		for _, back := range []string{"https://example.com/", "//example.com/", "", "pricing"} {
			result := post(t, handler, themeRoute, url.Values{"theme": {"light"}, "back": {back}})
			if location := result.Header.Get("Location"); location != "/" {
				t.Errorf("back=%q sent the viewer to %q", back, location)
			}
		}
	})

	t.Run("a choice that is none of the three is refused", func(t *testing.T) {
		t.Parallel()

		handler, logged := serve(t, fullAPI(t), fullStore(t), testNow)

		result := post(t, handler, themeRoute, url.Values{"theme": {"purple"}, "back": {"/"}})
		if result.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", result.StatusCode, http.StatusBadRequest)
		}
		if len(result.Cookies()) != 0 {
			t.Error("a refused choice set a cookie")
		}
		if !strings.Contains(logged.String(), "is not auto, light or dark") {
			t.Errorf("the log does not name the choice:\n%s", logged.String())
		}
	})

	t.Run("fetching the route lands on the error page", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, contentType := get(t, handler, themeRoute)
		if status != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", status, http.StatusMethodNotAllowed)
		}
		if contentType != htmlContentType || !strings.Contains(body, "does not answer GET") {
			t.Errorf("the answer is not the error page:\n%s", body)
		}
	})
}

func TestTablesOnPages(t *testing.T) {
	t.Parallel()

	t.Run("the overview sorts a table by a number", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/?stats.sort=count")
		volume, instance := strings.Index(body, "<td>volume</td>"), strings.Index(body, "<td>instance</td>")
		if volume < 0 || instance < 0 || volume > instance {
			t.Errorf("the count of one comes after the count of three:\n%s", body)
		}
		if !strings.Contains(body, `<th class="number" aria-sort="ascending"><a href="/?stats.sort=-count">count</a></th>`) {
			t.Errorf("the sorted heading does not say so, does not flip, or is not aligned over its numbers:\n%s", body)
		}
		if !strings.Contains(body, `<th class="number"><a href="/?events.sort=-count&amp;stats.sort=count">count</a></th>`) {
			t.Errorf("the heading of another table drops the state of this one:\n%s", body)
		}
		if !strings.Contains(body, `<th><a href="/?stats.sort=cloud">cloud</a></th>`) {
			t.Error("a text heading is aligned as a number")
		}
	})

	t.Run("the overview filters one table and leaves the others", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/?stats.q=VOLUME")
		if strings.Contains(body, `<td class="number">3</td>`) {
			t.Error("the row of the instances survived the filter")
		}
		if !strings.Contains(body, "1 of 2 rows match") {
			t.Error("the count does not say what matched")
		}
		if !strings.Contains(body, `href="/"`) {
			t.Error("the filter cannot be cleared")
		}
		if !strings.Contains(body, "instance.create.end") {
			t.Error("the filter of the counts emptied the events")
		}
		if !strings.Contains(body, `<input type="hidden" name="stats.q" value="VOLUME">`) {
			t.Error("the form of another table drops the filter of this one")
		}
	})

	t.Run("a filter that matches nothing says so", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/?runs.q=nomatch")
		if !strings.Contains(body, "0 of 1 row match") || !strings.Contains(body, "no row matches the filter") {
			t.Errorf("the emptied table does not say so:\n%s", body)
		}
		if strings.Contains(body, "no run has been recorded") {
			t.Error("the emptied table claims nothing was recorded")
		}
	})

	t.Run("the next link carries the table state", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.NextCursor = pointerTo("abc")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/projects?cloud=os-sim&projects.sort=-name&projects.q=p")
		if !strings.Contains(body, `href="/projects?cloud=os-sim&amp;cursor=abc&amp;projects.q=p&amp;projects.sort=-name"`) {
			t.Errorf("the next link drops the filter or the order:\n%s", body)
		}
		if !strings.Contains(body, "1 row on this page") {
			t.Error("the count does not say it counts one page")
		}
	})

	t.Run("the form carries the page's own identifier", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/catalog?version=2026-03&dimensions.q=vcpus")
		if !strings.Contains(body, `<input type="hidden" name="version" value="2026-03">`) {
			t.Error("the filter form drops the catalog version")
		}
		if !strings.Contains(body, `action="/catalog"`) || !strings.Contains(body, `name="dimensions.q" value="vcpus"`) {
			t.Errorf("the filter form is not the catalog's:\n%s", body)
		}
		if strings.Contains(body, "ram_gb") {
			t.Error("a metric the filter does not name survived")
		}
	})

	t.Run("the timeline draws every segment whatever the table shows", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resource?cloud=os-sim&type=instance&id=vm-1&segments.q=nomatch")
		if !strings.Contains(body, "metered and rated") {
			t.Error("the filter of the segment table emptied the timeline")
		}
		if !strings.Contains(body, "no row matches the filter") {
			t.Error("the emptied segment table does not say so")
		}
	})

	t.Run("every table of every page carries its form", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		for _, path := range pagePaths() {
			_, body, _ := get(t, handler, path)
			tables := strings.Count(body, "<table>")
			forms := strings.Count(body, `<form class="tools"`)
			// A statement's forms are its summary tables, one per section: the
			// metric tables inside the items sort and carry no form.
			if strings.HasPrefix(path, "/statement") {
				tables = strings.Count(body, "<h2>Adjustments</h2>") +
					strings.Count(body, "<h2>Line items</h2>") + strings.Count(body, "<h2>Related cost of")
			}
			if forms != tables {
				t.Errorf("%s: %d tables and %d filter forms", path, tables, forms)
			}
		}
	})
}

func TestProjectByPair(t *testing.T) {
	t.Parallel()

	t.Run("the resource pages link the project by its pair", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		want := `<a href="/project?cloud=os-sim&amp;external_id=p-1">the first project</a>` +
			`<br><code class="muted">p-1</code>`
		for _, path := range []string{"/resources", "/resource?cloud=os-sim&type=instance&id=vm-1"} {
			if _, body, _ := get(t, handler, path); !strings.Contains(body, want) {
				t.Errorf("%s does not link the project:\n%s", path, body)
			}
		}
	})

	t.Run("a resource without a project gets no link", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.Items[0].ProjectId = ""
		handler, _ := serve(t, api, fullStore(t), testNow)

		if _, body, _ := get(t, handler, "/resources"); strings.Contains(body, "/project?cloud=os-sim") {
			t.Error("the page links a project the resource does not name")
		}
	})

	t.Run("the pair resolves to the project", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?cloud=os-sim&external_id=p-1")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "Project the first project") {
			t.Error("the page is not the project's")
		}
		if got := api.projectsQuery; got.Cloud != "os-sim" || got.ExternalID != "p-1" || got.Platform != "" {
			t.Errorf("the list was asked with %+v, want the cloud and the external id alone", got)
		}
		if !strings.Contains(body, "GET /api/v1/projects?cloud=os-sim&amp;external_id=p-1") {
			t.Error("the provenance panel does not list the lookup")
		}
	})

	t.Run("the id wins over the pair", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, _, _ := get(t, handler, "/project?id="+testProjectID.String()+"&cloud=other&external_id=p-9")
		if status != http.StatusOK {
			t.Errorf("status = %d, want %d", status, http.StatusOK)
		}
		if api.projectsQuery.ExternalID != "" {
			t.Error("the list was asked although the id was there")
		}
	})

	t.Run("a pair nothing is registered under is 404", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?cloud=os-sim&external_id=p-9")
		if status != http.StatusNotFound {
			t.Errorf("status = %d, want %d", status, http.StatusNotFound)
		}
		if !strings.Contains(body, "the cloud os-sim and the external id p-9") {
			t.Errorf("the error page does not name the pair:\n%s", body)
		}
	})

	t.Run("a project of another pair does not stand in", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items[0].ExternalId = "p-10"
		handler, _ := serve(t, api, fullStore(t), testNow)

		if status, _, _ := get(t, handler, "/project?cloud=os-sim&external_id=p-1"); status != http.StatusNotFound {
			t.Errorf("status = %d, want %d", status, http.StatusNotFound)
		}
	})

	t.Run("the pair needs its cloud", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?external_id=p-1")
		if status != http.StatusBadRequest || !strings.Contains(body, "the parameter cloud is missing") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
	})
}

// TestProjectNames holds the resource pages to the names the project registry
// holds: a registered project prints its name over its external id, one
// without a name its id, and one the registry does not hold its id, the words
// that say so, and a link to its resources.
func TestProjectNames(t *testing.T) {
	t.Parallel()

	named := func(id, name string) string {
		return `<a href="/project?cloud=os-sim&amp;external_id=` + id + `">` + name + `</a>` +
			`<br><code class="muted">` + id + `</code>`
	}
	unregistered := func(id string) string {
		return `<a href="/resources?cloud=os-sim&amp;project_id=` + id + `&amp;status=all">` + id + `</a>` +
			` <span class="muted">not registered</span>`
	}
	walked := func(cloud, externalID string) reporting.ProjectsQuery {
		return reporting.ProjectsQuery{Cloud: cloud, ExternalID: externalID, Limit: projectPageLimit}
	}
	// withResource adds a second resource to the list, vm-2 in the project
	// named.
	withResource := func(api *fakeAPI, projectID string) {
		second := api.resources.Items[0]
		second.ResourceId, second.ProjectId = "vm-2", projectID
		api.resources.Items = append(api.resources.Items, second)
	}
	resourcePath := "/resource?cloud=os-sim&type=instance&id=vm-1"

	t.Run("the list prints the name over the id", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if want := "<td>" + named("p-1", "the first project") + "</td>"; !strings.Contains(body, want) {
			t.Errorf("the project cell is not %s:\n%s", want, body)
		}
		if !strings.Contains(body, "GET /api/v1/projects?limit=1000") {
			t.Errorf("the provenance panel does not list the registry read:\n%s", body)
		}
		if want := []reporting.ProjectsQuery{walked("", "")}; !slices.Equal(api.projectsQueries, want) {
			t.Errorf("the registry was read with %+v, want %+v", api.projectsQueries, want)
		}
	})

	t.Run("the filter finds a project by its name and by its id", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		for _, q := range []string{"first+project", "p-1"} {
			if _, body, _ := get(t, handler, "/resources?resources.q="+q); !strings.Contains(body, ">vm-1</a>") {
				t.Errorf("resources.q=%s drops the row of vm-1:\n%s", q, body)
			}
		}
		if _, body, _ := get(t, handler, "/resources?resources.q=second+project"); strings.Contains(body, ">vm-1</a>") {
			t.Error("a filter naming another project keeps the row of vm-1")
		}
	})

	t.Run("the column sorts on what it prints", func(t *testing.T) {
		t.Parallel()

		// q-0 sorts after p-1 as an id and before the first project as what the
		// cell prints, so it tells the two orders apart.
		for _, unregisteredID := range []string{"p-0", "q-0"} {
			api := fullAPI(t)
			withResource(api, unregisteredID)
			handler, _ := serve(t, api, fullStore(t), testNow)

			_, body, _ := get(t, handler, "/resources?resources.sort=project")
			first, second := strings.Index(body, ">vm-2</a>"), strings.Index(body, ">vm-1</a>")
			if first < 0 || second < 0 || first > second {
				t.Errorf("vm-2 at %d is not before vm-1 at %d: %s not registered sorts before the first project:\n%s",
					first, second, unregisteredID, body)
			}
		}
	})

	t.Run("a project without a name prints its id", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items[0].Name = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		if want := `<td><a href="/project?cloud=os-sim&amp;external_id=p-1">p-1</a></td>`; !strings.Contains(body, want) {
			t.Errorf("the project cell is not %s:\n%s", want, body)
		}
		for _, unwanted := range []string{`<code class="muted">`, "not registered"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("the page carries %q for a registered project without a name", unwanted)
			}
		}
	})

	t.Run("an unregistered project leads to its resources", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		if want := "<td>" + unregistered("p-1") + "</td>"; !strings.Contains(body, want) {
			t.Errorf("the project cell is not %s:\n%s", want, body)
		}
		if strings.Contains(body, "/project?cloud=os-sim") {
			t.Error("the page links the project page of a project the registry does not hold")
		}
		if _, body, _ := get(t, handler, "/resources?resources.q=not+registered"); !strings.Contains(body, ">vm-1</a>") {
			t.Errorf("resources.q=not+registered drops the row of vm-1:\n%s", body)
		}
	})

	t.Run("a resource without a project reads no registry", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.Items[0].ProjectId = ""
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if !strings.Contains(body, "<td>openstack</td>\n<td></td>\n<td>instance</td>") {
			t.Errorf("the project cell is not empty:\n%s", body)
		}
		if strings.Contains(body, "not registered") {
			t.Error("a resource that names no project is marked as not registered")
		}
		if strings.Contains(body, "GET /api/v1/projects") || len(api.projectsQueries) != 0 {
			t.Errorf("the registry was read %d times for a page naming no project", len(api.projectsQueries))
		}
	})

	t.Run("an empty list reads no registry", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.Items = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		if strings.Contains(body, "GET /api/v1/projects") || len(api.projectsQueries) != 0 {
			t.Errorf("the registry was read %d times for an empty page", len(api.projectsQueries))
		}
	})

	t.Run("the registry is read to the end of its list", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		withResource(api, "p-2")
		second := api.projects.Items[0]
		second.ExternalId, second.Name = "p-2", pointerTo("the second project")
		api.projectPages = map[string]httpapi.ProjectList{
			"":   {Items: []httpapi.Project{api.projects.Items[0]}, NextCursor: pointerTo("c2")},
			"c2": {Items: []httpapi.Project{second}},
		}
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		for _, want := range []string{named("p-1", "the first project"), named("p-2", "the second project")} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not print %s:\n%s", want, body)
			}
		}
		for _, want := range []string{"GET /api/v1/projects?limit=1000<", "GET /api/v1/projects?cursor=c2&amp;limit=1000<"} {
			if !strings.Contains(body, want) {
				t.Errorf("the provenance panel does not list %s", want)
			}
		}
		if got := strings.Count(body, "GET /api/v1/projects"); got != 2 {
			t.Errorf("the provenance panel lists %d registry reads, want 2", got)
		}
		if got := len(api.projectsQueries); got != 2 {
			t.Errorf("the registry was read %d times, want 2", got)
		}
	})

	t.Run("the walk keeps the page's own filters", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		get(t, handler, "/resources?cloud=os-sim&project_id=p-1")
		if want := []reporting.ProjectsQuery{walked("os-sim", "p-1")}; !slices.Equal(api.projectsQueries, want) {
			t.Errorf("the registry was read with %+v, want %+v", api.projectsQueries, want)
		}
	})

	t.Run("a cursor cycle fails the page", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projectPages = map[string]httpapi.ProjectList{
			"":   {Items: api.projects.Items, NextCursor: pointerTo("c2")},
			"c2": {NextCursor: pointerTo("c3")},
			"c3": {NextCursor: pointerTo("c2")},
		}
		handler, logged := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources")
		if status != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusBadGateway, body)
		}
		assertLoggedOnly(t, "the resource list", body, "the Reporting API call failed", "a second time")
		if !strings.Contains(logged.String(), `the cursor \"c2\" a second time`) {
			t.Errorf("the log does not name the cursor c2:\n%s", logged.String())
		}
		if got := len(api.projectsQueries); got != 3 {
			t.Errorf("the registry was read %d times, want the three pages up to the repeat", got)
		}
	})

	t.Run("a failed registry read fails both pages", func(t *testing.T) {
		t.Parallel()

		endpoint := "http://127.0.0.1:1/api/v1/projects"
		api := fullAPI(t)
		api.projectsErr = fmt.Errorf("calling %s: %w", endpoint, errors.New("connection refused"))
		handler, logged := serve(t, api, fullStore(t), testNow)

		for _, path := range []string{"/resources", resourcePath} {
			status, body, _ := get(t, handler, path)
			if status != http.StatusBadGateway {
				t.Errorf("%s: status = %d, want %d", path, status, http.StatusBadGateway)
			}
			assertLoggedOnly(t, path, body, "the Reporting API call failed", endpoint, "connection refused")
		}
		if got := strings.Count(logged.String(), "connection refused"); got != 2 {
			t.Errorf("the log carries the wrapped error %d times, want once per page:\n%s", got, logged.String())
		}
	})

	t.Run("a name is escaped", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.projects.Items[0].Name = pointerTo("<b>x</b>")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		if !strings.Contains(body, "&lt;b&gt;x&lt;/b&gt;") {
			t.Errorf("the name is not printed escaped:\n%s", body)
		}
		if strings.Contains(body, "<b>x</b>") {
			t.Error("the name is printed as markup")
		}
	})

	t.Run("the resource page names its project in the head and the events", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, resourcePath)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d:\n%s", status, http.StatusOK, body)
		}
		for _, want := range []string{
			"<dt>project</dt><dd>" + named("p-1", "the first project") + "</dd>",
			"<td>collector</td>\n<td>" + named("p-1", "the first project") + "</td>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %s:\n%s", want, body)
			}
		}
		if got := strings.Count(body, "GET /api/v1/projects"); got != 1 ||
			!strings.Contains(body, "GET /api/v1/projects?cloud=os-sim&amp;external_id=p-1&amp;limit=1000") {
			t.Errorf("the provenance panel lists %d registry reads, want the one of p-1:\n%s", got, body)
		}
	})

	t.Run("a resource that moved names both projects", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.lifecycle.Resource.ProjectId = "p-2"
		moved := api.lifecycle.Events[0]
		moved.EventId, moved.ProjectId, moved.Source = "e-2", "p-2", "transfer"
		api.lifecycle.Events = append(api.lifecycle.Events, moved)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, resourcePath)
		if want := []reporting.ProjectsQuery{walked("os-sim", "p-1"), walked("os-sim", "p-2")}; !slices.Equal(api.projectsQueries, want) {
			t.Errorf("the registry was read with %+v, want %+v", api.projectsQueries, want)
		}
		for _, want := range []string{
			"<td>collector</td>\n<td>" + named("p-1", "the first project") + "</td>",
			"<td>transfer</td>\n<td>" + unregistered("p-2") + "</td>",
			"<dt>project</dt><dd>" + unregistered("p-2") + "</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not carry %s:\n%s", want, body)
			}
		}
	})

	t.Run("the events filter finds a project by its name", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		row := "<td>collector</td>\n<td>" + named("p-1", "the first project") + "</td>"
		if _, body, _ := get(t, handler, resourcePath+"&events.q=first+project"); !strings.Contains(body, row) {
			t.Errorf("events.q=first+project drops the event of p-1:\n%s", body)
		}
		if _, body, _ := get(t, handler, resourcePath+"&events.q=second+project"); strings.Contains(body, row) {
			t.Error("a filter naming another project keeps the event of p-1")
		}
	})

	t.Run("a resource without events reads its own project", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.lifecycle.Events = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		get(t, handler, resourcePath)
		if want := []reporting.ProjectsQuery{walked("os-sim", "p-1")}; !slices.Equal(api.projectsQueries, want) {
			t.Errorf("the registry was read with %+v, want %+v", api.projectsQueries, want)
		}
	})
}

func TestFleet(t *testing.T) {
	t.Parallel()

	t.Run("the page opens on the active fleet now", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		if api.resourcesQuery.Status != "active" || api.resourcesQuery.Limit != resourcePageLimit {
			t.Errorf("the API was asked with %+v, want the active fleet in the widest page", api.resourcesQuery)
		}
		for _, want := range []string{
			`aria-current="true">active</a>`,
			`aria-current="true">at an instant</a>`,
			`aria-current="true">now</a>`,
			`name="at" value=""`,
			"1 of 1 row exists now",
			`<th class="number"><a href="/resources?resources.sort=-lifetime_hours">lifetime hours</a></th>`,
			`<td class="number">348.00</td>`,
			`<details class="cell"><summary>1 key</summary><pre>{`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "on this page") {
			t.Error("a fleet that fits one page is called a page")
		}
		if form := fleetForm(t, body); strings.Contains(form, `name="from"`) || strings.Contains(form, `name="to"`) {
			t.Errorf("the instant asks for a window as well:\n%s", form)
		}
	})

	t.Run("a status is passed to the API and the switch drops the cursor", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=deleted&cursor=abc")
		if api.resourcesQuery.Status != "deleted" || api.resourcesQuery.Cursor != "abc" {
			t.Errorf("the API was asked with %+v", api.resourcesQuery)
		}
		for _, want := range []string{
			`<a href="/resources">active</a>`,
			`<a href="/resources?status=deleted" aria-current="true">deleted</a>`,
			`<a href="/resources?status=all">all</a>`,
			`<input type="hidden" name="cursor" value="abc">`,
			`<input type="hidden" name="status" value="deleted">`,
			"1 row on this page",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("an unknown status is refused", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources?status=zombie")
		if status != http.StatusBadRequest || !strings.Contains(body, "is not active, deleted or all") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
	})

	t.Run("the instant hides what was not yet there", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?at=2026-02-01T00:00:00Z")
		if strings.Contains(body, ">vm-1</a>") {
			t.Error("a resource created after the instant is on the page")
		}
		for _, want := range []string{
			"0 of 1 row existed at 2026-02-01T00:00:00Z",
			"no resource of this page existed at 2026-02-01T00:00:00Z",
			`name="at" value="2026-02-01T00:00"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
		if api.resourcesQuery.Status != "active" {
			t.Error("the instant changed what the API was asked for")
		}
	})

	t.Run("a deleted resource is shown while it lived", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		deleted := testPeriod.Add(4 * 24 * time.Hour)
		api.resources.Items[0].DeletedAt = &deleted
		api.resources.Items[0].State = "deleted"
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&at=2026-03-03T00:00")
		for _, want := range []string{
			">vm-1</a>",
			"1 of 1 row existed at 2026-03-03T00:00:00Z",
			`<td class="number">96.00</td>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}

		_, body, _ = get(t, handler, "/resources?status=all")
		if strings.Contains(body, ">vm-1</a>") || !strings.Contains(body, "0 of 1 row exist now") {
			t.Errorf("a deleted resource is on the page now:\n%s", body)
		}
	})

	t.Run("an unreadable instant is refused", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources?at=yesterday")
		if status != http.StatusBadRequest || !strings.Contains(body, "the parameter at is not an instant") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
	})

	t.Run("the presets and the form carry the rest of the page", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&resources.sort=state&cursor=abc")
		for _, want := range []string{
			`<a href="/resources?at=2026-03-08T12%3A00%3A00Z&amp;cursor=abc&amp;resources.sort=state&amp;status=all">7 days ago</a>`,
			`<a href="/resources?at=2026-03-01T00%3A00%3A00Z&amp;cursor=abc&amp;resources.sort=state&amp;status=all">start of this month</a>`,
			`<a href="/resources?at=2026-02-01T00%3A00%3A00Z&amp;cursor=abc&amp;resources.sort=state&amp;status=all">start of last month</a>`,
			`<a href="/resources?resources.sort=state&amp;status=deleted">deleted</a>`,
			`<input type="hidden" name="resources.sort" value="state">`,
			`<input type="hidden" name="status" value="all">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(fleetForm(t, body), `type="hidden" name="at"`) {
			t.Error("the fleet form carries its own input hidden")
		}
	})

	t.Run("a preset in effect is marked", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?at=2026-03-08T12:00:00Z")
		if !strings.Contains(body, `aria-current="true">7 days ago</a>`) {
			t.Error("the preset in effect is not marked")
		}
		if strings.Contains(body, `aria-current="true">now</a>`) {
			t.Error("now is marked although the instant is pinned")
		}
	})

	t.Run("the next link keeps the status and the instant", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.NextCursor = pointerTo("abc")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&at=2026-03-03T00:00:00Z")
		if !strings.Contains(body, `href="/resources?at=2026-03-03T00%3A00%3A00Z&amp;cursor=abc&amp;status=all"`) {
			t.Errorf("the next link drops the status or the instant:\n%s", body)
		}
		if !strings.Contains(body, "on this page") {
			t.Error("a page the API followed is not called a page")
		}
	})

	t.Run("a project list that fits one page is not called a page", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		if _, body, _ := get(t, handler, "/projects"); strings.Contains(body, "on this page") {
			t.Error("the whole registry is called a page")
		}
	})
}

// fleetForm cuts the fleet form out of a page, so a test can tell its inputs
// and hidden fields from the table filter's, which carries the window and the
// instant on purpose.
func fleetForm(t *testing.T, body string) string {
	t.Helper()

	start := strings.Index(body, `<form class="fleet-row"`)
	if start < 0 {
		t.Fatalf("the page carries no fleet form:\n%s", body)
	}
	end := strings.Index(body[start:], "</form>")
	if end < 0 {
		t.Fatalf("the fleet form does not end:\n%s", body)
	}
	return body[start : start+end]
}

// twoResources is the fleet the window tests read: the fixture's vm-1, alive
// since the first of March, beside vm-2, which lived from the third to the
// tenth.
func twoResources(t *testing.T) *fakeAPI {
	t.Helper()

	api := fullAPI(t)
	second := api.resources.Items[0]
	created := testPeriod.Add(2 * 24 * time.Hour)
	deleted := testPeriod.Add(9 * 24 * time.Hour)
	second.ResourceId, second.CreatedAt, second.DeletedAt, second.State = "vm-2", &created, &deleted, "deleted"
	api.resources.Items = append(api.resources.Items, second)
	return api
}

func TestFleetWindow(t *testing.T) {
	t.Parallel()

	t.Run("a window keeps what lived in it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&from=2026-03-02T00:00&to=2026-03-08T00:00")
		for _, want := range []string{
			">vm-1</a>",
			">vm-2</a>",
			"2 of 2 rows existed between 2026-03-02T00:00:00Z and 2026-03-08T00:00:00Z",
			`name="from" value="2026-03-02T00:00"`,
			`name="to" value="2026-03-08T00:00"`,
			`aria-current="true">over a window</a>`,
			// vm-2 lived a week whatever the window is.
			`<td class="number">168.00</td>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
		if form := fleetForm(t, body); strings.Contains(form, `name="at"`) {
			t.Errorf("the window asks for an instant as well:\n%s", form)
		}
		if strings.Contains(body, `>now</a>`) {
			t.Error("a window offers the instant now")
		}
	})

	t.Run("a window drops what ended before it or began after it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&from=2026-03-11T00:00:00Z&to=2026-03-12T00:00:00Z")
		if strings.Contains(body, ">vm-2</a>") || !strings.Contains(body, ">vm-1</a>") {
			t.Errorf("the window after vm-2 ended keeps the wrong rows:\n%s", body)
		}

		_, body, _ = get(t, handler, "/resources?status=all&from=2026-02-01T00:00:00Z&to=2026-02-15T00:00:00Z")
		if strings.Contains(body, ">vm-1</a>") ||
			!strings.Contains(body, "no resource of this page existed between 2026-02-01T00:00:00Z and 2026-02-15T00:00:00Z") {
			t.Errorf("the window before anything began keeps a row or does not say so:\n%s", body)
		}
	})

	t.Run("a window without a bound holds whatever lived", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&mode=window")
		for _, want := range []string{
			">vm-1</a>", ">vm-2</a>",
			"2 of 2 rows existed at some time",
			`aria-current="true">any time</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a window ignores an instant and the switch drops it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		// The instant would have dropped vm-2, which ended before it; the
		// window the request also names is what the page answers.
		_, body, _ := get(t, handler,
			"/resources?status=all&mode=window&from=2026-03-02T00:00:00Z&to=2026-03-08T00:00:00Z&at=2026-03-11T00:00:00Z")
		if !strings.Contains(body, ">vm-2</a>") ||
			!strings.Contains(body, "2 of 2 rows existed between 2026-03-02T00:00:00Z and 2026-03-08T00:00:00Z") {
			t.Errorf("the window did not answer alone:\n%s", body)
		}
		// The switch drops the window and keeps the instant of the request,
		// which is what the other way is read at.
		if !strings.Contains(body, `<a href="/resources?at=2026-03-11T00%3A00%3A00Z&amp;status=all">at an instant</a>`) {
			t.Errorf("the switch to the instant keeps the window:\n%s", body)
		}
	})

	t.Run("the switch to the window drops the instant", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&at=2026-03-05T00:00:00Z")
		if !strings.Contains(body, `<a href="/resources?mode=window&amp;status=all">over a window</a>`) {
			t.Errorf("the switch to the window keeps the instant:\n%s", body)
		}
	})

	t.Run("a window open on one side filters on that side", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, twoResources(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?status=all&from=2026-03-05T00:00:00Z")
		for _, want := range []string{
			"2 of 2 rows existed since 2026-03-05T00:00:00Z",
			`name="to" value=""`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}

		_, body, _ = get(t, handler, "/resources?status=all&to=2026-03-02T00:00:00Z")
		if !strings.Contains(body, "1 of 2 rows existed before 2026-03-02T00:00:00Z") {
			t.Errorf("an open start keeps the wrong rows:\n%s", body)
		}
	})

	t.Run("a window that ends before it starts is refused", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources?from=2026-03-08T00:00&to=2026-03-02T00:00")
		if status != http.StatusBadRequest || !strings.Contains(body, "the parameter to is not after from") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
		status, body, _ = get(t, handler, "/resources?from=soon")
		if status != http.StatusBadRequest || !strings.Contains(body, "the parameter from is not an instant") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
	})

	t.Run("the window presets carry the page and mark the one in effect", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?mode=window&status=all&resources.q=vm")
		for _, want := range []string{
			`<a href="/resources?from=2026-03-01T00%3A00%3A00Z&amp;mode=window&amp;resources.q=vm&amp;status=all&amp;to=2026-04-01T00%3A00%3A00Z">this month</a>`,
			`<a href="/resources?from=2026-02-01T00%3A00%3A00Z&amp;mode=window&amp;resources.q=vm&amp;status=all&amp;to=2026-03-01T00%3A00%3A00Z">last month</a>`,
			`<a href="/resources?from=2026-03-08T12%3A00%3A00Z&amp;mode=window&amp;resources.q=vm&amp;status=all&amp;to=2026-03-15T12%3A00%3A00Z">last 7 days</a>`,
			`<a href="/resources?mode=window&amp;resources.q=vm&amp;status=all" aria-current="true">any time</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}

		_, body, _ = get(t, handler, "/resources?from=2026-03-01T00:00:00Z&to=2026-04-01T00:00:00Z")
		if !strings.Contains(body, `aria-current="true">this month</a>`) {
			t.Error("the window in effect is not marked")
		}
		if !strings.Contains(body, `<a href="/resources?mode=window">any time</a>`) {
			t.Error("any time does not clear the window")
		}
		form := fleetForm(t, body)
		if strings.Contains(form, `type="hidden" name="from"`) || strings.Contains(form, `type="hidden" name="to"`) {
			t.Error("the fleet form carries its own inputs hidden")
		}
	})

	t.Run("the next link keeps the window", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.NextCursor = pointerTo("abc")
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?from=2026-03-01T00:00:00Z&to=2026-04-01T00:00:00Z")
		if !strings.Contains(body, `href="/resources?cursor=abc&amp;from=2026-03-01T00%3A00%3A00Z&amp;to=2026-04-01T00%3A00%3A00Z"`) {
			t.Errorf("the next link drops the window:\n%s", body)
		}
	})
}

// billDocument is a statement of two items, one that cost something and one
// that cost nothing, whose description only repeats its type and id.
func billDocument(t *testing.T) []byte {
	t.Helper()

	period := func(state, hours, vcpus, cost, modifier string) statements.Period {
		return statements.Period{
			State: state,
			Hours: money.NewAmount(mustDecimal(t, hours)),
			Usage: map[string]money.Quantity{"vcpus": money.NewQuantity(mustDecimal(t, vcpus))},
			Cost: map[string]money.Amount{
				"vcpus": money.NewAmount(mustDecimal(t, cost)),
				"total": money.NewAmount(mustDecimal(t, cost)),
			},
			StateModifier: money.NewQuantity(mustDecimal(t, modifier)),
		}
	}
	document := statements.Document{
		BillingPeriod: statements.BillingPeriod{From: "2026-03-01T00:00:00Z", To: "2026-04-01T00:00:00Z"},
		ProjectID:     "p-1",
		Platform:      "openstack",
		LineItems: []statements.LineItem{
			{
				ResourceType: "instance", ResourceID: "vm-3", Platform: "openstack",
				Description: "instance vm-3",
				Periods:     []statements.Period{period("shelved", "10", "2", "0", "0")},
				Total:       money.NewAmount(mustDecimal(t, "0")),
			},
			{
				ResourceType: "instance", ResourceID: "vm-4", Platform: "openstack",
				Description: "m1.small instance",
				Periods: []statements.Period{
					period("active", "24", "2", "12", "1"),
					period("shutoff", "6", "2", "1.5", "0.5"),
				},
				Total: money.NewAmount(mustDecimal(t, "13.5")),
			},
		},
		Total:    money.NewAmount(mustDecimal(t, "13.5")),
		Currency: "EUR",
	}

	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("building the statement document: %v", err)
	}
	return raw
}

// billedAs is one line item of a statement: the vcpus of one instance for a day
// under one application. An empty application leaves the member out of the
// document, which is how a line written before lines named one is stored.
func billedAs(t *testing.T, id, application, total string) statements.LineItem {
	t.Helper()

	return statements.LineItem{
		ResourceType: "instance", ResourceID: id, Platform: "openstack", Application: application,
		Description: "m1.small instance",
		Periods: []statements.Period{{
			State:         "active",
			Hours:         money.NewAmount(mustDecimal(t, "24")),
			Usage:         map[string]money.Quantity{"vcpus": money.NewQuantity(mustDecimal(t, "2"))},
			Cost:          map[string]money.Amount{"vcpus": money.NewAmount(mustDecimal(t, total))},
			StateModifier: money.NewQuantity(mustDecimal(t, "1")),
		}},
		Total: money.NewAmount(mustDecimal(t, total)),
	}
}

// billOf is a statement over the given line items, stored the way a run leaves
// it.
func billOf(t *testing.T, items ...statements.LineItem) store.Statement {
	t.Helper()

	total := decimal.Zero
	for _, item := range items {
		total = total.Add(item.Total.Decimal)
	}
	document, err := json.Marshal(statements.Document{
		BillingPeriod: statements.BillingPeriod{From: "2026-03-01T00:00:00Z", To: "2026-04-01T00:00:00Z"},
		ProjectID:     "p-1",
		Platform:      "openstack",
		LineItems:     items,
		Total:         money.NewAmount(total),
		Currency:      "EUR",
	})
	if err != nil {
		t.Fatalf("building the statement document: %v", err)
	}
	return store.Statement{Document: document, Total: total, Currency: "EUR"}
}

func TestBill(t *testing.T) {
	t.Parallel()

	statementPath := "/statement?run=" + testRunID.String() + "&key=" + url.QueryEscape(testKey)

	billStore := func(t *testing.T) *fakeStore {
		t.Helper()

		engine := fullStore(t)
		engine.statement = store.Statement{Document: billDocument(t), Total: mustDecimal(t, "13.5"), Currency: "EUR"}
		return engine
	}

	t.Run("the summary opens sorted by total and leads to the items", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, statementPath)
		for _, want := range []string{
			`<th class="number" aria-sort="descending"><a href="/statement?items.sort=total&amp;key=os-sim%2Fp-1&amp;run=` +
				testRunID.String() + `">total</a></th>`,
			`<td><a href="/statement?key=os-sim%2Fp-1&amp;open=li-1&amp;run=` + testRunID.String() +
				`#li-1"><code>vm-4</code></a></td>`,
			`<td>m1.small instance</td>`,
			`<td class="number">30.00</td>`,
			`<td class="number">13.50 EUR</td>`,
			`<td class="number zero">0.00 EUR</td>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the summary lacks %q:\n%s", want, body)
			}
		}
		if strings.Index(body, `<code>vm-4</code>`) > strings.Index(body, `<code>vm-3</code>`) {
			t.Error("the item that cost something is not first")
		}
	})

	t.Run("every block starts folded and the link opens one", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, statementPath)
		if strings.Contains(body, " open>") {
			t.Errorf("a block starts unfolded:\n%s", body)
		}

		_, body, _ = get(t, handler, statementPath+"&open=li-1")
		for _, want := range []string{
			`<details class="item" id="li-1" open>`,
			`<details class="item" id="li-0">`,
			`<input type="hidden" name="open" value="li-1">`,
			`<summary><span>instance <code>vm-4</code></span> <span class="muted">untagged</span> <span class="muted">m1.small instance</span><span class="total">13.50 EUR</span></summary>`,
			`<summary><span>instance <code>vm-3</code></span> <span class="muted">untagged</span><span class="total zero">0.00 EUR</span></summary>`,
			`<a href="/resource?cloud=os-sim&amp;id=vm-4&amp;type=instance">the resource's page</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the blocks lack %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "<dt>description</dt>") || strings.Contains(body, "instance vm-3</span>") {
			t.Error("a description that repeats the heading is printed")
		}
	})

	t.Run("a period is one row per metric and a total", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, statementPath)
		for _, want := range []string{
			"<tr>\n<td>active</td>\n<td class=\"number\">24.00</td>\n<td>vcpus</td>\n" +
				"<td class=\"number\">2.0000</td>\n<td class=\"number\">12.00</td>\n<td class=\"number\">1.0000</td>\n</tr>",
			"<tr class=\"subtotal\">\n<td>active</td>\n<td class=\"number\">24.00</td>\n<td>total</td>\n" +
				"<td class=\"number zero\"></td>\n<td class=\"number\">12.00</td>\n<td class=\"number\">1.0000</td>\n</tr>",
			`<td class="number zero">0.00</td>`,
			`<th class="number"><a href="/statement?key=os-sim%2Fp-1&amp;li-1.sort=-cost&amp;run=` +
				testRunID.String() + `">cost</a></th>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the metric rows lack %q:\n%s", want, body)
			}
		}
	})

	t.Run("a metric table sorts on its own", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, statementPath+"&li-1.sort=cost")
		block := body[strings.Index(body, `id="li-1"`):]
		if strings.Index(block, "1.50") > strings.Index(block, "12.00") {
			t.Errorf("the cheapest row is not first:\n%s", block)
		}
	})

	t.Run("filtering the summary filters the blocks", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, statementPath+"&items.q=vm-4")
		if strings.Count(body, `<details class="item"`) != 1 || !strings.Contains(body, `id="li-1"`) {
			t.Errorf("the blocks do not follow the filter:\n%s", body)
		}
		if !strings.Contains(body, "1 of 2 rows match") {
			t.Error("the summary does not count the filter")
		}
	})

	t.Run("a statement written before its lines named an application", func(t *testing.T) {
		t.Parallel()

		for _, c := range []struct {
			document []byte
			under    string
			filter   string
			want     []string
		}{
			{billDocument(t), "Line items", "&items.q=untagged", []string{"untagged", "untagged"}},
			{relatedCostDocument(t), "Related cost of <code>p-2</code>", "&rc-0.q=untagged", []string{"untagged"}},
		} {
			if bytes.Contains(c.document, []byte("application")) {
				t.Fatalf("the statement names an application, so it is not one written before the member existed:\n%s",
					c.document)
			}
			engine := fullStore(t)
			engine.statement = store.Statement{Document: c.document, Currency: "EUR"}
			handler, _ := serve(t, fullAPI(t), engine, testNow)

			assertApplications(t, handler, statementPath, c.under, c.want...)
			// The filter reads what the table prints and not what the document
			// stores, which is nothing.
			assertApplications(t, handler, statementPath+c.filter, c.under, c.want...)
		}
	})

	t.Run("one resource billed under two applications", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement = billOf(t, billedAs(t, "vm-4", "billing", "1.5"), billedAs(t, "vm-4", "shop", "12"))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		// The summary opens sorted by total, so the line that cost more is first.
		assertApplications(t, handler, statementPath, "Line items", "shop", "billing")
		_, body, _ := get(t, handler, statementPath)
		for _, want := range []string{
			`open=li-0&amp;run=` + testRunID.String() + `#li-0"><code>vm-4</code></a></td>` + "\n" + `<td class="application">billing</td>`,
			`open=li-1&amp;run=` + testRunID.String() + `#li-1"><code>vm-4</code></a></td>` + "\n" + `<td class="application">shop</td>`,
			`<details class="item" id="li-0">` + "\n" +
				`<summary><span>instance <code>vm-4</code></span> <span class="muted">billing</span> ` +
				`<span class="muted">m1.small instance</span><span class="total">1.50 EUR</span></summary>`,
			`<details class="item" id="li-1">` + "\n" +
				`<summary><span>instance <code>vm-4</code></span> <span class="muted">shop</span> ` +
				`<span class="muted">m1.small instance</span><span class="total">12.00 EUR</span></summary>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the bill lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("the application column sorts and filters", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement = billOf(t,
			billedAs(t, "vm-3", "", "3"), billedAs(t, "vm-4", "billing", "1.5"), billedAs(t, "vm-4", "shop", "12"))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, statementPath)
		want := `<th><a href="/statement?items.sort=application&amp;key=os-sim%2Fp-1&amp;run=` +
			testRunID.String() + `">application</a></th>`
		if !strings.Contains(body, want) {
			t.Errorf("the summary cannot be sorted by the application, want %q:\n%s", want, body)
		}
		assertApplications(t, handler, statementPath+"&items.sort=application", "Line items",
			"billing", "shop", "untagged")
		assertApplications(t, handler, statementPath+"&items.sort=-application", "Line items",
			"untagged", "shop", "billing")
		assertApplications(t, handler, statementPath+"&items.q=billing", "Line items", "billing")
		assertApplications(t, handler, statementPath+"&items.q=untagged", "Line items", "untagged")
		assertEmptiedRow(t, handler, statementPath+"&items.q=nomatch", "Line items")
	})

	t.Run("an application with markup in it", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement = billOf(t, billedAs(t, "vm-4", markedApplication, "12"))
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, statementPath)
		if strings.Contains(body, "<script") {
			t.Errorf("the page carries the application as markup:\n%s", body)
		}
		assertApplications(t, handler, statementPath, "Line items", escapedApplication)
		want := `<summary><span>instance <code>vm-4</code></span> <span class="muted">` + escapedApplication +
			`</span> <span class="muted">m1.small instance</span><span class="total">12.00 EUR</span></summary>`
		if !strings.Contains(body, want) {
			t.Errorf("the block's heading does not print the application as text, want %q:\n%s", want, body)
		}
	})

	t.Run("the golden statement flattens its periods", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, statementPath)
		for _, want := range []string{
			`<td class="number">744.00</td>`,
			"<td>disk_gb</td>\n<td class=\"number\">80.0000</td>\n<td class=\"number\">19.20</td>",
			"<td>total</td>\n<td class=\"number zero\"></td>\n<td class=\"number\">49.62</td>",
			`<details class="item" id="li-0">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the golden bill lacks %q:\n%s", want, body)
			}
		}
		if strings.Count(body, `<tr class="subtotal">`) != 3 {
			t.Errorf("the golden bill carries %d period totals, want 3", strings.Count(body, `<tr class="subtotal">`))
		}
	})

	t.Run("a related cost is a section of its own", func(t *testing.T) {
		t.Parallel()

		engine := fullStore(t)
		engine.statement = store.Statement{Document: relatedCostDocument(t), Total: mustDecimal(t, "12.00"), Currency: "EUR"}
		handler, _ := serve(t, fullAPI(t), engine, testNow)

		_, body, _ := get(t, handler, statementPath)
		for _, want := range []string{
			"<p>this section holds no line item</p>",
			`open=rc-0-li-0&amp;run=` + testRunID.String() + `#rc-0-li-0"><code>vm-2</code></a></td>`,
			`<details class="item" id="rc-0-li-0">`,
			`name="rc-0.q"`,
			`rc-0.sort=total`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the related section lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a key the page cannot read links no resource", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), billStore(t), testNow)

		_, body, _ := get(t, handler, "/statement?run="+testRunID.String()+"&key=nokey")
		if strings.Contains(body, "the resource's page") {
			t.Error("a statement without a cloud links a resource")
		}
	})
}

func TestHistoryWithoutCreate(t *testing.T) {
	t.Parallel()

	// orphan is the fixture's resource without a creation, the way the API
	// serves a history that starts without a create: no created_at, and the
	// first event at the instant the history opens with.
	orphan := func(t *testing.T) *fakeAPI {
		t.Helper()

		api := fullAPI(t)
		api.resources.Items[0].CreatedAt = nil
		api.resources.Items[0].FirstEventAt = testPeriod
		api.lifecycle.Resource.CreatedAt = nil
		api.lifecycle.Warnings = []string{"history_starts_without_create"}
		return api
	}

	t.Run("the listing shows the first event and counts the lifetime from it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, orphan(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		for _, want := range []string{
			"<td>2026-03-01T00:00:00Z, first event</td>\n<td>none</td>\n<td class=\"number\">348.00</td>",
			"; 1 row has no creation, because its history starts without a create: " +
				"it shows its first event instead, and its lifetime runs from that event</p>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the listing lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "<td>unknown</td>") {
			t.Errorf("the listing still calls the creation unknown:\n%s", body)
		}
	})

	t.Run("a fleet with every creation known is told about neither", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		for _, unwanted := range []string{"no creation", ", first event"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("a fleet with every creation known carries %q:\n%s", unwanted, body)
			}
		}
	})

	t.Run("an empty page counts nothing", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.Items = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/resources")
		if status != http.StatusOK || !strings.Contains(body, "no resource matched") {
			t.Errorf("status = %d, body:\n%s", status, body)
		}
		for _, unwanted := range []string{"no creation", "first event"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("an empty page carries %q:\n%s", unwanted, body)
			}
		}
	})

	t.Run("a row the API served without a first event stays unknown", func(t *testing.T) {
		t.Parallel()

		// A Reporting API older than first_event_at serves no such member,
		// which the client decodes as the zero instant.
		api := orphan(t)
		api.resources.Items[0].FirstEventAt = time.Time{}
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources")
		for _, want := range []string{
			"<td>unknown</td>\n<td>none</td>\n<td class=\"number\">unknown</td>",
			"; 1 row has no creation and no lifetime, because its history starts without a create " +
				"and the API served no first event for it</p>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the listing lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "first event</td>") {
			t.Errorf("the listing names a first event it was not served:\n%s", body)
		}

		_, body, _ = get(t, handler, "/project?id="+testProjectID.String())
		activity := section(t, body, "What this project ran", "Statements")
		for _, want := range []string{"<td>unknown</td>", `<td class="number">unknown</td>`} {
			if !strings.Contains(activity, want) {
				t.Errorf("the fold lacks %q:\n%s", want, activity)
			}
		}
	})

	t.Run("the instant and the window place the row at its first event", func(t *testing.T) {
		t.Parallel()

		api := orphan(t)
		api.resources.Items[0].FirstEventAt = testPeriod.Add(48 * time.Hour)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?at=2026-03-02T00:00:00Z")
		if strings.Contains(body, ">vm-1</a>") || !strings.Contains(body, "0 of 1 row existed at 2026-03-02T00:00:00Z") {
			t.Errorf("the row is on the page before its first event:\n%s", body)
		}

		_, body, _ = get(t, handler, "/resources?at=2026-03-03T00:00:00Z")
		for _, want := range []string{
			">vm-1</a>",
			"1 of 1 row existed at 2026-03-03T00:00:00Z",
			`<td class="number">300.00</td>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page at the first event lacks %q:\n%s", want, body)
			}
		}

		_, body, _ = get(t, handler, "/resources?from=2026-02-01T00:00:00Z&to=2026-03-03T00:00:00Z")
		if !strings.Contains(body, "no resource of this page existed between 2026-02-01T00:00:00Z and 2026-03-03T00:00:00Z") {
			t.Errorf("a window ending at the first event keeps the row:\n%s", body)
		}
	})

	t.Run("sorting and filtering by the creation place the first event among the creations", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		second := api.resources.Items[0]
		second.ResourceId, second.CreatedAt, second.FirstEventAt = "vm-2", nil, testPeriod.Add(-24*time.Hour)
		api.resources.Items = append(api.resources.Items, second)
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resources?resources.sort=created")
		earlier, later := strings.Index(body, ">vm-2</a>"), strings.Index(body, ">vm-1</a>")
		if earlier < 0 || later < 0 || earlier > later {
			t.Errorf("sorting by the creation does not put the earlier first event first:\n%s", body)
		}

		_, body, _ = get(t, handler, "/resources?resources.q=first+event")
		if !strings.Contains(body, ">vm-2</a>") || strings.Contains(body, ">vm-1</a>") {
			t.Errorf("filtering for the first event keeps the wrong rows:\n%s", body)
		}
	})

	t.Run("the project page folds the row open from its first event", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, orphan(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		activity := section(t, body, "What this project ran", "Statements")
		for _, want := range []string{"<td>2026-03-01T00:00:00Z, first event</td>", `<td class="number">348.00</td>`} {
			if !strings.Contains(activity, want) {
				t.Errorf("the fold lacks %q:\n%s", want, activity)
			}
		}
	})

	t.Run("a project window before the first event folds nothing", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, orphan(t), fullStore(t), testNow)

		// Taken to have existed all along, the row would be folded here.
		_, body, _ := get(t, handler,
			"/project?id="+testProjectID.String()+"&from=2026-02-01T00:00&to=2026-02-15T00:00")
		activity := section(t, body, "What this project ran", "Statements")
		if strings.Contains(activity, ">vm-1</a>") || !strings.Contains(activity, "<td>instance</td>") {
			t.Errorf("a window before the first event folds the row open:\n%s", activity)
		}
	})

	t.Run("a project without resources folds nothing", func(t *testing.T) {
		t.Parallel()

		api := fullAPI(t)
		api.resources.Items = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		status, body, _ := get(t, handler, "/project?id="+testProjectID.String())
		activity := section(t, body, "What this project ran", "Statements")
		if status != http.StatusOK || !strings.Contains(activity, "<td>instance</td>") {
			t.Errorf("status = %d, the fold:\n%s", status, activity)
		}
		for _, unwanted := range []string{"first event", "unknown"} {
			if strings.Contains(activity, unwanted) {
				t.Errorf("an empty fold carries %q:\n%s", unwanted, activity)
			}
		}
	})

	t.Run("a first event the client could not decode fails both pages", func(t *testing.T) {
		t.Parallel()

		endpoint := "https://api.example/api/v1/resources"
		api := fullAPI(t)
		// What the client returns for a first_event_at that is not an instant.
		api.resourcesErr = fmt.Errorf("decoding the answer of %s: %w", endpoint, errors.New(
			`parsing time "yesterday" as "2006-01-02T15:04:05Z07:00": cannot parse "yesterday" as "2006"`))
		handler, logged := serve(t, api, fullStore(t), testNow)

		for _, path := range []string{"/resources", "/project?id=" + testProjectID.String()} {
			status, body, _ := get(t, handler, path)
			if status != http.StatusBadGateway {
				t.Errorf("%s: status = %d, body:\n%s", path, status, body)
			}
			assertLoggedOnly(t, path, body, "the Reporting API call failed", endpoint)
		}
		if !strings.Contains(logged.String(), endpoint) {
			t.Errorf("the log does not name the endpoint:\n%s", logged.String())
		}
	})

	t.Run("the resource page names the first event and counts from it", func(t *testing.T) {
		t.Parallel()

		api := orphan(t)
		later := api.lifecycle.Events[0]
		later.EventType, later.Timestamp = "instance.power_on", testPeriod.Add(48*time.Hour)
		// The later event is served first, and the page still finds the earliest.
		api.lifecycle.Events = []httpapi.StoredEvent{later, api.lifecycle.Events[0]}
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resource?cloud=os-sim&type=instance&id=vm-1")
		for _, want := range []string{
			"<dt>created</dt><dd>unknown, the history starts with instance.create.end at 2026-03-01T00:00:00Z</dd>",
			"<dt>lifetime</dt><dd>348.00 hours since the first event</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a resource with a creation counts from it", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resource?cloud=os-sim&type=instance&id=vm-1")
		for _, want := range []string{
			"<dt>created</dt><dd>2026-03-01T00:00:00Z</dd>",
			"<dt>lifetime</dt><dd>348.00 hours</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page lacks %q:\n%s", want, body)
			}
		}
	})

	t.Run("a history without any event is unknown throughout", func(t *testing.T) {
		t.Parallel()

		api := orphan(t)
		api.lifecycle.Events = nil
		handler, _ := serve(t, api, fullStore(t), testNow)

		_, body, _ := get(t, handler, "/resource?cloud=os-sim&type=instance&id=vm-1")
		if !strings.Contains(body, "<dt>created</dt><dd>unknown</dd>") ||
			!strings.Contains(body, "<dt>lifetime</dt><dd>unknown</dd>") {
			t.Errorf("the page guesses at a history it does not have:\n%s", body)
		}
	})
}

// wantSecurityHeaders is what every response of the page port carries, written
// out here so that a change of a value has to change this test.
var wantSecurityHeaders = map[string]string{
	"Cache-Control":           "no-store",
	"Content-Security-Policy": "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
	"X-Content-Type-Options":  "nosniff",
	"X-Frame-Options":         "DENY",
	"Referrer-Policy":         "no-referrer",
}

// assertSecurityHeaders checks one answer against wantSecurityHeaders.
func assertSecurityHeaders(t *testing.T, name string, header http.Header) {
	t.Helper()

	for key, want := range wantSecurityHeaders {
		if got := header.Get(key); got != want {
			t.Errorf("%s: %s = %q, want %q", name, key, got, want)
		}
	}
}

// TestEveryRouteCarriesTheSecurityHeaders walks what the router registered, so
// a route added later is covered without touching this test.
func TestEveryRouteCarriesTheSecurityHeaders(t *testing.T) {
	t.Parallel()

	handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)
	routes, ok := handler.(chi.Routes)
	if !ok {
		t.Fatalf("the router is a %T, which does not list its routes", handler)
	}

	walked := 0
	walk := func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		walked++
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, route, nil))
		assertSecurityHeaders(t, method+" "+route, recorder.Header())
		return nil
	}
	if err := chi.Walk(routes, walk); err != nil {
		t.Fatalf("walking the routes: %v", err)
	}
	if walked == 0 {
		t.Fatal("the walk visited no route")
	}
}

func TestEveryAnswerCarriesTheSecurityHeaders(t *testing.T) {
	t.Parallel()

	refusing, err := NewRouter(Options{SignIn: refuse, API: &fakeAPI{}, Store: &fakeStore{}})
	if err != nil {
		t.Fatalf("building the console: %v", err)
	}
	admitting, _ := serve(t, &fakeAPI{}, &fakeStore{}, testNow)
	panicking, _ := serve(t, panickingAPI{fakeAPI: &fakeAPI{}}, &fakeStore{}, testNow)
	form := strings.NewReader(url.Values{"theme": {"dark"}, "back": {"/"}}.Encode())

	cases := []struct {
		name    string
		handler http.Handler
		request *http.Request
		want    int
	}{
		{"a refused request", refusing, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusUnauthorized},
		{"an unknown path", admitting, httptest.NewRequest(http.MethodGet, "/nowhere", nil), http.StatusNotFound},
		{"a wrong method", admitting, httptest.NewRequest(http.MethodGet, themeRoute, nil), http.StatusMethodNotAllowed},
		{"a redirect", admitting, httptest.NewRequest(http.MethodPost, themeRoute, form), http.StatusSeeOther},
		{"a panic", panicking, httptest.NewRequest(http.MethodGet, "/projects", nil), http.StatusInternalServerError},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			if c.request.Method == http.MethodPost {
				c.request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			recorder := httptest.NewRecorder()
			c.handler.ServeHTTP(recorder, c.request)

			if recorder.Code != c.want {
				t.Fatalf("status = %d, want %d", recorder.Code, c.want)
			}
			assertSecurityHeaders(t, c.name, recorder.Header())
		})
	}
}

// countingRouter builds the console over a counter a test can scrape.
func countingRouter(t *testing.T, signIn func(http.Handler) http.Handler, api API) (http.Handler, *metrics.Metrics) {
	t.Helper()

	m := metrics.New(prometheus.NewRegistry())
	handler, err := NewRouter(Options{
		Logger:  slog.New(slog.DiscardHandler),
		SignIn:  signIn,
		Metrics: m,
		API:     api,
		Store:   fullStore(t),
		Now:     func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("building the console: %v", err)
	}
	return handler, m
}

// scrape reads the exposition of m.
func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()

	recorder := httptest.NewRecorder()
	m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("scrape status = %d, want %d", recorder.Code, http.StatusOK)
	}
	return recorder.Body.String()
}

func TestRequestCounter(t *testing.T) {
	t.Parallel()

	t.Run("a served page counts under its route and carries no part of the query", func(t *testing.T) {
		t.Parallel()

		handler, m := countingRouter(t, admit, fullAPI(t))

		if status := statusFor(handler, http.MethodGet, "/project?id="+testProjectID.String()); status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}

		got := scrape(t, m)
		if want := `tally_console_requests_total{route="/project",status="200"} 1`; !strings.Contains(got, want) {
			t.Errorf("the scrape does not carry %q:\n%s", want, got)
		}
		if strings.Contains(got, testProjectID.String()) {
			t.Errorf("the scrape carries the id of the query:\n%s", got)
		}
	})

	unmatched := []struct {
		name, path, want string
	}{
		{"an unknown path", "/nowhere", `tally_console_requests_total{route="unmatched",status="404"} 1`},
		{"a wrong method", themeRoute, `tally_console_requests_total{route="unmatched",status="405"} 1`},
	}
	for _, c := range unmatched {
		t.Run(c.name+" counts as unmatched", func(t *testing.T) {
			t.Parallel()

			handler, m := countingRouter(t, admit, fullAPI(t))
			statusFor(handler, http.MethodGet, c.path)

			if got := scrape(t, m); !strings.Contains(got, c.want) {
				t.Errorf("the scrape does not carry %q:\n%s", c.want, got)
			}
		})
	}

	t.Run("a panic counts under its route", func(t *testing.T) {
		t.Parallel()

		handler, m := countingRouter(t, admit, panickingAPI{fakeAPI: &fakeAPI{}})
		statusFor(handler, http.MethodGet, "/projects")

		want := `tally_console_requests_total{route="/projects",status="500"} 1`
		if got := scrape(t, m); !strings.Contains(got, want) {
			t.Errorf("the scrape does not carry %q:\n%s", want, got)
		}
	})

	t.Run("a refused request adds no sample", func(t *testing.T) {
		t.Parallel()

		handler, m := countingRouter(t, refuse, fullAPI(t))
		statusFor(handler, http.MethodGet, "/projects")

		if got := scrape(t, m); strings.Contains(got, "tally_console_requests_total{") {
			t.Errorf("the scrape carries a sample for a refused request:\n%s", got)
		}
	})

	t.Run("a router without metrics serves its pages", func(t *testing.T) {
		t.Parallel()

		handler, _ := serve(t, fullAPI(t), fullStore(t), testNow)

		if status := statusFor(handler, http.MethodGet, "/projects"); status != http.StatusOK {
			t.Errorf("status = %d, want %d", status, http.StatusOK)
		}
	})
}

func TestErrorPageShowsTextBelow500Only(t *testing.T) {
	t.Parallel()

	problem := func(status int, detail string) error {
		return &reporting.ProblemError{Status: status, Type: "about:blank", Title: "refused", Detail: detail}
	}
	projectPage := "/project?id=" + testProjectID.String()
	const hiddenDetail = "the detail of the problem"

	cases := []struct {
		name    string
		path    string
		fail    func(api *fakeAPI, engine *fakeStore)
		status  int
		heading string
		// page is what the page has to carry beside the heading, and hidden what
		// it may not. logged is what the log has to carry.
		page, hidden, logged []string
	}{
		{
			name: "a transport failure of the API",
			path: projectPage,
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.projectErr = fmt.Errorf("calling http://127.0.0.1:1/api/v1/projects/%s: %w",
					testProjectID, errors.New("connection refused"))
			},
			status:  http.StatusBadGateway,
			heading: "the Reporting API call failed",
			page:    []string{loggedNotice},
			hidden:  []string{"127.0.0.1:1", "connection refused"},
			logged:  []string{"127.0.0.1:1", "connection refused"},
		},
		{
			name: "an engine read, which stays in the provenance panel",
			path: "/",
			fail: func(_ *fakeAPI, engine *fakeStore) {
				engine.periodsErr = errors.New("ListPeriods: connection refused")
			},
			status:  http.StatusServiceUnavailable,
			heading: "the engine database could not be read",
			page:    []string{loggedNotice, "ListPeriods"},
			hidden:  []string{"connection refused"},
			logged:  []string{"ListPeriods: connection refused"},
		},
		{
			name: "a stored document that is no JSON",
			path: "/statement?run=" + testRunID.String() + "&key=" + url.QueryEscape(testKey),
			fail: func(_ *fakeAPI, engine *fakeStore) {
				engine.statement = store.Statement{Document: []byte("not json at all"), Currency: "EUR"}
			},
			status:  http.StatusServiceUnavailable,
			heading: "the stored document could not be read",
			page:    []string{loggedNotice},
			hidden:  []string{"invalid character"},
			logged:  []string{"invalid character"},
		},
		{
			name:    "an API problem of status 401",
			path:    projectPage,
			fail:    func(api *fakeAPI, _ *fakeStore) { api.projectErr = problem(http.StatusUnauthorized, hiddenDetail) },
			status:  http.StatusBadGateway,
			heading: "the Reporting API refused the configured token",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name:    "an API problem of status 403",
			path:    projectPage,
			fail:    func(api *fakeAPI, _ *fakeStore) { api.projectErr = problem(http.StatusForbidden, hiddenDetail) },
			status:  http.StatusBadGateway,
			heading: "the Reporting API refused the configured token",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name: "an API problem of status 500",
			path: projectPage,
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.projectErr = problem(http.StatusInternalServerError, hiddenDetail)
			},
			status:  http.StatusBadGateway,
			heading: "the Reporting API call failed",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name: "an API problem of status 400 keeps its status and its text",
			path: projectPage,
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.projectErr = problem(http.StatusBadRequest, "the cursor is not valid")
			},
			status:  http.StatusBadRequest,
			heading: "the Reporting API refused the request",
			page:    []string{"the cursor is not valid"},
			hidden:  []string{loggedNotice},
			logged:  []string{"the cursor is not valid"},
		},
		{
			name: "an API problem of status 422 keeps its status and its text",
			path: projectPage,
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.projectErr = problem(http.StatusUnprocessableEntity, "the window is too wide")
			},
			status:  http.StatusUnprocessableEntity,
			heading: "the Reporting API refused the request",
			page:    []string{"the window is too wide"},
			hidden:  []string{loggedNotice},
			logged:  []string{"the window is too wide"},
		},
		{
			name: "a resource history above the API's bound",
			path: "/resource?cloud=os-sim&type=instance&id=vm-1",
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.lifecycleErr = &reporting.ProblemError{
					Status: http.StatusUnprocessableEntity, Type: apiproblem.TypeHistoryTooLong,
					Title: "History too long", Detail: hiddenDetail,
				}
			},
			status:  http.StatusBadGateway,
			heading: "the Reporting API refuses a read this large",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name: "an event grouping above the API's bound",
			path: "/",
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.eventStatsErr = &reporting.ProblemError{
					Status: http.StatusUnprocessableEntity, Type: apiproblem.TypeResultTooLarge,
					Title: "Result too large", Detail: hiddenDetail,
				}
			},
			status:  http.StatusBadGateway,
			heading: "the Reporting API refuses a read this large",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name: "an API problem of status 405, which only the console's own call causes",
			path: projectPage,
			fail: func(api *fakeAPI, _ *fakeStore) {
				api.projectErr = problem(http.StatusMethodNotAllowed, hiddenDetail)
			},
			status:  http.StatusBadGateway,
			heading: "the Reporting API call failed",
			page:    []string{loggedNotice},
			hidden:  []string{hiddenDetail},
			logged:  []string{hiddenDetail},
		},
		{
			name:    "an API problem of status 404 keeps its text",
			path:    projectPage,
			fail:    func(api *fakeAPI, _ *fakeStore) { api.projectErr = problem(http.StatusNotFound, "no such project") },
			status:  http.StatusNotFound,
			heading: "the Reporting API holds nothing under that id",
			page:    []string{"no such project"},
			hidden:  []string{loggedNotice},
			logged:  []string{"no such project"},
		},
		{
			name:    "a missing parameter is named",
			path:    "/project",
			status:  http.StatusBadRequest,
			heading: "a required parameter is missing or unreadable",
			page:    []string{"the parameter id is missing"},
			hidden:  []string{loggedNotice},
			logged:  []string{"the parameter id is missing"},
		},
		{
			name: "a run id nothing is stored under keeps the store's message",
			path: "/run?id=" + testRunID.String(),
			fail: func(_ *fakeAPI, engine *fakeStore) {
				engine.runErr = fmt.Errorf("GetRun: %w", pgx.ErrNoRows)
			},
			status:  http.StatusNotFound,
			heading: "nothing is stored under that key",
			page:    []string{"GetRun: no rows in result set"},
			hidden:  []string{loggedNotice},
			logged:  []string{"GetRun: no rows in result set"},
		},
		{
			name:    "an unknown path is named",
			path:    "/nowhere",
			status:  http.StatusNotFound,
			heading: "no such page",
			page:    []string{"the path /nowhere is not part of the console"},
			hidden:  []string{loggedNotice},
			logged:  []string{"the path /nowhere is not part of the console"},
		},
		{
			name:    "a wrong method is named",
			path:    themeRoute,
			status:  http.StatusMethodNotAllowed,
			heading: "the method is not allowed",
			page:    []string{"does not answer GET"},
			hidden:  []string{loggedNotice},
			logged:  []string{"does not answer GET"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			api, engine := fullAPI(t), fullStore(t)
			if c.fail != nil {
				c.fail(api, engine)
			}
			handler, logged := serve(t, api, engine, testNow)

			status, body, _ := get(t, handler, c.path)

			if status != c.status {
				t.Errorf("status = %d, want %d:\n%s", status, c.status, body)
			}
			for _, want := range append([]string{c.heading}, c.page...) {
				if !strings.Contains(body, want) {
					t.Errorf("the page does not carry %q:\n%s", want, body)
				}
			}
			for _, unwanted := range c.hidden {
				if strings.Contains(body, unwanted) {
					t.Errorf("the page carries %q:\n%s", unwanted, body)
				}
			}
			for _, want := range c.logged {
				if !strings.Contains(logged.String(), want) {
					t.Errorf("the log does not carry %q:\n%s", want, logged.String())
				}
			}
		})
	}
}

// TestErrorPageHidesTheTextAtExactly500 holds the line where the text goes: no
// route under test reaches fail with 500, but an untagged failure, a missing
// template and an unreadable stylesheet all do.
func TestErrorPageHidesTheTextAtExactly500(t *testing.T) {
	t.Parallel()

	pages, err := parsePages()
	if err != nil {
		t.Fatalf("parsing the pages: %v", err)
	}
	h := &handlers{logger: slog.New(slog.DiscardHandler), pages: pages}

	rec := httptest.NewRecorder()
	h.failFrom(rec, httptest.NewRequest(http.MethodGet, "/", nil),
		errors.New("dial tcp db.internal:5432: connection refused"), nil)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	assertLoggedOnly(t, "the untagged failure", rec.Body.String(), "the page could not be built",
		"db.internal", "connection refused")
}
