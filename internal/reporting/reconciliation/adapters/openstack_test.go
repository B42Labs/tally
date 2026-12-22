package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
)

// testCloud is the clouds.yaml entry every test here authenticates with, and
// therefore the os_cloud every adapter_config names.
const testCloud = "tally-test"

// testRegion is the region the written clouds.yaml asks for and the recorded
// catalog answers with. The two have to agree: a region the catalog does not
// publish reads exactly like a service the cloud does not run.
const testRegion = "RegionOne"

// endpointHost is what the recorded catalog holds where the live server belongs.
// A test server's address exists only once it listens, so no fixture can record
// it and the helper substitutes it at serve time. The pagination links inside
// the recorded listings hold it for the same reason.
const endpointHost = "https://openstack.invalid"

// The paths the recorded catalog's endpoints put each listing at. A test names
// the listing it wants answered by its path, so the endpoint prefixes a
// deployment publishes stay in one place.
const (
	// computeVersionPath is the nova endpoint itself, where the version document
	// that names the microversion range it speaks is published.
	computeVersionPath = "/compute/v2.1/"
	serversPath        = "/compute/v2.1/servers/detail"
	flavorsPath        = "/compute/v2.1/flavors/detail"
	volumesPath        = "/volume/v3/volumes/detail"
	volumeTypesPath    = "/volume/v3/types"
	snapshotsPath      = "/volume/v3/snapshots/detail"
	backupsPath        = "/volume/v3/backups/detail"
	floatingIPsPath    = "/network/v2.0/floatingips"
	routersPath        = "/network/v2.0/routers"
	portsPath          = "/network/v2.0/ports"
	imagesPath         = "/image/v2/images"
	loadBalancersPath  = "/load-balancer/v2.0/lbaas/loadbalancers"
	sharesPath         = "/share/v2/shares/detail"
	projectsPath       = "/identity/v3/projects"
	// gatewayPath is the bucket resource of the gateway's admin API, which no
	// catalog names. The rgw_admin of the written clouds.yaml does.
	gatewayPath = "/rgw/admin/bucket"
)

// keystoneToken renders the recorded token document for a running server:
// endpointHost becomes the server's own address, every service type named in
// missing is dropped from the catalog, which is how a test builds a cloud that
// does not run that service, and every role name not in roles is dropped from
// the token, which is how a test builds an account that may not see every
// project.
func keystoneToken(t *testing.T, serverURL string, missing, roles []string) []byte {
	t.Helper()

	recorded, err := os.ReadFile(filepath.Join("testdata", "keystone_token.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var document map[string]any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(recorded), endpointHost, serverURL)),
		&document); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	token, ok := document["token"].(map[string]any)
	if !ok {
		t.Fatalf("the fixture holds no token object")
	}

	assigned, ok := token["roles"].([]any)
	if !ok {
		t.Fatalf("the fixture holds no roles")
	}
	keptRoles := make([]any, 0, len(assigned))
	for _, entry := range assigned {
		role, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("the fixture holds a role that is not an object")
		}
		name, ok := role["name"].(string)
		if !ok {
			t.Fatalf("the fixture holds a role without a name")
		}
		if !slices.Contains(roles, name) {
			continue
		}
		keptRoles = append(keptRoles, entry)
	}
	token["roles"] = keptRoles

	catalog, ok := token["catalog"].([]any)
	if !ok {
		t.Fatalf("the fixture holds no service catalog")
	}

	kept := make([]any, 0, len(catalog))
	for _, entry := range catalog {
		published, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("the fixture holds a catalog entry that is not an object")
		}
		serviceType, ok := published["type"].(string)
		if !ok {
			t.Fatalf("the fixture holds a catalog entry without a type")
		}
		if slices.Contains(missing, serviceType) {
			continue
		}
		kept = append(kept, entry)
	}
	token["catalog"] = kept

	rendered, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return rendered
}

// request is one call the cloud answered, as much of it as a test holds the
// adapter to: which listing was asked for, what was asked of it, and the
// compute, the block storage and the shared file system microversion it was
// asked at. The method, the host, the query as it was sent and the headers are
// what a request to the gateway is signed over.
type request struct {
	method              string
	host                string
	path                string
	rawQuery            string
	query               url.Values
	header              http.Header
	computeMicroversion string
	volumeMicroversion  string
	shareMicroversion   string
}

// listing is one registered set of recorded pages together with the requests it
// answers. The live servers listing and the deleted-servers listing are sent to
// one path and are told apart by their query alone, and so are the visible and
// the hidden image listing and the default and the recycle bin share listing,
// so a path holds more than one of these.
type listing struct {
	answers func(url.Values) bool
	pages   [][]byte
	// served counts the pages already handed out, which is what makes a second
	// request to one listing the second page of it.
	served int
}

// cloud is a running OpenStack. It answers the token request, the listings a
// test registered on it, and nothing else, and it keeps every request it saw:
// a listing that is never sent is as much a defect as one that is answered
// wrongly, and neither shows in the observations alone.
type cloud struct {
	*httptest.Server
	mux *http.ServeMux
	// missing is the service types this cloud publishes no endpoint for, kept so
	// that a token reissued with other roles keeps the catalog it was built with.
	missing []string

	mu       sync.Mutex
	seen     []request
	listings map[string][]*listing
	// token is the document keystone answers with. It is held rather than closed
	// over so a test can reissue it with the roles of a lesser account.
	token []byte
	// tokenBodies is the body of every token request, which is what says how the
	// clouds.yaml entry authenticated.
	tokenBodies [][]byte
	// refuseScope makes nova answer the scope probe the way it answers an account
	// its policy grants no listing across projects.
	refuseScope bool
	// cancelRun ends the run while the cloud is answering cancelOn, where a test
	// asked for that.
	cancelRun context.CancelFunc
	cancelOn  func(request) bool
}

// adminRoles is what the recorded token carries by default: the roles a
// deployment's admin-scoped reconciliation account is assigned under the stock
// policies. Nothing the adapter does reads them — what an account may list is
// the cloud's answer, not its token's — so a test says what the cloud refuses
// with refuseCrossProjectListings and reissues the token with useRoles only
// where the names themselves are the subject.
var adminRoles = []string{"admin", "reader"}

// newCloud starts an OpenStack that authenticates. It answers the token request
// from the recorded fixture, leaving out the service types named in missing,
// and it answers the version documents the versionless catalog entries make
// gophercloud ask for.
func newCloud(t *testing.T, missing ...string) *cloud {
	t.Helper()

	c := &cloud{mux: http.NewServeMux(), missing: missing, listings: map[string][]*listing{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		seen := request{
			method:              r.Method,
			host:                r.Host,
			path:                r.URL.Path,
			rawQuery:            r.URL.RawQuery,
			query:               r.URL.Query(),
			header:              r.Header.Clone(),
			computeMicroversion: r.Header.Get("X-OpenStack-Nova-API-Version"),
			volumeMicroversion:  r.Header.Get("X-OpenStack-Volume-API-Version"),
			shareMicroversion:   r.Header.Get("X-OpenStack-Manila-API-Version"),
		}
		c.seen = append(c.seen, seen)
		cancelRun := c.cancelRun != nil && c.cancelOn(seen)
		refuseScope := c.refuseScope
		c.mu.Unlock()

		if cancelRun {
			c.cancelRun()
			// The request stays unanswered until the cancelled client has dropped
			// it. Answering it would race the cancellation the test is about.
			<-r.Context().Done()
			return
		}

		// The scope probe is answered here rather than from a registered listing,
		// so that a test says what one service holds without also accounting for
		// the request that proves the account may read any of it.
		if seen.path == serversPath && probe(seen.query) {
			w.Header().Set("Content-Type", "application/json")
			if refuseScope {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"forbidden": {"message": "Policy does not allow `+
					`os_compute_api:servers:index:get_all_tenants to be performed.", "code": 403}}`)
				return
			}
			_, _ = io.WriteString(w, `{"servers": []}`)
			return
		}
		c.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(c.Close)

	c.token = keystoneToken(t, c.URL, missing, adminRoles)
	c.mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		c.mu.Lock()
		c.tokenBodies = append(c.tokenBodies, body)
		token := c.token
		c.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Subject-Token", "gAAAAABtally")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(token)
	})

	// Glance, neutron and octavia are published without a version in the path,
	// the way a deployment publishes them, so gophercloud asks each of them
	// which major versions it speaks before it accepts the endpoint.
	for path, version := range map[string]string{
		"/image/":         "v2.15",
		"/network/":       "v2.0",
		"/load-balancer/": "v2.0",
	} {
		c.mux.HandleFunc("GET "+path+"{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"versions": [{"id": %q, "status": "CURRENT"}]}`, version)
		})
	}

	// A listing no test registered holds nothing, which is what lets a test say
	// what one service holds and stay silent about the four it does not test.
	c.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	return c
}

// refuseCrossProjectListings makes nova answer a listing across every project
// with the 403 its policy answers an account that may not read one, which is
// what a credential rotation that recreates an application credential without
// its role assignment leaves behind, and what a policy.yaml an operator
// narrowed does. Whatever the token's roles are called has no bearing on it:
// the cloud is what decides, so the cloud is what says no.
func (c *cloud) refuseCrossProjectListings() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.refuseScope = true
}

// useRoles makes the cloud issue tokens carrying exactly these roles, which is
// what a deployment whose policy.yaml resolves context_is_admin to a role of its
// own hands its reconciliation account.
func (c *cloud) useRoles(t *testing.T, roles ...string) {
	t.Helper()

	token := keystoneToken(t, c.URL, c.missing, roles)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = token
}

// serveComputeMicroversions publishes the version document nova answers at its
// versioned endpoint, which is what says whether the microversion the adapter
// wants is one this cloud speaks. A cloud that registers none answers with the
// mux's 204, which reads as a nova that publishes no range at all.
func (c *cloud) serveComputeMicroversions(t *testing.T, minimum, maximum string) {
	t.Helper()

	c.mux.HandleFunc("GET "+computeVersionPath+"{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"version": {"id": "v2.1", "status": "CURRENT", "version": %q, "min_version": %q}}`,
			maximum, minimum)
	})
}

// serveComputeVersionID publishes nova's version document with an id of the
// test's choosing. Everything gophercloud renders into the error of a failed
// negotiation comes off the wire — an id it cannot parse is echoed back inside
// it, and a nova the catalog publishes without a version in its path hands the
// whole response body back the same way — so how long that error is is the
// platform's to decide and not this adapter's.
func (c *cloud) serveComputeVersionID(t *testing.T, id string) {
	t.Helper()

	c.mux.HandleFunc("GET "+computeVersionPath+"{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"version": {"id": %q, "status": "CURRENT", "version": "2.100", "min_version": "2.1"}}`,
			id)
	})
}

// serve answers a listing from the recorded pages, one page per request, in the
// order they are named: a listing of two pages is registered as two fixtures,
// and the second is what following the first one's link leads to.
//
// A request past the last recorded page is answered with a 500, which is how a
// test builds a cloud that stops answering part way through a listing.
func (c *cloud) serve(t *testing.T, path string, fixtures ...string) {
	t.Helper()

	c.answer(t, path, live, fixtures...)
}

// serveDeleted answers the deleted-servers listing, the one request to the
// servers path that carries deleted=true. A cloud that registers none answers
// that request with a 500, which is how a test breaks the deleted listing while
// the live one keeps working.
func (c *cloud) serveDeleted(t *testing.T, fixtures ...string) {
	t.Helper()

	c.answer(t, serversPath, deleted, fixtures...)
}

// serveHidden answers the hidden-images listing, the one request to the images
// path that carries os_hidden=true. Registered without a fixture it answers that
// request with a 500, which is how a test breaks the hidden listing while the
// visible one keeps working. A cloud that registers none answers it with no
// image, so a test that says nothing about hidden images observes what the
// visible listing holds.
func (c *cloud) serveHidden(t *testing.T, fixtures ...string) {
	t.Helper()

	c.answer(t, imagesPath, hidden, fixtures...)
}

// serveSoftDeleted answers the recycle bin listing, the one request to the
// shares path that carries is_soft_deleted=true, the way serveHidden answers
// the hidden images: registered without a fixture it answers with a 500, and a
// cloud that registers none answers it with no share.
func (c *cloud) serveSoftDeleted(t *testing.T, fixtures ...string) {
	t.Helper()

	c.answer(t, sharesPath, softDeleted, fixtures...)
}

// live, deleted and probe are the three requests that reach the servers path,
// live and hidden are the two that reach the images path, and live and
// softDeleted the two that reach the shares path. Every other listing is
// registered as a live one, because no other is ever asked with deleted=true,
// os_hidden=true or is_soft_deleted=true and no other is ever probed.
//
// The probe is the scope request the run sends before it observes anything: one
// server from the start of the listing. A page nova links on from carries the
// same limit back, so the marker is what tells the two apart — the probe asks
// for the head of the listing and never follows anything.
func live(query url.Values) bool {
	return !probe(query) && !deleted(query) && !hidden(query) && !softDeleted(query)
}
func deleted(query url.Values) bool     { return query.Get("deleted") == "true" }
func hidden(query url.Values) bool      { return query.Get("os_hidden") == "true" }
func softDeleted(query url.Values) bool { return query.Get("is_soft_deleted") == "true" }
func probe(query url.Values) bool {
	return query.Get("limit") == "1" && query.Get("marker") == ""
}

// answer registers the recorded pages one set of requests is served from.
func (c *cloud) answer(t *testing.T, path string, answers func(url.Values) bool,
	fixtures ...string,
) {
	t.Helper()

	registered := &listing{answers: answers}
	for _, name := range fixtures {
		registered.pages = append(registered.pages, c.fixture(t, name))
	}

	first := len(c.listings[path]) == 0
	c.listings[path] = append(c.listings[path], registered)
	if !first {
		return
	}
	c.mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		page, answered, ok := c.page(path, query)
		switch {
		case !answered && (hidden(query) || softDeleted(query)):
			// The catch-all's answer: a hidden or a recycle bin listing no test
			// registered holds nothing. It is a 204, which gophercloud reads as an
			// empty page, where glance and manila would send a 200 with an empty
			// listing.
			w.WriteHeader(http.StatusNoContent)
		case !ok:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(page)
		}
	})
}

// page is the next recorded page for one request. answered says whether any
// registered listing answers the request, and ok whether that listing has a
// page left for it: a listing asked for past its last page is answered but not
// ok.
func (c *cloud) page(path string, query url.Values) (page []byte, answered, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, registered := range c.listings[path] {
		if !registered.answers(query) {
			continue
		}
		if registered.served >= len(registered.pages) {
			return nil, true, false
		}
		page = registered.pages[registered.served]
		registered.served++
		return page, true, true
	}
	return nil, false, false
}

// cancelDuring makes the cloud end the run while it is answering a request the
// predicate picks, and leave that request unanswered. A cancellation that
// arrives between two listings would prove nothing: the stream has to end from
// inside one.
func (c *cloud) cancelDuring(cancel context.CancelFunc, when func(request) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.cancelRun, c.cancelOn = cancel, when
}

// fixture reads a recorded response and points the links inside it at the
// running server, the same substitution the token document takes.
func (c *cloud) fixture(t *testing.T, name string) []byte {
	t.Helper()

	recorded, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return []byte(strings.ReplaceAll(string(recorded), endpointHost, c.URL))
}

// requests is every request the cloud saw, in the order they arrived.
func (c *cloud) requests() []request {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.seen)
}

// requestsTo is every listing request the cloud answered for one path, in the
// order they arrived. The scope probe is not one of them: it is sent to the
// servers path before any listing and is counted by scopeProbes, so a test that
// says how often a listing was asked for says that and nothing else.
func (c *cloud) requestsTo(path string) []request {
	var matched []request
	for _, seen := range c.requests() {
		if seen.path == path && !probe(seen.query) {
			matched = append(matched, seen)
		}
	}
	return matched
}

// tokenRequests is the body of every token request the cloud answered, in the
// order they arrived.
func (c *cloud) tokenRequests() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.tokenBodies)
}

// scopeProbes is every scope request the cloud answered. A run sends exactly
// one, before it observes anything.
func (c *cloud) scopeProbes() []request {
	var matched []request
	for _, seen := range c.requests() {
		if seen.path == serversPath && probe(seen.query) {
			matched = append(matched, seen)
		}
	}
	return matched
}

// writeCloudsYAML points the process at a clouds.yaml that authenticates
// against serverURL. members are further lines of the entry, indented as such.
func writeCloudsYAML(t *testing.T, serverURL string, members ...string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "clouds.yaml")
	content := fmt.Sprintf(`clouds:
  %s:
    auth:
      auth_url: %s/v3
      username: tally
      password: reconcile
      project_id: 4c9d2f6b81e34a7f9b3c5d8e0a1f2b34
      user_domain_name: Default
    region_name: %s
    interface: public
`, testCloud, serverURL, testRegion) + strings.Join(members, "")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	useCloudsYAML(t, path)
}

// testApplicationCredentialID is the credential the entry of
// writeApplicationCredentialCloudsYAML authenticates with.
const testApplicationCredentialID = "6b1f0c2d3e4f5a6b7c8d9e0f1a2b3c4d"

// writeApplicationCredentialCloudsYAML points the process at the entry an
// operator writes for a credential that only reads: the credential's id in
// clouds.yaml and its secret in the secure.yaml beside it, the two files the
// Secret mounts. An empty secret writes no secure.yaml, which is a Secret
// mounted without it.
func writeApplicationCredentialCloudsYAML(t *testing.T, serverURL, secret string) {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "clouds.yaml")
	content := fmt.Sprintf(`clouds:
  %s:
    auth_type: v3applicationcredential
    auth:
      auth_url: %s/v3
      application_credential_id: %s
    region_name: %s
    interface: public
`, testCloud, serverURL, testApplicationCredentialID, testRegion)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if secret != "" {
		secure := fmt.Sprintf(`clouds:
  %s:
    auth:
      application_credential_secret: %s
`, testCloud, secret)
		if err := os.WriteFile(filepath.Join(dir, "secure.yaml"), []byte(secure), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	useCloudsYAML(t, path)
}

// useCloudsYAML makes path the only clouds.yaml the process searches.
// OS_CLIENT_CONFIG_FILE is what does that, so the adapter runs its production
// lookup and still cannot reach a developer's real clouds.yaml.
//
// The other OS_* variables are emptied for the same reason: they override the
// file, and a shell that has them set from a real cloud would otherwise decide
// what the test authenticates as.
//
// Setting the environment is process-wide, which is why no test in this file
// runs in parallel.
func useCloudsYAML(t *testing.T, path string) {
	t.Helper()

	t.Setenv("OS_CLIENT_CONFIG_FILE", path)
	for _, name := range []string{"OS_CACERT", "OS_CERT", "OS_INTERFACE", "OS_KEY", "OS_REGION_NAME"} {
		t.Setenv(name, "")
	}
}

// discardLogs is where a run's warnings go in a test that is not about them.
var discardLogs = slog.New(slog.DiscardHandler)

// recordLogs is a logger together with everything written to it. A failure this
// adapter absorbs to keep the run whole reaches neither the stream nor the
// run's stats, so the log is the only place a test can hold it to having said
// that it happened.
//
// The handler is the JSON one the service runs with, so an instant a record
// carries reads here the way it reads in a deployment's log.
func recordLogs() (*slog.Logger, func() string) {
	var written strings.Builder

	return slog.New(slog.NewJSONHandler(&written, nil)), written.String
}

// drain runs a resource stream to its end and keeps both sides of it. What the
// stream did not report matters as much as what it did, so neither side is
// dropped.
func drain(t *testing.T, stream iter.Seq2[reconciliation.ObservedResource, error],
) ([]reconciliation.ObservedResource, []error) {
	t.Helper()

	var observed []reconciliation.ObservedResource
	var errs []error
	for resource, err := range stream {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		observed = append(observed, resource)
	}
	return observed, errs
}

// rendered is one observation as a test asserts on it: every field it carries,
// with the size in the JSON form the projection stores and the diff compares.
// That form is the assertion that matters for a quantity: 0.5 and the float
// artifact a rounded division would leave read differently here.
func rendered(t *testing.T, resource reconciliation.ObservedResource) string {
	t.Helper()

	size := "none"
	if resource.Size != nil {
		encoded, err := json.Marshal(resource.Size)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		size = string(encoded)
	}
	return fmt.Sprintf("type=%s id=%s project=%s state=%s size=%s created=%s deleted=%s "+
		"changed=%s transitional=%t",
		resource.ResourceType, resource.ResourceID, resource.ProjectID, resource.State, size,
		instant(resource.CreatedAt), instant(resource.DeletedAt), instant(resource.ChangedAt),
		resource.Transitional)
}

// instant renders a timestamp the way an observation has to carry it. The zone
// is part of the assertion: a platform that reports a local time is only
// comparable against a projection row once it has been converted.
func instant(reported *time.Time) string {
	if reported == nil {
		return "none"
	}
	return reported.Format(time.RFC3339Nano) + " " + reported.Location().String()
}

// assertObserved holds a stream's observations against what the test expects,
// in order and in full.
func assertObserved(t *testing.T, observed []reconciliation.ObservedResource, want ...string) {
	t.Helper()

	got := make([]string, 0, len(observed))
	for _, resource := range observed {
		got = append(got, rendered(t, resource))
	}
	if !slices.Equal(got, want) {
		t.Errorf("ListResources() observed\n\t%s\nwant\n\t%s",
			strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

func TestOpenStackReportsThePlatformItObserves(t *testing.T) {
	if platform := adapters.NewOpenStack(discardLogs).Platform(); platform != "openstack" {
		t.Errorf("Platform() = %q, want %q", platform, "openstack")
	}
}

func TestOpenStackRefusesAnUnusableConfig(t *testing.T) {
	adapter := adapters.NewOpenStack(discardLogs)

	tests := []struct {
		name string
		cfg  map[string]any
		want string
	}{
		{
			name: "os_cloud is missing",
			cfg:  map[string]any{},
			want: "os_cloud",
		},
		{
			name: "os_cloud is empty",
			cfg:  map[string]any{"os_cloud": ""},
			want: "os_cloud",
		},
		{
			name: "os_cloud is not a string",
			cfg:  map[string]any{"os_cloud": 42},
			want: "os_cloud",
		},
		{
			name: "include_octavia is not a boolean",
			cfg:  map[string]any{"os_cloud": testCloud, "include_octavia": "yes"},
			want: "include_octavia",
		},
		{
			name: "include_manila is not a boolean",
			cfg:  map[string]any{"os_cloud": testCloud, "include_manila": "yes"},
			want: "include_manila",
		},
		{
			name: "include_baremetal is not a boolean",
			cfg:  map[string]any{"os_cloud": testCloud, "include_baremetal": "yes"},
			want: "include_baremetal must be a boolean, got string",
		},
		{
			name: "include_rgw is not a boolean",
			cfg:  map[string]any{"os_cloud": testCloud, "include_rgw": "yes"},
			want: "include_rgw must be a boolean, got string",
		},
		{
			name: "application_key is not a string",
			cfg:  map[string]any{"os_cloud": testCloud, "application_key": 42},
			want: "application_key must be a string, got int",
		},
		{
			// What a clouds file holds whose line names the setting and no value.
			name: "application_key has no value",
			cfg:  map[string]any{"os_cloud": testCloud, "application_key": nil},
			want: "application_key must be a string, got <nil>",
		},
		{
			name: "application_key is empty",
			cfg:  map[string]any{"os_cloud": testCloud, "application_key": ""},
			want: "application_key must not be empty",
		},
		{
			// Whitespace alone is a key no resource carries, and every sync would
			// observe the whole cloud as untagged.
			name: "application_key is whitespace",
			cfg:  map[string]any{"os_cloud": testCloud, "application_key": " \t "},
			want: "application_key must not be empty",
		},
		{
			// The scope is established against the cloud, so no setting names the
			// role it is granted by, and this one is refused like any other the
			// adapter does not know. A setting that named it would be the only guard
			// against a run that reads one project as the whole cloud, with its
			// right-hand side supplied by the config file: whoever may edit that file
			// could name a role the token already carries, and the run after it books
			// a delete for every projection row of every other project.
			name: "admin_role is not a setting",
			cfg:  map[string]any{"os_cloud": testCloud, "admin_role": "member"},
			want: "admin_role",
		},
		{
			name: "a setting is unknown",
			cfg:  map[string]any{"os_cloud": testCloud, "region_name": testRegion},
			want: "region_name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := adapter.ResourceTypes(tt.cfg)
			if err == nil {
				t.Fatalf("ResourceTypes() error = nil, want an error naming %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("ResourceTypes() error = %q, want it to name %q", err, tt.want)
			}

			// No cloud is reachable from here, and none has to be: a config the
			// adapter cannot read is refused before it authenticates.
			observed, errs := drain(t, adapter.ListResources(t.Context(), tt.cfg, nil, time.Now().UTC()))
			if len(observed) != 0 {
				t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
			}
			if len(errs) != 1 {
				t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
			}
			if !strings.Contains(errs[0].Error(), tt.want) {
				t.Errorf("ListResources() error = %q, want it to name %q", errs[0], tt.want)
			}

			var enumErr *reconciliation.EnumerationError
			if errors.As(errs[0], &enumErr) {
				t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
			}

			lister := projectLister(t)
			if _, err := lister.ListProjects(t.Context(), tt.cfg); err == nil ||
				!strings.Contains(err.Error(), tt.want) {
				t.Errorf("ListProjects() error = %v, want it to name %q", err, tt.want)
			}
			if _, err := lister.Project(t.Context(), tt.cfg, projectAlpha); err == nil ||
				!strings.Contains(err.Error(), tt.want) {
				t.Errorf("Project() error = %v, want it to name %q", err, tt.want)
			}
		})
	}
}

func TestOpenStackReportsTheResourceTypesItEnumerates(t *testing.T) {
	adapter := adapters.NewOpenStack(discardLogs)

	tests := []struct {
		name string
		cfg  map[string]any
		want []string
	}{
		{
			name: "octavia is left out by default",
			cfg:  map[string]any{"os_cloud": testCloud},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "volume", "volume_backup",
				"volume_snapshot",
			},
		},
		{
			name: "octavia is enumerated on request",
			cfg:  map[string]any{"os_cloud": testCloud, "include_octavia": true},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "loadbalancer", "volume",
				"volume_backup", "volume_snapshot",
			},
		},
		{
			name: "manila is enumerated on request",
			cfg:  map[string]any{"os_cloud": testCloud, "include_manila": true},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "share", "volume",
				"volume_backup", "volume_snapshot",
			},
		},
		{
			name: "manila is enumerated beside octavia",
			cfg:  map[string]any{"os_cloud": testCloud, "include_octavia": true, "include_manila": true},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "loadbalancer", "share", "volume",
				"volume_backup", "volume_snapshot",
			},
		},
		{
			name: "manila is left out where the setting is false",
			cfg:  map[string]any{"os_cloud": testCloud, "include_manila": false},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "volume", "volume_backup",
				"volume_snapshot",
			},
		},
		{
			name: "the buckets are enumerated on request",
			cfg:  map[string]any{"os_cloud": testCloud, "include_rgw": true},
			want: []string{
				"baremetal_server", "bucket", "floating_ip", "image", "instance", "volume",
				"volume_backup", "volume_snapshot",
			},
		},
		{
			// The rows a cloud that switched the buckets off again still holds are
			// then no concern of the absence pass.
			name: "the buckets are left out where the setting is false",
			cfg:  map[string]any{"os_cloud": testCloud, "include_rgw": false},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "volume", "volume_backup",
				"volume_snapshot",
			},
		},
		{
			// The type is listed either way, so the absence pass deletes the rows a
			// cloud that switched the detection off again still holds of it.
			name: "bare-metal servers are enumerated where the setting is true",
			cfg:  map[string]any{"os_cloud": testCloud, "include_baremetal": true},
			want: []string{
				"baremetal_server", "floating_ip", "image", "instance", "volume", "volume_backup",
				"volume_snapshot",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := adapter.ResourceTypes(tt.cfg)
			if err != nil {
				t.Fatalf("ResourceTypes() error = %v, want nil", err)
			}

			// The type the server listing observes beside instances follows every
			// type a listing is named for. The framework builds a set out of the
			// answer, so the order of those is not the adapter's promise.
			if at := slices.Index(got, "baremetal_server"); at != len(got)-1 {
				t.Errorf("ResourceTypes() = %v, want baremetal_server after every other type", got)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("ResourceTypes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOpenStackAbortsWhenKeystoneRefusesTheCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	writeCloudsYAML(t, server.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}

	// A cloud that would not say what it holds has said nothing about any one
	// resource type, so the error may not be attributable to one: the run has to
	// end rather than treat the whole inventory as gone.
	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
	}
}

func TestOpenStackAbortsWhenTheCloudIsNotInCloudsYAML(t *testing.T) {
	writeCloudsYAML(t, newCloud(t).URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": "os-prod-eu1"}, nil, time.Now().UTC()))

	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	if !strings.Contains(errs[0].Error(), "os-prod-eu1") {
		t.Errorf("ListResources() error = %q, want it to name the cloud it looked for", errs[0])
	}

	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
	}
}

func TestOpenStackAuthenticatesWithAnApplicationCredentialFromSecureYAML(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumesPath, "volumes.json")
	writeApplicationCredentialCloudsYAML(t, cloud.URL, "shown-once")

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	if len(observed) != 2 {
		t.Errorf("ListResources() yielded %d observations, want the 2 volumes", len(observed))
	}

	// The entry names no user and no password. What keystone was sent is the
	// credential, with the id out of clouds.yaml and the secret out of the
	// secure.yaml beside it.
	bodies := cloud.tokenRequests()
	if len(bodies) != 1 {
		t.Fatalf("the cloud answered %d token requests, want 1", len(bodies))
	}
	var sent struct {
		Auth struct {
			Identity struct {
				Methods               []string `json:"methods"`
				ApplicationCredential struct {
					ID     string `json:"id"`
					Secret string `json:"secret"`
				} `json:"application_credential"`
			} `json:"identity"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(bodies[0], &sent); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	identity := sent.Auth.Identity
	if !slices.Equal(identity.Methods, []string{"application_credential"}) {
		t.Errorf("auth methods = %v, want [application_credential]", identity.Methods)
	}
	if identity.ApplicationCredential.ID != testApplicationCredentialID ||
		identity.ApplicationCredential.Secret != "shown-once" {
		t.Errorf("application credential = %+v, want id %s with the secret of secure.yaml",
			identity.ApplicationCredential, testApplicationCredentialID)
	}
}

func TestOpenStackAbortsWhenTheApplicationCredentialHasNoSecret(t *testing.T) {
	cloud := newCloud(t)
	writeApplicationCredentialCloudsYAML(t, cloud.URL, "")

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}

	// A Secret mounted without its secure.yaml leaves the entry a credential id
	// alone. The run ends on it with the error the explanation page quotes,
	// before the scope is asked for.
	want := fmt.Sprintf("authenticating against the cloud %q: "+
		"You must provide an Application Credential Secret", testCloud)
	if errs[0].Error() != want {
		t.Errorf("ListResources() error = %q, want %q", errs[0], want)
	}
	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
	}
	if probes := cloud.scopeProbes(); len(probes) != 0 {
		t.Errorf("the cloud answered %d scope probes, want none", len(probes))
	}
}

func TestOpenStackIgnoresASecureYAMLInTheWorkingDirectory(t *testing.T) {
	cloud := newCloud(t)
	writeApplicationCredentialCloudsYAML(t, cloud.URL, "")

	// The file OS_CLIENT_CONFIG_FILE names is the only clouds.yaml read, and
	// only the secure.yaml beside it may complete its entry. One the working
	// directory holds is not the Secret's, so it must not supply the secret.
	planted := t.TempDir()
	secure := fmt.Sprintf(`clouds:
  %s:
    auth:
      application_credential_secret: planted
`, testCloud)
	if err := os.WriteFile(filepath.Join(planted, "secure.yaml"), []byte(secure), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Chdir(planted)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	want := fmt.Sprintf("authenticating against the cloud %q: "+
		"You must provide an Application Credential Secret", testCloud)
	if errs[0].Error() != want {
		t.Errorf("ListResources() error = %q, want %q", errs[0], want)
	}
	if bodies := cloud.tokenRequests(); len(bodies) != 0 {
		t.Errorf("the cloud answered %d token requests, want none", len(bodies))
	}
}

func TestOpenStackRefusesAnAccountThatCannotSeeEveryProject(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	cloud.serve(t, floatingIPsPath, "floatingips.json")
	cloud.serve(t, imagesPath, "images.json")
	// The account of the entry may no longer list across projects. Its token still
	// carries every role the fixture assigns it, because a role name was never
	// what the reach depended on.
	cloud.refuseCrossProjectListings()
	writeGatewayCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{
			"os_cloud": testCloud, "include_octavia": true, "include_manila": true, "include_rgw": true,
		},
		nil, time.Now().UTC()))

	// cinder, neutron, glance, octavia and manila would each have answered 200
	// with the account's own project, and nothing downstream can tell that from
	// the whole cloud: the missed-delete pass would book a delete for every row
	// of every other project. So the run ends before the first listing rather
	// than reporting one type at a time, and it names the entry an operator has
	// to repair.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
	}
	if !strings.Contains(errs[0].Error(), testCloud) {
		t.Errorf("ListResources() error = %q, want it to name the clouds.yaml entry", errs[0])
	}
	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}

	// The cloud was asked, once, and it refused. That request is the whole of the
	// proof there is to have: only the cloud knows what its policy grants, so
	// nothing read off the token or out of adapter_config could have established
	// the same thing.
	if probes := cloud.scopeProbes(); len(probes) != 1 {
		t.Errorf("the cloud answered %d scope probes, want 1", len(probes))
	}

	// Not one listing followed it. An account that cannot prove its scope must
	// not observe at all, not even through the one listing that would have
	// refused it loudly.
	for _, path := range []string{
		serversPath, volumesPath, floatingIPsPath, imagesPath, loadBalancersPath, sharesPath, gatewayPath,
	} {
		if requests := cloud.requestsTo(path); len(requests) != 0 {
			t.Errorf("the cloud answered %d requests for %s, want none", len(requests), path)
		}
	}
}

func TestOpenStackRefusesACloudThatPublishesNoComputeEndpoint(t *testing.T) {
	cloud := newCloud(t, "compute")
	cloud.serve(t, volumesPath, "volumes.json")
	cloud.serve(t, imagesPath, "images.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	// Nova is where the scope is established, so a cloud that publishes none
	// leaves the run with no way to establish it at all. That ends the run rather
	// than costing instances alone their completeness: the four listings after it
	// would go out unprobed, and every one of them narrows to one project without
	// saying so.
	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that aborts the run", errs[0])
	}
	if !strings.Contains(errs[0].Error(), testCloud) {
		t.Errorf("ListResources() error = %q, want it to name the clouds.yaml entry", errs[0])
	}
	for _, path := range []string{volumesPath, imagesPath} {
		if requests := cloud.requestsTo(path); len(requests) != 0 {
			t.Errorf("the cloud answered %d requests for %s, want none", len(requests), path)
		}
	}
}

func TestOpenStackObservesACloudThatGrantsTheScopeUnderAnotherRoleName(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumesPath, "volumes.json")
	// policy.yaml is a per-deployment file, so the role a cloud resolves
	// context_is_admin to is the deployment's to pick. This one renamed it, and
	// its reconciliation account holds that role and no stock one: every listing
	// reaches every project, and only the name says otherwise.
	cloud.useRoles(t, "cloud-operator")
	writeCloudsYAML(t, cloud.URL)

	// Nothing in adapter_config says so, and nothing has to. The run asks the
	// cloud whether it may list across every project, and the cloud is the only
	// thing that knows what name its policy grants that to.
	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(
		t.Context(), map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	assertObserved(t, observed,
		`type=volume id=5b8c2d17-6e94-4a30-b7f1-2c8d5e0a9b64 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=in-use `+
			`size={"size_gb":100,"type":"ssd"} created=2026-06-02T08:15:00Z UTC deleted=none `+
			`changed=2026-07-14T09:13:02Z UTC transitional=false`,
		`type=volume id=c3f9a041-8b25-4d67-9e13-7a6c2b4d8e50 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error_deleting `+
			`size={"size_gb":25,"type":"hdd"} created=2026-06-11T21:03:44Z UTC deleted=none `+
			`changed=2026-08-05T02:41:18Z UTC transitional=false`)
	if probes := cloud.scopeProbes(); len(probes) != 1 {
		t.Errorf("the cloud answered %d scope probes, want 1", len(probes))
	}
}

func TestOpenStackAsksNovaForTheFlavorItEmbeds(t *testing.T) {
	cloud := newCloud(t)
	// A nova that speaks the whole range up to the microversion the adapter wants.
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// From 2.47 on nova reports a server's flavor out of the instance's own
	// record rather than out of the catalog, so an instance running on a flavor
	// the operator retired still says what it is made of. Without it the flavor
	// cache is the only source, a retired flavor leaves the instance sizeless,
	// and a create correction carrying no size is refused by the size schema on
	// every run of the cloud, forever.
	requests := cloud.requestsTo(serversPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2, one per page",
			len(requests), serversPath)
	}
	for i, seen := range requests {
		if seen.computeMicroversion != "2.47" {
			t.Errorf("page %d was asked for at microversion %q, want %q",
				i+1, seen.computeMicroversion, "2.47")
		}
	}
	if len(observed) != 3 {
		t.Errorf("ListResources() yielded %d observations, want the 3 instances", len(observed))
	}

	// The flavors are what the microversion makes unnecessary: every server
	// carries its own, so the catalog is never read.
	if requests := cloud.requestsTo(flavorsPath); len(requests) != 0 {
		t.Errorf("the cloud answered %d requests for %s, want none", len(requests), flavorsPath)
	}
}

func TestOpenStackListsAtNovasOwnMicroversionWhenItSpeaksNoNewerOne(t *testing.T) {
	cloud := newCloud(t)
	// A nova whose range ends below what the adapter would like. The listing is
	// negotiated, not demanded, so it still happens.
	cloud.serveComputeMicroversions(t, "2.1", "2.42")
	cloud.serve(t, serversPath, "servers_flavor_ids.json")
	cloud.serve(t, flavorsPath, "flavors.json")
	writeCloudsYAML(t, cloud.URL)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(serversPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), serversPath)
	}
	if requests[0].computeMicroversion != "" {
		t.Errorf("the listing was asked for at microversion %q, want nova's default",
			requests[0].computeMicroversion)
	}
	// The flavor cache is what resolves a server that carries its flavor by id,
	// so the instances are still observed with the sizes they are billed for.
	if len(observed) != 2 {
		t.Errorf("ListResources() yielded %d observations, want the 2 instances", len(observed))
	}
	if requests := cloud.requestsTo(flavorsPath); len(requests) != 1 {
		t.Errorf("the cloud answered %d requests for %s, want 1", len(requests), flavorsPath)
	}

	// The run stays clean, which is the whole point of negotiating: nothing it
	// yields says the embedded flavor is gone. The fallback is only complete while
	// the cloud publishes every flavor its instances run on, and an instance on a
	// retired one is observed sizeless after this — a create the size schema then
	// refuses on every run, with nothing naming the cause. The log is where that
	// cause is, so it has to name both the microversion and the reason.
	if logged := written(); !strings.Contains(logged, "2.47") ||
		!strings.Contains(logged, "microversion") {
		t.Errorf("the run logged %q, want it to say why it read the flavor catalog", logged)
	}
}

func TestOpenStackBoundsTheReasonItLogsForAFailedNegotiation(t *testing.T) {
	cloud := newCloud(t)
	// A version document as long as whatever answered the request: an ingress
	// page, a WAF block page, a captive portal. Nothing bounds what a platform
	// answers with, so nothing but the adapter bounds what it writes about it —
	// and it writes this on every sync of every configured cloud, for as long as
	// the upstream stays broken, with nothing that throttles it.
	cloud.serveComputeVersionID(t, strings.Repeat("x", 64<<10))
	cloud.serve(t, serversPath, "servers_flavor_ids.json")
	cloud.serve(t, flavorsPath, "flavors.json")
	writeCloudsYAML(t, cloud.URL)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	// The fallback is the point of negotiating: the run still observes what the
	// cloud holds, whatever the version endpoint answered.
	if len(observed) != 2 {
		t.Errorf("ListResources() yielded %d observations, want the 2 instances", len(observed))
	}

	// The head of the reason is what an operator works from, and it still names
	// the microversion the run wanted, so the record says as much as it did
	// before. What it no longer does is write the platform's answer out in full.
	logged := written()
	if !strings.Contains(logged, "2.47") || !strings.Contains(logged, "truncated") {
		t.Errorf("the run logged %q, want the head of the reason and the cut marked", logged)
	}
	// The bound is 4 KiB, the one the run's stats already keep of a reason. The
	// rest of the record is the message and its two attributes.
	if len(logged) > 8<<10 {
		t.Errorf("the run logged %d bytes of one version document, want it bounded", len(logged))
	}
}

func TestOpenStackHoldsBackOnlyTheServiceTheCloudDoesNotPublish(t *testing.T) {
	writeCloudsYAML(t, newCloud(t, "load-balancer").URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}

	// The other four services answered, so only load balancers stay unknown and
	// the run carries on with what it could reach.
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "loadbalancer" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "loadbalancer")
	}
}

func TestOpenStackReachesEveryServiceItEnumerates(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(nil)
	writeGatewayCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{
			"os_cloud": testCloud, "include_octavia": true, "include_manila": true, "include_rgw": true,
		},
		nil, time.Now().UTC()))

	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
}

func TestOpenStackObservesEveryProjectsInstances(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(serversPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2, one per page",
			len(requests), serversPath)
	}

	// A sync of a cloud has to see what every project runs, not what the service
	// user happens to own. gophercloud spells the specification's all_tenants=1
	// as all_tenants=true, which nova reads as the same request.
	if got := requests[0].query.Get("all_tenants"); got != "true" {
		t.Errorf("the listing asked for all_tenants=%q, want %q", got, "true")
	}
	// The second page is reachable only by following the first page's link, so
	// the marker is what says the pagination was followed rather than repeated.
	if got := requests[1].query.Get("marker"); got != "7f3a1c58-9d2b-4e17-8c6a-2b5d0e9f4a31" {
		t.Errorf("the second page was asked for with marker=%q, want the last id of the first", got)
	}

	// 512 MiB is half a gibibyte and has to stay half a gibibyte, and the disk is
	// the root disk plus the ephemeral one. The states are nova's own, mapped
	// where Tally names the state differently (stopped) and passed through where
	// it has no name of its own for it (rescued).
	assertObserved(t, observed,
		`type=instance id=7f3a1c58-9d2b-4e17-8c6a-2b5d0e9f4a31 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"disk_gb":30,"flavor":"m1.small","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":0.5,"vcpus":1} `+
			`created=2026-07-14T09:12:33Z UTC deleted=none `+
			`changed=2026-08-01T11:04:52Z UTC transitional=false`,
		`type=instance id=2d8b6e10-4f3c-49a5-b7d2-6c1a8e5f0937 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=shutoff `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-07-20T16:45:02Z UTC deleted=none `+
			`changed=2026-08-09T05:22:10Z UTC transitional=false`,
		`type=instance id=9c4f7a23-1e6d-4b80-95af-3d2c7b1e6048 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=rescued `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-07-21T08:03:44Z UTC deleted=none `+
			`changed=2026-08-12T13:57:01Z UTC transitional=false`)
}

func TestOpenStackReportsAnInstanceWithAnOperationInFlight(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_transitional.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Nova sets a task state for every operation in flight, whatever the
	// vm_state reads, and building is an instance that was never active. Nova
	// reports no updated instant for the building one, so its change is its
	// creation. An instance nova left at rest is no transition.
	assertObserved(t, observed,
		`type=instance id=a1c4e7f0-2b5d-4836-9e1a-4c7f0b3d6e92 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-08-10T06:14:55Z UTC deleted=none `+
			`changed=2026-08-19T23:41:07Z UTC transitional=true`,
		`type=instance id=b2d5f801-3c6e-4947-8f2b-5d801c4e7fa3 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=building `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-08-19T23:50:31Z UTC deleted=none `+
			`changed=2026-08-19T23:50:31Z UTC transitional=true`,
		`type=instance id=c3e60912-4d7f-4a58-903c-6e912d5f80b4 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-06-03T10:22:18Z UTC deleted=none `+
			`changed=2026-06-03T10:22:40Z UTC transitional=false`)
}

func TestOpenStackReadsTheFlavorsOfOneRunOnlyOnce(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_flavor_ids.json")
	cloud.serve(t, flavorsPath, "flavors.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Two instances carry a flavor id and neither carries the flavor itself. One
	// listing answers both, and the second instance's id, which no flavor claims,
	// does not send the adapter back to the cloud either.
	requests := cloud.requestsTo(flavorsPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), flavorsPath)
	}
	// The flavors a deployment sells to single projects are private, and an
	// instance running on one is billed like any other.
	if got := requests[0].query.Get("is_public"); got != "None" {
		t.Errorf("the flavors were asked for with is_public=%q, want %q", got, "None")
	}

	// A flavor the cloud no longer publishes leaves the instance without a size.
	// That is not an error: the instance exists, and what it is made of is the
	// one thing this run did not learn, so the diff has nothing to compare and
	// leaves the size the projection already holds alone.
	assertObserved(t, observed,
		`type=instance id=1e5d9b74-3c2a-4f68-b019-7d4c6a2e8f53 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"disk_gb":40,"flavor":"m1.medium","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":4,"vcpus":2} `+
			`created=2026-02-03T11:20:15Z UTC deleted=none `+
			`changed=2026-08-02T04:11:09Z UTC transitional=false`,
		`type=instance id=6b0e2f81-5a7d-4c39-8e42-1f9b3d5c7a06 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size=none created=2026-02-04T14:52:40Z UTC deleted=none `+
			`changed=2026-08-03T19:38:27Z UTC transitional=false`)
}

func TestOpenStackReportsAFailedFlavorListingForInstancesAlone(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_flavor_ids.json")
	// No flavor page is recorded, so the first request for one fails.
	cloud.serve(t, flavorsPath)
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	assertServersHeldBack(t, errs, "500")

	// The failure is reported once and the instances keep streaming: the cloud
	// said which ones exist, and only what they are made of stayed unknown.
	if requests := cloud.requestsTo(flavorsPath); len(requests) != 1 {
		t.Errorf("the cloud answered %d requests for %s, want 1", len(requests), flavorsPath)
	}
	assertObserved(t, observed,
		`type=instance id=1e5d9b74-3c2a-4f68-b019-7d4c6a2e8f53 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size=none created=2026-02-03T11:20:15Z UTC deleted=none `+
			`changed=2026-08-02T04:11:09Z UTC transitional=false`,
		`type=instance id=6b0e2f81-5a7d-4c39-8e42-1f9b3d5c7a06 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size=none created=2026-02-04T14:52:40Z UTC deleted=none `+
			`changed=2026-08-03T19:38:27Z UTC transitional=false`)
}

// The servers servers_boot_from_volume.json holds: one booted from an image,
// two booted from a volume whose root volumes_boot.json attaches at /dev/vda,
// one booted from a volume that nova reports no root device for, and one
// booted from a volume whose root attachment volumes_boot.json does not list.
const (
	serverFromImage        = "0e1f2a3b-4c5d-4e6f-8a7b-9c0d1e2f3a4b"
	serverFromVolume       = "1f2a3b4c-5d6e-4f70-9b8c-0d1e2f3a4b5c"
	serverFromBlankVolume  = "2a3b4c5d-6e7f-4081-ac9d-1e2f3a4b5c6d"
	serverWithoutRootName  = "3b4c5d6e-7f80-4192-bdae-2f3a4b5c6d7e"
	serverWithUnlistedRoot = "4c5d6e7f-8091-42a3-8ebf-3a4b5c6d7e8f"
	instanceWithoutAnImage = `size={"disk_gb":5,"flavor":"m1.tiny","ram_gb":1,"vcpus":1} `
)

// bootedInstance is how one server of servers_boot_from_volume.json is
// observed, with the size the test expects of it.
func bootedInstance(id, project, size, day string) string {
	return `type=instance id=` + id + ` project=` + project + ` state=active ` + size +
		`created=2026-07-` + day + `T08:00:00Z UTC deleted=none ` +
		`changed=2026-07-` + day + `T08:00:30Z UTC transitional=false`
}

// instancesOf is the observations of instances alone, in the order the stream
// yielded them. A test that serves cinder for the boot volumes serves the
// volume pass as well, and what that pass observes is not its subject.
func instancesOf(observed []reconciliation.ObservedResource) []reconciliation.ObservedResource {
	var instances []reconciliation.ObservedResource
	for _, resource := range observed {
		if resource.ResourceType == "instance" {
			instances = append(instances, resource)
		}
	}
	return instances
}

// enumerationErrorsOf is the EnumerationErrors among errs that name one
// resource type.
func enumerationErrorsOf(errs []error, resourceType string) []*reconciliation.EnumerationError {
	var found []*reconciliation.EnumerationError
	for _, err := range errs {
		var enumErr *reconciliation.EnumerationError
		if errors.As(err, &enumErr) && enumErr.ResourceType == resourceType {
			found = append(found, enumErr)
		}
	}
	return found
}

// assertServersHeldBack holds errs to one EnumerationError per resource type the
// server listing speaks for, each naming reason.
func assertServersHeldBack(t *testing.T, errs []error, reason string) {
	t.Helper()

	if len(errs) != 2 {
		t.Fatalf("ListResources() yielded %d errors, want one per type of the server listing: %v", len(errs), errs)
	}
	for _, resourceType := range []string{"instance", "baremetal_server"} {
		failed := enumerationErrorsOf(errs, resourceType)
		if len(failed) != 1 {
			t.Errorf("ListResources() yielded %d errors for %s, want 1: %v", len(failed), resourceType, errs)
			continue
		}
		if !strings.Contains(failed[0].Error(), reason) {
			t.Errorf("EnumerationError = %q, want one containing %q", failed[0], reason)
		}
	}
}

func TestOpenStackBooksTheImageOfEveryInstance(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_boot_from_volume.json")
	// One page for the instance pass and one for the volume pass.
	cloud.serve(t, volumesPath, "volumes_boot.json", "volumes_boot.json")
	writeCloudsYAML(t, cloud.URL)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// A server booted from an image names it. One booted from a volume is booked
	// with the image its root volume was created from, and the volume attached to
	// the same server as /dev/vdb, created from another image, is not its root. A
	// root volume cinder records no image for leaves the instance without one.
	// Without the root device no attachment can be told to be the root, and an
	// attachment cinder does not list says nothing about the image, so both of
	// those servers are observed without a size rather than without their image,
	// which leaves the image a sync booked before alone.
	instances := instancesOf(observed)
	assertObserved(t, instances,
		bootedInstance(serverFromImage, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab",`+
				`"ram_gb":1,"vcpus":1} `, "01"),
		bootedInstance(serverFromVolume, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"6c5b4a39-2817-4e6d-b0a5-9f8e7d6c5b4a",`+
				`"ram_gb":1,"vcpus":1} `, "02"),
		bootedInstance(serverFromBlankVolume, "8a1b7c6d5e4f40398271a6b5c4d3e2f1",
			instanceWithoutAnImage, "03"),
		bootedInstance(serverWithoutRootName, "8a1b7c6d5e4f40398271a6b5c4d3e2f1", `size=none `, "04"),
		bootedInstance(serverWithUnlistedRoot, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34", `size=none `, "05"))

	// No notification names the image of a server booted from a volume, so the
	// sync is its only source; the image of one booted from an image is what the
	// collector books from every notification. Either way it is a member an
	// older collector did not book.
	for _, resource := range instances {
		var want []string
		if resource.ResourceID != serverFromImage {
			want = []string{"image_id"}
		}
		if !slices.Equal(resource.Unannounced, want) || (want == nil) != (resource.Unannounced == nil) {
			t.Errorf("instance %s is observed with unannounced members %#v, want %#v",
				resource.ResourceID, resource.Unannounced, want)
		}
		if introduced := []string{"image_id"}; !slices.Equal(resource.Introduced, introduced) {
			t.Errorf("instance %s is observed with introduced members %#v, want %#v",
				resource.ResourceID, resource.Introduced, introduced)
		}
	}

	// The server without a root device loses its size without an error, so the
	// log is the one place that says so.
	if logged := written(); !strings.Contains(logged, "names no root device") ||
		!strings.Contains(logged, `"servers":1`) {
		t.Errorf("the run logged %q, want one line counting the server without a root device", logged)
	}
	// So does the server whose root attachment the listing does not hold. A
	// cinder that lists the caller's own project alone leaves every such root of
	// every other project out, run after run.
	if logged := written(); !slices.ContainsFunc(strings.Split(logged, "\n"), func(line string) bool {
		return strings.Contains(line, "holds no root attachment") && strings.Contains(line, `"servers":1`)
	}) {
		t.Errorf("the run logged %q, want one line counting the server whose root attachment is not listed",
			logged)
	}
}

func TestOpenStackReadsTheBootVolumesOnce(t *testing.T) {
	t.Run("a run with servers booted from a volume lists the volumes once for them", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, serversPath, "servers_boot_from_volume.json")
		cloud.serve(t, volumesPath, "volumes_boot.json", "volumes_boot.json")
		writeCloudsYAML(t, cloud.URL)

		_, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}

		// Three servers are booted from a volume nova names a root device for, and
		// one listing answers them all. The second request is the volume pass's
		// own.
		requests := cloud.requestsTo(volumesPath)
		if len(requests) != 2 {
			t.Fatalf("the cloud answered %d requests for %s, want 2, one per pass",
				len(requests), volumesPath)
		}
		// A boot volume belongs to the project of its server, which is any
		// project of the cloud.
		if got := requests[0].query.Get("all_tenants"); got != "true" {
			t.Errorf("the boot volumes were asked for with all_tenants=%q, want %q", got, "true")
		}
	})

	t.Run("a run with no server booted from a volume lists no volume for them", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
		cloud.serve(t, volumesPath, "volumes.json")
		writeCloudsYAML(t, cloud.URL)

		_, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}

		// The one request is the volume pass's.
		if requests := cloud.requestsTo(volumesPath); len(requests) != 1 {
			t.Errorf("the cloud answered %d requests for %s, want 1", len(requests), volumesPath)
		}
	})
}

func TestOpenStackObservesAVolumeBootedInstanceWithoutASizeWhenCinderFails(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_boot_from_volume.json")
	// No volume page is recorded, so every request for one fails.
	cloud.serve(t, volumesPath)
	writeCloudsYAML(t, cloud.URL)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	// The failure holds the instance type back once per run, however many
	// servers needed the listing. The volume pass fails on its own listing as
	// well.
	failed := enumerationErrorsOf(errs, "instance")
	if len(failed) != 1 {
		t.Fatalf("ListResources() yielded %d errors for instance, want 1: %v", len(failed), errs)
	}
	const reason = "reading the boot volumes"
	if !strings.Contains(failed[0].Error(), reason) {
		t.Errorf("EnumerationError = %q, want one containing %q", failed[0], reason)
	}
	if requests := cloud.requestsTo(volumesPath); len(requests) != 2 {
		t.Errorf("the cloud answered %d requests for %s, want 2, one per pass",
			len(requests), volumesPath)
	}

	// The instances keep streaming. One booted from an image is observed in
	// full, and one booted from a volume without a size: the diff reads that as
	// no evidence, so the image a sync booked before is not dropped.
	assertObserved(t, instancesOf(observed),
		bootedInstance(serverFromImage, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab",`+
				`"ram_gb":1,"vcpus":1} `, "01"),
		bootedInstance(serverFromVolume, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34", `size=none `, "02"),
		bootedInstance(serverFromBlankVolume, "8a1b7c6d5e4f40398271a6b5c4d3e2f1", `size=none `, "03"),
		bootedInstance(serverWithoutRootName, "8a1b7c6d5e4f40398271a6b5c4d3e2f1", `size=none `, "04"),
		bootedInstance(serverWithUnlistedRoot, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34", `size=none `, "05"))

	// The error already says why these servers have no size. A listing that was
	// never read holds no attachment, so no root counts as one it left out.
	if logged := written(); strings.Contains(logged, "holds no root attachment") {
		t.Errorf("the run logged %q, want no line counting roots the failed listing did not hold", logged)
	}
}

func TestOpenStackObservesEveryProjectsVolumes(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumesPath, "volumes.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(volumesPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), volumesPath)
	}
	if got := requests[0].query.Get("all_tenants"); got != "true" {
		t.Errorf("the listing asked for all_tenants=%q, want %q", got, "true")
	}

	// Cinder's status is booked as it reads, error_deleting included: a status
	// Tally renamed would be a state no collector event ever writes, and every
	// sync would report the same drift again.
	assertObserved(t, observed,
		`type=volume id=5b8c2d17-6e94-4a30-b7f1-2c8d5e0a9b64 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=in-use `+
			`size={"size_gb":100,"type":"ssd"} created=2026-06-02T08:15:00Z UTC deleted=none `+
			`changed=2026-07-14T09:13:02Z UTC transitional=false`,
		`type=volume id=c3f9a041-8b25-4d67-9e13-7a6c2b4d8e50 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error_deleting `+
			`size={"size_gb":25,"type":"hdd"} created=2026-06-11T21:03:44Z UTC deleted=none `+
			`changed=2026-08-05T02:41:18Z UTC transitional=false`)
}

func TestOpenStackReportsAVolumeInTransitionByItsStatus(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumesPath, "volumes_transitional.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Twelve of cinder's statuses are an operation in flight. A status a volume
	// rests in, error included, is not, and neither is one cinder does not
	// define.
	got := map[string]bool{}
	for _, resource := range observed {
		got[resource.State] = resource.Transitional
	}
	want := map[string]bool{
		"creating": true, "deleting": true, "managing": true, "attaching": true,
		"detaching": true, "reserved": true, "restoring-backup": true, "backing-up": true,
		"downloading": true, "uploading": true, "retyping": true, "extending": true,
		"available": false, "in-use": false, "error": false, "frobnicating": false,
	}
	if !maps.Equal(got, want) {
		t.Errorf("transitional by status = %v, want %v", got, want)
	}

	// Cinder reports updated_at as null until a volume is first updated, so the
	// creating volume changed when it was created.
	for _, resource := range observed {
		if resource.State != "creating" {
			continue
		}
		if resource.ChangedAt == nil || resource.CreatedAt == nil || !resource.ChangedAt.Equal(*resource.CreatedAt) {
			t.Errorf("the creating volume changed at %s, want its creation %s",
				instant(resource.ChangedAt), instant(resource.CreatedAt))
		}
	}
}

func TestOpenStackObservesEveryProjectsSnapshots(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, snapshotsPath, "snapshots.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(snapshotsPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), snapshotsPath)
	}
	if got := requests[0].query.Get("all_tenants"); got != "true" {
		t.Errorf("the listing asked for all_tenants=%q, want %q", got, "true")
	}
	// The detail listing names the project at every microversion, so the
	// snapshot listing asks for none.
	if got := requests[0].volumeMicroversion; got != "" {
		t.Errorf("the listing asked for block storage microversion %q, want none", got)
	}

	// The size is the size of the volume when the snapshot was taken, and
	// cinder's status is booked as it reads, so a snapshot that failed is
	// observed in the state error. A snapshot never updated changed when it was
	// created.
	assertObserved(t, snapshotsOf(observed),
		`type=volume_snapshot id=2e7c9a41-5d38-4b6f-8a12-9c4e7f0b3d25 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=available `+
			`size={"size_gb":100} created=2026-06-20T10:30:00Z UTC deleted=none `+
			`changed=2026-06-20T10:30:12Z UTC transitional=false`,
		`type=volume_snapshot id=9b1f3e60-2c47-4d8a-b5e9-0f6a8d2c4e71 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error `+
			`size={"size_gb":25} created=2026-06-12T07:45:09Z UTC deleted=none `+
			`changed=2026-06-12T07:45:09Z UTC transitional=false`)
}

func TestOpenStackObservesEveryProjectsBackups(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, backupsPath, "backups.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(backupsPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), backupsPath)
	}
	if got := requests[0].query.Get("all_tenants"); got != "true" {
		t.Errorf("the listing asked for all_tenants=%q, want %q", got, "true")
	}
	// Cinder names a backup's project from 3.18 on and leaves it out below.
	if got := requests[0].volumeMicroversion; got != "3.18" {
		t.Errorf("the listing asked for block storage microversion %q, want %q", got, "3.18")
	}
	// The pin belongs to the backup client alone: the volume listing reads the
	// project at every microversion and asks for none.
	for _, other := range append(cloud.requestsTo(volumesPath), cloud.requestsTo(snapshotsPath)...) {
		if other.volumeMicroversion != "" {
			t.Errorf("the request for %s asked for block storage microversion %q, want none",
				other.path, other.volumeMicroversion)
		}
	}

	// A backup's size is the size of its volume whether it is full or
	// incremental, and the type says which of the two it is.
	assertObserved(t, backupsOf(observed),
		`type=volume_backup id=6d4a2f18-9e3b-4c75-a061-3b8e5d7f9c20 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=available `+
			`size={"size_gb":100,"type":"full"} created=2026-06-21T01:00:00Z UTC deleted=none `+
			`changed=2026-06-21T01:42:37Z UTC transitional=false`,
		`type=volume_backup id=a8c5e3d1-7b26-4f94-8e0a-5d2c9b6f1e43 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=available `+
			`size={"size_gb":100,"type":"incremental"} created=2026-06-22T01:00:00Z UTC deleted=none `+
			`changed=2026-06-22T01:06:51Z UTC transitional=false`)
}

func TestOpenStackReportsASnapshotInTransitionByItsStatus(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, snapshotsPath, "snapshots_transitional.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Six of cinder's snapshot statuses are an operation in flight. A status a
	// snapshot rests in, the two error statuses included, is not.
	want := map[string]bool{
		"creating": true, "deleting": true, "updating": true, "unmanaging": true,
		"backing-up": true, "restoring": true,
		"available": false, "error": false, "error_deleting": false,
	}
	if got := transitionalByStatus(snapshotsOf(observed)); !maps.Equal(got, want) {
		t.Errorf("transitional by status = %v, want %v", got, want)
	}
}

func TestOpenStackReportsABackupInTransitionByItsStatus(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, backupsPath, "backups_transitional.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Three of cinder's backup statuses are an operation in flight.
	want := map[string]bool{
		"creating": true, "deleting": true, "restoring": true,
		"available": false, "error": false, "error_deleting": false,
	}
	if got := transitionalByStatus(backupsOf(observed)); !maps.Equal(got, want) {
		t.Errorf("transitional by status = %v, want %v", got, want)
	}
}

func TestOpenStackFailsACopyTypeOnceForCopiesWithoutAProject(t *testing.T) {
	tests := []struct {
		resourceType string
		path         string
		fixture      string
		// first is the first copy of the listing cinder names no project for,
		// and owned the one between the two ownerless ones.
		first, owned string
		message      string
	}{
		{
			resourceType: "volume_snapshot",
			path:         snapshotsPath,
			fixture:      "snapshots_projectless.json",
			first:        "3c1d7e52-0a4f-4b96-9e28-6f5b1a8d3c07",
			owned:        "4d2e8f63-1b50-4ca7-8f39-7a6c2b9e4d18",
			message:      "cinder reports the snapshot 3c1d7e52-0a4f-4b96-9e28-6f5b1a8d3c07 without a project",
		},
		{
			resourceType: "volume_backup",
			path:         backupsPath,
			fixture:      "backups_projectless.json",
			first:        "6f40a185-3d72-4ec9-8b5b-9c8e4dbf6f3a",
			owned:        "7051b296-4e83-4fda-9c6c-ad9f5ec0704b",
			message:      "cinder reports the backup 6f40a185-3d72-4ec9-8b5b-9c8e4dbf6f3a without a project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.resourceType, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, tt.path, tt.fixture)
			cloud.serve(t, loadBalancersPath, "loadbalancers.json")
			writeCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

			// One reason however many copies cinder names no project for, so the
			// type's rows stay out of the missed-delete pass and a later type's
			// reason still reaches the run's stats.
			if len(errs) != 1 {
				t.Fatalf("ListResources() yielded %d errors (%v), want 1", len(errs), errs)
			}
			failed := enumerationErrorsOf(errs, tt.resourceType)
			if len(failed) != 1 {
				t.Fatalf("ListResources() error = %q, want an EnumerationError for %s", errs[0], tt.resourceType)
			}
			if want := "enumerating " + tt.resourceType + ": " + tt.message; errs[0].Error() != want {
				t.Errorf("ListResources() error = %q, want %q", errs[0], want)
			}

			// The walk goes on past the first ownerless copy: the owned one after
			// it is observed, and neither ownerless one is.
			var copies []string
			balancers := 0
			for _, resource := range observed {
				switch resource.ResourceType {
				case tt.resourceType:
					copies = append(copies, resource.ResourceID)
					if resource.ProjectID == "" {
						t.Errorf("%s %s is observed without a project, want it passed over",
							tt.resourceType, resource.ResourceID)
					}
				case "loadbalancer":
					balancers++
				}
			}
			if want := []string{tt.owned}; !slices.Equal(copies, want) {
				t.Errorf("observed %s = %v, want %v", tt.resourceType, copies, want)
			}
			// The type after the copies is still enumerated.
			if balancers == 0 {
				t.Error("ListResources() observed no load balancer, want the types after the copies enumerated")
			}
		})
	}
}

func TestOpenStackKeepsTheOtherTypesWhenCinderRefusesTheBackupListing(t *testing.T) {
	tests := []struct {
		name string
		code int
	}{
		// What cinder answers a microversion it cannot speak, 3.18 among them.
		{name: "a microversion cinder cannot speak", code: http.StatusNotAcceptable},
		{name: "a credential cinder does not accept", code: http.StatusUnauthorized},
		{name: "a cinder that is down", code: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
			cloud.serve(t, volumesPath, "volumes.json")
			cloud.serve(t, snapshotsPath, "snapshots.json")
			cloud.serve(t, loadBalancersPath, "loadbalancers.json")
			cloud.mux.HandleFunc("GET "+backupsPath, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.code)
				_, _ = fmt.Fprintf(w, `{"error": {"code": %d, "message": "refused"}}`, tt.code)
			})
			writeCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

			if len(errs) != 1 {
				t.Fatalf("ListResources() yielded %d errors (%v), want 1", len(errs), errs)
			}
			if failed := enumerationErrorsOf(errs, "volume_backup"); len(failed) != 1 {
				t.Fatalf("ListResources() error = %q, want an EnumerationError for volume_backup", errs[0])
			}
			if !strings.Contains(errs[0].Error(), strconv.Itoa(tt.code)) {
				t.Errorf("ListResources() error = %q, want it to name what cinder answered, %d",
					errs[0], tt.code)
			}
			if tt.code != http.StatusUnauthorized {
				var codeErr gophercloud.ErrUnexpectedResponseCode
				if !errors.As(errs[0], &codeErr) {
					t.Fatalf("ListResources() error = %q, want it to unwrap to cinder's response code", errs[0])
				}
				if codeErr.Actual != tt.code {
					t.Errorf("the reported response code = %d, want %d", codeErr.Actual, tt.code)
				}
			}

			// Every other type is observed, the load balancers listed after the
			// backups included, and no backup is.
			seen := map[string]int{}
			for _, resource := range observed {
				seen[resource.ResourceType]++
			}
			for _, resourceType := range []string{"instance", "volume", "volume_snapshot", "loadbalancer"} {
				if seen[resourceType] == 0 {
					t.Errorf("ListResources() observed no %s, want the types cinder's refusal does not touch", resourceType)
				}
			}
			if seen["volume_backup"] != 0 {
				t.Errorf("ListResources() observed %d backups, want none of a refused listing", seen["volume_backup"])
			}
		})
	}
}

// snapshotsOf and backupsOf are the observations of one copy type alone, in the
// order the stream yielded them.
func snapshotsOf(observed []reconciliation.ObservedResource) []reconciliation.ObservedResource {
	return ofType(observed, "volume_snapshot")
}

func backupsOf(observed []reconciliation.ObservedResource) []reconciliation.ObservedResource {
	return ofType(observed, "volume_backup")
}

func ofType(observed []reconciliation.ObservedResource, resourceType string) []reconciliation.ObservedResource {
	var of []reconciliation.ObservedResource
	for _, resource := range observed {
		if resource.ResourceType == resourceType {
			of = append(of, resource)
		}
	}
	return of
}

// transitionalByStatus says for every status the observations carry whether
// it was reported as transitional.
func transitionalByStatus(observed []reconciliation.ObservedResource) map[string]bool {
	got := map[string]bool{}
	for _, resource := range observed {
		got[resource.State] = resource.Transitional
	}
	return got
}

func TestOpenStackObservesEveryProjectsFloatingIPs(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, floatingIPsPath, "floatingips.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Every allocated address is active, whatever neutron says about it: an
	// address is billed for being allocated, and reporting the DOWN of a
	// detached one would be drift on every run for as long as it stays detached.
	//
	// The third address is one an old neutron reports without an address member
	// at all and the fourth one is unreadable. Both count as IPv4, because that
	// is what a deployment allocates unless it says otherwise, and an address
	// left unobserved would read as deleted.
	assertObserved(t, observed,
		`type=floating_ip id=e1a7c3b5-0d92-4f68-8a41-6b2c9d5e7f03 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"ip_version":4} created=2026-05-11T07:30:00Z UTC deleted=none `+
			`changed=2026-07-14T09:14:26Z UTC transitional=false`,
		`type=floating_ip id=f28d5a91-6c04-4e73-b1f8-9a2d7c3e5b46 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size={"ip_version":6} created=2026-05-12T09:00:00Z UTC deleted=none `+
			`changed=2026-05-12T09:00:00Z UTC transitional=false`,
		`type=floating_ip id=a3b6d8f2-4e01-4c95-87a3-5d1b9c6e2f48 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size={"ip_version":4} created=none deleted=none `+
			`changed=none transitional=false`,
		`type=floating_ip id=b45c9e17-2a68-4d03-91f7-6c8e0b3a5d92 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active `+
			`size={"ip_version":4} created=2026-05-13T18:22:07Z UTC deleted=none `+
			`changed=2026-07-20T16:46:11Z UTC transitional=false`)
}

func TestOpenStackReportsNoChangeInstantForAnUndatedAddress(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, floatingIPsPath, "floatingips_undated.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Neutron reports neither instant for this address, which is no evidence of
	// a recent change rather than a change at the zero instant.
	assertObserved(t, observed,
		`type=floating_ip id=c56d0f28-3b79-4e14-a208-7d9f1c4b6e03 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"ip_version":4} created=none deleted=none `+
			`changed=none transitional=false`)
}

func TestOpenStackObservesEveryProjectsImages(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, imagesPath, "images.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// The queued image is the one thing skipped: glance says that before the bits
	// are uploaded and there is a size to bill. The deactivated one still exists,
	// still occupies its 5 GiB of the store, and is still a live projection row —
	// glance publishes no notification that would have taken that row out, so
	// skipping it would book a delete for a resource that is there. It is
	// observed as the active image the collector booked, because "active" is the
	// only state a collector ever writes for an image. 2684354560 bytes are two
	// and a half gibibytes exactly. The name and the OS release are booked where
	// glance reports them as a non-empty string: the deactivated image carries an
	// empty os_distro and a numeric os_version, and neither is booked.
	assertObserved(t, observed,
		`type=image id=0b1c2d3e-4f50-4617-8394-0516273849ab `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"name":"ubuntu-24.04-server-cloudimg-amd64","os_distro":"ubuntu","os_version":"24.04","size_gb":2.5} `+
			`created=2026-03-01T12:00:00Z UTC deleted=none `+
			`changed=2026-03-01T12:07:42Z UTC transitional=false`,
		`type=image id=3e4f5061-7283-494a-b627-38495061728d `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"name":"rocky-9-generic-amd64","size_gb":5} `+
			`created=2026-03-06T09:45:31Z UTC deleted=none `+
			`changed=2026-08-10T17:02:14Z UTC transitional=false`)

	// No mapped notification announces a rename or a change of the release, so
	// the sync is the only source of either.
	for _, resource := range observed {
		if want := []string{"name", "os_distro", "os_version"}; !slices.Equal(resource.Unannounced, want) {
			t.Errorf("image %s is observed with unannounced members %#v, want %#v",
				resource.ResourceID, resource.Unannounced, want)
		}
	}
}

func TestOpenStackHoldsBackImagesGlanceNamesNoOwnerFor(t *testing.T) {
	cloud := newCloud(t)
	// Two of them, because a glance holding one of these holds as many as an
	// operator ever deleted a project of: the run has to say so once.
	cloud.serve(t, imagesPath, "images_ownerless.json")
	cloud.serve(t, volumesPath, "volumes.json")
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

	// The collector books such an image to the project of whoever registered it,
	// so it is a live projection row this run cannot match to an owner. The whole
	// type is held back rather than that row being booked deleted for an absence
	// the adapter caused: a delete is the one correction no later run undoes.
	//
	// One reason, whatever the listing holds. The type is already held back by the
	// first, and a run keeps 100 reasons at most (reconciliation/sync.go:59): one
	// per ownerless image would fill the whole record with copies of this and bury
	// whatever the listings after it failed with.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "image" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "image")
	}
	if !strings.Contains(errs[0].Error(), "1c2d3e4f-5061-4728-9405-1627384950bc") {
		t.Errorf("ListResources() error = %q, want it to name the image it could not place", errs[0])
	}

	// Only images stayed unknown. The types before them are enumerated as if
	// nothing had happened, and so is the one after: ending the image listing is
	// not ending the run.
	assertObserved(t, observed,
		`type=volume id=5b8c2d17-6e94-4a30-b7f1-2c8d5e0a9b64 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=in-use `+
			`size={"size_gb":100,"type":"ssd"} created=2026-06-02T08:15:00Z UTC deleted=none `+
			`changed=2026-07-14T09:13:02Z UTC transitional=false`,
		`type=volume id=c3f9a041-8b25-4d67-9e13-7a6c2b4d8e50 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error_deleting `+
			`size={"size_gb":25,"type":"hdd"} created=2026-06-11T21:03:44Z UTC deleted=none `+
			`changed=2026-08-05T02:41:18Z UTC transitional=false`,
		`type=loadbalancer id=4a5b6c7d-8e90-4123-a456-7b8c9d0e1f23 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"listeners":2,"pools":1} created=2026-04-20T10:00:00Z UTC deleted=none `+
			`changed=2026-07-14T09:20:31Z UTC transitional=false`,
		`type=loadbalancer id=6c7d8e90-1234-4567-8901-2d3e4f5a6b78 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_delete `+
			`size={"listeners":1,"pools":0} created=2026-05-28T16:11:39Z UTC deleted=none `+
			`changed=2026-08-16T21:58:04Z UTC transitional=true`,
		`type=loadbalancer id=7d8e9012-3456-4789-a012-3e4f5a6b7c89 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=pending_create `+
			`size={"listeners":0,"pools":0} created=2026-08-19T08:30:12Z UTC deleted=none `+
			`changed=2026-08-19T08:30:12Z UTC transitional=true`,
		`type=loadbalancer id=8e901234-5678-4890-b123-4f5a6b7c8d90 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_update `+
			`size={"listeners":1,"pools":1} created=2026-03-12T08:40:27Z UTC deleted=none `+
			`changed=2026-08-19T11:25:40Z UTC transitional=true`)
}

func TestOpenStackWalksTheImageListingPastTheOneItCannotPlace(t *testing.T) {
	cloud := newCloud(t)
	// Glance orders its listing newest first, so an ownerless image stands in
	// front of every image registered before it.
	cloud.serve(t, imagesPath, "images_ownerless_first.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	// The type is held back, which is what keeps the missed-delete pass off its
	// rows for this run.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "image" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "image")
	}

	// Holding the type back stops the deletes and nothing else: a create or an
	// update is still booked for every image the run observed. So the listing has
	// to be walked to its end. A run that stopped at the ownerless image would
	// leave every older image unobserved until somebody reaps the orphan by hand,
	// and its stats would read exactly as they do here — one error, the same
	// reason — with nothing saying that the type had stopped converging.
	assertObserved(t, observed,
		`type=image id=0b1c2d3e-4f50-4617-8394-0516273849ab `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"name":"ubuntu-24.04-server-cloudimg-amd64","size_gb":2.5} `+
			`created=2026-03-01T12:00:00Z UTC deleted=none `+
			`changed=2026-03-01T12:07:42Z UTC transitional=false`)
}

// hiddenImage is the active image the hidden-listing fixtures hold, as it is
// observed.
const hiddenImage = `type=image id=4f506172-8394-4a5b-9c6d-7e8f90a1b2c3 ` +
	`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=active ` +
	`size={"name":"centos-stream-9-retired","size_gb":1} ` +
	`created=2026-05-04T10:00:00Z UTC deleted=none ` +
	`changed=2026-08-12T14:19:11Z UTC transitional=false`

// visibleImages are the active images images.json holds, as they are observed.
var visibleImages = []string{
	`type=image id=0b1c2d3e-4f50-4617-8394-0516273849ab ` +
		`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active ` +
		`size={"name":"ubuntu-24.04-server-cloudimg-amd64","os_distro":"ubuntu","os_version":"24.04","size_gb":2.5} ` +
		`created=2026-03-01T12:00:00Z UTC deleted=none ` +
		`changed=2026-03-01T12:07:42Z UTC transitional=false`,
	`type=image id=3e4f5061-7283-494a-b627-38495061728d ` +
		`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active ` +
		`size={"name":"rocky-9-generic-amd64","size_gb":5} ` +
		`created=2026-03-06T09:45:31Z UTC deleted=none ` +
		`changed=2026-08-10T17:02:14Z UTC transitional=false`,
}

// loadBalancers are the load balancers loadbalancers.json holds, as they are
// observed.
var loadBalancers = []string{
	`type=loadbalancer id=4a5b6c7d-8e90-4123-a456-7b8c9d0e1f23 ` +
		`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active ` +
		`size={"listeners":2,"pools":1} created=2026-04-20T10:00:00Z UTC deleted=none ` +
		`changed=2026-07-14T09:20:31Z UTC transitional=false`,
	`type=loadbalancer id=6c7d8e90-1234-4567-8901-2d3e4f5a6b78 ` +
		`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_delete ` +
		`size={"listeners":1,"pools":0} created=2026-05-28T16:11:39Z UTC deleted=none ` +
		`changed=2026-08-16T21:58:04Z UTC transitional=true`,
	`type=loadbalancer id=7d8e9012-3456-4789-a012-3e4f5a6b7c89 ` +
		`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=pending_create ` +
		`size={"listeners":0,"pools":0} created=2026-08-19T08:30:12Z UTC deleted=none ` +
		`changed=2026-08-19T08:30:12Z UTC transitional=true`,
	`type=loadbalancer id=8e901234-5678-4890-b123-4f5a6b7c8d90 ` +
		`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_update ` +
		`size={"listeners":1,"pools":1} created=2026-03-12T08:40:27Z UTC deleted=none ` +
		`changed=2026-08-19T11:25:40Z UTC transitional=true`,
}

func TestOpenStackObservesTheImagesGlanceHides(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, imagesPath, "images.json")
	cloud.serveHidden(t, "images_hidden.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Glance's default listing leaves out every hidden image, for an admin too,
	// so a hidden image is observed from the second listing or not at all. The
	// queued one is skipped the way a visible queued image is.
	assertObserved(t, observed, append(slices.Clone(visibleImages), hiddenImage)...)

	// Both listings ask for visibility=all, without which glance answers another
	// project's community image to its owner alone. The visible one goes first,
	// so an image hidden between the two requests is observed twice rather than
	// not at all.
	requests := cloud.requestsTo(imagesPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2", len(requests), imagesPath)
	}
	for i, want := range []string{"visibility=all", "os_hidden=true&visibility=all"} {
		if got := requests[i].query.Encode(); got != want {
			t.Errorf("image request %d asked for %q, want %q", i+1, got, want)
		}
	}
}

func TestOpenStackHoldsBackImagesWhenTheHiddenListingFails(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, imagesPath, "images.json")
	// No hidden page is recorded, so that half of the image listing fails while
	// the visible half answered in full.
	cloud.serveHidden(t)
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

	// A hidden image this run could not read must not be booked deleted, so the
	// whole type is held back even though every visible image was observed.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "image" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "image")
	}
	var codeErr gophercloud.ErrUnexpectedResponseCode
	if !errors.As(errs[0], &codeErr) {
		t.Fatalf("ListResources() error = %q, want it to unwrap to the cloud's response code", errs[0])
	}
	if codeErr.Actual != http.StatusInternalServerError {
		t.Errorf("the reported response code = %d, want %d",
			codeErr.Actual, http.StatusInternalServerError)
	}
	// The request the error names is what tells an operator which of the two
	// listings failed.
	if !strings.Contains(errs[0].Error(), "os_hidden=true") {
		t.Errorf("ListResources() error = %q, want it to name the hidden listing", errs[0])
	}

	// The visible images stay observed, and the type after them is enumerated as
	// if nothing had happened.
	assertObserved(t, observed, slices.Concat(visibleImages, loadBalancers)...)
}

func TestOpenStackHoldsBackImagesOnceGlanceIsDown(t *testing.T) {
	cloud := newCloud(t)
	// No page is recorded for either listing, so both image requests fail, the
	// way they do while glance itself is down.
	cloud.serve(t, imagesPath)
	cloud.serveHidden(t)
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

	// Each failed request is one reason, so an operator reads which of the two
	// listings failed, and the type is held back either way.
	if len(errs) != 2 {
		t.Fatalf("ListResources() yielded %d errors, want 2: %v", len(errs), errs)
	}
	for i, want := range []string{"images?visibility=all", "images?os_hidden=true&visibility=all"} {
		var enumErr *reconciliation.EnumerationError
		if !errors.As(errs[i], &enumErr) || enumErr.ResourceType != "image" {
			t.Errorf("error %d = %q, want an image EnumerationError", i+1, errs[i])
		}
		if !strings.Contains(errs[i].Error(), want) {
			t.Errorf("error %d = %q, want it to name %q", i+1, errs[i], want)
		}
	}

	// The type after glance is enumerated as if nothing had happened.
	assertObserved(t, observed, loadBalancers...)
}

func TestOpenStackWalksTheHiddenListingAfterTheVisibleOneFailed(t *testing.T) {
	cloud := newCloud(t)
	// No visible page is recorded, so the first of the two image listings fails.
	cloud.serve(t, imagesPath)
	cloud.serveHidden(t, "images_hidden.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "image" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "image")
	}
	if strings.Contains(errs[0].Error(), "os_hidden") {
		t.Errorf("ListResources() error = %q, want it to name the visible listing", errs[0])
	}

	// Holding the type back stops the deletes and nothing else, so the hidden
	// listing is still walked: a hidden image's create or update still lands.
	assertObserved(t, observed, hiddenImage)
}

func TestOpenStackReportsOneOwnerlessImageAcrossBothListings(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, imagesPath, "images_ownerless.json")
	cloud.serveHidden(t, "images_hidden_ownerless.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	// Both listings hold ownerless images, and the run still gives one reason:
	// the type is held back by the first, wherever the others are listed.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "image" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "image")
	}
	if !strings.Contains(errs[0].Error(), "1c2d3e4f-5061-4728-9405-1627384950bc") {
		t.Errorf("ListResources() error = %q, want it to name the first image it could not place",
			errs[0])
	}

	assertObserved(t, observed, hiddenImage)
}

func TestOpenStackEndsTheRunCancelledDuringTheHiddenListing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cloud := newCloud(t)
	cloud.serve(t, imagesPath, "images.json")
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	cloud.cancelDuring(cancel, func(seen request) bool {
		return seen.path == imagesPath && hidden(seen.query)
	})
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx,
		map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

	// The second listing ends the run like any other, rather than the type being
	// held back and the run carrying on with octavia.
	assertRunEnded(t, errs)
	if !strings.Contains(errs[0].Error(), "enumerating image") {
		t.Errorf("ListResources() error = %q, want it to name the image listing", errs[0])
	}

	assertObserved(t, observed, visibleImages...)
	if requests := cloud.requestsTo(loadBalancersPath); len(requests) != 0 {
		t.Errorf("the cloud answered %d requests for %s, want none after the run ended",
			len(requests), loadBalancersPath)
	}
}

// The shares shares.json holds, as the adapter observes them: manila's status
// as it reads, the share type's name where manila names one, and the instant
// manila created the share, which its listing also reports as the last change
// because the listing carries no updated_at.
var listedShares = []string{
	`type=share id=5a6b7c8d-9e0f-4a1b-8c2d-3e4f5a6b7c8d project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 ` +
		`state=available size={"size_gb":100,"type":"default"} created=2026-06-10T09:00:00Z UTC ` +
		`deleted=none changed=2026-06-10T09:00:00Z UTC transitional=false`,
	`type=share id=6b7c8d9e-0f1a-4b2c-9d3e-4f5a6b7c8d9e project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 ` +
		`state=error size={"size_gb":50,"type":"replicated"} created=2026-06-12T14:30:00Z UTC ` +
		`deleted=none changed=2026-06-12T14:30:00Z UTC transitional=false`,
	`type=share id=5f6a7b8c-9d0e-4f1a-8b2c-3d4e5f6a7b8c project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 ` +
		`state=available size={"size_gb":200,"type":"replicated"} created=2026-06-14T16:45:00Z UTC ` +
		`deleted=none changed=2026-06-14T16:45:00Z UTC transitional=false`,
	// A null share_type_name and an empty one name no type.
	`type=share id=7c8d9e0f-1a2b-4c3d-8e4f-5a6b7c8d9e0f project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 ` +
		`state=available size={"size_gb":20} created=2026-05-02T08:15:00Z UTC ` +
		`deleted=none changed=2026-05-02T08:15:00Z UTC transitional=false`,
	`type=share id=8d9e0f1a-2b3c-4d4e-9f5a-6b7c8d9e0f1a project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 ` +
		`state=available size={"size_gb":10} created=2026-05-03T08:15:00Z UTC ` +
		`deleted=none changed=2026-05-03T08:15:00Z UTC transitional=false`,
}

// recycledShare is the share shares_soft_deleted.json holds in manila's recycle
// bin, observed like any other.
const recycledShare = `type=share id=9e0f1a2b-3c4d-4e5f-8a6b-7c8d9e0f1a2b ` +
	`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=available size={"size_gb":30,"type":"default"} ` +
	`created=2026-06-20T11:00:00Z UTC deleted=none changed=2026-06-20T11:00:00Z UTC transitional=false`

// withManila is the adapter_config of a cloud whose shares are enumerated.
var withManila = map[string]any{"os_cloud": testCloud, "include_manila": true}

func TestOpenStackObservesSharesOnlyOnRequest(t *testing.T) {
	t.Run("manila is left alone by default", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, sharesPath, "shares.json")
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}
		if len(observed) != 0 {
			t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
		}
		// A deployment that runs no manila must not be asked about it at all.
		for _, seen := range cloud.requests() {
			if strings.HasPrefix(seen.path, "/share/") {
				t.Errorf("the cloud answered a request for %s, want none to the shared file system", seen.path)
			}
		}
	})

	t.Run("manila is enumerated on request", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, sharesPath, "shares.json")
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			withManila, nil, time.Now().UTC()))
		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}

		assertObserved(t, observed, listedShares...)
		if requests := cloud.requestsTo(sharesPath); len(requests) != 2 {
			t.Errorf("the cloud answered %d requests for %s, want both share listings", len(requests), sharesPath)
		}
	})
}

func TestOpenStackObservesEveryProjectsShares(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares.json")
	cloud.serveSoftDeleted(t, "shares_empty.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	assertObserved(t, observed, listedShares...)

	// The default listing goes first, so a share soft-deleted between the two
	// requests is observed twice rather than not at all. Neither asks for a
	// limit: manila answers an unlimited listing whole, and paging by offset
	// could skip a share. Both are asked at the microversion that lists the
	// recycle bin and names a share's type.
	requests := cloud.requestsTo(sharesPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2", len(requests), sharesPath)
	}
	for i, want := range []string{"all_tenants=true", "all_tenants=true&is_soft_deleted=true"} {
		if got := requests[i].query.Encode(); got != want {
			t.Errorf("share request %d asked for %q, want %q", i+1, got, want)
		}
		if got := requests[i].shareMicroversion; got != "2.69" {
			t.Errorf("share request %d asked for shared file system microversion %q, want %q",
				i+1, got, "2.69")
		}
	}

	// A manila before 2023.2 names no share type on the bus, so the type is a
	// member the sync delivers for the first time. Every other member is one the
	// collector's events report.
	for _, resource := range observed {
		if !slices.Equal(resource.Introduced, []string{"type"}) {
			t.Errorf("share %s is observed with introduced members %#v, want [type]",
				resource.ResourceID, resource.Introduced)
		}
		if resource.Unannounced != nil {
			t.Errorf("share %s is observed with unannounced members %#v, want none",
				resource.ResourceID, resource.Unannounced)
		}
		if resource.Application != nil {
			t.Errorf("share %s is observed with the application %q, want none",
				resource.ResourceID, *resource.Application)
		}
	}
}

func TestOpenStackObservesTheSharesInTheRecycleBin(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares_empty.json")
	cloud.serveSoftDeleted(t, "shares_soft_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Manila's default listing leaves out the shares in its recycle bin, and a
	// share there is billed until manila deletes it, so it is observed from the
	// second listing like any other and the missed-delete pass leaves it alone.
	assertObserved(t, observed, recycledShare)
}

func TestOpenStackReportsAShareInTransitionByItsStatus(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares_transitional.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	want := map[string]bool{
		"creating": true, "deleting": true, "manage_starting": true, "unmanage_starting": true,
		"extending": true, "shrinking": true, "migrating": true, "migrating_to": true,
		"restoring": true, "reverting": true, "server_migrating": true, "server_migrating_to": true,
		"backup_restoring": true, "backup_creating": true, "ensuring": true,
		"reverting_to_snapshot": true, "creating_from_snapshot": true, "replication_change": true,
		// A share rests in these, a failed one included, and the run books them
		// as they read.
		"available": false, "error": false, "inactive": false, "shrinking_error": false,
		"awaiting_transfer": false,
	}
	if got := transitionalByStatus(ofType(observed, "share")); !reflect.DeepEqual(got, want) {
		t.Errorf("transitional by status = %v, want %v", got, want)
	}
}

func TestOpenStackFailsSharesOnceForSharesWithoutAProject(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares_projectless.json")
	cloud.serveSoftDeleted(t, "shares_soft_deleted_projectless.json")
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true, "include_manila": true},
		nil, time.Now().UTC()))

	// Both listings hold shares manila names no project for, one of them in the
	// recycle bin, and the run still gives one reason: the type is held back by
	// the first, so its rows stay out of the missed-delete pass.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors (%v), want 1", len(errs), errs)
	}
	if failed := enumerationErrorsOf(errs, "share"); len(failed) != 1 {
		t.Fatalf("ListResources() error = %q, want an EnumerationError for share", errs[0])
	}
	const want = "enumerating share: manila reports the share " +
		"0f1a2b3c-4d5e-4f6a-9b7c-8d9e0f1a2b3c without a project"
	if errs[0].Error() != want {
		t.Errorf("ListResources() error = %q, want %q", errs[0], want)
	}

	// The walk goes on past every ownerless share, into the recycle bin as well,
	// and observes the owned ones. The load balancers were listed before.
	var shares []string
	for _, resource := range ofType(observed, "share") {
		shares = append(shares, resource.ResourceID)
	}
	owned := []string{"1a2b3c4d-5e6f-4a7b-8c8d-9e0f1a2b3c4d", "4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f7a"}
	if !slices.Equal(shares, owned) {
		t.Errorf("observed shares = %v, want the owned %v", shares, owned)
	}
	if len(ofType(observed, "loadbalancer")) == 0 {
		t.Error("ListResources() observed no load balancer, want the other types enumerated")
	}
}

func TestOpenStackHoldsBackSharesWhenTheRecycleBinListingFails(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares.json")
	// No recycle bin page is recorded, so that half of the share listing fails
	// while the default half answered in full.
	cloud.serveSoftDeleted(t)
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))

	// A share in the recycle bin this run could not read must not be booked
	// deleted, so the whole type is held back.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	if failed := enumerationErrorsOf(errs, "share"); len(failed) != 1 {
		t.Fatalf("ListResources() error = %q, want an EnumerationError for share", errs[0])
	}
	var codeErr gophercloud.ErrUnexpectedResponseCode
	if !errors.As(errs[0], &codeErr) {
		t.Fatalf("ListResources() error = %q, want it to unwrap to the cloud's response code", errs[0])
	}
	if codeErr.Actual != http.StatusInternalServerError {
		t.Errorf("the reported response code = %d, want %d", codeErr.Actual, http.StatusInternalServerError)
	}
	if !strings.Contains(errs[0].Error(), "is_soft_deleted=true") {
		t.Errorf("ListResources() error = %q, want it to name the recycle bin listing", errs[0])
	}

	assertObserved(t, observed, listedShares...)
}

func TestOpenStackWalksTheRecycleBinAfterTheDefaultListingFailed(t *testing.T) {
	cloud := newCloud(t)
	cloud.mux.HandleFunc("GET "+sharesPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !softDeleted(r.URL.Query()) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error": {"code": 503, "message": "unavailable"}}`)
			return
		}
		_, _ = w.Write(cloud.fixture(t, "shares_soft_deleted.json"))
	})
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))

	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1: %v", len(errs), errs)
	}
	if failed := enumerationErrorsOf(errs, "share"); len(failed) != 1 {
		t.Fatalf("ListResources() error = %q, want an EnumerationError for share", errs[0])
	}
	if !strings.Contains(errs[0].Error(), "503") || strings.Contains(errs[0].Error(), "is_soft_deleted") {
		t.Errorf("ListResources() error = %q, want it to name the default listing's 503", errs[0])
	}

	// Holding the type back stops the deletes and nothing else, so the recycle
	// bin is still walked: a share there still has its create or update booked.
	assertObserved(t, observed, recycledShare)
}

func TestOpenStackKeepsTheOtherTypesWhenManilaRefusesBothShareListings(t *testing.T) {
	tests := []struct {
		name string
		code int
	}{
		// What manila answers a microversion it cannot speak, 2.69 among them.
		{name: "a microversion manila cannot speak", code: http.StatusNotAcceptable},
		{name: "a credential manila does not accept", code: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
			cloud.serve(t, volumesPath, "volumes.json")
			cloud.serve(t, snapshotsPath, "snapshots.json")
			cloud.serve(t, backupsPath, "backups.json")
			cloud.serve(t, loadBalancersPath, "loadbalancers.json")
			cloud.mux.HandleFunc("GET "+sharesPath, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.code)
				_, _ = fmt.Fprintf(w, `{"error": {"code": %d, "message": "refused"}}`, tt.code)
			})
			writeCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				map[string]any{"os_cloud": testCloud, "include_octavia": true, "include_manila": true},
				nil, time.Now().UTC()))

			// Each of the two listings is refused and is one reason, the way a
			// glance that is down is, and both name share.
			if len(errs) != 2 {
				t.Fatalf("ListResources() yielded %d errors (%v), want 2", len(errs), errs)
			}
			if failed := enumerationErrorsOf(errs, "share"); len(failed) != 2 {
				t.Fatalf("ListResources() errors = %v, want two EnumerationErrors for share", errs)
			}
			for _, err := range errs {
				if !strings.Contains(err.Error(), strconv.Itoa(tt.code)) {
					t.Errorf("ListResources() error = %q, want it to name what manila answered, %d", err, tt.code)
				}
				if tt.code != http.StatusUnauthorized {
					var codeErr gophercloud.ErrUnexpectedResponseCode
					if !errors.As(err, &codeErr) || codeErr.Actual != tt.code {
						t.Errorf("ListResources() error = %q, want it to unwrap to manila's %d", err, tt.code)
					}
				}
			}

			seen := map[string]int{}
			for _, resource := range observed {
				seen[resource.ResourceType]++
			}
			for _, resourceType := range []string{
				"instance", "volume", "volume_snapshot", "volume_backup", "loadbalancer",
			} {
				if seen[resourceType] == 0 {
					t.Errorf("ListResources() observed no %s, want the types manila's refusal does not touch",
						resourceType)
				}
			}
			if seen["share"] != 0 {
				t.Errorf("ListResources() observed %d shares, want none of a refused listing", seen["share"])
			}
		})
	}
}

func TestOpenStackFailsSharesOnACloudWithoutManila(t *testing.T) {
	cloud := newCloud(t, "sharev2")
	cloud.serve(t, volumesPath, "volumes.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		withManila, nil, time.Now().UTC()))

	// The catalog names neither shared-file-system nor sharev2, so building the
	// client fails, for share alone.
	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors (%v), want 1", len(errs), errs)
	}
	if failed := enumerationErrorsOf(errs, "share"); len(failed) != 1 {
		t.Fatalf("ListResources() error = %q, want an EnumerationError for share", errs[0])
	}
	if want := "enumerating share: building the service client: "; !strings.HasPrefix(errs[0].Error(), want) {
		t.Errorf("ListResources() error = %q, want it to start with %q", errs[0], want)
	}
	if len(ofType(observed, "volume")) == 0 {
		t.Error("ListResources() observed no volume, want the other types enumerated")
	}
}

func TestOpenStackEndsTheRunCancelledDuringTheRecycleBinListing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cloud := newCloud(t)
	cloud.serve(t, sharesPath, "shares.json")
	cloud.cancelDuring(cancel, func(seen request) bool {
		return seen.path == sharesPath && softDeleted(seen.query)
	})
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx,
		withManila, nil, time.Now().UTC()))

	// The second listing ends the run like any other, rather than the type being
	// held back.
	assertRunEnded(t, errs)
	if want := "the run ended while enumerating share: context canceled"; errs[0].Error() != want {
		t.Errorf("ListResources() error = %q, want %q", errs[0], want)
	}

	assertObserved(t, observed, listedShares...)
	// Nothing is attempted once the run ended: the recycle bin request is the
	// last one the cloud saw.
	requests := cloud.requests()
	if last := requests[len(requests)-1]; last.path != sharesPath || !softDeleted(last.query) {
		t.Errorf("the last request asked for %s?%s, want the recycle bin listing", last.path, last.query.Encode())
	}
}

func TestOpenStackObservesLoadBalancersOnlyOnRequest(t *testing.T) {
	t.Run("octavia is left alone by default", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, loadBalancersPath, "loadbalancers.json")
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}
		if len(observed) != 0 {
			t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
		}
		// A deployment that runs no octavia must not be asked about it at all, and
		// the recorded requests are the only place that shows.
		if requests := cloud.requestsTo(loadBalancersPath); len(requests) != 0 {
			t.Errorf("the cloud answered %d requests for %s, want none",
				len(requests), loadBalancersPath)
		}
	})

	t.Run("octavia is enumerated on request", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serve(t, loadBalancersPath, "loadbalancers.json")
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))
		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}

		// Octavia keeps a deleted load balancer in its listing, and observing one
		// would resurrect a resource that is gone. One in pending_create,
		// pending_update or pending_delete is observed in transition: the run books
		// nothing for it, and its row is not booked deleted before octavia sends
		// delete.end. A balancer octavia never updated changed when it was created.
		assertObserved(t, observed,
			`type=loadbalancer id=4a5b6c7d-8e90-4123-a456-7b8c9d0e1f23 `+
				`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
				`size={"listeners":2,"pools":1} created=2026-04-20T10:00:00Z UTC deleted=none `+
				`changed=2026-07-14T09:20:31Z UTC transitional=false`,
			`type=loadbalancer id=6c7d8e90-1234-4567-8901-2d3e4f5a6b78 `+
				`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_delete `+
				`size={"listeners":1,"pools":0} created=2026-05-28T16:11:39Z UTC deleted=none `+
				`changed=2026-08-16T21:58:04Z UTC transitional=true`,
			`type=loadbalancer id=7d8e9012-3456-4789-a012-3e4f5a6b7c89 `+
				`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=pending_create `+
				`size={"listeners":0,"pools":0} created=2026-08-19T08:30:12Z UTC deleted=none `+
				`changed=2026-08-19T08:30:12Z UTC transitional=true`,
			`type=loadbalancer id=8e901234-5678-4890-b123-4f5a6b7c8d90 `+
				`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=pending_update `+
				`size={"listeners":1,"pools":1} created=2026-03-12T08:40:27Z UTC deleted=none `+
				`changed=2026-08-19T11:25:40Z UTC transitional=true`)
	})
}

// TestOpenStackMarksTheMembersNoNotificationCarriesUnannounced pins which
// observations name size members no notification carries. Octavia's
// notifications name neither the listeners nor the pools of a load balancer, so
// a sync is their only source, and no mapped notification announces a change to
// the name or the OS release of an image. The gateway sends no notification at
// all. Every other member is what the collector's events report.
func TestOpenStackMarksTheMembersNoNotificationCarriesUnannounced(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	cloud.serve(t, volumesPath, "volumes.json")
	cloud.serve(t, floatingIPsPath, "floatingips.json")
	cloud.serve(t, imagesPath, "images.json")
	cloud.serve(t, snapshotsPath, "snapshots.json")
	cloud.serve(t, backupsPath, "backups.json")
	cloud.serve(t, loadBalancersPath, "loadbalancers.json")
	cloud.serveGateway(map[string]reply{projectAlpha + "/assets": stored(projectAlpha, 1<<30)})
	writeGatewayCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud, "include_octavia": true, "include_rgw": true},
		nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	seenTypes := map[string]int{}
	for _, resource := range observed {
		seenTypes[resource.ResourceType]++
		// Every recorded server was booted from an image, whose id nova reports
		// in every notification, so no instance names a member unannounced.
		var want []string
		switch resource.ResourceType {
		case "loadbalancer":
			want = []string{"listeners", "pools"}
		case "image":
			want = []string{"name", "os_distro", "os_version"}
		case "bucket":
			want = []string{"size_gb"}
		}
		if !slices.Equal(resource.Unannounced, want) || (want == nil) != (resource.Unannounced == nil) {
			t.Errorf("%s %s is observed with unannounced members %#v, want %#v",
				resource.ResourceType, resource.ResourceID, resource.Unannounced, want)
		}
	}
	// A type the cloud answered nothing for would pass the loop above without
	// being held to anything.
	for _, resourceType := range []string{
		"instance", "volume", "floating_ip", "image", "volume_snapshot", "volume_backup", "loadbalancer",
		"bucket",
	} {
		if seenTypes[resourceType] == 0 {
			t.Errorf("ListResources() observed no %s, want the recorded ones", resourceType)
		}
	}
}

// applicationsOf renders the application each observation of one type carries, in
// the order of the listing. It tells a resource observed without the tag from one
// whose application was not observed, which are the two the diff treats apart.
func applicationsOf(observed []reconciliation.ObservedResource, resourceType string) []string {
	var applications []string
	for _, resource := range ofType(observed, resourceType) {
		application := "none"
		if resource.Application != nil {
			application = strconv.Quote(*resource.Application)
		}
		applications = append(applications, resource.ResourceID+" "+application)
	}
	return applications
}

// TestOpenStackObservesTheApplication covers the value read from the metadata of
// servers and volumes. Of the four recorded ones of each type, the first carries
// the key, the second has empty metadata, the third spells the key in another
// case, and the fourth is listed without the metadata member. The fourth is nil:
// an answer that says nothing about metadata must not clear what the projection
// holds. No other type is observed with an application, whatever the cloud is
// configured with.
func TestOpenStackObservesTheApplication(t *testing.T) {
	taggedServers := []string{
		`1b7e4c02-5d3a-4f86-9a1c-e08d2b6f7c31 "web"`,
		`6f2a9d85-c417-4b0e-8e53-7a1d4c9b2e60 ""`,
		`a83c5e17-2b96-4d7f-b04a-5c8e1f3d6a92 ""`,
		`d40f7b6a-91e8-4c25-a6d7-3b2c0e5f8a14 none`,
		// Its value holds two NULs, which the collector removes as well. One left
		// in would get every event of the server refused at ingest.
		`e92d4a07-63cb-4f18-95ae-1c7f0b8d2e53 "web"`,
	}
	taggedVolumes := []string{
		`27c8e1f4-0a5b-4396-8d2e-b16f9c4a7d53 "database"`,
		`58d16a3f-e74c-4b81-9c60-2f5a8e0b3d97 ""`,
		`93fa0b2d-6c15-4e78-a5b9-8d7e4c1f6023 ""`,
		`ce5b7940-18ad-4f32-b7e6-a94c3d0f5b68 none`,
		`0d4e7a96-b28f-4c53-8e1b-f5a3c9d60721 "web"`,
	}

	tests := []struct {
		name        string
		cfg         map[string]any
		wantServers []string
		wantVolumes []string
	}{
		{
			name:        "the key is configured",
			cfg:         map[string]any{"application_key": "application"},
			wantServers: taggedServers,
			wantVolumes: taggedVolumes,
		},
		{
			// The collector trims TALLY_OSC_APPLICATION_KEY, so the same text in
			// both places has to name the same key here.
			name:        "the configured key is padded",
			cfg:         map[string]any{"application_key": " application\t"},
			wantServers: taggedServers,
			wantVolumes: taggedVolumes,
		},
		{
			name: "no key is configured",
			cfg:  map[string]any{},
			wantServers: []string{
				`1b7e4c02-5d3a-4f86-9a1c-e08d2b6f7c31 none`,
				`6f2a9d85-c417-4b0e-8e53-7a1d4c9b2e60 none`,
				`a83c5e17-2b96-4d7f-b04a-5c8e1f3d6a92 none`,
				`d40f7b6a-91e8-4c25-a6d7-3b2c0e5f8a14 none`,
				`e92d4a07-63cb-4f18-95ae-1c7f0b8d2e53 none`,
			},
			wantVolumes: []string{
				`27c8e1f4-0a5b-4396-8d2e-b16f9c4a7d53 none`,
				`58d16a3f-e74c-4b81-9c60-2f5a8e0b3d97 none`,
				`93fa0b2d-6c15-4e78-a5b9-8d7e4c1f6023 none`,
				`ce5b7940-18ad-4f32-b7e6-a94c3d0f5b68 none`,
				`0d4e7a96-b28f-4c53-8e1b-f5a3c9d60721 none`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, serversPath, "servers_application.json")
			cloud.serve(t, volumesPath, "volumes_application.json")
			cloud.serve(t, floatingIPsPath, "floatingips.json")
			cloud.serve(t, imagesPath, "images.json")
			cloud.serve(t, snapshotsPath, "snapshots.json")
			cloud.serve(t, backupsPath, "backups.json")
			cloud.serve(t, loadBalancersPath, "loadbalancers.json")
			writeCloudsYAML(t, cloud.URL)

			cfg := map[string]any{"os_cloud": testCloud, "include_octavia": true}
			maps.Copy(cfg, tt.cfg)
			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				cfg, nil, time.Now().UTC()))
			if len(errs) != 0 {
				t.Fatalf("ListResources() errors = %v, want none", errs)
			}

			for resourceType, want := range map[string][]string{
				"instance": tt.wantServers, "volume": tt.wantVolumes,
			} {
				if got := applicationsOf(observed, resourceType); !slices.Equal(got, want) {
					t.Errorf("ListResources() observed the %s applications\n\t%s\nwant\n\t%s", resourceType,
						strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
				}
			}
			for _, resourceType := range []string{
				"floating_ip", "image", "volume_snapshot", "volume_backup", "loadbalancer",
			} {
				applications := applicationsOf(observed, resourceType)
				if len(applications) == 0 {
					t.Errorf("ListResources() observed no %s, want the recorded ones", resourceType)
				}
				for _, application := range applications {
					if !strings.HasSuffix(application, " none") {
						t.Errorf("%s %s is observed with an application, want none", resourceType, application)
					}
				}
			}
		})
	}
}

func TestOpenStackObservesNothingOfAnEmptyCloud(t *testing.T) {
	cloud := newCloud(t)
	listings := map[string]string{
		serversPath:       "servers_empty.json",
		volumesPath:       "volumes_empty.json",
		floatingIPsPath:   "floatingips_empty.json",
		imagesPath:        "images_empty.json",
		snapshotsPath:     "snapshots_empty.json",
		backupsPath:       "backups_empty.json",
		loadBalancersPath: "loadbalancers_empty.json",
		sharesPath:        "shares_empty.json",
	}
	for path, fixture := range listings {
		cloud.serve(t, path, fixture)
	}
	cloud.serveHidden(t, "images_empty.json")
	cloud.serveSoftDeleted(t, "shares_empty.json")
	cloud.serveGateway(nil)
	writeGatewayCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{
			"os_cloud": testCloud, "include_octavia": true, "include_manila": true, "include_rgw": true,
		},
		nil, time.Now().UTC()))

	// A cloud that holds nothing is not a cloud that failed. Every type has to
	// come back empty and complete, or the missed-delete pass would skip the one
	// type a sync of an emptied project has the most to say about.
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	if len(observed) != 0 {
		t.Errorf("ListResources() yielded %d observations, want 0", len(observed))
	}
	for path := range listings {
		// Glance's inventory is two listings, the visible and the hidden one, and
		// manila's is two, the default and the recycle bin.
		want := 1
		if path == imagesPath || path == sharesPath {
			want = 2
		}
		if requests := cloud.requestsTo(path); len(requests) != want {
			t.Errorf("the cloud answered %d requests for %s, want %d", len(requests), path, want)
		}
	}
	// A gateway without a bucket is asked for the names and for nothing else.
	if requests := cloud.requestsTo(gatewayPath); len(requests) != 1 {
		t.Errorf("the gateway answered %d requests, want 1", len(requests))
	}
}

func TestOpenStackHoldsBackOnlyTheTypeWhoseListingBreaks(t *testing.T) {
	cloud := newCloud(t)
	// The recorded first page links to a second one the cloud then fails to
	// answer, which is the outage that hits a sync mid-pagination.
	cloud.serve(t, serversPath, "servers_page1.json")
	cloud.serve(t, volumesPath, "volumes.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	assertServersHeldBack(t, errs, "500")

	// What the broken listing did report stays reported, and the types after it
	// are enumerated as if nothing had happened: the types the server listing
	// speaks for are the only ones the missed-delete pass has to leave alone.
	assertObserved(t, observed,
		`type=instance id=7f3a1c58-9d2b-4e17-8c6a-2b5d0e9f4a31 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"disk_gb":30,"flavor":"m1.small","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":0.5,"vcpus":1} `+
			`created=2026-07-14T09:12:33Z UTC deleted=none `+
			`changed=2026-08-01T11:04:52Z UTC transitional=false`,
		`type=volume id=5b8c2d17-6e94-4a30-b7f1-2c8d5e0a9b64 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=in-use `+
			`size={"size_gb":100,"type":"ssd"} created=2026-06-02T08:15:00Z UTC deleted=none `+
			`changed=2026-07-14T09:13:02Z UTC transitional=false`,
		`type=volume id=c3f9a041-8b25-4d67-9e13-7a6c2b4d8e50 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error_deleting `+
			`size={"size_gb":25,"type":"hdd"} created=2026-06-11T21:03:44Z UTC deleted=none `+
			`changed=2026-08-05T02:41:18Z UTC transitional=false`)
}

func TestOpenStackReportsWhatTheCloudAnsweredOnTheTypeThatFailed(t *testing.T) {
	cloud := newCloud(t)
	// No volume page is recorded, so the listing is answered with a 500.
	cloud.serve(t, volumesPath)
	cloud.serve(t, imagesPath, "images.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	var enumErr *reconciliation.EnumerationError
	if !errors.As(errs[0], &enumErr) {
		t.Fatalf("ListResources() error = %q, want an EnumerationError", errs[0])
	}
	if enumErr.ResourceType != "volume" {
		t.Errorf("EnumerationError.ResourceType = %q, want %q", enumErr.ResourceType, "volume")
	}

	// The cloud's own answer survives the wrapping. What cinder replied is the
	// difference between a service that is down and one that refused the
	// credentials, and an operator reading the run's errors needs it.
	var codeErr gophercloud.ErrUnexpectedResponseCode
	if !errors.As(errs[0], &codeErr) {
		t.Fatalf("ListResources() error = %q, want it to unwrap to the cloud's response code", errs[0])
	}
	if codeErr.Actual != http.StatusInternalServerError {
		t.Errorf("the reported response code = %d, want %d",
			codeErr.Actual, http.StatusInternalServerError)
	}

	// Only volumes stayed unknown. Glance answered, and its images are observed
	// after cinder failed.
	assertObserved(t, observed,
		`type=image id=0b1c2d3e-4f50-4617-8394-0516273849ab `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"name":"ubuntu-24.04-server-cloudimg-amd64","os_distro":"ubuntu","os_version":"24.04","size_gb":2.5} `+
			`created=2026-03-01T12:00:00Z UTC deleted=none `+
			`changed=2026-03-01T12:07:42Z UTC transitional=false`,
		`type=image id=3e4f5061-7283-494a-b627-38495061728d `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"name":"rocky-9-generic-amd64","size_gb":5} `+
			`created=2026-03-06T09:45:31Z UTC deleted=none `+
			`changed=2026-08-10T17:02:14Z UTC transitional=false`)
}

func TestOpenStackObservesTheInstancesDeletedSinceTheLastRun(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_empty.json")
	cloud.serveDeleted(t, "servers_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	// The bound arrives in whatever zone the last run's timestamp came back in,
	// and nova is asked in UTC either way: two runs of one cloud have to walk the
	// window the sync missed, not the one the zone spelled. It is two hours back
	// rather than a fixed date, so the window the run asks for is the one the
	// bound names rather than the floor a stale bound is clamped to.
	since := time.Now().Add(-2 * time.Hour).Truncate(time.Second).
		In(time.FixedZone("+02:00", 2*60*60))

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(serversPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2: the live listing and the deleted one",
			len(requests), serversPath)
	}
	if got := requests[0].query.Get("deleted"); got != "" {
		t.Errorf("the live listing asked for deleted=%q, want the live inventory", got)
	}

	deleted := requests[1]
	if got := deleted.query.Get("deleted"); got != "true" {
		t.Errorf("the deleted listing asked for deleted=%q, want %q", got, "true")
	}
	// Without the bound the listing would be every instance the cloud ever ran,
	// and with the wrong one it would be a window this run is not responsible for.
	// The zone is the assertion that matters: the same instant spelled in +02:00
	// names a window two hours off the one the sync missed.
	if want := since.UTC().Format(time.RFC3339); deleted.query.Get("changes-since") != want {
		t.Errorf("the deleted listing asked for changes-since=%q, want %q",
			deleted.query.Get("changes-since"), want)
	}
	// A delete is as much every project's as an instance is.
	if got := deleted.query.Get("all_tenants"); got != "true" {
		t.Errorf("the deleted listing asked for all_tenants=%q, want %q", got, "true")
	}

	// A deleted instance is reported by its key alone: what it was and who owned
	// it is what the projection row already holds. The instant is nova's own, to
	// the precision nova reported it in, which is the whole reason for this pass.
	assertObserved(t, observed,
		`type=instance id=3a9e5c07-2b81-4d6f-9a34-5c7e1b0d8f26 `+
			`project= state= size=none created=none deleted=2026-08-14T10:31:07Z UTC `+
			`changed=none transitional=false`,
		`type=instance id=b6d2f483-7e15-4a90-8c73-0d5b9a1e6c42 `+
			`project= state= size=none created=none deleted=2026-08-15T22:03:41.5Z UTC `+
			`changed=none transitional=false`)
}

func TestOpenStackBoundsHowFarBackItAsksNovaForDeletions(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_empty.json")
	cloud.serveDeleted(t, "servers_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	// A cloud whose last run completed a week ago, which is what one outage or
	// one type of correction the pipeline keeps refusing leaves behind: a failed
	// run does not move the bound.
	at := time.Date(2026, 8, 17, 9, 15, 0, 0, time.UTC)
	since := at.Add(-7 * 24 * time.Hour)
	floor := at.Add(-24 * time.Hour)

	logger, written := recordLogs()
	if _, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, at)); len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(serversPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2: the live listing and the deleted one",
			len(requests), serversPath)
	}
	// A week of a busy cloud's churn does not fit the budget one run has, and a
	// run that times out leaves the bound where it was, so every following run
	// asks for a longer window and less of it fits. The floor is what stops that
	// ratchet: the deletes it leaves out are booked by the absence pass at poll
	// time, which is what the concept accepts for every other resource type.
	//
	// The floor is measured from the instant the run is at rather than from the
	// clock of whatever machine the run happens on, so the window a stale bound is
	// clamped to is a stated instant here rather than a tolerance around the wall
	// clock.
	got := requests[1].query.Get("changes-since")
	if want := floor.Format(time.RFC3339); got != want {
		t.Errorf("the deleted listing asked for changes-since=%q, want %q", got, want)
	}

	// A completed run's row looks the same whether its delete corrections carry
	// the instants nova reported or the poll times the absence pass books, so the
	// one place a clamped window shows is the log. A host whose clock ran away
	// would otherwise ask nova for a window that has not happened yet, observe
	// nothing, complete, and move the bound past every delete it missed.
	if logged := written(); !strings.Contains(logged, floor.Format(time.RFC3339)) {
		t.Errorf("the run logged %q, want it to name the window it clamped to", logged)
	}
}

// TestOpenStackAsksNovaForTheWholeWindowWhenTheBoundIsAheadOfTheRun is the
// other side of the clamp. started_at is the instant a run was told it ran at,
// so the newest completed run of a cloud can have started after the instant this
// one is at, and the window between them is one that has not happened yet.
func TestOpenStackAsksNovaForTheWholeWindowWhenTheBoundIsAheadOfTheRun(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_empty.json")
	cloud.serveDeleted(t, "servers_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	// A cloud whose newest completed run was told an instant two weeks ahead of
	// this one, which is what one sync of a drill's virtual clock leaves behind
	// for the next sync at wall time.
	at := time.Date(2026, 8, 17, 9, 15, 0, 0, time.UTC)
	since := at.Add(14 * 24 * time.Hour)
	floor := at.Add(-24 * time.Hour)

	logger, written := recordLogs()
	if _, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, at)); len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	requests := cloud.requestsTo(serversPath)
	if len(requests) != 2 {
		t.Fatalf("the cloud answered %d requests for %s, want 2: the live listing and the deleted one",
			len(requests), serversPath)
	}
	// A window that has not happened yet is answered with an empty listing rather
	// than refused, so the instance type would count as enumerated and every
	// delete of it be booked by the absence pass at poll time, for as long as the
	// bound stays ahead. The run asks for the whole window it may instead.
	got := requests[1].query.Get("changes-since")
	if want := floor.Format(time.RFC3339); got != want {
		t.Errorf("the deleted listing asked for changes-since=%q, want %q", got, want)
	}

	// The bound is in the log because nothing else says it was there: a run that
	// walked the whole window completes like any other and moves the bound onto
	// its own instant.
	logged := written()
	if !strings.Contains(logged, since.Format(time.RFC3339)) {
		t.Errorf("the run logged %q, want it to name the bound that lies ahead of it", logged)
	}
	if !strings.Contains(logged, floor.Format(time.RFC3339)) {
		t.Errorf("the run logged %q, want it to name the window it asked for instead", logged)
	}
}

// TestOpenStackSkipsADeletedInstanceNovaDestroyedAfterTheRun holds the deleted
// listing to the window the run is answerable for. changes-since is a lower
// bound and the compute API has no upper one, so a run told an instant behind
// nova's own present is answered with deletes that happened after it, and
// booking one of those would date a correction outside the period the run was
// told it reconciles.
func TestOpenStackSkipsADeletedInstanceNovaDestroyedAfterTheRun(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_empty.json")
	cloud.serveDeleted(t, "servers_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	// An instant between the two deletions the fixture holds, and a bound inside
	// the window it may ask for. A replay, a drill re-run, and a bound the floor
	// clamped back all leave a run at an instant nova has already run past.
	at := time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)
	since := time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, at))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// The instance nova destroyed after the run is not observed at all rather
	// than observed at an instant this run cannot answer for: the absence pass
	// books it at poll time, the way it books every delete this pass leaves out.
	assertObserved(t, observed,
		`type=instance id=3a9e5c07-2b81-4d6f-9a34-5c7e1b0d8f26 `+
			`project= state= size=none created=none deleted=2026-08-14T10:31:07Z UTC `+
			`changed=none transitional=false`)

	// A clock on the nova host that runs ahead of this one by more than a sync
	// interval puts every delete of every run past the instant the run is at, so
	// this pass books nothing for as long as the skew lasts and the absence pass
	// dates all of them at poll time. A run in that state completes clean and its
	// corrections look like any other run's, so the log is the one place it shows
	// at all — as it is for the two window clamps.
	logged := written()
	if !strings.Contains(logged, at.Format(time.RFC3339)) {
		t.Errorf("the run logged %q, want it to name the instant it is at", logged)
	}
	if !strings.Contains(logged, "2026-08-15T22:03:41.5Z") {
		t.Errorf("the run logged %q, want it to name the newest delete it left out", logged)
	}
}

func TestOpenStackAsksForNoDeletesOnTheFirstRunOfACloud(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	cloud.serveDeleted(t, "servers_deleted.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// A run without a bound has no window behind it to catch up on. Asking nova
	// for every instance it ever destroyed would be a listing that grows with the
	// age of the cloud, and one this run has no use for.
	for _, seen := range cloud.requests() {
		if seen.query.Get("deleted") == "true" {
			t.Errorf("the cloud was asked for %s?%s, want no deleted listing without a bound",
				seen.path, seen.query.Encode())
		}
	}
	for _, resource := range observed {
		if resource.DeletedAt != nil {
			t.Errorf("ListResources() observed %s, want only live resources",
				rendered(t, resource))
		}
	}
	if len(observed) != 3 {
		t.Errorf("ListResources() yielded %d observations, want the 3 live instances", len(observed))
	}
}

func TestOpenStackSkipsADeletedInstanceNovaDidNotDate(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_empty.json")
	cloud.serveDeleted(t, "servers_deleted_undated.json")
	writeCloudsYAML(t, cloud.URL)

	since := time.Date(2026, 8, 1, 4, 30, 0, 0, time.UTC)
	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	// Two of the three deleted instances carry no terminated_at: one reported as
	// null, one without the member at all. Neither is something this pass can
	// date, and the absence pass books both at poll time anyway, so only the
	// instance nova did date is observed here.
	assertObserved(t, observed,
		`type=instance id=5e2c8a41-3f79-4b05-9d68-1a4b7c2e0f93 `+
			`project= state= size=none created=none deleted=2026-08-16T04:12:59Z UTC `+
			`changed=none transitional=false`)
}

func TestOpenStackHoldsBackInstancesWhenTheDeletedListingFails(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
	// No deleted page is recorded, so that half of the instance listing fails
	// while the live half answered in full.
	cloud.serveDeleted(t)
	cloud.serve(t, volumesPath, "volumes.json")
	writeCloudsYAML(t, cloud.URL)

	since := time.Date(2026, 8, 1, 4, 30, 0, 0, time.UTC)
	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		map[string]any{"os_cloud": testCloud}, &since, time.Now().UTC()))

	// The instances are incomplete even though every live one was observed. A
	// delete this run could not read must not be booked at poll time by the
	// absence pass: that date can never be corrected, while the next run walks
	// the same window again and books nova's own instant.
	assertServersHeldBack(t, errs, "500")
	if requests := cloud.requestsTo(serversPath); len(requests) != 3 {
		t.Errorf("the cloud answered %d requests for %s, want 3: two live pages and the deleted one",
			len(requests), serversPath)
	}

	// The live instances stay observed and the types after them are enumerated as
	// if nothing had happened.
	assertObserved(t, observed,
		`type=instance id=7f3a1c58-9d2b-4e17-8c6a-2b5d0e9f4a31 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
			`size={"disk_gb":30,"flavor":"m1.small","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":0.5,"vcpus":1} `+
			`created=2026-07-14T09:12:33Z UTC deleted=none `+
			`changed=2026-08-01T11:04:52Z UTC transitional=false`,
		`type=instance id=2d8b6e10-4f3c-49a5-b7d2-6c1a8e5f0937 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=shutoff `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-07-20T16:45:02Z UTC deleted=none `+
			`changed=2026-08-09T05:22:10Z UTC transitional=false`,
		`type=instance id=9c4f7a23-1e6d-4b80-95af-3d2c7b1e6048 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=rescued `+
			`size={"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1} `+
			`created=2026-07-21T08:03:44Z UTC deleted=none `+
			`changed=2026-08-12T13:57:01Z UTC transitional=false`,
		`type=volume id=5b8c2d17-6e94-4a30-b7f1-2c8d5e0a9b64 `+
			`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=in-use `+
			`size={"size_gb":100,"type":"ssd"} created=2026-06-02T08:15:00Z UTC deleted=none `+
			`changed=2026-07-14T09:13:02Z UTC transitional=false`,
		`type=volume id=c3f9a041-8b25-4d67-9e13-7a6c2b4d8e50 `+
			`project=8a1b7c6d5e4f40398271a6b5c4d3e2f1 state=error_deleting `+
			`size={"size_gb":25,"type":"hdd"} created=2026-06-11T21:03:44Z UTC deleted=none `+
			`changed=2026-08-05T02:41:18Z UTC transitional=false`)
}

// The servers servers_baremetal.json holds: one on an ordinary flavor, one on a
// flavor with the extra specs the ironic guide sets, and one on a flavor that
// asks for a custom resource class beside its vCPUs, which is a virtual machine
// with a device.
const (
	ordinaryServer  = "a1f04c6e-72b9-4d13-8e5a-0c9b3d7f2e81"
	bareMetalServer = "b2e15d7f-83ca-4e24-9f6b-1dac4e803f92"
	deviceServer    = "c3f26e80-94db-4f35-8a7c-2ebd5f914aa3"
)

// detecting is the adapter_config of a cloud that tells its bare-metal servers
// from its instances.
var detecting = map[string]any{"os_cloud": testCloud, "include_baremetal": true}

// recordedServer is how one active server of servers_baremetal.json is observed.
func recordedServer(resourceType, id, project, size, created string) string {
	return `type=` + resourceType + ` id=` + id + ` project=` + project + ` state=active size=` + size +
		` created=` + created + ` UTC deleted=none changed=` + created + ` UTC transitional=false`
}

// The recorded servers as an instance or a bare-metal server is observed, the
// size of the two flavors that are no bare-metal ones being the same either way.
var (
	ordinaryObserved = recordedServer("instance", ordinaryServer, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
		`{"disk_gb":5,"flavor":"m1.tiny","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":1,"vcpus":1}`,
		"2026-06-02T08:00:00Z")
	bareMetalObserved = recordedServer("baremetal_server", bareMetalServer, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
		`{"disk_gb":960,"flavor":"bm1.gpu","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":512,`+
			`"type":"bm1.gpu","vcpus":64}`, "2026-06-03T09:30:00Z")
	deviceObserved = recordedServer("instance", deviceServer, "8a1b7c6d5e4f40398271a6b5c4d3e2f1",
		`{"disk_gb":40,"flavor":"g1.small","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":16,"vcpus":4}`,
		"2026-06-04T10:15:00Z")
)

func TestOpenStackObservesBareMetalServersOnlyOnRequest(t *testing.T) {
	tests := []struct {
		name         string
		cfg          map[string]any
		microversion string
		want         []string
	}{
		{
			name: "the setting is absent", cfg: map[string]any{"os_cloud": testCloud}, microversion: "2.47",
			want: []string{
				ordinaryObserved,
				recordedServer("instance", bareMetalServer, "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
					`{"disk_gb":960,"flavor":"bm1.gpu","image_id":"0b1c2d3e4f50461783940516273849ab",`+
						`"ram_gb":512,"vcpus":64}`, "2026-06-03T09:30:00Z"),
				deviceObserved,
			},
		},
		{
			name: "the setting is true", cfg: detecting, microversion: "2.61",
			want: []string{ordinaryObserved, bareMetalObserved, deviceObserved},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveComputeMicroversions(t, "2.1", "2.100")
			cloud.serve(t, serversPath, "servers_baremetal.json")
			writeCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				tt.cfg, nil, time.Now().UTC()))
			if len(errs) != 0 {
				t.Fatalf("ListResources() errors = %v, want none", errs)
			}

			requests := cloud.requestsTo(serversPath)
			if len(requests) != 1 {
				t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), serversPath)
			}
			if requests[0].computeMicroversion != tt.microversion {
				t.Errorf("the listing was asked for at microversion %q, want %q",
					requests[0].computeMicroversion, tt.microversion)
			}
			assertObserved(t, observed, tt.want...)
		})
	}
}

func TestOpenStackObservesNoServerOfACloudWithoutOne(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	cloud.serve(t, serversPath, "servers_empty.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		detecting, nil, time.Now().UTC()))
	if len(observed) != 0 || len(errs) != 0 {
		t.Errorf("ListResources() yielded %v and the errors %v, want neither", observed, errs)
	}
}

// TestOpenStackListsNoServerItCannotTellApart holds the detection to having no
// fallback. A run that observed every server as an instance would move every
// bare-metal server to that type and back again on the next one.
func TestOpenStackListsNoServerItCannotTellApart(t *testing.T) {
	const reason = "negotiating the compute microversion 2.61 that reports flavor extra specs: "

	for name, publish := range map[string]func(*cloud){
		"nova's range ends below 2.61":   func(c *cloud) { c.serveComputeMicroversions(t, "2.1", "2.60") },
		"nova publishes no range at all": func(*cloud) {},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			publish(cloud)
			cloud.serve(t, serversPath, "servers_baremetal.json")
			cloud.serveDeleted(t, "servers_baremetal_deleted.json")
			cloud.serve(t, volumesPath, "volumes.json")
			writeCloudsYAML(t, cloud.URL)

			since := time.Now().Add(-time.Hour)
			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				detecting, &since, time.Now().UTC()))

			assertServersHeldBack(t, errs, reason)
			if requests := cloud.requestsTo(serversPath); len(requests) != 0 {
				t.Errorf("the cloud answered %d requests for %s, want none", len(requests), serversPath)
			}
			// The types after the servers are enumerated as if nothing had happened.
			if volumes := ofType(observed, "volume"); len(volumes) != 2 || len(observed) != 2 {
				t.Errorf("ListResources() observed %v, want the 2 volumes alone", observed)
			}
		})
	}
}

func TestOpenStackHoldsBackServersNovaNamesNoExtraSpecsFor(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	cloud.serve(t, serversPath, "servers_baremetal_no_extra_specs.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		detecting, nil, time.Now().UTC()))

	// Two servers carry a flavor without the member, and the first one is the
	// reason both types stay incomplete. Neither is observed, and the walk goes on
	// to the servers after them.
	assertServersHeldBack(t, errs, "nova reports the server d4a37f91-a5ec-4046-9b8d-3fce60a25bb4 without "+
		"flavor extra specs, so it cannot be told from a bare-metal server")
	assertObserved(t, observed, ordinaryObserved, bareMetalObserved)
}

func TestOpenStackHoldsBackBothServerTypesWhenNovaFails(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	// No server page is recorded, so the listing is answered with a 500.
	cloud.serve(t, serversPath)
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		detecting, nil, time.Now().UTC()))

	assertServersHeldBack(t, errs, "500")
	for _, err := range errs {
		if !gophercloud.ResponseCodeIs(err, http.StatusInternalServerError) {
			t.Errorf("ListResources() error = %v, want it to unwrap to nova's 500", err)
		}
	}
	if len(observed) != 0 {
		t.Errorf("ListResources() observed %v, want nothing", observed)
	}
}

func TestOpenStackReportsADeletedServerUnderBothTypes(t *testing.T) {
	gone := func(resourceType string) string {
		return `type=` + resourceType + ` id=f6c591b3-c70e-4268-9daf-51e082c47dd6 project= state= size=none ` +
			`created=none deleted=2026-08-14T10:31:07Z UTC changed=none transitional=false`
	}
	tests := []struct {
		name string
		cfg  map[string]any
		want []string
	}{
		// The flavor of a server that is gone is not read. The projection knows
		// which of the two it was, and the diff books nothing for the other.
		{name: "the setting is true", cfg: detecting, want: []string{gone("baremetal_server"), gone("instance")}},
		{
			name: "the setting is absent", cfg: map[string]any{"os_cloud": testCloud},
			want: []string{gone("instance")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveComputeMicroversions(t, "2.1", "2.100")
			cloud.serve(t, serversPath, "servers_empty.json")
			cloud.serveDeleted(t, "servers_baremetal_deleted.json")
			writeCloudsYAML(t, cloud.URL)

			since := time.Now().Add(-time.Hour)
			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				tt.cfg, &since, time.Now().UTC()))
			if len(errs) != 0 {
				t.Fatalf("ListResources() errors = %v, want none", errs)
			}
			assertObserved(t, observed, tt.want...)
		})
	}
}

// assertRunEnded holds a cancelled run's errors to the one error it may yield.
// A cancelled run says nothing about the type it was reading and nothing about
// the types after it: an EnumerationError would claim the rest of the cloud was
// enumerated, and the missed-delete pass would then run over what nobody looked
// at.
func assertRunEnded(t *testing.T, errs []error) {
	t.Helper()

	if len(errs) != 1 {
		t.Fatalf("ListResources() yielded %d errors, want 1", len(errs))
	}
	var enumErr *reconciliation.EnumerationError
	if errors.As(errs[0], &enumErr) {
		t.Errorf("ListResources() error = %q, want a plain error that ends the run", errs[0])
	}
	if !errors.Is(errs[0], context.Canceled) {
		t.Errorf("ListResources() error = %q, want it to carry the cancellation", errs[0])
	}
}

func TestOpenStackEndsTheStreamWhenTheRunIsCancelled(t *testing.T) {
	t.Run("the cancellation reaches a listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cloud := newCloud(t)
		cloud.serve(t, serversPath, "servers_page1.json", "servers_page2.json")
		cloud.serve(t, volumesPath, "volumes.json")
		// The second page is the one the run is cancelled in. It is reachable only
		// through the first page's link, so its marker is what tells the two apart.
		cloud.cancelDuring(cancel, func(seen request) bool {
			return seen.path == serversPath && seen.query.Get("marker") != ""
		})
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx,
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

		assertRunEnded(t, errs)

		// What the first page reported stays reported, and no service after nova
		// is asked anything at all.
		assertObserved(t, observed,
			`type=instance id=7f3a1c58-9d2b-4e17-8c6a-2b5d0e9f4a31 `+
				`project=4c9d2f6b81e34a7f9b3c5d8e0a1f2b34 state=active `+
				`size={"disk_gb":30,"flavor":"m1.small","image_id":"0b1c2d3e4f50461783940516273849ab","ram_gb":0.5,"vcpus":1} `+
				`created=2026-07-14T09:12:33Z UTC deleted=none `+
				`changed=2026-08-01T11:04:52Z UTC transitional=false`)
		if requests := cloud.requestsTo(volumesPath); len(requests) != 0 {
			t.Errorf("the cloud answered %d requests for %s, want none after the run ended",
				len(requests), volumesPath)
		}
	})

	t.Run("the cancellation reaches the snapshot listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cloud := newCloud(t)
		cloud.serve(t, snapshotsPath, "snapshots.json")
		cloud.serve(t, backupsPath, "backups.json")
		cloud.serve(t, loadBalancersPath, "loadbalancers.json")
		cloud.cancelDuring(cancel, func(seen request) bool { return seen.path == snapshotsPath })
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx,
			map[string]any{"os_cloud": testCloud, "include_octavia": true}, nil, time.Now().UTC()))

		assertRunEnded(t, errs)
		if want := "the run ended while enumerating volume_snapshot: context canceled"; errs[0].Error() != want {
			t.Errorf("ListResources() error = %q, want %q", errs[0], want)
		}
		for _, resource := range observed {
			if resource.ResourceType == "volume_snapshot" || resource.ResourceType == "volume_backup" {
				t.Errorf("ListResources() observed %s %s, want no copy of a run that ended",
					resource.ResourceType, resource.ResourceID)
			}
		}
		// No type after the snapshots is attempted.
		for _, path := range []string{backupsPath, loadBalancersPath} {
			if requests := cloud.requestsTo(path); len(requests) != 0 {
				t.Errorf("the cloud answered %d requests for %s, want none after the run ended",
					len(requests), path)
			}
		}
	})

	t.Run("the cancellation reaches a flavor", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cloud := newCloud(t)
		cloud.serve(t, serversPath, "servers_flavor_ids.json")
		cloud.serve(t, flavorsPath, "flavors.json")
		cloud.serve(t, volumesPath, "volumes.json")
		// A flavor fetch is the one request a listing makes in the middle of a
		// page it has already read. A failed one costs the instance its size, but
		// a cancelled one ends the run like any other.
		cloud.cancelDuring(cancel, func(seen request) bool { return seen.path == flavorsPath })
		writeCloudsYAML(t, cloud.URL)

		observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx,
			map[string]any{"os_cloud": testCloud}, nil, time.Now().UTC()))

		assertRunEnded(t, errs)

		// The instance whose flavor was being read is not observed without one,
		// and the page it came from is not walked to its end either.
		assertObserved(t, observed)
		if requests := cloud.requestsTo(volumesPath); len(requests) != 0 {
			t.Errorf("the cloud answered %d requests for %s, want none after the run ended",
				len(requests), volumesPath)
		}
	})
}

// sizeNamer is the adapter as the framework sees it once it asserted the
// optional part, which is the only way a sync reaches SizeNames.
func sizeNamer(t *testing.T) reconciliation.SizeNamer {
	t.Helper()

	namer, ok := adapters.NewOpenStack(discardLogs).(reconciliation.SizeNamer)
	if !ok {
		t.Fatal("the OpenStack adapter names no size values, want it to name the volume types")
	}
	return namer
}

// volumeType is the key a volume type's id is named under.
func volumeType(id string) reconciliation.SizeValue {
	return reconciliation.SizeValue{ResourceType: "volume", Member: "type", Value: id}
}

func TestOpenStackNamesEveryVolumeTypeOfTheCloud(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumeTypesPath, "volume_types.json")
	writeCloudsYAML(t, cloud.URL)

	names, err := sizeNamer(t).SizeNames(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("SizeNames() error = %v, want nil", err)
	}

	// The private type is named as well: a volume of it carries its id in every
	// notification all the same.
	want := map[reconciliation.SizeValue]string{
		volumeType("d3a1c5e7-2b4f-4a69-8e0d-1f3b5c7d9e21"): "ssd",
		volumeType("e4b2d6f8-3c5a-4b7e-9f1a-2c4d6e8f0a32"): "hdd",
	}
	if !maps.Equal(names, want) {
		t.Errorf("SizeNames() = %v, want %v", names, want)
	}
}

func TestOpenStackAsksCinderForThePrivateTypesWithoutAProbe(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumeTypesPath, "volume_types.json")
	writeCloudsYAML(t, cloud.URL)

	if _, err := sizeNamer(t).SizeNames(t.Context(), map[string]any{"os_cloud": testCloud}); err != nil {
		t.Fatalf("SizeNames() error = %v, want nil", err)
	}

	// Cinder lists the public types alone unless it is asked for both, and
	// is_public=None is how it is asked.
	requests := cloud.requestsTo(volumeTypesPath)
	if len(requests) != 1 {
		t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), volumeTypesPath)
	}
	if got := requests[0].query.Get("is_public"); got != "None" {
		t.Errorf("the listing asked for is_public=%q, want %q", got, "None")
	}
	// The run that calls this has proven its scope already.
	if probes := cloud.scopeProbes(); len(probes) != 0 {
		t.Errorf("the cloud answered %d scope probes, want none", len(probes))
	}
}

func TestOpenStackNamesTheVolumeTypesOfEveryPage(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumeTypesPath, "volume_types_page1.json", "volume_types_page2.json")
	writeCloudsYAML(t, cloud.URL)

	names, err := sizeNamer(t).SizeNames(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("SizeNames() error = %v, want nil", err)
	}

	want := map[reconciliation.SizeValue]string{
		volumeType("f5c3e7a9-4d6b-4c8f-a02b-3d5e7f9a1b43"): "standard",
		volumeType("a6d4f8b0-5e7c-4d9a-b13c-4e6f8a0b2c54"): "archive",
	}
	if !maps.Equal(names, want) {
		t.Errorf("SizeNames() = %v, want %v", names, want)
	}
	if requests := cloud.requestsTo(volumeTypesPath); len(requests) != 2 {
		t.Errorf("the cloud answered %d requests for %s, want the 2 pages", len(requests), volumeTypesPath)
	}
}

func TestOpenStackNamesNothingOfACloudWithoutVolumeTypes(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, volumeTypesPath, "volume_types_empty.json")
	writeCloudsYAML(t, cloud.URL)

	// An empty listing is an answer: the sync deletes the names it stored.
	names, err := sizeNamer(t).SizeNames(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("SizeNames() error = %v, want nil", err)
	}
	if names == nil || len(names) != 0 {
		t.Errorf("SizeNames() = %#v, want an empty map", names)
	}
}

func TestOpenStackReportsWhyItNamedNoVolumeType(t *testing.T) {
	tests := []struct {
		name  string
		cloud func(t *testing.T) string
		cfg   map[string]any
		want  string
	}{
		{
			name: "cinder refuses the listing",
			cloud: func(t *testing.T) string {
				// A credential whose access rules predate the type listing is
				// answered 401 there and nowhere else.
				cloud := newCloud(t)
				cloud.mux.HandleFunc("GET "+volumeTypesPath, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				})
				return cloud.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: "listing the volume types: ",
		},
		{
			name:  "the catalog publishes no block storage endpoint",
			cloud: func(t *testing.T) string { return newCloud(t, "block-storage").URL },
			cfg:   map[string]any{"os_cloud": testCloud},
			want:  "building the block storage client: ",
		},
		{
			name: "keystone refuses the credentials",
			cloud: func(t *testing.T) string {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				}))
				t.Cleanup(server.Close)
				return server.URL
			},
			cfg:  map[string]any{"os_cloud": testCloud},
			want: fmt.Sprintf("authenticating against the cloud %q: ", testCloud),
		},
		{
			name:  "clouds.yaml holds no such entry",
			cloud: func(t *testing.T) string { return newCloud(t).URL },
			cfg:   map[string]any{"os_cloud": "os-prod-eu1"},
			want:  `reading the clouds.yaml entry "os-prod-eu1": `,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeCloudsYAML(t, tt.cloud(t))

			names, err := sizeNamer(t).SizeNames(t.Context(), tt.cfg)

			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("SizeNames() error = %v, want it prefixed %q", err, tt.want)
			}
			if names != nil {
				t.Errorf("SizeNames() = %v, want no names beside the error", names)
			}
		})
	}
}

// typeRules lists the type rules of the running cloud through the production
// adapter.
func typeRules(t *testing.T, cfg map[string]any) ([]reconciliation.TypeRule, error) {
	t.Helper()

	retyper, ok := adapters.NewOpenStack(discardLogs).(reconciliation.Retyper)
	if !ok {
		t.Fatal("the adapter does not implement reconciliation.Retyper")
	}
	return retyper.TypeRules(t.Context(), cfg)
}

func TestOpenStackListsARulePerBareMetalFlavor(t *testing.T) {
	rule := func(flavor string) reconciliation.TypeRule {
		return reconciliation.TypeRule{
			ResourceType: "instance", Member: "flavor", Value: flavor, Becomes: "baremetal_server",
		}
	}
	tests := []struct {
		name, fixture string
		want          []reconciliation.TypeRule
	}{
		{
			name: "a cloud with bare-metal flavors", fixture: "flavors_baremetal.json",
			want: []reconciliation.TypeRule{rule("bm1.gpu"), rule("bm1.big")},
		},
		{name: "a cloud without a flavor", fixture: "flavors_empty.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveComputeMicroversions(t, "2.1", "2.100")
			cloud.serve(t, flavorsPath, tt.fixture)
			writeCloudsYAML(t, cloud.URL)

			got, err := typeRules(t, detecting)
			if err != nil {
				t.Fatalf("TypeRules() error = %v, want nil", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("TypeRules() = %+v, want %+v", got, tt.want)
			}

			requests := cloud.requestsTo(flavorsPath)
			if len(requests) != 1 {
				t.Fatalf("the cloud answered %d requests for %s, want 1", len(requests), flavorsPath)
			}
			// Nova lists the public flavors alone unless it is asked for all of them,
			// and a bare-metal flavor is one an operator sells to single projects.
			if got := requests[0].query.Get("is_public"); got != "None" {
				t.Errorf("the listing asked for is_public=%q, want %q", got, "None")
			}
			if got := requests[0].computeMicroversion; got != "2.61" {
				t.Errorf("the listing was asked for at microversion %q, want %q", got, "2.61")
			}
		})
	}
}

func TestOpenStackListsTheRulesOfEveryFlavorPage(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	cloud.serve(t, flavorsPath, "flavors_baremetal_page1.json", "flavors_baremetal_page2.json")
	writeCloudsYAML(t, cloud.URL)

	got, err := typeRules(t, detecting)
	if err != nil {
		t.Fatalf("TypeRules() error = %v, want nil", err)
	}
	var flavors []string
	for _, rule := range got {
		flavors = append(flavors, rule.Value)
	}
	if want := []string{"bm1.gpu", "bm1.big"}; !slices.Equal(flavors, want) {
		t.Errorf("TypeRules() names the flavors %v, want %v", flavors, want)
	}
	if requests := cloud.requestsTo(flavorsPath); len(requests) != 2 {
		t.Errorf("the cloud answered %d requests for %s, want the 2 pages", len(requests), flavorsPath)
	}
}

// TestOpenStackObservesTheRuleABareMetalServerCarries holds the server listing to
// naming the rule of a server's flavor by itself. The cloud publishes no flavor
// here, which is what a flavor the operator deleted looks like while servers
// still run on it.
func TestOpenStackObservesTheRuleABareMetalServerCarries(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveComputeMicroversions(t, "2.1", "2.100")
	cloud.serve(t, serversPath, "servers_baremetal.json")
	writeCloudsYAML(t, cloud.URL)

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
		detecting, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	carried := map[string]reconciliation.TypeRule{}
	for _, resource := range observed {
		if resource.TypeRule != nil {
			carried[resource.ResourceID] = *resource.TypeRule
		}
	}
	want := map[string]reconciliation.TypeRule{bareMetalServer: {
		ResourceType: "instance", Member: "flavor", Value: "bm1.gpu", Becomes: "baremetal_server",
	}}
	if !maps.Equal(carried, want) {
		t.Errorf("the servers carry the rules %+v, want %+v", carried, want)
	}
}

func TestOpenStackListsNoRuleUnderAConfigItCannotRead(t *testing.T) {
	rules, err := typeRules(t, map[string]any{"include_baremetal": true})
	if err == nil || err.Error() != "os_cloud must be set" {
		t.Fatalf("TypeRules() error = %v, want %q", err, "os_cloud must be set")
	}
	if rules != nil {
		t.Errorf("TypeRules() = %v beside its error, want no rule", rules)
	}
}

func TestOpenStackListsNoRuleOfACloudItCannotAsk(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(refusing.Close)

	for _, tt := range []struct {
		name, url, want string
	}{
		{
			name: "keystone refuses the credentials", url: refusing.URL,
			want: fmt.Sprintf("authenticating against the cloud %q: ", testCloud),
		},
		{
			name: "the catalog publishes no compute endpoint", url: newCloud(t, "compute").URL,
			want: "building the compute client: ",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeCloudsYAML(t, tt.url)

			rules, err := typeRules(t, detecting)

			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("TypeRules() error = %v, want it prefixed %q", err, tt.want)
			}
			if rules != nil {
				t.Errorf("TypeRules() = %v beside its error, want no rule", rules)
			}
		})
	}
}

func TestOpenStackListsNoRuleWithoutTheSetting(t *testing.T) {
	// The cloud is one nobody can reach, so a nil error says that nothing asked.
	got, err := typeRules(t, map[string]any{"os_cloud": testCloud})
	if err != nil || got != nil {
		t.Errorf("TypeRules() = %v, %v, want no rule and no error", got, err)
	}
}

func TestOpenStackReportsWhyItListedNoRule(t *testing.T) {
	tests := []struct {
		name     string
		maximum  string
		fixtures []string
		want     string
		code     int
	}{
		{
			name: "nova fails the flavor listing", maximum: "2.100",
			want: "listing the flavors: ", code: http.StatusInternalServerError,
		},
		{
			// An empty answer would delete the stored rules, so a credential nova
			// hides the extra specs from has to be told from a cloud without a
			// bare-metal flavor.
			name: "nova names no extra specs", maximum: "2.100", fixtures: []string{"flavors.json"},
			want: "listing the flavors: nova reports the flavor m1.medium without extra specs",
		},
		{
			name: "nova speaks no 2.61", maximum: "2.60", fixtures: []string{"flavors_baremetal.json"},
			want: "negotiating the compute microversion 2.61: ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveComputeMicroversions(t, "2.1", tt.maximum)
			cloud.serve(t, flavorsPath, tt.fixtures...)
			writeCloudsYAML(t, cloud.URL)

			got, err := typeRules(t, detecting)
			if err == nil {
				t.Fatalf("TypeRules() = %v, want an error", got)
			}
			if got != nil {
				t.Errorf("TypeRules() = %v beside its error, want no rule", got)
			}
			if !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("TypeRules() error = %q, want it prefixed %q", err, tt.want)
			}
			if tt.code != 0 && !gophercloud.ResponseCodeIs(err, tt.code) {
				t.Errorf("TypeRules() error = %v, want it to unwrap to the response code %d", err, tt.code)
			}
		})
	}
}

func TestOpenStackNamesNothingUnderAConfigItCannotRead(t *testing.T) {
	cloud := newCloud(t)
	writeCloudsYAML(t, cloud.URL)

	_, err := sizeNamer(t).SizeNames(t.Context(), map[string]any{})

	if err == nil || err.Error() != "os_cloud must be set" {
		t.Fatalf("SizeNames() error = %v, want %q", err, "os_cloud must be set")
	}
	if requests := cloud.requests(); len(requests) != 0 {
		t.Errorf("the cloud answered %d requests, want none for a config the adapter cannot read",
			len(requests))
	}
}

// The projects the recorded keystone answers hold.
const (
	projectAlpha  = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	projectBeta   = "1a2b3c4d5e6f708192a3b4c5d6e7f809"
	domainProject = "d0a1b2c3d4e5f60718293a4b5c6d7e8f"
)

func TestOpenStackListsTheProjectsOfTheCloud(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, projectsPath, "projects.json")
	writeCloudsYAML(t, cloud.URL)

	listed, err := projectLister(t).ListProjects(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("ListProjects() error = %v, want nil", err)
	}

	// A project at the top of its domain reads with a null parent, which is
	// stored as null rather than as the empty string.
	want := []reconciliation.ObservedProject{
		{
			ExternalID: projectAlpha, Name: "customer-alpha",
			Facts: map[string]any{"domain_id": "default", "parent_id": "default"},
		},
		{
			ExternalID: projectBeta, Name: "customer-beta",
			Facts: map[string]any{"domain_id": "default", "parent_id": nil},
		},
	}
	if !reflect.DeepEqual(listed, want) {
		t.Errorf("ListProjects() = %#v, want %#v", listed, want)
	}
	// Keystone refuses a token that may not read every project, so nothing
	// probes the scope first.
	if probes := cloud.scopeProbes(); len(probes) != 0 {
		t.Errorf("the cloud answered %d scope probes, want none", len(probes))
	}
}

func TestOpenStackListsTheProjectsOfEveryPage(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, projectsPath, "projects_page1.json", "projects_page2.json")
	writeCloudsYAML(t, cloud.URL)

	listed, err := projectLister(t).ListProjects(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("ListProjects() error = %v, want nil", err)
	}

	want := []reconciliation.ObservedProject{
		{
			ExternalID: projectAlpha, Name: "customer-alpha",
			Facts: map[string]any{"domain_id": "default", "parent_id": "default"},
		},
		{
			ExternalID: projectBeta, Name: "customer-beta",
			Facts: map[string]any{"domain_id": domainProject, "parent_id": projectAlpha},
		},
	}
	if !reflect.DeepEqual(listed, want) {
		t.Errorf("ListProjects() = %#v, want %#v", listed, want)
	}
	if requests := cloud.requestsTo(projectsPath); len(requests) != 2 {
		t.Errorf("the cloud answered %d requests for %s, want the 2 pages", len(requests), projectsPath)
	}
}

func TestOpenStackRefusesATruncatedProjectListing(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, projectsPath, "projects_truncated.json")
	writeCloudsYAML(t, cloud.URL)

	listed, err := projectLister(t).ListProjects(t.Context(), map[string]any{"os_cloud": testCloud})

	// A listing keystone cut at its list_limit reads as if the rest of the cloud
	// did not exist, so it is refused whole rather than registered in part.
	const want = "keystone truncated the project listing; raise or unset list_limit under [resource] in keystone.conf"
	if err == nil || err.Error() != want {
		t.Fatalf("ListProjects() error = %v, want %q", err, want)
	}
	if listed != nil {
		t.Errorf("ListProjects() = %v, want no project beside the error", listed)
	}
}

func TestOpenStackReportsWhyItListedNoProject(t *testing.T) {
	tests := []struct {
		name  string
		cloud func(t *testing.T) string
		want  string
	}{
		{
			name: "keystone refuses the listing",
			cloud: func(t *testing.T) string {
				// A token whose roles keystone's policy grants no listing of every
				// project is answered 403, never with a narrower listing.
				cloud := newCloud(t)
				cloud.mux.HandleFunc("GET "+projectsPath, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"error": {"code": 403, "title": "Forbidden", `+
						`"message": "You are not authorized to perform the requested action: identity:list_projects."}}`)
				})
				return cloud.URL
			},
			want: "listing the projects: ",
		},
		{
			name:  "the catalog publishes no identity endpoint",
			cloud: func(t *testing.T) string { return newCloud(t, "identity").URL },
			want:  "building the identity client: ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeCloudsYAML(t, tt.cloud(t))

			listed, err := projectLister(t).ListProjects(t.Context(), map[string]any{"os_cloud": testCloud})

			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("ListProjects() error = %v, want it prefixed %q", err, tt.want)
			}
			if listed != nil {
				t.Errorf("ListProjects() = %v, want no project beside the error", listed)
			}
		})
	}
}

func TestOpenStackReadsOneProject(t *testing.T) {
	cloud := newCloud(t)
	cloud.serve(t, projectsPath+"/"+projectAlpha, "project.json")
	cloud.serve(t, projectsPath+"/"+domainProject, "project_domain.json")
	// Registered without a page, so keystone answers it with a 500.
	cloud.serve(t, projectsPath+"/"+projectBeta)
	cloud.mux.HandleFunc("GET "+projectsPath+"/p-gone", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error": {"code": 404, "title": "Not Found", `+
			`"message": "Could not find project: p-gone."}}`)
	})
	writeCloudsYAML(t, cloud.URL)
	lister := projectLister(t)
	cfg := map[string]any{"os_cloud": testCloud}

	t.Run("reads a project keystone holds", func(t *testing.T) {
		project, err := lister.Project(t.Context(), cfg, projectAlpha)
		if err != nil {
			t.Fatalf("Project() error = %v, want nil", err)
		}
		want := reconciliation.ObservedProject{
			ExternalID: projectAlpha, Name: "customer-alpha",
			Facts: map[string]any{"domain_id": "default", "parent_id": "default"},
		}
		if !reflect.DeepEqual(project, want) {
			t.Errorf("Project() = %#v, want %#v", project, want)
		}
	})

	t.Run("holds an id keystone does not know and a domain to be no project", func(t *testing.T) {
		for _, id := range []string{"p-gone", domainProject} {
			if _, err := lister.Project(t.Context(), cfg, id); !errors.Is(err, reconciliation.ErrProjectNotFound) {
				t.Errorf("Project(%s) error = %v, want %v", id, err, reconciliation.ErrProjectNotFound)
			}
		}
	})

	t.Run("reports a failed read as a failure", func(t *testing.T) {
		_, err := lister.Project(t.Context(), cfg, projectBeta)

		want := "reading the project " + projectBeta + ": "
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("Project() error = %v, want it prefixed %q", err, want)
		}
		if errors.Is(err, reconciliation.ErrProjectNotFound) {
			t.Errorf("Project() error = %v, want it not to read as a missing project", err)
		}
	})
}

// projectLister is the adapter as the framework sees it once it asserted the
// optional part, which is the only way a sync and a refresh reach it.
func projectLister(t *testing.T) reconciliation.ProjectLister {
	t.Helper()

	lister, ok := adapters.NewOpenStack(discardLogs).(reconciliation.ProjectLister)
	if !ok {
		t.Fatal("the OpenStack adapter lists no projects, want it to list keystone's")
	}
	if got := lister.ProjectFactsMember(); got != "keystone" {
		t.Fatalf("ProjectFactsMember() = %q, want %q", got, "keystone")
	}
	return lister
}
