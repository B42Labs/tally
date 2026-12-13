package simulator

import (
	"math/rand/v2"
	"time"
)

// copyShapeStream is the second half of the copy shape generator's state. It
// is a constant, as shapeStream is, so that when the copies of a month happen
// depends on the seed alone.
const copyShapeStream = 2

// firstSnapshotDeletedBy is how far into the month the snapshot of the first
// instance's first volume is deleted at the latest. It lies before the end of
// the shortest month less firstInstanceDeleteLead, which is the earliest that
// volume is deleted, and TestTheFirstSnapshotGoesBeforeItsVolumeInEveryMonth
// holds it there.
const firstSnapshotDeletedBy = 13 * day

// copyIdentifiers seeds the copy identifier stream, which names the snapshots
// and the backups of a month and hands out the message ids of their booked
// transitions. It is salted the way the identifier stream is, so another cloud
// or another month renames them, and its prefix keeps it from drawing the
// sequence of either other identifier stream.
func copyIdentifiers(seed uint64, cloud string, month time.Time) idReader {
	return idReader{src: rand.New(rand.NewPCG(seed, identifierSalt("copies\x00"+cloud, month)))}
}

// emitCopy is emit for a booked transition of a snapshot or a backup. The mark
// it sets is what sends the transition's message id to the copy identifier
// stream once the month is sorted.
func (g *generator) emitCopy(at time.Time, eventType, publisherID, resourceID string,
	requester *project, payload map[string]any, e effect,
) {
	g.emit(at, eventType, publisherID, resourceID, requester, payload, e)
	g.schedule[len(g.schedule)-1].volumeCopy = true
}

// copies takes two snapshots and two backups in a classic tenant's month:
//
//  1. a snapshot of the first instance's first volume, deleted before that
//     volume is;
//  2. a snapshot of the spare volume, taken by the accepting project once the
//     volume changed hands, which outlives the month;
//  3. a full backup of the first instance's first volume, which outlives the
//     volume it was taken of;
//  4. an incremental backup on top of the full one, deleted inside the month.
//
// The first instance's volumes are deleted with their server no earlier than
// firstInstanceDeleteLead before the month ends, which is past
// firstSnapshotDeletedBy in every month, and the spare volume is transferred
// before spareTransferBy, which is where the second snapshot's window opens.
// Neither volume is ever resized, so every copy takes the size its volume
// holds.
//
// The ids are drawn first, in the order above, and then the instants, row by
// row and a create before its delete. Every draw comes from the two copy
// streams, so the month around the copies is the one it was without them.
func (g *generator) copies(p, accepting *project) {
	vol := p.instances[0].volumes[0]
	spare := p.spare

	before := &snapshot{id: g.copyIDs.nextUUID(), name: vol.name + "-snap", volumeID: vol.id, sizeGB: vol.sizeGB}
	handover := &snapshot{
		id: g.copyIDs.nextUUID(), name: spare.name + "-snap", volumeID: spare.id, sizeGB: spare.sizeGB,
	}
	full := &backup{id: g.copyIDs.nextUUID(), name: vol.name + "-full", volumeID: vol.id, sizeGB: vol.sizeGB}
	incremental := &backup{
		id: g.copyIDs.nextUUID(), name: vol.name + "-incremental", volumeID: vol.id, sizeGB: vol.sizeGB,
		parentID: full.id,
	}

	g.createSnapshot(p, before, g.from.Add(span(g.copyShape, 1*day, 2*day)))
	g.deleteSnapshot(p, before, g.from.Add(span(g.copyShape, firstSnapshotDeletedBy-day, firstSnapshotDeletedBy)))
	g.createSnapshot(accepting, handover, g.from.Add(span(g.copyShape, spareTransferBy, spareTransferBy+day)))
	g.createBackup(p, full, g.from.Add(span(g.copyShape, 2*day, 3*day)))
	g.createBackup(p, incremental, g.from.Add(span(g.copyShape, 8*day, 9*day)))
	g.deleteBackup(p, incremental, g.from.Add(span(g.copyShape, 15*day, 16*day)))
}

// createSnapshot renders the creation of a snapshot whose create.end lies at t.
// The .start is noise, and cinder dates the snapshot at the instant it accepted
// the request, which is the .start's.
func (g *generator) createSnapshot(p *project, s *snapshot, t time.Time) {
	s.createdAt = t.Add(-snapshotCreateLead)
	g.noise(s.createdAt, "snapshot.create.start", snapshotPublisher, s.id, p,
		snapshotPayload(p, s, "creating"))
	g.emitCopy(t, "snapshot.create.end", snapshotPublisher, s.id, p,
		snapshotPayload(p, s, "available"), alive(stateAvailable, snapshotSizeOf(s)))
}

// deleteSnapshot renders the delete of a snapshot whose delete.end lies at t.
func (g *generator) deleteSnapshot(p *project, s *snapshot, t time.Time) {
	g.noise(t.Add(-copyDeleteStartLead), "snapshot.delete.start", snapshotPublisher, s.id, p,
		snapshotPayload(p, s, "deleting"))
	g.emitCopy(t, "snapshot.delete.end", snapshotPublisher, s.id, p,
		snapshotPayload(p, s, "deleted"), deleted)
}

// createBackup renders the creation of a backup whose create.end lies at t,
// dated at the .start the way a snapshot is.
func (g *generator) createBackup(p *project, b *backup, t time.Time) {
	b.createdAt = t.Add(-backupCreateLead)
	g.noise(b.createdAt, "backup.create.start", backupPublisher, b.id, p,
		backupPayload(p, b, "creating"))
	g.emitCopy(t, "backup.create.end", backupPublisher, b.id, p,
		backupPayload(p, b, "available"), alive(stateAvailable, backupSizeOf(b)))
}

// deleteBackup renders the delete of a backup whose delete.end lies at t.
func (g *generator) deleteBackup(p *project, b *backup, t time.Time) {
	g.noise(t.Add(-copyDeleteStartLead), "backup.delete.start", backupPublisher, b.id, p,
		backupPayload(p, b, "deleting"))
	g.emitCopy(t, "backup.delete.end", backupPublisher, b.id, p,
		backupPayload(p, b, "deleted"), deleted)
}
