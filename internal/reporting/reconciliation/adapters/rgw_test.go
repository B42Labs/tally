package adapters_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
)

// The key pair of the rgw_admin that writeGatewayCloudsYAML writes. No error and
// no log line may carry either.
const (
	testAccessKey = "TALLYACCESSKEY"
	testSecretKey = "reconcile/secret+key"
)

// withRGW is the adapter_config of a cloud whose buckets are enumerated.
var withRGW = map[string]any{"os_cloud": testCloud, "include_rgw": true}

// reply is one answer of a gateway.
type reply struct {
	// status is 200 where it is 0.
	status   int
	location string
	body     string
	// hangs leaves the request unanswered until the client drops it.
	hangs bool
}

// gateway is the admin API of a Ceph Object Gateway. It looks an answer up by
// the bucket a request names, because the requests for the single buckets arrive
// in no order.
type gateway struct {
	mu      sync.Mutex
	names   reply
	buckets map[string]reply
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	answer := g.names
	if query := r.URL.Query(); query.Has("bucket") {
		var held bool
		if answer, held = g.buckets[query.Get("bucket")]; !held {
			answer = refusal(http.StatusNotFound, "NoSuchBucket")
		}
	}
	g.mu.Unlock()

	if answer.hangs {
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if answer.location != "" {
		w.Header().Set("Location", answer.location)
	}
	if answer.status != 0 {
		w.WriteHeader(answer.status)
	}
	_, _ = io.WriteString(w, answer.body)
}

// hold replaces what the gateway holds. It lists the names in reverse, because a
// gateway lists them in no order a client could rely on.
func (g *gateway) hold(buckets map[string]reply) {
	names := slices.Sorted(maps.Keys(buckets))
	slices.Reverse(names)
	g.list(names...)

	g.mu.Lock()
	defer g.mu.Unlock()
	g.buckets = buckets
}

// list makes the gateway name these buckets and no other, whatever it holds.
func (g *gateway) list(names ...string) {
	body, _ := json.Marshal(append([]string{}, names...))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.names = reply{body: string(body)}
}

// serveGateway puts a gateway that holds buckets on the cloud, at the endpoint
// writeGatewayCloudsYAML names.
func (c *cloud) serveGateway(buckets map[string]reply) *gateway {
	g := &gateway{}
	g.hold(buckets)
	c.mux.Handle(gatewayPath, g)
	return g
}

// stats is the document of one bucket of owner. usage is its member of that
// name, and empty for a bucket the gateway knows no size of.
func stats(owner, usage string) reply {
	if usage != "" {
		usage = `"num_shards":11,"ver":"0#1","usage":` + usage + `,`
	}
	return reply{body: fmt.Sprintf(`{"bucket":"a-name","tenant":"a-tenant","index_type":"Normal","owner":%q,%s`+
		`"creation_time":"2026-03-12T08:40:27.000000Z","bucket_quota":{"enabled":false,"max_size":-1}}`,
		owner, usage)}
}

// stored is the document of a bucket of owner that holds size bytes.
func stored(owner string, size int64) reply {
	return stats(owner, fmt.Sprintf(
		`{"rgw.main":{"size":%d,"size_actual":%d,"size_utilized":%d,"num_objects":3}}`, size, size+4096, size/2))
}

// refusal is the error document the gateway answers a request with.
func refusal(status int, code string) reply {
	return reply{status: status, body: fmt.Sprintf(
		`{"Code":%q,"Message":"","RequestId":"tx000001","HostId":"rgw-default"}`, code)}
}

// rgwAdmin is the lines of a clouds.yaml entry that name a gateway.
func rgwAdmin(endpoint, accessKey, secretKey string) string {
	return fmt.Sprintf("    rgw_admin:\n      endpoint: %s\n      access_key: %s\n      secret_key: %s\n",
		endpoint, accessKey, secretKey)
}

// writeGatewayCloudsYAML points the process at a clouds.yaml whose entry also
// names the gateway serverURL serves. The endpoint ends in a slash, the way an
// operator may write it.
func writeGatewayCloudsYAML(t *testing.T, serverURL string) {
	t.Helper()

	writeCloudsYAML(t, serverURL, rgwAdmin(serverURL+"/rgw/admin/", testAccessKey, testSecretKey))
}

// listBuckets drains one stream of withRGW and keeps the buckets of it.
func listBuckets(t *testing.T, ctx context.Context) ([]reconciliation.ObservedResource, []error) {
	t.Helper()

	observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(ctx, withRGW, nil, time.Now().UTC()))
	return ofType(observed, "bucket"), errs
}

// onlyBucketFailed holds errs to the one error that leaves the type bucket
// incomplete and every other type complete, and hands it back.
func onlyBucketFailed(t *testing.T, errs []error) error {
	t.Helper()

	if len(errs) != 1 || len(enumerationErrorsOf(errs, "bucket")) != 1 {
		t.Fatalf("ListResources() errors = %v, want one EnumerationError for bucket", errs)
	}
	return errs[0]
}

// assertKeepsTheKeys fails the test where text carries a key of the pair or a
// header that was computed from it.
func assertKeepsTheKeys(t *testing.T, text string) {
	t.Helper()

	for _, secret := range []string{testAccessKey, testSecretKey, "Signature", "AWS4"} {
		if strings.Contains(text, secret) {
			t.Errorf("%q carries %q", text, secret)
		}
	}
}

func TestOpenStackListsBucketsOnlyOnRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  map[string]any
		want int
	}{
		"absent": {cfg: map[string]any{"os_cloud": testCloud}},
		"false":  {cfg: map[string]any{"os_cloud": testCloud, "include_rgw": false}},
		"true":   {cfg: withRGW, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveGateway(map[string]reply{"t/assets": stored(projectAlpha, 1<<30)})
			writeGatewayCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				tc.cfg, nil, time.Now().UTC()))
			if len(errs) != 0 {
				t.Fatalf("ListResources() errors = %v, want none", errs)
			}
			if got := len(ofType(observed, "bucket")); got != tc.want {
				t.Errorf("ListResources() observed %d buckets, want %d", got, tc.want)
			}
			// One request for the names and one for the bucket.
			if got := len(cloud.requestsTo(gatewayPath)); got != 2*tc.want {
				t.Errorf("the gateway answered %d requests, want %d", got, 2*tc.want)
			}
		})
	}
}

// TestOpenStackObservesEveryBucket holds the listing to every field of an
// observation, over the two forms the gateway writes an owner in.
func TestOpenStackObservesEveryBucket(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(map[string]reply{
		projectAlpha + "/exports": stats(projectAlpha+"$"+projectAlpha, `{}`),
		projectAlpha + "/assets":  stored(projectAlpha+"$"+projectAlpha, 1<<30+1<<28),
		"backups":                 stored("backup-user", 3<<30),
	})
	writeGatewayCloudsYAML(t, cloud.URL)

	buckets, errs := listBuckets(t, t.Context())
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}

	const rest = " created=none deleted=none changed=none transitional=false"
	assertObserved(t, buckets,
		"type=bucket id="+projectAlpha+"/assets project="+projectAlpha+` state=active size={"size_gb":1.25}`+rest,
		"type=bucket id="+projectAlpha+"/exports project="+projectAlpha+` state=active size={"size_gb":0}`+rest,
		`type=bucket id=backups project=backup-user state=active size={"size_gb":3}`+rest)
	for _, bucket := range buckets {
		if !slices.Equal(bucket.Unannounced, []string{"size_gb"}) || !bucket.DailySize || bucket.Application != nil {
			t.Errorf("%s is observed as %+v, want a daily size no notification announces and no application",
				bucket.ResourceID, bucket)
		}
	}
}

// TestOpenStackObservesABucketOnce covers a listing that names a bucket twice.
func TestOpenStackObservesABucketOnce(t *testing.T) {
	cloud := newCloud(t)
	gateway := cloud.serveGateway(map[string]reply{"t/a": stored("t", 1<<30), "t/b": stored("t", 1<<30)})
	gateway.list("t/b", "t/a", "t/b")
	writeGatewayCloudsYAML(t, cloud.URL)

	buckets, errs := listBuckets(t, t.Context())
	if len(errs) != 0 || len(buckets) != 2 {
		t.Errorf("ListResources() observed %+v with the errors %v, want each bucket once", buckets, errs)
	}
	if got := len(cloud.requestsTo(gatewayPath)); got != 3 {
		t.Errorf("the gateway answered %d requests, want one for the names and one per bucket", got)
	}
}

// TestOpenStackLeavesOutABucketWithoutASize covers a bucket without an index and
// one of another zonegroup, which the gateway answers for without a usage.
func TestOpenStackLeavesOutABucketWithoutASize(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(map[string]reply{
		"t/a": stored("t", 1<<30), "t/b-indexless": stats("t", ""), "t/c-elsewhere": stats("t", ""),
	})
	writeGatewayCloudsYAML(t, cloud.URL)

	logger, written := recordLogs()
	observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(), withRGW, nil, time.Now().UTC()))
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	if buckets := ofType(observed, "bucket"); len(buckets) != 1 || buckets[0].ResourceID != "t/a" {
		t.Errorf("ListResources() observed %+v, want t/a alone", buckets)
	}

	// The recorded cloud has the run log about its flavors as well.
	lines := slices.DeleteFunc(strings.Split(written(), "\n"), func(line string) bool {
		return !strings.Contains(line, "the buckets the gateway reports no usage of")
	})
	if len(lines) != 1 {
		t.Fatalf("the run logged %d lines about the buckets, want one for both:\n%s", len(lines), written())
	}
	for _, want := range []string{`"level":"WARN"`, `"buckets":2`, `"first":"t/b-indexless"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the run logged %s, want it to hold %s", lines[0], want)
		}
	}
}

// TestOpenStackLeavesOutABucketDeletedMeanwhile covers a bucket that is gone
// between the listing of the names and the request for its stats.
func TestOpenStackLeavesOutABucketDeletedMeanwhile(t *testing.T) {
	cloud := newCloud(t)
	gateway := cloud.serveGateway(map[string]reply{"t/a": stored("t", 1<<30), "t/c": stored("t", 1<<30)})
	gateway.list("t/a", "t/b", "t/c")
	writeGatewayCloudsYAML(t, cloud.URL)

	buckets, errs := listBuckets(t, t.Context())
	if len(errs) != 0 {
		t.Fatalf("ListResources() errors = %v, want none", errs)
	}
	if len(buckets) != 2 || buckets[0].ResourceID != "t/a" || buckets[1].ResourceID != "t/c" {
		t.Errorf("ListResources() observed %+v, want t/a and t/c", buckets)
	}
}

func TestOpenStackKeepsTheBucketsItReadBesideAFailedOne(t *testing.T) {
	for name, tc := range map[string]struct {
		broken reply
		want   string
		is     error
	}{
		"the gateway answers 500": {
			broken: refusal(http.StatusInternalServerError, "UnknownError"),
			want:   "GET /rgw/admin/bucket answered 500 UnknownError",
		},
		// The gateway sends the 200 before it reads the index of the bucket.
		"the gateway answers 200 and nothing else": {
			want: "decoding the answer to GET /rgw/admin/bucket: EOF", is: io.EOF,
		},
		// A 404 that is no answer about a bucket says nothing about one.
		"a proxy answers 404": {
			broken: reply{status: http.StatusNotFound, body: "<html>not found</html>"},
			want:   "GET /rgw/admin/bucket answered 404 without a code",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveGateway(map[string]reply{
				"t/a": stored("t", 1<<30), "t/b": tc.broken, "t/c": stored("t", 1<<30),
			})
			writeGatewayCloudsYAML(t, cloud.URL)

			buckets, errs := listBuckets(t, t.Context())
			err := onlyBucketFailed(t, errs)
			want := `enumerating bucket: reading 1 of 3 buckets failed, the first: bucket "t/b": ` + tc.want
			if err.Error() != want {
				t.Errorf("ListResources() error = %q\nwant %q", err, want)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("ListResources() error = %q, want it to wrap %q", err, tc.is)
			}
			if len(buckets) != 2 || buckets[0].ResourceID != "t/a" || buckets[1].ResourceID != "t/c" {
				t.Errorf("ListResources() observed %+v, want t/a and t/c", buckets)
			}
		})
	}
}

func TestOpenStackCountsTheBucketsItCouldNotRead(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(map[string]reply{
		"t/a": stored("t", 1<<30),
		"t/b": refusal(http.StatusInternalServerError, "UnknownError"),
		"t/c": refusal(http.StatusServiceUnavailable, "SlowDown"),
	})
	writeGatewayCloudsYAML(t, cloud.URL)

	buckets, errs := listBuckets(t, t.Context())
	want := `enumerating bucket: reading 2 of 3 buckets failed, the first: bucket "t/b": ` +
		"GET /rgw/admin/bucket answered 500 UnknownError"
	if err := onlyBucketFailed(t, errs); err.Error() != want {
		t.Errorf("ListResources() error = %q\nwant %q", err, want)
	}
	if len(buckets) != 1 || buckets[0].ResourceID != "t/a" {
		t.Errorf("ListResources() observed %+v, want t/a", buckets)
	}
}

func TestOpenStackFailsBucketsWithoutTheirNames(t *testing.T) {
	for name, tc := range map[string]struct {
		names reply
		want  string
		is    error
	}{
		"the gateway refuses the listing": {
			names: refusal(http.StatusForbidden, "AccessDenied"),
			want:  "GET /rgw/admin/bucket answered 403 AccessDenied",
		},
		// What a gateway answers that takes the host of the endpoint for a bucket.
		"the gateway holds no such bucket": {
			names: refusal(http.StatusNotFound, "NoSuchBucket"),
			want:  "GET /rgw/admin/bucket answered 404 NoSuchBucket",
		},
		"the listing is cut off": {
			names: reply{body: `["t/a","t/`},
			want:  "decoding the answer to GET /rgw/admin/bucket: unexpected EOF", is: io.ErrUnexpectedEOF,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, volumesPath, "volumes.json")
			gateway := cloud.serveGateway(map[string]reply{"t/a": stored("t", 1<<30)})
			gateway.names = tc.names
			writeGatewayCloudsYAML(t, cloud.URL)

			observed, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
				withRGW, nil, time.Now().UTC()))
			err := onlyBucketFailed(t, errs)
			if want := "enumerating bucket: listing the bucket names: " + tc.want; err.Error() != want {
				t.Errorf("ListResources() error = %q\nwant %q", err, want)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("ListResources() error = %q, want it to wrap %q", err, tc.is)
			}
			if len(ofType(observed, "bucket")) != 0 || len(ofType(observed, "volume")) == 0 {
				t.Errorf("ListResources() observed %+v, want the volumes and no bucket", observed)
			}
		})
	}
}

// TestOpenStackFailsBucketsWithoutAGatewayCredential holds a credential that
// cannot be used to failing the buckets and nothing else.
func TestOpenStackFailsBucketsWithoutAGatewayCredential(t *testing.T) {
	const endpoint = "https://rgw.example.com/admin"
	lacks := func(member string) string {
		return `the rgw_admin of the clouds.yaml entry "tally-test" lacks ` + member
	}
	const noURL = `the rgw_admin endpoint of the clouds.yaml entry "tally-test" is no http or https URL with a host`

	for name, tc := range map[string]struct {
		member string
		// unset leaves OS_CLIENT_CONFIG_FILE out, and the file is then found in the
		// working directory.
		unset bool
		want  string
	}{
		"OS_CLIENT_CONFIG_FILE is unset": {
			member: rgwAdmin(endpoint, testAccessKey, testSecretKey), unset: true,
			want: "include_rgw needs OS_CLIENT_CONFIG_FILE to name the clouds.yaml that holds rgw_admin",
		},
		"the entry holds no rgw_admin": {want: lacks("endpoint")},
		"endpoint is missing": {
			member: "    rgw_admin: {access_key: " + testAccessKey + ", secret_key: " + testSecretKey + "}\n",
			want:   lacks("endpoint"),
		},
		"endpoint is empty": {member: rgwAdmin(`""`, testAccessKey, testSecretKey), want: lacks("endpoint")},
		"access_key is missing": {
			member: "    rgw_admin: {endpoint: " + endpoint + ", secret_key: " + testSecretKey + "}\n",
			want:   lacks("access_key"),
		},
		"access_key is empty": {member: rgwAdmin(endpoint, `""`, testSecretKey), want: lacks("access_key")},
		"secret_key is missing": {
			member: "    rgw_admin: {endpoint: " + endpoint + ", access_key: " + testAccessKey + "}\n",
			want:   lacks("secret_key"),
		},
		"secret_key is empty": {member: rgwAdmin(endpoint, testAccessKey, `""`), want: lacks("secret_key")},
		"a key stands in the place of rgw_admin": {
			member: "    rgw_admin: " + testSecretKey + "\n", want: lacks("endpoint"),
		},
		"the endpoint has no scheme": {
			member: rgwAdmin("rgw.example.com/admin", testAccessKey, testSecretKey), want: noURL,
		},
		"the endpoint is of another scheme": {
			member: rgwAdmin("ftp://rgw.example.com/admin", testAccessKey, testSecretKey), want: noURL,
		},
		"the endpoint names a port and no host": {
			member: rgwAdmin("http://:8080/admin", testAccessKey, testSecretKey), want: noURL,
		},
		"the endpoint cannot be parsed": {
			member: rgwAdmin(`"https://rgw.example.com:port/admin"`, testAccessKey, testSecretKey), want: noURL,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serve(t, volumesPath, "volumes.json")
			writeCloudsYAML(t, cloud.URL, tc.member)
			if tc.unset {
				t.Chdir(filepath.Dir(os.Getenv("OS_CLIENT_CONFIG_FILE")))
				t.Setenv("OS_CLIENT_CONFIG_FILE", "")
			}

			logger, written := recordLogs()
			observed, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(),
				withRGW, nil, time.Now().UTC()))
			err := onlyBucketFailed(t, errs)
			if want := "enumerating bucket: " + tc.want; err.Error() != want {
				t.Errorf("ListResources() error = %q\nwant %q", err, want)
			}
			assertKeepsTheKeys(t, err.Error()+written())
			if len(ofType(observed, "volume")) == 0 {
				t.Error("ListResources() observed no volume, want the ones of the same run")
			}
		})
	}
}

// TestOpenStackQuotesNoKeyOfAnUnreadableEntry covers the one error of the YAML
// parser that carries a value: gophercloud reads the file before anything looks
// for rgw_admin, and a value that starts with an asterisk is an alias to it.
func TestOpenStackQuotesNoKeyOfAnUnreadableEntry(t *testing.T) {
	const secretKey = "misplacedSecretKey"
	cloud := newCloud(t)
	writeCloudsYAML(t, cloud.URL, rgwAdmin(cloud.URL+"/rgw/admin", testAccessKey, "*"+secretKey))

	logger, written := recordLogs()
	_, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(), withRGW, nil, time.Now().UTC()))
	want := fmt.Sprintf("reading the clouds.yaml entry %q: a value that starts with * has to be quoted", testCloud)
	if len(errs) != 1 || errs[0].Error() != want {
		t.Fatalf("ListResources() errors = %v, want %q alone", errs, want)
	}
	if text := errs[0].Error() + written(); strings.Contains(text, secretKey) {
		t.Errorf("the run says %q, want nothing that quotes the secret key", text)
	}
}

// signatureOf is the signature a gateway that knows secret expects on seen. It
// is computed from the request as it arrived, apart from the code under test.
func signatureOf(t *testing.T, seen request, secret string) string {
	t.Helper()

	_, scope, found := strings.Cut(seen.header.Get("Authorization"), "Credential="+testAccessKey+"/")
	if !found {
		t.Fatalf("Authorization = %q, want one of the key %s", seen.header.Get("Authorization"), testAccessKey)
	}
	scope, _, _ = strings.Cut(scope, ",")
	date, payload := seen.header.Get("X-Amz-Date"), seen.header.Get("X-Amz-Content-Sha256")

	hashed := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%s\nhost:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n\n"+
		"host;x-amz-content-sha256;x-amz-date\n%s", seen.method, seen.path, seen.rawQuery, seen.host, payload, date, payload))
	key := []byte("AWS4" + secret)
	for _, part := range append(strings.Split(scope, "/"),
		fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", date, scope, hashed)) {
		mac := hmac.New(sha256.New, key)
		_, _ = io.WriteString(mac, part)
		key = mac.Sum(nil)
	}
	return hex.EncodeToString(key)
}

// TestOpenStackSignsWithTheSecureYAMLKey holds the whole way of the secret key,
// from the secure.yaml beside the clouds.yaml to the signature on the wire.
func TestOpenStackSignsWithTheSecureYAMLKey(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(map[string]reply{"t/a b+ü": stored("t", 1<<30)})
	writeCloudsYAML(t, cloud.URL, rgwAdmin(cloud.URL+"/rgw/admin", testAccessKey, "a-placeholder"))
	secure := fmt.Sprintf("clouds:\n  %s:\n    rgw_admin:\n      secret_key: %s\n", testCloud, testSecretKey)
	path := filepath.Join(filepath.Dir(os.Getenv("OS_CLIENT_CONFIG_FILE")), "secure.yaml")
	if err := os.WriteFile(path, []byte(secure), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if buckets, errs := listBuckets(t, t.Context()); len(errs) != 0 || len(buckets) != 1 {
		t.Fatalf("ListResources() observed %+v with the errors %v, want the one bucket", buckets, errs)
	}

	requests := cloud.requestsTo(gatewayPath)
	if len(requests) != 2 {
		t.Fatalf("the gateway answered %d requests, want 2", len(requests))
	}
	for _, seen := range requests {
		_, got, _ := strings.Cut(seen.header.Get("Authorization"), "Signature=")
		if want := signatureOf(t, seen, testSecretKey); got != want {
			t.Errorf("GET %s?%s is signed %s, want %s", seen.path, seen.rawQuery, got, want)
		}
	}
}

// TestOpenStackTrustsTheGatewayThroughTheEntrysCACert runs the gateway behind a
// certificate no system root signed.
func TestOpenStackTrustsTheGatewayThroughTheEntrysCACert(t *testing.T) {
	gateway := &gateway{}
	gateway.hold(map[string]reply{"t/a": stored("t", 1<<30)})
	server := httptest.NewUnstartedServer(gateway)
	// The refused handshake of the second case is expected.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	ca := filepath.Join(t.TempDir(), "ca.crt")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(ca, encoded, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cloud := newCloud(t)
	member := rgwAdmin(server.URL+"/admin", testAccessKey, testSecretKey)

	t.Run("with the cacert of the entry", func(t *testing.T) {
		writeCloudsYAML(t, cloud.URL, "    cacert: "+ca+"\n", member)

		if buckets, errs := listBuckets(t, t.Context()); len(errs) != 0 || len(buckets) != 1 {
			t.Errorf("ListResources() observed %+v with the errors %v, want the one bucket", buckets, errs)
		}
	})

	t.Run("without a cacert", func(t *testing.T) {
		writeCloudsYAML(t, cloud.URL, member)

		buckets, errs := listBuckets(t, t.Context())
		var unknown x509.UnknownAuthorityError
		if err := onlyBucketFailed(t, errs); !errors.As(err, &unknown) {
			t.Errorf("ListResources() error = %q, want an x509 error about the authority", err)
		}
		if len(buckets) != 0 {
			t.Errorf("ListResources() observed %+v, want no bucket", buckets)
		}
	})
}

// TestOpenStackAsksTheGatewayWithReadsAlone holds every request to the gateway to
// a GET that carries no keystone token and the date of the wall clock, even in a
// run told an instant three months back.
func TestOpenStackAsksTheGatewayWithReadsAlone(t *testing.T) {
	t.Run("the requests of a listing", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serveGateway(map[string]reply{"t/a b+ü": stored("t", 1<<30)})
		writeGatewayCloudsYAML(t, cloud.URL)

		started := time.Now()
		_, errs := drain(t, adapters.NewOpenStack(discardLogs).ListResources(t.Context(),
			withRGW, nil, started.AddDate(0, -3, 0).UTC()))
		if len(errs) != 0 {
			t.Fatalf("ListResources() errors = %v, want none", errs)
		}

		var queries []string
		for _, seen := range cloud.requestsTo(gatewayPath) {
			queries = append(queries, seen.rawQuery)
			if seen.method != http.MethodGet {
				t.Errorf("the gateway was sent a %s, want a GET", seen.method)
			}
			for name, values := range seen.header {
				if name == "X-Auth-Token" || strings.Contains(strings.Join(values, " "), "gAAAAABtally") {
					t.Errorf("the gateway was sent the header %s with the keystone token", name)
				}
			}
			date, err := time.Parse("20060102T150405Z", seen.header.Get("X-Amz-Date"))
			if err != nil {
				t.Fatalf("X-Amz-Date: %v", err)
			}
			// The date is written in whole seconds.
			if date.Before(started.Add(-time.Second)) || date.After(time.Now()) {
				t.Errorf("X-Amz-Date = %s, want the wall clock, which was past %s", date, started.UTC())
			}
		}
		want := []string{"format=json", "bucket=t%2Fa%20b%2B%C3%BC&format=json&stats=true"}
		if !slices.Equal(queries, want) {
			t.Errorf("the gateway was asked %q, want %q", queries, want)
		}
	})

	t.Run("a redirect", func(t *testing.T) {
		cloud := newCloud(t)
		gateway := cloud.serveGateway(nil)
		gateway.names = reply{status: http.StatusFound, location: "/elsewhere"}
		writeGatewayCloudsYAML(t, cloud.URL)

		_, errs := listBuckets(t, t.Context())
		if err := onlyBucketFailed(t, errs); !strings.Contains(err.Error(), "answered 302") {
			t.Errorf("ListResources() error = %q, want it to name the 302", err)
		}
		if requests := cloud.requestsTo("/elsewhere"); len(requests) != 0 {
			t.Errorf("the redirect was followed with %d requests, want none", len(requests))
		}
	})
}

// TestOpenStackNamesARefusedGatewayRequest holds the errors of a refused key to
// what an operator works from, and to nothing that would give the key away.
func TestOpenStackNamesARefusedGatewayRequest(t *testing.T) {
	for name, refuse := range map[string]func(*gateway){
		"the names":  func(g *gateway) { g.names = refusal(http.StatusForbidden, "AccessDenied") },
		"one bucket": func(g *gateway) { g.buckets["t/a"] = refusal(http.StatusForbidden, "AccessDenied") },
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			refuse(cloud.serveGateway(map[string]reply{"t/a": {}, "t/b": stats("t", "")}))
			writeGatewayCloudsYAML(t, cloud.URL)

			logger, written := recordLogs()
			_, errs := drain(t, adapters.NewOpenStack(logger).ListResources(t.Context(), withRGW, nil, time.Now().UTC()))
			err := onlyBucketFailed(t, errs)
			for _, want := range []string{"/rgw/admin/bucket", "403", "AccessDenied"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("ListResources() error = %q, want it to name %s", err, want)
				}
			}
			assertKeepsTheKeys(t, err.Error()+written())
		})
	}
}

// TestOpenStackEndsTheBucketListingAtHalfTheTimeLeft covers a gateway that stops
// answering. The run keeps the other half of its time for its corrections.
func TestOpenStackEndsTheBucketListingAtHalfTheTimeLeft(t *testing.T) {
	const budget = 4 * time.Second

	for name, tc := range map[string]struct {
		hang func(*gateway)
		want string
		read int
	}{
		"the names": {hang: func(g *gateway) { g.names.hangs = true }, want: "listing the bucket names: "},
		"one bucket": {
			hang: func(g *gateway) { g.buckets["t/c"] = reply{hangs: true} },
			want: `reading 1 of 3 buckets failed, the first: bucket "t/c": `, read: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			tc.hang(cloud.serveGateway(map[string]reply{
				"t/a": stored("t", 1<<30), "t/b": stored("t", 1<<30), "t/c": stored("t", 1<<30),
			}))
			writeGatewayCloudsYAML(t, cloud.URL)

			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			buckets, errs := listBuckets(t, ctx)
			if ctx.Err() != nil {
				t.Fatal("the listing used up the time of the run")
			}
			err := onlyBucketFailed(t, errs)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "enumerating bucket: "+tc.want) {
				t.Errorf("ListResources() error = %q, want %q and the deadline", err, tc.want)
			}
			assertKeepsTheKeys(t, err.Error())
			if len(buckets) != tc.read {
				t.Errorf("ListResources() observed %d buckets, want the %d that were read", len(buckets), tc.read)
			}
		})
	}
}

func TestOpenStackEndsARunCancelledDuringTheBuckets(t *testing.T) {
	cloud := newCloud(t)
	cloud.serveGateway(map[string]reply{"t/a": stored("t", 1<<30), "t/b": stored("t", 1<<30)})
	writeGatewayCloudsYAML(t, cloud.URL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cloud.cancelDuring(cancel, func(seen request) bool { return seen.query.Get("bucket") == "t/b" })

	_, errs := listBuckets(t, ctx)

	assertRunEnded(t, errs)
	if want := "the run ended while enumerating bucket: context canceled"; errs[0].Error() != want {
		t.Errorf("ListResources() error = %q, want %q", errs[0], want)
	}
}

// TestOpenStackReadsEightBucketsAtATime lets no request for a bucket finish
// before eight of them have arrived, and holds the eight for a moment longer, in
// which a ninth would show.
func TestOpenStackReadsEightBucketsAtATime(t *testing.T) {
	const workers = 8
	cloud := newCloud(t)
	held := map[string]reply{}
	for i := range 3 * workers {
		held[fmt.Sprintf("t/%02d", i)] = stored("t", 1<<30)
	}
	gateway := &gateway{}
	gateway.hold(held)
	var mu sync.Mutex
	var open, most, arrived int
	full := make(chan struct{})
	cloud.mux.HandleFunc(gatewayPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("bucket") {
			mu.Lock()
			open, arrived = open+1, arrived+1
			most = max(most, open)
			if arrived == workers {
				time.AfterFunc(200*time.Millisecond, func() { close(full) })
			}
			mu.Unlock()
			select {
			case <-full:
			case <-r.Context().Done():
			}
			defer func() {
				mu.Lock()
				defer mu.Unlock()
				open--
			}()
		}
		gateway.ServeHTTP(w, r)
	})
	writeGatewayCloudsYAML(t, cloud.URL)

	// The deadline ends a listing with fewer workers, which would wait forever.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	buckets, errs := listBuckets(t, ctx)
	if len(errs) != 0 || len(buckets) != 3*workers {
		t.Fatalf("ListResources() observed %d buckets with the errors %v, want %d", len(buckets), errs, 3*workers)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != workers {
		t.Errorf("the gateway was asked for %d buckets at a time, want %d", most, workers)
	}
}

// TestOpenStackCheckAbsent covers what each answer of the gateway says about a
// bucket its listing left out.
func TestOpenStackCheckAbsent(t *testing.T) {
	checker, ok := adapters.NewOpenStack(discardLogs).(reconciliation.AbsenceChecker)
	if !ok {
		t.Fatal("the OpenStack adapter confirms no absence")
	}

	for name, tc := range map[string]struct {
		buckets map[string]reply
		want    string
	}{
		"the gateway holds none of them": {},
		"the gateway knows no size of one": {
			buckets: map[string]reply{"t/b": stats("t", "")},
		},
		"the gateway still holds one": {
			buckets: map[string]reply{"t/b": stored("t", 1<<30)},
			want:    `the gateway still holds bucket "t/b", which its listing left out`,
		},
		"the gateway still holds an empty one": {
			buckets: map[string]reply{"t/b": stats("t", `{}`)},
			want:    `the gateway still holds bucket "t/b", which its listing left out`,
		},
		"a request fails": {
			buckets: map[string]reply{"t/b": refusal(http.StatusInternalServerError, "UnknownError")},
			want:    `bucket "t/b": GET /rgw/admin/bucket answered 500 UnknownError`,
		},
		"an answer is empty": {
			buckets: map[string]reply{"t/b": {}},
			want:    `bucket "t/b": decoding the answer to GET /rgw/admin/bucket: EOF`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := newCloud(t)
			cloud.serveGateway(tc.buckets)
			writeGatewayCloudsYAML(t, cloud.URL)

			err := checker.CheckAbsent(t.Context(), withRGW, "bucket", []string{"t/a", "t/b", "t/c"})
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
				t.Errorf("CheckAbsent() error = %v, want %q", err, tc.want)
			}
			if tc.want == "" && len(cloud.requestsTo(gatewayPath)) != 3 {
				t.Errorf("the gateway answered %d requests, want one per bucket", len(cloud.requestsTo(gatewayPath)))
			}
		})
	}

	t.Run("a credential that cannot be used confirms nothing", func(t *testing.T) {
		writeCloudsYAML(t, newCloud(t).URL)
		if err := checker.CheckAbsent(t.Context(), withRGW, "bucket", []string{"t/a"}); err == nil {
			t.Error("CheckAbsent() error = nil, want the lacking rgw_admin")
		}
	})

	t.Run("any other type is complete once it is listed", func(t *testing.T) {
		cloud := newCloud(t)
		writeGatewayCloudsYAML(t, cloud.URL)
		if err := checker.CheckAbsent(t.Context(), withRGW, "volume", []string{"vol-1"}); err != nil {
			t.Errorf("CheckAbsent() error = %v, want nil", err)
		}
		if requests := cloud.requests(); len(requests) != 0 {
			t.Errorf("the cloud answered %+v, want no request", requests)
		}
	})

	t.Run("the first bucket still held ends the check", func(t *testing.T) {
		cloud := newCloud(t)
		held := map[string]reply{"t/00": stored("t", 1<<30)}
		ids := []string{"t/00"}
		for i := 1; i < 40; i++ {
			ids = append(ids, fmt.Sprintf("t/%02d", i))
			held[ids[i]] = reply{hangs: true}
		}
		cloud.serveGateway(held)
		writeGatewayCloudsYAML(t, cloud.URL)

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := time.Now()
		err := checker.CheckAbsent(ctx, withRGW, "bucket", ids)
		if want := `the gateway still holds bucket "t/00", which its listing left out`; err == nil || err.Error() != want {
			t.Errorf("CheckAbsent() error = %v, want %q", err, want)
		}
		// Half of the minute is what a check that waits for the rest takes.
		if took := time.Since(started); took > 20*time.Second {
			t.Errorf("CheckAbsent() took %s, want it to end at the first bucket", took)
		}
	})

	t.Run("a gateway that does not answer takes half of the time left", func(t *testing.T) {
		cloud := newCloud(t)
		cloud.serveGateway(map[string]reply{"t/a": {hangs: true}})
		writeGatewayCloudsYAML(t, cloud.URL)

		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		err := checker.CheckAbsent(ctx, withRGW, "bucket", []string{"t/a"})
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			t.Errorf("CheckAbsent() error = %v with the run at %v, want the deadline of the check alone", err, ctx.Err())
		}
	})
}
