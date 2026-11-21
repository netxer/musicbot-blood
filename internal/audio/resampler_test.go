package audio

import (
	"math"
	"testing"
)

func TestResampler_InvalidLengths(t *testing.T) {
	r := NewResampler()
	in := make([]int16, InputSamplesPer20ms)
	out := make([]int16, OutputSamplesPer20ms)

	if err := r.Process(in[:10], out); err == nil {
		t.Fatal("expected error for wrong input length")
	}
	if err := r.Process(in, out[:10]); err == nil {
		t.Fatal("expected error for wrong output length")
	}
}

func TestResampler_DCPreservationAndChannelIsolation(t *testing.T) {
	r := NewResampler()
	in := make([]int16, InputSamplesPer20ms)
	out := make([]int16, OutputSamplesPer20ms)

	for i := range InputFramesPer20ms {
		in[i*2] = 12345
		in[i*2+1] = -6789
	}

	for block := range 3 {
		if err := r.Process(in, out); err != nil {
			t.Fatalf("block %d: %v", block, err)
		}
		for i := range OutputFramesPer20ms {
			if out[i*2] != 12345 {
				t.Fatalf("block %d frame %d left = %d, want 12345", block, i, out[i*2])
			}
			if out[i*2+1] != -6789 {
				t.Fatalf("block %d frame %d right = %d, want -6789", block, i, out[i*2+1])
			}
		}
	}
}

func TestResampler_SineWaveContinuity(t *testing.T) {
	r := NewResampler()
	in := make([]int16, InputSamplesPer20ms)
	out := make([]int16, OutputSamplesPer20ms)

	const freq = 1000.0
	const amp = 16000.0
	const totalBlocks = 5

	var allOut []int16
	for block := range totalBlocks {
		for i := range InputFramesPer20ms {
			n := float64(block*InputFramesPer20ms + i)
			sample := int16(math.Round(amp * math.Sin(2*math.Pi*freq*n/InputSampleRate)))
			in[i*2] = sample
			in[i*2+1] = -sample
		}
		if err := r.Process(in, out); err != nil {
			t.Fatalf("block %d: %v", block, err)
		}
		allOut = append(allOut, out...)
	}

	// Skip initial startup transient (first 40 output frames) and verify smooth 1 kHz output
	// with stereo polarity preserved and no block-boundary clicks.
	maxJump := 0
	prevL := int(allOut[40*2])
	for i := 40; i < totalBlocks*OutputFramesPer20ms; i++ {
		l := int(allOut[i*2])
		rSample := int(allOut[i*2+1])
		if diff := l + rSample; diff < -2 || diff > 2 {
			t.Fatalf("frame %d stereo symmetry mismatch: L=%d R=%d", i, l, rSample)
		}
		jump := l - prevL
		if jump < 0 {
			jump = -jump
		}
		if jump > maxJump {
			maxJump = jump
		}
		prevL = l
	}

	// Max per-sample delta at 48 kHz for 1 kHz sine of amplitude 16000 is ~16000 * 2*pi*1000/48000 = ~2094.
	if maxJump > 2300 {
		t.Fatalf("unexpected sample discontinuity/click: maxJump=%d", maxJump)
	}

	// Measure dominant frequency via zero crossings after transient.
	crossings := 0
	for i := 41; i < totalBlocks*OutputFramesPer20ms; i++ {
		prev := allOut[(i-1)*2]
		cur := allOut[i*2]
		if (prev <= 0 && cur > 0) || (prev >= 0 && cur < 0) {
			crossings++
		}
	}
	durationSec := float64(totalBlocks*OutputFramesPer20ms-40) / OutputSampleRate
	measuredFreq := float64(crossings) / (2.0 * durationSec)
	if math.Abs(measuredFreq-freq) > 30.0 {
		t.Fatalf("measured freq = %.1f Hz, want ~%.1f Hz", measuredFreq, freq)
	}
}
