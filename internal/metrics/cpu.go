package metrics

import (
	"strconv"
	"strings"
	"time"
)

// CPUSample captures a point-in-time cgroup CPU usage and throttling reading.
type CPUSample struct {
	UsageUsec     uint64
	ThrottledUsec uint64
	SampledAt     time.Time
}

// ParseCgroupCPUStat parses cgroup v2 cpu.stat contents into cumulative usage_usec and throttled_usec.
func ParseCgroupCPUStat(content string) (usageUsec, throttledUsec uint64, ok bool) {
	var hasUsage bool
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "usage_usec":
			usageUsec = v
			hasUsage = true
		case "throttled_usec":
			throttledUsec = v
		}
	}
	return usageUsec, throttledUsec, hasUsage
}

// ComputeCPUDelta converts two CPUSamples into CPU percentage (100% = 1 full core) and throttled milliseconds.
func ComputeCPUDelta(prev, cur CPUSample) (cpuPct float64, throttledMs int64, ok bool) {
	if prev.SampledAt.IsZero() || !cur.SampledAt.After(prev.SampledAt) {
		return 0, 0, false
	}
	if cur.UsageUsec < prev.UsageUsec {
		return 0, 0, false
	}

	wallUsec := float64(cur.SampledAt.Sub(prev.SampledAt).Microseconds())
	if wallUsec <= 0 {
		return 0, 0, false
	}

	cpuPct = (float64(cur.UsageUsec-prev.UsageUsec) / wallUsec) * 100.0
	if cpuPct < 0 {
		cpuPct = 0
	}
	if cur.ThrottledUsec >= prev.ThrottledUsec {
		throttledMs = int64((cur.ThrottledUsec - prev.ThrottledUsec) / 1000)
	}
	return cpuPct, throttledMs, true
}
