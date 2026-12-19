package instanceusage

// LoadThresholds are the shares of its size an instance's CPU and memory have
// to be above for a five-minute step to count as time at the limit. They are
// set per deployment and counted when a day is measured, so a day counts only
// under the thresholds it was measured with.
type LoadThresholds struct{ CPUPercent, MemoryPercent float64 }
