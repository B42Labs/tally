package adapters

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/providers/openstack/osmap"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
)

// typeBucket is the resource type of a bucket in a Ceph Object Gateway.
const typeBucket = "bucket"

// gatewayWorkers is how many requests for a single bucket are on the way at a
// time.
const gatewayWorkers = 8

// maxGatewayErrorBytes is how much of an answer other than 200 is read for the
// code it carries.
const maxGatewayErrorBytes = 64 << 10

// listBuckets observes every bucket of the Ceph Object Gateway the clouds.yaml
// entry osCloud names. The gateway sends no notification, so a sync is the only
// source of a bucket and of its volume.
//
// The names come from one request and the stats from one more per bucket. The
// gateway can answer all of them with their stats at once, but that code path
// ignores the error of a bucket whose stats it cannot read
// (https://github.com/ceph/ceph/blob/e00766e80daaed3bf8722531dad198cf400a8b36/src/rgw/driver/rados/rgw_bucket.cc#L1896-L1918),
// so the bucket would be missing from a 200 answer, and a run would complete
// without noticing one that is not booked yet.
//
// The listing runs last and ends after half of the time the run has left, so a
// gateway that is slow or does not answer costs the run this one type, and the
// corrections of the others are still booked. The buckets that were read are
// observed even when others failed.
func (a *openStack) listBuckets(ctx context.Context, osCloud string, out *observer) bool {
	gw, err := newGateway(osCloud)
	if err != nil {
		return out.fail(ctx, err)
	}
	defer gw.http.CloseIdleConnections()

	listing, cancel := halfOfTheTimeLeft(ctx)
	defer cancel()

	names, err := gw.bucketNames(listing)
	if err != nil {
		return out.fail(ctx, fmt.Errorf("listing the bucket names: %w", err))
	}

	type answer struct {
		stats bucketStats
		err   error
	}
	answers := make([]answer, len(names))
	gw.eachBucket(listing, names, func(i int, stats bucketStats, err error) {
		answers[i] = answer{stats: stats, err: err}
	})

	// From here on one goroutine works, because the stream's yield is not safe for
	// concurrent use.
	var failed, unsized int
	var firstFailure error
	var firstUnsized string
	for i, name := range names {
		stats, err := answers[i].stats, answers[i].err
		switch {
		case isNoSuchBucket(err):
			// Deleted since the names were listed.
		case err != nil:
			if failed == 0 {
				firstFailure = fmt.Errorf("bucket %q: %w", name, err)
			}
			failed++
		case stats.Usage == nil:
			if unsized == 0 {
				firstUnsized = name
			}
			unsized++
		default:
			if !out.observe(reconciliation.ObservedResource{
				ResourceID:  name,
				ProjectID:   bucketProject(stats.Owner),
				State:       "active",
				Size:        map[string]any{"size_gb": bucketSize(stats.Usage)},
				Unannounced: bucketUnannounced,
				DailySize:   true,
			}) {
				return false
			}
		}
	}
	if unsized > 0 {
		a.logger.Warn("leaving out the buckets the gateway reports no usage of, because they have "+
			"no index or belong to another zonegroup", "buckets", unsized, "first", firstUnsized)
	}
	if failed > 0 {
		return out.fail(ctx, fmt.Errorf("reading %d of %d buckets failed, the first: %w",
			failed, len(names), firstFailure))
	}
	return true
}

// CheckAbsent asks the gateway for each bucket its listing left out. The name
// listing of the gateway ends its loop when reading the next page of names
// fails and still answers 200 with the names it has, so a bucket it leaves out
// is no proof that the bucket is gone. Every other listing of this adapter is
// complete once it ends without an error.
//
// A bucket the gateway reports no usage of is confirmed as absent: listBuckets
// does not observe it either. The first bucket the gateway still holds and the
// first request that fails end the check, because one of them is enough to hold
// the deletes back. The check takes up to half of the time the run has left, the
// way the listing does.
func (a *openStack) CheckAbsent(ctx context.Context, cfg map[string]any, resourceType string,
	ids []string,
) error {
	if resourceType != typeBucket {
		return nil
	}
	parsed, err := parseConfig(cfg)
	if err != nil {
		return err
	}
	gw, err := newGateway(parsed.osCloud)
	if err != nil {
		return err
	}
	defer gw.http.CloseIdleConnections()

	checking, stop := halfOfTheTimeLeft(ctx)
	defer stop()

	var once sync.Once
	var refusal error
	gw.eachBucket(checking, ids, func(i int, stats bucketStats, err error) {
		switch {
		case isNoSuchBucket(err):
			return
		case err != nil:
			err = fmt.Errorf("bucket %q: %w", ids[i], err)
		case stats.Usage != nil:
			err = fmt.Errorf("the gateway still holds bucket %q, which its listing left out", ids[i])
		default:
			return
		}
		once.Do(func() {
			refusal = err
			stop()
		})
	})
	return refusal
}

// halfOfTheTimeLeft is ctx ending after half of the time it has left, or once it
// is cancelled. A context without a deadline gets none.
func halfOfTheTimeLeft(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/2)
}

// bucketUnannounced is the size member of a bucket no notification carries: the
// gateway sends none at all.
var bucketUnannounced = []string{"size_gb"}

// bucketStats is what one bucket answers with, as much of it as is observed.
type bucketStats struct {
	Owner string `json:"owner"`
	// Usage is nil for a bucket the gateway knows no size of, and empty for one
	// that never held an object.
	Usage map[string]bucketUsage `json:"usage"`
}

// bucketUsage is one category of a bucket's usage.
type bucketUsage struct {
	// Size is in bytes, before the rounding to the allocation unit that
	// size_actual carries and the compression that size_utilized does.
	Size int64 `json:"size"`
}

// bucketSize is the volume over every category of usage in gibibytes, at the
// four places the engine rounds a quantity to, so a change below them is none.
func bucketSize(usage map[string]bucketUsage) json.Number {
	var stored int64
	for _, category := range usage {
		stored += category.Size
	}
	return json.Number(money.RoundQuantity(
		money.Div(decimal.NewFromInt(stored), osmap.BytesPerGibibyte)).String())
}

// bucketProject is the keystone project behind the owner of a bucket. The
// gateway writes a project as <id>$<id> where rgw_keystone_implicit_tenants is
// on and as <id> where it is off. Any other owner is no project of keystone and
// stays as it reads, because the usage of an unregistered project is billed
// under its raw id rather than dropped.
func bucketProject(owner string) string {
	if tenant, user, found := strings.Cut(owner, "$"); found && tenant == user {
		return tenant
	}
	return owner
}

// gateway is the admin API of one Ceph Object Gateway, which the adapter only
// reads from.
type gateway struct {
	http       *http.Client
	bucketPath *url.URL
	keys       keyPair
}

// newGateway builds the client from the clouds.yaml entry osCloud names: the
// endpoint and the key pair from its rgw_admin, the TLS settings from the entry
// itself. No request is sent.
func newGateway(osCloud string) (*gateway, error) {
	_, _, tlsConfig, err := cloudEntry(osCloud)
	if err != nil {
		return nil, err
	}
	admin, err := readRGWAdmin(osCloud)
	if err != nil {
		return nil, err
	}

	// The text of the parse error would quote the endpoint.
	endpoint, err := url.Parse(admin.Endpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" {
		return nil, fmt.Errorf(
			"the rgw_admin endpoint of the clouds.yaml entry %q is no http or https URL with a host", osCloud)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	transport.MaxIdleConnsPerHost = gatewayWorkers
	return &gateway{
		http: &http.Client{
			Transport: transport,
			// A redirect is no answer of the admin API, and following one would send
			// the signature to another address.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		// JoinPath drops the slash an endpoint may end in.
		bucketPath: endpoint.JoinPath("bucket"),
		keys:       keyPair{access: admin.AccessKey, secret: admin.SecretKey},
	}, nil
}

// rgwAdmin is the member of a clouds.yaml entry that only Tally reads.
type rgwAdmin struct {
	Endpoint  string `yaml:"endpoint"`
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
}

// readRGWAdmin reads the rgw_admin of the clouds.yaml entry osCloud names.
// gophercloud drops a member it does not know, so the file is read a second
// time. A secure.yaml beside it overrides the member the way gophercloud merges
// the rest of the entry: value by value, and never with an empty one.
func readRGWAdmin(osCloud string) (rgwAdmin, error) {
	location := os.Getenv("OS_CLIENT_CONFIG_FILE")
	if location == "" {
		return rgwAdmin{}, errors.New(
			"include_rgw needs OS_CLIENT_CONFIG_FILE to name the clouds.yaml that holds rgw_admin")
	}

	admin, err := rgwAdminIn(location, osCloud)
	if err != nil {
		return rgwAdmin{}, err
	}
	secure, err := rgwAdminIn(filepath.Join(filepath.Dir(location), "secure.yaml"), osCloud)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rgwAdmin{}, err
	}
	admin.Endpoint = cmp.Or(secure.Endpoint, admin.Endpoint)
	admin.AccessKey = cmp.Or(secure.AccessKey, admin.AccessKey)
	admin.SecretKey = cmp.Or(secure.SecretKey, admin.SecretKey)

	for _, member := range []struct{ name, value string }{
		{"endpoint", admin.Endpoint}, {"access_key", admin.AccessKey}, {"secret_key", admin.SecretKey},
	} {
		if member.value == "" {
			return rgwAdmin{}, fmt.Errorf("the rgw_admin of the clouds.yaml entry %q lacks %s",
				osCloud, member.name)
		}
	}
	return admin, nil
}

// rgwAdminIn is the rgw_admin of the entry osCloud in the file at path.
//
// A member of the wrong shape reads as absent. A repeated key does not: the
// decoder drops the whole mapping that holds it, although gophercloud accepts
// it. The text of a decoding error is not passed on. It quotes the value it could
// not decode, which is a key where one was written in the wrong place.
func rgwAdminIn(path, osCloud string) (rgwAdmin, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return rgwAdmin{}, fmt.Errorf("reading rgw_admin: %w", err)
	}
	var file struct {
		Clouds map[string]struct {
			RGWAdmin rgwAdmin `yaml:"rgw_admin"`
		} `yaml:"clouds"`
	}
	var mistyped *yaml.TypeError
	if err := yaml.Unmarshal(content, &file); err != nil &&
		(!errors.As(err, &mistyped) || strings.Contains(err.Error(), "already defined at line")) {
		return rgwAdmin{}, fmt.Errorf("reading rgw_admin: %s is no valid YAML", path)
	}
	return file.Clouds[osCloud].RGWAdmin, nil
}

// bucketNames lists the name of every bucket, sorted. A bucket of a tenant is
// named <tenant>/<bucket>.
func (g *gateway) bucketNames(ctx context.Context) ([]string, error) {
	var names []string
	if err := g.get(ctx, url.Values{"format": {"json"}}, &names); err != nil {
		return nil, err
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// eachBucket asks for the stats of every name, gatewayWorkers at a time, and
// returns once every one was answered. answered is called from the workers, once
// per index of names.
func (g *gateway) eachBucket(ctx context.Context, names []string,
	answered func(i int, stats bucketStats, err error),
) {
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(gatewayWorkers, len(names)) {
		workers.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(names)); i = next.Add(1) - 1 {
				var stats bucketStats
				err := g.get(ctx, url.Values{
					"bucket": {names[i]}, "format": {"json"}, "stats": {"true"},
				}, &stats)
				answered(int(i), stats, err)
			}
		})
	}
	workers.Wait()
}

// gatewayError is an answer of the gateway other than 200.
type gatewayError struct {
	path   string
	status int
	// code is what the gateway's error document names, and empty for an answer
	// that is none.
	code string
}

func (e *gatewayError) Error() string {
	return fmt.Sprintf("GET %s answered %d %s", e.path, e.status, cmp.Or(e.code, "without a code"))
}

// isNoSuchBucket reports whether err is the gateway saying that it does not hold
// the bucket. A 404 without the code is a path the gateway does not serve.
func isNoSuchBucket(err error) bool {
	var answer *gatewayError
	return errors.As(err, &answer) && answer.status == http.StatusNotFound && answer.code == "NoSuchBucket"
}

// get sends one read to the admin API and decodes the document it answers with.
//
// An empty document is an error, although its status is 200: the gateway sends
// the status before it reads the stats of a bucket, so it answers this way where
// it cannot read the bucket's index. A Ceph before 19.2.5, 20.2.2 or 21.1.0 also
// does for a bucket without an index.
func (g *gateway) get(ctx context.Context, query url.Values, document any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, g.bucketPath.String(), nil)
	if err != nil {
		return err
	}
	request.URL.RawQuery = canonicalQuery(query)
	// The wall clock and never the instant the run is at: the gateway refuses a
	// date more than 15 minutes from its own, and a told instant can lie months
	// back.
	sign(request, g.keys, "default", "s3", "UNSIGNED-PAYLOAD", time.Now())

	response, err := g.http.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		var refusal struct{ Code string }
		// An answer that is no error document has no code to name.
		_ = json.NewDecoder(io.LimitReader(response.Body, maxGatewayErrorBytes)).Decode(&refusal)
		return &gatewayError{path: g.bucketPath.Path, status: response.StatusCode, code: refusal.Code}
	}
	if err := json.NewDecoder(response.Body).Decode(document); err != nil {
		return fmt.Errorf("decoding the answer to GET %s: %w", g.bucketPath.Path, err)
	}
	return nil
}

// keyPair is what a request to the gateway is signed with.
type keyPair struct {
	access string
	secret string
}

// sign signs request with AWS Signature Version 4, the scheme the admin API
// authenticates with. It signs the host, the payload hash and the date, and sets
// the last two as headers. The query must be in the form canonicalQuery writes.
//
// The examples it is held against are at
// https://docs.aws.amazon.com/AmazonS3/latest/developerguide/sig-v4-header-based-auth.html.
func sign(request *http.Request, keys keyPair, region, service, payloadHash string, at time.Time) {
	date := at.UTC().Format("20060102T150405Z")
	request.Header.Set("X-Amz-Date", date)
	request.Header.Set("X-Amz-Content-Sha256", payloadHash)

	const signedHeaders = "host;x-amz-content-sha256;x-amz-date"
	canonical := sha256.Sum256([]byte(strings.Join([]string{
		request.Method,
		cmp.Or(request.URL.EscapedPath(), "/"),
		request.URL.RawQuery,
		"host:" + request.Host,
		"x-amz-content-sha256:" + payloadHash,
		"x-amz-date:" + date,
		"",
		signedHeaders,
		payloadHash,
	}, "\n")))

	const algorithm = "AWS4-HMAC-SHA256"
	scope := []string{date[:len("20060102")], region, service, "aws4_request"}
	key := []byte("AWS4" + keys.secret)
	for _, part := range scope {
		key = hmacSHA256(key, part)
	}
	signature := hmacSHA256(key, strings.Join([]string{
		algorithm, date, strings.Join(scope, "/"), hex.EncodeToString(canonical[:]),
	}, "\n"))

	request.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s,SignedHeaders=%s,Signature=%x",
		algorithm, keys.access, strings.Join(scope, "/"), signedHeaders, signature))
}

// canonicalQuery is query in the one form both the signature and the request
// carry. It differs from Encode in the space alone, which Encode writes as a
// plus.
func canonicalQuery(query url.Values) string {
	return strings.ReplaceAll(query.Encode(), "+", "%20")
}

func hmacSHA256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}
