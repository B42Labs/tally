package simulator

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// billableDigestBeforeBareMetal is the SHA-256 over the billable transitions of
// seed 1 over July 2026 on testCloud that are not of a bare-metal server, one
// line per transition in schedule order. It was taken from the generator as it
// stood before the bare-metal servers joined the month, so it holds the shares
// that billableDigestBeforeShares leaves out.
const billableDigestBeforeBareMetal = "1b0f1801b09931c61b8520f12af69b8404d18688bfd3fe3c7d7b2124a05be7ec"

// TestBareMetalLeavesTheRestOfTheMonthAsItWas is the guard on every stream the
// month drew from before the bare-metal servers joined it. Every instant,
// resource id, and message id the collector books for the rest of the month, the
// copies and the shares included, is the one it booked before, so a deployment
// that replays a month it already ingested gets the same events and deduplicates
// them.
func TestBareMetalLeavesTheRestOfTheMonthAsItWas(t *testing.T) {
	marked := 0
	got := billableDigestWithout(t, func(transition Transition) bool {
		if transition.bareMetal {
			marked++
		}
		return transition.bareMetal
	})

	if got != billableDigestBeforeBareMetal {
		t.Errorf("the billable month of seed 1 hashes to %s, want %s: an instant, a resource id, or "+
			"a message id the collector books moved", got, billableDigestBeforeBareMetal)
	}
	// A month without a marked transition would pass the digest while the servers
	// were never generated.
	if marked == 0 {
		t.Error("the month marks no booked transition as a bare-metal server's, want the servers of " +
			"every classic project")
	}
}

// TestBareMetalServersLiveTheirLivesInEveryMonth holds the bare-metal servers of
// every month of a year against the life baremetal.go gives them, and against
// what the oracle states about them: gpu-01 is active, powered off, and active
// again, and gpu-02 ends inside the month. February is the shortest month, which
// is where that delete lies closest to the month's end.
func TestBareMetalServersLiveTheirLivesInEveryMonth(t *testing.T) {
	for month := time.January; month <= time.December; month++ {
		from := time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 1, 0)
		t.Run(month.String(), func(t *testing.T) {
			generated, err := GenerateMonth(1, from, to, testCloud, Faults{})
			if err != nil {
				t.Fatalf("GenerateMonth(1, %s) error = %v, want nil", from.Format(time.RFC3339), err)
			}

			booked := map[string][]Transition{}
			byID := byResource(generated.Schedule)
			perProject := map[string]int{}
			var order []string
			for _, transition := range generated.Schedule {
				if !transition.bareMetal {
					continue
				}
				if transition.noise || !transition.Billable {
					t.Errorf("%s of %s is marked and not booked, want the mark on booked transitions alone",
						transition.EventType, transition.ResourceID)
				}
				if booked[transition.ResourceID] == nil {
					order = append(order, transition.ResourceID)
					perProject[transition.ProjectID]++
				}
				booked[transition.ResourceID] = append(booked[transition.ResourceID], transition)
			}
			if len(booked) != 2*projectCount {
				t.Fatalf("the month names %d bare-metal servers, want %d", len(booked), 2*projectCount)
			}
			if len(perProject) != projectCount {
				t.Errorf("%d projects hold a bare-metal server, want the %d classic ones", len(perProject),
					projectCount)
			}
			for project, servers := range perProject {
				if servers != 2 {
					t.Errorf("project %s holds %d bare-metal servers, want 2", project, servers)
				}
			}

			kept, scrapped := 0, 0
			for _, id := range order {
				steps := booked[id]
				stated := resourceNamed(t, generated.Oracle, id)
				if stated.ResourceType != typeBareMetalServer {
					t.Errorf("the oracle states %s as %s, want %s", id, stated.ResourceType, typeBareMetalServer)
				}
				switch name, _ := steps[0].Payload["display_name"].(string); name {
				case "gpu-01":
					kept++
					checkBareMetalLife(t, from, byID[id], steps, []bareMetalStep{
						{eventType: "compute.instance.create.end", day: 2, lead: createStartLead},
						{eventType: "compute.instance.power_off.end", day: 12, lead: stepLead},
						{eventType: "compute.instance.power_on.end", day: 13, lead: stepLead},
					})
					checkBareMetalOracle(t, stated, steps, to,
						[]string{stateActive, stateShutoff, stateActive})
				case "gpu-02":
					scrapped++
					checkBareMetalLife(t, from, byID[id], steps, []bareMetalStep{
						{eventType: "compute.instance.create.end", day: 5, lead: createStartLead},
						{eventType: "compute.instance.delete.end", day: 22, lead: stepLead},
					})
					checkBareMetalOracle(t, stated, steps[:1], steps[len(steps)-1].At, []string{stateActive})
				default:
					t.Errorf("the server %s is named %q, want gpu-01 or gpu-02", id, name)
				}
			}
			if kept != projectCount || scrapped != projectCount {
				t.Errorf("the month holds %d gpu-01 and %d gpu-02, want %d of each", kept, scrapped,
					projectCount)
			}
		})
	}
}

// TestAProjectHoldsItsBareMetalServersApartFromItsInstances holds the two lists
// of a project against what the month books: both of its bare-metal servers are
// in the one, and none is in the other.
func TestAProjectHoldsItsBareMetalServersApartFromItsInstances(t *testing.T) {
	g := buildMonth(t, 1)
	booked := map[string]bool{}
	for _, transition := range g.schedule {
		if transition.bareMetal {
			booked[transition.ResourceID] = true
		}
	}

	for _, p := range g.projects {
		if len(p.bareMetal) != 2 {
			t.Errorf("project %s holds %d bare-metal servers, want 2", p.id, len(p.bareMetal))
		}
		for _, server := range p.bareMetal {
			if !booked[server.id] {
				t.Errorf("project %s holds the bare-metal server %s, which the month never books as one",
					p.id, server.id)
			}
		}
		for _, inst := range p.instances {
			if booked[inst.id] {
				t.Errorf("project %s holds the bare-metal server %s among its instances", p.id, inst.id)
			}
		}
	}
}

// bareMetalStep is one booked transition of a bare-metal server's life: its
// type, the day of the month it falls on, counted from zero, and how long before
// it nova announces its start.
type bareMetalStep struct {
	eventType string
	day       int
	lead      time.Duration
}

// checkBareMetalLife holds what a month says about one server, all of it and the
// booked part, to the steps of its life. Every step falls inside its day and
// follows the .start nova announces, and beside those the month carries nothing
// but the daily audits: a scheduler decision, a port or a volume of such a server
// would be a virtual machine's.
func checkBareMetalLife(t *testing.T, from time.Time, all, booked []Transition, want []bareMetalStep) {
	t.Helper()

	id := booked[0].ResourceID
	if len(booked) != len(want) {
		t.Errorf("the server %s books %d steps, want %d", id, len(booked), len(want))
		return
	}
	for i, step := range want {
		got := booked[i]
		if got.EventType != step.eventType {
			t.Errorf("step %d of the server %s is %s, want %s", i, id, got.EventType, step.eventType)
		}
		first := from.AddDate(0, 0, step.day)
		if got.At.Before(first) || !got.At.Before(first.AddDate(0, 0, 1)) {
			t.Errorf("%s of the server %s lies at %s, want it on the day of %s", got.EventType, id,
				got.At.Format(time.RFC3339), first.Format(time.RFC3339))
		}
		start := strings.TrimSuffix(step.eventType, ".end") + ".start"
		if _, ok := has(all, start, got.At.Add(-step.lead)); !ok {
			t.Errorf("the server %s reports %s at %s and no %s %s before it", id, got.EventType,
				got.At.Format(time.RFC3339), start, step.lead)
		}
		for member, value := range map[string]any{
			"instance_type": bareMetalFlavor.name, "vcpus": bareMetalFlavor.vcpus,
			"memory_mb": bareMetalFlavor.memoryMB,
		} {
			if got.Payload[member] != value {
				t.Errorf("%s of the server %s states %s = %v, want %v", got.EventType, id, member,
					got.Payload[member], value)
			}
		}
	}

	starts := 0
	for _, transition := range all {
		switch {
		case transition.bareMetal, transition.EventType == "compute.instance.exists":
		case strings.HasPrefix(transition.EventType, "compute.instance.") &&
			strings.HasSuffix(transition.EventType, ".start") && transition.noise:
			starts++
		default:
			t.Errorf("the server %s reports %s at %s, want its booked steps, their starts, and its audits "+
				"alone", id, transition.EventType, transition.At.Format(time.RFC3339))
		}
	}
	if starts != len(want) {
		t.Errorf("the server %s announces %d starts, want one per booked step, %d", id, starts, len(want))
	}
}

// checkBareMetalOracle holds what the oracle states about one server to the
// steps that opened its intervals: each begins at its step, runs in its state to
// the next one, and carries the size of the bare-metal flavor with its type. The
// last ends at end.
func checkBareMetalOracle(t *testing.T, stated OracleResource, steps []Transition, end time.Time,
	states []string,
) {
	t.Helper()

	if got := statesOf(stated); !slices.Equal(got, states) {
		t.Errorf("the oracle states the server %s as %v, want %v", stated.ResourceID, got, states)
		return
	}
	for i, interval := range stated.Intervals {
		to := end
		if i+1 < len(steps) {
			to = steps[i+1].At
		}
		if !interval.From.Equal(steps[i].At) || !interval.To.Equal(to) {
			t.Errorf("interval %d of the server %s is [%s, %s), want [%s, %s)", i, stated.ResourceID,
				interval.From.Format(time.RFC3339), interval.To.Format(time.RFC3339),
				steps[i].At.Format(time.RFC3339), to.Format(time.RFC3339))
		}
		imageID, _ := interval.Size["image_id"].(string)
		want := bareMetalSizeOf(&instance{flavor: bareMetalFlavor, imageID: imageID})
		if imageID == "" || !reflect.DeepEqual(interval.Size, want) {
			t.Errorf("interval %d of the server %s states the size %v, want %v with the image it was "+
				"booted from", i, stated.ResourceID, interval.Size, want)
		}
		if got := interval.Size["type"]; got != "bm1.gpu" {
			t.Errorf("interval %d of the server %s states type = %v, want the name of its flavor, bm1.gpu",
				i, stated.ResourceID, got)
		}
	}
}

// TestBareMetalReachesForNoOtherStream is the guard on the rule baremetal.go
// exists for, checked on the file the way the shares are: a draw from the shape,
// the identifier, a copy or a share stream moves the rest of the month.
func TestBareMetalReachesForNoOtherStream(t *testing.T) {
	requireOwnStreams(t, "baremetal.go", "bareMetalShape", "bareMetalIDs")
}

// TestBareMetalTakesItsMessageIdsFromItsOwnStream replays the bare-metal
// identifier stream: two ids per classic project name the servers, and the
// message ids of their booked transitions follow in schedule order.
func TestBareMetalTakesItsMessageIdsFromItsOwnStream(t *testing.T) {
	schedule := generateMonth(t, 1, july2026, testCloud)

	stream := bareMetalIdentifiers(1, testCloud, july2026)
	named := map[string]bool{}
	for range 2 * projectCount {
		named[stream.nextUUID()] = true
	}

	marked := 0
	for _, transition := range schedule {
		if !transition.bareMetal {
			continue
		}
		marked++
		if !named[transition.ResourceID] {
			t.Errorf("%s names the server %s, want one of the first %d ids of the bare-metal stream",
				transition.EventType, transition.ResourceID, len(named))
		}
		if want := stream.nextUUID(); transition.MessageID != want {
			t.Fatalf("bare-metal transition %d (%s of %s) carries the message id %s, want %s from the "+
				"bare-metal stream", marked, transition.EventType, transition.ResourceID,
				transition.MessageID, want)
		}
	}
	// Two creates, a power off, a power on and a delete per classic project.
	if want := 5 * projectCount; marked != want {
		t.Errorf("the month marks %d transitions as a bare-metal server's, want %d", marked, want)
	}
}

// TestAFaultOnABareMetalServerNamesItOnTheOraclesResource holds the stream
// switches to the type the oracle keys a bare-metal server by. The notification
// a switch moves says compute.instance.*, and a switch recorded under instance
// would name a resource the oracle does not hold, so the fault would be missing
// from the document a drill explains its differences by.
func TestAFaultOnABareMetalServerNamesItOnTheOraclesResource(t *testing.T) {
	held := 0
	for seed := uint64(1); seed <= 10; seed++ {
		month := faultyMonth(t, seed, Faults{HeldBack: true})
		for _, transition := range month.Held {
			if !transition.bareMetal {
				continue
			}
			held++
			resource := resourceNamed(t, month.Oracle, transition.ResourceID)
			if resource.ResourceType != typeBareMetalServer || !slices.Equal(resource.Faults, []string{FaultHeldBack}) {
				t.Errorf("seed %d holds %s of %s back and the oracle states the server as %s with the faults "+
					"%v, want %s with %q", seed, transition.EventType, transition.ResourceID,
					resource.ResourceType, resource.Faults, typeBareMetalServer, FaultHeldBack)
			}
		}
	}
	if held == 0 {
		t.Error("no seed up to 10 holds a transition of a bare-metal server back, so nothing holds the " +
			"switch to the type the oracle states")
	}
}

// TestNoMetricNamesABareMetalServer holds the metrics of a month to the
// instances. Ceilometer and libvirt report the traffic and the usage of the
// virtual machines a hypervisor runs, and a bare-metal server runs under none.
// The inventory gauges count servers without naming one, so the instances they
// count are held against the oracle's.
func TestNoMetricNamesABareMetalServer(t *testing.T) {
	month := faultyMonth(t, 1, Faults{})
	servers := map[string]bool{}
	for _, resource := range month.Oracle.Resources {
		if resource.ResourceType == typeBareMetalServer {
			servers[resource.ResourceID] = true
		}
	}
	if len(servers) != 2*projectCount {
		t.Fatalf("the oracle states %d bare-metal servers, want %d", len(servers), 2*projectCount)
	}

	traffic, rows := trafficOf(t, month.Oracle, 1, testMetricsInterval)
	usage := usageOf(t, month.Oracle)
	if len(traffic) == 0 || len(rows) == 0 || len(usage) == 0 {
		t.Fatalf("the month places %d traffic samples, %d traffic rows and %d usage samples, want some of "+
			"each: nothing holds the bare-metal servers out of them otherwise", len(traffic), len(rows), len(usage))
	}
	for _, sample := range slices.Concat(traffic, usage) {
		if servers[sample.Labels["resource_id"]] {
			t.Fatalf("%s names the bare-metal server %s, want no sample of one", sample.Name,
				sample.Labels["resource_id"])
		}
	}
	for _, row := range rows {
		if servers[row.ResourceID] {
			t.Errorf("the oracle states traffic of the bare-metal server %s, want none", row.ResourceID)
		}
	}

	// Both servers of every project live ten days into the month.
	at := july2026.AddDate(0, 0, 10)
	instances := 0
	for _, resource := range instancesOf(month.Oracle) {
		if _, ok := statedAt(resource, at); ok {
			instances++
		}
	}
	counted := namedSamples(InventoryAt(month, at), seriesNovaTotalVMs)
	if len(counted) != 1 || counted[0].Value != int64(instances) {
		t.Errorf("%s = %v at %s, want one sample of the %d instances live then", seriesNovaTotalVMs, counted,
			at.Format(time.RFC3339), instances)
	}
}
