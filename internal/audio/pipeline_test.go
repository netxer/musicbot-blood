package audio

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

type mockEncoder struct {
	encodeCount atomic.Int64
	lastLen     atomic.Int64
}

func (m *mockEncoder) Encode(pcm []int16, data []byte) (int, error) {
	m.encodeCount.Add(1)
	m.lastLen.Store(int64(len(pcm)))
	// Encode first sample into 4 bytes so tests can verify content propagation.
	binary.LittleEndian.PutUint16(data[0:2], uint16(pcm[0]))
	binary.LittleEndian.PutUint16(data[2:4], uint16(len(pcm)))
	return 4, nil
}

func buildTestPCMBlock(val int16) []byte {
	buf := make([]byte, InputBytesPer20ms)
	for i := range InputSamplesPer20ms {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(val))
	}
	return buf
}

func TestPipeline_ResamplesAndDeliversOpusFrames(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockEncoder{}
	p := newPipelineWithIO(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()

	block := buildTestPCMBlock(1024)
	go func() {
		for range 3 {
			if _, err := pw.Write(block); err != nil {
				return
			}
		}
	}()

	for i := range 3 {
		var frame []byte
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			var err error
			frame, err = provider.ProvideOpusFrame()
			if err != nil {
				t.Fatalf("frame %d unexpected error: %v", i, err)
			}
			if len(frame) > 0 {
				break
			}
		}
		if len(frame) != 4 {
			t.Fatalf("frame %d len = %d, want 4", i, len(frame))
		}
		sample := int16(binary.LittleEndian.Uint16(frame[0:2]))
		pcmLen := int(binary.LittleEndian.Uint16(frame[2:4]))
		if sample != 1024 || pcmLen != OutputSamplesPer20ms {
			t.Fatalf("frame %d got sample=%d pcmLen=%d, want 1024/%d", i, sample, pcmLen, OutputSamplesPer20ms)
		}
	}
	_ = pw.Close()
}

func TestPipeline_ReturnsSilenceWhenIdleAndEOFOnClose(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	enc := &mockEncoder{}
	p := newPipelineWithIO(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()

	provider := p.NewFrameProvider()
	frame, err := provider.ProvideOpusFrame()
	if err != nil {
		t.Fatalf("expected nil error on idle silence, got %v", err)
	}
	if frame != nil {
		t.Fatalf("expected nil silence frame when idle, got %v", frame)
	}

	provider.Close()
	if _, err := provider.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("expected io.EOF after provider.Close(), got %v", err)
	}
}

func TestPipeline_DiscardsWithoutConsumerAndSwapsProvidersSafely(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockEncoder{}
	p := newPipelineWithIO(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()

	// Write a block while no provider is active; encoder should not be called.
	if _, err := pw.Write(buildTestPCMBlock(500)); err != nil {
		t.Fatalf("write: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if got := enc.encodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 encodes without active provider, got %d", got)
	}

	p1 := p.NewFrameProvider()
	p2 := p.NewFrameProvider()

	// Closing stale p1 must NOT clear p2's active generation.
	p1.Close()
	if p.activeGen.Load() == 0 {
		t.Fatal("closing stale provider unexpectedly detached active provider")
	}

	if _, err := pw.Write(bytes.Repeat(buildTestPCMBlock(777), 1)); err != nil {
		t.Fatalf("write: %v", err)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	var got []byte
	for time.Now().Before(deadline) {
		f, err := p2.ProvideOpusFrame()
		if err != nil {
			t.Fatalf("p2 error: %v", err)
		}
		if len(f) > 0 {
			got = f
			break
		}
	}
	if len(got) == 0 {
		t.Fatal("expected p2 to receive frame after stale p1 closed")
	}
	p2.Close()
	if p.activeGen.Load() != 0 {
		t.Fatal("expected activeGen to reset to 0 after p2 closed")
	}
	_ = pw.Close()
}

func buildTestPCMBlock48k(val int16) []byte {
	buf := make([]byte, OutputBytesPer20ms)
	for i := range OutputSamplesPer20ms {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(val))
	}
	return buf
}

func TestPipeline48k_DirectEncodeAndSilenceGate(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockEncoder{}
	p := newPipelineWithIO48k(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()

	// 1. Initial all-zero blocks before any audio must be suppressed.
	for range 3 {
		if _, err := pw.Write(buildTestPCMBlock48k(0)); err != nil {
			t.Fatalf("write initial silence: %v", err)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := enc.encodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 encodes during initial silence, got %d", got)
	}

	// 2. Non-zero 48k audio is encoded directly without resampling.
	for range 2 {
		if _, err := pw.Write(buildTestPCMBlock48k(1234)); err != nil {
			t.Fatalf("write audio: %v", err)
		}
	}
	for i := range 2 {
		var frame []byte
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			var err error
			frame, err = provider.ProvideOpusFrame()
			if err != nil {
				t.Fatalf("frame %d error: %v", i, err)
			}
			if len(frame) > 0 {
				break
			}
		}
		if len(frame) != 4 {
			t.Fatalf("frame %d len = %d, want 4", i, len(frame))
		}
		sample := int16(binary.LittleEndian.Uint16(frame[0:2]))
		pcmLen := int(binary.LittleEndian.Uint16(frame[2:4]))
		if sample != 1234 || pcmLen != OutputSamplesPer20ms {
			t.Fatalf("frame %d got sample=%d pcmLen=%d, want 1234/%d", i, sample, pcmLen, OutputSamplesPer20ms)
		}
	}

	// 3. Transitioning to silence emits exactly silenceTailFrames (5) frames, then suppresses.
	baseEncodes := enc.encodeCount.Load()
	for range silenceTailFrames + 4 {
		if _, err := pw.Write(buildTestPCMBlock48k(0)); err != nil {
			t.Fatalf("write trailing silence: %v", err)
		}
		// Drain quickly so framesCh never drops any tail frame.
		for {
			f, err := provider.ProvideOpusFrame()
			if err != nil {
				t.Fatalf("drain error: %v", err)
			}
			if len(f) == 0 {
				break
			}
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := enc.encodeCount.Load() - baseEncodes; got != silenceTailFrames {
		t.Fatalf("trailing silence encoded %d frames, want %d", got, silenceTailFrames)
	}

	// 4. Resuming non-zero audio emits again immediately.
	if _, err := pw.Write(buildTestPCMBlock48k(-4321)); err != nil {
		t.Fatalf("write resumed audio: %v", err)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	var resumed []byte
	for time.Now().Before(deadline) {
		f, err := provider.ProvideOpusFrame()
		if err != nil {
			t.Fatalf("resumed error: %v", err)
		}
		if len(f) > 0 {
			resumed = f
			break
		}
	}
	if len(resumed) != 4 || int16(binary.LittleEndian.Uint16(resumed[0:2])) != -4321 {
		t.Fatalf("expected resumed frame with sample -4321, got %v", resumed)
	}
	_ = pw.Close()
}
