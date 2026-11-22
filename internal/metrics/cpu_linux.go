//go:build linux

package metrics

import (
	"os"
	"time"
)

const cgroupCPUStatPath = "/sys/fs/cgroup/cpu.stat"

// ReadContainerCPU reads cumulative container CPU usage and throttling counters from cgroup v2.
func ReadContainerCPU() (CPUSample, bool) {
	data, err := os.ReadFile(cgroupCPUStatPath)
	if err != nil {
		return CPUSample{}, false
	}
	usageUsec, throttledUsec, ok := ParseCgroupCPUStat(string(data))
	if !ok {
		return CPUSample{}, false
	}
	return CPUSample{
		UsageUsec:     usageUsec,
		ThrottledUsec: throttledUsec,
		SampledAt:     time.Now(),
	}, true
}
