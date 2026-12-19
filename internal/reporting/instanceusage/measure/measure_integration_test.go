package measure_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/b42labs/tally/internal/engine/counters"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/instanceusage/measure"
	"github.com/b42labs/tally/internal/reporting/projection"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// day is the UTC day the single-day cases measure, and nextDay the one after.
var (
	day     = time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
	nextDay = day.AddDate(0, 0, 1)
)

// queries are the expressions of the tests, short enough to be told apart inside
// the functions the measurement wraps them in. They have no egress, as a file
// written for a release without it.
var queries = instanceusage.Queries{
	CPU:     `cpu{cloud="{cloud}"}`,
	Memory:  `memory{cloud="{cloud}"}`,
	Network: `network{cloud="{cloud}"}`,
	Disk:    `disk{cloud="{cloud}"}`,
}

// egressQueries are the same with an egress.
var egressQueries = func() instanceusage.Queries {
	q := queries
	q.Egress = `egress{cloud="{cloud}"}`
	return q
}()

// daySteps is how many five-minute steps a day has.
const daySteps = 288

// steps is what the fake store holds of one instance and one expression: the
// text of the value at each step of a day, empty for a step without a sample.
type steps func(step int) string

// constant is a value that holds all day.
func constant(value string) steps {
	return func(int) string { return value }
}

// firstHalf is one value until noon and another from then on.
func firstHalf(before, after string) steps {
	return func(step int) string {
		if step < daySteps/2 {
			return before
		}
		return after
	}
}

// untilHour is a value that holds until an hour of the day, with no sample after
// it.
func untilHour(hour int, value string) steps {
	return func(step int) string {
		if step < hour*12 {
			return value
		}
		return ""
	}
}

// held is what the fake store holds of one day: the steps of each instance, per
// expression.
type held struct {
	cpu, memory, network, disk, egress map[string]steps
}

// fakeStore answers the queries of the measurement from the steps it holds. It
// evaluates the functions an expression is wrapped in, so a stored value is
// computed from samples the way VictoriaMetrics computes it.
type fakeStore struct {
	// on is what the store holds of the day that starts at an instant.
	on func(day time.Time) held
	// before runs ahead of every query and may fail it.
	before func(expr string) error

	mu   sync.Mutex
	seen []string
}

func (f *fakeStore) QueryVector(_ context.Context, expr string, at time.Time) ([]counters.Series, error) {
	f.mu.Lock()
	f.seen = append(f.seen, expr)
	f.mu.Unlock()
	if f.before != nil {
		if err := f.before(expr); err != nil {
			return nil, err
		}
	}

	on := f.on(at.AddDate(0, 0, -1))
	var values map[string]steps
	for name, v := range map[string]map[string]steps{
		"cpu": on.cpu, "memory": on.memory, "network": on.network, "disk": on.disk, "egress": on.egress,
	} {
		if strings.Contains(expr, "("+name+"{") {
			values = v
		}
	}

	// The count over all instances is one series without a label.
	if strings.HasPrefix(expr, "count_over_time((count(") && strings.HasSuffix(expr, "))[1d:5m])") {
		text, ok := evaluate(expr, func(step int) string {
			for _, value := range values {
				if value(step) != "" {
					return "1"
				}
			}
			return ""
		})
		if !ok {
			return nil, nil
		}
		return []counters.Series{{Value: text}}, nil
	}

	// The steps above a bound are counted per instance, and an instance with
	// none is not in the vector.
	if inner, ok := strings.CutPrefix(expr, "count_over_time((("); ok {
		bound := decimal.RequireFromString(inner[strings.LastIndex(inner, " > ")+3 : len(inner)-len(")[1d:5m])")])
		series := []counters.Series{}
		for id, value := range values {
			count := 0
			for step := range daySteps {
				if number, err := decimal.NewFromString(value(step)); err == nil && number.GreaterThan(bound) {
					count++
				}
			}
			if count > 0 {
				series = append(series, counters.Series{
					Labels: map[string]string{instanceusage.InstanceLabel: id}, Value: fmt.Sprint(count),
				})
			}
		}
		return series, nil
	}

	series := []counters.Series{}
	for id, value := range values {
		text, ok := evaluate(expr, value)
		if !ok {
			continue
		}
		// What follows a # only tells two series of one instance apart.
		id, _, _ := strings.Cut(id, "#")
		series = append(series, counters.Series{Labels: map[string]string{instanceusage.InstanceLabel: id}, Value: text})
	}
	return series, nil
}

// queried is the queries the store was asked since the last call.
func (f *fakeStore) queried() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := f.seen
	f.seen = nil
	return seen
}

// evaluate applies the function the expression is wrapped in to one day of
// samples. It reports false where the day holds none.
func evaluate(expr string, value steps) (string, bool) {
	count, sum := 0, decimal.Zero
	var busiest, highest *decimal.Decimal
	for hour := range 24 {
		hourCount, hourSum := 0, decimal.Zero
		for step := hour * 12; step < (hour+1)*12; step++ {
			text := value(step)
			if text == "" {
				continue
			}
			count++
			number, err := decimal.NewFromString(text)
			if err != nil {
				return text, true
			}
			hourCount++
			hourSum = hourSum.Add(number)
			if highest == nil || number.GreaterThan(*highest) {
				highest = &number
			}
		}
		sum = sum.Add(hourSum)
		if hourCount > 0 {
			mean := hourSum.Div(decimal.NewFromInt(int64(hourCount)))
			if busiest == nil || mean.GreaterThan(*busiest) {
				busiest = &mean
			}
		}
	}
	if count == 0 {
		return "", false
	}
	switch {
	case strings.HasPrefix(expr, "count_over_time((") && strings.HasSuffix(expr, ")[1d:5m])"):
		return fmt.Sprint(count), true
	case strings.HasPrefix(expr, "sum_over_time((") && strings.HasSuffix(expr, ")[1d:5m]) / 288"):
		return sum.Div(decimal.NewFromInt(daySteps)).String(), true
	case strings.HasPrefix(expr, "max_over_time(avg_over_time((") && strings.HasSuffix(expr, ")[1h:5m])[23h30m:1h])"):
		return busiest.String(), true
	case strings.HasPrefix(expr, "max_over_time((") && strings.HasSuffix(expr, ")[1d:5m])"):
		return highest.String(), true
	default:
		panic("the fake store cannot evaluate " + expr)
	}
}

// busiestDisk is how the query of the busiest hour of the disk begins, the last
// query of a day without an egress or load thresholds.
const busiestDisk = "max_over_time(avg_over_time((disk{"

// holding is a store that holds the same samples on every day.
func holding(h held) *fakeStore {
	return &fakeStore{on: func(time.Time) held { return h }}
}

// everywhere is a store that holds one value of every expression for the
// instances.
func everywhere(value string, ids ...string) held {
	all := map[string]steps{}
	for _, id := range ids {
		all[id] = constant(value)
	}
	return held{cpu: all, memory: all, network: all, disk: all, egress: all}
}

// change is one event of an instance's history.
type change struct {
	at                              time.Time
	eventType, project, state, size string
}

// The sizes of the two flavors the cases use.
const (
	small = `{"vcpus": 2, "ram_gb": 4, "flavor": "small"}`
	large = `{"vcpus": 4, "ram_gb": 8, "flavor": "large"}`
)

// seed writes the history of one instance and folds it into the projection.
func seed(t *testing.T, db storetest.DB, cloud, id string, history ...change) {
	t.Helper()

	err := db.Store.WithTx(t.Context(), func(tx pgx.Tx) error {
		for i, c := range history {
			payload := `{}`
			if c.state != "" {
				payload = fmt.Sprintf(`{"state": %q, "size": %s}`, c.state, c.size)
			}
			if _, err := tx.Exec(t.Context(),
				`INSERT INTO events (event_id, timestamp, event_type, platform, cloud,
				                     resource_type, resource_id, project_id, source, payload)
				 VALUES ($1, $2, $3, 'openstack', $4, 'instance', $5, $6, 'collector', $7)`,
				fmt.Sprintf("%s-%s-%d", cloud, id, i), c.at, c.eventType, cloud, id, c.project, payload); err != nil {
				return err
			}
		}
		return projection.Replay(t.Context(), tx,
			projection.Key{Cloud: cloud, ResourceType: "instance", ResourceID: id}, nil)
	})
	if err != nil {
		t.Fatalf("seeding the instance %s: %v", id, err)
	}
}

// created is an instance of project p-1 that enters its state before the day.
func created(state, size string) change {
	return change{day.AddDate(0, 0, -5), "instance.create", "p-1", state, size}
}

// stored renders the rows of one day, one line per instance, with the numbers
// at four places.
func stored(t *testing.T, s *store.Store, cloud string, on time.Time) []string {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(),
		`SELECT concat_ws(' ', resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		                  'reserved', trim_scale(round(reserved_vcpus, 4)), trim_scale(round(reserved_ram_gb, 4)),
		                  'used', coalesce(trim_scale(round(used_vcpus, 4))::text, '-'),
		                          coalesce(trim_scale(round(used_ram_gb, 4))::text, '-'),
		                  'peak', coalesce(trim_scale(round(peak_vcpus, 4))::text, '-'),
		                          coalesce(trim_scale(round(peak_ram_gb, 4))::text, '-'),
		                          coalesce(trim_scale(round(peak_network_bps, 4))::text, '-'),
		                          coalesce(trim_scale(round(peak_disk_bps, 4))::text, '-'))
		 FROM instance_usage_days WHERE cloud = $1 AND day = $2 ORDER BY resource_id`, cloud, on)
	if err != nil {
		t.Fatalf("reading the day rows: %v", err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("reading the day rows: %v", err)
	}
	return lines
}

// recorded is the days a cloud is measured for, each with its instance count.
func recorded(t *testing.T, s *store.Store, cloud string) []string {
	t.Helper()

	rows, err := s.Pool().Query(t.Context(),
		`SELECT to_char(day, 'YYYY-MM-DD') || ' ' || instances
		 FROM instance_usage_measured_days WHERE cloud = $1 ORDER BY day`, cloud)
	if err != nil {
		t.Fatalf("reading the measured days: %v", err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("reading the measured days: %v", err)
	}
	return lines
}

// render writes the days a call returned, one entry each.
func render(days []measure.Day) []string {
	lines := []string{}
	for _, d := range days {
		lines = append(lines, fmt.Sprintf("%s %s %t %d", d.Cloud, d.Day.Format(time.DateOnly), d.Measured, d.Instances))
	}
	return lines
}

// measureDay measures the one day of the cases, and fails the test when the
// call does.
func measureDay(t *testing.T, db storetest.DB, vm measure.Vectors, cloud string, replace bool) []measure.Day {
	t.Helper()

	days, err := measure.New(db.Store, vm, queries).Days(t.Context(), cloud, day, nextDay, replace)
	if err != nil {
		t.Fatalf("Days() error = %v, want nil", err)
	}
	return days
}

func assertLines(t *testing.T, what string, got, want []string) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s =\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestDays(t *testing.T) {
	db := storetest.NewDB(t)
	noon := day.Add(12 * time.Hour)

	t.Run("stores one row per instance alive on the day", func(t *testing.T) {
		const cloud = "os-rows"
		seed(t, db, cloud, "active", created("active", small))
		seed(t, db, cloud, "resized", created("active", small),
			change{noon, "instance.update", "p-2", "active", large})
		seed(t, db, cloud, "shelved", created("active", small),
			change{noon, "instance.update", "p-1", "shelved", small})
		seed(t, db, cloud, "shutoff", created("shutoff", small))
		seed(t, db, cloud, "deleted-before", created("active", small),
			change{day.AddDate(0, 0, -1), "instance.delete", "p-1", "", ""})
		seed(t, db, cloud, "created-after", change{nextDay, "instance.create", "p-1", "active", small})

		vm := holding(held{
			cpu: map[string]steps{
				"active": constant("0.5"), "resized": firstHalf("1", "3"), "shelved": firstHalf("2", ""),
			},
			memory: map[string]steps{
				"active": constant("1"), "resized": constant("2"), "shelved": firstHalf("4", ""),
			},
			network: map[string]steps{
				"active": constant("100"), "resized": constant("200"), "shelved": firstHalf("300", ""),
			},
			disk: map[string]steps{
				"active": constant("10"), "resized": constant("20"), "shelved": firstHalf("30", ""),
			},
		})
		assertLines(t, "Days()", render(measureDay(t, db, vm, cloud, false)), []string{"os-rows 2026-07-10 true 4"})
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"active p-1 86400 0 86400 reserved 2 4 used 0.5 1 peak 0.5 1 100 10",
			"resized p-2 86400 0 86400 reserved 3 6 used 2 2 peak 3 2 200 20",
			"shelved p-1 43200 0 43200 reserved 1 2 used 1 2 peak 2 4 300 30",
			"shutoff p-1 0 86400 0 reserved 2 4 used 0 0 peak 0 0 0 0",
		})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), []string{"2026-07-10 4"})
	})

	t.Run("spreads half a day of use over the whole of it", func(t *testing.T) {
		const cloud = "os-half"
		stopped := change{noon, "instance.update", "p-1", "shutoff", small}
		seed(t, db, cloud, "flat", created("active", small), stopped)
		seed(t, db, cloud, "silent", created("active", small), stopped)

		h := everywhere("1", "flat", "silent")
		h.cpu = map[string]steps{"flat": firstHalf("2", "0"), "silent": firstHalf("2", "")}
		measureDay(t, db, holding(h), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"flat p-1 43200 43200 86400 reserved 2 4 used 1 1 peak 2 1 1 1",
			"silent p-1 43200 43200 43200 reserved 2 4 used 1 1 peak 2 1 1 1",
		})
	})

	t.Run("stores zeros for a day shut off, whatever the store repeats", func(t *testing.T) {
		const cloud = "os-repeated"
		seed(t, db, cloud, "stopped", created("shutoff", small))
		measureDay(t, db, holding(everywhere("7", "stopped")), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"stopped p-1 0 86400 86400 reserved 2 4 used 0 0 peak 0 0 0 0",
		})
	})

	t.Run("stores NULL where the store has no usable value", func(t *testing.T) {
		const cloud = "os-null"
		seed(t, db, cloud, "missing", created("active", small))
		seed(t, db, cloud, "nan", created("active", small))
		seed(t, db, cloud, "whole", created("active", small))

		h := everywhere("1", "whole", "nan")
		h.memory = map[string]steps{"whole": constant("1"), "nan": constant("NaN")}
		h.network = map[string]steps{"whole": constant("1"), "nan": constant("+Inf")}
		measureDay(t, db, holding(h), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"missing p-1 86400 0 0 reserved 2 4 used - - peak - - - -",
			"nan p-1 86400 0 86400 reserved 2 4 used 1 - peak 1 - - 1",
			"whole p-1 86400 0 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
		})
	})

	t.Run("counts a size member that is no number as zero", func(t *testing.T) {
		const cloud = "os-sizeless"
		seed(t, db, cloud, "absent", created("active", `{"ram_gb": 4}`))
		seed(t, db, cloud, "text", created("active", `{"vcpus": "2", "ram_gb": 4.5}`))
		measureDay(t, db, holding(everywhere("1", "absent", "text")), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"absent p-1 86400 0 86400 reserved 0 4 used 1 1 peak 1 1 1 1",
			"text p-1 86400 0 86400 reserved 0 4.5 used 1 1 peak 1 1 1 1",
		})
	})

	t.Run("a change at a fraction of a second loses none of the day", func(t *testing.T) {
		const cloud = "os-fraction"
		seed(t, db, cloud, "i-1", created("active", small),
			change{noon.Add(400 * time.Millisecond), "instance.update", "p-1", "shutoff", small},
			change{noon.Add(time.Hour + 900*time.Millisecond), "instance.update", "p-1", "active", small})
		measureDay(t, db, holding(everywhere("1", "i-1")), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 82800 3600 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
		})
	})

	t.Run("ignores a series without an instance id", func(t *testing.T) {
		const cloud = "os-unnamed"
		seed(t, db, cloud, "i-1", created("active", small))
		// Every series of the store is unnamed, so no sample is of an instance.
		days := measureDay(t, db, holding(everywhere("1", "")), cloud, false)
		assertLines(t, "Days()", render(days), []string{"os-unnamed 2026-07-10 false 0"})
	})

	t.Run("refuses two series of one instance", func(t *testing.T) {
		const cloud = "os-twice"
		seed(t, db, cloud, "i-1", created("active", small))
		h := everywhere("1", "i-1")
		h.network = map[string]steps{"i-1#a": constant("1"), "i-1#b": constant("2")}
		_, err := measure.New(db.Store, holding(h), queries).Days(t.Context(), cloud, day, nextDay, false)
		const want = "running the network query for 2026-07-10: it returned two series of instance i-1"
		if err == nil || err.Error() != want {
			t.Errorf("Days() error = %v, want %q", err, want)
		}
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)
	})

	t.Run("leaves out a day without a sample until samples exist", func(t *testing.T) {
		const cloud = "os-outage"
		seed(t, db, cloud, "i-1", created("active", small))
		days := measureDay(t, db, holding(held{}), cloud, false)
		assertLines(t, "Days() without samples", render(days), []string{"os-outage 2026-07-10 false 0"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)

		samples := holding(everywhere("1", "i-1"))
		days = measureDay(t, db, samples, cloud, false)
		assertLines(t, "Days() with samples", render(days), []string{"os-outage 2026-07-10 true 1"})

		// A day that is measured survives a later outage, even when it is to
		// be replaced.
		days = measureDay(t, db, holding(held{}), cloud, true)
		assertLines(t, "Days() replacing without samples", render(days), []string{"os-outage 2026-07-10 false 0"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), []string{"2026-07-10 1"})
	})

	t.Run("leaves out a day the samples cover less than half of", func(t *testing.T) {
		const cloud = "os-cut"
		seed(t, db, cloud, "whole-1", created("active", small))
		seed(t, db, cloud, "whole-2", created("active", small))
		// The samples of these two cover the time they were active, and end with
		// it. That says nothing about the rest of the day.
		seed(t, db, cloud, "deleted", created("active", small),
			change{day.Add(8 * time.Hour), "instance.delete", "p-1", "", ""})
		seed(t, db, cloud, "stopped", created("active", small),
			change{day.Add(9 * time.Hour), "instance.update", "p-1", "shutoff", small})

		ids := []string{"whole-1", "whole-2", "deleted", "stopped"}
		until := func(hour int) *fakeStore {
			h := everywhere("1", ids...)
			h.cpu = map[string]steps{}
			for _, id := range ids {
				h.cpu[id] = untilHour(hour, "1")
			}
			h.cpu["deleted"] = untilHour(8, "1")
			return holding(h)
		}
		assertLines(t, "Days() with samples until nine", render(measureDay(t, db, until(9), cloud, false)),
			[]string{"os-cut 2026-07-10 false 0"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)

		// Half of the day is what the report asks of an instance it judges.
		assertLines(t, "Days() with samples until noon", render(measureDay(t, db, until(12), cloud, false)),
			[]string{"os-cut 2026-07-10 true 4"})
	})

	t.Run("forgets a day recorded before a sync that is left out after it", func(t *testing.T) {
		const cloud = "os-late-fleet"
		// The metrics begin at 14:00, and the first instance Tally hears of was
		// created five minutes later.
		seed(t, db, cloud, "i-new", change{day.Add(14*time.Hour + 5*time.Minute), "instance.create", "p-1", "active", small})
		from := func(first int) steps {
			return func(step int) string {
				if step < first {
					return ""
				}
				return "1"
			}
		}
		h := everywhere("1", "i-new", "i-old")
		h.cpu = map[string]steps{"i-new": from(14*12 + 1), "i-old": from(14 * 12)}
		assertLines(t, "Days() before the sync", render(measureDay(t, db, holding(h), cloud, false)),
			[]string{"os-late-fleet 2026-07-10 true 1"})

		seed(t, db, cloud, "i-old", created("active", small))
		assertLines(t, "Days() after the sync", render(measureDay(t, db, holding(h), cloud, false)),
			[]string{"os-late-fleet 2026-07-10 false 0"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), nil)
	})

	t.Run("forgets a day recorded before a sync that never had a sample", func(t *testing.T) {
		const cloud = "os-late-silent"
		// The one instance known before the sync was shut off all day, so the day
		// is recorded although the metrics are not connected yet.
		seed(t, db, cloud, "i-new", created("shutoff", small))
		assertLines(t, "Days() before the sync", render(measureDay(t, db, holding(held{}), cloud, false)),
			[]string{"os-late-silent 2026-07-10 true 1"})

		seed(t, db, cloud, "i-old", created("active", small))
		assertLines(t, "Days() after the sync", render(measureDay(t, db, holding(held{}), cloud, false)),
			[]string{"os-late-silent 2026-07-10 false 0"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)
	})

	t.Run("leaves out a day whose samples cover no instance, with none active all day", func(t *testing.T) {
		const cloud = "os-cut-short"
		seed(t, db, cloud, "i-1", created("active", small),
			change{day.Add(20 * time.Hour), "instance.update", "p-1", "shutoff", small})
		h := everywhere("1", "i-1")
		h.cpu = map[string]steps{"i-1": untilHour(9, "1")}
		assertLines(t, "Days()", render(measureDay(t, db, holding(h), cloud, false)),
			[]string{"os-cut-short 2026-07-10 false 0"})
	})

	t.Run("records a day on which only some instances have samples", func(t *testing.T) {
		const cloud = "os-patchy"
		seed(t, db, cloud, "silent", created("active", small))
		seed(t, db, cloud, "short", created("active", small),
			change{noon, "instance.delete", "p-1", "", ""})
		h := everywhere("1", "short")
		h.cpu = map[string]steps{"short": untilHour(12, "1")}
		assertLines(t, "Days()", render(measureDay(t, db, holding(h), cloud, false)),
			[]string{"os-patchy 2026-07-10 true 2"})
	})

	t.Run("records a day on which one instance has thin samples and the pipeline was up", func(t *testing.T) {
		const cloud = "os-thin"
		seed(t, db, cloud, "bastion", created("active", small))
		seed(t, db, cloud, "stopped", created("shutoff", small))
		// Four runners of five hours each, one after the other, with every sample.
		h := everywhere("1", "bastion")
		h.cpu = map[string]steps{"bastion": untilHour(8, "1")}
		for n := range 4 {
			id, from, to := fmt.Sprintf("runner-%d", n), 5*n, 5*(n+1)
			seed(t, db, cloud, id,
				change{day.Add(time.Duration(from) * time.Hour), "instance.create", "p-1", "active", small},
				change{day.Add(time.Duration(to) * time.Hour), "instance.delete", "p-1", "", ""})
			h.cpu[id] = func(step int) string {
				if step < from*12 || step >= to*12 {
					return ""
				}
				return "1"
			}
		}
		assertLines(t, "Days()", render(measureDay(t, db, holding(h), cloud, false)),
			[]string{"os-thin 2026-07-10 true 6"})
		rows := stored(t, db.Store, cloud, day)
		if want := "bastion p-1 86400 0 28800 "; len(rows) != 6 || !strings.HasPrefix(rows[0], want) {
			t.Errorf("the rows = %q, want six that start with %q", rows, want)
		}
	})

	t.Run("stores the smallest size of a day beside the mean", func(t *testing.T) {
		const cloud = "os-smallest"
		seed(t, db, cloud, "enlarged", created("active", small),
			change{noon, "instance.update", "p-1", "active", large})
		seed(t, db, cloud, "known-late", created("active", `{}`),
			change{day.Add(18 * time.Hour), "instance.update", "p-1", "active", large})
		seed(t, db, cloud, "shrunk", created("active", large),
			change{noon, "instance.update", "p-1", "shutoff", small})
		seed(t, db, cloud, "sizeless", created("active", `{}`))
		measureDay(t, db, holding(everywhere("1", "enlarged", "known-late", "shrunk", "sizeless")), cloud, false)

		rows, err := db.Store.Pool().Query(t.Context(),
			`SELECT concat_ws(' ', resource_id, trim_scale(reserved_vcpus), trim_scale(reserved_ram_gb),
			                  coalesce(smallest_vcpus::text, '-'), coalesce(smallest_ram_gb::text, '-'))
			 FROM instance_usage_days WHERE cloud = $1 ORDER BY resource_id`, cloud)
		if err != nil {
			t.Fatalf("reading the sizes: %v", err)
		}
		sizes, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("reading the sizes: %v", err)
		}
		assertLines(t, "the sizes", sizes, []string{"enlarged 3 6 2 4", "known-late 1 2 4 8", "shrunk 3 6 2 4", "sizeless 0 0 - -"})
	})

	t.Run("keeps the size of an instance in error reserved", func(t *testing.T) {
		const cloud = "os-error"
		seed(t, db, cloud, "i-1", created("active", small),
			change{noon, "instance.update", "p-1", "error", small})
		measureDay(t, db, holding(everywhere("1", "i-1")), cloud, false)
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 43200 0 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
		})
	})

	t.Run("records a day on which every instance was shut off without a sample", func(t *testing.T) {
		const cloud = "os-asleep"
		seed(t, db, cloud, "i-1", created("shutoff", small))
		vm := holding(held{})
		days := measureDay(t, db, vm, cloud, false)
		assertLines(t, "Days()", render(days), []string{"os-asleep 2026-07-10 true 1"})
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 0 86400 0 reserved 2 4 used 0 0 peak 0 0 0 0",
		})
		if got := len(vm.queried()); got != 1 {
			t.Errorf("queries for a day without a sample = %d, want the sample count alone", got)
		}
	})

	t.Run("records a day on which no instance was alive", func(t *testing.T) {
		const cloud = "os-empty-day"
		seed(t, db, cloud, "i-1", change{nextDay.Add(time.Hour), "instance.create", "p-1", "active", small})
		days := measureDay(t, db, holding(held{}), cloud, false)
		assertLines(t, "Days()", render(days), []string{"os-empty-day 2026-07-10 true 0"})
	})

	t.Run("leaves a measured day alone, and overwrites it on demand", func(t *testing.T) {
		const cloud = "os-replace"
		seed(t, db, cloud, "i-1", created("active", small))
		measureDay(t, db, holding(everywhere("1", "i-1")), cloud, false)

		vm := holding(everywhere("2", "i-1"))
		assertLines(t, "Days() again", render(measureDay(t, db, vm, cloud, false)), []string{})
		if got := vm.queried(); len(got) != 0 {
			t.Errorf("queries for a measured day = %v, want none", got)
		}
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 86400 0 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
		})

		assertLines(t, "Days() replacing", render(measureDay(t, db, vm, cloud, true)), []string{"os-replace 2026-07-10 true 1"})
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 86400 0 86400 reserved 2 4 used 2 2 peak 2 2 2 2",
		})
	})

	t.Run("two calls over one day leave one set of rows", func(t *testing.T) {
		const cloud = "os-replicas"
		seed(t, db, cloud, "i-1", created("active", small))

		// Both calls run their last query before either writes.
		var ready sync.WaitGroup
		ready.Add(2)
		vm := holding(everywhere("1", "i-1"))
		vm.before = func(expr string) error {
			if strings.HasPrefix(expr, busiestDisk) {
				ready.Done()
				ready.Wait()
			}
			return nil
		}

		results := make([][]measure.Day, 2)
		errs := make([]error, 2)
		var calls sync.WaitGroup
		for i := range results {
			calls.Go(func() {
				results[i], errs[i] = measure.New(db.Store, vm, queries).Days(t.Context(), cloud, day, nextDay, false)
			})
		}
		calls.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the days both calls recorded", render(slices.Concat(results...)), []string{"os-replicas 2026-07-10 true 1"})
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"i-1 p-1 86400 0 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
		})
	})

	t.Run("two calls over one day measured too early rewrite it once", func(t *testing.T) {
		const cloud = "os-replicas-late"
		seed(t, db, cloud, "i-1", created("active", small))
		vm := holding(everywhere("1", "i-1", "i-2"))
		measureDay(t, db, vm, cloud, false)
		seed(t, db, cloud, "i-2", created("active", small))

		// Both calls run their last query before either writes.
		var ready sync.WaitGroup
		ready.Add(2)
		vm.before = func(expr string) error {
			if strings.HasPrefix(expr, busiestDisk) {
				ready.Done()
				ready.Wait()
			}
			return nil
		}
		results := make([][]measure.Day, 2)
		errs := make([]error, 2)
		var calls sync.WaitGroup
		for i := range results {
			calls.Go(func() {
				results[i], errs[i] = measure.New(db.Store, vm, queries).Days(t.Context(), cloud, day, nextDay, false)
			})
		}
		calls.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the days both calls recorded", render(slices.Concat(results...)),
			[]string{"os-replicas-late 2026-07-10 true 2"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), []string{"2026-07-10 2"})
	})

	t.Run("walks a range longer than one chunk in order", func(t *testing.T) {
		const cloud = "os-range"
		seed(t, db, cloud, "i-1", change{day, "instance.create", "p-1", "active", small})
		days, err := measure.New(db.Store, holding(everywhere("1", "i-1")), queries).
			Days(t.Context(), cloud, day, day.AddDate(0, 0, 33), false)
		if err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		if len(days) != 33 {
			t.Fatalf("Days() = %d days, want 33", len(days))
		}
		for i, d := range days {
			if !d.Day.Equal(day.AddDate(0, 0, i)) || !d.Measured || d.Instances != 1 {
				t.Errorf("Days()[%d] = %+v, want the measured day %s with one instance", i, d, day.AddDate(0, 0, i))
			}
		}
	})

	t.Run("returns the days recorded before a query that fails", func(t *testing.T) {
		const cloud = "os-midway"
		seed(t, db, cloud, "i-1", created("active", small))
		down := errors.New("connection refused")
		disk := 0
		vm := holding(everywhere("1", "i-1"))
		vm.before = func(expr string) error {
			if strings.HasPrefix(expr, busiestDisk) {
				if disk++; disk == 2 {
					return down
				}
			}
			return nil
		}
		days, err := measure.New(db.Store, vm, queries).Days(t.Context(), cloud, day, day.AddDate(0, 0, 3), false)
		if !errors.Is(err, down) || !strings.Contains(err.Error(), "running the disk query for 2026-07-11: ") {
			t.Errorf("Days() error = %v, want it to name the query and to wrap the cause", err)
		}
		assertLines(t, "Days()", render(days), []string{"os-midway 2026-07-10 true 1"})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), []string{"2026-07-10 1"})
	})

	t.Run("pages past the first thousand instances", func(t *testing.T) {
		const cloud = "os-paged"
		for _, statement := range []string{
			`INSERT INTO events (event_id, timestamp, event_type, platform, cloud, resource_type, resource_id, project_id, payload)
			 SELECT 'paged-' || n, $2, 'instance.create', 'openstack', $1, 'instance', 'i-' || n, 'p-1',
			        '{"state": "shutoff", "size": {"vcpus": 1, "ram_gb": 1}}'
			 FROM generate_series(1, 1001) n`,
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                last_event_type, last_event_at, first_event_at)
			 SELECT $1, 'openstack', 'instance', 'i-' || n, 'p-1', 'shutoff', 'instance.create', $2, $2
			 FROM generate_series(1, 1001) n`,
		} {
			if _, err := db.Store.Pool().Exec(t.Context(), statement, cloud, day.AddDate(0, 0, -1)); err != nil {
				t.Fatalf("seeding the instances: %v", err)
			}
		}
		days := measureDay(t, db, holding(held{}), cloud, false)
		assertLines(t, "Days()", render(days), []string{"os-paged 2026-07-10 true 1001"})
		if got := len(stored(t, db.Store, cloud, day)); got != 1001 {
			t.Errorf("rows of the day = %d, want 1001", got)
		}

		// One active instance on the first page settles a day without a sample.
		// The history of the last instance, on the second page, cannot be read,
		// so a walk that went on would fail.
		seed(t, db, cloud, "a-1", created("active", small))
		if _, err := db.Store.Pool().Exec(t.Context(),
			`UPDATE events SET payload = '[]' WHERE cloud = $1 AND resource_id = 'i-999'`, cloud); err != nil {
			t.Fatalf("breaking the history of the last instance: %v", err)
		}
		assertLines(t, "Days() replacing without samples", render(measureDay(t, db, holding(held{}), cloud, true)),
			[]string{"os-paged 2026-07-10 false 0"})
		_, err := measure.New(db.Store, holding(everywhere("1", "a-1")), queries).
			Days(t.Context(), cloud, day, nextDay, true)
		if err == nil || !strings.HasPrefix(err.Error(), "loading the history of instance i-999: ") {
			t.Errorf("Days() replacing with samples error = %v, want the history it could not read", err)
		}
	})
}

// TestDaysSentBytes covers the one value with an optional expression.
func TestDaysSentBytes(t *testing.T) {
	db := storetest.NewDB(t)
	// sent renders the sent bytes of the day, one line per instance.
	sent := func(t *testing.T, cloud string) []string {
		t.Helper()

		rows, err := db.Store.Pool().Query(t.Context(),
			`SELECT resource_id || ' ' || coalesce(sent_bytes::text, '-')
			 FROM instance_usage_days WHERE cloud = $1 AND day = $2 ORDER BY resource_id`, cloud, day)
		if err != nil {
			t.Fatalf("reading the sent bytes: %v", err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("reading the sent bytes: %v", err)
		}
		return lines
	}
	measureWith := func(t *testing.T, q instanceusage.Queries, vm measure.Vectors, cloud string) error {
		t.Helper()

		_, err := measure.New(db.Store, vm, q).Days(t.Context(), cloud, day, nextDay, false)
		return err
	}

	t.Run("stores the mean rate over the day times its seconds", func(t *testing.T) {
		const cloud = "os-sent"
		ids := []string{"constant", "half", "fraction", "stopped", "silent", "nan"}
		for _, id := range ids {
			state := "active"
			if id == "stopped" {
				state = "shutoff"
			}
			seed(t, db, cloud, id, created(state, small))
		}
		h := everywhere("1", ids...)
		h.egress = map[string]steps{
			"constant": constant("1000"),
			"half":     firstHalf("1000", ""),
			"fraction": constant("0.00001"),
			// A Pushgateway repeats the last sample of a stopped instance.
			"stopped": constant("1000"),
			"nan":     constant("NaN"),
		}
		if err := measureWith(t, egressQueries, holding(h), cloud); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the sent bytes", sent(t, cloud), []string{
			"constant 86400000", "fraction 1", "half 43200000", "nan -", "silent -", "stopped 0",
		})
	})

	t.Run("stores 0 on a day shut off without a sample", func(t *testing.T) {
		const cloud = "os-sent-asleep"
		seed(t, db, cloud, "i-1", created("shutoff", small))
		if err := measureWith(t, egressQueries, holding(held{}), cloud); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the sent bytes", sent(t, cloud), []string{"i-1 0"})
	})

	t.Run("stores NULL without an egress expression and measures the rest", func(t *testing.T) {
		const cloud = "os-sent-older"
		seed(t, db, cloud, "active", created("active", small))
		seed(t, db, cloud, "stopped", created("shutoff", small))
		vm := holding(everywhere("1", "active", "stopped"))
		if err := measureWith(t, queries, vm, cloud); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the sent bytes", sent(t, cloud), []string{"active -", "stopped -"})
		assertLines(t, "the rows", stored(t, db.Store, cloud, day), []string{
			"active p-1 86400 0 86400 reserved 2 4 used 1 1 peak 1 1 1 1",
			"stopped p-1 0 86400 86400 reserved 2 4 used 0 0 peak 0 0 0 0",
		})
		if got := len(vm.queried()); got != 9 {
			t.Errorf("queries of the day = %d, want the nine without an egress", got)
		}
	})

	t.Run("records nothing of a day whose egress query fails", func(t *testing.T) {
		const cloud = "os-sent-down"
		seed(t, db, cloud, "i-1", created("active", small))
		down := errors.New("connection refused")
		vm := holding(everywhere("1", "i-1"))
		vm.before = func(expr string) error {
			if strings.Contains(expr, "egress{") {
				return down
			}
			return nil
		}
		err := measureWith(t, egressQueries, vm, cloud)
		const want = "running the egress query for 2026-07-10: connection refused"
		if !errors.Is(err, down) || err.Error() != want {
			t.Errorf("Days() error = %v, want %q", err, want)
		}
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)
	})
}

// defaultLoad is the load thresholds a deployment has by default.
var defaultLoad = instanceusage.LoadThresholds{CPUPercent: 90, MemoryPercent: 90}

// forHours is one value for the first hours of the day and another after them.
func forHours(hours int, value, after string) steps {
	return func(step int) string {
		if step < hours*12 {
			return value
		}
		return after
	}
}

// TestDaysLoad covers the time above the load thresholds and the mean rates.
func TestDaysLoad(t *testing.T) {
	db := storetest.NewDB(t)
	noon := day.Add(12 * time.Hour)

	// loads renders the load columns of the day, one line per instance.
	loads := func(t *testing.T, cloud string) []string {
		t.Helper()

		rows, err := db.Store.Pool().Query(t.Context(),
			`SELECT concat_ws(' ', resource_id,
			                  coalesce(cpu_seconds_above::text, '-'), coalesce(memory_seconds_above::text, '-'),
			                  coalesce(trim_scale(used_network_bps)::text, '-'),
			                  coalesce(trim_scale(used_disk_bps)::text, '-'))
			 FROM instance_usage_days WHERE cloud = $1 AND day = $2 ORDER BY resource_id`, cloud, day)
		if err != nil {
			t.Fatalf("reading the load columns: %v", err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("reading the load columns: %v", err)
		}
		return lines
	}
	// thresholds renders the thresholds the days of a cloud were counted under.
	thresholds := func(t *testing.T, cloud string) []string {
		t.Helper()

		rows, err := db.Store.Pool().Query(t.Context(),
			`SELECT concat_ws(' ', to_char(day, 'YYYY-MM-DD'),
			                  coalesce(load_cpu_percent::text, '-'), coalesce(load_memory_percent::text, '-'))
			 FROM instance_usage_measured_days WHERE cloud = $1 ORDER BY day`, cloud)
		if err != nil {
			t.Fatalf("reading the thresholds: %v", err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("reading the thresholds: %v", err)
		}
		return lines
	}
	measureLoad := func(t *testing.T, vm measure.Vectors, cloud string) {
		t.Helper()

		if _, err := measure.New(db.Store, vm, queries).WithLoad(defaultLoad).
			Days(t.Context(), cloud, day, nextDay, false); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
	}
	// counting is the queries that count the steps above a bound.
	counting := func(queried []string) []string {
		return slices.DeleteFunc(queried, func(q string) bool { return !strings.HasPrefix(q, "count_over_time(((") })
	}

	t.Run("counts each size against a bound of its own", func(t *testing.T) {
		const cloud = "os-bounds"
		seed(t, db, cloud, "large", created("active", large))
		seed(t, db, cloud, "small", created("active", small))
		seed(t, db, cloud, "small-2", created("active", small))
		h := everywhere("1", "large", "small", "small-2")
		h.cpu = map[string]steps{
			"large": forHours(6, "3.88", "2"), "small": forHours(6, "3.88", "2"), "small-2": forHours(3, "3.88", "1"),
		}
		vm := holding(h)
		measureLoad(t, vm, cloud)
		// The two small instances share one query, and each gets its own count.
		assertLines(t, "the load columns", loads(t, cloud),
			[]string{"large 21600 0 1 1", "small 86400 0 1 1", "small-2 10800 0 1 1"})
		assertLines(t, "the counting queries", counting(vm.queried()), []string{
			`count_over_time(((cpu{cloud="os-bounds"}) > 1.8)[1d:5m])`,
			`count_over_time(((cpu{cloud="os-bounds"}) > 3.6)[1d:5m])`,
		})
	})

	t.Run("a highest step equal to the bound is not above it", func(t *testing.T) {
		const cloud = "os-equal"
		seed(t, db, cloud, "i-1", created("active", large))
		h := everywhere("1", "i-1")
		h.cpu = map[string]steps{"i-1": constant("3.6")}
		vm := holding(h)
		measureLoad(t, vm, cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{"i-1 0 0 1 1"})
		assertLines(t, "the counting queries", counting(vm.queried()), []string{})
	})

	t.Run("holds a resized day to the smaller size", func(t *testing.T) {
		const cloud = "os-resized"
		seed(t, db, cloud, "i-1", created("active", small), change{noon, "instance.update", "p-1", "active", large})
		h := everywhere("1", "i-1")
		h.cpu = map[string]steps{"i-1": constant("2")}
		vm := holding(h)
		measureLoad(t, vm, cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{"i-1 86400 0 1 1"})
		assertLines(t, "the counting queries", counting(vm.queried()), []string{
			`count_over_time(((cpu{cloud="os-resized"}) > 1.8)[1d:5m])`,
		})
	})

	t.Run("counts at most the active seconds", func(t *testing.T) {
		const cloud = "os-short"
		seed(t, db, cloud, "i-1", created("active", small),
			change{day.Add(6 * time.Hour), "instance.update", "p-1", "shutoff", small})
		h := everywhere("1", "i-1")
		h.cpu = map[string]steps{"i-1": constant("2")}
		h.memory = map[string]steps{"i-1": constant("4")}
		measureLoad(t, holding(h), cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{"i-1 21600 21600 1 1"})
	})

	t.Run("stores zeros for a day shut off, whatever the store repeats", func(t *testing.T) {
		const cloud = "os-load-asleep"
		seed(t, db, cloud, "stopped", created("shutoff", small))
		measureLoad(t, holding(everywhere("7", "stopped")), cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{"stopped 0 0 0 0"})
	})

	t.Run("stores NULL where the time above is not known", func(t *testing.T) {
		const cloud = "os-load-null"
		ids := []string{"whole", "cpu-missing", "cpu-nan", "no-vcpus", "memory-missing", "memory-nan", "no-ram"}
		for _, id := range ids {
			size := small
			switch id {
			case "no-vcpus":
				size = `{"ram_gb": 4}`
			case "no-ram":
				size = `{"vcpus": 2}`
			}
			seed(t, db, cloud, id, created("active", size))
		}
		h := everywhere("1", ids...)
		h.cpu = maps.Clone(h.cpu)
		h.memory = maps.Clone(h.memory)
		delete(h.cpu, "cpu-missing")
		h.cpu["cpu-nan"] = constant("NaN")
		delete(h.memory, "memory-missing")
		h.memory["memory-nan"] = constant("NaN")
		measureLoad(t, holding(h), cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{
			"cpu-missing - 0 1 1",
			"cpu-nan - 0 1 1",
			"memory-missing 0 - 1 1",
			"memory-nan 0 - 1 1",
			"no-ram 0 - 1 1",
			"no-vcpus - 0 1 1",
			"whole 0 0 1 1",
		})
	})

	t.Run("stores the mean disk and network rate of the day", func(t *testing.T) {
		const cloud = "os-rates"
		seed(t, db, cloud, "i-1", created("active", small))
		seed(t, db, cloud, "silent", created("active", small))
		h := everywhere("1", "i-1", "silent")
		h.network = map[string]steps{"i-1": firstHalf("1000", "")}
		h.disk = map[string]steps{"i-1": constant("10")}
		measureLoad(t, holding(h), cloud)
		assertLines(t, "the load columns", loads(t, cloud), []string{"i-1 0 0 500 10", "silent 0 0 - -"})
	})

	t.Run("stores the thresholds with the day", func(t *testing.T) {
		const cloud = "os-thresholds"
		seed(t, db, cloud, "i-1", created("active", small))
		vm := holding(everywhere("1", "i-1"))
		if _, err := measure.New(db.Store, vm, queries).
			WithLoad(instanceusage.LoadThresholds{CPUPercent: 80, MemoryPercent: 85.5}).
			Days(t.Context(), cloud, day, nextDay, false); err != nil {
			t.Fatalf("Days() error = %v, want nil", err)
		}
		assertLines(t, "the thresholds", thresholds(t, cloud), []string{"2026-07-10 80 85.5"})
		if got := len(vm.queried()); got != 11 {
			t.Errorf("queries of the day = %d, want the eleven without an egress and with no instance above", got)
		}
	})

	t.Run("counts nothing without thresholds", func(t *testing.T) {
		const cloud = "os-uncounted"
		seed(t, db, cloud, "i-1", created("active", small))
		seed(t, db, cloud, "stopped", created("shutoff", small))
		vm := holding(everywhere("2", "i-1", "stopped"))
		measureDay(t, db, vm, cloud, false)
		assertLines(t, "the thresholds", thresholds(t, cloud), []string{"2026-07-10 - -"})
		assertLines(t, "the load columns", loads(t, cloud), []string{"i-1 - - 2 2", "stopped - - 0 0"})
		for _, q := range vm.queried() {
			if strings.HasPrefix(q, "max_over_time((") || strings.HasPrefix(q, "count_over_time(((") {
				t.Errorf("query %q sent without thresholds", q)
			}
		}
	})

	t.Run("refuses a threshold that is no number before any query", func(t *testing.T) {
		const cloud = "os-nan-threshold"
		seed(t, db, cloud, "i-1", created("active", small))
		vm := holding(everywhere("1", "i-1"))
		_, err := measure.New(db.Store, vm, queries).
			WithLoad(instanceusage.LoadThresholds{CPUPercent: math.NaN(), MemoryPercent: 90}).
			Days(t.Context(), cloud, day, nextDay, false)
		if err == nil || !strings.HasPrefix(err.Error(), "reading the load thresholds: ") {
			t.Errorf("Days() error = %v, want the thresholds it could not read", err)
		}
		if got := vm.queried(); len(got) != 0 {
			t.Errorf("queries = %v, want none", got)
		}
	})

	for _, tc := range []struct{ name, prefix string }{
		{"the highest step", "max_over_time((cpu{"},
		{"the steps above", "count_over_time(((cpu{"},
	} {
		t.Run("records nothing of a day whose query of "+tc.name+" fails", func(t *testing.T) {
			cloud := "os-load-down-" + strings.ReplaceAll(tc.name, " ", "-")
			seed(t, db, cloud, "i-1", created("active", small))
			down := errors.New("connection refused")
			h := everywhere("1", "i-1")
			h.cpu = map[string]steps{"i-1": constant("2")}
			vm := holding(h)
			vm.before = func(expr string) error {
				if strings.HasPrefix(expr, tc.prefix) {
					return down
				}
				return nil
			}
			_, err := measure.New(db.Store, vm, queries).WithLoad(defaultLoad).
				Days(t.Context(), cloud, day, nextDay, false)
			const want = "running the cpu query for 2026-07-10: connection refused"
			if !errors.Is(err, down) || err.Error() != want {
				t.Errorf("Days() error = %v, want %q", err, want)
			}
			assertLines(t, "the measured days", recorded(t, db.Store, cloud), nil)
			assertLines(t, "the rows", stored(t, db.Store, cloud, day), nil)
		})
	}
}

func TestPass(t *testing.T) {
	db := storetest.NewDB(t)
	ctx := t.Context()
	// now is three hours into the day after day, so day has settled.
	now := nextDay.Add(3 * time.Hour)

	t.Run("asks nothing without an instance", func(t *testing.T) {
		for name, m := range map[string]func(measure.Vectors) *measure.Measurer{
			"without thresholds": func(vm measure.Vectors) *measure.Measurer { return measure.New(db.Store, vm, queries) },
			"with thresholds": func(vm measure.Vectors) *measure.Measurer {
				return measure.New(db.Store, vm, queries).WithLoad(defaultLoad)
			},
		} {
			t.Run(name, func(t *testing.T) {
				vm := holding(held{})
				days, err := m(vm).Pass(ctx, now, 3, 90, time.Hour)
				if err != nil || len(days) != 0 {
					t.Errorf("Pass() = %v, %v, want no day and no error", render(days), err)
				}
				if got := vm.queried(); len(got) != 0 {
					t.Errorf("queries = %v, want none", got)
				}
			})
		}
	})

	seed(t, db, "os-a", "i-1", created("active", small))

	t.Run("leaves a day to settle for two hours", func(t *testing.T) {
		m := measure.New(db.Store, holding(everywhere("1", "i-1")), queries)
		days, err := m.Pass(ctx, nextDay.Add(2*time.Hour-time.Second), 3, 90, time.Hour)
		if err != nil {
			t.Fatalf("Pass() error = %v, want nil", err)
		}
		assertLines(t, "Pass() just before two hours", render(days),
			[]string{"os-a 2026-07-08 true 1", "os-a 2026-07-09 true 1"})

		// The two days before are measured, so only the day that settled is.
		if days, err = m.Pass(ctx, nextDay.Add(2*time.Hour), 3, 90, time.Hour); err != nil {
			t.Fatalf("Pass() error = %v, want nil", err)
		}
		assertLines(t, "Pass() at two hours", render(days), []string{"os-a 2026-07-10 true 1"})
	})

	t.Run("deletes the days past the retention with their rows", func(t *testing.T) {
		old := day.AddDate(0, 0, -100)
		for _, statement := range []string{
			`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
			 VALUES ('os-gone', $1, 1, 1), ('os-gone', $1::date + 11, 0, 1)`,
			`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
			                                  measured_seconds, reserved_vcpus, reserved_ram_gb)
			 VALUES ('os-gone', $1, 'i-old', 'p-1', 0, 86400, 0, 1, 1)`,
		} {
			if _, err := db.Store.Pool().Exec(ctx, statement, old); err != nil {
				t.Fatalf("seeding the old day: %v", err)
			}
		}
		// The second day is the oldest one a retention of 90 days keeps.
		if _, err := measure.New(db.Store, holding(held{}), queries).Pass(ctx, now, 3, 90, time.Hour); err != nil {
			t.Fatalf("Pass() error = %v, want nil", err)
		}
		assertLines(t, "the measured days", recorded(t, db.Store, "os-gone"),
			[]string{old.AddDate(0, 0, 11).Format(time.DateOnly) + " 0"})
		assertLines(t, "the rows", stored(t, db.Store, "os-gone", old), nil)
		assertLines(t, "the measured days inside the retention", recorded(t, db.Store, "os-a"),
			[]string{"2026-07-08 1", "2026-07-09 1", "2026-07-10 1"})
	})

	t.Run("measures the other clouds when one fails", func(t *testing.T) {
		seed(t, db, "os-b", "i-1", created("active", small))
		seed(t, db, "os-c", "i-1", created("active", small))
		seed(t, db, `os-"quoted"`, "i-1", created("active", small))
		down := errors.New("connection refused")
		vm := holding(everywhere("1", "i-1"))
		vm.before = func(expr string) error {
			if strings.Contains(expr, `cloud="os-b"`) {
				return down
			}
			return nil
		}

		days, err := measure.New(db.Store, vm, queries).Pass(ctx, now, 1, 90, time.Hour)
		assertLines(t, "Pass()", render(days), []string{"os-c 2026-07-10 true 1"})
		if !errors.Is(err, down) {
			t.Fatalf("Pass() error = %v, want it to wrap the cause", err)
		}
		lines := strings.Split(err.Error(), "\n")
		if len(lines) != 2 {
			t.Fatalf("Pass() error = %q, want one line per failed cloud", err)
		}
		for i, want := range []string{
			`measuring the instances of os-"quoted": the cloud "os-\"quoted\"" holds a character`,
			"measuring the instances of os-b: running the cpu query for 2026-07-10: connection refused",
		} {
			if !strings.HasPrefix(lines[i], want) {
				t.Errorf("Pass() error line %d = %q, want it to start with %q", i, lines[i], want)
			}
		}
		assertLines(t, "the measured days of the failed cloud", recorded(t, db.Store, "os-b"), nil)
	})

	t.Run("measures the other clouds when the load query of one fails", func(t *testing.T) {
		seed(t, db, "os-d", "i-1", created("active", small))
		seed(t, db, "os-e", "i-1", created("active", small))
		down := errors.New("connection refused")
		vm := holding(everywhere("1", "i-1"))
		vm.before = func(expr string) error {
			if strings.HasPrefix(expr, `max_over_time((cpu{cloud="os-d"}`) {
				return down
			}
			return nil
		}

		days, err := measure.New(db.Store, vm, queries).WithLoad(defaultLoad).Pass(ctx, now, 1, 90, time.Hour)
		assertLines(t, "Pass() of the two clouds", render(slices.DeleteFunc(days, func(d measure.Day) bool {
			return d.Cloud != "os-d" && d.Cloud != "os-e"
		})), []string{"os-e 2026-07-10 true 1"})
		if !errors.Is(err, down) {
			t.Fatalf("Pass() error = %v, want it to wrap the cause", err)
		}
		const want = "measuring the instances of os-d: running the cpu query for 2026-07-10: "
		if !slices.ContainsFunc(strings.Split(err.Error(), "\n"), func(line string) bool {
			return strings.HasPrefix(line, want)
		}) {
			t.Errorf("Pass() error = %q, want a line that starts with %q", err, want)
		}
		assertLines(t, "the measured days of the failed cloud", recorded(t, db.Store, "os-d"), nil)
	})

	t.Run("records no day before the first event of a cloud", func(t *testing.T) {
		const cloud = "os-connected"
		m := measure.New(db.Store, holding(everywhere("1", "i-1", "i-2")), queries)
		measuredOf := func(now time.Time) []string {
			days, err := m.Pass(ctx, now, 3, 90, time.Hour)
			if err != nil && strings.Contains(err.Error(), cloud) {
				t.Fatalf("Pass() error = %v, want none of %s", err, cloud)
			}
			return render(slices.DeleteFunc(days, func(d measure.Day) bool { return d.Cloud != cloud }))
		}

		// The first notification of the cloud came in an hour ago.
		seed(t, db, cloud, "i-1", change{now.Add(-time.Hour), "instance.create", "p-1", "active", small})
		assertLines(t, "Pass() before the sync", measuredOf(now), []string{})

		// The sync books an instance the cloud has run for days.
		seed(t, db, cloud, "i-2", created("active", small))
		assertLines(t, "Pass() after the sync", measuredOf(now), []string{
			"os-connected 2026-07-08 true 1", "os-connected 2026-07-09 true 1", "os-connected 2026-07-10 true 1",
		})
	})

	t.Run("measures the days again that were recorded before the sync of a cloud", func(t *testing.T) {
		const cloud = "os-synced-late"
		vm := holding(everywhere("1", "i-1", "i-2"))
		m := measure.New(db.Store, vm, queries)
		measuredOf := func() []string {
			days, err := m.Pass(ctx, now, 3, 90, time.Hour)
			if err != nil && strings.Contains(err.Error(), cloud) {
				t.Fatalf("Pass() error = %v, want none of %s", err, cloud)
			}
			return render(slices.DeleteFunc(days, func(d measure.Day) bool { return d.Cloud != cloud }))
		}

		// The first notification came in on July 9, and the sync runs two days
		// later.
		seed(t, db, cloud, "i-1", change{day.Add(-9 * time.Hour), "instance.update", "p-1", "active", small})
		assertLines(t, "Pass() before the sync", measuredOf(),
			[]string{"os-synced-late 2026-07-09 true 1", "os-synced-late 2026-07-10 true 1"})
		assertLines(t, "Pass() again before the sync", measuredOf(), []string{})

		seed(t, db, cloud, "i-2", created("active", small))
		vm.on = func(time.Time) held { return held{} }
		assertLines(t, "Pass() after the sync, without samples", measuredOf(), []string{
			"os-synced-late 2026-07-08 false 0", "os-synced-late 2026-07-09 false 0", "os-synced-late 2026-07-10 false 0",
		})
		assertLines(t, "the measured days", recorded(t, db.Store, cloud), []string{"2026-07-09 1", "2026-07-10 1"})

		vm.on = func(time.Time) held { return everywhere("1", "i-1", "i-2") }
		assertLines(t, "Pass() after the sync", measuredOf(), []string{
			"os-synced-late 2026-07-08 true 1", "os-synced-late 2026-07-09 true 2", "os-synced-late 2026-07-10 true 2",
		})
		assertLines(t, "Pass() after that", measuredOf(), []string{})
	})
}

func TestPassBudget(t *testing.T) {
	db := storetest.NewDB(t)
	first := day.AddDate(0, 0, -39)
	for _, cloud := range []string{"os-a", "os-b"} {
		seed(t, db, cloud, "i-1", change{first, "instance.create", "p-1", "active", small})
	}
	m := measure.New(db.Store, holding(everywhere("1", "i-1")), queries)
	counts := func() string {
		return fmt.Sprintf("os-a %d, os-b %d", len(recorded(t, db.Store, "os-a")), len(recorded(t, db.Store, "os-b")))
	}

	// The window of 40 days is two chunks. A pass whose budget is used up
	// finishes the chunk it is on and starts nothing after it, and the next one
	// starts with the other cloud.
	for _, tc := range []struct {
		budget time.Duration
		want   string
	}{
		{0, "os-a 31, os-b 0"},
		{0, "os-a 31, os-b 31"},
		{time.Hour, "os-a 40, os-b 40"},
	} {
		if _, err := m.Pass(t.Context(), nextDay.Add(3*time.Hour), 40, 90, tc.budget); err != nil {
			t.Fatalf("Pass() with a budget of %v error = %v, want nil", tc.budget, err)
		}
		if got := counts(); got != tc.want {
			t.Errorf("days after a pass with a budget of %v = %s, want %s", tc.budget, got, tc.want)
		}
	}
}
