package media

import (
	"encoding/binary"
	"math"
)

const (
	// PCMFrameBytes48kFloat32 is one 20ms stereo 48 kHz float32le PCM frame (960 * 2 * 4 = 7680 bytes).
	PCMFrameBytes48kFloat32 = 960 * 2 * 4
)

// scaleFloat32PCMInPlace scales little-endian float32 stereo PCM samples in buf by gain (0.0..1.0).
func scaleFloat32PCMInPlace(buf []byte, gain float32) {
	if gain >= 0.9999 {
		return
	}
	if gain <= 0 {
		clear(buf)
		return
	}
	for i := 0; i+4 <= len(buf); i += 4 {
		sample := math.Float32frombits(binary.LittleEndian.Uint32(buf[i:]))
		sample *= gain
		binary.LittleEndian.PutUint32(buf[i:], math.Float32bits(sample))
	}
}

func clampVolumePercent(percent int) int {
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}
