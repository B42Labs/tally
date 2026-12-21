package simulator

import (
	"math/rand/v2"
	"time"
)

// shareShapeStream is the second half of the share shape generator's state. It
// is a constant, as shapeStream and copyShapeStream are, so that when the
// shares of a month happen depends on the seed alone.
const shareShapeStream = 3

// shareIdentifiers seeds the share identifier stream, which names the file
// shares of a month and hands out the message ids of their booked transitions.
// It is salted the way the identifier stream is, so another cloud or another
// month renames them, and its prefix keeps it from drawing the sequence of any
// other identifier stream.
func shareIdentifiers(seed uint64, cloud string, month time.Time) idReader {
	return idReader{src: rand.New(rand.NewPCG(seed, identifierSalt("shares\x00"+cloud, month)))}
}

// emitShare is emit for a booked transition of a file share. The mark it sets
// is what sends the transition's message id to the share identifier stream once
// the month is sorted.
func (g *generator) emitShare(at time.Time, eventType, resourceID string, p *project,
	payload map[string]any, e effect,
) {
	g.emit(at, eventType, sharePublisher, resourceID, p, payload, e)
	g.schedule[len(g.schedule)-1].share = true
}

// shares gives a classic tenant two file shares in its month:
//
//  1. data, of the default share type, created at 100 GB, extended to 200 GB
//     and shrunk to 150 GB, which outlives the month;
//  2. scratch, of the replicated share type, created at 50 GB and deleted
//     inside the month.
//
// The ids are drawn first, in the order above, and then the instants, row by
// row and in the order the steps happen. Every draw comes from the two share
// streams, so the month around the shares is the one it was without them.
func (g *generator) shares(p *project) {
	data := &share{id: g.shareIDs.nextUUID(), name: "data", sizeGB: 100, shareType: shareTypeDefault}
	scratch := &share{id: g.shareIDs.nextUUID(), name: "scratch", sizeGB: 50, shareType: shareTypeReplicated}
	p.shares = append(p.shares, data, scratch)

	g.createShare(p, data, g.from.Add(span(g.shareShape, 1*day, 2*day)))
	g.resizeShare(p, data, 200, g.from.Add(span(g.shareShape, 9*day, 10*day)),
		"share.extend.start", "share.extend.end", "extending")
	g.resizeShare(p, data, 150, g.from.Add(span(g.shareShape, 17*day, 18*day)),
		"share.shrink.start", "share.shrink.end", "shrinking")
	g.createShare(p, scratch, g.from.Add(span(g.shareShape, 3*day, 4*day)))
	g.deleteShare(p, scratch, g.from.Add(span(g.shareShape, 20*day, 21*day)))
}

// createShare renders the creation of a share whose create.end lies at t. The
// .start is noise, and manila dates the share at the instant it accepted the
// request, which is the .start's. Both carry the status the share instance had
// while it was created.
func (g *generator) createShare(p *project, s *share, t time.Time) {
	g.noise(t.Add(-shareCreateLead), "share.create.start", sharePublisher, s.id, p,
		sharePayload(p, s, "creating"))
	g.emitShare(t, "share.create.end", s.id, p, sharePayload(p, s, "creating"),
		alive(stateAvailable, shareSizeOf(s)))
}

// resizeShare renders one pair of a resize: the .start at the old size as
// noise, then the .end at the new one, both with the status the share instance
// had while it was resized.
func (g *generator) resizeShare(p *project, s *share, sizeGB int, t time.Time,
	startType, endType, status string,
) {
	g.noise(t.Add(-shareResizeLead), startType, sharePublisher, s.id, p, sharePayload(p, s, status))
	s.sizeGB = sizeGB
	g.emitShare(t, endType, s.id, p, sharePayload(p, s, status), alive(stateAvailable, shareSizeOf(s)))
}

// deleteShare renders the delete of a share whose delete.end lies at t.
func (g *generator) deleteShare(p *project, s *share, t time.Time) {
	g.noise(t.Add(-shareDeleteStartLead), "share.delete.start", sharePublisher, s.id, p,
		sharePayload(p, s, "deleting"))
	g.emitShare(t, "share.delete.end", s.id, p, sharePayload(p, s, "deleting"), deleted)
}
