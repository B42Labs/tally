package simulator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// usageOf places the usage of an oracle or fails the test.
func usageOf(t *testing.T, oracle Oracle) []Sample {
	t.Helper()

	samples, err := UsageOf(oracle, testMetricsInterval)
	if err != nil {
		t.Fatalf("UsageOf() error = %v, want nil", err)
	}
	return samples
}

// rateAt is what a counter accrued per second over the grid step that starts at
// the instant.
func rateAt(t *testing.T, series []Sample, at time.Time) float64 {
	t.Helper()

	for i := range series[:len(series)-1] {
		if series[i].At.Equal(at) {
			return float64(series[i+1].Value-series[i].Value) / testMetricsInterval.Seconds()
		}
	}
	t.Fatalf("the series holds no two samples from %s on", at.Format(time.RFC3339))
	return 0
}

// TestUsageOfAMonth reads the profile of every classic instance that lives to
// the end of July 2026 off its samples. The four profiles are told apart the
// way the instance usage and the instance load report tell them apart: by the
// share of the vCPUs and of the memory in an office hour and at night, and by
// the disk rate.
func TestUsageOfAMonth(t *testing.T) {
	month := faultyMonth(t, 1, Faults{})
	samples := usageOf(t, month.Oracle)

	if !slices.IsSortedFunc(samples, sampleOrder) {
		t.Error("the samples are not in the order of their instant, name and resource id")
	}

	// The 14th of July 2026 is a Tuesday, and every one of the instances is
	// active from the day before it.
	office := time.Date(2026, 7, 14, 10, 0, 0, 0, time.UTC)
	night := time.Date(2026, 7, 14, 2, 0, 0, 0, time.UTC)
	var got []string
	for _, instance := range instancesOf(month.Oracle) {
		last := instance.Intervals[len(instance.Intervals)-1]
		if instance.Workload != workloadClassic || last.To.Before(month.Oracle.PeriodTo) {
			continue
		}
		if last.State != stateActive || last.From.After(office.Truncate(24*time.Hour)) {
			t.Errorf("instance %s is %s from %s, want it active from the 14th on",
				instance.ResourceID, last.State, last.From.Format(time.RFC3339))
			continue
		}
		cpu := seriesOf(samples, cpuSeries, instance.ResourceID)
		read := seriesOf(samples, diskReadSeries, instance.ResourceID+"-vda")
		write := seriesOf(samples, diskWriteSeries, instance.ResourceID+"-vda")
		memory := seriesOf(samples, memorySeries, instance.ResourceID)
		vcpus := float64(sizeInt(last.Size, "vcpus"))
		ramMiB := float64(sizeInt(last.Size, "ram_gb")) * 1024
		got = append(got, fmt.Sprintf("cpu %.1f%% and %.1f%%, memory %.0f%%, disk %.0f and %.0f",
			100*rateAt(t, cpu, office)/1e9/vcpus, 100*rateAt(t, cpu, night)/1e9/vcpus,
			100*float64(memory[len(memory)-1].Value)/ramMiB,
			rateAt(t, read, office), rateAt(t, write, night)))
	}
	const (
		idle      = "cpu 2.0% and 2.0%, memory 20%, disk 1024 and 1024"
		oversized = "cpu 15.0% and 1.5%, memory 30%, disk 1048576 and 104858"
		normal    = "cpu 75.0% and 7.5%, memory 70%, disk 1048576 and 104858"
		saturated = "cpu 97.0% and 97.0%, memory 95%, disk 8388608 and 8388608"
	)
	want := []string{idle, oversized, normal, idle, oversized, saturated, idle, oversized, normal}
	if !slices.Equal(got, want) {
		t.Errorf("the classic instances of July use\n%s\nwant\n%s",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Every other instance is normal, whatever the workload.
	runners := 0
	for _, instance := range instancesOf(month.Oracle) {
		if instance.Workload != workloadCI {
			continue
		}
		runners++
		for _, sample := range seriesOf(samples, memorySeries, instance.ResourceID) {
			ramMiB := int64(sizeInt(instance.Intervals[0].Size, "ram_gb")) * 1024
			if want := ramMiB * 70 / 100; sample.Value != want {
				t.Fatalf("the runner %s uses %d MiB, want %d", instance.ResourceID, sample.Value, want)
			}
		}
	}
	if runners == 0 {
		t.Error("the month holds no runner, want instances of another workload than the classic one")
	}
}

// TestUsageOfAStoppedInstance walks one instance through every state a server
// takes and resizes it: the counters stand still and the memory has no sample
// while it is not active, and they run on from where they stood afterwards.
func TestUsageOfAStoppedInstance(t *testing.T) {
	start := cloudDay(2)
	states := []string{stateActive, stateShutoff, stateShelved, stateActive}
	instance := spanInstance("srv-a", workloadGardener, start, states...)
	// The last interval runs on a smaller flavor.
	instance.Intervals[3].Size = instanceSizeOf(flavors[0], "")
	samples := usageOf(t, testOracle(instance))

	const perInterval = int(4 * time.Hour / testMetricsInterval)
	for _, name := range []string{cpuSeries, diskReadSeries, diskWriteSeries} {
		id := "srv-a"
		if name != cpuSeries {
			id = "srv-a-vda"
		}
		series := seriesOf(samples, name, id)
		if len(series) != len(states)*perInterval {
			t.Fatalf("%s holds %d samples, want one per grid step of the instance, %d",
				name, len(series), len(states)*perInterval)
		}
		if first := series[0].Value; first != 0 {
			t.Errorf("%s starts at %d, want 0", name, first)
		}
		stopped := series[perInterval].Value
		if stopped <= 0 {
			t.Errorf("%s stands at %d after four active hours, want it to have accrued", name, stopped)
		}
		for _, sample := range series[perInterval : 3*perInterval+1] {
			if sample.Value != stopped {
				t.Fatalf("%s moved to %d at %s while the instance was not active, want %d",
					name, sample.Value, sample.At.Format(time.RFC3339), stopped)
			}
		}
		if last := series[len(series)-1].Value; last <= stopped {
			t.Errorf("%s ends at %d, want more than the %d it stood at", name, last, stopped)
		}
	}

	memory := seriesOf(samples, memorySeries, "srv-a")
	if len(memory) != 2*perInterval {
		t.Fatalf("the memory holds %d samples, want the %d of the two active intervals",
			len(memory), 2*perInterval)
	}
	for _, sample := range memory {
		if hours := sample.At.Sub(start).Hours(); hours >= 4 && hours < 12 {
			t.Fatalf("the memory has a sample at %s, while the instance was not active",
				sample.At.Format(time.RFC3339))
		}
	}
	if first, last := memory[0].Value, memory[len(memory)-1].Value; first != 5734 || last != 1433 {
		t.Errorf("the memory goes from %d to %d MiB over the resize, want 70 %% of 8 GiB and of 2", first, last)
	}
}

func TestUsageOfAnEmptyOracle(t *testing.T) {
	volume := OracleResource{ResourceType: typeVolume, ResourceID: "vol-a"}
	unlived := OracleResource{ResourceType: typeInstance, ResourceID: "srv-a", Workload: workloadClassic}
	for name, oracle := range map[string]Oracle{
		"no resource":                     testOracle(),
		"no instance":                     testOracle(volume),
		"an instance without an interval": testOracle(unlived),
	} {
		t.Run(name, func(t *testing.T) {
			if samples := usageOf(t, oracle); len(samples) != 0 {
				t.Errorf("UsageOf() placed %d samples, want none", len(samples))
			}
		})
	}
}

// TestUsageRefusesAnActiveInstanceWithoutASize holds the generator to naming
// the instance whose load it cannot state. The same size on a stopped instance
// is no reason to refuse it, because nothing is a share of it.
func TestUsageRefusesAnActiveInstanceWithoutASize(t *testing.T) {
	instance := spanInstance("srv-a", workloadClassic, cloudDay(2), stateShutoff, stateActive)
	instance.Intervals[0].Size = nil
	if samples := usageOf(t, testOracle(instance)); len(samples) == 0 {
		t.Error("UsageOf() placed no sample, want those of the sized interval")
	}

	instance.Intervals[1].Size = map[string]any{"vcpus": instance.Intervals[1].Size["vcpus"]}
	samples, err := UsageOf(testOracle(instance), testMetricsInterval)
	if err == nil {
		t.Fatalf("UsageOf() error = nil with %d samples, want a refusal", len(samples))
	}
	for _, want := range []string{"srv-a", "ram_gb"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("UsageOf() error = %q, want it to name %s", err, want)
		}
	}
}

// The SHA-256 of what seed 1 makes of July 2026 on testCloud: the traffic
// samples one line each, oracle.json with its traffic rows, and
// notifications.jsonl. All three were taken from the generator before the usage
// samples joined the month. The file shares joined it later and added
// themselves to the last two, which renumbered the noise after the first
// share's .start and changed nothing else, so those two were taken again then,
// and once more when the bare-metal servers joined it the same way. The buckets
// are in oracle.json alone, because no notification announces one, so that digest
// was the only one taken again when they joined.
const (
	trafficDigest       = "668c90f8f352a0ea173a67da66d552c284407afd74845bf57c52039cf68eed4f"
	oracleDigest        = "c583d7cd7a4c883a9bca078e69201b4b21b8c3067d42f61185146e7a426ae6b4"
	notificationsDigest = "e55cf657f52f81a2d21b0648a26e2345bf917ad5a5461b427573773320c4c112"
)

// TestUsageLeavesTheMonthUnchanged is the guard on the billed half of a month.
// The network counters feed the billed egress, so a month whose usage is placed
// carries the same notifications, the same oracle and the same counters as one
// of a build that placed none.
func TestUsageLeavesTheMonthUnchanged(t *testing.T) {
	month := faultyMonth(t, 1, Faults{})
	usageOf(t, month.Oracle)
	samples, rows := trafficOf(t, month.Oracle, 1, testMetricsInterval)
	month.Oracle.Traffic = rows

	traffic := sha256.New()
	for _, s := range samples {
		_, _ = fmt.Fprintf(traffic, "%s %s %v %d %d\n",
			s.At.UTC().Format(time.RFC3339), s.Name, s.Labels, s.Value, s.Kind)
	}
	if got := hex.EncodeToString(traffic.Sum(nil)); got != trafficDigest {
		t.Errorf("the traffic of seed 1 hashes to %s, want %s", got, trafficDigest)
	}

	oracle := filepath.Join(t.TempDir(), "oracle.json")
	if err := WriteOracle(oracle, month.Oracle); err != nil {
		t.Fatalf("WriteOracle() error = %v, want nil", err)
	}
	notifications := filepath.Join(t.TempDir(), "notifications.jsonl")
	if err := WriteStream(notifications, month.Stream); err != nil {
		t.Fatalf("WriteStream() error = %v, want nil", err)
	}
	for path, want := range map[string]string{oracle: oracleDigest, notifications: notificationsDigest} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the file back: %v", err)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s of seed 1 hashes to %s, want %s", filepath.Base(path), got, want)
		}
	}
}

// TestMergeByInstant holds the one list a run pushes to the order the pusher
// walks it in. A sample out of order would leave with the step of a later one.
func TestMergeByInstant(t *testing.T) {
	at := func(name string, minutes ...int) []Sample {
		samples := make([]Sample, 0, len(minutes))
		for _, minute := range minutes {
			samples = append(samples, Sample{Name: name, At: july2026.Add(time.Duration(minute) * time.Minute)})
		}
		return samples
	}
	for name, tc := range map[string]struct {
		a, b []Sample
		want string
	}{
		"interleaved":     {at("a", 0, 5, 10), at("b", 5, 5, 15), "a0 a5 b5 b5 a10 b15"},
		"one list ends":   {at("a", 10), at("b", 0, 5), "b0 b5 a10"},
		"no usage sample": {at("a", 0, 5), nil, "a0 a5"},
		"nothing at all":  {nil, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, s := range mergeByInstant(tc.a, tc.b) {
				got = append(got, fmt.Sprintf("%s%.0f", s.Name, s.At.Sub(july2026).Minutes()))
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("mergeByInstant() = %v, want %s", got, tc.want)
			}
		})
	}
}
