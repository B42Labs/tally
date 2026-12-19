package simulator

import (
	"fmt"
	"time"
)

// The usage of a month is what its instances made of the size they reserved:
// the CPU time, the memory and the disk traffic Ceilometer polls off the
// hypervisor beside the network counters of metrics.go. The instance usage
// report of the Reporting API reads it.
//
// It has a file and a function of its own because the network counters are
// billed and these are not: nothing of them reaches the oracle.

// The four meters as Ceilometer's Prometheus exporter publishes them.
const (
	cpuSeries       = "ceilometer_cpu_total"
	memorySeries    = "ceilometer_memory_usage"
	diskReadSeries  = "ceilometer_disk_device_read_bytes_total"
	diskWriteSeries = "ceilometer_disk_device_write_bytes_total"
)

// rootDevice is the device behind the instance id in the resource id of the two
// disk meters, which are polled per device and not per instance.
const rootDevice = "vda"

// nanosPerPercentSecond is the CPU time one percent of one vCPU takes in a
// second.
const nanosPerPercentSecond = int64(time.Second) / 100

// usageProfile is what an instance uses of its size while it is active. The CPU
// and the memory are percent of the vCPUs and the memory of the size, and the
// disk is bytes per second in each direction. A steady profile holds its level
// around the clock, and every other one weighs its CPU and its disk by the
// working week of profile.go, so that the level is that of an office hour.
type usageProfile struct {
	cpuPercent    int64
	memoryPercent int64
	diskBPS       int64
	steady        bool
}

// The four profiles. They are told apart by the default CPU, memory and disk
// thresholds of the instance usage report: idle lies below the idle ones,
// oversized below the oversized ones with a disk that is busy, and normal above
// them all. saturated lies above the default load thresholds of the instance
// load report around the clock, and its disk is the busiest. The network of
// TrafficOf is the same for the four.
var (
	idleUsage      = usageProfile{cpuPercent: 2, memoryPercent: 20, diskBPS: 1 << 10, steady: true}
	oversizedUsage = usageProfile{cpuPercent: 15, memoryPercent: 30, diskBPS: 1 << 20}
	normalUsage    = usageProfile{cpuPercent: 75, memoryPercent: 70, diskBPS: 1 << 20}
	saturatedUsage = usageProfile{cpuPercent: 97, memoryPercent: 95, diskBPS: 8 << 20, steady: true}
)

// usageProfiles is the order the classic instances that live to the end of the
// month take the profiles in. The turn is six long, so every instance that is
// idle or oversized in a turn of the first three stays so, and every second one
// that would be normal is saturated.
var usageProfiles = []usageProfile{idleUsage, oversizedUsage, normalUsage, idleUsage, oversizedUsage, saturatedUsage}

// UsageOf places the CPU, memory and disk samples of a month on the grid
// TrafficOf places its counters on, ordered the same way: by instant, then by
// name and resource id.
//
// The classic instances that live to the end of the month take the profiles of
// usageProfiles in turn, in the order of the oracle, and every other instance
// is normal. No random stream is drawn, so a month whose usage was placed renders
// the notifications, the oracle and the traffic of one whose usage was not.
//
// The counters accrue only while the instance is active and stay flat through
// every other state. The memory gauge has no sample then, because a server that
// does not run answers no poll for it.
//
// An active instance without vCPUs or memory in its size is refused: its load
// is a share of them, and a month in which it used nothing would be read as an
// idle instance.
func UsageOf(oracle Oracle, interval time.Duration) ([]Sample, error) {
	samples := make([]Sample, 0)
	turn := 0
	for _, resource := range oracle.Resources {
		if resource.ResourceType != typeInstance || len(resource.Intervals) == 0 {
			continue
		}
		profile := normalUsage
		last := resource.Intervals[len(resource.Intervals)-1]
		if resource.Workload == workloadClassic && !last.To.Before(oracle.PeriodTo) {
			profile = usageProfiles[turn%len(usageProfiles)]
			turn++
		}
		var err error
		if samples, err = appendUsage(samples, oracle, resource, profile, interval); err != nil {
			return nil, err
		}
	}

	sortSamples(samples)
	return samples, nil
}

// appendUsage states the meters of one instance over its intervals. The value
// of a counter is the sum of the steps before it, as it is in appendTraffic,
// and it runs on through a resize and a change of project.
func appendUsage(samples []Sample, oracle Oracle, resource OracleResource, profile usageProfile,
	interval time.Duration,
) ([]Sample, error) {
	stepSeconds := int64(interval / time.Second)
	// The bytes of the two directions are equal, so one sum states both.
	var cpuNanos, diskBytes int64
	for _, held := range resource.Intervals {
		active := held.State == stateActive
		vcpus := int64(sizeInt(held.Size, "vcpus"))
		memoryMiB := sizeDecimal(held.Size, "ram_gb").Mul(mebibytesPerGibibyte).IntPart()
		if active && (vcpus <= 0 || memoryMiB <= 0) {
			return nil, fmt.Errorf("instance %s is active from %s with the size %v, "+
				"which states no vcpus or no ram_gb to use a share of",
				resource.ResourceID, held.From.Format(time.RFC3339), held.Size)
		}

		// One map per interval, because the project may change with it.
		labels := func(resourceID string) map[string]string {
			return map[string]string{
				"platform":      platformOpenStack,
				"cloud":         oracle.Cloud,
				"resource_type": typeInstance,
				"resource_id":   resourceID,
				"project_id":    held.ProjectID,
			}
		}
		instance, device := labels(resource.ResourceID), labels(resource.ResourceID+"-"+rootDevice)

		for s := gridStepAtOrAfter(oracle.PeriodFrom, held.From, interval); s.Before(held.To); s = s.Add(interval) {
			samples = append(samples,
				Sample{Name: cpuSeries, Labels: instance, Value: cpuNanos, At: s, Kind: KindCounter},
				Sample{Name: diskReadSeries, Labels: device, Value: diskBytes, At: s, Kind: KindCounter},
				Sample{Name: diskWriteSeries, Labels: device, Value: diskBytes, At: s, Kind: KindCounter})
			if !active {
				continue
			}
			samples = append(samples, Sample{
				Name: memorySeries, Labels: instance, Value: memoryMiB * profile.memoryPercent / 100,
				At: s, Kind: KindGauge,
			})

			weight := int64(officeWeight)
			if !profile.steady {
				weight = int64(hourWeight(s))
			}
			cpuNanos += vcpus * profile.cpuPercent * nanosPerPercentSecond * stepSeconds * weight / officeWeight
			diskBytes += profile.diskBPS * stepSeconds * weight / officeWeight
		}
	}
	return samples, nil
}
