package simulator

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/b42labs/tally/internal/providers/openstack"
	"github.com/b42labs/tally/internal/reporting/reconciliation"
	"github.com/b42labs/tally/internal/reporting/reconciliation/adapters"
)

// The round trip of the two halves a drill is made of. The fake API serves a
// generated month, and the reconciliation adapter of the Reporting API reads it
// back over the wire, through the clouds.yaml every other OpenStack client
// reads. What the two have to agree on is one statement: a resource nothing
// drifted on is observed exactly as the oracle's interval states it, down to
// the size object, so the corrections a told sync writes are the ones the fault
// switches earned and nothing else. An observation that disagreed here would
// have the drill report drift the engine never caused.
//
// The adapter is the real one, and this is the only direction the import runs
// in: a test of the simulator reads the Reporting API's adapter, and nothing in
// the Reporting API knows the simulator exists.
//
// Nothing here is fixed by hand. The month is generated, the resources are
// whatever the seed drew, and the assertions hold every one of them against the
// oracle, so a listing that lost a member or a conversion that lost a digit
// fails on the resources it touched rather than on the ones a fixture happened
// to name.

// syncWindow is how far back the run asks the cloud for the instances it
// destroyed. It stays inside the day the adapter clamps such a window to
// (maxDeletedWindow in adapters/openstack.go): a longer one is cut to that day,
// the deletes before the cut are never asked for, and this test would be about
// the clamp rather than about the round trip.
const syncWindow = 12 * time.Hour

// enumeration is what one run of the adapter made of the month: the resources
// it observed, the errors it reported instead, and how often it asked for the
// flavor catalog.
type enumeration struct {
	resources      []reconciliation.ObservedResource
	errs           []error
	flavorListings int
}

// partition splits what a run observed into the resources the cloud holds and
// the ones it reported as deleted, each keyed the way the oracle keys a
// resource. The two halves are asserted on separately, because a deleted
// resource is reported by its key and the instant alone: what it was, how big
// it was and who owned it is what the projection row already holds.
func partition(observed []reconciliation.ObservedResource,
) (live, gone map[resourceKey]reconciliation.ObservedResource) {
	live = make(map[resourceKey]reconciliation.ObservedResource)
	gone = make(map[resourceKey]reconciliation.ObservedResource)
	for _, resource := range observed {
		key := resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}
		if resource.DeletedAt != nil {
			gone[key] = resource
			continue
		}
		live[key] = resource
	}
	return live, gone
}

// syncMonth is the month both round trips read. pre-existing puts resources
// into it that were there before it began, whose create no collector of the
// month can have recorded, and held-back keeps transitions off the bus, which
// is the drift a drill's sync is there to correct. missing-create is not among
// them: it excludes pre-existing (ParseFaults), and what this test reads is the
// created instant of a pre-existing resource.
func syncMonth(t *testing.T) Month {
	t.Helper()

	faults, err := ParseFaults([]string{FaultPreExisting, FaultHeldBack})
	if err != nil {
		t.Fatalf("ParseFaults() error = %v, want nil", err)
	}
	return faultyMonth(t, 1, faults)
}

// observeMonth serves the oracle at the instant at and runs the real adapter
// against it. The clock is frozen there, so the inventory a listing answers
// with is the one of at however long the run takes.
func observeMonth(t *testing.T, oracle Oracle, at, since time.Time) enumeration {
	t.Helper()

	api, err := NewCloudAPI(NewClock(at, 0, time.Now), oracle, nil)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}

	var flavorListings atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == flavorsPath {
			flavorListings.Add(1)
		}
		api.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	var run enumeration
	stream := adapters.NewOpenStack(slog.New(slog.DiscardHandler)).ListResources(t.Context(),
		map[string]any{
			"os_cloud": testCloud, "include_octavia": true, "include_manila": true,
			"include_baremetal": true, "include_rgw": true,
		},
		&since, at)
	for resource, err := range stream {
		if err != nil {
			run.errs = append(run.errs, err)
			continue
		}
		run.resources = append(run.resources, resource)
	}
	run.flavorListings = int(flavorListings.Load())
	return run
}

// writeSyncCloudsYAML points the process at a clouds.yaml that authenticates
// against the fake API, with the credentials the simulated keystone accepts and
// the key pair of the gateway beside them. OS_CLIENT_CONFIG_FILE makes the
// written file the only search location, so the adapter runs its production
// lookup and still cannot reach a developer's real clouds.yaml.
//
// The other OS_* variables are emptied for the same reason: they override the
// file, and a shell that has them set from a real cloud would otherwise decide
// what the test authenticates as.
//
// Setting the environment is process-wide, which is why neither test here runs
// in parallel.
func writeSyncCloudsYAML(t *testing.T, serverURL string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "clouds.yaml")
	content := fmt.Sprintf(`clouds:
  %s:
    auth:
      auth_url: %s/v3
      username: %s
      password: %s
      project_id: %s
      user_domain_name: Default
    region_name: %s
    interface: public
    rgw_admin:
      endpoint: %s/rgw/admin
      access_key: %s
      secret_key: %s
`, testCloud, serverURL, cloudUsername, cloudPassword, cloudProjectID, cloudRegion,
		serverURL, gatewayAccessKey, gatewaySecretKey)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	t.Setenv("OS_CLIENT_CONFIG_FILE", path)
	for _, name := range []string{"OS_CACERT", "OS_CERT", "OS_INTERFACE", "OS_KEY", "OS_REGION_NAME"} {
		t.Setenv(name, "")
	}
}

// statedAt is the interval the oracle states a resource was in at at, and false
// where it states none: one whose first interval has not started yet, and one
// whose last interval has ended. The intervals are half-open.
//
// The oracle is read here rather than through the API's own liveAt, so that the
// two sides of the round trip stay two statements: a fake that read its
// inventory out of the wrong end of an interval would otherwise be held against
// its own reading.
func statedAt(resource OracleResource, at time.Time) (OracleInterval, bool) {
	for _, interval := range resource.Intervals {
		if !at.Before(interval.From) && at.Before(interval.To) {
			return interval, true
		}
	}
	return OracleInterval{}, false
}

// endedBy is when the oracle states a resource was deleted, as that stands at
// at, and false for one that is still there or was never created. A last
// interval that ends before the month does is a delete; one that ends with the
// month is a resource that outlived it.
func endedBy(resource OracleResource, at, periodTo time.Time) (time.Time, bool) {
	end := resource.Intervals[len(resource.Intervals)-1].To
	if end.Before(periodTo) && !at.Before(end) {
		return end, true
	}
	return time.Time{}, false
}

// sizeText renders a size object the way the projection stores and the diff
// compares one: as the JSON document it is marshaled to. That is the comparison
// the sync runs (sameSize in reconciliation/sync.go), and it is the one that
// matters here: the adapter builds a count as a Go int where the oracle holds a
// json.Number, and the two are one size rather than drift, while a quarter
// gibibyte that took a detour through a float would read differently.
func sizeText(t *testing.T, size map[string]any) string {
	t.Helper()

	if size == nil {
		return "none"
	}
	encoded, err := json.Marshal(size)
	if err != nil {
		t.Fatalf("Marshal(%#v): %v", size, err)
	}
	return string(encoded)
}

// observedAsStated holds the observation of one resource the oracle states live
// at at to the interval it states there: the resource is observed, with the
// oracle's state, project and size.
func observedAsStated(t *testing.T, live map[resourceKey]reconciliation.ObservedResource,
	key resourceKey, interval OracleInterval, at time.Time,
) {
	t.Helper()

	observed, ok := live[key]
	if !ok {
		t.Errorf("%s %s is not observed, and the oracle states it live at %s",
			key.resourceType, key.resourceID, instantText(at))
		return
	}
	if observed.State != interval.State {
		t.Errorf("%s %s is observed as %q, want the %q the oracle states",
			key.resourceType, key.resourceID, observed.State, interval.State)
	}
	if observed.ProjectID != interval.ProjectID {
		t.Errorf("%s %s is observed under the project %q, want the %q the oracle states",
			key.resourceType, key.resourceID, observed.ProjectID, interval.ProjectID)
	}
	if got, want := sizeText(t, observed.Size), sizeText(t, interval.Size); got != want {
		t.Errorf("%s %s is observed as %s, want the %s the oracle states",
			key.resourceType, key.resourceID, got, want)
	}
}

// TestFakeAPIObservesThroughTheRealAdapterWhatTheOracleStates is the whole of
// what the fake API is for. Every resource the oracle states at the instant the
// clock stands at is observed once, with the state, the project and the size
// the oracle states, and nothing else is observed at all.
func TestFakeAPIObservesThroughTheRealAdapterWhatTheOracleStates(t *testing.T) {
	oracle := syncMonth(t).Oracle
	// Twenty days into the month, so that the cloud holds what it holds because
	// of the intervals rather than because the month has barely started.
	at := oracle.PeriodFrom.AddDate(0, 0, 20)
	since := at.Add(-syncWindow)

	statedLive := make(map[resourceKey]OracleInterval)
	statedGone := make(map[resourceKey]time.Time)
	var alreadyGone, notYetCreated int
	for _, resource := range oracle.Resources {
		key := resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}
		if interval, ok := statedAt(resource, at); ok {
			statedLive[key] = interval
			continue
		}
		end, deleted := endedBy(resource, at, oracle.PeriodTo)
		if !deleted {
			notYetCreated++
			continue
		}
		alreadyGone++
		// Of the nine listings a run reads, nova's is the one that names its
		// deletions, and it names the ones inside the window the run carries, so
		// the servers of that window are the whole of what a run observes as
		// deleted. The entry of a deleted server carries no flavor the adapter
		// reads, so each is reported under both types a server has.
		if slices.Contains(serverTypes, key.resourceType) && end.After(since) {
			for _, resourceType := range serverTypes {
				statedGone[resourceKey{resourceType: resourceType, resourceID: key.resourceID}] = end
			}
		}
	}

	// What the instant has to be worth asserting at. A month whose resources
	// were all still to come, or all already gone, would pass every assertion
	// below while proving nothing about either.
	switch {
	case len(statedLive) == 0:
		t.Fatalf("the oracle holds nothing at %s, so there is nothing to observe", instantText(at))
	case alreadyGone == 0:
		t.Fatalf("the oracle deletes nothing before %s, so nothing holds the cloud to "+
			"leaving out what is gone", instantText(at))
	case notYetCreated == 0:
		t.Fatalf("the oracle creates nothing after %s, so nothing holds the cloud to "+
			"leaving out what has not happened yet", instantText(at))
	case len(statedGone) == 0:
		t.Fatalf("the oracle deletes no instance inside %s, so nothing holds the deleted "+
			"listing to the window", boundsText(since, at))
	}

	run := observeMonth(t, oracle, at, since)
	if len(run.errs) != 0 {
		t.Fatalf("the enumeration reported %v, want no error", run.errs)
	}

	// A resource observed twice would be one key here, which is what the count
	// catches: the diff books one of the two observations, and nothing would say
	// the other one arrived.
	live, gone := partition(run.resources)
	if observed := len(live) + len(gone); observed != len(run.resources) {
		t.Errorf("the run observed %d resources under %d keys, want each of them once",
			len(run.resources), observed)
	}

	for key, interval := range statedLive {
		observedAsStated(t, live, key, interval, at)
	}
	for key := range live {
		if _, ok := statedLive[key]; !ok {
			t.Errorf("%s %s is observed, and the oracle states no interval of it that holds %s",
				key.resourceType, key.resourceID, instantText(at))
		}
	}

	// A delete the platform named is the one correction a sync can date at the
	// instant it happened, so the instants are held to the oracle's own rather
	// than to the window alone.
	for key, end := range statedGone {
		observed, ok := gone[key]
		if !ok {
			t.Errorf("%s %s is not observed as deleted, and the oracle deletes it at %s, "+
				"inside %s", key.resourceType, key.resourceID, instantText(end), boundsText(since, at))
			continue
		}
		if !observed.DeletedAt.Equal(end) {
			t.Errorf("%s %s is observed as deleted at %s, want the %s the oracle states",
				key.resourceType, key.resourceID, instantText(*observed.DeletedAt), instantText(end))
		}
	}
	for key, observed := range gone {
		if _, ok := statedGone[key]; !ok {
			t.Errorf("%s %s is observed as deleted at %s, and the oracle states no delete of it "+
				"inside %s", key.resourceType, key.resourceID,
				instantText(*observed.DeletedAt), boundsText(since, at))
		}
	}

	// A resource that was there before the month began is observed as created at
	// the month's first instant, which is what lets a told sync date the create
	// nobody published rather than book it at poll time. One the month has since
	// deleted carries no observation to read that instant off, so the ones the
	// cloud still holds are what this is asserted over.
	var preExisting int
	for _, resource := range oracle.Resources {
		key := resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}
		observed, ok := live[key]
		if !ok || !slices.Contains(resource.Faults, FaultPreExisting) {
			continue
		}
		preExisting++
		if !resource.Intervals[0].From.Equal(oracle.PeriodFrom) {
			t.Errorf("the oracle starts the pre-existing %s %s at %s, want the month's first "+
				"instant %s", key.resourceType, key.resourceID,
				instantText(resource.Intervals[0].From), instantText(oracle.PeriodFrom))
		}
		if observed.CreatedAt == nil {
			t.Errorf("%s %s is observed without a created instant, which is what a missed "+
				"create is dated by", key.resourceType, key.resourceID)
			continue
		}
		if !observed.CreatedAt.Equal(oracle.PeriodFrom) {
			t.Errorf("the pre-existing %s %s is observed as created at %s, want the month's "+
				"first instant %s", key.resourceType, key.resourceID,
				instantText(*observed.CreatedAt), instantText(oracle.PeriodFrom))
		}
	}
	if preExisting == 0 {
		t.Error("the month holds no resource the pre-existing switch put before it, " +
			"so nothing holds an observed create to the month's first instant")
	}

	// The flavor catalog is the fallback of a reader that could not negotiate
	// the microversion which embeds a server's flavor. A run that read it
	// negotiated nothing, and an instance on a flavor the catalog left out would
	// then be observed without a size.
	if run.flavorListings != 0 {
		t.Errorf("the run read the flavor catalog %d times, want none: the microversion the "+
			"adapter negotiates carries a server's flavor in the server", run.flavorListings)
	}
}

// TestFakeAPIObservesTheCopiesThroughTheRealAdapter holds the snapshots and the
// backups to the oracle ten days into the month, where a snapshot, a full
// backup and an incremental one all stand. Twenty days in, where the test above
// looks, the cloud holds full backups alone. A copy observed with another state,
// project or size than the oracle states is one every sync would book an update
// of.
func TestFakeAPIObservesTheCopiesThroughTheRealAdapter(t *testing.T) {
	oracle := syncMonth(t).Oracle
	at := oracle.PeriodFrom.AddDate(0, 0, 10)

	run := observeMonth(t, oracle, at, at.Add(-syncWindow))
	if len(run.errs) != 0 {
		t.Fatalf("the enumeration reported %v, want no error", run.errs)
	}
	live, _ := partition(run.resources)

	isCopy := func(resourceType string) bool {
		return resourceType == typeVolumeSnapshot || resourceType == typeVolumeBackup
	}
	stated := make(map[resourceKey]bool)
	kinds := make(map[string]int)
	for _, resource := range oracle.Resources {
		if !isCopy(resource.ResourceType) {
			continue
		}
		interval, ok := statedAt(resource, at)
		if !ok {
			continue
		}
		key := resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}
		stated[key] = true
		kind := resource.ResourceType
		if backupType := sizeString(interval.Size, "type"); backupType != "" {
			kind = backupType + " " + kind
		}
		kinds[kind]++
		observedAsStated(t, live, key, interval, at)
	}
	for key := range live {
		if isCopy(key.resourceType) && !stated[key] {
			t.Errorf("%s %s is observed, and the oracle states no interval of it that holds %s",
				key.resourceType, key.resourceID, instantText(at))
		}
	}

	// A kind nothing of stands at the instant is a kind none of the above holds
	// to the oracle, and the case would pass without it.
	for _, kind := range []string{typeVolumeSnapshot, "full " + typeVolumeBackup, "incremental " + typeVolumeBackup} {
		if kinds[kind] == 0 {
			t.Errorf("the oracle states no %s live at %s, so nothing holds the fake API to it",
				kind, instantText(at))
		}
	}
}

// TestFakeAPIObservesNothingThroughTheRealAdapterBeforeTheMonthBegins covers
// the cloud that holds nothing yet. Every interval of an oracle starts inside
// the month, so a clock standing before it stands before every one of them, and
// an empty cloud has to read as an empty cloud rather than as a failure: a sync
// that took it for one would leave every row of the projection alone.
func TestFakeAPIObservesNothingThroughTheRealAdapterBeforeTheMonthBegins(t *testing.T) {
	oracle := syncMonth(t).Oracle
	at := oracle.PeriodFrom.Add(-time.Hour)

	run := observeMonth(t, oracle, at, at.Add(-syncWindow))
	if len(run.errs) != 0 {
		t.Fatalf("the enumeration reported %v, want no error", run.errs)
	}
	for _, observed := range run.resources {
		t.Errorf("%s %s is observed at %s, an hour before the month the oracle states begins",
			observed.ResourceType, observed.ResourceID, instantText(at))
	}
}

// TestFakeAPIReportsTheCountsNoNotificationCarried covers the one path a load
// balancer's listeners and pools reach Tally on. No notification of the month
// names them, so the collector books a balancer at the zero counts of its
// create, while the fake API, read through the real adapter, reports the counts
// the oracle states. That observation is what a sync books as a sync.update.
func TestFakeAPIReportsTheCountsNoNotificationCarried(t *testing.T) {
	month := syncMonth(t)
	at := month.Oracle.PeriodFrom.AddDate(0, 0, 20)

	run := observeMonth(t, month.Oracle, at, at.Add(-syncWindow))
	if len(run.errs) != 0 {
		t.Fatalf("the enumeration reported %v, want no error", run.errs)
	}
	live, _ := partition(run.resources)

	published := make(map[string][]Transition)
	for _, transition := range month.Schedule.Billable() {
		if !transition.At.After(at) {
			published[transition.ResourceID] = append(published[transition.ResourceID], transition)
		}
	}

	checked := 0
	for _, resource := range month.Oracle.Resources {
		if resource.ResourceType != typeLoadBalancer {
			continue
		}
		interval, ok := statedAt(resource, at)
		if !ok || sizeInt(interval.Size, "listeners") == 0 {
			continue
		}
		checked++

		observed, ok := live[resourceKey{resourceType: resource.ResourceType, resourceID: resource.ResourceID}]
		if !ok {
			t.Errorf("load balancer %s is not observed, and the oracle states it live at %s",
				resource.ResourceID, instantText(at))
			continue
		}
		for _, member := range []string{"listeners", "pools"} {
			if got, want := fmt.Sprint(observed.Size[member]), fmt.Sprint(interval.Size[member]); got != want {
				t.Errorf("load balancer %s is observed with %s = %s, want the %s the oracle states",
					resource.ResourceID, member, got, want)
			}
		}

		for _, transition := range published[resource.ResourceID] {
			mapped, ok := openstack.MapNotification(parse(t, render(t, transition)), testCloud)
			if !ok {
				t.Fatalf("the mapping records nothing for %s at %s, want an event per billable transition",
					transition.EventType, instantText(transition.At))
			}
			size := mapped.Payload.Size
			if size == nil {
				continue
			}
			if fmt.Sprint(size["listeners"]) != "0" || fmt.Sprint(size["pools"]) != "0" {
				t.Errorf("%s of load balancer %s books the size %v, want none or zero of both: "+
					"no octavia notification names a listener or a pool", transition.EventType,
					resource.ResourceID, size)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("the oracle states no load balancer with a listener at %s, so nothing holds the "+
			"fake API to the counts no notification carried", instantText(at))
	}
}

func TestFakeAPINamesTheVolumeTypesThroughTheRealAdapter(t *testing.T) {
	api, err := NewCloudAPI(NewClock(cloudDay(1), 0, time.Now), syncMonth(t).Oracle, nil)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	namer, ok := adapters.NewOpenStack(slog.New(slog.DiscardHandler)).(reconciliation.SizeNamer)
	if !ok {
		t.Fatal("the OpenStack adapter names no size values, want it to name the volume types")
	}
	names, err := namer.SizeNames(t.Context(), map[string]any{"os_cloud": testCloud})
	if err != nil {
		t.Fatalf("SizeNames() error = %v, want nil", err)
	}

	// Each name is stored under the id the world fixes for it, so a sync of a
	// simulated cloud stores the same three rows whichever month it reads.
	var got []string
	for value, name := range names {
		want := reconciliation.SizeValue{ResourceType: "volume", Member: "type", Value: volumeTypeIDs[name]}
		if value != want {
			t.Errorf("SizeNames() names %q under %+v, want %+v", name, value, want)
		}
		got = append(got, name)
	}
	slices.Sort(got)
	if want := []string{"hdd", "ssd", "standard"}; !slices.Equal(got, want) {
		t.Errorf("SizeNames() names %v, want %v", got, want)
	}
}

// TestFakeAPIObservesABareMetalServerThroughTheRealAdapter follows the servers
// of one project's month at three instants: both live, the kept one powered off,
// and the scrapped one deleted. Each is observed as a baremetal_server with the
// size the oracle states, the type member included, which is what a sync books
// the correction of an instance the bus announced from.
func TestFakeAPIObservesABareMetalServerThroughTheRealAdapter(t *testing.T) {
	oracle := syncMonth(t).Oracle

	var kept, scrapped OracleResource
	for _, resource := range oracle.Resources {
		if resource.ResourceType != typeBareMetalServer {
			continue
		}
		if len(resource.Intervals) == 3 {
			kept = resource
			continue
		}
		scrapped = resource
	}
	if len(kept.Intervals) != 3 || len(scrapped.Intervals) != 1 {
		t.Fatalf("the oracle states the servers over %d and %d intervals, want the kept one over the "+
			"three its power cycle splits it into and the scrapped one over one",
			len(kept.Intervals), len(scrapped.Intervals))
	}

	for _, tc := range []struct {
		name  string
		at    time.Time
		state string
	}{
		{name: "both live", at: oracle.PeriodFrom.AddDate(0, 0, 10), state: stateActive},
		{name: "the kept one powered off", at: kept.Intervals[1].From.Add(time.Minute), state: stateShutoff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := observeMonth(t, oracle, tc.at, tc.at.Add(-syncWindow))
			if len(run.errs) != 0 {
				t.Fatalf("the enumeration reported %v, want no error", run.errs)
			}
			live, _ := partition(run.resources)

			for _, server := range []OracleResource{kept, scrapped} {
				key := resourceKey{resourceType: typeBareMetalServer, resourceID: server.ResourceID}
				interval, ok := statedAt(server, tc.at)
				if !ok {
					t.Fatalf("the oracle states no interval of %s at %s", server.ResourceID, instantText(tc.at))
				}
				observedAsStated(t, live, key, interval, tc.at)
				if got := live[key].Size["type"]; got != bareMetalFlavor.name {
					t.Errorf("%s is observed with type = %v, want %q", server.ResourceID, got, bareMetalFlavor.name)
				}
				key.resourceType = typeInstance
				if observed, ok := live[key]; ok {
					t.Errorf("%s is observed as an instance as well, %+v, want one type", server.ResourceID, observed)
				}
			}
			key := resourceKey{resourceType: typeBareMetalServer, resourceID: kept.ResourceID}
			if got := live[key].State; got != tc.state {
				t.Errorf("%s is observed as %q, want %q", kept.ResourceID, got, tc.state)
			}
		})
	}

	t.Run("the scrapped one deleted", func(t *testing.T) {
		end := scrapped.Intervals[0].To
		at := end.Add(time.Hour)
		run := observeMonth(t, oracle, at, at.Add(-syncWindow))
		if len(run.errs) != 0 {
			t.Fatalf("the enumeration reported %v, want no error", run.errs)
		}
		live, gone := partition(run.resources)

		key := resourceKey{resourceType: typeBareMetalServer, resourceID: scrapped.ResourceID}
		if _, ok := live[key]; ok {
			t.Errorf("%s is observed live at %s, and the oracle deletes it at %s", scrapped.ResourceID,
				instantText(at), instantText(end))
		}
		observed, ok := gone[key]
		if !ok {
			t.Fatalf("%s is not observed as deleted, and the oracle deletes it at %s", scrapped.ResourceID,
				instantText(end))
		}
		if !observed.DeletedAt.Equal(end) {
			t.Errorf("%s is observed as deleted at %s, want the %s the oracle states", scrapped.ResourceID,
				instantText(*observed.DeletedAt), instantText(end))
		}
	})
}

// TestFakeAPIObservesTheBucketsThroughTheRealAdapter follows the buckets of the
// month at four instants: before the first is created, both of every project
// storing something, exports emptied, and exports deleted. Each time the run
// observes exactly the buckets the oracle states, with their volumes and their
// projects, and a bucket that is gone is observed not at all: the gateway names
// no deletion, so what a sync books of one is what it no longer observes.
func TestFakeAPIObservesTheBucketsThroughTheRealAdapter(t *testing.T) {
	oracle := syncMonth(t).Oracle

	for _, tc := range []struct {
		name string
		at   time.Time
		// How many buckets store something at the instant and how many are
		// emptied. Without it a case would pass on an oracle that states none.
		filled, emptied int
	}{
		{name: "before the first create", at: oracle.PeriodFrom.AddDate(0, 0, 1).Add(-time.Hour)},
		{name: "both storing something", at: oracle.PeriodFrom.AddDate(0, 0, 10), filled: 2 * projectCount},
		{
			name: "exports emptied", at: oracle.PeriodFrom.AddDate(0, 0, 20),
			filled: projectCount, emptied: projectCount,
		},
		{name: "exports deleted", at: oracle.PeriodFrom.AddDate(0, 0, 24), filled: projectCount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := observeMonth(t, oracle, tc.at, tc.at.Add(-syncWindow))
			if len(run.errs) != 0 {
				t.Fatalf("the enumeration reported %v, want no error", run.errs)
			}
			live, gone := partition(run.resources)

			stated := make(map[resourceKey]bool)
			filled, emptied := 0, 0
			for _, resource := range oracle.Resources {
				if resource.ResourceType != typeBucket {
					continue
				}
				interval, ok := statedAt(resource, tc.at)
				if !ok {
					continue
				}
				key := resourceKey{resourceType: typeBucket, resourceID: resource.ResourceID}
				stated[key] = true
				if sizeDecimal(interval.Size, "size_gb").IsZero() {
					emptied++
				} else {
					filled++
				}
				observedAsStated(t, live, key, interval, tc.at)
			}
			if filled != tc.filled || emptied != tc.emptied {
				t.Errorf("the oracle states %d filled and %d emptied buckets at %s, want %d and %d", filled,
					emptied, instantText(tc.at), tc.filled, tc.emptied)
			}

			for key := range live {
				if key.resourceType == typeBucket && !stated[key] {
					t.Errorf("%s %s is observed, and the oracle states no interval of it that holds %s",
						key.resourceType, key.resourceID, instantText(tc.at))
				}
			}
			for key, observed := range gone {
				if key.resourceType == typeBucket {
					t.Errorf("%s %s is observed as deleted at %s, want no delete of a bucket from a gateway "+
						"that names none", key.resourceType, key.resourceID, instantText(*observed.DeletedAt))
				}
			}
		})
	}
}

// TestFakeAPINamesTheBareMetalFlavorThroughTheRealAdapter reads the rules a sync
// of the simulated cloud stores off the flavor catalog: one, for the one flavor
// whose extra specs name a custom resource class. The five other flavors are
// listed with an empty object, so a rule about one of them would re-type the
// instances of the month.
func TestFakeAPINamesTheBareMetalFlavorThroughTheRealAdapter(t *testing.T) {
	api, err := NewCloudAPI(NewClock(cloudDay(1), 0, time.Now), syncMonth(t).Oracle, nil)
	if err != nil {
		t.Fatalf("NewCloudAPI() error = %v, want nil", err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	writeSyncCloudsYAML(t, server.URL)

	retyper, ok := adapters.NewOpenStack(slog.New(slog.DiscardHandler)).(reconciliation.Retyper)
	if !ok {
		t.Fatal("the OpenStack adapter names no type rules, want it to name the bare-metal flavors")
	}
	rules, err := retyper.TypeRules(t.Context(), map[string]any{
		"os_cloud": testCloud, "include_baremetal": true,
	})
	if err != nil {
		t.Fatalf("TypeRules() error = %v, want nil", err)
	}
	want := []reconciliation.TypeRule{{
		ResourceType: typeInstance, Member: "flavor", Value: bareMetalFlavor.name, Becomes: typeBareMetalServer,
	}}
	if !slices.Equal(rules, want) {
		t.Errorf("TypeRules() = %+v, want %+v", rules, want)
	}
}
