package simulator

import (
	"math/rand/v2"
	"time"
)

// bareMetalShapeStream is the second half of the bare-metal shape generator's
// state. It is a constant, as shapeStream and shareShapeStream are, so that when
// the bare-metal servers of a month change depends on the seed alone.
const bareMetalShapeStream = 4

// bareMetalIdentifiers seeds the bare-metal identifier stream, which names the
// bare-metal servers of a month and hands out the message ids of their booked
// transitions. It is salted the way the identifier stream is, so another cloud
// or another month renames them, and its prefix keeps it from drawing the
// sequence of any other identifier stream.
func bareMetalIdentifiers(seed uint64, cloud string, month time.Time) idReader {
	return idReader{src: rand.New(rand.NewPCG(seed, identifierSalt("baremetal\x00"+cloud, month)))}
}

// emitBareMetal is emit for a booked transition of a bare-metal server. The mark
// it sets sends the transition's message id to the bare-metal identifier stream
// once the month is sorted, and the type it states on the fact is what the
// oracle books the server under: the notification says compute.instance.*, as it
// does for every nova server.
func (g *generator) emitBareMetal(at time.Time, eventType string, p *project, server *instance,
	payload map[string]any, e effect,
) {
	g.emit(at, eventType, computePublisher(server), server.id, p, payload, e)
	g.schedule[len(g.schedule)-1].bareMetal = true
	g.facts[len(g.facts)-1].resourceType = typeBareMetalServer
}

// bareMetal gives a classic tenant two bare-metal servers in its month:
//
//  1. gpu-01, powered off for a day in the middle of the month, which outlives
//     it;
//  2. gpu-02, deleted inside the month.
//
// The ids are drawn first, in the order above, and then the instants, row by
// row and in the order the steps happen. Every draw comes from the two
// bare-metal streams, so the month around the servers is the one it was without
// them. Nova announces the .start of each step, which is noise, and nothing
// else: neutron plugs no port of a virtual machine and no volume is attached.
func (g *generator) bareMetal(p *project) {
	kept := g.newBareMetalServer(p, "gpu-01")
	scrapped := g.newBareMetalServer(p, "gpu-02")
	p.bareMetal = append(p.bareMetal, kept, scrapped)

	g.createBareMetal(p, kept, g.from.Add(span(g.bareMetalShape, 2*day, 3*day)))
	g.powerBareMetal(p, kept, g.from.Add(span(g.bareMetalShape, 12*day, 13*day)),
		"compute.instance.power_off", "active", "stopped", stateShutoff)
	g.powerBareMetal(p, kept, g.from.Add(span(g.bareMetalShape, 13*day, 14*day)),
		"compute.instance.power_on", "stopped", "active", stateActive)
	g.createBareMetal(p, scrapped, g.from.Add(span(g.bareMetalShape, 5*day, 6*day)))
	g.deleteBareMetal(p, scrapped, g.from.Add(span(g.bareMetalShape, 22*day, 23*day)))
}

// newBareMetalServer names one server. It boots from the project's first image,
// which is the one that outlives the month.
func (g *generator) newBareMetalServer(p *project, name string) *instance {
	return &instance{
		id: g.bareMetalIDs.nextUUID(), name: name, host: bareMetalHost, flavor: bareMetalFlavor,
		imageID: p.images[0].id,
	}
}

// createBareMetal renders the boot of a server whose create.end lies at t.
func (g *generator) createBareMetal(p *project, server *instance, t time.Time) {
	server.createdAt = t
	g.noise(t.Add(-createStartLead), "compute.instance.create.start", computePublisher(server), server.id, p,
		instanceCreateStartPayload(p, server, g.cloud))
	g.emitBareMetal(t, "compute.instance.create.end", p, server,
		instanceCreatePayload(p, server, g.cloud), alive(stateActive, bareMetalSizeOf(server)))
}

// powerBareMetal renders one power change whose .end lies at t: from the state
// nova reports before it to the one it reports after it, booked as state.
func (g *generator) powerBareMetal(p *project, server *instance, t time.Time, step, before, after, state string) {
	g.noise(t.Add(-stepLead), step+".start", computePublisher(server), server.id, p,
		instancePowerPayload(p, server, before))
	g.emitBareMetal(t, step+".end", p, server, instancePowerPayload(p, server, after),
		alive(state, bareMetalSizeOf(server)))
}

// deleteBareMetal renders the delete of a server whose delete.end lies at t.
func (g *generator) deleteBareMetal(p *project, server *instance, t time.Time) {
	g.noise(t.Add(-stepLead), "compute.instance.delete.start", computePublisher(server), server.id, p,
		instanceShelvePayload(p, server, "active"))
	g.emitBareMetal(t, "compute.instance.delete.end", p, server, instanceDeletePayload(p, server, t), deleted)
}
