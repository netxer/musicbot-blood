package audio

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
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
		deadline := time.Now().Add(2500 * time.Millisecond)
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
	deadline := time.Now().Add(2500 * time.Millisecond)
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

type mockFloat32Encoder struct {
	encodeCount atomic.Int64
	lastLen     atomic.Int64
	bitrate     atomic.Int32
	closed      atomic.Bool
}

func (m *mockFloat32Encoder) EncodeFloat32(pcm []float32, data []byte) (int, error) {
	m.encodeCount.Add(1)
	m.lastLen.Store(int64(len(pcm)))
	binary.LittleEndian.PutUint32(data[0:4], math.Float32bits(pcm[0]))
	binary.LittleEndian.PutUint16(data[4:6], uint16(len(pcm)))
	return 6, nil
}

func (m *mockFloat32Encoder) SetBitrate(bitrate int) error {
	m.bitrate.Store(int32(bitrate))
	return nil
}

func (m *mockFloat32Encoder) Bitrate() int {
	v := int(m.bitrate.Load())
	if v <= 0 {
		return DefaultOpusBitrate
	}
	return v
}

func (m *mockFloat32Encoder) Close() error {
	m.closed.Store(true)
	return nil
}

func buildTestFloat32Block48k(val float32) []byte {
	buf := make([]byte, OutputFloat32BytesPer20ms)
	bits := math.Float32bits(val)
	for i := range OutputSamplesPer20ms {
		binary.LittleEndian.PutUint32(buf[i*4:], bits)
	}
	return buf
}

type statefulProvider interface {
	ProvideOpusFrameState() ([]byte, bool, error)
}

func TestPipeline48kFloat32_DecodeEncodeAndClose(t *testing.T) {
	if OutputFloat32BytesPer20ms != 7680 {
		t.Fatalf("OutputFloat32BytesPer20ms = %d, want 7680", OutputFloat32BytesPer20ms)
	}

	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))

	provider := p.NewFrameProvider()
	defer provider.Close()

	// Include an inter-sample peak > 1.0 to verify float32le preserves headroom without clipping.
	wantSamples := []float32{0.25, -0.75, 1.125}
	go func() {
		for _, v := range wantSamples {
			if _, err := pw.Write(buildTestFloat32Block48k(v)); err != nil {
				return
			}
		}
	}()

	for i, want := range wantSamples {
		var frame []byte
		deadline := time.Now().Add(2500 * time.Millisecond)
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
		if len(frame) != 6 {
			t.Fatalf("frame %d len = %d, want 6", i, len(frame))
		}
		gotSample := math.Float32frombits(binary.LittleEndian.Uint32(frame[0:4]))
		gotLen := int(binary.LittleEndian.Uint16(frame[4:6]))
		if gotSample != want || gotLen != OutputSamplesPer20ms {
			t.Fatalf("frame %d got sample=%v len=%d, want %v/%d", i, gotSample, gotLen, want, OutputSamplesPer20ms)
		}
	}

	_ = pw.Close()
	if err := p.Close(); err != nil {
		t.Fatalf("Pipeline.Close: %v", err)
	}
	if !enc.closed.Load() {
		t.Fatal("expected Pipeline.Close to close encoder implementing io.Closer")
	}
}

func TestPipeline48kFloat32_PrebufferHoldsUntilTargetFrames(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp, ok := provider.(statefulProvider)
	if !ok {
		t.Fatal("frameProvider must implement ProvideOpusFrameState")
	}

	waitEncodes := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(400 * time.Millisecond)
		for time.Now().Before(deadline) {
			if enc.encodeCount.Load() >= want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d encodes, got %d", want, enc.encodeCount.Load())
	}

	// Frames 1..prebufferFrames-1 must stay buffered (idle=false reported to sender, zero release).
	for i := range prebufferFrames - 1 {
		val := float32(i+1) * 0.1
		if _, err := pw.Write(buildTestFloat32Block48k(val)); err != nil {
			t.Fatalf("write %d: %v", i+1, err)
		}
		waitEncodes(int64(i + 1))
		if frame, active, err := sp.ProvideOpusFrameState(); err != nil || frame != nil || active {
			t.Fatalf("after %d frames: got frame=%v active=%v err=%v, want nil/false/nil", i+1, frame, active, err)
		}
	}

	// Final prebuffer frame releases the prebuffer immediately in FIFO order.
	start := time.Now()
	lastVal := float32(prebufferFrames) * 0.1
	if _, err := pw.Write(buildTestFloat32Block48k(lastVal)); err != nil {
		t.Fatalf("write %d: %v", prebufferFrames, err)
	}
	waitEncodes(int64(prebufferFrames))

	for i := range prebufferFrames {
		want := float32(i+1) * 0.1
		frame, active, err := sp.ProvideOpusFrameState()
		if err != nil {
			t.Fatalf("frame %d error: %v", i, err)
		}
		if len(frame) != 6 || !active {
			t.Fatalf("frame %d expected immediate release (active=true), got len=%d active=%v", i, len(frame), active)
		}
		got := math.Float32frombits(binary.LittleEndian.Uint32(frame[0:4]))
		if got != want {
			t.Fatalf("frame %d sample = %v, want %v", i, got, want)
		}
	}
	if elapsed := time.Since(start); elapsed >= prebufferMaxWait {
		t.Fatalf("expected immediate release on %dth frame (<%v), took %v", prebufferFrames, prebufferMaxWait, elapsed)
	}
}

func TestPipeline48kFloat32_RebuffersAfterUnderrun(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	waitEncodes := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(400 * time.Millisecond)
		for time.Now().Before(deadline) {
			if enc.encodeCount.Load() >= want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d encodes, got %d", want, enc.encodeCount.Load())
	}

	// Prime prebufferFrames and drain them all cleanly.
	for i := range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(float32(i+1) * 0.05)); err != nil {
			t.Fatalf("prime write %d: %v", i, err)
		}
	}
	waitEncodes(int64(prebufferFrames))
	for i := range prebufferFrames {
		f, active, err := sp.ProvideOpusFrameState()
		if err != nil || !active || len(f) != 6 {
			t.Fatalf("drain prime frame %d: got len=%d active=%v err=%v", i, len(f), active, err)
		}
	}

	// Calling ProvideOpusFrameState on empty active queue triggers non-blocking underrun + rebuffer.
	f, active, err := sp.ProvideOpusFrameState()
	if err != nil || f != nil || !active {
		t.Fatalf("underrun poll: got (%v, %v, %v), want (nil, true, nil)", f, active, err)
	}
	if got := p.Underruns(); got != 1 {
		t.Fatalf("Underruns() = %d, want 1", got)
	}
	if got := p.Rebuffers(); got != 1 {
		t.Fatalf("Rebuffers() = %d, want 1", got)
	}

	// Pushing rebufferFrames-1 frames holds with active=true (no extra underrun increments).
	base := prebufferFrames
	for i := range rebufferFrames - 1 {
		val := float32(100 + i)
		if _, err := pw.Write(buildTestFloat32Block48k(val)); err != nil {
			t.Fatalf("rebuffer write %d: %v", i, err)
		}
		waitEncodes(int64(base + i + 1))
		f, active, err = sp.ProvideOpusFrameState()
		if err != nil || f != nil || !active {
			t.Fatalf("during rebuffer frame %d: got (%v, %v, %v), want (nil, true, nil)", i+1, f, active, err)
		}
	}
	if got := p.Underruns(); got != 1 {
		t.Fatalf("Underruns() changed during rebuffer = %d, want 1", got)
	}

	// The rebufferFrames-th frame releases all buffered frames immediately.
	if _, err := pw.Write(buildTestFloat32Block48k(float32(100 + rebufferFrames - 1))); err != nil {
		t.Fatalf("final rebuffer write: %v", err)
	}
	waitEncodes(int64(base + rebufferFrames))

	for i := range rebufferFrames {
		f, active, err = sp.ProvideOpusFrameState()
		if err != nil || !active || len(f) != 6 {
			t.Fatalf("rebuffered frame %d: got len=%d active=%v err=%v", i, len(f), active, err)
		}
		got := math.Float32frombits(binary.LittleEndian.Uint32(f[0:4]))
		want := float32(100 + i)
		if got != want {
			t.Fatalf("rebuffered frame %d = %v, want %v", i, got, want)
		}
	}
}

func TestPipeline48kFloat32_StatsAndResetInterval(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	// Write prebufferFrames + 1 frames with a measurable gap before the last frame.
	for i := range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(0.25)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	time.Sleep(45 * time.Millisecond)
	if _, err := pw.Write(buildTestFloat32Block48k(0.25)); err != nil {
		t.Fatalf("delayed write: %v", err)
	}

	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load() >= int64(prebufferFrames+1) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	if _, active, err := sp.ProvideOpusFrameState(); err != nil || !active {
		t.Fatalf("pop after prebuffer failed: active=%v err=%v", active, err)
	}

	st := p.Stats()
	if st.FramesEncoded != uint64(prebufferFrames+1) {
		t.Fatalf("FramesEncoded = %d, want %d", st.FramesEncoded, prebufferFrames+1)
	}
	if !st.HasQueueStats || st.MaxQueueLen < prebufferFrames || st.QueueLen != prebufferFrames {
		t.Fatalf("unexpected queue stats: %+v", st)
	}
	if st.MaxReadGapMs < 30 {
		t.Fatalf("MaxReadGapMs = %d, want >= 30ms", st.MaxReadGapMs)
	}

	p.ResetIntervalStats()
	resetSt := p.Stats()
	if resetSt.MaxReadGapMs != 0 || resetSt.HasQueueStats || resetSt.MinQueueLen != 0 || resetSt.MaxQueueLen != 0 {
		t.Fatalf("expected reset interval stats to be zeroed, got %+v", resetSt)
	}
	if resetSt.FramesEncoded != st.FramesEncoded {
		t.Fatalf("cumulative FramesEncoded should be preserved across ResetIntervalStats")
	}
}

func TestPipeline48kFloat32_SilenceGateAndCleanIdleSignal(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	// Exact zero, negative zero, and sub-threshold soxr-hq ringout are suppressed.
	negZero := float32(math.Copysign(0, -1))
	for _, s := range []float32{0, negZero, 1e-7, -5e-7} {
		if _, err := pw.Write(buildTestFloat32Block48k(s)); err != nil {
			t.Fatalf("write initial silence %v: %v", s, err)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := enc.encodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 encodes during initial float32 silence, got %d", got)
	}
	if frame, active, err := sp.ProvideOpusFrameState(); err != nil || frame != nil || active {
		t.Fatalf("expected clean idle (nil, false, nil), got (%v, %v, %v)", frame, active, err)
	}

	// Write 3 quiet-but-audible frames (-60 dBFS = 0.001) to open the gate & release prebuffer.
	for range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(0.001)); err != nil {
			t.Fatalf("write quiet audio: %v", err)
		}
	}
	for i := range prebufferFrames {
		deadline := time.Now().Add(300 * time.Millisecond)
		var frame []byte
		for time.Now().Before(deadline) {
			f, _, err := sp.ProvideOpusFrameState()
			if err != nil {
				t.Fatalf("read frame %d: %v", i, err)
			}
			if len(f) > 0 {
				frame = f
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if len(frame) != 6 {
			t.Fatalf("did not receive quiet audio frame %d", i)
		}
	}

	// Transition to silence: exactly silenceTailFrames (5) encoded, then stream transitions cleanly to idle.
	baseEncodes := enc.encodeCount.Load()
	for range silenceTailFrames + 3 {
		if _, err := pw.Write(buildTestFloat32Block48k(0)); err != nil {
			t.Fatalf("write trailing silence: %v", err)
		}
	}

	// Wait until all tail frames are encoded and idle transition is processed.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load()-baseEncodes >= silenceTailFrames {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if got := enc.encodeCount.Load() - baseEncodes; got != silenceTailFrames {
		t.Fatalf("trailing silence encoded %d frames, want %d", got, silenceTailFrames)
	}

	// Drain the tail frames, then verify ProvideOpusFrameState cleanly signals idle (active=false).
	for i := range silenceTailFrames {
		f, active, err := sp.ProvideOpusFrameState()
		if err != nil || len(f) != 6 || !active {
			t.Fatalf("tail frame %d: got len=%d active=%v err=%v", i, len(f), active, err)
		}
	}
	f, active, err := sp.ProvideOpusFrameState()
	if err != nil || f != nil || active {
		t.Fatalf("after draining silence tail: got len=%d active=%v err=%v, want 0/false/nil", len(f), active, err)
	}
	if trips := p.Stats().SilenceGateTrips; trips != 1 {
		t.Fatalf("SilenceGateTrips = %d, want 1", trips)
	}
}

func TestPipeline48kFloat32_NoFalseMidPlaybackTimeouts(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	const totalFrames = 25
	// Producer emits 20ms blocks with deliberate +/-4ms jitter and worst-case ~15ms phase offset.
	writeDone := make(chan error, 1)
	go func() {
		defer pw.Close()
		time.Sleep(15 * time.Millisecond) // deliberate 15ms phase misalignment relative to consumer
		next := time.Now()
		jitterPattern := []time.Duration{-4 * time.Millisecond, 3 * time.Millisecond, -2 * time.Millisecond, 4 * time.Millisecond, 0}
		for i := range totalFrames {
			val := float32(i+1) * 0.01
			if _, err := pw.Write(buildTestFloat32Block48k(val)); err != nil {
				writeDone <- err
				return
			}
			next = next.Add(frameDuration)
			target := next.Add(jitterPattern[i%len(jitterPattern)])
			if wait := time.Until(target); wait > 0 {
				time.Sleep(wait)
			}
		}
		writeDone <- nil
	}()

	// Consumer ticks monotonically every 20ms from t=0 (like monotonicAudioSender).
	nextTick := time.Now()
	started := false
	received := 0
	midPlaybackNilFrames := 0

	deadline := time.Now().Add(3 * time.Second)
	for received < totalFrames && time.Now().Before(deadline) {
		f, active, err := sp.ProvideOpusFrameState()
		if err != nil {
			t.Fatalf("ProvideOpusFrameState error: %v", err)
		}
		if len(f) > 0 {
			started = true
			got := math.Float32frombits(binary.LittleEndian.Uint32(f[0:4]))
			want := float32(received+1) * 0.01
			if got != want {
				t.Fatalf("frame %d sample = %v, want %v", received, got, want)
			}
			received++
		} else if started {
			midPlaybackNilFrames++
			t.Logf("unexpected nil frame mid-playback at received=%d active=%v", received, active)
		}

		nextTick = nextTick.Add(frameDuration)
		if wait := time.Until(nextTick); wait > 0 {
			time.Sleep(wait)
		}
	}

	if err := <-writeDone; err != nil {
		t.Fatalf("producer write error: %v", err)
	}
	if received != totalFrames {
		t.Fatalf("received %d frames, want %d", received, totalFrames)
	}
	if midPlaybackNilFrames != 0 {
		t.Fatalf("got %d false mid-playback timeouts, want 0", midPlaybackNilFrames)
	}
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns() = %d, want 0", got)
	}
	if got := p.DroppedFrames(); got != 0 {
		t.Fatalf("DroppedFrames() = %d, want 0", got)
	}
}

func TestPipeline48kFloat32_QueueOverflowSoftTrimAndCounter(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	// Push frameQueueCap + 5 frames without consuming to trigger soft trim.
	const burst = frameQueueCap + 5
	for i := range burst {
		if _, err := pw.Write(buildTestFloat32Block48k(float32(i + 1))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load() >= burst {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if enc.encodeCount.Load() < burst {
		t.Fatalf("encoded %d frames, want %d", enc.encodeCount.Load(), burst)
	}

	dropped := p.DroppedFrames()
	wantDropped := uint64(frameQueueCap - (softTrimTarget - 1))
	if dropped != wantDropped {
		t.Fatalf("DroppedFrames() = %d, want %d", dropped, wantDropped)
	}

	// Remaining queued frames must be the newest ones in exact ascending order.
	wantRemaining := burst - int(dropped)
	firstExpected := float32(dropped + 1)
	for i := range wantRemaining {
		f, active, err := sp.ProvideOpusFrameState()
		if err != nil || !active || len(f) != 6 {
			t.Fatalf("remaining frame %d: got len=%d active=%v err=%v", i, len(f), active, err)
		}
		got := math.Float32frombits(binary.LittleEndian.Uint32(f[0:4]))
		want := firstExpected + float32(i)
		if got != want {
			t.Fatalf("remaining frame %d sample = %v, want %v", i, got, want)
		}
	}
}

func TestPipeline48kFloat32_ShortSilentBreakDoesNotGateIdle(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	// Prime prebufferFrames audible frames.
	for range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(0.5)); err != nil {
			t.Fatalf("write audible: %v", err)
		}
	}

	// Simulate a 500ms (25-frame) mid-song silent break (far shorter than 2.0s silenceTailFrames=100).
	const silentBreak = 25
	for range silentBreak {
		if _, err := pw.Write(buildTestFloat32Block48k(0)); err != nil {
			t.Fatalf("write short silence: %v", err)
		}
	}

	// Resume audible audio afterward.
	const resumeFrames = 5
	for i := range resumeFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(float32(i+1) * 0.2)); err != nil {
			t.Fatalf("write resumed audio: %v", err)
		}
	}

	totalExpected := prebufferFrames + silentBreak + resumeFrames
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load() >= int64(totalExpected) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := enc.encodeCount.Load(); got != int64(totalExpected) {
		t.Fatalf("encoded %d frames, want %d (short silent break must not gate)", got, totalExpected)
	}
	if trips := p.Stats().SilenceGateTrips; trips != 0 {
		t.Fatalf("SilenceGateTrips = %d, want 0", trips)
	}

	// Drain all frames without losing stream continuity or active state.
	for i := range totalExpected {
		f, active, err := sp.ProvideOpusFrameState()
		if err != nil || !active || len(f) != 6 {
			t.Fatalf("frame %d: got len=%d active=%v err=%v", i, len(f), active, err)
		}
	}
}

func TestPipeline_SetBitrateAndQualityPresets(t *testing.T) {
	if DefaultOpusBitrate != 510000 {
		t.Fatalf("DefaultOpusBitrate = %d, want 510000", DefaultOpusBitrate)
	}
	if p, ok := ParseQualityPreset("MAX"); !ok || p.Bitrate != 510000 {
		t.Fatalf("ParseQualityPreset(MAX) = (%+v, %v)", p, ok)
	}
	if p, ok := ParseQualityPreset("ultra"); !ok || p.Bitrate != 384000 {
		t.Fatalf("ParseQualityPreset(ultra) = (%+v, %v)", p, ok)
	}
	if _, ok := ParseQualityPreset("lossless_invalid"); ok {
		t.Fatal("expected unknown quality preset to return false")
	}
	if got := QualityLabel(510000); got != "Max (510 kbps)" {
		t.Fatalf("QualityLabel(510000) = %q", got)
	}
	if got := QualityLabel(192000); got != "192 kbps" {
		t.Fatalf("QualityLabel(192000) = %q", got)
	}

	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	if p.Bitrate() != 510000 {
		t.Fatalf("initial Pipeline.Bitrate() = %d, want 510000", p.Bitrate())
	}
	if err := p.SetBitrate(384000); err != nil {
		t.Fatalf("SetBitrate(384000) error: %v", err)
	}
	if p.Bitrate() != 384000 || enc.Bitrate() != 384000 {
		t.Fatalf("after switch: pipeline=%d encoder=%d, want 384000", p.Bitrate(), enc.Bitrate())
	}
	if err := p.SetBitrate(32000); err == nil {
		t.Fatal("expected error for below-min bitrate 32000")
	}
	if err := p.SetBitrate(600000); err == nil {
		t.Fatal("expected error for above-max bitrate 600000")
	}
}

func TestPipeline_ResetBufferReArmsPrebuffer(t *testing.T) {
	pr, pw := io.Pipe()
	enc := &mockFloat32Encoder{}
	p := newPipelineWithIO48kFloat32(pr, enc, slog.New(slog.DiscardHandler))
	defer func() { _ = p.Close() }()
	defer func() { _ = pw.Close() }()

	provider := p.NewFrameProvider()
	defer provider.Close()
	sp := provider.(statefulProvider)

	// Fill prebufferFrames for track 1.
	for i := range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(float32(i+1) * 0.01)); err != nil {
			t.Fatalf("write track 1 frame %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load() >= prebufferFrames {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Clear buffer for new song request and verify old track frames are discarded and prebuffer is re-armed.
	p.ResetBuffer()
	f, active, err := sp.ProvideOpusFrameState()
	if err != nil || active || len(f) != 0 {
		t.Fatalf("after ResetBuffer: got len=%d active=%v err=%v, want empty/prebuffering", len(f), active, err)
	}

	// Push prebufferFrames for track 2 and verify first popped frame belongs to track 2.
	for i := range prebufferFrames {
		if _, err := pw.Write(buildTestFloat32Block48k(0.5 + float32(i)*0.005)); err != nil {
			t.Fatalf("write track 2 frame %d: %v", i, err)
		}
	}
	deadline = time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if enc.encodeCount.Load() >= 2*prebufferFrames {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	f, active, err = sp.ProvideOpusFrameState()
	if err != nil || !active || len(f) != 6 {
		t.Fatalf("track 2 first frame: got len=%d active=%v err=%v", len(f), active, err)
	}
	if got := math.Float32frombits(binary.LittleEndian.Uint32(f[0:4])); got != 0.5 {
		t.Fatalf("track 2 first sample = %v, want 0.5", got)
	}
}
