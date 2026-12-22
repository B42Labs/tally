package simulator

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/money"
)

// The fact ledger is what the oracle of a month is folded from. The generator
// states the effect of every billable transition at the moment it emits it,
// while it still holds the resource the transition changed: which state the
// resource is in from that instant, the whole size object that describes it, or
// that the resource is gone.
//
// The effect is stated here rather than read back from the rendered
// notification because the rendering is one of the things the comparison is
// about. A payload that lost a member renders a notification the collector maps
// to a size nobody meant, and a ledger built from that notification would agree
// with it.
//
// The vocabulary is the one the collector's mapping records rather than the one
// the emitting service uses: nova reports a stopped server, the mapping books it
// as shutoff, and shutoff is what the ledger says. A load balancer's size is the
// one thing the ledger states that the mapping never records, because no
// notification carries it. The buckets of a month are in the ledger too, and
// they are the one thing in it that no transition stands behind: the gateway
// that holds them announces nothing, so buckets.go states their facts itself.

// effect is what one billable transition, or one change of a bucket, leaves
// behind on its resource.
type effect struct {
	// booked reports whether the collector's mapping records an event for the
	// transition. It is false on the unsized image.create alone, which the
	// mapping skips because the image has no content yet. Only emit reads it, and
	// no change of a bucket goes through emit.
	booked bool
	// ended marks a delete, which carries neither a state nor a size: the core
	// sets the state of a delete itself, and a resource that is gone has no size.
	ended bool
	// state is the state the resource is in from this instant on.
	state string
	// size is the resource's whole size object, not the part of it the
	// transition changed.
	size map[string]any
}

// alive is the effect of a transition that leaves its resource in place.
func alive(state string, size map[string]any) effect {
	return effect{booked: true, state: state, size: size}
}

// deleted is the effect of a delete.
var deleted = effect{booked: true, ended: true}

// unbooked is the effect of a transition the mapping records nothing for.
var unbooked effect

// The states a resource is booked under. They are the normalized ones of
// osmap.VMState and the fixed ones the mapping sets per event type, which is
// why a shelved server is shelved here and not shelved_offloaded.
const (
	stateActive    = "active"
	stateShutoff   = "shutoff"
	stateShelved   = "shelved"
	stateAvailable = "available"
	stateInUse     = "in-use"
)

// volumeStateOf returns the state cinder reports a volume under: in use while a
// server holds it, available once nothing does.
func volumeStateOf(vol *volume) string {
	if vol.attached {
		return stateInUse
	}
	return stateAvailable
}

// mebibytesPerGibibyte and bytesPerGibibyte are the divisors a reported memory
// and a reported image size are converted with. They are the ones osmap holds
// for the collector, repeated here so that the ledger converts without the code
// it is the oracle for.
var (
	mebibytesPerGibibyte = decimal.NewFromInt(1024)
	bytesPerGibibyte     = decimal.NewFromInt(1 << 30)
)

// Every number a size builder below puts into its object is a json.Number. A
// size travels through encoding/json on its way into an event and is read back
// under Decoder.UseNumber, where a Go int would have arrived as a float64. The
// literal is built from an integer or from a decimal's own rendering, so a
// quotient such as 0.5 keeps its digits.

// instanceSizeOf describes a server by the flavor it runs on: the vcpus, the
// memory in gibibytes, the sum of the two disks nova reports separately, and
// the flavor's name, and by the image it was booted from where it names one.
func instanceSizeOf(f flavor, imageID string) map[string]any {
	ramGB := money.Div(decimal.NewFromInt(int64(f.memoryMB)), mebibytesPerGibibyte)
	size := map[string]any{
		"vcpus":   json.Number(strconv.Itoa(f.vcpus)),
		"ram_gb":  json.Number(ramGB.String()),
		"disk_gb": json.Number(strconv.Itoa(f.rootGB + f.ephemeralGB)),
		"flavor":  f.name,
	}
	if imageID != "" {
		size["image_id"] = imageID
	}
	return size
}

// bootImageOf is the image a server names: the one it was booted from, and none
// for a server booted from a volume. Nova reports such a server with an empty
// image, and the volumes of this world record no source image, so neither the
// collector nor a sync books one for it.
func bootImageOf(inst *instance) string {
	if inst.bootVolume != nil {
		return ""
	}
	return inst.imageID
}

// sizeOfInstance describes a server of the world by its flavor and the image
// it names, which is the size every step the generator books for it carries.
func sizeOfInstance(inst *instance) map[string]any {
	return instanceSizeOf(inst.flavor, bootImageOf(inst))
}

// bareMetalSizeOf describes a bare-metal server by the size a server has and by
// its type, which is the name of the flavor it is priced by.
func bareMetalSizeOf(server *instance) map[string]any {
	size := sizeOfInstance(server)
	size["type"] = server.flavor.name
	return size
}

// volumeSizeOf describes a volume by its size in gibibytes and its cinder type.
func volumeSizeOf(vol *volume) map[string]any {
	return map[string]any{
		"size_gb": json.Number(strconv.Itoa(vol.sizeGB)),
		"type":    vol.volumeType,
	}
}

// snapshotSizeOf describes a volume snapshot by the size of the volume it was
// taken of.
func snapshotSizeOf(s *snapshot) map[string]any {
	return map[string]any{"size_gb": json.Number(strconv.Itoa(s.sizeGB))}
}

// backupSizeOf describes a volume backup by the size of its volume and by
// whether it is full or incremental, which is whether it names a parent.
func backupSizeOf(b *backup) map[string]any {
	kind := "full"
	if b.parentID != "" {
		kind = "incremental"
	}
	return map[string]any{"size_gb": json.Number(strconv.Itoa(b.sizeGB)), "type": kind}
}

// shareSizeOf describes a file share by its provisioned size and the name of
// its share type.
func shareSizeOf(s *share) map[string]any {
	return map[string]any{"size_gb": json.Number(strconv.Itoa(s.sizeGB)), "type": s.shareType}
}

// imageSizeOf describes an image. Glance reports bytes, and every image of a
// month is a whole number of quarter gibibytes, so the quotient is exact. The
// name and the release are stated where they are not empty, which is the rule
// the collector books them under.
func imageSizeOf(img *image) map[string]any {
	size := map[string]any{
		"size_gb": json.Number(money.Div(decimal.NewFromInt(img.size), bytesPerGibibyte).String()),
	}
	of := imageReleases[img.name]
	for member, value := range map[string]string{
		"name": img.name, "os_distro": of.distro, "os_version": of.version,
	} {
		if value != "" {
			size[member] = value
		}
	}
	return size
}

// floatingIPSizeOf describes an address, whose one billable property is which
// protocol it is an address of. Every address of a month comes from
// floatingPrefix, which is an IPv4 range.
func floatingIPSizeOf() map[string]any {
	return map[string]any{"ip_version": json.Number("4")}
}

// loadBalancerSizeOf describes a load balancer by the two counts its registered
// size schema requires. The counts are what the cloud holds, and no
// notification carries them.
func loadBalancerSizeOf(listeners, pools int) map[string]any {
	return map[string]any{
		"listeners": json.Number(strconv.Itoa(listeners)),
		"pools":     json.Number(strconv.Itoa(pools)),
	}
}

// bucketSizeOf describes a bucket by the volume it stores, in gibibytes. The
// gateway reports bytes, and every volume of a month is a whole number of
// quarter gibibytes, so the quotient is exact.
func bucketSizeOf(bytes int64) map[string]any {
	return map[string]any{
		"size_gb": json.Number(money.Div(decimal.NewFromInt(bytes), bytesPerGibibyte).String()),
	}
}

// sizedByReconciliation reports whether a resource type's size is one no
// notification states. Octavia publishes a load balancer without its listeners
// and its pools, so the bus books a balancer at the zero counts of its create
// for as long as it lives, and the counts the ledger states reach Tally through
// a sync against the cloud's API. Whatever holds the oracle against what the
// bus alone booked asks this first.
//
// It names the load balancer alone, and asTheBusBooksIt relies on that: a second
// type needs its own zero size there.
func sizedByReconciliation(resourceType string) bool {
	return resourceType == typeLoadBalancer
}

// typedByReconciliation reports whether a resource type is one no notification
// states. Nova announces a bare-metal server as it announces every server, so
// the bus alone books it as an instance, and the type the ledger states reaches
// Tally through a sync against the cloud's API: the rules it stores re-type the
// events that follow, and its corrections move the server at the instant it ran.
// Whatever holds the oracle against what the bus alone booked asks this beside
// sizedByReconciliation.
func typedByReconciliation(resourceType string) bool {
	return resourceType == typeBareMetalServer
}

// bookedByReconciliation reports whether a resource type is one no notification
// announces at all. The gateway that holds the buckets publishes nothing on the
// bus, so the bus alone books no bucket, and a sync books each of them at the
// instant it ran, with one reading of its volume per day. The ledger states every
// change of that volume at the instant it happened. Whatever holds the oracle
// against what the bus alone booked asks this beside the two above.
func bookedByReconciliation(resourceType string) bool {
	return resourceType == typeBucket
}

// fact is one booked transition and the effect it had. The generator appends
// one per emit whose effect is booked, in the order the month is generated in,
// and one per change of a bucket, which no transition announces.
type fact struct {
	at time.Time
	// eventType is the oslo type of the transition, and empty where no
	// notification announces the change. Such a fact states its resourceType,
	// and no count states an event for it.
	eventType string
	// resourceType is what the resource is booked under where the event type does
	// not say it, and empty where billableTypes does.
	resourceType string
	resourceID   string
	projectID    string
	workload     string
	effect       effect
	// dropped marks a transition the bus never carried, which is what the
	// missing-create switch does to the ones before the month. The collector
	// records no event for it, so no count states it. The fold still reads it: a
	// dropped create is still what the cloud did.
	dropped bool
}

// billableType is what the collector's mapping makes of one oslo type: the
// resource type the event is booked under and the Tally event type the
// notification becomes.
type billableType struct {
	resourceType string
	eventType    string
}

// billableTypes names every oslo type the simulator emits and the mapping
// records an event for. Each row is the resource type first and the Tally event
// type second.
//
// The table repeats what mappings in internal/providers/openstack/mapping.go
// says, and it does so on purpose: an oracle that read the mapping would state
// the month the collector believes in rather than the month the generator
// built, and a renamed event type would still agree with itself. What keeps the
// two from drifting apart is TestOracleAgreesWithTheMapping, which holds every
// row here against the mapping's own.
var billableTypes = map[string]billableType{
	"compute.instance.create.end":         {"instance", "compute.instance.create.end"},
	"compute.instance.delete.end":         {"instance", "compute.instance.delete.end"},
	"compute.instance.finish_resize.end":  {"instance", "compute.instance.resize.end"},
	"compute.instance.resize.confirm.end": {"instance", "compute.instance.resize.confirm.end"},
	"compute.instance.resize.revert.end":  {"instance", "compute.instance.resize.revert.end"},
	"compute.instance.shelve_offload.end": {"instance", "compute.instance.shelve"},
	"compute.instance.unshelve.end":       {"instance", "compute.instance.unshelve"},
	"compute.instance.power_off.end":      {"instance", "compute.instance.power_off"},
	"compute.instance.power_on.end":       {"instance", "compute.instance.power_on"},

	"volume.create.end":          {"volume", "volume.create.end"},
	"volume.delete.end":          {"volume", "volume.delete.end"},
	"volume.resize.end":          {"volume", "volume.resize.end"},
	"volume.retype":              {"volume", "volume.retype"},
	"volume.transfer.accept.end": {"volume", "volume.transfer.accept.end"},
	"volume.attach.end":          {"volume", "volume.attach.end"},
	"volume.detach.end":          {"volume", "volume.detach.end"},

	"snapshot.create.end": {"volume_snapshot", "snapshot.create.end"},
	"snapshot.delete.end": {"volume_snapshot", "snapshot.delete.end"},
	"backup.create.end":   {"volume_backup", "backup.create.end"},
	"backup.delete.end":   {"volume_backup", "backup.delete.end"},

	"share.create.end": {"share", "share.create.end"},
	"share.delete.end": {"share", "share.delete.end"},
	"share.extend.end": {"share", "share.extend.end"},
	"share.shrink.end": {"share", "share.shrink.end"},

	"floatingip.create.end": {"floating_ip", "floatingip.create.end"},
	"floatingip.delete.end": {"floating_ip", "floatingip.delete.end"},

	"image.upload": {"image", "image.create"},
	"image.delete": {"image", "image.delete"},

	"octavia.loadbalancer.create.end": {"loadbalancer", "octavia.loadbalancer.create.end"},
	"octavia.loadbalancer.update.end": {"loadbalancer", "octavia.loadbalancer.update.end"},
	"octavia.loadbalancer.delete.end": {"loadbalancer", "octavia.loadbalancer.delete.end"},
}

// oracleFormat is the format of the document this build writes and reads. It
// is what tells an oracle of this build from one another build wrote: the two
// things a comparison holds an oracle and an export together by, the cloud and
// the period, both pass for an oracle of the same month folded by a generator
// that has since gained a billable transition or a size member, and every
// resource that changed would then be reported as a difference the engine did
// not cause.
//
// Whoever changes what the generator books, what a size holds, or what this
// document states raises the number, and an oracle written before that change
// is refused rather than compared. What holds them to it is
// TestOracleFormatCoversTheGeneratorsBookedSurface, which fails on a booked
// transition, a size member, a member of this document or a state the number
// was not raised for.
//
// The guard runs both ways: ReadOracle refuses a document of another format,
// and DisallowUnknownFields refuses one that states a member this build does
// not read.
//
// Format 2 added the faults member on the document and on every resource.
// Format 3 added the traffic member on the document. Format 4 books a resize
// from compute.instance.finish_resize.end and its
// compute.instance.resize.confirm.end or compute.instance.resize.revert.end
// rather than from compute.instance.resize.end, and drops the state resized.
// Format 5 books the attach and the detach of a volume from volume.attach.end
// and volume.detach.end, so a volume is in-use from its attach rather than from
// the next billable notification about it. Format 6 adds image_id to the size
// of an instance booted from an image, and name, os_distro and os_version to
// the size of an image. Format 7 books volume snapshots and volume backups.
// Format 8 books file shares. Format 9 books bare-metal servers. Format 10 books
// buckets.
const oracleFormat = 10

// Oracle is the generator's statement of what a month contained: for every
// billable resource the intervals of constant state, size and project it
// intended, clipped to the month, and the count of events it expects the
// collector to record per project and Tally event type. The size of a load
// balancer is the listeners and pools the cloud holds, which no notification
// carries and only a reconciliation sync books, and so is the type of a
// bare-metal server. No notification announces a bucket at all, so only a sync
// books one, and the counts expect no event for it.
type Oracle struct {
	Format     int              `json:"format"`
	Cloud      string           `json:"cloud"`
	Seed       uint64           `json:"seed"`
	PeriodFrom time.Time        `json:"period_from"`
	PeriodTo   time.Time        `json:"period_to"`
	Resources  []OracleResource `json:"resources"`
	Counts     []OracleCount    `json:"counts"`
	// Faults holds the fault switches the month ran with, in FaultNames order.
	// A month nobody passed --faults to states an empty list.
	Faults []string `json:"faults"`
	// Traffic holds one row per instance and per interval of that instance,
	// ordered by resource id and then by From. Run fills it from the metric
	// samples once the month is generated, so buildOracle states an empty list.
	//
	// The rows lie outside OracleInterval on purpose: foldFacts merges two
	// adjacent facts that repeat the state, project and size, and a traffic
	// figure inside the interval would make two mergeable intervals compare
	// unequal and split that fold.
	Traffic []OracleTraffic `json:"traffic"`
}

// OracleResource is one billable resource of the month and the intervals it
// was meant to be billed over, ordered by their start.
type OracleResource struct {
	ResourceType string           `json:"resource_type"`
	ResourceID   string           `json:"resource_id"`
	Workload     string           `json:"workload"`
	Intervals    []OracleInterval `json:"intervals"`
	// Faults holds the fault switches that touched this resource, in FaultNames
	// order. A resource none of them touched states an empty list.
	Faults []string `json:"faults"`
}

// OracleInterval is a half-open span [From, To) over which a resource's state,
// size and project did not change. Both ends lie inside the month.
type OracleInterval struct {
	From      time.Time      `json:"from"`
	To        time.Time      `json:"to"`
	State     string         `json:"state"`
	ProjectID string         `json:"project_id"`
	Size      map[string]any `json:"size"`
}

// OracleCount is how many events of one Tally event type the month expects a
// project to have recorded.
type OracleCount struct {
	ProjectID string `json:"project_id"`
	EventType string `json:"event_type"`
	Count     int    `json:"count"`
}

// OracleTraffic is the network traffic one instance was given over one of its
// intervals: the exact sum of the grid steps the generator placed inside it.
type OracleTraffic struct {
	ResourceID   string    `json:"resource_id"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	EgressBytes  int64     `json:"egress_bytes"`
	IngressBytes int64     `json:"ingress_bytes"`
}

// resourceKey names one resource of the month. The id alone would not do: two
// services hand out identifiers of their own, and the projection keys a
// resource by its type and its id together.
type resourceKey struct {
	resourceType string
	resourceID   string
}

// countKey is what an expected event count is keyed by: the project the event
// was recorded in and the Tally event type it carries.
type countKey struct {
	projectID string
	eventType string
}

// buildOracle folds the fact ledger into the oracle of the month [from, to).
//
// The facts of one resource are read in the order they happened in. A live fact
// opens an interval; a live fact that repeats the state, project and size of
// the open one changes nothing; any other live fact closes the open interval
// and opens the next; a delete closes the open interval and opens nothing. A
// closed interval that carries no length is dropped, the way the engine's fold
// drops one. Two facts of one resource at the same instant are the only thing
// that would produce such an interval, and they are refused instead: that is a
// pair the projection cannot order, so no fold may claim to know what it
// means.
//
// Every interval is then clipped to the month: a start before from becomes
// from, and an end after to, or an interval still open at the last fact,
// becomes to. Every instant a month emits lies inside the month it was
// generated for, so the clip changes nothing today. It is written out because
// the resources that already exist when a month begins start before it.
//
// The counts are the events the collector is expected to record: one per booked
// fact, under the project the request ran in and the Tally event type the
// mapping gives its oslo type. The transfer of the spare volume therefore
// counts under the accepting project, and the steps of a bare-metal server
// under the same event types as an instance's. A fact without an event type is
// one no notification announces, so it is keyed by the resource type it states
// and counted nowhere; one that states neither is refused, because nothing says
// what it is about.
//
// A dropped fact is folded with every other one and counted with none of them.
// The intervals state what the cloud did, and a create the bus never carried is
// part of that; the counts state what the collector records, and it records
// nothing for a notification it never received.
//
// The switches the month ran with are stated on the document, and the ones that
// touched a resource on that resource. A ledger no switch was recorded for
// takes a nil touched, which names no switch for any resource.
func buildOracle(facts []fact, seed uint64, cloud string, from, to time.Time,
	faults Faults, touched touchedResources,
) (Oracle, error) {
	grouped := make(map[resourceKey][]fact)
	counts := make(map[countKey]int)

	for _, f := range facts {
		billable, ok := billableTypes[f.eventType]
		if !ok && (f.eventType != "" || f.resourceType == "") {
			return Oracle{}, fmt.Errorf("the oracle knows no resource type for %s", f.eventType)
		}
		key := resourceKey{
			resourceType: cmp.Or(f.resourceType, billable.resourceType), resourceID: f.resourceID,
		}
		grouped[key] = append(grouped[key], f)
		if f.dropped || f.eventType == "" {
			continue
		}
		counts[countKey{projectID: f.projectID, eventType: billable.eventType}]++
	}

	resources := make([]OracleResource, 0, len(grouped))
	for key, group := range grouped {
		slices.SortStableFunc(group, func(a, b fact) int { return a.at.Compare(b.at) })
		for i := 1; i < len(group); i++ {
			if group[i].at.Equal(group[i-1].at) {
				return Oracle{}, fmt.Errorf(
					"%s %s reports two billable transitions at %s, which the projection cannot order",
					key.resourceType, key.resourceID, group[i].at.UTC().Format(time.RFC3339))
			}
		}

		intervals := clipIntervals(foldFacts(group), from, to)
		// A resource that lived entirely outside the month is nothing the month
		// bills, so it is left out rather than stated with no interval.
		if len(intervals) == 0 {
			continue
		}
		resources = append(resources, OracleResource{
			ResourceType: key.resourceType,
			ResourceID:   key.resourceID,
			Workload:     group[0].workload,
			Intervals:    intervals,
			Faults:       touched.names(key),
		})
	}
	slices.SortFunc(resources, func(a, b OracleResource) int {
		if c := strings.Compare(a.ResourceType, b.ResourceType); c != 0 {
			return c
		}
		return strings.Compare(a.ResourceID, b.ResourceID)
	})

	return Oracle{
		Format:     oracleFormat,
		Cloud:      cloud,
		Seed:       seed,
		PeriodFrom: from,
		PeriodTo:   to,
		Resources:  resources,
		Counts:     sortedCounts(counts),
		Faults:     faults.Names(),
		Traffic:    []OracleTraffic{},
	}, nil
}

// foldFacts turns one resource's facts, ordered by their instant, into the
// intervals they imply. An interval still open after the last fact comes back
// with a zero To, which is what the clip reads as "to the end of the month".
func foldFacts(group []fact) []OracleInterval {
	var (
		intervals []OracleInterval
		open      OracleInterval
		isOpen    bool
	)

	for _, f := range group {
		// A deleted resource accrues nothing, so a delete produces no interval of
		// its own. A delete with nothing open is a resource that was already gone.
		if f.effect.ended {
			if isOpen {
				intervals = appendClosed(intervals, open, f.at)
				isOpen = false
			}
			continue
		}

		next := OracleInterval{
			From:      f.at,
			State:     f.effect.state,
			ProjectID: f.projectID,
			Size:      f.effect.size,
		}
		if !isOpen {
			open, isOpen = next, true
			continue
		}
		// A fact that restates the open interval is passed over: an event that
		// changed nothing the month is billed by opens no interval of its own,
		// which is how the engine's fold reads one too.
		if next.State == open.State && next.ProjectID == open.ProjectID && maps.Equal(next.Size, open.Size) {
			continue
		}
		intervals = appendClosed(intervals, open, f.at)
		open = next
	}

	if isOpen {
		intervals = append(intervals, open)
	}
	return intervals
}

// appendClosed closes an interval at end and keeps it, unless it would carry no
// length.
func appendClosed(intervals []OracleInterval, open OracleInterval, end time.Time) []OracleInterval {
	if !end.After(open.From) {
		return intervals
	}
	open.To = end
	return append(intervals, open)
}

// clipIntervals cuts the intervals of one resource down to the part of them
// that lies in [from, to). An interval left with no length is dropped. The
// intervals arrive ordered by their start, and cutting a start forward to from
// keeps them that way, so the result is ordered too.
func clipIntervals(intervals []OracleInterval, from, to time.Time) []OracleInterval {
	clipped := make([]OracleInterval, 0, len(intervals))
	for _, iv := range intervals {
		if iv.From.Before(from) {
			iv.From = from
		}
		if iv.To.IsZero() || iv.To.After(to) {
			iv.To = to
		}
		if !iv.To.After(iv.From) {
			continue
		}
		clipped = append(clipped, iv)
	}
	return clipped
}

// sortedCounts turns the counted facts into the oracle's counts, ordered by
// project and then by event type so that two oracles of one month read the
// same however their maps were walked.
func sortedCounts(counts map[countKey]int) []OracleCount {
	stated := make([]OracleCount, 0, len(counts))
	for key, count := range counts {
		stated = append(stated, OracleCount{ProjectID: key.projectID, EventType: key.eventType, Count: count})
	}
	slices.SortFunc(stated, func(a, b OracleCount) int {
		if c := strings.Compare(a.ProjectID, b.ProjectID); c != 0 {
			return c
		}
		return strings.Compare(a.EventType, b.EventType)
	})
	return stated
}

// WriteOracle writes the oracle to path as one indented JSON document,
// creating the file or truncating what is already there. It is the third file
// a run in file mode leaves beside notifications.jsonl and events.jsonl:
// notifications.jsonl says what was published, events.jsonl what the collector
// has to record, and this file what the month was meant to mean.
//
// The oracle of one seed, period and cloud is byte-identical across runs. Its
// resources and its counts are sorted before they are stated, so what a map was
// walked in never reaches the file, and two runs of one triple produce two
// files a diff reports nothing about.
func WriteOracle(path string, oracle Oracle) (err error) {
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	// The close is what reports the write the file system deferred, such as a
	// full disk, so its error is not dropped. An error already on its way says
	// more about what went wrong and keeps its place.
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("writing %s: %w", path, closeErr)
		}
	}()

	body, err := json.MarshalIndent(oracle, "", "  ")
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if _, err := file.Write(append(body, '\n')); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// ReadOracle reads back the oracle a run wrote, for a comparison that runs
// without the generator that produced the month.
//
// The document is decoded under Decoder.UseNumber, so every number of a size
// comes back as the json.Number it was written from. A quantity that took the
// detour through a float64 would no longer carry the digits the engine read
// from the very same notification.
//
// An unknown member fails the read rather than being passed over. An oracle
// written by another build may state something this one does not know about,
// and an oracle read in part would report the engine for whatever the part it
// dropped covered. A member the document lacks is refused for the same reason
// and needs a check of its own: JSON leaves an absent member at its zero value,
// so a trimmed document decodes without complaint and states an empty month
// instead of the one it was written for.
func ReadOracle(path string) (Oracle, error) {
	file, err := os.Open(path)
	if err != nil {
		return Oracle{}, fmt.Errorf("reading %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	decoder := json.NewDecoder(file)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()

	var oracle Oracle
	if err := decoder.Decode(&oracle); err != nil {
		return Oracle{}, fmt.Errorf("reading %s: %w", path, err)
	}
	if oracle.Format != oracleFormat {
		return Oracle{}, fmt.Errorf("%s states format %d and this build writes format %d",
			path, oracle.Format, oracleFormat)
	}
	if len(oracle.Resources) == 0 {
		return Oracle{}, fmt.Errorf("%s holds no resources", path)
	}
	if err := oracle.validate(); err != nil {
		return Oracle{}, fmt.Errorf("%s %w", path, err)
	}
	return oracle, nil
}

// validate reports the first thing a decoded document leaves unstated. Every
// member below is one a comparison reads, and one a fold of this build always
// writes, so a document without it is a trimmed or a truncated file rather than
// a month that meant it: a missing size alone would turn every time gauge
// dimension of every priced resource into a difference, because the comparison
// bills an absent size member at zero the way the engine does. The traffic
// rows are read the same way, and an empty list of them is a month nothing
// pushed a counter for.
func (o Oracle) validate() error {
	switch {
	case o.Cloud == "":
		return errors.New("names no cloud")
	case o.PeriodFrom.IsZero() || o.PeriodTo.IsZero():
		return errors.New("names no period")
	}
	for _, resource := range o.Resources {
		if resource.ResourceType == "" || resource.ResourceID == "" {
			return errors.New("holds a resource without a type or an id")
		}
		named := resource.ResourceType + " " + resource.ResourceID
		if len(resource.Intervals) == 0 {
			return fmt.Errorf("states no interval for %s", named)
		}
		for _, interval := range resource.Intervals {
			if interval.From.IsZero() || interval.To.IsZero() {
				return fmt.Errorf("states an interval of %s without bounds", named)
			}
			at := interval.From.UTC().Format(time.RFC3339)
			switch {
			case interval.State == "":
				return fmt.Errorf("states no state for %s from %s", named, at)
			case interval.ProjectID == "":
				return fmt.Errorf("states no project for %s from %s", named, at)
			case interval.Size == nil:
				return fmt.Errorf("states no size for %s from %s", named, at)
			}
		}
	}
	for _, row := range o.Traffic {
		if row.ResourceID == "" {
			return errors.New("states a traffic row without a resource")
		}
		if row.From.IsZero() || row.To.IsZero() {
			return fmt.Errorf("states a traffic row of instance %s without bounds", row.ResourceID)
		}
	}
	return nil
}
