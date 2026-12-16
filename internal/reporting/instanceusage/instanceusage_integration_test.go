package instanceusage_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	enginestore "github.com/b42labs/tally/internal/engine/store"
	enginestoretest "github.com/b42labs/tally/internal/engine/store/storetest"
	"github.com/b42labs/tally/internal/reporting/costs"
	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

var (
	// newest is the newest measured day of every cloud that names no other.
	newest = time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
	now    = time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
)

// defaults are the thresholds a deployment starts with.
var defaults = instanceusage.Thresholds{
	IdleCPUPercent: 5, IdleNetworkBPS: 10240, IdleDiskBPS: 10240,
	OversizedCPUPercent: 30, OversizedMemoryPercent: 50,
}

// medium is the size the cases share: 4 vCPUs and 8 GB.
const medium = `{"vcpus": 4, "ram_gb": 8, "flavor": "medium"}`

// usage is one day row of an instance. An empty number is NULL.
type usage struct {
	active, shutoff, measured                 int
	usedVCPUs, usedRAM                        string
	peakVCPUs, peakRAM, peakNetwork, peakDisk string
	// smallestVCPUs and smallestRAM are the smallest size of the day: that of
	// medium where they are empty, and NULL where they are 0. reservedVCPUs is
	// the mean of the day, four where it is empty.
	smallestVCPUs, smallestRAM, reservedVCPUs string
}

// activeDay is a whole active day whose samples cover it, with the busiest hour
// of each resource. The means are half of the peaks' share.
func activeDay(peakVCPUs, peakRAM, peakNetwork, peakDisk string) usage {
	return usage{
		active: 86400, measured: 86400, usedVCPUs: "0.1", usedRAM: "1",
		peakVCPUs: peakVCPUs, peakRAM: peakRAM, peakNetwork: peakNetwork, peakDisk: peakDisk,
	}
}

// shutoffDay is a whole day shut off, which stores zeros and no sample.
var shutoffDay = usage{
	shutoff: 86400, usedVCPUs: "0", usedRAM: "0", peakVCPUs: "0", peakRAM: "0", peakNetwork: "0", peakDisk: "0",
}

// with returns u changed by change.
func (u usage) with(change func(*usage)) usage {
	change(&u)
	return u
}

// every is the same row on each of the last n days, oldest first.
func every(n int, u usage) []usage { return slices.Repeat([]usage{u}, n) }

// except is every with another row on the third day.
func except(n int, u, third usage) []usage {
	days := every(n, u)
	days[2] = third
	return days
}

// measured records that the last n days of a cloud up to last are measured.
func measured(t *testing.T, db storetest.DB, cloud string, last time.Time, n int) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances)
		 SELECT $1, $2::date - n, 0, 0 FROM generate_series(0, $3::int - 1) n`, cloud, last, n); err != nil {
		t.Fatalf("recording the measured days of %s: %v", cloud, err)
	}
}

// instance is the projection row of one instance.
type instance struct{ cloud, project, id, state, size string }

// seed writes an instance and its day rows, whose last one is of the day last.
func seed(t *testing.T, db storetest.DB, i instance, last time.Time, days []usage) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at)
		 VALUES ($1, 'openstack', 'instance', $2, $3, $4, $5::jsonb, 'instance.update', $6, $6)`,
		i.cloud, i.id, i.project, i.state, i.size, last.AddDate(0, 0, -60)); err != nil {
		t.Fatalf("seeding %s: %v", i.id, err)
	}
	batch := &pgx.Batch{}
	for n, d := range days {
		batch.Queue(
			`INSERT INTO instance_usage_days (
			     cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
			     reserved_vcpus, reserved_ram_gb, smallest_vcpus, smallest_ram_gb, used_vcpus, used_ram_gb,
			     peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps)
			 VALUES ($1, $2::date, $3, $4, $5, $6, $7, coalesce(nullif($16, '')::numeric, 4), 8,
			         nullif(coalesce(nullif($14, '')::numeric, 4), 0), nullif(coalesce(nullif($15, '')::numeric, 8), 0),
			         nullif($8, '')::numeric, nullif($9, '')::numeric, nullif($10, '')::numeric,
			         nullif($11, '')::numeric, nullif($12, '')::numeric, nullif($13, '')::numeric)`,
			i.cloud, last.AddDate(0, 0, n-len(days)+1), i.id, i.project, d.active, d.shutoff, d.measured,
			d.usedVCPUs, d.usedRAM, d.peakVCPUs, d.peakRAM, d.peakNetwork, d.peakDisk,
			d.smallestVCPUs, d.smallestRAM, d.reservedVCPUs)
	}
	if err := db.Store.Pool().SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatalf("seeding the days of %s: %v", i.id, err)
	}
}

// found is every instance one page of the report lists with the finding of the
// filter, as "cloud/resource id finding".
func found(t *testing.T, report *instanceusage.Report, f instanceusage.Filter, after *instanceusage.Key, limit int32) []string {
	t.Helper()

	instances, err := report.Instances(t.Context(), f, after, limit)
	if err != nil {
		t.Fatalf("Instances() error = %v, want nil", err)
	}
	lines := make([]string, 0, len(instances))
	for _, i := range instances {
		lines = append(lines, fmt.Sprintf("%s/%s %s", i.Cloud, i.ResourceID, i.Finding))
	}
	return lines
}

// the returns a pointer to a filter value.
func the[T any](v T) *T { return &v }

// all is the three findings, each as a filter asks for it.
func all(t *testing.T, report *instanceusage.Report, f instanceusage.Filter) []string {
	t.Helper()

	var lines []string
	for _, finding := range []instanceusage.Finding{
		instanceusage.Idle, instanceusage.Oversized, instanceusage.Unmeasured,
	} {
		f.Finding = the(finding)
		lines = append(lines, found(t, report, f, nil, 1000)...)
	}
	slices.Sort(lines)
	return lines
}

func TestFindings(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	const days = 10
	measured(t, db, "os-a", newest, days)

	quiet := activeDay("0.1", "1", "100", "100")
	small := activeDay("1", "3", "5000000", "5000000")
	busy := activeDay("3.9", "7", "5000000", "5000000")
	active := func(id string) instance { return instance{"os-a", "p-1", id, "active", medium} }
	sized := func(id, size string) instance { return instance{"os-a", "p-1", id, "active", size} }
	resized := func(u usage, vcpus, ram string) usage {
		return u.with(func(u *usage) { u.smallestVCPUs, u.smallestRAM = vcpus, ram })
	}

	for _, tc := range []struct {
		instance instance
		days     []usage
		// want is the finding, empty for an instance the report never lists.
		want instanceusage.Finding
	}{
		// quiet stays below the oversized thresholds as well, and is listed once.
		{active("idle-measured"), every(days, quiet), instanceusage.Idle},
		{instance{"os-a", "p-1", "idle-shutoff", "shutoff", `{}`}, every(days, shutoffDay), instanceusage.Idle},
		{active("idle-partly-shutoff"), except(days, quiet, shutoffDay), instanceusage.Idle},
		{active("oversized"), every(days, small), instanceusage.Oversized},
		{active("busy"), every(days, busy), ""},
		{active("busy-for-one-hour"), except(days, quiet, busy), ""},
		{active("memory-in-use"), every(days, small.with(func(u *usage) { u.peakRAM = "7" })), ""},

		// One day whose samples cover less than half of the active seconds, and
		// one whose samples cover exactly half.
		{
			active("unmeasured-coverage"),
			except(days, quiet, quiet.with(func(u *usage) { u.measured = 43199 })),
			instanceusage.Unmeasured,
		},
		{
			active("half-covered"),
			except(days, quiet, quiet.with(func(u *usage) { u.measured = 43200 })),
			instanceusage.Idle,
		},
		{
			active("unmeasured-cpu-peak"),
			except(days, busy, busy.with(func(u *usage) { u.peakVCPUs = "" })),
			instanceusage.Unmeasured,
		},
		{
			active("unmeasured-memory"),
			except(days, small, small.with(func(u *usage) { u.peakRAM = "" })),
			instanceusage.Unmeasured,
		},
		// Without its network the instance might be idle. It holds enough memory
		// not to be oversized, where the next one is.
		{
			active("unmeasured-network"),
			except(days, activeDay("0.1", "7", "100", "100"), activeDay("0.1", "7", "", "100")),
			instanceusage.Unmeasured,
		},
		{
			active("oversized-without-disk"),
			except(days, quiet, quiet.with(func(u *usage) { u.peakDisk = "" })),
			instanceusage.Oversized,
		},
		// Nothing is missing that would change the answer.
		{
			active("busy-without-memory"),
			except(days, busy, busy.with(func(u *usage) { u.peakRAM, u.peakDisk = "", "" })),
			"",
		},
		{sized("unmeasured-size", `{"vcpus": "4", "ram_gb": 8}`), every(days, quiet), instanceusage.Unmeasured},
		{sized("unmeasured-ram-size", `{"vcpus": 4}`), every(days, small), instanceusage.Unmeasured},
		{sized("no-vcpus", `{"vcpus": 0, "ram_gb": 8}`), every(days, quiet), ""},

		// Resized to medium inside the window. Each day is held to the smallest
		// size it had, where that was the smaller one, and not to the mean.
		{
			active("enlarged-when-full"),
			except(days, resized(activeDay("0.95", "1.9", "5000000", "5000000"), "1", "2"), small),
			"",
		},
		{
			active("enlarged-when-cpu-was-full"),
			except(days, resized(activeDay("0.95", "1.9", "5000000", "5000000"), "1", "8"), small),
			"",
		},
		{
			active("enlarged-when-quiet"),
			except(days, resized(activeDay("0.1", "1.9", "100", "100"), "1", "2"), quiet),
			"",
		},
		{
			active("enlarged-for-nothing"),
			except(days, resized(activeDay("0.5", "1.5", "5000000", "5000000"), "2", "4"), small),
			instanceusage.Oversized,
		},
		{active("shrunk"), except(days, resized(small, "8", "16"), small), instanceusage.Oversized},
		{
			active("shrunk-below-its-peak"),
			except(days, resized(activeDay("2", "3", "5000000", "5000000"), "8", "16"), small),
			"",
		},
		{active("sizeless-for-a-day"), except(days, small, resized(small, "0", "0")), instanceusage.Oversized},
		// 1 vCPU until noon and 4 from then on, 2.5 in the mean.
		{
			active("full-until-enlarged-at-noon"),
			except(days, small.with(func(u *usage) { u.peakVCPUs, u.smallestVCPUs, u.reservedVCPUs = "0.7", "1", "2.5" }), small),
			"",
		},
		{
			active("size-known-from-the-evening"),
			except(days, small, small.with(func(u *usage) { u.reservedVCPUs = "1" })),
			instanceusage.Oversized,
		},

		// Not a candidate, whatever it used.
		{instance{"os-a", "p-1", "shelved-now", "shelved", medium}, every(days, quiet), ""},
		{instance{"os-a", "p-1", "deleted-now", "deleted", medium}, every(days, quiet), ""},
		{active("created-inside"), every(days-1, quiet), ""},
		{
			active("half-a-day-in-error"),
			except(days, quiet, quiet.with(func(u *usage) { u.active, u.measured = 43200, 43200 })),
			"",
		},

		// The busiest hour equals a threshold: 5 % and 30 % of 4 vCPUs, half of
		// 8 GB, and 10240 bytes per second.
		{active("at-idle-cpu"), every(days, activeDay("0.2", "7", "100", "100")), ""},
		{active("at-idle-network"), every(days, activeDay("0.1", "7", "10240", "100")), ""},
		{active("at-idle-disk"), every(days, activeDay("0.1", "7", "100", "10240")), ""},
		{active("at-oversized-cpu"), every(days, activeDay("1.2", "1", "100", "100")), ""},
		{active("at-oversized-memory"), every(days, activeDay("1", "4", "100", "100")), ""},
	} {
		seed(t, db, tc.instance, newest, tc.days)
		t.Run(tc.instance.id, func(t *testing.T) {
			var want []string
			if tc.want != "" {
				want = []string{"os-a/" + tc.instance.id + " " + string(tc.want)}
			}
			var got []string
			for _, line := range all(t, report, instanceusage.Filter{Days: days, Thresholds: defaults, Now: now}) {
				if strings.HasPrefix(line, "os-a/"+tc.instance.id+" ") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("the report lists %q, want %q", got, want)
			}
		})
	}

	// An instance of another platform and another resource of the same cloud
	// have no business in the report, even with day rows.
	seed(t, db, instance{"os-a", "p-1", "elsewhere", "active", medium}, newest, every(days, quiet))
	if _, err := db.Store.Pool().Exec(t.Context(),
		`UPDATE current_resources SET platform = 'gardener' WHERE resource_id = 'elsewhere'`); err != nil {
		t.Fatalf("moving the instance to another platform: %v", err)
	}

	filter := instanceusage.Filter{Days: days, Thresholds: defaults, Now: now}
	t.Run("without a finding the idle and the oversized are listed in order", func(t *testing.T) {
		want := []string{
			"os-a/enlarged-for-nothing oversized",
			"os-a/half-covered idle", "os-a/idle-measured idle", "os-a/idle-partly-shutoff idle",
			"os-a/idle-shutoff idle", "os-a/oversized oversized", "os-a/oversized-without-disk oversized",
			"os-a/shrunk oversized", "os-a/size-known-from-the-evening oversized", "os-a/sizeless-for-a-day oversized",
		}
		if got := found(t, report, filter, nil, 100); !slices.Equal(got, want) {
			t.Errorf("Instances() = %q, want %q", got, want)
		}
	})

	t.Run("walks every instance once by the key of the page before", func(t *testing.T) {
		var walked []string
		var after *instanceusage.Key
		for range 10 {
			page, err := report.Instances(t.Context(), filter, after, 2)
			if err != nil {
				t.Fatalf("Instances() error = %v, want nil", err)
			}
			for _, i := range page {
				walked = append(walked, fmt.Sprintf("%s/%s %s", i.Cloud, i.ResourceID, i.Finding))
			}
			if len(page) < 2 {
				break
			}
			after = &instanceusage.Key{Cloud: page[1].Cloud, ResourceID: page[1].ResourceID}
		}
		if want := found(t, report, filter, nil, 100); !slices.Equal(walked, want) {
			t.Errorf("the walk = %q, want %q", walked, want)
		}
	})

	t.Run("the thresholds of the request decide", func(t *testing.T) {
		strict := filter
		strict.Thresholds = instanceusage.Thresholds{
			IdleCPUPercent: 2.5, IdleNetworkBPS: 10240, IdleDiskBPS: 10240,
			OversizedCPUPercent: 2.5, OversizedMemoryPercent: 50,
		}
		// 0.1 of 4 vCPUs is 2.5 %, which is no longer below.
		if got, want := found(t, report, strict, nil, 100), []string{"os-a/idle-shutoff idle"}; !slices.Equal(got, want) {
			t.Errorf("Instances() = %q, want %q", got, want)
		}
		wide := filter
		wide.Thresholds.IdleNetworkBPS = 10240.5
		wide.Finding = the(instanceusage.Idle)
		if got := found(t, report, wide, nil, 100); !slices.Contains(got, "os-a/at-idle-network idle") {
			t.Errorf("Instances() = %q, want the instance at 10240 B/s below 10240.5", got)
		}
	})

	t.Run("names the list when the reporting database fails", func(t *testing.T) {
		closed, err := store.New(t.Context(), db.URL, 1)
		if err != nil {
			t.Fatalf("opening a second pool: %v", err)
		}
		closed.Close()
		failing := instanceusage.New(sqlcgen.New(closed.Pool()), nil)

		_, err = failing.Instances(t.Context(), filter, nil, 10)
		if err == nil || !strings.HasPrefix(err.Error(), "listing the instance usage findings: ") {
			t.Errorf("Instances() error = %v, want it to name the list", err)
		}
		if _, err := failing.Trend(t.Context(), "os-a", "p-1", 30); err == nil {
			t.Error("Trend() error = nil, want the failure")
		}
		if _, err := failing.NewestDays(t.Context()); err == nil {
			t.Error("NewestDays() error = nil, want the failure")
		}
	})
}

func TestWindows(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	const days = 10
	quiet := activeDay("0.1", "1", "100", "100")

	// os-gap is measured on every day of the window but the third, os-half on
	// five of its ten days and os-few on four. os-old was last measured three
	// days before the others.
	measured(t, db, "os-gap", newest, days)
	if _, err := db.Store.Pool().Exec(t.Context(),
		`DELETE FROM instance_usage_measured_days WHERE cloud = 'os-gap' AND day = $1::date`,
		newest.AddDate(0, 0, -7)); err != nil {
		t.Fatalf("leaving a gap: %v", err)
	}
	seed(t, db, instance{"os-gap", "p-1", "vm-gap", "active", medium}, newest.AddDate(0, 0, -8), every(2, quiet))
	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO instance_usage_days
		 SELECT cloud, day + n, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
		        reserved_vcpus, reserved_ram_gb, smallest_vcpus, smallest_ram_gb, used_vcpus, used_ram_gb,
		        peak_vcpus, peak_ram_gb, peak_network_bps, peak_disk_bps
		 FROM instance_usage_days, generate_series(2, 8) n
		 WHERE resource_id = 'vm-gap' AND day = $1::date`, newest.AddDate(0, 0, -8)); err != nil {
		t.Fatalf("seeding the days after the gap: %v", err)
	}
	measured(t, db, "os-half", newest, days/2)
	seed(t, db, instance{"os-half", "p-1", "vm-half", "active", medium}, newest, every(days/2, quiet))
	measured(t, db, "os-few", newest, days/2-1)
	seed(t, db, instance{"os-few", "p-1", "vm-few", "active", medium}, newest, every(days/2-1, quiet))
	old := newest.AddDate(0, 0, -3)
	measured(t, db, "os-old", old, days)
	seed(t, db, instance{"os-old", "p-1", "vm-old", "active", medium}, old, every(days, quiet))
	// A project that came to own the instance after the window is the one the
	// report names.
	if _, err := db.Store.Pool().Exec(t.Context(),
		`UPDATE current_resources SET project_id = 'p-new' WHERE resource_id = 'vm-old'`); err != nil {
		t.Fatalf("transferring the instance: %v", err)
	}

	instances, err := report.Instances(t.Context(),
		instanceusage.Filter{Days: days, Thresholds: defaults, Now: now}, nil, 100)
	if err != nil {
		t.Fatalf("Instances() error = %v, want nil", err)
	}
	got := make([]string, 0, len(instances))
	for _, i := range instances {
		got = append(got, fmt.Sprintf("%s/%s %s to %s, %d measured, %d active", i.ProjectID, i.ResourceID,
			i.WindowFrom.Format(time.RFC3339), i.WindowTo.Format(time.RFC3339), i.MeasuredDays, i.ActiveSeconds))
	}
	want := []string{
		"p-1/vm-gap 2026-07-01T00:00:00Z to 2026-07-11T00:00:00Z, 9 measured, 777600 active",
		"p-1/vm-half 2026-07-01T00:00:00Z to 2026-07-11T00:00:00Z, 5 measured, 432000 active",
		"p-new/vm-old 2026-06-28T00:00:00Z to 2026-07-08T00:00:00Z, 10 measured, 864000 active",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Instances() = %q, want %q", got, want)
	}

	t.Run("narrows to a cloud and to a project", func(t *testing.T) {
		for _, tc := range []struct {
			cloud, project *string
			want           []string
		}{
			{the("os-half"), nil, []string{"os-half/vm-half idle"}},
			{nil, the("p-new"), []string{"os-old/vm-old idle"}},
			{the("os-half"), the("p-new"), []string{}},
		} {
			f := instanceusage.Filter{Cloud: tc.cloud, ProjectID: tc.project, Days: days, Thresholds: defaults, Now: now}
			if got := found(t, report, f, nil, 100); !slices.Equal(got, tc.want) {
				t.Errorf("Instances(%v, %v) = %q, want %q", tc.cloud, tc.project, got, tc.want)
			}
		}
	})
}

func TestPercentages(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	const days = 14
	measured(t, db, "os-a", newest, days)

	// Half of the vCPUs on an active day, at a peak that stays below no
	// threshold of the defaults.
	halfUsed := usage{
		active: 86400, measured: 86400, usedVCPUs: "2", usedRAM: "4",
		peakVCPUs: "2", peakRAM: "6", peakNetwork: "100", peakDisk: "100",
	}
	weekend := append(every(7, shutoffDay), every(7, halfUsed)...)
	noMean := halfUsed.with(func(u *usage) { u.usedVCPUs, u.usedRAM = "", "" })
	seed(t, db, instance{"os-a", "p-1", "half-shutoff", "active", medium}, newest, weekend)
	seed(t, db, instance{"os-a", "p-1", "one-day-missing", "active", medium}, newest,
		append(every(7, shutoffDay), append(every(6, halfUsed), noMean)...))
	seed(t, db, instance{"os-a", "p-1", "no-day", "active", medium}, newest, every(days, noMean))
	seed(t, db, instance{"os-a", "p-1", "no-size", "shutoff", `{"vcpus": 0}`}, newest, every(days, shutoffDay))

	high := instanceusage.Thresholds{
		IdleCPUPercent: 100, IdleNetworkBPS: 10240, IdleDiskBPS: 10240,
		OversizedCPUPercent: 100, OversizedMemoryPercent: 100,
	}
	instances, err := report.Instances(t.Context(), instanceusage.Filter{Days: days, Thresholds: high, Now: now}, nil, 100)
	if err != nil {
		t.Fatalf("Instances() error = %v, want nil", err)
	}
	text := func(d *decimal.Decimal) string {
		if d == nil {
			return "null"
		}
		return d.String()
	}
	got := map[string]string{}
	for _, i := range instances {
		got[i.ResourceID] = fmt.Sprintf("cpu %s peak %s, memory %s peak %s",
			text(i.MeanCPUPercent), text(i.PeakCPUPercent), text(i.MeanMemoryPercent), text(i.PeakMemoryPercent))
	}
	for id, want := range map[string]string{
		"half-shutoff": "cpu 25 peak 50, memory 25 peak 75",
		// Six days at 50 % over the thirteen that hold a value.
		"one-day-missing": "cpu 23.0769 peak 50, memory 23.0769 peak 75",
		"no-day":          "cpu null peak 50, memory null peak 75",
		"no-size":         "cpu null peak null, memory null peak null",
	} {
		if got[id] != want {
			t.Errorf("%s = %q, want %q", id, got[id], want)
		}
	}
	for _, i := range instances {
		if i.ResourceID == "no-size" && (i.Flavor != nil || i.RAMGB != nil || i.VCPUs == nil || !i.VCPUs.IsZero()) {
			t.Errorf("no-size has flavor %v, vcpus %v and ram_gb %v, want nil, 0 and nil", i.Flavor, i.VCPUs, i.RAMGB)
		}
	}
}

// queryCounter counts the statements a pool sends that contain a text.
type queryCounter struct {
	text  string
	count int
}

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, c.text) {
		c.count++
	}
	return ctx
}

func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestProjects(t *testing.T) {
	db := storetest.NewDB(t)
	engineDB := enginestoretest.NewDB(t)
	const password = "instance-usage-test-password"
	if _, err := engineDB.Store.EnsureReportingRole(t.Context(), password); err != nil {
		t.Fatalf("creating the Reporting API's login role: %v", err)
	}
	engine, err := costs.New(t.Context(),
		enginestoretest.URLAs(t, engineDB.URL, enginestore.ReportingRole, password), 2)
	if err != nil {
		t.Fatalf("costs.New() error = %v, want nil", err)
	}
	t.Cleanup(engine.Close)

	config, err := pgxpool.ParseConfig(db.URL)
	if err != nil {
		t.Fatalf("parsing the database url: %v", err)
	}
	counter := &queryCounter{text: "name: ListInstanceUsageFindings"}
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatalf("opening the traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	report := instanceusage.New(sqlcgen.New(pool), engine)

	const days = 10
	measured(t, db, "os-a", newest, days)
	measured(t, db, "os-b", newest, days)
	quiet := activeDay("0.1", "1", "100", "100")
	small := activeDay("1", "3", "5000000", "5000000")
	uncovered := quiet.with(func(u *usage) { u.measured = 0 })
	for _, i := range []struct {
		instance instance
		days     []usage
	}{
		{instance{"os-a", "p-1", "vm-1", "active", medium}, every(days, quiet)},
		{instance{"os-a", "p-1", "vm-2", "shutoff", `{"flavor": "gone"}`}, every(days, shutoffDay)},
		{instance{"os-a", "p-1", "vm-3", "active", medium}, every(days, small)},
		{instance{"os-a", "p-1", "vm-4", "active", medium}, every(days, uncovered)},
		{instance{"os-a", "p-2", "vm-5", "active", medium}, every(days, small)},
		{instance{"os-b", "p-1", "vm-6", "active", medium}, every(days, uncovered)},
	} {
		seed(t, db, i.instance, newest, i.days)
	}

	// The newest snapshot of July holds the records of vm-1 and vm-3, one of
	// them cut by the window, which starts with the month.
	july := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 7, 9, 0, 0, 0, 0, time.UTC)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO cost_snapshots (period_from, as_of, pricing_version) VALUES ($1, $2, 'v1')`, []any{july, asOf}},
		{
			`INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
			                                    from_ts, to_ts, amount, currency)
			 VALUES ($1, $2, 'instance', 'os-a', 'vm-1', $1, $2, 1.50, 'EUR'),
			        ($1, $2, 'instance', 'os-a', 'vm-2', $1, $2, 0.25, 'USD'),
			        ($1, $2, 'instance', 'os-a', 'vm-3', $1, $2, 4.00, 'EUR'),
			        ($1, $2, 'instance', 'os-a', 'vm-4', $1, $2, 9.00, 'EUR')`,
			[]any{july, asOf},
		},
	} {
		if _, err := engineDB.Store.Pool().Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seeding the engine database: %v", err)
		}
	}
	filter := instanceusage.Filter{Days: days, Thresholds: defaults, Now: now}

	t.Run("prices each instance over its window", func(t *testing.T) {
		instances, err := report.Instances(t.Context(), filter, nil, 100)
		if err != nil {
			t.Fatalf("Instances() error = %v, want nil", err)
		}
		got := make([]string, 0, len(instances))
		for _, i := range instances {
			through := "nil"
			if i.Cost.Through != nil {
				through = i.Cost.Through.UTC().Format(time.RFC3339)
			}
			got = append(got, fmt.Sprintf("%s %s through %s", i.ResourceID, renderAmounts(i.Cost.Amounts), through))
		}
		want := []string{
			"vm-1 [EUR 1.5] through 2026-07-09T00:00:00Z",
			"vm-2 [USD 0.25] through 2026-07-09T00:00:00Z",
			"vm-3 [EUR 4] through 2026-07-09T00:00:00Z",
			"vm-5 [] through 2026-07-09T00:00:00Z",
		}
		if !slices.Equal(got, want) {
			t.Errorf("Instances() = %q, want %q", got, want)
		}
	})

	t.Run("sums the findings per cloud and project with one query", func(t *testing.T) {
		counter.count = 0
		// A finding of the filter narrows the list alone.
		f := filter
		f.Finding = the(instanceusage.Idle)
		sums, err := report.Projects(t.Context(), f, 6)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		want := []string{
			"os-a/p-1 idle 2 4 8 [EUR 1.5, USD 0.25] oversized 1 4 8 [EUR 4] unmeasured 1",
			"os-a/p-2 idle 0 0 0 [] oversized 1 4 8 [] unmeasured 0",
			"os-b/p-1 idle 0 0 0 [] oversized 0 0 0 [] unmeasured 1",
		}
		if got := renderSums(sums); !slices.Equal(got, want) {
			t.Errorf("Projects() = %q, want %q", got, want)
		}
		if counter.count != 1 {
			t.Errorf("Projects() judged the instances with %d queries, want 1", counter.count)
		}
	})

	t.Run("the sums are those of the list", func(t *testing.T) {
		sums, err := report.Projects(t.Context(), filter, 0)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		for _, sum := range sums {
			for finding, of := range map[instanceusage.Finding]instanceusage.FindingSum{
				instanceusage.Idle: sum.Idle, instanceusage.Oversized: sum.Oversized,
			} {
				f := filter
				f.Cloud, f.ProjectID, f.Finding = the(sum.Cloud), the(sum.ProjectID), the(finding)
				listed, err := report.Instances(t.Context(), f, nil, 100)
				if err != nil {
					t.Fatalf("Instances() error = %v, want nil", err)
				}
				vcpus, amounts := decimal.Zero, map[string]decimal.Decimal{}
				for _, i := range listed {
					if i.VCPUs != nil {
						vcpus = vcpus.Add(*i.VCPUs)
					}
					for _, a := range i.Cost.Amounts {
						amounts[a.Currency] = amounts[a.Currency].Add(a.Amount)
					}
				}
				if len(listed) != of.Instances || !vcpus.Equal(of.VCPUs) ||
					renderAmounts(costs.SortedAmounts(amounts)) != renderAmounts(of.Costs) {
					t.Errorf("%s/%s %s = %+v, want the %d instances of the list with %s vCPUs and %s",
						sum.Cloud, sum.ProjectID, finding, of, len(listed), vcpus, renderAmounts(costs.SortedAmounts(amounts)))
				}
			}
		}
	})

	t.Run("refuses more instances than its bound before it prices any", func(t *testing.T) {
		closed, err := costs.New(t.Context(), engineDB.URL, 1)
		if err != nil {
			t.Fatalf("costs.New() error = %v, want nil", err)
		}
		closed.Close()
		failing := instanceusage.New(sqlcgen.New(db.Store.Pool()), closed)

		if _, err := failing.Projects(t.Context(), filter, 5); !errors.Is(err, instanceusage.ErrTooManyInstances) {
			t.Errorf("Projects() over 6 instances with a bound of 5 error = %v, want ErrTooManyInstances", err)
		}
		const prefix = "pricing the instances: reading the cost of the windows: "
		if _, err := failing.Projects(t.Context(), filter, 6); err == nil || !strings.HasPrefix(err.Error(), prefix) {
			t.Errorf("Projects() with a failing engine error = %v, want one starting with %q", err, prefix)
		}
	})

	t.Run("without an engine database every cost is empty", func(t *testing.T) {
		sums, err := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil).Projects(t.Context(), filter, 0)
		if err != nil {
			t.Fatalf("Projects() error = %v, want nil", err)
		}
		for _, sum := range sums {
			if sum.Idle.Costs == nil || sum.Oversized.Costs == nil || len(sum.Idle.Costs)+len(sum.Oversized.Costs) != 0 {
				t.Errorf("%s/%s costs = %v and %v, want empty slices", sum.Cloud, sum.ProjectID, sum.Idle.Costs, sum.Oversized.Costs)
			}
		}
	})

	// The last subtest, so the instances it seeds are in no other sum.
	t.Run("prices the instances past the first batch", func(t *testing.T) {
		const many = 1001
		measured(t, db, "os-many", newest, days)
		for _, stmt := range []string{
			`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
			                                size, last_event_type, last_event_at, first_event_at)
			 SELECT 'os-many', 'openstack', 'instance', 'vm-' || lpad(n::text, 4, '0'), 'p-1', 'shutoff',
			        '{}', 'instance.update', $1::date - 60, $1::date - 60
			 FROM generate_series(1, $2::int) n`,
			`INSERT INTO instance_usage_days (cloud, day, resource_id, project_id, active_seconds, shutoff_seconds,
			                                  measured_seconds, reserved_vcpus, reserved_ram_gb)
			 SELECT m.cloud, m.day, 'vm-' || lpad(n::text, 4, '0'), 'p-1', 0, 86400, 0, 0, 0
			 FROM instance_usage_measured_days m, generate_series(1, $2::int) n
			 WHERE m.cloud = 'os-many' AND m.day <= $1::date`,
		} {
			if _, err := db.Store.Pool().Exec(t.Context(), stmt, newest, many); err != nil {
				t.Fatalf("seeding the instances: %v", err)
			}
		}
		// Each instance costs its own number.
		if _, err := engineDB.Store.Pool().Exec(t.Context(),
			`INSERT INTO cost_snapshot_records (period_from, as_of, resource_type, cloud, resource_id,
			                                    from_ts, to_ts, amount, currency)
			 SELECT $1, $2, 'instance', 'os-many', 'vm-' || lpad(n::text, 4, '0'), $1, $2, n, 'EUR'
			 FROM generate_series(1, $3::int) n`, july, asOf, many); err != nil {
			t.Fatalf("seeding the engine database: %v", err)
		}

		f := filter
		f.Cloud = the("os-many")
		instances, err := report.Instances(t.Context(), f, nil, 2*many)
		if err != nil || len(instances) != many {
			t.Fatalf("Instances() = %d instances, %v, want %d", len(instances), err, many)
		}
		for n, i := range instances {
			if got, want := renderAmounts(i.Cost.Amounts), fmt.Sprintf("[EUR %d]", n+1); got != want {
				t.Errorf("cost of %s = %s, want %s", i.ResourceID, got, want)
			}
		}
	})
}

func TestTrend(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	measured(t, db, "os-a", newest, 5)
	measured(t, db, "os-empty", newest.AddDate(0, 0, -1), 1)

	full := activeDay("0.1", "1", "100", "100").with(func(u *usage) { u.usedVCPUs, u.usedRAM = "0.5", "2.25" })
	// vm-partly has a CPU value and no memory one on the newest day.
	partly := full.with(func(u *usage) { u.usedRAM = "" })
	seed(t, db, instance{"os-a", "p-1", "vm-1", "active", medium}, newest, every(4, full))
	seed(t, db, instance{"os-a", "p-1", "vm-partly", "active", medium}, newest, []usage{partly})
	seed(t, db, instance{"os-a", "p-2", "vm-2", "shutoff", medium}, newest, every(5, shutoffDay))

	trend := func(t *testing.T, project string, days int) []string {
		t.Helper()
		items, err := report.Trend(t.Context(), "os-a", project, days)
		if err != nil || items == nil {
			t.Fatalf("Trend() = %v, %v, want a slice and no error", items, err)
		}
		lines := make([]string, len(items))
		for i, item := range items {
			lines[i] = item.Day.Format(time.DateOnly) + " " + renderDay(item.DaySums)
		}
		return lines
	}

	t.Run("one item per measured day of the project, oldest first", func(t *testing.T) {
		// The oldest of the five measured days has no row of p-1.
		want := []string{
			"2026-07-07 1 (0 unmeasured) vcpus 0.5 of 4, ram 2.25 of 8",
			"2026-07-08 1 (0 unmeasured) vcpus 0.5 of 4, ram 2.25 of 8",
			"2026-07-09 1 (0 unmeasured) vcpus 0.5 of 4, ram 2.25 of 8",
			"2026-07-10 2 (1 unmeasured) vcpus 1 of 8, ram 2.25 of 16",
		}
		if got := trend(t, "p-1", 30); !slices.Equal(got, want) {
			t.Errorf("Trend() = %q, want %q", got, want)
		}
		if got := trend(t, "p-1", 2); !slices.Equal(got, want[2:]) {
			t.Errorf("Trend() over two days = %q, want %q", got, want[2:])
		}
	})

	t.Run("an unknown project has no item", func(t *testing.T) {
		if got := trend(t, "p-unknown", 30); len(got) != 0 {
			t.Errorf("Trend() = %q, want none", got)
		}
	})

	t.Run("the newest days hold the sums of the trend", func(t *testing.T) {
		newestDays, err := report.NewestDays(t.Context())
		if err != nil {
			t.Fatalf("NewestDays() error = %v, want nil", err)
		}
		if len(newestDays) != 2 || newestDays[0].Cloud != "os-a" || newestDays[1].Cloud != "os-empty" ||
			!newestDays[0].Day.Equal(newest) || !newestDays[1].Day.Equal(newest.AddDate(0, 0, -1)) {
			t.Fatalf("NewestDays() = %+v, want the newest day of os-a and of os-empty", newestDays)
		}
		if len(newestDays[0].Projects) != 2 || len(newestDays[1].Projects) != 0 {
			t.Errorf("NewestDays() projects = %v and %v, want two and none", newestDays[0].Projects, newestDays[1].Projects)
		}
		for _, project := range []string{"p-1", "p-2"} {
			got := []string{newest.Format(time.DateOnly) + " " + renderDay(newestDays[0].Projects[project])}
			if want := trend(t, project, 1); !slices.Equal(got, want) {
				t.Errorf("the newest day of %s = %q, want the trend's %q", project, got, want)
			}
		}
	})
}

// renderDay spells the sums of one day.
func renderDay(d instanceusage.DaySums) string {
	return fmt.Sprintf("%d (%d unmeasured) vcpus %s of %s, ram %s of %s",
		d.Instances, d.Unmeasured, d.UsedVCPUs, d.ReservedVCPUs, d.UsedRAMGB, d.ReservedRAMGB)
}

// renderAmounts spells amounts as their currency and number.
func renderAmounts(amounts []costs.Amount) string {
	rendered := make([]string, 0, len(amounts))
	for _, a := range amounts {
		rendered = append(rendered, a.Currency+" "+a.Amount.String())
	}
	return "[" + strings.Join(rendered, ", ") + "]"
}

// renderSums spells each project sum: per finding the instances, their vCPUs,
// their memory and their costs.
func renderSums(sums []instanceusage.ProjectSum) []string {
	lines := make([]string, 0, len(sums))
	for _, s := range sums {
		lines = append(lines, fmt.Sprintf("%s/%s idle %d %s %s %s oversized %d %s %s %s unmeasured %d",
			s.Cloud, s.ProjectID,
			s.Idle.Instances, s.Idle.VCPUs, s.Idle.RAMGB, renderAmounts(s.Idle.Costs),
			s.Oversized.Instances, s.Oversized.VCPUs, s.Oversized.RAMGB, renderAmounts(s.Oversized.Costs),
			s.Unmeasured))
	}
	return lines
}
