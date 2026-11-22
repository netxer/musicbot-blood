package audio

import (
	"fmt"
	"math"
)

const (
	// InputSampleRate is go-librespot's output sample rate (44.1 kHz).
	InputSampleRate = 44100
	// OutputSampleRate is Discord/Opus's required sample rate (48 kHz).
	OutputSampleRate = 48000
	// Channels is stereo channel count.
	Channels = 2

	// InputFramesPer20ms is exact 20ms frame count at 44.1 kHz (882).
	InputFramesPer20ms = InputSampleRate / 50
	// OutputFramesPer20ms is exact 20ms frame count at 48 kHz (960).
	OutputFramesPer20ms = OutputSampleRate / 50

	// InputSamplesPer20ms is interleaved int16 samples per 20ms at 44.1 kHz stereo.
	InputSamplesPer20ms = InputFramesPer20ms * Channels
	// OutputSamplesPer20ms is interleaved int16 samples per 20ms at 48 kHz stereo.
	OutputSamplesPer20ms = OutputFramesPer20ms * Channels
	// InputBytesPer20ms is s16le byte count per 20ms at 44.1 kHz stereo.
	InputBytesPer20ms = InputSamplesPer20ms * 2
	// OutputBytesPer20ms is s16le byte count per 20ms at 48 kHz stereo.
	OutputBytesPer20ms = OutputSamplesPer20ms * 2
	// OutputFloat32BytesPer20ms is float32le byte count per 20ms at 48 kHz stereo (7680 bytes).
	OutputFloat32BytesPer20ms = OutputSamplesPer20ms * 4

	historyFrames = 3
)

// Resampler converts 20ms blocks of interleaved stereo s16le PCM from 44.1 kHz
// (882 frames) to 48 kHz (960 frames) using 4-point Catmull-Rom interpolation.
type Resampler struct {
	primed bool
	buf    [historyFrames + InputFramesPer20ms][Channels]float64
}

// NewResampler constructs a clean 44.1 kHz -> 48 kHz stereo resampler.
func NewResampler() *Resampler {
	return &Resampler{}
}

// Reset clears the interpolation history after a stream pause or restart.
func (r *Resampler) Reset() {
	r.primed = false
	r.buf = [historyFrames + InputFramesPer20ms][Channels]float64{}
}

// Process resamples exactly InputSamplesPer20ms samples into OutputSamplesPer20ms samples.
func (r *Resampler) Process(in []int16, out []int16) error {
	if len(in) != InputSamplesPer20ms {
		return fmt.Errorf("expected %d input samples, got %d", InputSamplesPer20ms, len(in))
	}
	if len(out) != OutputSamplesPer20ms {
		return fmt.Errorf("expected %d output samples, got %d", OutputSamplesPer20ms, len(out))
	}

	if !r.primed {
		l0, r0 := float64(in[0]), float64(in[1])
		for i := range historyFrames {
			r.buf[i][0] = l0
			r.buf[i][1] = r0
		}
		r.primed = true
	}

	for i := range InputFramesPer20ms {
		r.buf[historyFrames+i][0] = float64(in[i*Channels])
		r.buf[historyFrames+i][1] = float64(in[i*Channels+1])
	}

	const ratio = float64(InputFramesPer20ms) / float64(OutputFramesPer20ms) // 147 / 160
	for i := range OutputFramesPer20ms {
		srcPos := 1.0 + float64(i)*ratio
		idx := int(srcPos)
		frac := srcPos - float64(idx)

		for ch := range Channels {
			v := catmullRom(
				r.buf[idx-1][ch],
				r.buf[idx][ch],
				r.buf[idx+1][ch],
				r.buf[idx+2][ch],
				frac,
			)
			out[i*Channels+ch] = clampInt16(v)
		}
	}

	// Preserve trailing 3 input frames so the next 20ms block starts seamlessly at srcPos=1.0.
	copy(r.buf[:historyFrames], r.buf[InputFramesPer20ms:])
	return nil
}

func catmullRom(p0, p1, p2, p3, t float64) float64 {
	t2 := t * t
	t3 := t2 * t
	return 0.5 * (2.0*p1 +
		(-p0+p2)*t +
		(2.0*p0-5.0*p1+4.0*p2-p3)*t2 +
		(-p0+3.0*p1-3.0*p2+p3)*t3)
}

func clampInt16(v float64) int16 {
	rounded := math.Round(v)
	if rounded >= math.MaxInt16 {
		return math.MaxInt16
	}
	if rounded <= math.MinInt16 {
		return math.MinInt16
	}
	return int16(rounded)
}
