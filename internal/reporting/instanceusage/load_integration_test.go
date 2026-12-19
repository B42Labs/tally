package instanceusage_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/b42labs/tally/internal/reporting/instanceusage"
	"github.com/b42labs/tally/internal/reporting/store"
	"github.com/b42labs/tally/internal/reporting/store/sqlcgen"
	"github.com/b42labs/tally/internal/reporting/store/storetest"
)

// loadDefaults are the load thresholds a deployment starts with.
var loadDefaults = instanceusage.LoadThresholds{CPUPercent: 90, MemoryPercent: 90}

// loadDay is one day row of an instance with its load columns. An empty number
// is NULL.
type loadDay struct {
	active                   int
	cpuAbove, memoryAbove    string
	peakVCPUs, peakRAM       string
	usedDisk, peakDisk       string
	usedNetwork, peakNetwork string
}

// above is a whole active day with time above both thresholds and no rates.
func above(cpu, memory string) loadDay {
	return loadDay{active: 86400, cpuAbove: cpu, memoryAbove: memory, peakVCPUs: "1", peakRAM: "1"}
}

// rates is a whole active day with the mean and the busiest hour of the disk and
// of the network, and no time above.
func rates(usedDisk, peakDisk, usedNetwork, peakNetwork string) loadDay {
	return loadDay{
		active: 86400, cpuAbove: "0", memoryAbove: "0",
		usedDisk: usedDisk, peakDisk: peakDisk, usedNetwork: usedNetwork, peakNetwork: peakNetwork,
	}
}

// countedDays records that the last n days of a cloud up to last are measured
// under two thresholds, NULL where one is empty.
func countedDays(t *testing.T, db storetest.DB, cloud string, last time.Time, n int, cpu, memory string) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO instance_usage_measured_days (cloud, day, instances, known_instances,
		                                           load_cpu_percent, load_memory_percent)
		 SELECT $1, $2::date - n, 0, 0, nullif($4, '')::numeric, nullif($5, '')::numeric
		 FROM generate_series(0, $3::int - 1) n`, cloud, last, n, cpu, memory); err != nil {
		t.Fatalf("recording the measured days of %s: %v", cloud, err)
	}
}

// seedLoad writes an instance, deleted or not, and its day rows, whose last one
// is of the day last.
func seedLoad(t *testing.T, db storetest.DB, i instance, deleted bool, last time.Time, days []loadDay) {
	t.Helper()

	if _, err := db.Store.Pool().Exec(t.Context(),
		`INSERT INTO current_resources (cloud, platform, resource_type, resource_id, project_id, state,
		                                size, last_event_type, last_event_at, first_event_at, deleted_at)
		 VALUES ($1, 'openstack', 'instance', $2, $3, $4, $5::jsonb, 'instance.update', $6::timestamptz, $6::timestamptz,
		         CASE WHEN $7::bool THEN $6::timestamptz END)`,
		i.cloud, i.id, i.project, i.state, i.size, last.AddDate(0, 0, -60), deleted); err != nil {
		t.Fatalf("seeding %s: %v", i.id, err)
	}
	batch := &pgx.Batch{}
	for n, d := range days {
		batch.Queue(
			`INSERT INTO instance_usage_days (
			     cloud, day, resource_id, project_id, active_seconds, shutoff_seconds, measured_seconds,
			     reserved_vcpus, reserved_ram_gb, smallest_vcpus, smallest_ram_gb,
			     cpu_seconds_above, memory_seconds_above, peak_vcpus, peak_ram_gb,
			     used_disk_bps, peak_disk_bps, used_network_bps, peak_network_bps)
			 VALUES ($1, $2::date, $3, $4, $5, 86400 - $5, $5, 4, 8, 4, 8,
			         nullif($6, '')::int, nullif($7, '')::int, nullif($8, '')::numeric, nullif($9, '')::numeric,
			         nullif($10, '')::numeric, nullif($11, '')::numeric,
			         nullif($12, '')::numeric, nullif($13, '')::numeric)`,
			i.cloud, last.AddDate(0, 0, n-len(days)+1), i.id, i.project, d.active,
			d.cpuAbove, d.memoryAbove, d.peakVCPUs, d.peakRAM,
			d.usedDisk, d.peakDisk, d.usedNetwork, d.peakNetwork)
	}
	if err := db.Store.Pool().SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatalf("seeding the days of %s: %v", i.id, err)
	}
}

// renderLoaded spells each instance at the limit.
func renderLoaded(instances []instanceusage.LoadedInstance) []string {
	lines := make([]string, 0, len(instances))
	for _, i := range instances {
		lines = append(lines, fmt.Sprintf("%s/%s %s %s %s..%s days %d active %d cpu %s %s%% peak %s%% memory %s %s%% peak %s%%",
			i.Cloud, i.ResourceID, i.ProjectID, i.State,
			i.WindowFrom.Format(time.DateOnly), i.WindowTo.Format(time.DateOnly), i.CountedDays, i.ActiveSeconds,
			orDash(i.CPUSecondsAbove), orDash(i.CPUSharePercent), orDash(i.PeakCPUPercent),
			orDash(i.MemorySecondsAbove), orDash(i.MemorySharePercent), orDash(i.PeakMemoryPercent)))
	}
	return lines
}

// orDash spells a value, and a dash for nil.
func orDash[T any](v *T) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprint(*v)
}

// ids is the cloud and resource id of each instance at the limit.
func ids(instances []instanceusage.LoadedInstance) []string {
	lines := make([]string, len(instances))
	for n, i := range instances {
		lines[n] = i.Cloud + "/" + i.ResourceID
	}
	return lines
}

func TestLoaded(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	countedDays(t, db, "os-a", newest, 3, "90", "90")
	filter := instanceusage.LoadFilter{Cloud: the("os-a"), Days: 3, MinSeconds: 86400, Thresholds: loadDefaults}
	active := func(id string) instance { return instance{"os-a", "p-1", id, "active", medium} }

	seedLoad(t, db, active("cpu-together"), false, newest, []loadDay{
		above("30000", "0"), above("30000", "0"),
		above("30000", "0").with(func(d *loadDay) { d.peakVCPUs, d.peakRAM = "3.6", "4" }),
	})
	seedLoad(t, db, active("memory-together"), false, newest, slices.Repeat([]loadDay{above("0", "30000")}, 3))
	seedLoad(t, db, active("exactly"), false, newest, slices.Repeat([]loadDay{above("28800", "28800")}, 3))
	seedLoad(t, db, active("deleted"), true, newest, slices.Repeat([]loadDay{above("30000", "30000")}, 3))
	seedLoad(t, db, instance{"os-a", "p-1", "shutoff-today", "shutoff", medium}, false, newest, []loadDay{
		above("86400", "0"), above("86400", "0"), {cpuAbove: "0", memoryAbove: "0"},
	})
	seedLoad(t, db, active("created-inside"), false, newest, []loadDay{above("50000", "0"), above("50000", "0")})
	seedLoad(t, db, active("never-known"), false, newest, slices.Repeat([]loadDay{above("", "")}, 3))
	// The measurement stores NULL CPU seconds for a size without vCPUs.
	seedLoad(t, db, instance{"os-a", "p-2", "sizeless", "active", `{"ram_gb": 8}`}, false, newest,
		slices.Repeat([]loadDay{above("", "30000")}, 3))

	t.Run("lists each instance whose time above adds up to more than the duration", func(t *testing.T) {
		instances, err := report.Loaded(t.Context(), filter, nil, 100)
		if err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		assertLines(t, "Loaded()", renderLoaded(instances), []string{
			"os-a/cpu-together p-1 active 2026-07-08..2026-07-11 days 3 active 259200 cpu 90000 34.7222% peak 90% memory 0 0% peak 50%",
			"os-a/created-inside p-1 active 2026-07-08..2026-07-11 days 3 active 172800 cpu 100000 38.5802% peak 25% memory 0 0% peak 12.5%",
			"os-a/memory-together p-1 active 2026-07-08..2026-07-11 days 3 active 259200 cpu 0 0% peak 25% memory 90000 34.7222% peak 12.5%",
			"os-a/shutoff-today p-1 shutoff 2026-07-08..2026-07-11 days 3 active 172800 cpu 172800 66.6667% peak 25% memory 0 0% peak 12.5%",
			"os-a/sizeless p-2 active 2026-07-08..2026-07-11 days 3 active 259200 cpu - -% peak -% memory 90000 34.7222% peak 12.5%",
		})
		if instances[0].Flavor == nil || *instances[0].Flavor != "medium" || instances[4].Flavor != nil {
			t.Errorf("Loaded() flavors = %v and %v, want medium and nil",
				orDash(instances[0].Flavor), orDash(instances[4].Flavor))
		}
	})

	t.Run("applies the project and the duration of the filter", func(t *testing.T) {
		f := filter
		f.ProjectID, f.MinSeconds = the("p-2"), 86400
		instances, err := report.Loaded(t.Context(), f, nil, 100)
		if err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		assertLines(t, "Loaded() of p-2", ids(instances), []string{"os-a/sizeless"})

		f.ProjectID, f.MinSeconds = nil, 86399
		if instances, err = report.Loaded(t.Context(), f, nil, 100); err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		if !slices.Contains(ids(instances), "os-a/exactly") {
			t.Errorf("Loaded() under a shorter duration = %q, want os-a/exactly among them", ids(instances))
		}
	})

	t.Run("pages without a gap or a repeat", func(t *testing.T) {
		var walked []string
		var after *instanceusage.Key
		for range 10 {
			page, err := report.Loaded(t.Context(), filter, after, 2)
			if err != nil {
				t.Fatalf("Loaded() error = %v, want nil", err)
			}
			walked = append(walked, ids(page)...)
			if len(page) < 2 {
				break
			}
			after = &instanceusage.Key{Cloud: page[1].Cloud, ResourceID: page[1].ResourceID}
		}
		assertLines(t, "the walk", walked, []string{
			"os-a/cpu-together", "os-a/created-inside", "os-a/memory-together", "os-a/shutoff-today", "os-a/sizeless",
		})
	})

	t.Run("counts only the days measured under the thresholds", func(t *testing.T) {
		const cloud = "os-mixed"
		countedDays(t, db, cloud, newest, 2, "90", "90")
		countedDays(t, db, cloud, newest.AddDate(0, 0, -2), 1, "", "")
		countedDays(t, db, cloud, newest.AddDate(0, 0, -3), 1, "80", "90")
		seedLoad(t, db, instance{cloud, "p-1", "i-1", "active", medium}, false, newest,
			slices.Repeat([]loadDay{above("50000", "0")}, 4))

		f := filter
		f.Cloud, f.Days = the(cloud), 4
		instances, err := report.Loaded(t.Context(), f, nil, 100)
		if err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		assertLines(t, "Loaded()", renderLoaded(instances), []string{
			"os-mixed/i-1 p-1 active 2026-07-07..2026-07-11 days 2 active 172800 cpu 100000 57.8704% peak 25% memory 0 0% peak 12.5%",
		})

		f.Thresholds = instanceusage.LoadThresholds{CPUPercent: 80, MemoryPercent: 90}
		if instances, err = report.Loaded(t.Context(), f, nil, 100); err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		if len(instances) != 0 {
			t.Errorf("Loaded() under the thresholds of one day = %q, want none", ids(instances))
		}
	})

	t.Run("each cloud has a window of its own", func(t *testing.T) {
		const cloud = "os-behind"
		countedDays(t, db, cloud, newest.AddDate(0, 0, -2), 3, "90", "90")
		seedLoad(t, db, instance{cloud, "p-1", "i-1", "active", medium}, false, newest.AddDate(0, 0, -2),
			slices.Repeat([]loadDay{above("90000", "0")}, 3))

		f := filter
		f.Cloud = nil
		instances, err := report.Loaded(t.Context(), f, nil, 100)
		if err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		windows := map[string]string{}
		for _, i := range instances {
			windows[i.Cloud] = i.WindowFrom.Format(time.DateOnly) + ".." + i.WindowTo.Format(time.DateOnly)
		}
		if windows["os-a"] != "2026-07-08..2026-07-11" || windows[cloud] != "2026-07-06..2026-07-09" {
			t.Errorf("Loaded() windows = %v, want 2026-07-08..2026-07-11 of os-a and 2026-07-06..2026-07-09 of %s",
				windows, cloud)
		}
	})

	t.Run("lists nothing without a counted day", func(t *testing.T) {
		f := filter
		f.Thresholds = instanceusage.LoadThresholds{CPUPercent: 95, MemoryPercent: 95}
		instances, err := report.Loaded(t.Context(), f, nil, 100)
		if err != nil || instances == nil || len(instances) != 0 {
			t.Errorf("Loaded() = %q, %v, want an empty slice and no error", ids(instances), err)
		}
	})
}

func TestLoadProjects(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	countedDays(t, db, "os-a", newest, 1, "90", "90")
	countedDays(t, db, "os-b", newest, 1, "90", "90")
	filter := instanceusage.LoadFilter{Days: 1, MinSeconds: 3600, Thresholds: loadDefaults}
	at := func(cloud, project, id string, day loadDay) {
		seedLoad(t, db, instance{cloud, project, id, "active", medium}, false, newest, []loadDay{day})
	}
	at("os-a", "p-1", "both", above("7200", "7200"))
	at("os-a", "p-1", "cpu", above("7200", "0"))
	at("os-a", "p-1", "memory", above("", "7200"))
	at("os-a", "p-1", "quiet", above("3600", "3600"))
	at("os-a", "p-2", "cpu-2", above("86400", "3600"))
	at("os-b", "p-1", "memory", above("0", "86400"))

	render := func(sums []instanceusage.LoadProjectSum) []string {
		lines := make([]string, len(sums))
		for i, s := range sums {
			lines[i] = fmt.Sprintf("%s/%s cpu %d memory %d both %d", s.Cloud, s.ProjectID, s.CPU, s.Memory, s.Both)
		}
		return lines
	}

	t.Run("counts each instance once, under both where both are above", func(t *testing.T) {
		sums, err := report.LoadProjects(t.Context(), filter, 0)
		if err != nil {
			t.Fatalf("LoadProjects() error = %v, want nil", err)
		}
		assertLines(t, "LoadProjects()", render(sums), []string{
			"os-a/p-1 cpu 1 memory 1 both 1",
			"os-a/p-2 cpu 1 memory 0 both 0",
			"os-b/p-1 cpu 0 memory 1 both 0",
		})

		instances, err := report.Loaded(t.Context(), filter, nil, 100)
		if err != nil {
			t.Fatalf("Loaded() error = %v, want nil", err)
		}
		total := 0
		for _, s := range sums {
			total += s.CPU + s.Memory + s.Both
		}
		if total != len(instances) {
			t.Errorf("the sums count %d instances, the list %d", total, len(instances))
		}
	})

	t.Run("an empty result is an empty slice", func(t *testing.T) {
		f := filter
		f.MinSeconds = 86400
		f.Cloud = the("os-a")
		f.ProjectID = the("p-1")
		sums, err := report.LoadProjects(t.Context(), f, 10)
		if err != nil || sums == nil || len(sums) != 0 {
			t.Errorf("LoadProjects() = %v, %v, want an empty slice and no error", sums, err)
		}
	})

	t.Run("refuses more instances than its bound", func(t *testing.T) {
		if _, err := report.LoadProjects(t.Context(), filter, 4); !errors.Is(err, instanceusage.ErrTooManyInstances) {
			t.Errorf("LoadProjects() above the bound error = %v, want ErrTooManyInstances", err)
		}
		if _, err := report.LoadProjects(t.Context(), filter, 5); err != nil {
			t.Errorf("LoadProjects() at the bound error = %v, want nil", err)
		}
	})
}

func TestLoadWindows(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)

	t.Run("nothing measured has no window", func(t *testing.T) {
		windows, err := report.LoadWindows(t.Context(), 3, loadDefaults)
		if err != nil || windows == nil || len(windows) != 0 {
			t.Errorf("LoadWindows() = %v, %v, want an empty slice and no error", windows, err)
		}
	})

	countedDays(t, db, "os-a", newest, 2, "90", "90")
	countedDays(t, db, "os-a", newest.AddDate(0, 0, -2), 1, "", "")
	countedDays(t, db, "os-other", newest.AddDate(0, 0, -1), 3, "80", "80")

	t.Run("counts the days measured under the thresholds", func(t *testing.T) {
		windows, err := report.LoadWindows(t.Context(), 3, loadDefaults)
		if err != nil {
			t.Fatalf("LoadWindows() error = %v, want nil", err)
		}
		lines := make([]string, len(windows))
		for i, w := range windows {
			lines[i] = fmt.Sprintf("%s %s..%s %d", w.Cloud, w.From.Format(time.DateOnly), w.To.Format(time.DateOnly), w.CountedDays)
		}
		assertLines(t, "LoadWindows()", lines, []string{
			"os-a 2026-07-08..2026-07-11 2",
			"os-other 2026-07-07..2026-07-10 0",
		})
	})
}

func TestIO(t *testing.T) {
	db := storetest.NewDB(t)
	report := instanceusage.New(sqlcgen.New(db.Store.Pool()), nil)
	const cloud = "os-io"
	// The oldest of the three days was measured under other thresholds.
	countedDays(t, db, cloud, newest, 2, "90", "90")
	countedDays(t, db, cloud, newest.AddDate(0, 0, -2), 1, "80", "80")
	in := func(id string, days ...loadDay) {
		seedLoad(t, db, instance{cloud, "p-io", id, "active", medium}, false, newest, days)
	}
	in("disk-high", rates("200", "600", "10", "20"), rates("300", "900", "10", "20"), rates("400", "700", "10", "20"))
	in("tie-a", slices.Repeat([]loadDay{rates("200", "300", "50", "60")}, 3)...)
	in("tie-b", slices.Repeat([]loadDay{rates("200", "300", "40", "60")}, 3)...)
	in("network-high", slices.Repeat([]loadDay{rates("100", "100", "1000", "5000")}, 3)...)
	in("silent", slices.Repeat([]loadDay{rates("", "", "", "")}, 3)...)
	in("other-thresholds", rates("150", "150", "", ""), rates("", "", "", ""), rates("", "", "", ""))
	seedLoad(t, db, instance{cloud, "p-io", "deleted", "active", medium}, true, newest,
		slices.Repeat([]loadDay{rates("9000", "9000", "9000", "9000")}, 3))
	seedLoad(t, db, instance{cloud, "p-silent", "quiet", "active", `{}`}, false, newest,
		slices.Repeat([]loadDay{rates("", "", "", "")}, 3))
	// The newest measured day of os-lagging is a day older than that of os-io.
	lagging := newest.AddDate(0, 0, -1)
	countedDays(t, db, "os-lagging", lagging, 2, "90", "90")
	seedLoad(t, db, instance{"os-lagging", "p-lag", "vm-lag", "active", medium}, false, lagging,
		[]loadDay{rates("70", "70", "7", "7"), rates("90", "90", "9", "9")})

	rank := func(t *testing.T, project string, by instanceusage.IOOrder, limit int32) []string {
		t.Helper()

		instances, err := report.IO(t.Context(), cloud, project, by, 3, limit)
		if err != nil || instances == nil {
			t.Fatalf("IO() = %v, %v, want a slice and no error", instances, err)
		}
		lines := make([]string, len(instances))
		for i, v := range instances {
			lines[i] = fmt.Sprintf("%s %s..%s days %d disk %s peak %s network %s peak %s", v.ResourceID,
				v.WindowFrom.Format(time.DateOnly), v.WindowTo.Format(time.DateOnly), v.MeasuredDays,
				orDash(v.MeanDiskBPS), orDash(v.PeakDiskBPS), orDash(v.MeanNetworkBPS), orDash(v.PeakNetworkBPS))
		}
		return lines
	}

	t.Run("ranks by the mean disk rate", func(t *testing.T) {
		assertLines(t, "IO() by disk", rank(t, "p-io", instanceusage.ByDisk, 100), []string{
			"disk-high 2026-07-08..2026-07-11 days 3 disk 300 peak 900 network 10 peak 20",
			"tie-a 2026-07-08..2026-07-11 days 3 disk 200 peak 300 network 50 peak 60",
			"tie-b 2026-07-08..2026-07-11 days 3 disk 200 peak 300 network 40 peak 60",
			"other-thresholds 2026-07-08..2026-07-11 days 1 disk 150 peak 150 network - peak -",
			"network-high 2026-07-08..2026-07-11 days 3 disk 100 peak 100 network 1000 peak 5000",
		})
	})

	t.Run("ranks by the mean network rate", func(t *testing.T) {
		assertLines(t, "IO() by network", rank(t, "p-io", instanceusage.ByNetwork, 100), []string{
			"network-high 2026-07-08..2026-07-11 days 3 disk 100 peak 100 network 1000 peak 5000",
			"tie-a 2026-07-08..2026-07-11 days 3 disk 200 peak 300 network 50 peak 60",
			"tie-b 2026-07-08..2026-07-11 days 3 disk 200 peak 300 network 40 peak 60",
			"disk-high 2026-07-08..2026-07-11 days 3 disk 300 peak 900 network 10 peak 20",
		})
	})

	t.Run("cuts the ranking at the limit", func(t *testing.T) {
		got := rank(t, "p-io", instanceusage.ByDisk, 2)
		if len(got) != 2 || !strings.HasPrefix(got[0], "disk-high ") || !strings.HasPrefix(got[1], "tie-a ") {
			t.Errorf("IO() with a limit of 2 = %q, want disk-high and tie-a", got)
		}
	})

	t.Run("an instance without a mean and a project nothing is known of have no item", func(t *testing.T) {
		assertLines(t, "IO() of p-silent", rank(t, "p-silent", instanceusage.ByDisk, 100), []string{})
		assertLines(t, "IO() of p-unknown", rank(t, "p-unknown", instanceusage.ByNetwork, 100), []string{})
	})

	t.Run("takes the window of each cloud from its own newest day", func(t *testing.T) {
		instances, err := report.IO(t.Context(), "os-lagging", "p-lag", instanceusage.ByDisk, 3, 100)
		if err != nil || len(instances) != 1 {
			t.Fatalf("IO() of os-lagging = %v, %v, want one instance and no error", instances, err)
		}
		v := instances[0]
		line := fmt.Sprintf("%s %s..%s days %d disk %s", v.ResourceID,
			v.WindowFrom.Format(time.DateOnly), v.WindowTo.Format(time.DateOnly), v.MeasuredDays, orDash(v.MeanDiskBPS))
		assertLines(t, "IO() of os-lagging", []string{line}, []string{"vm-lag 2026-07-07..2026-07-10 days 2 disk 80"})
	})

	t.Run("refuses an unknown order", func(t *testing.T) {
		_, err := report.IO(t.Context(), cloud, "p-io", "cpu", 3, 100)
		if err == nil || !strings.HasPrefix(err.Error(), "ranking the instances by I/O: ") {
			t.Errorf("IO() by cpu error = %v, want the order refused", err)
		}
	})

	t.Run("sums the rates of the newest day per project", func(t *testing.T) {
		projects, err := report.NewestIO(t.Context())
		if err != nil {
			t.Fatalf("NewestIO() error = %v, want nil", err)
		}
		lines := make([]string, len(projects))
		for i, p := range projects {
			lines[i] = fmt.Sprintf("%s/%s disk %s network %s", p.Cloud, p.ProjectID, orDash(p.DiskBPS), orDash(p.NetworkBPS))
		}
		// The deleted instance was alive on the day, and its rows count. Each
		// cloud sums its own newest day.
		assertLines(t, "NewestIO()", lines, []string{
			"os-io/p-io disk 9900 network 10100",
			"os-io/p-silent disk - network -",
			"os-lagging/p-lag disk 90 network 9",
		})
	})
}

func TestLoadFailures(t *testing.T) {
	db := storetest.NewDB(t)
	closed, err := store.New(t.Context(), db.URL, 1)
	if err != nil {
		t.Fatalf("store.New() error = %v", err)
	}
	closed.Close()
	failing := instanceusage.New(sqlcgen.New(closed.Pool()), nil)
	filter := instanceusage.LoadFilter{Days: 3, MinSeconds: 86400, Thresholds: loadDefaults}

	for _, tc := range []struct {
		name, want string
		call       func() error
	}{
		{"Loaded", "listing the instance load: ", func() error {
			_, err := failing.Loaded(t.Context(), filter, nil, 10)
			return err
		}},
		{"LoadProjects", "listing the instance load: ", func() error {
			_, err := failing.LoadProjects(t.Context(), filter, 10)
			return err
		}},
		{"LoadWindows", "listing the counted days: ", func() error {
			_, err := failing.LoadWindows(t.Context(), 3, loadDefaults)
			return err
		}},
		{"IO", "ranking the instances by I/O: ", func() error {
			_, err := failing.IO(t.Context(), "os-a", "p-1", instanceusage.ByDisk, 3, 10)
			return err
		}},
		{"NewestIO", "summing the newest measured I/O: ", func() error {
			_, err := failing.NewestIO(t.Context())
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil || !strings.HasPrefix(err.Error(), tc.want) || errors.Unwrap(err) == nil {
				t.Errorf("%s() error = %v, want one that starts with %q and wraps the cause", tc.name, err, tc.want)
			}
		})
	}
}

// with returns d changed by change.
func (d loadDay) with(change func(*loadDay)) loadDay {
	change(&d)
	return d
}

// assertLines fails the test where got and want differ.
func assertLines(t *testing.T, what string, got, want []string) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s =\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
