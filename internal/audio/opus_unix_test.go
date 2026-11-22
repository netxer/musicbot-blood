//go:build !windows

package audio

import (
	"math"
	"testing"
)

func TestCgoOpusEncoder_Default510kAndLiveBitrateSwitch(t *testing.T) {
	enc, err := newOpusEncoder()
	if err != nil {
		t.Fatalf("newOpusEncoder error: %v", err)
	}
	defer func() {
		if closer, ok := enc.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}()

	cfg, ok := enc.(bitrateConfigurable)
	if !ok {
		t.Fatal("cgoOpusEncoder must implement bitrateConfigurable")
	}
	if got := cfg.Bitrate(); got != 510000 {
		t.Fatalf("initial Bitrate() = %d, want 510000", got)
	}

	// Build a 20ms 48kHz stereo float32 sine wave frame.
	pcm := make([]float32, OutputSamplesPer20ms)
	for i := range OutputSamplesPer20ms / 2 {
		v := float32(0.25 * math.Sin(2*math.Pi*440*float64(i)/float64(OutputSampleRate)))
		pcm[i*2] = v
		pcm[i*2+1] = v
	}
	out := make([]byte, maxOpusPacketBytes)

	if n, err := enc.EncodeFloat32(pcm, out); err != nil || n == 0 {
		t.Fatalf("encode at default 510kbps failed: n=%d err=%v", n, err)
	}

	for _, target := range []int{384000, 128000, 64000, 510000} {
		if err := cfg.SetBitrate(target); err != nil {
			t.Fatalf("SetBitrate(%d) error: %v", target, err)
		}
		if got := cfg.Bitrate(); got != target {
			t.Fatalf("Bitrate() = %d, want %d", got, target)
		}
		if n, err := enc.EncodeFloat32(pcm, out); err != nil || n == 0 {
			t.Fatalf("encode at %d bps failed: n=%d err=%v", target, n, err)
		}
	}

	for _, bad := range []int{0, MinOpusBitrate - 1, MaxOpusBitrate + 1} {
		if err := cfg.SetBitrate(bad); err == nil {
			t.Fatalf("expected error for invalid bitrate %d", bad)
		}
	}
}
