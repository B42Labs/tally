// Package measure stores what each OpenStack instance reserved and used on one
// UTC day. The seconds and the reserved capacity come from the folded history
// of the instance, the used capacity from VictoriaMetrics, through the
// expressions package instanceusage loads. A Measurer given load thresholds
// also counts how long the CPU and the memory of each instance were above a
// share of the smallest size it had on the day.
//
// It is a package of its own because it imports projection, and projection
// imports metrics, whose gauges read package instanceusage.
package measure

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/core/event"
	"github.com/b42labs/tally/internal/core/money"
	"github.com/b42labs/tally/internal/core/timeline"
	"github.com/b42labs/tally/internal/engine/counters"
	"github.com/b42labs/tally/internal/engine/rating"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
)

const (
	// chunkDays is how many days one walk over the instances of a cloud covers.
	// The history of an instance is read once per walk, and the day rows of all
	// of them are held until the walk ends.
	chunkDays = 31
	// pageSize is how many instances one read of the projection lists, and how
	// many histories one read of the events returns.
	pageSize = 1000
	// settle is how long after the end of a day a pass waits before it measures
	// it, so that late samples and late events arrive first.
	settle = 2 * time.Hour
)

const (
	daySeconds = 86400
	// sampleMinutes is the step every query reads its expression at,
	// sampleSeconds the same in seconds, and daySteps how many of those steps a
	// day has.
	sampleMinutes = 5
	sampleSeconds = sampleMinutes * 60
	daySteps      = daySeconds / sampleSeconds
)

// shelvedState is the state an instance reserves nothing in. Nova removed it
// from its host.
const shelvedState = "shelved"

// Vectors runs an instant query and returns every series of its vector,
// implemented by *counters.VMClient.
type Vectors interface {
	QueryVector(ctx context.Context, expr string, at time.Time) ([]counters.Series, error)
}

var _ Vectors = (*counters.VMClient)(nil)

// Day is one UTC day of one cloud a call worked on.
type Day struct {
	Cloud string
	// Day is the instant the day starts at.
	Day time.Time
	// Measured is false for a day with active instances that was left out
	// because the metrics store held too few CPU samples of it.
	Measured bool
	// Instances is how many rows the day was recorded with.
	Instances int
}

// Measurer measures days into the reporting database. Pass is for one caller at
// a time.
type Measurer struct {
	store   *store.Store
	vm      Vectors
	queries instanceusage.Queries
	// load is the two thresholds the time above them is counted under, nil for
	// a Measurer that counts nothing. loadErr says that WithLoad was given one
	// that is no number.
	load    *loadPercents
	loadErr error
	// last is the cloud the previous pass ended on.
	last string
}

// loadPercents are the load thresholds as decimals.
type loadPercents struct{ cpu, memory decimal.Decimal }

// New builds a Measurer that reads the instances and their history from s, runs
// q against vm, and writes the days to s.
func New(s *store.Store, vm Vectors, q instanceusage.Queries) *Measurer {
	return &Measurer{store: s, vm: vm, queries: q}
}

// WithLoad has the Measurer count, per instance and day, the seconds on which
// its CPU and its memory were above the thresholds, and store the thresholds
// with each day it records. A threshold that is no finite number fails every
// later call before it sends a query.
func (m *Measurer) WithLoad(t instanceusage.LoadThresholds) *Measurer {
	var percents [2]decimal.Decimal
	for i, p := range []float64{t.CPUPercent, t.MemoryPercent} {
		// The shortest text that reads back as the float is what the operator
		// wrote, so the stored threshold compares equal to the one of a request.
		percent, err := decimal.NewFromString(strconv.FormatFloat(p, 'f', -1, 64))
		if err != nil {
			m.loadErr = fmt.Errorf("reading the load thresholds: %w", err)
			return m
		}
		percents[i] = percent
	}
	m.load = &loadPercents{cpu: percents[0], memory: percents[1]}
	return m
}

// Days measures every UTC day of [from, to) for one cloud, oldest first. from
// and to are the first instants of a day. With replace it overwrites the days
// that are measured already. Without it, it leaves them and sends no query for
// them, except for a day that was measured before the projection held every
// instance that began by the end of it. Such a day is measured again.
//
// A day with active instances on which the metrics pipeline was down for more
// than half of the day is returned with Measured false, and nothing is written
// for it: a day of zero consumption would be wrong, and the report could judge
// no instance that was active over a window with that day in it. outage says how
// the CPU samples tell such a day. A record the day has already is left, except
// that a call without replace deletes one that was made too early, because it
// keeps the instances it lacks off the report. Where the store holds no sample
// of the day, such a record is deleted only if it holds none either. A day
// another process recorded meanwhile is left out of the result.
//
// Each day is written in a transaction of its own. An error ends the call, and
// the days recorded before it are returned beside it.
func (m *Measurer) Days(ctx context.Context, cloud string, from, to time.Time, replace bool) ([]Day, error) {
	return m.days(ctx, cloud, from, to, replace, time.Time{})
}

// days is Days that starts no further chunk once the deadline has passed. The
// zero deadline bounds nothing.
func (m *Measurer) days(
	ctx context.Context, cloud string, from, to time.Time, replace bool, deadline time.Time,
) ([]Day, error) {
	if m.loadErr != nil {
		return nil, m.loadErr
	}
	exprs, err := render(m.queries, cloud)
	if err != nil {
		return nil, err
	}

	due, err := sqlcgen.New(m.store.Pool()).ListInstanceUsageDueDays(ctx, sqlcgen.ListInstanceUsageDueDaysParams{
		Cloud:        cloud,
		Platform:     instanceusage.Platform,
		ResourceType: instanceusage.ResourceType,
		FromDay:      dateOf(from),
		ToDay:        dateOf(to),
		Replace:      replace,
	})
	if err != nil {
		return nil, fmt.Errorf("listing the days to measure: %w", err)
	}

	var done []Day
	for chunk := range slices.Chunk(due, chunkDays) {
		measured, err := m.chunk(ctx, cloud, exprs, chunk, replace)
		done = append(done, measured...)
		if err != nil || passed(deadline) {
			return done, err
		}
	}
	return done, nil
}

// passed reports whether a deadline that is set has passed.
func passed(deadline time.Time) bool {
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

// Pass measures the last days full UTC days before now the way Days does without
// replace, for every cloud the projection holds an instance of, and then deletes
// the measured days older than retentionDays. A day that ended less than settle
// before now is left to a later pass. So is a day before the first instance
// event of a cloud: it would be recorded with no instance, and a window with
// that day in it judges none.
//
// Once budget is used up the pass starts no further chunk of chunkDays days and
// no further cloud. A chunk that has started is finished, so its days are
// recorded however long the histories of the cloud took to read. The next pass
// starts with the cloud after the one this pass ended on, so a cloud that uses
// up the budget every time does not keep the others from being measured.
//
// A cloud that fails does not stop the others. The errors are joined, each
// naming its cloud, and the days that were recorded are returned beside them.
func (m *Measurer) Pass(
	ctx context.Context, now time.Time, days, retentionDays int, budget time.Duration,
) ([]Day, error) {
	deadline := time.Now().Add(budget)
	q := sqlcgen.New(m.store.Pool())
	clouds, err := q.ListCloudsWithResources(ctx, sqlcgen.ListCloudsWithResourcesParams{
		Platform:     instanceusage.Platform,
		ResourceType: instanceusage.ResourceType,
	})
	if err != nil {
		return nil, fmt.Errorf("listing the clouds to measure: %w", err)
	}

	today := midnight(now)
	from, to := today.AddDate(0, 0, -days), midnight(now.Add(-settle))

	next := 1 + slices.IndexFunc(clouds, func(c sqlcgen.ListCloudsWithResourcesRow) bool { return c.Cloud == m.last })
	var done []Day
	var errs []error
	for _, cloud := range slices.Concat(clouds[next:], clouds[:next]) {
		m.last = cloud.Cloud
		start := from
		if known := midnight(cloud.FirstEventAt.Time); known.After(start) {
			start = known
		}
		measured, err := m.days(ctx, cloud.Cloud, start, to, false, deadline)
		done = append(done, measured...)
		if err != nil {
			errs = append(errs, fmt.Errorf("measuring the instances of %s: %w", cloud.Cloud, err))
		}
		if passed(deadline) {
			break
		}
	}

	if err := q.DeleteInstanceUsageMeasuredDaysBefore(ctx, dateOf(today.AddDate(0, 0, -retentionDays))); err != nil {
		errs = append(errs, fmt.Errorf("deleting the expired days: %w", err))
	}
	return done, errors.Join(errs...)
}

// chunk measures at most chunkDays days. The CPU samples of every day are
// counted before any history is read, and the other vectors of a day are read
// when its turn comes, so one day's vectors are held at a time.
func (m *Measurer) chunk(
	ctx context.Context, cloud string, exprs instanceusage.Queries, due []sqlcgen.ListInstanceUsageDueDaysRow,
	replace bool,
) ([]Day, error) {
	days := make([]time.Time, len(due))
	samples := make([]map[string]string, len(due))
	for i := range due {
		days[i] = due[i].Day.Time
		var err error
		if samples[i], err = m.vector(ctx, "cpu", samplesOver(exprs.CPU), days[i]); err != nil {
			return nil, err
		}
	}
	alive, err := m.instances(ctx, cloud, days, samples)
	if err != nil {
		return nil, err
	}

	var done []Day
	for i, day := range days {
		outage, err := m.outage(ctx, exprs, day, alive[i])
		if err != nil {
			return done, err
		}
		if outage {
			if !replace {
				if err := sqlcgen.New(m.store.Pool()).DeleteInstanceUsageEarlyDay(ctx, sqlcgen.DeleteInstanceUsageEarlyDayParams{
					Cloud: cloud, Day: due[i].Day, KnownInstances: due[i].KnownInstances, Sampled: len(samples[i]) > 0,
				}); err != nil {
					return done, fmt.Errorf("forgetting the early record of %s: %w", day.Format(time.DateOnly), err)
				}
			}
			done = append(done, Day{Cloud: cloud, Day: day})
			continue
		}
		result := Day{Cloud: cloud, Day: day, Instances: len(alive[i].instances)}
		var used usedCapacity
		if len(samples[i]) > 0 {
			if used, err = m.used(ctx, exprs, day, alive[i].instances); err != nil {
				return done, err
			}
			used.samples = samples[i]
		}
		used.measuresEgress = exprs.Egress != ""
		used.countsLoad = m.load != nil

		if result.Measured, err = m.write(ctx, cloud, due[i], alive[i].instances, used, replace); err != nil {
			return done, err
		}
		if result.Measured {
			done = append(done, result)
		}
	}
	return done, nil
}

// usedCapacity is what the metrics store answered for one day: per value the
// text of each instance's sample, by instance id.
type usedCapacity struct {
	samples                                               map[string]string
	meanVCPUs, meanRAM, meanNetwork, meanDisk, meanEgress map[string]string
	peakVCPUs, peakRAM, peakNetwork, peakDisk             map[string]string
	// cpuAbove and memoryAbove are the seconds above the load thresholds of the
	// instances that have a value.
	cpuAbove, memoryAbove map[string]int64
	// measuresEgress says that the deployment has an egress expression, and
	// countsLoad that the Measurer has load thresholds. Both are set for a day
	// without a sample as well.
	measuresEgress, countsLoad bool
}

// used reads the vectors of one day beside the sample count. The egress is read
// only where the deployment has an expression for it, and the time above the
// load thresholds only where the Measurer has them.
func (m *Measurer) used(
	ctx context.Context, exprs instanceusage.Queries, day time.Time, instances []instanceDay,
) (usedCapacity, error) {
	var used usedCapacity
	type query struct {
		key, expr string
		values    *map[string]string
	}
	queries := []query{
		{"cpu", meanOver(exprs.CPU), &used.meanVCPUs},
		{"memory", meanOver(exprs.Memory), &used.meanRAM},
		{"network", meanOver(exprs.Network), &used.meanNetwork},
		{"disk", meanOver(exprs.Disk), &used.meanDisk},
		{"cpu", busiestHour(exprs.CPU), &used.peakVCPUs},
		{"memory", busiestHour(exprs.Memory), &used.peakRAM},
		{"network", busiestHour(exprs.Network), &used.peakNetwork},
		{"disk", busiestHour(exprs.Disk), &used.peakDisk},
	}
	if exprs.Egress != "" {
		queries = append(queries, query{"egress", meanOver(exprs.Egress), &used.meanEgress})
	}
	for _, query := range queries {
		values, err := m.vector(ctx, query.key, query.expr, day)
		if err != nil {
			return usedCapacity{}, err
		}
		*query.values = values
	}
	if m.load == nil {
		return used, nil
	}
	var err error
	if used.cpuAbove, err = m.secondsAbove(ctx, "cpu", exprs.CPU, day, instances,
		func(d instanceDay) decimal.Decimal { return d.smallestVCPUs }, m.load.cpu); err != nil {
		return usedCapacity{}, err
	}
	if used.memoryAbove, err = m.secondsAbove(ctx, "memory", exprs.Memory, day, instances,
		func(d instanceDay) decimal.Decimal { return d.smallestRAMGB }, m.load.memory); err != nil {
		return usedCapacity{}, err
	}
	return used, nil
}

// secondsAbove counts, per instance that was active on the day, the seconds on
// which the expression was above percent of its size of the day, which size
// reads. The size is in the history and not in the metrics store, so no single
// query compares each instance with its own bound. One query reads the highest
// step of every instance, and an instance that never went above its bound
// spent no time above it. The others are counted by one query per distinct
// size, smallest first.
//
// An instance that was never active is left out, and so is one without a size
// of the day or without a highest step that is a number: the first spent no
// time above, and the time of the others is not known.
func (m *Measurer) secondsAbove(
	ctx context.Context, key, expr string, day time.Time, instances []instanceDay,
	size func(instanceDay) decimal.Decimal, percent decimal.Decimal,
) (map[string]int64, error) {
	highest, err := m.vector(ctx, key, highestOver(expr), day)
	if err != nil {
		return nil, err
	}
	seconds := map[string]int64{}
	var above []instanceDay
	for _, d := range instances {
		if d.activeSeconds == 0 || !size(d).IsPositive() {
			continue
		}
		value, err := decimal.NewFromString(highest[d.resourceID])
		if err != nil {
			continue
		}
		if value.GreaterThan(boundOf(size(d), percent)) {
			above = append(above, d)
			continue
		}
		seconds[d.resourceID] = 0
	}

	slices.SortStableFunc(above, func(a, b instanceDay) int { return size(a).Cmp(size(b)) })
	for len(above) > 0 {
		of := size(above[0])
		n := slices.IndexFunc(above, func(d instanceDay) bool { return !size(d).Equal(of) })
		if n < 0 {
			// Every instance left has this size.
			n = len(above)
		}
		steps, err := m.vector(ctx, key, stepsAbove(expr, boundOf(of, percent)), day)
		if err != nil {
			return nil, err
		}
		for _, d := range above[:n] {
			text, ok := steps[d.resourceID]
			if !ok {
				seconds[d.resourceID] = 0
				continue
			}
			if count, err := decimal.NewFromString(text); err == nil {
				seconds[d.resourceID] = min(count.IntPart()*sampleSeconds, d.activeSeconds)
			}
		}
		above = above[n:]
	}
	return seconds, nil
}

// boundOf is percent of a size, the value a step has to be above to count.
func boundOf(size, percent decimal.Decimal) decimal.Decimal {
	return size.Mul(percent).Shift(-2)
}

// outage reports whether the metrics pipeline was down for too much of the day
// to record it: no active instance is covered, or one that was active all day
// was cut short and the store holds samples of any instance on less than half of
// the steps of the day. The second half is the one a fleet needs in which
// instances come and go: one that was deleted before the pipeline went down is
// covered, and says nothing about the hours after it. Where the store holds
// samples on the other steps, the pipeline was up, and the instance that was cut
// short is the report's to call unmeasured.
func (m *Measurer) outage(ctx context.Context, exprs instanceusage.Queries, day time.Time, a aliveOn) (bool, error) {
	if a.active && !a.covered {
		return true, nil
	}
	if !a.wholeCut || a.wholeCovered {
		return false, nil
	}
	series, err := m.vm.QueryVector(ctx, stepsOver(exprs.CPU), day.AddDate(0, 0, 1))
	if err != nil {
		return false, fmt.Errorf("running the cpu query for %s: %w", day.Format(time.DateOnly), err)
	}
	return len(series) == 0 || measuredSeconds(series[0].Value)*2 < daySeconds, nil
}

// vector runs one query at the end of the day and returns its values by
// instance id. A series that names no instance is ignored. Two series of one
// instance are an error, because nothing says which of them is the instance's.
func (m *Measurer) vector(ctx context.Context, key, expr string, day time.Time) (map[string]string, error) {
	series, err := m.vm.QueryVector(ctx, expr, day.AddDate(0, 0, 1))
	if err != nil {
		return nil, fmt.Errorf("running the %s query for %s: %w", key, day.Format(time.DateOnly), err)
	}
	values := make(map[string]string, len(series))
	for _, s := range series {
		id := s.Labels[instanceusage.InstanceLabel]
		if id == "" {
			continue
		}
		if _, ok := values[id]; ok {
			return nil, fmt.Errorf("running the %s query for %s: it returned two series of instance %s",
				key, day.Format(time.DateOnly), id)
		}
		values[id] = s.Value
	}
	return values, nil
}

// The six forms a query is run in. The mean divides by the steps of a day, so
// a step without a sample counts as zero. The range of the busiest hour selects
// the 24 hours that end inside the day, and not the one that ends at its start.
// The samples are counted per instance, and the steps are the ones on which any
// instance has a sample. The highest step is the largest value of an instance
// at any step of the day, and the steps above a bound are counted per instance,
// where a value equal to the bound is not above it. An instance that never went
// above the bound is not in the vector.

func meanOver(expr string) string {
	return fmt.Sprintf("sum_over_time((%s)[1d:%dm]) / %d", expr, sampleMinutes, daySteps)
}

func busiestHour(expr string) string {
	return fmt.Sprintf("max_over_time(avg_over_time((%s)[1h:%dm])[23h30m:1h])", expr, sampleMinutes)
}

func samplesOver(expr string) string {
	return fmt.Sprintf("count_over_time((%s)[1d:%dm])", expr, sampleMinutes)
}

func stepsOver(expr string) string {
	return fmt.Sprintf("count_over_time((count(%s))[1d:%dm])", expr, sampleMinutes)
}

func highestOver(expr string) string {
	return fmt.Sprintf("max_over_time((%s)[1d:%dm])", expr, sampleMinutes)
}

// stepsAbove formats the bound from a decimal, so no text of an event reaches
// the query.
func stepsAbove(expr string, bound decimal.Decimal) string {
	return fmt.Sprintf("count_over_time(((%s) > %s)[1d:%dm])", expr, bound.String(), sampleMinutes)
}

// render substitutes the cloud into the expressions. A missing egress stays
// missing. A cloud name that is not inert in MetricsQL is an error.
func render(q instanceusage.Queries, cloud string) (instanceusage.Queries, error) {
	exprs := []*string{&q.CPU, &q.Memory, &q.Network, &q.Disk}
	if q.Egress != "" {
		exprs = append(exprs, &q.Egress)
	}
	for _, expr := range exprs {
		rendered, err := counters.RenderQuery(*expr, cloud, "", "", 0)
		if err != nil {
			return instanceusage.Queries{}, err
		}
		*expr = rendered
	}
	return q, nil
}

// instanceDay is what the history of one instance says about one day.
type instanceDay struct {
	resourceID string
	// projectID is the owner at the end of the day.
	projectID                     string
	activeSeconds, shutoffSeconds int64
	// reservedVCPUs and reservedRAMGB are the means over the whole day.
	reservedVCPUs, reservedRAMGB decimal.Decimal
	// smallestVCPUs and smallestRAMGB are the smallest size of the day, and zero
	// where no event carried one.
	smallestVCPUs, smallestRAMGB decimal.Decimal
}

// aliveOn is what one walk over the instances of a cloud finds for one day. An
// instance is covered when its CPU samples stand for at least half of its
// active seconds, which is what the report asks of every instance it judges.
type aliveOn struct {
	// instances are the ones alive on the day, ordered by id.
	instances []instanceDay
	// active says that one of them was active, and covered that one of the
	// active ones is covered.
	active, covered bool
	// wholeCovered says that one of those active all day is covered, and
	// wholeCut that one of them has samples and is not.
	wholeCovered, wholeCut bool
}

// add books one instance of the day, with the count of its CPU samples.
func (a *aliveOn) add(d instanceDay, samples string) {
	a.instances = append(a.instances, d)
	if d.activeSeconds == 0 {
		return
	}
	a.active = true
	seconds := int64(measuredSeconds(samples))
	covered, whole := seconds*2 >= d.activeSeconds, d.activeSeconds == daySeconds
	a.covered = a.covered || covered
	a.wholeCovered = a.wholeCovered || whole && covered
	a.wholeCut = a.wholeCut || whole && !covered && seconds > 0
}

// instances folds the history of every instance of the cloud that was alive
// during the days, and returns what it finds per day. samples holds the count
// of the CPU samples per day and instance.
//
// A day without a sample is an outage as soon as one active instance is found,
// so nothing more is collected for it, and the walk ends when every day is one
// of those. Nothing is recorded for such a day, so the next pass asks again.
func (m *Measurer) instances(
	ctx context.Context, cloud string, days []time.Time, samples []map[string]string,
) ([]aliveOn, error) {
	q := sqlcgen.New(m.store.Pool())
	result := make([]aliveOn, len(days))
	open := len(days)
	var after pgtype.Text
	for {
		ids, err := q.ListResourcesAliveIn(ctx, sqlcgen.ListResourcesAliveInParams{
			Cloud:            cloud,
			Platform:         instanceusage.Platform,
			ResourceType:     instanceusage.ResourceType,
			FromTs:           pgtype.Timestamptz{Time: days[0], Valid: true},
			ToTs:             pgtype.Timestamptz{Time: days[len(days)-1].AddDate(0, 0, 1), Valid: true},
			CursorResourceID: after,
			PageSize:         pageSize,
		})
		if err != nil {
			return nil, fmt.Errorf("listing the instances: %w", err)
		}
		err = m.histories(ctx, cloud, ids, func(resourceID string, intervals []timeline.Interval) {
			for i, day := range days {
				if len(samples[i]) == 0 && result[i].active {
					continue
				}
				d, alive := clip(intervals, day)
				if !alive {
					continue
				}
				d.resourceID = resourceID
				result[i].add(d, samples[i][resourceID])
				if len(samples[i]) == 0 && result[i].active {
					open--
				}
			}
		})
		if err != nil {
			return nil, err
		}
		if len(ids) < pageSize || open == 0 {
			return result, nil
		}
		after = pgtype.Text{String: ids[len(ids)-1], Valid: true}
	}
}

// listHistories reads the events of a set of instances, one instance after the
// other, with the columns in the order of sqlcgen.Event. A compressed chunk of
// events is segmented by cloud and type alone, so one read of the set
// decompresses it once, where a read per instance would do so for each.
//
// It is written by hand because a method sqlc generates returns every row at
// once.
const listHistories = `SELECT event_id, timestamp, received_at, event_type, platform, cloud,
       resource_type, resource_id, project_id, source, payload
FROM events
WHERE cloud = $1 AND resource_type = $2 AND resource_id = ANY($3::text[])
ORDER BY resource_id, timestamp, received_at, event_id`

// histories folds the events of a set of instances and hands fold the intervals
// of each instance that has any, ordered by id. The rows are folded as they
// arrive and fold keeps no interval, so the events of one instance are held at a
// time: how many a page of them has is up to the projects that start and stop
// them.
func (m *Measurer) histories(
	ctx context.Context, cloud string, ids []string, fold func(resourceID string, intervals []timeline.Interval),
) error {
	rows, err := m.store.Pool().Query(ctx, listHistories, cloud, instanceusage.ResourceType, ids)
	if err != nil {
		return fmt.Errorf("loading the histories of %d instances: %w", len(ids), err)
	}
	defer rows.Close()

	var events []event.Stored
	for rows.Next() {
		row, err := pgx.RowToStructByPos[sqlcgen.Event](rows)
		if err != nil {
			return fmt.Errorf("loading the histories of %d instances: %w", len(ids), err)
		}
		stored, err := projection.Decode(row)
		if err != nil {
			return fmt.Errorf("loading the history of instance %s: %w", row.ResourceID, err)
		}
		// The rows of one instance follow each other, so its history is complete
		// when the next one begins.
		if len(events) > 0 && events[0].ResourceID != stored.ResourceID {
			fold(events[0].ResourceID, timeline.Build(events).Intervals)
			events = nil
		}
		events = append(events, stored)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("loading the histories of %d instances: %w", len(ids), err)
	}
	if len(events) > 0 {
		fold(events[0].ResourceID, timeline.Build(events).Intervals)
	}
	return nil
}

// clip cuts the intervals of one instance to a day. It reports false for an
// instance that has no interval in it.
//
// The bounds of an interval are cut to whole seconds before they are
// subtracted. Two neighbouring intervals share a bound, so the parts of a day
// the instance lived through add up to the day whatever fraction of a second
// the events between them carry.
func clip(intervals []timeline.Interval, day time.Time) (instanceDay, bool) {
	end := day.AddDate(0, 0, 1)
	var d instanceDay
	alive := false
	for _, interval := range intervals {
		from, to := interval.Start.Truncate(time.Second), end
		if from.Before(day) {
			from = day
		}
		if interval.End != nil && interval.End.Before(end) {
			to = interval.End.Truncate(time.Second)
		}
		seconds := int64(to.Sub(from) / time.Second)
		if seconds <= 0 {
			continue
		}

		alive = true
		d.projectID = interval.ProjectID
		switch interval.State {
		case instanceusage.ActiveState:
			d.activeSeconds += seconds
		case instanceusage.ShutoffState:
			d.shutoffSeconds += seconds
		case shelvedState:
			continue
		}
		vcpus, ramGB := sizeOf(interval.Size, "vcpus"), sizeOf(interval.Size, "ram_gb")
		d.reservedVCPUs = d.reservedVCPUs.Add(vcpus.Mul(decimal.NewFromInt(seconds)))
		d.reservedRAMGB = d.reservedRAMGB.Add(ramGB.Mul(decimal.NewFromInt(seconds)))
		d.smallestVCPUs = smallerSize(d.smallestVCPUs, vcpus)
		d.smallestRAMGB = smallerSize(d.smallestRAMGB, ramGB)
	}
	whole := decimal.NewFromInt(daySeconds)
	d.reservedVCPUs = money.Div(d.reservedVCPUs, whole)
	d.reservedRAMGB = money.Div(d.reservedRAMGB, whole)
	return d, alive
}

// sizeOf is a numeric member of a size, and zero where the member is missing or
// not a JSON number. rating.QuantityOf also reads a string of digits, which a
// reserved size does not count.
func sizeOf(size map[string]any, member string) decimal.Decimal {
	if _, number := size[member].(float64); !number {
		return decimal.Zero
	}
	quantity, _ := rating.QuantityOf(size, member)
	return quantity
}

// smallerSize is the smaller of two sizes, where zero is no size.
func smallerSize(a, b decimal.Decimal) decimal.Decimal {
	if a.IsZero() || b.IsPositive() && b.LessThan(a) {
		return b
	}
	return a
}

// write records one day in one transaction and reports whether it did. It does
// not when the day is recorded already with as many known instances: of two
// processes measuring one day, the second waits for the first to commit and then
// writes nothing. The day carries the load thresholds of the Measurer, or NULL
// without them.
func (m *Measurer) write(
	ctx context.Context, cloud string, due sqlcgen.ListInstanceUsageDueDaysRow, instances []instanceDay,
	used usedCapacity, replace bool,
) (bool, error) {
	day := due.Day.Time
	rows := make([]sqlcgen.InsertInstanceUsageDaysParams, len(instances))
	for i, d := range instances {
		rows[i] = rowOf(cloud, day, d, used)
	}

	recorded := false
	err := m.store.WithTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.DeleteInstanceUsageMeasuredDay(ctx, sqlcgen.DeleteInstanceUsageMeasuredDayParams{
			Cloud: cloud, Day: due.Day, Replace: replace, KnownInstances: due.KnownInstances,
		}); err != nil {
			return err
		}
		measured := sqlcgen.InsertInstanceUsageMeasuredDayParams{
			Cloud: cloud, Day: due.Day, Instances: int32(len(rows)), KnownInstances: due.KnownInstances,
		}
		if m.load != nil {
			measured.LoadCpuPercent, measured.LoadMemoryPercent = numeric(m.load.cpu), numeric(m.load.memory)
		}
		inserted, err := q.InsertInstanceUsageMeasuredDay(ctx, measured)
		if err != nil || inserted == 0 {
			return err
		}
		recorded = true
		_, err = q.InsertInstanceUsageDays(ctx, rows)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("writing the rows of %s: %w", day.Format(time.DateOnly), err)
	}
	return recorded, nil
}

// rowOf joins what the history and the metrics store say about one instance on
// one day. An instance that was never active used nothing, whatever the store
// answered: a Pushgateway repeats the last sample of a stopped instance.
func rowOf(cloud string, day time.Time, d instanceDay, used usedCapacity) sqlcgen.InsertInstanceUsageDaysParams {
	row := sqlcgen.InsertInstanceUsageDaysParams{
		Cloud:           cloud,
		Day:             dateOf(day),
		ResourceID:      d.resourceID,
		ProjectID:       d.projectID,
		ActiveSeconds:   int32(d.activeSeconds),
		ShutoffSeconds:  int32(d.shutoffSeconds),
		MeasuredSeconds: measuredSeconds(used.samples[d.resourceID]),
		ReservedVcpus:   numeric(d.reservedVCPUs),
		ReservedRamGb:   numeric(d.reservedRAMGB),
	}
	if d.smallestVCPUs.IsPositive() {
		row.SmallestVcpus = numeric(d.smallestVCPUs)
	}
	if d.smallestRAMGB.IsPositive() {
		row.SmallestRamGb = numeric(d.smallestRAMGB)
	}
	for _, column := range []struct {
		into   *pgtype.Numeric
		values map[string]string
	}{
		{&row.UsedVcpus, used.meanVCPUs},
		{&row.UsedRamGb, used.meanRAM},
		{&row.UsedNetworkBps, used.meanNetwork},
		{&row.UsedDiskBps, used.meanDisk},
		{&row.PeakVcpus, used.peakVCPUs},
		{&row.PeakRamGb, used.peakRAM},
		{&row.PeakNetworkBps, used.peakNetwork},
		{&row.PeakDiskBps, used.peakDisk},
	} {
		if d.activeSeconds == 0 {
			*column.into = numeric(decimal.Zero)
			continue
		}
		// NaN, an infinity and a missing instance do not parse, and stay NULL.
		if value, err := decimal.NewFromString(column.values[d.resourceID]); err == nil {
			*column.into = numeric(value)
		}
	}
	if used.measuresEgress {
		row.SentBytes = sentBytes(d, used)
	}
	if used.countsLoad {
		row.CpuSecondsAbove = secondsAboveOf(d, used.cpuAbove)
		row.MemorySecondsAbove = secondsAboveOf(d, used.memoryAbove)
	}
	return row
}

// secondsAboveOf is the time an instance spent above a load threshold on the
// day: 0 for an instance that was never active, and NULL where it is not
// known.
func secondsAboveOf(d instanceDay, above map[string]int64) pgtype.Int4 {
	if d.activeSeconds == 0 {
		return pgtype.Int4{Valid: true}
	}
	seconds, ok := above[d.resourceID]
	return pgtype.Int4{Int32: int32(seconds), Valid: ok}
}

// sentBytes is how many bytes an instance sent on the day, rounded to whole
// ones: the mean rate over the day times its seconds. Like the other values, it
// is 0 for an instance that was never active, and NULL where the store has no
// usable rate.
func sentBytes(d instanceDay, used usedCapacity) pgtype.Numeric {
	if d.activeSeconds == 0 {
		return numeric(decimal.Zero)
	}
	rate, err := decimal.NewFromString(used.meanEgress[d.resourceID])
	if err != nil {
		return pgtype.Numeric{}
	}
	return numeric(rate.Mul(decimal.NewFromInt(daySeconds)).Round(0))
}

// measuredSeconds is how much of a day a count of samples stands for, at most
// the whole of it. Text that is no number stands for none.
func measuredSeconds(samples string) int32 {
	count, err := decimal.NewFromString(samples)
	if err != nil {
		return 0
	}
	seconds := count.Mul(decimal.NewFromInt(sampleSeconds))
	return int32(decimal.Min(seconds, decimal.NewFromInt(daySeconds)).IntPart())
}

// midnight is the first instant of the UTC day that holds t.
func midnight(t time.Time) time.Time {
	year, month, day := t.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// dateOf is the DATE a day is stored under.
func dateOf(day time.Time) pgtype.Date {
	return pgtype.Date{Time: day, Valid: true}
}

// numeric is the NUMERIC a decimal is stored as.
func numeric(d decimal.Decimal) pgtype.Numeric {
	return pgtype.Numeric{Int: d.Coefficient(), Exp: d.Exponent(), Valid: true}
}
