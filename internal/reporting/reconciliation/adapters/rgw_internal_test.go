package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSign holds the signer to the two examples AWS publishes for a GET with a
// query
// (https://docs.aws.amazon.com/AmazonS3/latest/developerguide/sig-v4-header-based-auth.html)
// and to one request in the form the client sends, whose signature was computed
// apart from this code.
func TestSign(t *testing.T) {
	const emptyBody = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	keys := keyPair{access: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		url         string
		query       url.Values
		region      string
		payloadHash string
		wantQuery   string
		want        string
	}{
		"the AWS example of a parameter without a value": {
			url: "https://examplebucket.s3.amazonaws.com", query: url.Values{"lifecycle": {""}},
			region: "us-east-1", payloadHash: emptyBody, wantQuery: "lifecycle=",
			want: "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		},
		"the AWS example of two parameters": {
			url: "https://examplebucket.s3.amazonaws.com/", query: url.Values{"prefix": {"J"}, "max-keys": {"2"}},
			region: "us-east-1", payloadHash: emptyBody, wantQuery: "max-keys=2&prefix=J",
			want: "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		},
		"a bucket whose name needs an encoding": {
			url:    "https://rgw.example.com/admin/bucket",
			query:  url.Values{"stats": {"true"}, "format": {"json"}, "bucket": {"t/a b+ü"}},
			region: "default", payloadHash: "UNSIGNED-PAYLOAD",
			wantQuery: "bucket=t%2Fa%20b%2B%C3%BC&format=json&stats=true",
			want:      "fa5ca863a97a999e76ade2566dc618887fd7a4c424d0a1567c10031ab7c69315",
		},
	} {
		t.Run(name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			request.URL.RawQuery = canonicalQuery(tc.query)
			if request.URL.RawQuery != tc.wantQuery {
				t.Errorf("canonicalQuery() = %q, want %q", request.URL.RawQuery, tc.wantQuery)
			}

			// The instant is written in UTC whatever zone it is handed over in.
			sign(request, keys, tc.region, "s3", tc.payloadHash, at.In(time.FixedZone("UTC+9", 9*60*60)))

			want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/" + tc.region +
				"/s3/aws4_request,SignedHeaders=host;x-amz-content-sha256;x-amz-date,Signature=" + tc.want
			if got := request.Header.Get("Authorization"); got != want {
				t.Errorf("Authorization = %q\nwant %q", got, want)
			}
			if got := request.Header.Get("X-Amz-Date"); got != "20130524T000000Z" {
				t.Errorf("X-Amz-Date = %q, want %q", got, "20130524T000000Z")
			}
			if got := request.Header.Get("X-Amz-Content-Sha256"); got != tc.payloadHash {
				t.Errorf("X-Amz-Content-Sha256 = %q, want %q", got, tc.payloadHash)
			}
		})
	}
}

// TestBucketSize pins the volume of a bucket as the projection stores it. The
// document is decoded here as the client decodes it, so a category carries the
// members the gateway writes beside the one that counts.
func TestBucketSize(t *testing.T) {
	for name, tc := range map[string]struct {
		usage string
		want  json.Number
	}{
		"one gibibyte": {
			usage: `{"rgw.main": {"size": 1073741824, "size_actual": 2147483648, "size_utilized": 1}}`, want: "1",
		},
		"a quarter of a gibibyte": {usage: `{"rgw.main": {"size": 268435456}}`, want: "0.25"},
		"one byte rounds to none": {usage: `{"rgw.main": {"size": 1}}`, want: "0"},
		"half of the last place rounds up": {
			usage: `{"rgw.main": {"size": 53688}}`, want: "0.0001",
		},
		"five pebibytes": {usage: `{"rgw.main": {"size": 5629499534213120}}`, want: "5242880"},
		"no category":    {usage: `{}`, want: "0"},
		"every category counts": {
			usage: `{"rgw.main": {"size": 1073741824}, "rgw.multimeta": {"size": 0},
				"rgw.cloudtiered": {"size": 536870912}}`, want: "1.5",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var usage map[string]bucketUsage
			if err := json.Unmarshal([]byte(tc.usage), &usage); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if got := bucketSize(usage); got != tc.want {
				t.Errorf("bucketSize() = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestBucketProject pins the owners the gateway writes, with and without a
// tenant.
func TestBucketProject(t *testing.T) {
	for owner, want := range map[string]string{
		"4c9d2f6b81e34a7f9b3c5d8e0a1f2b34$4c9d2f6b81e34a7f9b3c5d8e0a1f2b34": "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
		"4c9d2f6b81e34a7f9b3c5d8e0a1f2b34":                                  "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34",
		"acme$backup":                                                       "acme$backup",
		"acme$ns$acme":                                                      "acme$ns$acme",
		"RGW33567154695143645":                                              "RGW33567154695143645",
	} {
		if got := bucketProject(owner); got != want {
			t.Errorf("bucketProject(%q) = %q, want %q", owner, got, want)
		}
	}
}

// TestReadRGWAdmin covers how the two files make one credential. What an
// unusable one does to a run is in TestOpenStackFailsBucketsWithoutAGatewayCredential.
func TestReadRGWAdmin(t *testing.T) {
	const whole = `clouds:
  prod:
    rgw_admin:
      endpoint: https://rgw.example.com/admin
      access_key: access-in-clouds
      secret_key: secret-in-clouds
  other:
    rgw_admin: {endpoint: https://other.example.com/admin, access_key: other, secret_key: other}
`
	inClouds := rgwAdmin{
		Endpoint: "https://rgw.example.com/admin", AccessKey: "access-in-clouds", SecretKey: "secret-in-clouds",
	}

	for name, tc := range map[string]struct {
		clouds string
		secure string
		want   rgwAdmin
		// wantErr is the start of the error, and refused is what it never quotes.
		wantErr string
		refused string
	}{
		"clouds.yaml alone": {clouds: whole, want: inClouds},
		"secure.yaml overrides the member it holds": {
			clouds: whole, secure: "clouds: {prod: {rgw_admin: {secret_key: secret-in-secure}}}",
			want: rgwAdmin{
				Endpoint: inClouds.Endpoint, AccessKey: inClouds.AccessKey, SecretKey: "secret-in-secure",
			},
		},
		"secure.yaml overrides every member": {
			clouds: whole, secure: "clouds: {prod: {rgw_admin: " +
				"{endpoint: https://secure.example.com/admin, access_key: access-in-secure, secret_key: secret-in-secure}}}",
			want: rgwAdmin{
				Endpoint: "https://secure.example.com/admin", AccessKey: "access-in-secure", SecretKey: "secret-in-secure",
			},
		},
		"an empty member of secure.yaml overrides nothing": {
			clouds: whole, secure: `clouds: {prod: {rgw_admin: {endpoint: "", secret_key: ""}}}`, want: inClouds,
		},
		"another entry of secure.yaml overrides nothing": {
			clouds: whole, secure: "clouds: {other: {rgw_admin: {secret_key: secret-of-other}}}", want: inClouds,
		},
		"the two files complete each other": {
			clouds: "clouds: {prod: {rgw_admin: {endpoint: https://rgw.example.com/admin}}}",
			secure: "clouds: {prod: {rgw_admin: {access_key: access-in-clouds, secret_key: secret-in-clouds}}}",
			want:   inClouds,
		},
		"a key of digits is read as it is written": {
			clouds: "clouds: {prod: {rgw_admin: {endpoint: https://rgw.example.com/admin, access_key: 007, secret_key: 1e3}}}",
			want:   rgwAdmin{Endpoint: inClouds.Endpoint, AccessKey: "007", SecretKey: "1e3"},
		},
		"a key in the place of the member lacks everything": {
			clouds: "clouds: {prod: {rgw_admin: misplaced}}", refused: "misplaced",
			wantErr: `the rgw_admin of the clouds.yaml entry "prod" lacks endpoint`,
		},
		"a member that is no scalar is lacking": {
			clouds: "clouds: {prod: {rgw_admin: {endpoint: https://rgw.example.com/admin, " +
				"access_key: access, secret_key: [misplaced]}}}",
			refused: "misplaced",
			wantErr: `the rgw_admin of the clouds.yaml entry "prod" lacks secret_key`,
		},
		"a file that is no YAML is named without what it holds": {
			clouds:  "clouds: {prod: {rgw_admin: {secret_key: *misplaced}}}",
			refused: "misplaced",
			wantErr: "reading rgw_admin: ",
		},
		// gophercloud takes the last value of a repeated key and serves the rest of
		// the cloud, so a mapping dropped in silence would be hard to find.
		"a key that clouds.yaml repeats": {
			clouds:  strings.Replace(whole, "  prod:\n", "  prod:\n    region_name: eu1\n    region_name: eu2\n", 1),
			refused: "secret-in-clouds",
			wantErr: "reading rgw_admin: ",
		},
		"a key that secure.yaml repeats": {
			clouds:  whole,
			secure:  "clouds: {prod: {region_name: eu1, region_name: eu2, rgw_admin: {secret_key: secret-in-secure}}}",
			refused: "secret-in-secure",
			wantErr: "reading rgw_admin: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range map[string]string{"clouds.yaml": tc.clouds, "secure.yaml": tc.secure} {
				if content == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			t.Setenv("OS_CLIENT_CONFIG_FILE", filepath.Join(dir, "clouds.yaml"))

			got, err := readRGWAdmin("prod")
			if tc.wantErr == "" {
				if err != nil || got != tc.want {
					t.Errorf("readRGWAdmin() = %+v, %v, want %+v", got, err, tc.want)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Fatalf("readRGWAdmin() error = %v, want one that starts with %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), tc.refused) {
				t.Errorf("readRGWAdmin() error = %v, want none that quotes the value", err)
			}
		})
	}
}

func TestHalfOfTheTimeLeft(t *testing.T) {
	run, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()

	half, stop := halfOfTheTimeLeft(run)
	defer stop()
	deadline, ok := half.Deadline()
	if left := time.Until(deadline); !ok || left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("halfOfTheTimeLeft() of an hour leaves %s, want 30m", left)
	}

	without, stop := halfOfTheTimeLeft(t.Context())
	if _, ok := without.Deadline(); ok || without.Err() != nil {
		t.Errorf("halfOfTheTimeLeft() without a deadline has one, or ended with %v", without.Err())
	}
	stop()
	if without.Err() == nil {
		t.Error("the context goes on after its cancel function was called")
	}
}
