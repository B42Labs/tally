package simulator

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/b42labs/tally/internal/engine/period"
)

// Transition is one lifecycle step of the simulated cloud: what happened, when,
// and everything the notification about it needs. It is the simulator's own
// form, one level above the wire, so that a month can be sorted, counted, and
// asserted on before any of it is serialized.
type Transition struct {
	// At is the virtual instant the notification is published at. It lies
	// inside the generated month.
	At time.Time
	// EventType is the type the emitting service would use, such as
	// "compute.instance.create.end".
	EventType string
	// Exchange is the notification exchange the type belongs on. A month uses
	// eight: nova, openstack, neutron, glance, octavia, keystone, designate, and
	// barbican. The second is oslo's default, which cinder and manila publish
	// on because neither sets a control_exchange of its own. The collector's
	// default binds nova, neutron, openstack, and glance, and a deployment
	// lists the other four itself.
	Exchange string
	// Billable reports whether the collector's mapping records an event for this
	// notification. It is false on the image.create that precedes an upload,
	// which carries no size yet and is skipped on purpose, and on every
	// transition of the noise catalogue (noise.go).
	Billable bool
	// noise reports whether the transition belongs to that catalogue. Nothing on
	// the wire carries it and nothing outside this package reads it: it is what
	// tells the noise apart from the one skipped billable type when the message
	// ids are drawn, so the catalogue takes its ids from its own stream.
	noise bool
	// volumeCopy marks a booked transition of a volume snapshot or a volume
	// backup (copies.go). Like noise, nothing on the wire carries it: it sends
	// the transition's message id to the copy identifier stream, so the copies
	// renumber nothing the rest of the month books.
	volumeCopy bool
	// share marks a booked transition of a file share (shares.go). It sends the
	// transition's message id to the share identifier stream, for the reason
	// volumeCopy sends a copy's to the copy identifier stream.
	share bool
	// bareMetal marks a booked transition of a bare-metal server (baremetal.go).
	// It sends the transition's message id to the bare-metal identifier stream,
	// for the same reason, and it is what tells the server from an instance:
	// nova announces both with the same types.
	bareMetal bool
	// truncated marks a transition that is rendered as an envelope whose
	// oslo.message is cut in half, so the collector's ParseEnvelope refuses it.
	// Nothing on the wire names it: it is set on the truncated twin of the
	// refused-shapes switch (faults.go) and read by Render alone.
	truncated bool
	// Workload names which of the three workloads emitted the transition, one of
	// the workload constants. Nothing on the wire carries it: it is what a test
	// and the later reconciliation oracle tell the workloads of one month apart
	// by, since the tenants of a month are otherwise ids alone.
	Workload string
	// MessageID is the oslo message id, which the Reporting API deduplicates on.
	// It is drawn after the month is sorted, so the ids run in the order the
	// notifications are published.
	MessageID string
	// PublisherID names the service instance that emitted the notification.
	PublisherID string
	// ProjectID is the project the request ran in. It becomes both
	// _context_project_id and _context_tenant_id, since services differ in which
	// of the two they set and the collector reads either.
	ProjectID string
	// UserID is the user the request ran as, which becomes _context_user_id.
	UserID string
	// ResourceID is the resource the transition is about. The rendered payload
	// carries it under whatever member the emitting service names it in, so this
	// field is what a test holds the mapping's result against.
	ResourceID string
	// Payload is the service's description of the resource, ready to be
	// marshalled as the notification's payload.
	Payload map[string]any
}

// Schedule is one month of transitions in publication order.
type Schedule []Transition

// Billable returns the transitions the collector records an event for. It is
// what a run counts its expected events by: the rest reaches the collector and
// is skipped there, so counting the whole schedule would overstate the month.
func (s Schedule) Billable() []Transition {
	billable := make([]Transition, 0, len(s))
	for _, transition := range s {
		if transition.Billable {
			billable = append(billable, transition)
		}
	}
	return billable
}

// routingKey is the topic every notification is published under. oslo puts the
// topic in the routing key itself rather than as a prefix of one, and it is the
// key the collector binds its queue with.
const routingKey = "notifications.info"

// imageCreateType is the one type the simulator emits that the mapping skips.
// Glance announces an image before its bits are uploaded, so that first
// notification has no size to bill, and the upload that follows is what the
// image is booked from.
const imageCreateType = "image.create"

// The workloads a month is made of. The classic tenants are the ones a person
// works in, a Gardener project's shoots are driven by their machine controller,
// and the CI tenant is driven by its pipelines.
const (
	workloadClassic  = "classic"
	workloadGardener = "gardener"
	workloadCI       = "ci"
)

// exchangeFor names the exchange a type is published on. The eight are nova,
// openstack, neutron, glance, octavia, keystone, designate, and barbican: each
// service's own, except that cinder sets no control_exchange and publishes its
// volume, snapshot, and backup types on oslo's default, openstack, and manila
// sets none either and publishes its share types there too. A type outside
// them is one this package does not generate, and it is reported as the empty
// exchange rather than guessed at, because a wrong exchange is a notification
// no bound queue receives.
func exchangeFor(eventType string) string {
	switch {
	case strings.HasPrefix(eventType, "compute."),
		strings.HasPrefix(eventType, "scheduler."),
		strings.HasPrefix(eventType, "keypair."):
		return "nova"
	case strings.HasPrefix(eventType, "volume."),
		strings.HasPrefix(eventType, "snapshot."),
		strings.HasPrefix(eventType, "backup."),
		strings.HasPrefix(eventType, "share."):
		return "openstack"
	case strings.HasPrefix(eventType, "floatingip."),
		strings.HasPrefix(eventType, "network."),
		strings.HasPrefix(eventType, "subnet."),
		strings.HasPrefix(eventType, "router."),
		strings.HasPrefix(eventType, "port."),
		// Without the trailing dot, so that the one prefix covers both
		// security_group. and security_group_rule.
		strings.HasPrefix(eventType, "security_group"):
		return "neutron"
	case strings.HasPrefix(eventType, "image."):
		return "glance"
	case strings.HasPrefix(eventType, "octavia."):
		return "octavia"
	case strings.HasPrefix(eventType, "identity."):
		return "keystone"
	case strings.HasPrefix(eventType, "dns."):
		return "designate"
	case strings.HasPrefix(eventType, "audit."):
		return "barbican"
	default:
		return ""
	}
}

// The size of the simulated cloud. It is small on purpose: what a run has to
// cover is every notification type and every shape of resource life, not a
// realistic tenant count.
const (
	projectCount        = 3
	imagesPerProject    = 2
	instancesPerProject = 4
	// addressPoolSize is how many host addresses the floating network holds. A
	// /24 with its network and broadcast addresses left out is 254, and drawing
	// the month's addresses as a permutation of it keeps any two of them apart.
	addressPoolSize = 254
)

// day is the unit most of the workload's spans are stated in.
const day = 24 * time.Hour

// spareTransferBy is how far into the month the spare volume changes hands at
// the latest. The accepting project's snapshot of it is taken from there on
// (copies.go), so it is the new owner's.
const spareTransferBy = 20 * day

// firstInstanceDeleteLead is how long before the month ends the first instance
// and its volumes are deleted at the most. The snapshot of its first volume is
// deleted before that (copies.go), because cinder refuses to delete a volume
// that still has one.
const firstInstanceDeleteLead = 10 * day

// The fixed distances inside a delete sequence. A deployment tears a server
// down in this order, and the gaps are what keep the notifications about one
// resource a second or more apart.
const (
	releaseLead      = 10 * time.Second
	volumeDeleteLead = 60 * time.Second
	volumeDeleteGap  = 10 * time.Second
	resizeDuration   = 60 * time.Second
	// verifyDuration is how long a resized server waits for its confirm or
	// revert. lifetime draws the gap to the next step from the finish, and the
	// shortest such gap (one hour) is longer than this, so the next step never
	// starts inside the wait.
	verifyDuration = 10 * time.Minute
)

// shapeStream is the second half of the shape generator's state. It is a
// constant so that the shape of a month depends on the seed alone.
const shapeStream = 1

// Month is one generated month: the transitions the simulated cloud publishes
// and the oracle of what they were meant to mean.
type Month struct {
	// Schedule is what the simulated cloud did: every transition once, sorted by
	// its instant. It is what the oracle and WriteEvents are read from. The
	// buckets alone are not in it, because no transition announces one
	// (buckets.go): the oracle states them beside it.
	Schedule Schedule
	// Stream is the notifications in publication order, which is what
	// notifications.jsonl holds and what the bus carries. The switches of
	// faults.go move, repeat, and add to it. With every switch off it is the
	// schedule.
	Stream Schedule
	// Held holds the transitions the held-back switch keeps off the bus until a
	// run releases them, in instant order. It is empty unless that switch is on.
	Held Schedule
	// Tenants is every keystone project of the month, the classic tenants first
	// in index order, then the CI tenant, then the Gardener tenants in project
	// order. It is built from the world alone: nothing on the bus carries a
	// tenant's name, and no stream is consulted, so a month with the registry
	// switch off renders exactly the files it rendered before.
	Tenants []Tenant
	// GardenerProjects is the two Gardener projects and the tenant each runs
	// on, in the order newGardenerProjects lists them.
	GardenerProjects []GardenerProject
	Oracle           Oracle
}

// Tenant is one keystone project of the month as the registry keys it.
type Tenant struct {
	// ID is the keystone project id, the external id of the registry row.
	ID string
	// Name is what the registry row is called; nothing on the bus carries it.
	Name string
	// Workload is workloadClassic, workloadGardener, or workloadCI.
	Workload string
}

// GardenerProject is one Gardener project and the tenant its shoots run on.
type GardenerProject struct {
	// Name is alpha or beta, the external id of the gardener row.
	Name string
	// TenantID is the ID of the Tenant the shoots run on.
	TenantID string
	// Shoots holds the shoot names, in the order newGardenerProjects lists them.
	Shoots []string
}

// GenerateMonth builds one month of the simulated cloud's lifecycle
// transitions, sorted by their instant, together with the oracle of what the
// month contained.
//
// The month runs on two generators. The shape generator draws everything that
// decides what happens and when, and it is seeded by the seed alone: the same
// seed describes the same cloud whichever period or deployment it is run for.
// The identifier generator draws every id, and it is seeded by the seed
// together with the cloud and the billing month, so the same seed on another
// cloud or in another month publishes fresh resources and fresh message ids
// while the same triple republishes the very notifications ingestion has
// already deduplicated.
//
// Splitting them is what makes both properties hold at once, and the rule that
// keeps them apart runs in both directions: an identifier comes from the
// identifier stream and never from the shape stream, and what happens, when,
// and therefore how many identifiers a month draws comes from the shape stream
// and the period's calendar and never from the value of an identifier. The same
// seed, period, and cloud draw the same identifiers in the same order, and
// another cloud or another month renames everything while the shape stays the
// shape stream's.
//
// A third generator names the resources of the noise catalogue (noise.go). It
// is salted the way the identifier generator is, and it is a stream of its own
// so that the identifier generator draws the billable month and nothing else,
// down to the message ids: a noise transition takes its own from the third
// stream, so a catalogue that grows by one transition renumbers nothing the
// collector bills.
//
// The volume snapshots and backups of the classic tenants (copies.go) draw from
// two streams of their own: the copy shape stream, seeded by the seed alone
// like the shape stream, decides when they happen, and the copy identifier
// stream, salted like the identifier stream, names them and hands out their
// message ids. They joined the month after the rest of it, and keeping them off
// the first two streams is what leaves every instant, id, and message id the
// rest of the month books where it was.
//
// The file shares of the classic tenants (shares.go) draw from two more streams
// of their own, for the same reason: the share shape stream, seeded by the seed
// alone, decides when they happen, and the share identifier stream, salted like
// the identifier stream, names them and hands out their message ids. They
// joined the month after the copies, and nothing the month booked before them
// moved.
//
// The bare-metal servers of the classic tenants (baremetal.go) draw from two
// more streams of their own again: the bare-metal shape stream, seeded by the
// seed alone, and the bare-metal identifier stream, salted like the identifier
// stream. They joined the month after the shares, and nothing the month booked
// before them moved.
//
// The buckets of the classic tenants (buckets.go) draw from one more stream of
// their own: the bucket shape stream, seeded by the seed alone, decides when
// they change and how much they store. They need no identifier stream. A bucket
// is named after its project and by a fixed name, and no notification announces
// it, so it leaves facts for the oracle, no transition, and no message id. They
// joined the month after the bare-metal servers, and nothing the month booked
// before them moved.
//
// The fault switches (faults.go) draw from streams of their own, one per switch
// and seeded by the seed together with the switch's name. None of them draws
// from the shape stream, so a month with every switch off consumes the ten
// streams above exactly as it would without the switches, and missing-create
// draws from the pre-existing stream, which is what makes the two pick the same
// instances for one seed.
func GenerateMonth(seed uint64, from, to time.Time, cloud string, faults Faults) (Month, error) {
	// A caller that reached here without going through period.Parse is caught
	// before it produces a month that no billing period covers.
	start := time.Date(from.UTC().Year(), from.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	if !from.Equal(start) || !to.Equal(start.AddDate(0, 1, 0)) {
		return Month{}, fmt.Errorf("%q is not a UTC month", from.Format(time.RFC3339))
	}

	shape := rand.New(rand.NewPCG(seed, shapeStream))
	identifiers := idReader{src: rand.New(rand.NewPCG(seed, identifierSalt(cloud, start)))}

	g := newGenerator(shape, identifiers, noiseIdentifiers(seed, cloud, start),
		start, start.AddDate(0, 1, 0), cloud)
	g.faults = faults
	g.seedStreams(seed, cloud, start)
	// missing-create draws from the pre-existing stream on purpose: the two
	// exclude each other, and one stream between them means both pick the same
	// instances with the same leads for one seed.
	if faults.PreExisting || faults.MissingCreate {
		g.preExisting = faultStream(seed, FaultPreExisting)
	}
	g.run()
	if faults.MissingCreate {
		g.dropBeforeMonth()
	}
	if len(g.schedule) == 0 {
		return Month{}, errors.New("the generated month holds no transitions")
	}

	slices.SortStableFunc(g.schedule, func(a, b Transition) int { return a.At.Compare(b.At) })
	// The message ids come last so that they run in publication order, which is
	// what a dumped month reads like when it is compared against a real bus.
	// Each identifier stream hands out its own: a noise message id drawn from
	// the identifier stream would tie the ids of the billable month to how much
	// noise stands beside it, and a catalogue one transition longer would
	// renumber every event the collector books for every seed. The copies take
	// theirs from the copy identifier stream for the same reason, the shares
	// theirs from the share identifier stream, and the bare-metal servers theirs
	// from the bare-metal identifier stream.
	for i := range g.schedule {
		if g.schedule[i].noise {
			g.schedule[i].MessageID = g.noiseIDs.nextUUID()
			continue
		}
		if g.schedule[i].volumeCopy {
			g.schedule[i].MessageID = g.copyIDs.nextUUID()
			continue
		}
		if g.schedule[i].share {
			g.schedule[i].MessageID = g.shareIDs.nextUUID()
			continue
		}
		if g.schedule[i].bareMetal {
			g.schedule[i].MessageID = g.bareMetalIDs.nextUUID()
			continue
		}
		g.schedule[i].MessageID = identifiers.nextUUID()
	}

	// The stream passes run before the oracle is folded, because they record the
	// resources they touched and the oracle states those per resource.
	stream, held := applyStreamFaults(g.schedule, seed, faults, g.touched)

	oracle, err := buildOracle(g.facts, seed, cloud, start, start.AddDate(0, 1, 0), faults, g.touched)
	if err != nil {
		return Month{}, err
	}
	tenants, gardenerProjects := g.tenants()
	return Month{
		Schedule: g.schedule, Stream: stream, Held: held,
		Tenants: tenants, GardenerProjects: gardenerProjects,
		Oracle: oracle,
	}, nil
}

// seedStreams gives the workloads that draw from streams of their own their
// shape and identifier streams. The buckets have a shape stream alone.
func (g *generator) seedStreams(seed uint64, cloud string, month time.Time) {
	g.copyShape = rand.New(rand.NewPCG(seed, copyShapeStream))
	g.copyIDs = copyIdentifiers(seed, cloud, month)
	g.shareShape = rand.New(rand.NewPCG(seed, shareShapeStream))
	g.shareIDs = shareIdentifiers(seed, cloud, month)
	g.bareMetalShape = rand.New(rand.NewPCG(seed, bareMetalShapeStream))
	g.bareMetalIDs = bareMetalIdentifiers(seed, cloud, month)
	g.bucketShape = rand.New(rand.NewPCG(seed, bucketShapeStream))
}

// identifierSalt mixes the cloud and the billing month into the identifier
// generator's state. Without it, two clouds fed the same seed would publish
// notifications carrying the same message ids, and ingestion would take the
// second cloud's month for a redelivery of the first one's.
func identifierSalt(cloud string, from time.Time) uint64 {
	digest := fnv.New64a()
	// A hash.Hash never fails a write, which is why the error is not examined.
	_, _ = digest.Write([]byte(cloud + "\x00" + period.Format(from)))
	return digest.Sum64()
}

// idReader draws bytes from the identifier generator. uuid takes an io.Reader
// and math/rand/v2's generator is not one, so this adapter puts every
// identifier of a month on one stream, in one order, and therefore makes them
// reproducible.
type idReader struct {
	src *rand.Rand
}

// Read fills p and never fails. A trailing partial block costs a whole draw, so
// how many draws a buffer costs depends on its length alone.
func (r idReader) Read(p []byte) (int, error) {
	var block [8]byte
	for offset := 0; offset < len(p); offset += len(block) {
		binary.LittleEndian.PutUint64(block[:], r.src.Uint64())
		copy(p[offset:], block[:])
	}
	return len(p), nil
}

// nextUUID draws one identifier in the form nova, cinder, neutron, and glance
// name their resources. The reader cannot fail, so Must never panics.
func (r idReader) nextUUID() string {
	return uuid.Must(uuid.NewRandomFromReader(r)).String()
}

// nextHexID draws one identifier in the 32 character form keystone hands out
// project and user ids in.
func (r idReader) nextHexID() string {
	var raw [16]byte
	_, _ = r.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// generator is one month under construction: the draws that shape it, the world
// they populated, and the transitions so far.
type generator struct {
	shape *rand.Rand
	// identifiers is the month's identifier stream, kept past the fixed draws
	// because the resources a month churns are named when they are created: how
	// many workers or runners a month makes follows from its calendar.
	identifiers idReader
	// noiseIDs is the month's third stream, salted the way the identifier
	// stream is and drawn by noise.go alone. Holding it apart is what lets the
	// identifier stream draw exactly what it draws without the noise.
	noiseIDs idReader
	from     time.Time
	to       time.Time
	cloud    string
	// faults are the switches this month runs with (faults.go). The zero value
	// is every switch off.
	faults Faults
	// preExisting is the stream the two pre-existing switches pick their
	// instances and their leads from. It is nil unless pre-existing or
	// missing-create is on.
	preExisting *rand.Rand
	// copyShape and copyIDs are the two streams the volume snapshots and backups
	// draw from (copies.go): the instants from the first, the ids and the
	// message ids from the second.
	copyShape *rand.Rand
	copyIDs   idReader
	// shareShape and shareIDs are the two streams the file shares draw from
	// (shares.go), split the way the copy streams are.
	shareShape *rand.Rand
	shareIDs   idReader
	// bareMetalShape and bareMetalIDs are the two streams the bare-metal servers
	// draw from (baremetal.go), split the way the copy streams are.
	bareMetalShape *rand.Rand
	bareMetalIDs   idReader
	// bucketShape is the one stream the buckets draw from (buckets.go): their
	// instants and their volumes. A bucket needs no drawn id and no message id.
	bucketShape *rand.Rand

	// networkID is the external network the month's addresses come from. There
	// is one per month, the way a deployment has one.
	networkID string
	// addresses is the month's address pool as a permutation, and assigned is
	// how much of it has been handed out. Taking them in order means no address
	// is used twice inside a month.
	addresses []int
	assigned  int

	projects         []*project
	gardenerProjects []*gardenerProject
	ciTenant         *project

	// workload is the one emit tags its transitions with. run sets it before
	// each block of the month, so a transition carries the workload that was
	// running when it was generated.
	workload string
	schedule Schedule
	// facts holds one entry per booked transition: what that transition left
	// behind on its resource. It holds one per change of a bucket as well, which
	// no transition announces. The oracle of the month is folded from them.
	facts []fact
	// touched holds the resources a switch touched, keyed the way the oracle
	// keys a resource.
	touched touchedResources
}

// newGenerator draws the identifiers of the world a month starts from and
// returns the generator that walks it. The fixed resources are the ones that
// exist before the first transition: the tenants, their users and images, the
// classic tenants' servers, volumes and addresses, and the network, subnet,
// router, and security group of a shoot. They are drawn here, in this order.
//
// What a month churns is drawn from the same stream at the moment the generator
// creates the resource: the workers of a shoot and their root volumes, the
// workers a rolling update puts in their place, the claims, the load balancers
// with their VIP ports, listeners, pools, and addresses, and the CI runners.
// How many of them a month makes follows from its calendar, so drawing them
// here would mean counting the month's days twice.
//
// The identifier stream draws the billable month and nothing besides it. Every
// identifier of a resource that exists only to be announced comes from the
// noise identifier stream instead: the classic and CI tenants' networks, the
// zones, the ports, the attachments, the security group rules, the record sets,
// the secrets and containers, and the CADF record ids. The fixed ones are drawn
// below, after the last draw the identifier stream makes, and the rest at the
// moment the resource is created.
func newGenerator(shape *rand.Rand, identifiers, noiseIDs idReader,
	from, to time.Time, cloud string,
) *generator {
	g := &generator{
		shape: shape, identifiers: identifiers, noiseIDs: noiseIDs,
		from: from, to: to, cloud: cloud,
		touched: make(touchedResources),
	}

	g.networkID = identifiers.nextUUID()
	g.addresses = identifiers.src.Perm(addressPoolSize)

	for range projectCount {
		g.projects = append(g.projects, &project{id: identifiers.nextHexID()})
	}
	for index, p := range g.projects {
		p.userID = identifiers.nextHexID()
		for i := range imagesPerProject {
			p.images = append(p.images, &image{id: identifiers.nextUUID(), name: imageNames[i]})
		}
		for i := range instancesPerProject {
			p.instances = append(p.instances, &instance{
				id:   identifiers.nextUUID(),
				name: fmt.Sprintf("%s-%02d", instanceNames[i], index+1),
			})
		}
		for _, inst := range p.instances {
			// The volume count is the one draw the identifier pass takes from the
			// shape, because how many volumes exist is part of the shape and how
			// many identifiers they cost follows from it.
			for i := range 1 + shape.IntN(2) {
				inst.volumes = append(inst.volumes, &volume{
					id:   identifiers.nextUUID(),
					name: fmt.Sprintf("%s-data-%d", inst.name, i+1),
				})
			}
		}
		for _, inst := range p.instances {
			inst.fip = &floatingIP{id: identifiers.nextUUID()}
		}
		p.spare = &volume{
			id:   identifiers.nextUUID(),
			name: fmt.Sprintf("handover-%02d", index+1),
		}
	}

	shoots := 0
	for _, gp := range newGardenerProjects() {
		gp.tenant = &project{id: identifiers.nextHexID()}
		gp.tenant.userID = identifiers.nextHexID()
		gp.tenant.images = []*image{{id: identifiers.nextUUID(), name: gardenerImageName}}
		for _, s := range gp.shoots {
			s.owner = gp
			// The technical id is what Gardener names a shoot's OpenStack
			// resources after, and every name of the shoot is built from it.
			s.technicalID = "shoot--" + gp.name + "--" + s.name
			s.keypairName = s.technicalID + "-ssh-publickey"
			shoots++
			s.index = shoots
			s.awake = true
			s.networkID = identifiers.nextUUID()
			s.subnetID = identifiers.nextUUID()
			s.routerID = identifiers.nextUUID()
			s.securityGroupID = identifiers.nextUUID()
		}
		g.gardenerProjects = append(g.gardenerProjects, gp)
	}

	g.ciTenant = &project{id: identifiers.nextHexID()}
	g.ciTenant.userID = identifiers.nextHexID()
	g.ciTenant.images = []*image{{id: identifiers.nextUUID(), name: ciImageName}}

	// The networks the tenants are announced on and the zones their records live
	// in. A classic tenant's network has no router of its own, because it
	// pre-exists the month and neutron announces nothing about it.
	for index, p := range g.projects {
		p.network = &network{
			id:       g.noiseIDs.nextUUID(),
			subnetID: g.noiseIDs.nextUUID(),
			name:     fmt.Sprintf("tenant-%02d", index+1),
			cidr:     fmt.Sprintf("192.168.%d.0/24", index+1),
		}
	}
	g.ciTenant.network = &network{
		id:       g.noiseIDs.nextUUID(),
		subnetID: g.noiseIDs.nextUUID(),
		routerID: g.noiseIDs.nextUUID(),
		name:     "ci",
		cidr:     "10.100.0.0/24",
	}
	for _, gp := range g.gardenerProjects {
		gp.zoneID = g.noiseIDs.nextUUID()
		gp.zoneName = gp.name + "." + cloud + ".example."
	}
	return g
}

// tenants returns the keystone projects the month ran in and the Gardener
// projects beside them, in the order the registry is meant to hold them:
// the classic tenants by their index, the CI tenant, then the Gardener tenants
// by their project.
//
// A tenant's name is only ever known here. Nothing on the bus carries one, so
// the world is the one place the registry can be told what a project id is
// called. The method draws from no stream and changes nothing on the generator,
// which is what keeps the month it is called on the month it would have been.
func (g *generator) tenants() ([]Tenant, []GardenerProject) {
	tenants := make([]Tenant, 0, len(g.projects)+1+len(g.gardenerProjects))
	for _, p := range g.projects {
		// The name the tenant's network already carries, so that a registry row
		// and a dumped month call one tenant the same thing.
		tenants = append(tenants, Tenant{
			ID:       p.id,
			Name:     p.network.name,
			Workload: workloadClassic,
		})
	}
	tenants = append(tenants, Tenant{ID: g.ciTenant.id, Name: "ci", Workload: workloadCI})

	projects := make([]GardenerProject, 0, len(g.gardenerProjects))
	for _, gp := range g.gardenerProjects {
		tenants = append(tenants, Tenant{
			ID:       gp.tenant.id,
			Name:     "Infrastructure tenant of " + gp.name,
			Workload: workloadGardener,
		})
		shoots := make([]string, 0, len(gp.shoots))
		for _, s := range gp.shoots {
			shoots = append(shoots, s.name)
		}
		projects = append(projects, GardenerProject{
			Name:     gp.name,
			TenantID: gp.tenant.id,
			Shoots:   shoots,
		})
	}
	return tenants, projects
}

// run generates the month of every workload, one block after another, and tags
// what each block emits with the workload it came from.
//
// The classic tenants come first. Their phases are ordered the way a tenant
// works: the images come first because an instance boots from one, the volumes
// and addresses follow the instances they belong to, and the tear-down comes
// last. The snapshots and the backups of a tenant's volumes, its file shares, its
// bare-metal servers and then its buckets close its block, because they are drawn
// from streams of their own and change nothing the phases before them draw. The
// Gardener projects follow, each shoot walking its own days, and the CI tenant
// comes last, bursting its runners through the working days of the month. The
// daily existence audits close the month, once every workload has put its
// instances into the schedule.
func (g *generator) run() {
	g.workload = workloadClassic
	for index, p := range g.projects {
		g.images(p)
		g.instances(p)
		g.volumes(p)
		g.floatingIPs(p)
		g.deleteFirstInstance(p)
		accepting := g.projects[(index+1)%len(g.projects)]
		g.spareVolume(p, accepting)
		g.copies(p, accepting)
		g.shares(p)
		g.bareMetal(p)
		g.buckets(p)
	}

	g.workload = workloadGardener
	for _, gp := range g.gardenerProjects {
		g.gardener(gp)
	}

	g.workload = workloadCI
	g.ci()

	// The audits are a pass over the finished schedule, because which instances
	// existed on a day is known only once every workload has run. They are the
	// one block that is not tagged here: every audit carries the workload of the
	// instance's create.
	g.audits()
}

// dropBeforeMonth takes every transition that lies before the month out of the
// schedule and marks the fact behind it as dropped. It is the missing-create
// switch: the simulated cloud did emit these transitions, and the bus never
// carried them, so the collector first hears of such a resource through a
// notification from inside the month.
//
// The audits stay. They are a pass over the finished schedule (noise.go) and
// they ran before this one, so an instance whose create was dropped is still
// reported by the daily compute.instance.exists of the month.
func (g *generator) dropBeforeMonth() {
	g.schedule = slices.DeleteFunc(g.schedule, func(t Transition) bool { return t.At.Before(g.from) })
	for i := range g.facts {
		if g.facts[i].at.Before(g.from) {
			g.facts[i].dropped = true
		}
	}
}

// emit records one transition. The project is the one the request ran in, which
// is the owner everywhere except on a transfer, where the accepting project
// makes the request that moves the volume to itself. The effect is what the
// transition leaves behind on its resource, and a booked one goes into the fact
// ledger beside the transition it belongs to.
func (g *generator) emit(at time.Time, eventType, publisherID, resourceID string,
	requester *project, payload map[string]any, e effect,
) {
	g.schedule = append(g.schedule, Transition{
		At:          at,
		EventType:   eventType,
		Exchange:    exchangeFor(eventType),
		Billable:    eventType != imageCreateType,
		Workload:    g.workload,
		PublisherID: publisherID,
		ProjectID:   requester.id,
		UserID:      requester.userID,
		ResourceID:  resourceID,
		Payload:     payload,
	})
	if e.booked {
		g.facts = append(g.facts, fact{
			at:         at,
			eventType:  eventType,
			resourceID: resourceID,
			projectID:  requester.id,
			workload:   g.workload,
			effect:     e,
		})
	}
}

// images gives a project its two images and deletes the second one before the
// month is over, so that every month carries an image that lives through it and
// one that does not. Each image is announced before it has content and uploaded
// shortly after, which is the pair the mapping's skip rule is written for.
func (g *generator) images(p *project) {
	for index, img := range p.images {
		img.createdAt = g.from.Add(span(g.shape, 0, 2*time.Hour))
		uploadedAt := img.createdAt.Add(span(g.shape, 30*time.Second, 120*time.Second))
		// Every quarter gibibyte from one to four.
		img.size = int64(4+g.shape.IntN(13)) * quarterGiB

		g.emit(img.createdAt, imageCreateType, imagePublisher, img.id, p, imageCreatePayload(p, img),
			unbooked)
		g.uploadImage(p, img, uploadedAt)

		if index == len(p.images)-1 {
			deletedAt := g.to.Add(-span(g.shape, day, 7*day))
			g.emit(deletedAt, "image.delete", imagePublisher, img.id, p,
				imageDeletePayload(p, img, deletedAt), deleted)
		}
	}
}

// instances boots the project's servers. The first one is deleted inside the
// month and every other one outlives it, so a month always holds both a
// resource the projection closes and resources it carries forward.
func (g *generator) instances(p *project) {
	for index, inst := range p.instances {
		inst.flavor = largeFlavor
		if index > 0 {
			inst.flavor = flavors[g.shape.IntN(len(flavors))]
		}
		inst.host = computeHosts[g.shape.IntN(len(computeHosts))]
		inst.createdAt = g.from.Add(span(g.shape, 2*time.Hour, 6*time.Hour))
		// The two pre-existing switches start a share of the classic tenants'
		// servers before the month, and the volumes and the address of such a
		// server follow it there. Both the pick and the lead are drawn from
		// the fault stream and never from the shape stream, so a month with a
		// switch on keeps the shape of the month with it off, and a seed whose
		// stream picks nothing yields the month the switches-off run yields.
		if g.preExisting != nil && g.preExisting.IntN(preExistingShare) == 0 {
			inst.createdAt = g.from.Add(-span(g.preExisting, preExistingLeadMin, preExistingLeadMax))
			name := FaultPreExisting
			if g.faults.MissingCreate {
				name = FaultMissingCreate
			}
			g.touch("instance", inst.id, name)
			for _, vol := range inst.volumes {
				g.touch("volume", vol.id, name)
			}
			g.touch("floating_ip", inst.fip.id, name)
		}
		inst.imageID = p.images[g.shape.IntN(len(p.images))].id

		g.createInstance(p, inst, p.network, inst.createdAt)

		// The end bounds what the instance may still report, so the delete
		// instant is drawn here rather than in the tear-down phase that uses it.
		// The last step of a deleted instance lies before the sequence its
		// delete begins with, which is why the bound is the first notification
		// of that sequence and not the delete: a step whose .end would fall
		// inside those five seconds is dropped the way a step at or after the
		// delete is dropped, and no draw moves either way.
		end := g.to
		if index == 0 {
			inst.deletedAt = g.to.Add(-span(g.shape, day, firstInstanceDeleteLead))
			end = inst.deletedAt.Add(-instanceDeleteLead)
		}
		g.lifetime(p, inst, index, end)
	}
}

// lifetime walks one instance through the month: power cycles first, then a
// resize, then a shelve, each a gap apart. The first instance always resizes,
// reverts in the first classic project and confirms in the others, and the
// second always shelves, which is what makes every seed produce every recorded
// notification type instead of most of them.
//
// A step whose last notification would fall at or after the instance's end
// stops the walk. Dropping the rest with it is what keeps a deleted instance
// from reporting anything after its delete, and a step from straddling the
// month's end with only its first half inside the period.
//
// Every step is a pair: its .start half is rendered stepLead before its .end,
// and the bound keeps both halves before the instance's end.
func (g *generator) lifetime(p *project, inst *instance, index int, end time.Time) {
	cursor := inst.createdAt.Add(span(g.shape, time.Hour, 3*day))

	for range 1 + g.shape.IntN(3) {
		poweredOnAt := cursor.Add(span(g.shape, 2*time.Hour, 48*time.Hour))
		if !poweredOnAt.Before(end) {
			return
		}
		g.noise(cursor.Add(-stepLead), "compute.instance.power_off.start", computePublisher(inst),
			inst.id, p, instancePowerPayload(p, inst, "active"))
		g.emit(cursor, "compute.instance.power_off.end", computePublisher(inst), inst.id, p,
			instancePowerPayload(p, inst, "stopped"), alive(stateShutoff, sizeOfInstance(inst)))
		g.noise(poweredOnAt.Add(-stepLead), "compute.instance.power_on.start", computePublisher(inst),
			inst.id, p, instancePowerPayload(p, inst, "stopped"))
		g.emit(poweredOnAt, "compute.instance.power_on.end", computePublisher(inst), inst.id, p,
			instancePowerPayload(p, inst, "active"), alive(stateActive, sizeOfInstance(inst)))
		cursor = poweredOnAt.Add(span(g.shape, time.Hour, 3*day))
	}

	if index == 0 || g.shape.IntN(2) == 0 {
		finishedAt := cursor.Add(resizeDuration)
		settledAt := finishedAt.Add(verifyDuration)
		if !settledAt.Before(end) {
			return
		}
		// The source host reports the flavor the server is leaving in both
		// halves of resize_instance, so both are rendered before the new flavor
		// is drawn. The collector books neither.
		g.noise(cursor.Add(-stepLead), "compute.instance.resize.start", computePublisher(inst),
			inst.id, p, instanceResizePayload(p, inst, "active", g.cloud))
		g.noise(cursor, "compute.instance.resize.end", computePublisher(inst),
			inst.id, p, instanceResizePayload(p, inst, "active", g.cloud))
		previous := inst.flavor
		inst.flavor = otherFlavor(g.shape, inst.flavor)
		g.noise(finishedAt.Add(-stepLead), "compute.instance.finish_resize.start", computePublisher(inst),
			inst.id, p, instanceResizePayload(p, inst, "active", g.cloud))
		g.emit(finishedAt, "compute.instance.finish_resize.end", computePublisher(inst), inst.id, p,
			instanceResizePayload(p, inst, "resized", g.cloud), alive(stateActive, sizeOfInstance(inst)))
		// The first instance of the first project reverts and every other resize
		// is confirmed, which puts both endings into every month without a draw.
		if index == 0 && p == g.projects[0] {
			g.noise(settledAt.Add(-stepLead), "compute.instance.resize.revert.start", computePublisher(inst),
				inst.id, p, instanceResizePayload(p, inst, "resized", g.cloud))
			inst.flavor = previous
			g.emit(settledAt, "compute.instance.resize.revert.end", computePublisher(inst), inst.id, p,
				instanceResizePayload(p, inst, "active", g.cloud), alive(stateActive, sizeOfInstance(inst)))
		} else {
			g.noise(settledAt.Add(-stepLead), "compute.instance.resize.confirm.start", computePublisher(inst),
				inst.id, p, instanceResizePayload(p, inst, "resized", g.cloud))
			g.emit(settledAt, "compute.instance.resize.confirm.end", computePublisher(inst), inst.id, p,
				instanceResizePayload(p, inst, "active", g.cloud), alive(stateActive, sizeOfInstance(inst)))
		}
		// The gap runs from the finish, so the decision moves no later step. Its
		// lower bound has to stay above verifyDuration plus stepLead, or the next
		// step's .start lands at or before the decision.
		cursor = finishedAt.Add(span(g.shape, time.Hour, 3*day))
	}

	if index == 1 || g.shape.IntN(3) == 0 {
		unshelvedAt := cursor.Add(span(g.shape, day, 5*day))
		if !unshelvedAt.Before(end) {
			return
		}
		g.noise(cursor.Add(-stepLead), "compute.instance.shelve_offload.start", computePublisher(inst),
			inst.id, p, instanceShelvePayload(p, inst, "active"))
		g.emit(cursor, "compute.instance.shelve_offload.end", computePublisher(inst), inst.id, p,
			instanceShelvePayload(p, inst, "shelved_offloaded"),
			alive(stateShelved, sizeOfInstance(inst)))
		g.noise(unshelvedAt.Add(-stepLead), "compute.instance.unshelve.start", computePublisher(inst),
			inst.id, p, instanceShelvePayload(p, inst, "shelved_offloaded"))
		g.emit(unshelvedAt, "compute.instance.unshelve.end", computePublisher(inst), inst.id, p,
			instanceShelvePayload(p, inst, "active"), alive(stateActive, sizeOfInstance(inst)))
	}
}

// volumes gives every instance its one or two volumes. Each of them is attached
// to the server it was created for, which cinder announces with the
// volume.attach.end the collector books, so the volume is in-use from there on
// and reports that status in every later notification.
func (g *generator) volumes(p *project) {
	for index, inst := range p.instances {
		for i, vol := range inst.volumes {
			vol.createdAt = inst.createdAt.Add(span(g.shape, 30*time.Second, 300*time.Second))
			vol.sizeGB = volumeSizesGB[g.shape.IntN(len(volumeSizesGB))]
			vol.volumeType = volumeTypes[g.shape.IntN(len(volumeTypes))]

			g.createVolume(p, vol, vol.createdAt)
			g.attach(p, vol, inst, vol.createdAt.Add(attachLag))

			// The first instance's volumes are deleted with it and report nothing
			// in between, which is the shortest volume life a month holds.
			if index > 0 {
				g.changeVolume(p, vol, index == 1 && i == 0)
			}
		}
	}
}

// changeVolume grows a volume and moves it to another type, each on its own
// draw unless the volume is the forced one. Forcing the second instance's first
// volume is what puts a volume.resize.end and a volume.retype into every month
// whatever the seed draws.
func (g *generator) changeVolume(p *project, vol *volume, forced bool) {
	resizes := forced || g.shape.IntN(2) == 0
	retypes := forced || g.shape.IntN(3) == 0

	var resizedAt time.Time
	if resizes {
		resizedAt = g.from.Add(span(g.shape, 3*day, 20*day))
		// The .start half of a resize reports the volume as it still is, which is
		// why it is rendered before the new size is set.
		g.noise(resizedAt.Add(-stepLead), "volume.resize.start", volumePublisher, vol.id, p,
			volumeStatusPayload(p, vol, "extending"))
		vol.sizeGB *= 2
		g.emit(resizedAt, "volume.resize.end", volumePublisher, vol.id, p, volumeStatePayload(p, vol),
			alive(volumeStateOf(vol), volumeSizeOf(vol)))
	}
	if retypes {
		retypedAt := g.from.Add(span(g.shape, 3*day, 20*day))
		// Both instants are drawn from the same span, so a retype that would land
		// on or before the resize is pushed past it: two notifications about one
		// resource in the same second are two the projection cannot order.
		if resizes && !retypedAt.After(resizedAt) {
			retypedAt = resizedAt.Add(time.Second)
		}
		vol.volumeType = otherVolumeType(g.shape, vol.volumeType)
		g.emit(retypedAt, "volume.retype", volumePublisher, vol.id, p, volumeStatePayload(p, vol),
			alive(volumeStateOf(vol), volumeSizeOf(vol)))
	}
}

// floatingIPs gives every instance an address. The third instance's is released
// mid-month, which is a floating IP that is billed for part of the period
// without the instance behind it being deleted.
func (g *generator) floatingIPs(p *project) {
	for index, inst := range p.instances {
		fip := inst.fip
		fip.address = floatingPrefix + strconv.Itoa(1+g.addresses[g.assigned])
		g.assigned++

		createdAt := inst.createdAt.Add(span(g.shape, 10*time.Second, 60*time.Second))
		g.emit(createdAt, "floatingip.create.end", networkPublisher, fip.id, p,
			floatingIPCreatePayload(p, fip, g.networkID), alive(stateActive, floatingIPSizeOf()))

		if index == 2 {
			releasedAt := g.from.Add(span(g.shape, 8*day, 22*day))
			g.emit(releasedAt, "floatingip.delete.end", networkPublisher, fip.id, p,
				floatingIPDeletePayload(fip), deleted)
		}
	}
}

// deleteFirstInstance tears the first instance down in the order a deployment
// does: the address is released, the server is destroyed, and the volumes that
// were attached to it follow one after another. Destroying the server detaches
// them, so no delete here renders a detach of its own.
func (g *generator) deleteFirstInstance(p *project) {
	inst := p.instances[0]

	g.emit(inst.deletedAt.Add(-releaseLead), "floatingip.delete.end", networkPublisher,
		inst.fip.id, p, floatingIPDeletePayload(inst.fip), deleted)
	g.destroyInstance(p, inst, inst.deletedAt)

	for i, vol := range inst.volumes {
		deletedAt := inst.deletedAt.Add(volumeDeleteLead + time.Duration(i)*volumeDeleteGap)
		g.deleteVolume(p, vol, deletedAt)
	}
}

// spareVolume creates the volume that changes hands and hands it to the next
// project. A transfer is the one event that moves a resource from one project
// to another, and both halves of the month have to be billed to the right one.
func (g *generator) spareVolume(p, accepting *project) {
	vol := p.spare
	vol.createdAt = g.from.Add(span(g.shape, 2*time.Hour, 6*time.Hour))
	vol.sizeGB = volumeSizesGB[g.shape.IntN(len(volumeSizesGB))]
	vol.volumeType = volumeTypes[g.shape.IntN(len(volumeTypes))]
	g.createVolume(p, vol, vol.createdAt)

	// The accepting project makes the request and owns the volume from here on,
	// so it is the project in the payload as well as in the request context.
	acceptedAt := g.from.Add(span(g.shape, 10*day, spareTransferBy))
	// The .start half still reports the volume as the old owner's, because it
	// moves with the .end.
	g.noise(acceptedAt.Add(-transferLead), "volume.transfer.accept.start", volumePublisher, vol.id,
		accepting, volumeStatePayload(p, vol))
	g.emit(acceptedAt, "volume.transfer.accept.end", volumePublisher, vol.id, accepting,
		volumeStatePayload(accepting, vol), alive(volumeStateOf(vol), volumeSizeOf(vol)))
}

// span draws a duration from [lo, hi) at whole second granularity. Every
// instant of a month is a whole number of seconds after midnight because of it,
// which is what lets a step that ends before an instance's end stay a full
// second before it: the projection orders events by their timestamp, and two in
// the same second are two it cannot order.
func span(shape *rand.Rand, lo, hi time.Duration) time.Duration {
	return lo + time.Duration(shape.Int64N(int64((hi-lo)/time.Second)))*time.Second
}

// otherFlavor draws a flavor that is not the current one. The draw is over one
// entry less than the catalog and the collision is mapped onto the last entry,
// which keeps every other flavor equally likely.
func otherFlavor(shape *rand.Rand, current flavor) flavor {
	drawn := shape.IntN(len(flavors) - 1)
	if flavors[drawn].name == current.name {
		drawn = len(flavors) - 1
	}
	return flavors[drawn]
}

// otherVolumeType draws a type that is not the current one, the way
// otherFlavor does. A retype onto the type the volume already has would be a
// notification that changes nothing.
func otherVolumeType(shape *rand.Rand, current string) string {
	drawn := shape.IntN(len(volumeTypes) - 1)
	if volumeTypes[drawn] == current {
		drawn = len(volumeTypes) - 1
	}
	return volumeTypes[drawn]
}

// computePublisher is the publisher id of the compute an instance runs on. oslo
// publishes a nova notification under the service name and the host.
func computePublisher(inst *instance) string {
	return "compute." + inst.host
}
