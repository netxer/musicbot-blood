package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
)

const (
	frameDuration         = 20 * time.Millisecond
	providerWaitWindow    = 15 * time.Millisecond
	prebufferFrames       = 50
	rebufferFrames        = 25
	prebufferMaxWait      = 1200 * time.Millisecond
	maxClockGap           = 60 * time.Millisecond
	frameQueueCap         = 200
	softTrimTarget        = 55
	maxOpusPacketBytes    = 4000
	silenceTailFrames     = 100
	floatSilenceThreshold = float32(1e-6) // -120 dBFS: gates digital zero and soxr-hq ringout
	warnLogInterval       = 2 * time.Second
)

// Stats snapshots cumulative and per-interval jitter buffer metrics for playback benchmarking.
type Stats struct {
	FramesEncoded    uint64
	FramesDropped    uint64
	Underruns        uint64
	Rebuffers        uint64
	SilenceGateTrips uint64
	QueueLen         int
	MinQueueLen      int
	MaxQueueLen      int
	HasQueueStats    bool
	MaxReadGapMs     int64
}

type pcmMode uint8

const (
	pcmMode44kInt16 pcmMode = iota
	pcmMode48kInt16
	pcmMode48kFloat32
)

// FrameEncoder encodes 960 stereo frames (1920 int16 samples) of 48 kHz PCM into Opus.
type FrameEncoder interface {
	Encode(pcm []int16, data []byte) (int, error)
}

// Float32FrameEncoder encodes 960 stereo frames (1920 float32 samples) of 48 kHz PCM into Opus.
type Float32FrameEncoder interface {
	EncodeFloat32(pcm []float32, data []byte) (int, error)
}

type opusEncoder interface {
	FrameEncoder
	Float32FrameEncoder
}

type bitrateConfigurable interface {
	SetBitrate(bitrate int) error
	Bitrate() int
}

type frameQueue struct {
	mu                  sync.Mutex
	buf                 [frameQueueCap][]byte
	head                int
	count               int
	prebufferTarget     int
	rebufferTarget      int
	currentPrebufTarget int
	prebuffering        bool
	rebuffering         bool
	prebufferSince      time.Time
	transitionUntil     time.Time
	streamActive        bool
	minQueueLen         int
	maxQueueLen         int
	hasQueueStats       bool
	notify              chan struct{}
}

func newFrameQueue(prebufferTarget int) frameQueue {
	rebufferTarget := 0
	if prebufferTarget > 0 {
		rebufferTarget = rebufferFrames
	}
	return frameQueue{
		prebufferTarget:     prebufferTarget,
		rebufferTarget:      rebufferTarget,
		currentPrebufTarget: prebufferTarget,
		prebuffering:        prebufferTarget > 0,
		notify:              make(chan struct{}, 1),
	}
}

func (q *frameQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *frameQueue) recordQueueLenLocked(length int) {
	if !q.hasQueueStats {
		q.minQueueLen = length
		q.maxQueueLen = length
		q.hasQueueStats = true
		return
	}
	if length < q.minQueueLen {
		q.minQueueLen = length
	}
	if length > q.maxQueueLen {
		q.maxQueueLen = length
	}
}

func (q *frameQueue) queueMetricsAndReset() (curLen, minLen, maxLen int, hasStats bool) {
	q.mu.Lock()
	curLen = q.count
	minLen = q.minQueueLen
	maxLen = q.maxQueueLen
	hasStats = q.hasQueueStats
	q.mu.Unlock()
	return curLen, minLen, maxLen, hasStats
}

func (q *frameQueue) resetQueueStats() {
	q.mu.Lock()
	q.minQueueLen = 0
	q.maxQueueLen = 0
	q.hasQueueStats = false
	q.mu.Unlock()
}

func (q *frameQueue) reset() {
	q.mu.Lock()
	for i := range q.buf {
		q.buf[i] = nil
	}
	q.head = 0
	q.count = 0
	q.streamActive = false
	q.prebuffering = q.prebufferTarget > 0
	q.currentPrebufTarget = q.prebufferTarget
	q.rebuffering = false
	q.prebufferSince = time.Time{}
	q.transitionUntil = time.Time{}
	q.minQueueLen = 0
	q.maxQueueLen = 0
	q.hasQueueStats = false
	q.mu.Unlock()
}

func (q *frameQueue) resetForTransition(now time.Time) {
	q.mu.Lock()
	for i := range q.buf {
		q.buf[i] = nil
	}
	q.head = 0
	q.count = 0
	q.streamActive = false
	q.prebuffering = q.prebufferTarget > 0
	q.currentPrebufTarget = q.prebufferTarget
	q.rebuffering = false
	q.prebufferSince = time.Time{}
	if q.prebuffering {
		q.transitionUntil = now.Add(prebufferMaxWait)
	} else {
		q.transitionUntil = time.Time{}
	}
	q.mu.Unlock()
}

func (q *frameQueue) isPrebuffering(now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.prebuffering || q.rebuffering {
		return false
	}
	if q.streamActive {
		return true
	}
	return !q.transitionUntil.IsZero() && now.Before(q.transitionUntil)
}

func (q *frameQueue) push(frame []byte) (dropped int, queueLen int) {
	q.mu.Lock()
	q.streamActive = true

	if q.count >= frameQueueCap {
		// Soft-trim oldest frames to restore bounded playout latency on sustained consumer stall.
		keep := softTrimTarget - 1
		if keep < 0 {
			keep = 0
		}
		dropCount := q.count - keep
		for range dropCount {
			q.buf[q.head] = nil
			q.head = (q.head + 1) % frameQueueCap
		}
		q.count -= dropCount
		dropped = dropCount
	}

	tail := (q.head + q.count) % frameQueueCap
	q.buf[tail] = frame
	q.count++

	if q.prebuffering {
		if q.prebufferSince.IsZero() {
			q.prebufferSince = time.Now()
		}
		if q.count >= q.currentPrebufTarget {
			q.prebuffering = false
			q.rebuffering = false
			q.currentPrebufTarget = q.prebufferTarget
			q.prebufferSince = time.Time{}
			q.transitionUntil = time.Time{}
		}
	}
	if !q.prebuffering {
		q.recordQueueLenLocked(q.count)
	}

	ready := !q.prebuffering && q.count > 0
	queueLen = q.count
	q.mu.Unlock()

	if ready {
		q.signal()
	}
	return dropped, queueLen
}

func (q *frameQueue) markIdle() {
	q.mu.Lock()
	changed := q.streamActive
	q.streamActive = false
	q.rebuffering = false
	q.transitionUntil = time.Time{}
	q.currentPrebufTarget = q.prebufferTarget
	shouldSignal := changed

	if q.count == 0 {
		q.prebuffering = q.prebufferTarget > 0
		q.prebufferSince = time.Time{}
	} else if q.prebuffering {
		// Flush any remaining short-burst frames immediately on idle/EOF.
		q.prebuffering = false
		q.prebufferSince = time.Time{}
		shouldSignal = true
	}
	q.mu.Unlock()

	if shouldSignal {
		q.signal()
	}
}

func (q *frameQueue) pop(now time.Time) (frame []byte, active bool, prebuffering bool, rebuffering bool, underrunNow bool, prebufRem time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.count == 0 {
		if !q.streamActive {
			q.prebuffering = q.prebufferTarget > 0
			q.currentPrebufTarget = q.prebufferTarget
			q.rebuffering = false
			q.prebufferSince = time.Time{}
			return nil, false, q.prebuffering, false, false, 0
		}
		if !q.prebuffering {
			q.recordQueueLenLocked(0)
			if q.rebufferTarget > 0 {
				q.prebuffering = true
				q.rebuffering = true
				q.currentPrebufTarget = q.rebufferTarget
				q.prebufferSince = now
			}
			return nil, true, q.prebuffering, q.rebuffering, true, 0
		}
		return nil, true, true, q.rebuffering, false, 0
	}

	if q.prebuffering {
		elapsed := now.Sub(q.prebufferSince)
		if elapsed < prebufferMaxWait {
			return nil, q.streamActive, true, q.rebuffering, false, prebufferMaxWait - elapsed
		}
		q.prebuffering = false
		q.rebuffering = false
		q.currentPrebufTarget = q.prebufferTarget
		q.prebufferSince = time.Time{}
		q.transitionUntil = time.Time{}
	}

	frame = q.buf[q.head]
	q.buf[q.head] = nil
	q.head = (q.head + 1) % frameQueueCap
	q.count--
	if q.streamActive {
		q.recordQueueLenLocked(q.count)
	}

	if q.count == 0 && !q.streamActive {
		q.prebuffering = q.prebufferTarget > 0
		q.currentPrebufTarget = q.prebufferTarget
		q.rebuffering = false
		q.prebufferSince = time.Time{}
	}
	return frame, true, false, false, false, 0
}

// Pipeline reads raw stereo PCM (44.1 kHz s16le from a FIFO, or 48 kHz s16le/float32le from PulseAudio),
// encodes Opus packets, and serves the active Discord voice provider.
type Pipeline struct {
	reader       io.ReadCloser
	fifoPath     string
	encoder      FrameEncoder
	floatEncoder Float32FrameEncoder
	log          *slog.Logger
	mode         pcmMode
	silenceGate  bool

	queue            frameQueue
	nextGen          atomic.Uint64
	activeGen        atomic.Uint64
	resetSilenceGate atomic.Bool

	framesEncoded     atomic.Uint64
	droppedFrames     atomic.Uint64
	underruns         atomic.Uint64
	rebuffers         atomic.Uint64
	silenceGateTrips  atomic.Uint64
	maxReadGapMs      atomic.Int64
	bitrate           atomic.Int32
	lastDropLogNs     atomic.Int64
	lastUnderrunLogNs atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
}

// NewPipeline creates a named FIFO at fifoPath, initializes libopus, and starts reading 44.1 kHz audio.
func NewPipeline(fifoPath string, log *slog.Logger) (*Pipeline, error) {
	if log == nil {
		log = slog.Default()
	}
	fifoFile, err := openFIFO(fifoPath)
	if err != nil {
		return nil, err
	}
	enc, err := newOpusEncoder()
	if err != nil {
		_ = fifoFile.Close()
		_ = os.Remove(fifoPath)
		return nil, err
	}

	p := newPipelineWithIO(fifoFile, enc, log)
	p.fifoPath = fifoPath
	return p, nil
}

// NewPipeline48k initializes libopus and reads pre-paced 48 kHz stereo s16le PCM with silence gating.
func NewPipeline48k(r io.ReadCloser, log *slog.Logger) (*Pipeline, error) {
	if log == nil {
		log = slog.Default()
	}
	enc, err := newOpusEncoder()
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return newPipelineWithIO48k(r, enc, log), nil
}

// NewPipeline48kFloat32 initializes libopus and reads pre-paced 48 kHz stereo float32le PCM with silence gating.
func NewPipeline48kFloat32(r io.ReadCloser, log *slog.Logger) (*Pipeline, error) {
	if log == nil {
		log = slog.Default()
	}
	enc, err := newOpusEncoder()
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return newPipelineWithIO48kFloat32(r, enc, log), nil
}

func newPipelineWithIO(r io.ReadCloser, enc FrameEncoder, log *slog.Logger) *Pipeline {
	return newPipelineConfigured(r, enc, nil, log, pcmMode44kInt16, false, 0)
}

func newPipelineWithIO48k(r io.ReadCloser, enc FrameEncoder, log *slog.Logger) *Pipeline {
	return newPipelineConfigured(r, enc, nil, log, pcmMode48kInt16, true, prebufferFrames)
}

func newPipelineWithIO48kFloat32(r io.ReadCloser, enc Float32FrameEncoder, log *slog.Logger) *Pipeline {
	return newPipelineConfigured(r, nil, enc, log, pcmMode48kFloat32, true, prebufferFrames)
}

func newPipelineConfigured(
	r io.ReadCloser,
	enc FrameEncoder,
	floatEnc Float32FrameEncoder,
	log *slog.Logger,
	mode pcmMode,
	silenceGate bool,
	prebufferTarget int,
) *Pipeline {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pipeline{
		reader:       r,
		encoder:      enc,
		floatEncoder: floatEnc,
		log:          log,
		mode:         mode,
		silenceGate:  silenceGate,
		queue:        newFrameQueue(prebufferTarget),
		ctx:          ctx,
		cancel:       cancel,
	}
	initialBitrate := DefaultOpusBitrate
	if bc, ok := floatEnc.(bitrateConfigurable); ok && bc.Bitrate() > 0 {
		initialBitrate = bc.Bitrate()
	} else if bc, ok := enc.(bitrateConfigurable); ok && bc.Bitrate() > 0 {
		initialBitrate = bc.Bitrate()
	}
	p.bitrate.Store(int32(initialBitrate))
	p.wg.Add(1)
	go p.readLoop()
	return p
}

// SetBitrate updates the active Opus encoder bitrate in bps (64000..510000).
func (p *Pipeline) SetBitrate(bitrate int) error {
	if bitrate < MinOpusBitrate || bitrate > MaxOpusBitrate {
		return fmt.Errorf("bitrate %d out of range [%d, %d]", bitrate, MinOpusBitrate, MaxOpusBitrate)
	}
	if bc, ok := p.floatEncoder.(bitrateConfigurable); ok {
		if err := bc.SetBitrate(bitrate); err != nil {
			return err
		}
	} else if bc, ok := p.encoder.(bitrateConfigurable); ok {
		if err := bc.SetBitrate(bitrate); err != nil {
			return err
		}
	}
	p.bitrate.Store(int32(bitrate))
	p.log.Info("updated Opus encoder bitrate", slog.Int("bitrate_bps", bitrate))
	return nil
}

// Bitrate returns the current configured Opus encoder bitrate in bps.
func (p *Pipeline) Bitrate() int {
	v := int(p.bitrate.Load())
	if v <= 0 {
		return DefaultOpusBitrate
	}
	return v
}

// DroppedFrames returns the total number of Opus frames dropped due to queue overflow.
func (p *Pipeline) DroppedFrames() uint64 {
	return p.droppedFrames.Load()
}

// Underruns returns the total number of times active playback had no frame ready within the wait window.
func (p *Pipeline) Underruns() uint64 {
	return p.underruns.Load()
}

// Rebuffers returns the total number of times active playback entered rebuffering after an underrun.
func (p *Pipeline) Rebuffers() uint64 {
	return p.rebuffers.Load()
}

// Stats returns cumulative and per-interval jitter buffer metrics for playback benchmarking.
func (p *Pipeline) Stats() Stats {
	curLen, minLen, maxLen, hasStats := p.queue.queueMetricsAndReset()
	return Stats{
		FramesEncoded:    p.framesEncoded.Load(),
		FramesDropped:    p.droppedFrames.Load(),
		Underruns:        p.underruns.Load(),
		Rebuffers:        p.rebuffers.Load(),
		SilenceGateTrips: p.silenceGateTrips.Load(),
		QueueLen:         curLen,
		MinQueueLen:      minLen,
		MaxQueueLen:      maxLen,
		HasQueueStats:    hasStats,
		MaxReadGapMs:     p.maxReadGapMs.Load(),
	}
}

// ResetIntervalStats resets per-track interval metrics (max read gap and queue min/max depth).
func (p *Pipeline) ResetIntervalStats() {
	p.maxReadGapMs.Store(0)
	p.queue.resetQueueStats()
}

// ResetBuffer clears any queued Opus frames and re-arms the 1-second prebuffer for a new song/seek.
func (p *Pipeline) ResetBuffer() {
	p.resetSilenceGate.Store(true)
	p.queue.resetForTransition(time.Now())
}

// ResetBufferForStop clears any queued Opus frames and immediately transitions to idle.
func (p *Pipeline) ResetBufferForStop() {
	p.resetSilenceGate.Store(true)
	p.queue.reset()
}

// NewFrameProvider returns a fresh OpusFrameProvider attached to this pipeline.
// Any previously issued provider becomes detached from receiving future frames.
func (p *Pipeline) NewFrameProvider() voice.OpusFrameProvider {
	gen := p.nextGen.Add(1)
	p.queue.reset()
	p.activeGen.Store(gen)
	return &frameProvider{
		pipeline: p,
		gen:      gen,
		closed:   make(chan struct{}),
	}
}

// Close stops the audio pipeline, closes its reader and encoder, and removes the FIFO if owned.
func (p *Pipeline) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.cancel()
		closeErr = p.reader.Close()
		p.wg.Wait()

		closedEnc := false
		if closer, ok := p.encoder.(io.Closer); ok {
			closedEnc = true
			if err := closer.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if !closedEnc {
			if closer, ok := p.floatEncoder.(io.Closer); ok {
				if err := closer.Close(); err != nil && closeErr == nil {
					closeErr = err
				}
			}
		}

		if p.fifoPath != "" {
			if err := os.Remove(p.fifoPath); err != nil && !os.IsNotExist(err) && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (p *Pipeline) enqueueFrame(frame []byte) {
	p.framesEncoded.Add(1)
	dropped, queueLen := p.queue.push(frame)
	if dropped > 0 {
		total := p.droppedFrames.Add(uint64(dropped))
		if shouldLogThrottled(&p.lastDropLogNs, warnLogInterval) {
			p.log.Warn(
				"audio pipeline frame queue overflow; trimmed stale frames",
				slog.Int("dropped_now", dropped),
				slog.Uint64("dropped_total", total),
				slog.Int("queue_len", queueLen),
				slog.Int("queue_cap", frameQueueCap),
			)
		}
	}
}

func (p *Pipeline) recordUnderrun(enteredRebuffer bool) {
	total := p.underruns.Add(1)
	var rebufTotal uint64
	if enteredRebuffer {
		rebufTotal = p.rebuffers.Add(1)
	} else {
		rebufTotal = p.rebuffers.Load()
	}
	if shouldLogThrottled(&p.lastUnderrunLogNs, warnLogInterval) {
		p.log.Warn(
			"audio pipeline playback underrun",
			slog.Uint64("underruns_total", total),
			slog.Uint64("rebuffers_total", rebufTotal),
		)
	}
}

func (p *Pipeline) recordActiveReadGap(lastActive *time.Time, now time.Time) {
	if !lastActive.IsZero() {
		gapMs := now.Sub(*lastActive).Milliseconds()
		updateAtomicMaxInt64(&p.maxReadGapMs, gapMs)
	}
	*lastActive = now
}

func updateAtomicMaxInt64(target *atomic.Int64, val int64) {
	for {
		cur := target.Load()
		if val <= cur {
			return
		}
		if target.CompareAndSwap(cur, val) {
			return
		}
	}
}

func shouldLogThrottled(lastNs *atomic.Int64, interval time.Duration) bool {
	now := time.Now().UnixNano()
	prev := lastNs.Load()
	if prev != 0 && now-prev < interval.Nanoseconds() {
		return false
	}
	return lastNs.CompareAndSwap(prev, now)
}

func (p *Pipeline) readLoop() {
	defer p.wg.Done()
	defer p.queue.markIdle()

	switch p.mode {
	case pcmMode48kFloat32:
		p.readLoop48kFloat32()
	case pcmMode48kInt16:
		p.readLoop48k()
	default:
		p.readLoop44k()
	}
}

func (p *Pipeline) readLoop48kFloat32() {
	pcmBytes := make([]byte, OutputFloat32BytesPer20ms)
	outPCM := make([]float32, OutputSamplesPer20ms)
	opusBuf := make([]byte, maxOpusPacketBytes)
	silentFrames := silenceTailFrames
	wasIdle := true
	var lastActiveRead time.Time

	for {
		if _, err := io.ReadFull(p.reader, pcmBytes); err != nil {
			if p.isExpectedReadStop(err) {
				return
			}
			p.log.Error("audio pipeline read error", slog.Any("err", err))
			return
		}
		now := time.Now()
		if p.resetSilenceGate.Swap(false) {
			silentFrames = silenceTailFrames
			wasIdle = true
			lastActiveRead = time.Time{}
		}

		decodePCMFloat32(outPCM, pcmBytes)
		if p.silenceGate {
			if !isSilentPCMFloat32(outPCM) {
				silentFrames = 0
				wasIdle = false
			} else if silentFrames < silenceTailFrames {
				silentFrames++
				wasIdle = false
			} else {
				if !wasIdle {
					p.queue.markIdle()
					p.silenceGateTrips.Add(1)
					wasIdle = true
				}
				lastActiveRead = time.Time{}
				continue
			}
		}

		p.recordActiveReadGap(&lastActiveRead, now)
		if p.activeGen.Load() != 0 {
			p.encodeAndEnqueueFloat32(outPCM, opusBuf)
		}
	}
}

func (p *Pipeline) readLoop48k() {
	pcmBytes := make([]byte, OutputBytesPer20ms)
	outPCM := make([]int16, OutputSamplesPer20ms)
	opusBuf := make([]byte, maxOpusPacketBytes)
	silentFrames := silenceTailFrames
	wasIdle := true
	var lastActiveRead time.Time

	for {
		if _, err := io.ReadFull(p.reader, pcmBytes); err != nil {
			if p.isExpectedReadStop(err) {
				return
			}
			p.log.Error("audio pipeline read error", slog.Any("err", err))
			return
		}
		now := time.Now()
		if p.resetSilenceGate.Swap(false) {
			silentFrames = silenceTailFrames
			wasIdle = true
			lastActiveRead = time.Time{}
		}

		decodePCM16(outPCM, pcmBytes)
		if p.silenceGate {
			if !isSilentPCM(outPCM) {
				silentFrames = 0
				wasIdle = false
			} else if silentFrames < silenceTailFrames {
				silentFrames++
				wasIdle = false
			} else {
				if !wasIdle {
					p.queue.markIdle()
					p.silenceGateTrips.Add(1)
					wasIdle = true
				}
				lastActiveRead = time.Time{}
				continue
			}
		}

		p.recordActiveReadGap(&lastActiveRead, now)
		if p.activeGen.Load() != 0 {
			p.encodeAndEnqueue(outPCM, opusBuf)
		}
	}
}

func (p *Pipeline) readLoop44k() {
	resampler := NewResampler()
	pcmBytes := make([]byte, InputBytesPer20ms)
	inPCM := make([]int16, InputSamplesPer20ms)
	outPCM := make([]int16, OutputSamplesPer20ms)
	opusBuf := make([]byte, maxOpusPacketBytes)

	var nextTick time.Time
	sleepTimer := time.NewTimer(frameDuration)
	sleepTimer.Stop()
	defer sleepTimer.Stop()

	for {
		if _, err := io.ReadFull(p.reader, pcmBytes); err != nil {
			if p.isExpectedReadStop(err) {
				return
			}
			p.log.Error("audio pipeline read error", slog.Any("err", err))
			return
		}

		now := time.Now()
		if nextTick.IsZero() || now.Sub(nextTick) > maxClockGap {
			resampler.Reset()
			nextTick = now
		}

		if p.activeGen.Load() != 0 {
			decodePCM16(inPCM, pcmBytes)
			if err := resampler.Process(inPCM, outPCM); err != nil {
				p.log.Error("audio resample error", slog.Any("err", err))
			} else {
				p.encodeAndEnqueue(outPCM, opusBuf)
			}
		}

		nextTick = nextTick.Add(frameDuration)
		if wait := time.Until(nextTick); wait > 0 {
			sleepTimer.Reset(wait)
			select {
			case <-p.ctx.Done():
				return
			case <-sleepTimer.C:
			}
		}
	}
}

func (p *Pipeline) isExpectedReadStop(err error) bool {
	return p.ctx.Err() != nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe)
}

func (p *Pipeline) encodeAndEnqueue(outPCM []int16, opusBuf []byte) {
	n, err := p.encoder.Encode(outPCM, opusBuf)
	if err != nil {
		p.log.Error("opus encode error", slog.Any("err", err))
		return
	}
	if n > 0 {
		pkt := make([]byte, n)
		copy(pkt, opusBuf[:n])
		p.enqueueFrame(pkt)
	}
}

func (p *Pipeline) encodeAndEnqueueFloat32(outPCM []float32, opusBuf []byte) {
	n, err := p.floatEncoder.EncodeFloat32(outPCM, opusBuf)
	if err != nil {
		p.log.Error("opus encode float32 error", slog.Any("err", err))
		return
	}
	if n > 0 {
		pkt := make([]byte, n)
		copy(pkt, opusBuf[:n])
		p.enqueueFrame(pkt)
	}
}

func decodePCM16(dst []int16, src []byte) {
	for i := range dst {
		dst[i] = int16(binary.LittleEndian.Uint16(src[i*2:]))
	}
}

func decodePCMFloat32(dst []float32, src []byte) {
	for i := range dst {
		dst[i] = math.Float32frombits(binary.LittleEndian.Uint32(src[i*4:]))
	}
}

func isSilentPCM(samples []int16) bool {
	for _, s := range samples {
		if s != 0 {
			return false
		}
	}
	return true
}

func isSilentPCMFloat32(samples []float32) bool {
	for _, s := range samples {
		if s > floatSilenceThreshold || s < -floatSilenceThreshold {
			return false
		}
	}
	return true
}

type frameProvider struct {
	pipeline  *Pipeline
	gen       uint64
	closed    chan struct{}
	closeOnce sync.Once
	timer     *time.Timer
}

// ProvideOpusFrame implements voice.OpusFrameProvider.
func (fp *frameProvider) ProvideOpusFrame() ([]byte, error) {
	frame, _, err := fp.provideFrame(true)
	return frame, err
}

// ProvideOpusFrameState returns the next encoded Opus frame alongside whether playback
// is currently active (true = active stream / transient underrun if frame is nil;
// false = genuinely idle / silence-gated / prebuffering), and any terminal error.
func (fp *frameProvider) ProvideOpusFrameState() ([]byte, bool, error) {
	return fp.provideFrame(false)
}

// IsPrebuffering reports whether the pipeline is actively filling its initial/song-transition prebuffer.
func (fp *frameProvider) IsPrebuffering() bool {
	select {
	case <-fp.closed:
		return false
	default:
	}
	if fp.pipeline.activeGen.Load() != fp.gen {
		return false
	}
	return fp.pipeline.queue.isPrebuffering(time.Now())
}

func (fp *frameProvider) provideFrame(waitWhenIdle bool) ([]byte, bool, error) {
	select {
	case <-fp.closed:
		return nil, false, io.EOF
	default:
	}
	if fp.pipeline.activeGen.Load() != fp.gen {
		return nil, false, io.EOF
	}

	frame, active, prebuffering, rebuffering, underrunNow, prebufRem := fp.pipeline.queue.pop(time.Now())
	if underrunNow {
		fp.pipeline.recordUnderrun(rebuffering)
	}
	if frame != nil {
		return frame, true, nil
	}
	if !waitWhenIdle {
		if active && (underrunNow || rebuffering || !prebuffering) {
			return nil, true, nil
		}
		return nil, false, nil
	}

	timeout := providerWaitWindow
	if prebuffering && prebufRem > 0 && prebufRem < timeout {
		timeout = prebufRem
	}

	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			frame, active, prebuffering, rebuffering, underrunNow, _ = fp.pipeline.queue.pop(time.Now())
			if underrunNow {
				fp.pipeline.recordUnderrun(rebuffering)
			}
			if frame != nil {
				return frame, true, nil
			}
			if active && (underrunNow || rebuffering || !prebuffering) {
				return nil, true, nil
			}
			return nil, false, nil
		}

		fp.resetTimer(rem)
		select {
		case <-fp.closed:
			fp.stopTimer()
			return nil, false, io.EOF
		case <-fp.pipeline.queue.notify:
			fp.stopTimer()
			if fp.pipeline.activeGen.Load() != fp.gen {
				return nil, false, io.EOF
			}
			frame, active, prebuffering, rebuffering, underrunNow, _ = fp.pipeline.queue.pop(time.Now())
			if underrunNow {
				fp.pipeline.recordUnderrun(rebuffering)
			}
			if frame != nil {
				return frame, true, nil
			}
		case <-fp.timer.C:
			if fp.pipeline.activeGen.Load() != fp.gen {
				return nil, false, io.EOF
			}
			frame, active, prebuffering, rebuffering, underrunNow, _ = fp.pipeline.queue.pop(time.Now())
			if underrunNow {
				fp.pipeline.recordUnderrun(rebuffering)
			}
			if frame != nil {
				return frame, true, nil
			}
			if active && (underrunNow || rebuffering || !prebuffering) {
				return nil, true, nil
			}
			return nil, false, nil
		}
	}
}

func (fp *frameProvider) resetTimer(d time.Duration) {
	if fp.timer == nil {
		fp.timer = time.NewTimer(d)
		return
	}
	fp.timer.Stop()
	fp.timer.Reset(d)
}

func (fp *frameProvider) stopTimer() {
	if fp.timer != nil {
		fp.timer.Stop()
	}
}

func (fp *frameProvider) Close() {
	fp.closeOnce.Do(func() {
		close(fp.closed)
		fp.pipeline.activeGen.CompareAndSwap(fp.gen, 0)
	})
}
