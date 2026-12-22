package simulator

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// The simulated cloud has two faces. The bus carries what happened, one
// notification per transition, and the collector books a month out of it. This
// is the other face: the OpenStack API a reconciliation sync reads to learn
// what the cloud holds right now, so that a drill can hold the projection the
// notifications built against the cloud they came from.
//
// What it serves is the oracle rather than the world the generator walked. The
// oracle states, per resource, the intervals of constant state, size and
// project the month intended, so the inventory of an instant is the intervals
// that contain it, and the resources whose last interval ended earlier are the
// ones nova reports as deleted. A sync is then answerable to the same statement
// the comparison holds an export to.
//
// Beside the OpenStack services it serves the admin API of the object gateway
// that holds the buckets. No keystone catalog publishes that API, and a request
// to it is signed with a key pair and carries no token.
//
// Every document is shaped after the recorded fixtures under
// internal/reporting/reconciliation/adapters/testdata: the same members, and
// the same timestamp formats, down to the zone one service writes and the next
// leaves out. Those are the documents gophercloud provably decodes. A bucket is
// the exception: no gateway was recorded, so its document holds the members a
// bucket is read from, spelled the way the source of Ceph spells them. Nothing
// here imports the Reporting API and nothing there imports the simulator: the
// two meet over the wire, which is what the drill is about.

// The credentials the simulated keystone accepts. They are fixed rather than
// drawn, because whatever authenticates here is configured from the same
// compose file that starts the simulator, and a password nobody can predict
// would be one nobody can write into a clouds.yaml either. The cloud they open
// is a generated month on a developer's machine.
const (
	cloudUsername = "tally-sync"
	cloudPassword = "tally-dev-sync-password"
)

// The key pair of the gateway user a sync reads the buckets with, fixed for the
// same reason. A clouds.yaml has to state both, because a client signs with the
// secret. Nothing here reads it: the gateway of this world does not verify a
// signature (signed), so the constant is where the clouds.yaml takes it from.
const (
	gatewayAccessKey = "tally-sync-gateway"
	gatewaySecretKey = "tally-dev-sync-gateway-secret"
)

// gatewayCredential is what the Authorization header of a request signed with
// that access key starts with, under AWS Signature Version 4. The slash ends the
// key, so a longer key that starts with this one is another key.
const gatewayCredential = "AWS4-HMAC-SHA256 Credential=" + gatewayAccessKey + "/"

// cloudRegion is the region the catalog publishes every endpoint in. A
// clouds.yaml that asks for another one reads exactly like a cloud that does
// not run the service.
const cloudRegion = "RegionOne"

// tokenBodyMax bounds the body of POST /v3/auth/tokens. The request carries a
// user name and a password, so a kilobyte is far more than it needs, and the
// bound keeps the one route that answers before a credential is checked from
// reading whatever an unauthenticated caller sends.
const tokenBodyMax = 1 << 10

// tokenLifetime is how long an issued token is good for, measured in wall time:
// a client checks the expiry against its own clock, not against the simulated
// month, and a drill that runs for an hour must not be logged out half way
// through it.
const tokenLifetime = 24 * time.Hour

// The messages the two refusals carry. Each names which of the two credentials
// failed, because what a caller does about them differs: one is a clouds.yaml
// that does not match this run, the other a token from a run that has ended.
const (
	badCredentials = "the credentials are not the simulator's"
	badToken       = "the token is not the one this run issued"
)

// unauthorizedBody is the document both refusals are answered with, in the
// shape keystone answers one. The status is repeated inside it because that is
// where a client that logs the body reads it from.
const unauthorizedBody = `{"error": {"code": 401, "title": "Unauthorized", "message": "%s"}}`

// The error documents of the gateway, which names what went wrong in Code.
const (
	accessDeniedBody = `{"Code":"AccessDenied"}`
	noSuchBucketBody = `{"Code":"NoSuchBucket"}`
)

// badChangesSince is what a deleted listing is refused with when the window it
// asks for is not an instant. Nova answers that one in plain text, and so does
// this.
const badChangesSince = "changes-since must be an RFC 3339 instant"

// The version documents the endpoints publish. Nova's is the versioned one, and
// it reaches past 2.47, so the adapter negotiates the microversion that embeds
// a server's flavor rather than falling back to the flavor catalog. The other
// three are published without a version in their path, the way a deployment
// publishes them, so a client asks each of them which major versions it speaks
// before it accepts the endpoint.
const (
	computeVersions      = `{"version": {"id": "v2.1", "status": "CURRENT", "version": "2.96", "min_version": "2.1"}}`
	imageVersions        = `{"versions": [{"id": "v2.15", "status": "CURRENT"}]}`
	networkVersions      = `{"versions": [{"id": "v2.0", "status": "CURRENT"}]}`
	loadBalancerVersions = `{"versions": [{"id": "v2.0", "status": "CURRENT"}]}`
)

// The resource types the oracle books its resources under, which are also the
// ones the reconciliation adapter enumerates. Each listing serves exactly one
// of them, except nova's, which serves the instances and the bare-metal servers.
const (
	typeInstance        = "instance"
	typeBareMetalServer = "baremetal_server"
	typeVolume          = "volume"
	typeFloatingIP      = "floating_ip"
	typeImage           = "image"
	typeLoadBalancer    = "loadbalancer"
	typeVolumeSnapshot  = "volume_snapshot"
	typeVolumeBackup    = "volume_backup"
	typeShare           = "share"
	typeBucket          = "bucket"
)

// serverTypes are the resource types nova's two server listings serve, in the
// order they serve them.
var serverTypes = []string{typeInstance, typeBareMetalServer}

// The timestamp layouts the services write. Nova's created and glance's
// created_at carry the zone the way RFC 3339 does; nova's usage extension and
// cinder write six fractional digits without one; neutron and octavia write
// neither. Each is the form the recorded fixture carries, and a client parses
// the member with the layout its service is known for.
const (
	fractionalLayout = "2006-01-02T15:04:05.000000"
	zonelessLayout   = "2006-01-02T15:04:05"
	tokenLayout      = "2006-01-02T15:04:05.000000Z"
)

// The values every document repeats where a member the recorded fixtures carry
// is nothing the oracle states. Nothing is metered by them: an address is one
// out of the range no deployment routes, and the four identifiers are fixed so
// that two documents of one run name the same network the way one cloud would.
const (
	cloudUserID    = "8f1e4b2c9a744d1e9c0b5a6d3e7f8091"
	cloudProjectID = "4c9d2f6b81e34a7f9b3c5d8e0a1f2b34"
	cloudHostID    = "5c1f9a3b7d2e4680a9c3b5d7e1f2a4c6"
	cloudNetworkID = "b7d3c1a9-5e28-4f60-9c14-8a3b5d7e2f91"
	cloudSubnetID  = "c8e4d2b0-6f39-4a71-8d25-9b4c6e8a1f30"
	cloudPortID    = "4f2a8c60-1d75-4b39-a8e2-3c6b9d1f5a07"
	cloudAddress   = floatingPrefix + "1"
	// rootDeviceName is the device nova names the root disk of every server.
	rootDeviceName = "/dev/vda"
)

// novaVMStates maps the state the collector books an instance under back to the
// raw vm_state nova reports it as. It is the inverse of the table osmap.VMState
// normalizes with, written out here because the fake serves what nova would say
// while the oracle says what the collector books.
//
// The three are the states a generated month leaves an instance in. What keeps
// the two tables from drifting apart is
// TestFakeAPINamesTheStatesTheMappingNormalizes, which holds every row here
// against osmap.VMState.
var novaVMStates = map[string]string{
	stateActive:  "active",
	stateShutoff: "stopped",
	stateShelved: "shelved_offloaded",
}

// catalogEntry is one service the simulated keystone publishes: the type and
// the name a client looks it up by, and the path its endpoint is served under.
// The identifiers are the ones the recorded token document carries; nothing
// looks a service up by them.
type catalogEntry struct {
	id, endpointID, serviceType, name, path string
}

// cloudCatalog is what the token document publishes. The six are the services
// the reconciliation adapter builds a client for, and a cloud that published
// one of them less would leave that one resource type unobserved. Manila is
// published versioned in its path, the way cinder is, so a client asks it for
// no version document.
var cloudCatalog = []catalogEntry{
	{
		id: "1a2b3c4d5e6f7081920a1b2c3d4e5f60", endpointID: "2b3c4d5e6f708192a0b1c2d3e4f50617",
		serviceType: "compute", name: "nova", path: "/compute/v2.1",
	},
	{
		id: "3c4d5e6f708192a0b1c2d3e4f5061728", endpointID: "4d5e6f708192a0b1c2d3e4f506172839",
		serviceType: "block-storage", name: "cinderv3", path: "/volume/v3",
	},
	{
		id: "5e6f708192a0b1c2d3e4f50617283940", endpointID: "6f708192a0b1c2d3e4f5061728394051",
		serviceType: "network", name: "neutron", path: "/network",
	},
	{
		id: "708192a0b1c2d3e4f506172839405162", endpointID: "8192a0b1c2d3e4f50617283940516273",
		serviceType: "image", name: "glance", path: "/image",
	},
	{
		id: "92a0b1c2d3e4f5061728394051627384", endpointID: "a0b1c2d3e4f506172839405162738495",
		serviceType: "load-balancer", name: "octavia", path: "/load-balancer",
	},
	{
		id: "b4c5d6e7f8091a2b3c4d5e6f70819203", endpointID: "c5d6e7f8091a2b3c4d5e6f7081920314",
		serviceType: "shared-file-system", name: "manilav2", path: "/share/v2",
	},
}

// cloudAPI answers the listings of one month. The oracle is indexed by resource
// type once, because every request walks one type and nothing about the month
// changes while the run is up. The routers and ports are indexed out of the
// schedule once for the same reason (api_network.go).
type cloudAPI struct {
	clock    *Clock
	periodTo time.Time
	token    string
	byType   map[string][]OracleResource
	network  networkIndex
}

// NewCloudAPI serves a generated month as the OpenStack API a reconciliation
// sync reads. The clock is the run's own, so the inventory a listing answers
// with is the one the simulated month has reached, and a sync started half way
// through a month sees half a month.
//
// The routes are method-qualified, so a path no route claims and a method no
// route was registered with are both refused by the mux rather than by a
// handler that has to guess what was meant.
//
// The one token this API accepts is drawn per call: two runs of the simulator
// never share one, and a client holding the token of a run that has ended is
// told so rather than served the month that came after it. The gateway's route
// asks for its fixed access key instead, and a token is no credential there.
//
// The routers and ports, and what each floating IP is bound to, come from the
// schedule of the same month. A nil schedule serves a cloud without either, and
// every address unbound.
//
// It fails on an oracle whose servers name a flavor this world does not hold.
// That oracle was written by another build, and a server served without the
// dimensions of its flavor would be observed sizeless: the sync would book a
// correction for a resource nobody changed.
func NewCloudAPI(clock *Clock, oracle Oracle, schedule Schedule) (http.Handler, error) {
	api := &cloudAPI{
		clock:    clock,
		periodTo: oracle.PeriodTo.UTC(),
		token:    uuid.NewString(),
		byType:   make(map[string][]OracleResource),
		network:  newNetworkIndex(schedule),
	}
	for _, resource := range oracle.Resources {
		api.byType[resource.ResourceType] = append(api.byType[resource.ResourceType], resource)
		if !slices.Contains(serverTypes, resource.ResourceType) {
			continue
		}
		for _, interval := range resource.Intervals {
			name := sizeString(interval.Size, "flavor")
			if _, ok := flavorByName(name); !ok {
				return nil, fmt.Errorf("the oracle names the flavor %q that the world does not hold", name)
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v3/auth/tokens", api.issueToken)

	mux.HandleFunc("GET /compute/v2.1/{$}", api.authorized(serveVersions(computeVersions)))
	mux.HandleFunc("GET /image/{$}", api.authorized(serveVersions(imageVersions)))
	mux.HandleFunc("GET /network/{$}", api.authorized(serveVersions(networkVersions)))
	mux.HandleFunc("GET /load-balancer/{$}", api.authorized(serveVersions(loadBalancerVersions)))

	mux.HandleFunc("GET /compute/v2.1/servers/detail", api.authorized(api.serveServers))
	mux.HandleFunc("GET /compute/v2.1/flavors/detail", api.authorized(serveFlavors))
	mux.HandleFunc("GET /volume/v3/types", api.authorized(serveVolumeTypes))
	mux.HandleFunc("GET /volume/v3/volumes/detail",
		api.listing(typeVolume, "volumes", volumeDocument))
	mux.HandleFunc("GET /volume/v3/snapshots/detail",
		api.listing(typeVolumeSnapshot, "snapshots", snapshotDocument))
	mux.HandleFunc("GET /volume/v3/backups/detail",
		api.listing(typeVolumeBackup, "backups", backupDocument))
	mux.HandleFunc("GET /network/v2.0/floatingips",
		api.listing(typeFloatingIP, "floatingips", api.floatingIPDocument))
	mux.HandleFunc("GET /network/v2.0/routers", api.authorized(api.serveRouters))
	mux.HandleFunc("GET /network/v2.0/ports", api.authorized(api.servePorts))
	mux.HandleFunc("GET /image/v2/images", api.authorized(api.serveImages))
	mux.HandleFunc("GET /load-balancer/v2.0/lbaas/loadbalancers",
		api.listing(typeLoadBalancer, "loadbalancers", loadBalancerDocument))
	mux.HandleFunc("GET /share/v2/shares/detail", api.authorized(api.serveShares))
	mux.HandleFunc("GET /rgw/admin/bucket", signed(api.serveBuckets))

	return mux, nil
}

// issueToken answers the keystone v3 password request. The credentials are read
// out of the identity the request states rather than out of its scope: what a
// client asks to be scoped to is the one project this cloud has.
func (a *cloudAPI) issueToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Auth struct {
			Identity struct {
				Password struct {
					User struct {
						Name     string `json:"name"`
						Password string `json:"password"`
					} `json:"user"`
				} `json:"password"`
			} `json:"identity"`
		} `json:"auth"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, tokenBodyMax)).Decode(&body); err != nil {
		unauthorized(w, badCredentials)
		return
	}

	user := body.Auth.Identity.Password.User
	if user.Name != cloudUsername || user.Password != cloudPassword {
		unauthorized(w, badCredentials)
		return
	}

	w.Header().Set("X-Subject-Token", a.token)
	writeJSON(w, http.StatusCreated, tokenDocument(r.Host))
}

// tokenDocument is the token an authenticated client works from: what it may
// do, and the catalog every request after it is addressed from.
//
// The endpoint URLs are built from the Host header of the request that asked
// for the token rather than from an address the simulator was configured with.
// One handler then serves a pod reaching it under
// tally-openstack-simulator:8080, its alias on the kind network, and a test
// reaching it under an httptest address, and each reads a catalog pointing back
// at the address it used.
func tokenDocument(host string) map[string]any {
	catalog := make([]map[string]any, 0, len(cloudCatalog))
	for _, entry := range cloudCatalog {
		catalog = append(catalog, map[string]any{
			"id":   entry.id,
			"type": entry.serviceType,
			"name": entry.name,
			"endpoints": []map[string]any{{
				"id":        entry.endpointID,
				"interface": "public",
				"region":    cloudRegion,
				"region_id": cloudRegion,
				"url":       "http://" + host + entry.path,
			}},
		})
	}

	issued := time.Now().UTC()
	return map[string]any{"token": map[string]any{
		"methods":    []string{"password"},
		"expires_at": issued.Add(tokenLifetime).Format(tokenLayout),
		"issued_at":  issued.Format(tokenLayout),
		"audit_ids":  []string{"3T2dc1CGQxyJsHdDu1xkcw"},
		"user": map[string]any{
			"id":                  cloudUserID,
			"name":                cloudUsername,
			"password_expires_at": nil,
			"domain":              map[string]any{"id": "default", "name": "Default"},
		},
		"project": map[string]any{
			"id":     cloudProjectID,
			"name":   "service",
			"domain": map[string]any{"id": "default", "name": "Default"},
		},
		// The account reads every project of the cloud, which is the scope a
		// reconciliation sync refuses to run without.
		"roles":   []map[string]any{{"id": "7c1a4e6b3d2f5081ae8b1c4d6e9f0a52", "name": "admin"}},
		"catalog": catalog,
	}}
}

// authorized demands the token this run issued. Every route but the token
// request and the gateway's carries it, discovery included: a client
// authenticates once and then sends the token on everything, so a request
// without it is one that never authenticated here.
func (a *cloudAPI) authorized(handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth-Token") != a.token {
			unauthorized(w, badToken)
			return
		}
		handle(w, r)
	}
}

// signed demands an Authorization header that names the gateway's access key
// under AWS Signature Version 4. The signature itself is not verified, so a
// request signed with another secret is served as well.
//
// A real gateway answers an access key it does not know with InvalidAccessKeyId
// and a request without a credential with AccessDenied. This one answers both
// with AccessDenied.
func signed(handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), gatewayCredential) {
			writeJSONBody(w, http.StatusForbidden, accessDeniedBody)
			return
		}
		handle(w, r)
	}
}

// serveVersions answers with one of the fixed version documents.
func serveVersions(document string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSONBody(w, http.StatusOK, document)
	}
}

// listing answers one resource type's live inventory under the member name its
// service publishes it as.
func (a *cloudAPI) listing(resourceType, member string,
	document func(OracleResource, OracleInterval) map[string]any,
) http.HandlerFunc {
	return a.authorized(func(w http.ResponseWriter, _ *http.Request) {
		writeListing(w, member, a.documents(resourceType, a.effective(), document))
	})
}

// serveServers answers both listings nova publishes at one path. The deleted
// one is the request that carries deleted=true together with the window it asks
// about; everything else is the live listing, the admin-scope probe a run sends
// before it observes anything included. That probe asks for one server across
// every project, and a whole page answers it.
func (a *cloudAPI) serveServers(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	if asked := query.Get("changes-since"); asked != "" {
		since, err := time.Parse(time.RFC3339, asked)
		if err != nil {
			writeText(w, http.StatusBadRequest, badChangesSince)
			return
		}
		if query.Get("deleted") == "true" {
			writeListing(w, "servers", a.deletedServers(a.effective(), since))
			return
		}
	}

	at := a.effective()
	documents := []map[string]any{}
	for _, resourceType := range serverTypes {
		documents = append(documents, a.documents(resourceType, at, a.serverDocument)...)
	}
	writeListing(w, "servers", documents)
}

// serveImages answers both listings glance publishes at one path. The hidden
// one is the request whose os_hidden equals true ignoring case, the comparison
// glance makes, and it holds no image: no image of the world is hidden. Every
// other request is the live listing. The visibility a run asks for is not
// read, because every simulated image is private and the run's admin token is
// answered with all of them anyway.
func (a *cloudAPI) serveImages(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.URL.Query().Get("os_hidden"), "true") {
		writeListing(w, "images", []map[string]any{})
		return
	}
	writeListing(w, "images", a.documents(typeImage, a.effective(), imageDocument))
}

// serveShares answers both listings manila publishes at one path. The recycle
// bin is the request whose is_soft_deleted equals true ignoring case, and it
// holds no share: no share of the world is in the recycle bin. Every other
// request is the default listing.
func (a *cloudAPI) serveShares(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.URL.Query().Get("is_soft_deleted"), "true") {
		writeListing(w, "shares", []map[string]any{})
		return
	}
	writeListing(w, "shares", a.documents(typeShare, a.effective(), shareDocument))
}

// serveBuckets answers both requests the gateway's admin API takes at one path.
// Without a bucket it is the name listing, a bare array of the names of the
// buckets the cloud holds, and an empty one where it holds none. With the name of
// a bucket it is the document of that one. The stats a request asks for are not
// read: the gateway states the usage of a bucket it is asked for by name either
// way. A bucket that is not there yet and one that is already deleted are as
// unknown as one that never was.
func (a *cloudAPI) serveBuckets(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query().Get("bucket")
	at := a.effective()

	names := []string{}
	for _, resource := range a.byType[typeBucket] {
		interval, ok := liveAt(resource, at, a.periodTo)
		if !ok {
			continue
		}
		if resource.ResourceID == asked {
			writeJSON(w, http.StatusOK, bucketDocument(resource, interval))
			return
		}
		names = append(names, resource.ResourceID)
	}
	if asked != "" {
		writeJSONBody(w, http.StatusNotFound, noSuchBucketBody)
		return
	}
	writeJSON(w, http.StatusOK, names)
}

// serveFlavors answers the flavor catalog of the world: the five flavors every
// simulated instance runs on and the one the bare-metal servers do. A client
// reads it to learn which flavors are bare-metal ones, and where it could not
// negotiate the microversion that embeds a server's flavor.
func serveFlavors(w http.ResponseWriter, _ *http.Request) {
	documents := make([]map[string]any, 0, len(allFlavors))
	for _, held := range allFlavors {
		documents = append(documents, flavorDocument(held))
	}
	writeListing(w, "flavors", documents)
}

// serveVolumeTypes answers cinder's volume type listing: every type of the world
// under its fixed id. A sync stores the names it reads here. The simulated
// notifications carry the name already, so no event of a generated month is
// resolved by them.
func serveVolumeTypes(w http.ResponseWriter, _ *http.Request) {
	documents := make([]map[string]any, 0, len(volumeTypes))
	for _, name := range volumeTypes {
		documents = append(documents, volumeTypeDocument(name))
	}
	writeListing(w, "volume_types", documents)
}

// effective is the instant a listing is answered at: where the virtual clock
// stands, held at the end of the month. Every interval of the oracle ends
// inside the month, so a clock that has run past it would otherwise report a
// cloud that lost everything at once, and the resources that outlived the month
// are exactly the ones a drill compares after it.
func (a *cloudAPI) effective() time.Time {
	now := a.clock.Now().UTC()
	if now.After(a.periodTo) {
		return a.periodTo
	}
	return now
}

// documents is the listing of the resources of one type that exist at at.
func (a *cloudAPI) documents(resourceType string, at time.Time,
	document func(OracleResource, OracleInterval) map[string]any,
) []map[string]any {
	held := a.byType[resourceType]
	documents := make([]map[string]any, 0, len(held))
	for _, resource := range held {
		interval, ok := liveAt(resource, at, a.periodTo)
		if !ok {
			continue
		}
		documents = append(documents, document(resource, interval))
	}
	return documents
}

// deletedServers are the servers the month destroyed inside the window
// (since, at]: strictly after the bound the run carries, and no later than the
// instant the listing is answered at. A server deleted at the bound itself was
// reported by the run that set it.
func (a *cloudAPI) deletedServers(at, since time.Time) []map[string]any {
	documents := []map[string]any{}
	for _, resourceType := range serverTypes {
		for _, resource := range a.byType[resourceType] {
			gone, ok := deletedAt(resource, at, a.periodTo)
			if !ok || !gone.After(since) {
				continue
			}
			documents = append(documents, a.deletedServer(resource, gone))
		}
	}
	return documents
}

// liveAt is the interval a resource is in at the instant at, and false where it
// is in none: one whose first interval has not started yet, and one that is
// already gone.
//
// The intervals are half-open, so the one that holds at starts at or before it
// and ends after it. The end of the month is the exception: a resource whose
// last interval ends there outlived the month rather than being deleted at its
// last instant, and a clock standing on that instant still serves it.
func liveAt(resource OracleResource, at, periodTo time.Time) (OracleInterval, bool) {
	for _, interval := range resource.Intervals {
		if at.Before(interval.From) {
			continue
		}
		if at.Before(interval.To) || (at.Equal(interval.To) && at.Equal(periodTo)) {
			return interval, true
		}
	}
	return OracleInterval{}, false
}

// deletedAt is when a resource was deleted, as it stands at the instant at, and
// false for one that is still there or was never created. A last interval that
// ends before the month does is a resource the month deleted, and that end is
// when it happened.
func deletedAt(resource OracleResource, at, periodTo time.Time) (time.Time, bool) {
	if len(resource.Intervals) == 0 {
		return time.Time{}, false
	}
	end := resource.Intervals[len(resource.Intervals)-1].To
	if end.Before(periodTo) && !at.Before(end) {
		return end, true
	}
	return time.Time{}, false
}

// serverDocument is one live server as nova reports it. The state is the raw
// vm_state the collector's mapping normalizes, and the flavor is embedded the
// way microversion 2.47 reports it: the reader negotiates that microversion or
// a later one, so a server without the embedded flavor would send it to the
// catalog for something it already has. The extra specs of that flavor are what
// tells a bare-metal server from an instance; nothing else of the two differs.
//
// The created instant comes from the first interval rather than from the one
// the server is in now: a resize opens an interval of its own, and a server
// that reported the resize as its creation would be booked as created twice.
//
// The image is the one the size states. A size that states none is a server
// booted from a volume, which nova reports with an empty image, and every
// server names its root device, so the reader looks its root volume up in
// cinder. The volumes this fake serves are attached to nothing, so that lookup
// finds no image either, and the two sides agree.
func (a *cloudAPI) serverDocument(resource OracleResource, interval OracleInterval) map[string]any {
	held, _ := flavorByName(sizeString(interval.Size, "flavor"))
	created := resource.Intervals[0].From.UTC()
	var image any = ""
	if id := sizeString(interval.Size, "image_id"); id != "" {
		image = map[string]any{"id": id}
	}
	return map[string]any{
		"id":        resource.ResourceID,
		"name":      resource.ResourceID,
		"status":    "ACTIVE",
		"tenant_id": interval.ProjectID,
		"user_id":   cloudUserID,
		"created":   created.Format(time.RFC3339),
		"updated":   interval.From.UTC().Format(time.RFC3339),
		"hostId":    cloudHostID,
		// The status above is what an operator reads, and the vm_state below is
		// what a reader books, which is why a stopped server is served ACTIVE and
		// stopped at once: nova reports the two independently, and only the second
		// of them is metered.
		"OS-EXT-STS:task_state":            nil,
		"OS-EXT-STS:vm_state":              novaVMStates[interval.State],
		"OS-EXT-STS:power_state":           1,
		"OS-EXT-AZ:availability_zone":      availabilityZone,
		"OS-SRV-USG:launched_at":           created.Format(fractionalLayout),
		"OS-SRV-USG:terminated_at":         nil,
		"OS-EXT-SRV-ATTR:root_device_name": rootDeviceName,
		"flavor": map[string]any{
			"id":            held.flavorID,
			"original_name": held.name,
			"vcpus":         held.vcpus,
			"ram":           held.memoryMB,
			"disk":          held.rootGB,
			"ephemeral":     held.ephemeralGB,
			"swap":          0,
			"disabled":      false,
			"is_public":     true,
			"extra_specs":   extraSpecsDocument(held),
		},
		"image":           image,
		"addresses":       map[string]any{},
		"security_groups": []map[string]any{{"name": "default"}},
		"metadata":        map[string]any{},
	}
}

// deletedServer is one instance nova reports as destroyed. It carries the
// members of the server it was, so that a reader decoding one listing decodes
// the other, and the two the reader books it by: the key and the instant the
// month deleted it at.
func (a *cloudAPI) deletedServer(resource OracleResource, gone time.Time) map[string]any {
	document := a.serverDocument(resource, resource.Intervals[len(resource.Intervals)-1])
	document["status"] = "DELETED"
	document["OS-EXT-STS:vm_state"] = "deleted"
	document["OS-EXT-STS:power_state"] = 0
	document["OS-SRV-USG:terminated_at"] = gone.UTC().Format(fractionalLayout)
	return document
}

// extraSpecsDocument is the extra specs of a flavor as nova reports them to a
// credential that may read them: an empty object for a flavor without any.
// Nova leaves the member out for a credential that may not, which is what a null
// would read as.
func extraSpecsDocument(held flavor) map[string]string {
	if held.extraSpecs == nil {
		return map[string]string{}
	}
	return held.extraSpecs
}

// flavorDocument is one flavor as nova's catalog reports it: the memory in
// mebibytes and the two disks apart, which is the form the reader converts and
// sums itself, and the extra specs microversion 2.61 adds.
func flavorDocument(held flavor) map[string]any {
	return map[string]any{
		"id":                         held.flavorID,
		"name":                       held.name,
		"ram":                        held.memoryMB,
		"disk":                       held.rootGB,
		"vcpus":                      held.vcpus,
		"swap":                       "",
		"rxtx_factor":                1,
		"OS-FLV-EXT-DATA:ephemeral":  held.ephemeralGB,
		"OS-FLV-DISABLED:disabled":   false,
		"os-flavor-access:is_public": true,
		"description":                nil,
		"extra_specs":                extraSpecsDocument(held),
	}
}

// volumeTypeDocument is one volume type as cinder's listing reports it to an
// admin: a public type without a description, a QoS spec or extra specs.
func volumeTypeDocument(name string) map[string]any {
	return map[string]any{
		"id":                              volumeTypeIDs[name],
		"name":                            name,
		"description":                     nil,
		"is_public":                       true,
		"os-volume-type-access:is_public": true,
		"qos_specs_id":                    nil,
		"extra_specs":                     map[string]any{},
	}
}

// volumeDocument is one volume as cinder reports it. The state the oracle books
// is cinder's own word for it, so it is served as it stands.
func volumeDocument(resource OracleResource, interval OracleInterval) map[string]any {
	return map[string]any{
		"id":                           resource.ResourceID,
		"name":                         resource.ResourceID,
		"description":                  nil,
		"status":                       interval.State,
		"size":                         sizeInt(interval.Size, "size_gb"),
		"volume_type":                  sizeString(interval.Size, "type"),
		"bootable":                     "false",
		"encrypted":                    false,
		"multiattach":                  false,
		"availability_zone":            availabilityZone,
		"created_at":                   resource.Intervals[0].From.UTC().Format(fractionalLayout),
		"updated_at":                   interval.From.UTC().Format(fractionalLayout),
		"os-vol-tenant-attr:tenant_id": interval.ProjectID,
		"os-vol-host-attr:host":        volumeHost,
		"user_id":                      cloudUserID,
		"attachments":                  []map[string]any{},
		"metadata":                     map[string]any{},
	}
}

// snapshotDocument is one volume snapshot as cinder's detail listing reports it,
// with its project under the extended attribute only that listing carries. The
// oracle keeps no volume of a copy, so the snapshot names itself as its volume.
func snapshotDocument(resource OracleResource, interval OracleInterval) map[string]any {
	return map[string]any{
		"id":          resource.ResourceID,
		"name":        resource.ResourceID,
		"description": nil,
		"status":      interval.State,
		"size":        sizeInt(interval.Size, "size_gb"),
		"volume_id":   resource.ResourceID,
		"created_at":  resource.Intervals[0].From.UTC().Format(fractionalLayout),
		"updated_at":  interval.From.UTC().Format(fractionalLayout),
		"metadata":    map[string]any{},
		"os-extended-snapshot-attributes:project_id": interval.ProjectID,
	}
}

// backupDocument is one volume backup as cinder's detail listing reports it at
// the microversion that names a backup's project. Whether it is incremental is
// the type the oracle books it under.
func backupDocument(resource OracleResource, interval OracleInterval) map[string]any {
	return map[string]any{
		"id":                                resource.ResourceID,
		"name":                              resource.ResourceID,
		"description":                       nil,
		"status":                            interval.State,
		"size":                              sizeInt(interval.Size, "size_gb"),
		"volume_id":                         resource.ResourceID,
		"is_incremental":                    sizeString(interval.Size, "type") == "incremental",
		"has_dependent_backups":             false,
		"availability_zone":                 availabilityZone,
		"created_at":                        resource.Intervals[0].From.UTC().Format(fractionalLayout),
		"updated_at":                        interval.From.UTC().Format(fractionalLayout),
		"os-backup-project-attr:project_id": interval.ProjectID,
	}
}

// shareDocument is one file share as manila's detail listing reports it at the
// microversion that lists the recycle bin: the share type by id and by name,
// and the share's own place outside the recycle bin. Manila's share view names
// no updated_at, so neither does this one.
func shareDocument(resource OracleResource, interval OracleInterval) map[string]any {
	shareType := sizeString(interval.Size, "type")
	return map[string]any{
		"id":                         resource.ResourceID,
		"name":                       resource.ResourceID,
		"description":                nil,
		"status":                     interval.State,
		"size":                       sizeInt(interval.Size, "size_gb"),
		"share_proto":                shareProto,
		"share_type":                 shareTypeIDs[shareType],
		"share_type_name":            shareType,
		"project_id":                 interval.ProjectID,
		"user_id":                    cloudUserID,
		"availability_zone":          availabilityZone,
		"is_public":                  false,
		"is_soft_deleted":            false,
		"scheduled_to_be_deleted_at": nil,
		"snapshot_id":                nil,
		"task_state":                 nil,
		"has_replicas":               false,
		"metadata":                   map[string]any{},
		"created_at":                 resource.Intervals[0].From.UTC().Format(fractionalLayout),
	}
}

// floatingIPDocument is one address as neutron reports it. The oracle keeps no
// addresses, because the one thing an address is billed by is which protocol it
// is an address of, so every one of them is served from the range no deployment
// routes. Neutron names the owner twice and both members carry it. The port,
// the fixed address and the router are the ones the address was created with,
// which is a load balancer's VIP for the address of one and nothing otherwise.
func (a *cloudAPI) floatingIPDocument(resource OracleResource, interval OracleInterval) map[string]any {
	binding := a.network.bindings[resource.ResourceID]
	return map[string]any{
		"id":                  resource.ResourceID,
		"status":              "ACTIVE",
		"floating_ip_address": cloudAddress,
		"floating_network_id": cloudNetworkID,
		"fixed_ip_address":    binding.fixedAddress,
		"port_id":             binding.portID,
		"router_id":           binding.routerID,
		"project_id":          interval.ProjectID,
		"tenant_id":           interval.ProjectID,
		"created_at":          resource.Intervals[0].From.UTC().Format(zonelessLayout),
		"updated_at":          interval.From.UTC().Format(zonelessLayout),
		"revision_number":     1,
		"description":         "",
		"tags":                []string{},
	}
}

// imageDocument is one image as glance reports it. Glance reports bytes where
// the size states gibibytes, and the multiplication is exact: every image of a
// month is a whole number of quarter gibibytes, and the decimal it goes through
// carries the digits a float would have lost. The name is the one the size
// states, and glance lists the properties of an image as members of its own,
// the release among them, so the two the size states are served that way.
func imageDocument(resource OracleResource, interval OracleInterval) map[string]any {
	bytes := sizeDecimal(interval.Size, "size_gb").Mul(bytesPerGibibyte).IntPart()
	document := map[string]any{
		"id":               resource.ResourceID,
		"name":             sizeString(interval.Size, "name"),
		"status":           "active",
		"visibility":       imageVisibility,
		"owner":            interval.ProjectID,
		"size":             bytes,
		"virtual_size":     bytes * imageVirtualSizeFactor,
		"checksum":         strings.ReplaceAll(resource.ResourceID, "-", ""),
		"container_format": imageContainerFormat,
		"disk_format":      imageDiskFormat,
		"min_disk":         imageMinDiskGB,
		"min_ram":          imageMinRAMMB,
		"protected":        false,
		"os_hidden":        false,
		"created_at":       resource.Intervals[0].From.UTC().Format(time.RFC3339),
		"updated_at":       interval.From.UTC().Format(time.RFC3339),
		"file":             "/v2/images/" + resource.ResourceID + "/file",
		"schema":           "/v2/schemas/image",
		"tags":             []string{},
	}
	for _, member := range []string{"os_distro", "os_version"} {
		if value := sizeString(interval.Size, member); value != "" {
			document[member] = value
		}
	}
	return document
}

// bucketDocument is one bucket as the gateway's admin API reports it. The name it
// is listed under is its tenant and its own name, and the document states the
// two apart. The owner is the gateway user of a keystone project on a gateway
// that gives every project a tenant of its own, and such a user names the
// project twice. The usage states the bytes stored per category of objects. All
// a project of this world stored is in rgw.main, which an emptied bucket states
// at 0. The multiplication is exact for the reason it is in imageDocument.
func bucketDocument(resource OracleResource, interval OracleInterval) map[string]any {
	tenant, name, _ := strings.Cut(resource.ResourceID, "/")
	return map[string]any{
		"bucket": name,
		"tenant": tenant,
		"owner":  interval.ProjectID + "$" + interval.ProjectID,
		"usage": map[string]any{
			"rgw.main": map[string]any{
				"size": sizeDecimal(interval.Size, "size_gb").Mul(bytesPerGibibyte).IntPart(),
			},
		},
	}
}

// loadBalancerDocument is one load balancer as octavia reports it.
func loadBalancerDocument(resource OracleResource, interval OracleInterval) map[string]any {
	return map[string]any{
		"id":                  resource.ResourceID,
		"name":                resource.ResourceID,
		"description":         "",
		"provisioning_status": "ACTIVE",
		"operating_status":    "ONLINE",
		"admin_state_up":      true,
		"project_id":          interval.ProjectID,
		"vip_address":         cloudAddress,
		"vip_network_id":      cloudNetworkID,
		"vip_subnet_id":       cloudSubnetID,
		"vip_port_id":         cloudPortID,
		"provider":            "amphora",
		"availability_zone":   nil,
		"flavor_id":           nil,
		"created_at":          resource.Intervals[0].From.UTC().Format(zonelessLayout),
		"updated_at":          interval.From.UTC().Format(zonelessLayout),
		"listeners":           attachedTo(resource.ResourceID, "listener", sizeInt(interval.Size, "listeners")),
		"pools":               attachedTo(resource.ResourceID, "pool", sizeInt(interval.Size, "pools")),
		"tags":                []string{},
	}
}

// attachedTo are the listeners or the pools a load balancer holds. Octavia
// reports each of them as an object with an id, and the size states how many
// there are rather than which, so an id built from the balancer's own is as
// much as either has to carry: what a balancer is billed by is the two counts.
func attachedTo(balancer, kind string, count int) []map[string]any {
	attached := make([]map[string]any, 0, count)
	for n := 1; n <= count; n++ {
		attached = append(attached, map[string]any{"id": fmt.Sprintf("%s-%s-%d", balancer, kind, n)})
	}
	return attached
}

// sizeString reads one named member of a size object, and the empty string
// where the size holds none.
func sizeString(size map[string]any, member string) string {
	value, _ := size[member].(string)
	return value
}

// sizeInt reads one whole number of a size object.
func sizeInt(size map[string]any, member string) int {
	return int(sizeDecimal(size, member).IntPart())
}

// sizeDecimal reads one number of a size object. Every number a size builder
// writes is a json.Number, and an oracle read back under UseNumber carries the
// same, so a member of another type is one no generator of this world wrote and
// counts as nothing.
func sizeDecimal(size map[string]any, member string) decimal.Decimal {
	number, ok := size[member].(json.Number)
	if !ok {
		return decimal.Zero
	}
	value, err := decimal.NewFromString(string(number))
	if err != nil {
		return decimal.Zero
	}
	return value
}

// writeListing answers one listing. Every one of them fits in a single page and
// carries no link to a next: a generated month holds a few hundred resources,
// and a fake that paginated would test a client's pagination against itself
// rather than the month.
func writeListing(w http.ResponseWriter, member string, documents []map[string]any) {
	writeJSON(w, http.StatusOK, map[string]any{member: documents})
}

// writeJSON answers with a document this API built.
func writeJSON(w http.ResponseWriter, status int, document any) {
	encoded, err := json.Marshal(document)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "the document could not be encoded")
		return
	}
	writeJSONBody(w, status, string(encoded))
}

// writeJSONBody answers with a document that is already written out, which the
// version documents and the refusals are.
func writeJSONBody(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// unauthorized refuses a request that did not authenticate, naming which of the
// two credentials it was.
func unauthorized(w http.ResponseWriter, message string) {
	writeJSONBody(w, http.StatusUnauthorized, fmt.Sprintf(unauthorizedBody, message))
}
