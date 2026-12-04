package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/reporting/audit"
	"github.com/b42labs/tally/internal/reporting/auth"
	"github.com/b42labs/tally/internal/reporting/httpapi/problem"
	"github.com/b42labs/tally/internal/reporting/ingest"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/registry"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// projectRefreshRoute is the route these tests post to.
const projectRefreshRoute = "/api/v1/project-refreshes"

// The clouds the refresh tests configure: one whose entry registers the
// projects of its platform, one whose entry does not, and one the clouds file
// does not name.
const (
	registeringCloud = "os-a"
	otherCloud       = "os-b"
	silentCloud      = "os-off"
	unknownCloud     = "os-z"
)

func TestRefreshProjectOverHTTP(t *testing.T) {
	db := storetest.NewDB(t)
	fake := &refreshFake{
		syncFake: &syncFake{},
		projects: map[string]reconciliation.ObservedProject{
			"p-1": {ExternalID: "p-1", Name: "alpha", Facts: map[string]any{"domain_id": "d-1", "parent_id": "d-1"}},
			"p-7": {ExternalID: "p-7", Name: "eta", Facts: map[string]any{"domain_id": "d-1", "parent_id": nil}},
		},
		failures: map[string]error{"p-500": errors.New("keystone timed out")},
	}
	syncer := refreshingSyncerOver(db.Store, fake)
	logs := &lockedBuffer{}
	a := newRefreshAPI(t, db.Store, syncer, auth.ModeEnforced, logs)
	credential, token := seedIngestCredential(t, a.queries, fixturePlatform, registeringCloud)
	_, otherToken := seedIngestCredential(t, a.queries, fixturePlatform, otherCloud)

	t.Run("registers the project its cloud reports and then leaves it unchanged", func(t *testing.T) {
		rec := a.call(t, http.MethodPost, projectRefreshRoute, token, refreshBody(registeringCloud, "p-1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		result := decodeRefresh(t, rec)
		if result.Outcome != Registered {
			t.Errorf("outcome = %s, want %s", result.Outcome, Registered)
		}
		if result.Project.Name == nil || *result.Project.Name != "alpha" {
			t.Errorf("project.name = %v, want alpha", result.Project.Name)
		}
		if result.Project.Cloud != registeringCloud || result.Project.ExternalId != "p-1" {
			t.Errorf("project = (%s, %s), want (%s, p-1)", result.Project.Cloud, result.Project.ExternalId,
				registeringCloud)
		}
		if got, want := auditActors(t, a, result.Project.Id), []string{credential.String()}; !slices.Equal(got, want) {
			t.Errorf("the audit actors = %v, want %v", got, want)
		}

		rec = a.call(t, http.MethodPost, projectRefreshRoute, token, refreshBody(registeringCloud, "p-1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("the second status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if again := decodeRefresh(t, rec); again.Outcome != Unchanged {
			t.Errorf("the second outcome = %s, want %s", again.Outcome, Unchanged)
		}
	})

	t.Run("refuses a credential of another cloud before it asks the platform", func(t *testing.T) {
		before := fake.callCount()

		rec := a.call(t, http.MethodPost, projectRefreshRoute, otherToken, refreshBody(registeringCloud, "p-1"))

		assertProblem(t, rec, http.StatusForbidden, problem.TypeForbidden)
		assertDetail(t, rec, "this credential reports for another cloud")
		if got := fake.callCount(); got != before {
			t.Errorf("the platform was asked %d times, want never", got-before)
		}
	})

	t.Run("answers 404 for a cloud or a project it cannot refresh", func(t *testing.T) {
		_, unknownToken := seedIngestCredential(t, a.queries, fixturePlatform, unknownCloud)
		_, silentToken := seedIngestCredential(t, a.queries, fixturePlatform, silentCloud)
		tests := []struct {
			name, cloud, token, externalID, detail string
		}{
			{
				"a cloud the clouds file does not name", unknownCloud, unknownToken, "p-1",
				"the configuration names no such cloud",
			},
			{
				"a cloud whose entry registers no projects", silentCloud, silentToken, "p-1",
				"the configuration does not register the projects of this cloud",
			},
			{
				"a project the cloud does not hold", registeringCloud, token, "p-gone",
				"the cloud holds no such project",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				rec := a.call(t, http.MethodPost, projectRefreshRoute, tt.token, refreshBody(tt.cloud, tt.externalID))

				assertProblem(t, rec, http.StatusNotFound, problem.TypeNotFound)
				assertDetail(t, rec, tt.detail)
			})
		}
	})

	t.Run("answers a failed read 500 and logs why without answering it", func(t *testing.T) {
		rec := a.call(t, http.MethodPost, projectRefreshRoute, token, refreshBody(registeringCloud, "p-500"))

		assertProblem(t, rec, http.StatusInternalServerError, problem.TypeInternal)
		assertDetail(t, rec, "the project refresh failed")
		if strings.Contains(rec.Body.String(), "keystone timed out") {
			t.Errorf("the body %s carries the platform's reason, want it logged only", rec.Body)
		}
		line := logs.lineWith(t, "refreshing a project")
		if line == nil {
			t.Fatalf("no log line says %q; logs:\n%s", "refreshing a project", logs.String())
		}
		for key, want := range map[string]string{
			"cloud": registeringCloud, "external_id": "p-500",
		} {
			if line[key] != want {
				t.Errorf("the log line's %s = %v, want %q", key, line[key], want)
			}
		}
		if reason, _ := line["error"].(string); !strings.Contains(reason, "keystone timed out") {
			t.Errorf("the log line's error = %q, want it to carry %q", reason, "keystone timed out")
		}
	})

	t.Run("refuses a body the contract does not take before it asks the platform", func(t *testing.T) {
		before := fake.callCount()
		bodies := map[string]string{
			"an id that leaves the path": `{"cloud": "os-a", "external_id": "../users"}`,
			"a body without an id":       `{"cloud": "os-a"}`,
			"an empty id":                `{"cloud": "os-a", "external_id": ""}`,
		}
		for name, body := range bodies {
			t.Run(name, func(t *testing.T) {
				rec := a.call(t, http.MethodPost, projectRefreshRoute, token, []byte(body))

				if rec.Code != http.StatusBadRequest {
					t.Errorf("status = %d, want 400; body %s", rec.Code, rec.Body)
				}
			})
		}
		if got := fake.callCount(); got != before {
			t.Errorf("the platform was asked %d times, want never", got-before)
		}
	})

	t.Run("refuses a request without an ingest credential", func(t *testing.T) {
		_, adminToken := seedAPIToken(t, a.queries, auth.RoleAdmin, nil)

		for name, bearer := range map[string]string{"an admin token": adminToken, "no token": ""} {
			t.Run(name, func(t *testing.T) {
				rec := a.call(t, http.MethodPost, projectRefreshRoute, bearer, refreshBody(registeringCloud, "p-1"))

				assertProblem(t, rec, http.StatusUnauthorized, problem.TypeUnauthorized)
			})
		}
	})

	t.Run("refreshes on behalf of the service with authentication disabled", func(t *testing.T) {
		open := newRefreshAPI(t, db.Store, syncer, auth.ModeDisabled, &lockedBuffer{})

		rec := open.call(t, http.MethodPost, projectRefreshRoute, "", refreshBody(registeringCloud, "p-7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		result := decodeRefresh(t, rec)
		if got, want := auditActors(t, open, result.Project.Id), []string{audit.ActorInternal}; !slices.Equal(got, want) {
			t.Errorf("the audit actors = %v, want %v", got, want)
		}
	})
}

// refreshFake is a sync fake whose platform also reads one project, the way
// the adapter of a cloud whose entry sets register_projects does. It counts
// what it was asked, which is how a refusal is held to asking nothing.
type refreshFake struct {
	*syncFake
	projects map[string]reconciliation.ObservedProject
	failures map[string]error

	mu    sync.Mutex
	calls int
}

func (f *refreshFake) ProjectFactsMember() string { return "keystone" }

func (f *refreshFake) ListProjects(context.Context, map[string]any) ([]reconciliation.ObservedProject, error) {
	return nil, errors.New("the refresh tests list no projects")
}

func (f *refreshFake) Project(_ context.Context, _ map[string]any, externalID string,
) (reconciliation.ObservedProject, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	if err, ok := f.failures[externalID]; ok {
		return reconciliation.ObservedProject{}, err
	}
	if project, ok := f.projects[externalID]; ok {
		return project, nil
	}
	return reconciliation.ObservedProject{}, fmt.Errorf("no project %s: %w", externalID,
		reconciliation.ErrProjectNotFound)
}

// callCount is how often the fake was asked for a project.
func (f *refreshFake) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// refreshingSyncerOver builds a Syncer over two clouds of fake: one whose entry
// registers its projects and one whose entry does not.
func refreshingSyncerOver(s *store.Store, fake *refreshFake) *reconciliation.Syncer {
	cfg := reconciliation.Config{Clouds: []reconciliation.CloudConfig{
		{Cloud: registeringCloud, Platform: fixturePlatform, Adapter: syncAdapterName, RegisterProjects: true},
		{Cloud: silentCloud, Platform: fixturePlatform, Adapter: syncAdapterName},
	}}
	return reconciliation.New(s, ingest.New(registry.New(), false, nil, nil), cfg,
		map[string]reconciliation.Adapter{syncAdapterName: fake}, time.Now, 0, nil)
}

// newRefreshAPI builds the full router over s in the given authentication mode
// with syncer behind it, writing its log to logs. The shared harness discards
// the log and wires a Syncer over no cloud, so a test that reads either builds
// its router here.
func newRefreshAPI(t *testing.T, s *store.Store, syncer *reconciliation.Syncer, mode auth.Mode,
	logs *lockedBuffer,
) api {
	t.Helper()

	q := sqlcgen.New(s.Pool())
	handler, err := NewRouter(Options{
		Logger:             slog.New(slog.NewJSONHandler(logs, nil)),
		DB:                 s,
		UnhealthyThreshold: time.Minute,
		Queries:            q,
		Store:              s,
		AuthMode:           mode,
		InternalToken:      internalToken,
		Authenticator:      auth.NewStaticTokenAuthenticator(q),
		Pipeline:           ingest.New(registry.New(), false, nil, nil),
		Syncer:             syncer,
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	return api{store: s, queries: q, handler: handler}
}

// refreshBody is the body a collector posts for one project.
func refreshBody(cloud, externalID string) []byte {
	return fmt.Appendf(nil, `{"cloud": %q, "external_id": %q}`, cloud, externalID)
}

// decodeRefresh reads the answer of a refresh that succeeded.
func decodeRefresh(t *testing.T, rec *httptest.ResponseRecorder) ProjectRefreshResult {
	t.Helper()

	var result ProjectRefreshResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decoding the body %q: %v", rec.Body.String(), err)
	}
	return result
}

// auditActors is who every audit row about one project names, oldest first.
func auditActors(t *testing.T, a api, projectID uuid.UUID) []string {
	t.Helper()

	rows, err := a.store.Pool().Query(t.Context(),
		`SELECT actor FROM audit_log WHERE object_id = $1 ORDER BY id`, projectID.String())
	if err != nil {
		t.Fatalf("reading the audit rows of %s: %v", projectID, err)
	}
	defer rows.Close()

	var actors []string
	for rows.Next() {
		var actor string
		if err := rows.Scan(&actor); err != nil {
			t.Fatalf("scanning an audit row: %v", err)
		}
		actors = append(actors, actor)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the audit rows of %s: %v", projectID, err)
	}
	return actors
}

// lockedBuffer is a log destination a test reads back. The router writes to it
// from the request's goroutine, so it is guarded all the same.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// lineWith is the first JSON log line whose msg is message, or nil.
func (b *lockedBuffer) lineWith(t *testing.T, message string) map[string]any {
	t.Helper()

	for raw := range strings.SplitSeq(b.String(), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("decoding the log line %q: %v", raw, err)
		}
		if line["msg"] == message {
			return line
		}
	}
	return nil
}
