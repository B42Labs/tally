package simulator

import "time"

// bucketShapeStream is the second half of the bucket shape generator's state. It
// is a constant, as shapeStream and shareShapeStream are, so that when the
// buckets of a month change and how much they store depends on the seed and on
// the period's calendar alone. The calendar counts because a bucket that grows
// daily draws twice per day: the draws behind it, those of the next tenants
// among them, start at another place of the stream in a month of another
// length.
const bucketShapeStream = 5

// The names of the two buckets a classic tenant holds.
const (
	keptBucket    = "assets"
	emptiedBucket = "exports"
)

// buckets gives a classic tenant two buckets in its month:
//
//  1. assets, created at 50 to 100 GiB, which grows by 0.25 to 5 GiB at one
//     instant of every day after the one it was created on and outlives the
//     month;
//  2. exports, created at 20 to 40 GiB, emptied in the middle of the month and
//     deleted inside it.
//
// Every volume is a whole number of quarter gibibytes, which the four places a
// quantity is rounded to hold exactly, and every range includes both its ends.
//
// The draws are made bucket by bucket and in the order the steps happen, and a
// step draws its instant before its volume. Every draw comes from the bucket
// shape stream, so the month around the buckets is the one it was without them.
//
// The gateway publishes no notification, so the buckets go into the fact ledger
// and not through emit: the oracle states them, and the schedule holds nothing
// about them.
func (g *generator) buckets(p *project) {
	createdAt := g.from.Add(span(g.bucketShape, 1*day, 2*day))
	stored := g.quarters(200, 400)
	g.bookBucket(p, keptBucket, createdAt, alive(stateActive, bucketSizeOf(stored)))
	for midnight := g.from.Add(2 * day); midnight.Before(g.to); midnight = midnight.Add(day) {
		grownAt := midnight.Add(span(g.bucketShape, 0, day))
		stored += g.quarters(1, 20)
		g.bookBucket(p, keptBucket, grownAt, alive(stateActive, bucketSizeOf(stored)))
	}

	createdAt = g.from.Add(span(g.bucketShape, 3*day, 4*day))
	stored = g.quarters(80, 160)
	g.bookBucket(p, emptiedBucket, createdAt, alive(stateActive, bucketSizeOf(stored)))
	emptiedAt := g.from.Add(span(g.bucketShape, 15*day, 16*day))
	g.bookBucket(p, emptiedBucket, emptiedAt, alive(stateActive, bucketSizeOf(0)))
	deletedAt := g.from.Add(span(g.bucketShape, 22*day, 23*day))
	g.bookBucket(p, emptiedBucket, deletedAt, deleted)
}

// quarters draws a volume from fewest to most quarter gibibytes, both of them
// included, and returns it in bytes.
func (g *generator) quarters(fewest, most int) int64 {
	return int64(fewest+g.bucketShape.IntN(most-fewest+1)) * quarterGiB
}

// bookBucket states what a bucket of the project is from the instant at on. The
// fact names no event type, because no notification stands behind it, and names
// its resource type itself for the same reason. The id is the name the gateway
// lists the bucket under, which is its tenant, the project, and its own name.
func (g *generator) bookBucket(p *project, name string, at time.Time, e effect) {
	g.facts = append(g.facts, fact{
		at:           at,
		resourceType: typeBucket,
		resourceID:   p.id + "/" + name,
		projectID:    p.id,
		workload:     g.workload,
		effect:       e,
	})
}
