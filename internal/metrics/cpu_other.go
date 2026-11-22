//go:build !linux

package metrics

// ReadContainerCPU is a stub on non-Linux hosts where Linux cgroup metrics are unavailable.
func ReadContainerCPU() (CPUSample, bool) {
	return CPUSample{}, false
}
