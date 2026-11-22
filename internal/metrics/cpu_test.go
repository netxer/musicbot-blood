package metrics

import (
	"math"
	"testing"
	"time"
)

func TestParseCgroupCPUStat(t *testing.T) {
	sample := `usage_usec 19119809
user_usec 9760136
system_usec 9359672
nr_periods 10
nr_throttled 2
throttled_usec 45000
nr_bursts 0
burst_usec 0
`
	usage, throttled, ok := ParseCgroupCPUStat(sample)
	if !ok {
		t.Fatal("expected ParseCgroupCPUStat to succeed")
	}
	if usage != 19119809 {
		t.Fatalf("usage_usec = %d, want 19119809", usage)
	}
	if throttled != 45000 {
		t.Fatalf("throttled_usec = %d, want 45000", throttled)
	}

	if _, _, ok := ParseCgroupCPUStat("user_usec 100\n"); ok {
		t.Fatal("expected ParseCgroupCPUStat to return ok=false when usage_usec missing")
	}
}

func TestComputeCPUDelta(t *testing.T) {
	t0 := time.Unix(1000, 0)
	t1 := t0.Add(2 * time.Second) // 2,000,000 wall usec

	prev := CPUSample{UsageUsec: 1_000_000, ThrottledUsec: 10_000, SampledAt: t0}
	cur := CPUSample{UsageUsec: 1_500_000, ThrottledUsec: 25_000, SampledAt: t1}

	pct, throttledMs, ok := ComputeCPUDelta(prev, cur)
	if !ok {
		t.Fatal("expected ComputeCPUDelta to succeed")
	}
	// 500,000 usec / 2,000,000 wall usec = 25.0%
	if math.Abs(pct-25.0) > 0.001 {
		t.Fatalf("cpuPct = %v, want 25.0", pct)
	}
	if throttledMs != 15 {
		t.Fatalf("throttledMs = %d, want 15", throttledMs)
	}

	// Non-increasing wall time or counter resets return ok=false.
	if _, _, ok := ComputeCPUDelta(cur, prev); ok {
		t.Fatal("expected ComputeCPUDelta with reversed timestamps to return ok=false")
	}
	if _, _, ok := ComputeCPUDelta(CPUSample{}, cur); ok {
		t.Fatal("expected ComputeCPUDelta with zero prev timestamp to return ok=false")
	}
}
