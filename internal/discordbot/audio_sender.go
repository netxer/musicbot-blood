package discordbot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
)

const (
	opusFrameInterval      = 20 * time.Millisecond
	silenceFramesToSend    = 5
	speakingCallTimeout    = 5 * time.Second
	maxActiveUnderrunTicks = 150 // 3s of consecutive active underruns (covers 1s+ stutter + 1.2s rebuffer window) before falling back to idle silence
)

// statefulOpusFrameProvider is optionally implemented by OpusFrameProvider
// implementations that distinguish transient mid-playback underruns from genuine idle silence.
type statefulOpusFrameProvider interface {
	voice.OpusFrameProvider
	ProvideOpusFrameState() (frame []byte, active bool, err error)
}

type prebufferingOpusFrameProvider interface {
	statefulOpusFrameProvider
	IsPrebuffering() bool
}

type voiceOutput interface {
	daveReady() bool
	setSpeaking(ctx context.Context, flags voice.SpeakingFlags) error
	writeOpus(frame []byte) (int, error)
}

type disgoVoiceOutput struct {
	conn voice.Conn
}

func (o disgoVoiceOutput) daveReady() bool {
	if dave := o.conn.DAVE(); dave != nil {
		return dave.Ready()
	}
	return true
}

func (o disgoVoiceOutput) setSpeaking(ctx context.Context, flags voice.SpeakingFlags) error {
	return o.conn.SetSpeaking(ctx, flags)
}

func (o disgoVoiceOutput) writeOpus(frame []byte) (int, error) {
	return o.conn.UDP().Write(frame)
}

// newMonotonicAudioSender returns a voice.AudioSender that paces frames on Go's monotonic
// clock (20ms cadence) instead of wall-clock UnixMilli, emits SilenceAudioFrame during
// prebuffering and transient active-playback underruns/rebuffering to keep the RTP
// timestamp clock phase-locked with wall time (preventing NetEq playout speed-up on
// resume), and handles DAVE readiness, speaking state transitions, and 5-frame trailing
// silence when genuinely idle.
func newMonotonicAudioSender(logger *slog.Logger, provider voice.OpusFrameProvider, conn voice.Conn) voice.AudioSender {
	return newMonotonicAudioSenderWithOutput(logger, provider, disgoVoiceOutput{conn: conn}, opusFrameInterval)
}

func newMonotonicAudioSenderWithOutput(
	logger *slog.Logger,
	provider voice.OpusFrameProvider,
	out voiceOutput,
	framePeriod time.Duration,
) *monotonicAudioSender {
	if logger == nil {
		logger = slog.Default()
	}
	if framePeriod <= 0 {
		framePeriod = opusFrameInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &monotonicAudioSender{
		logger:       logger,
		opusProvider: provider,
		out:          out,
		framePeriod:  framePeriod,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		silentFrames: silenceFramesToSend,
	}
}

type senderStats struct {
	FramesSent    uint64
	SentSilence   uint64
	UnderrunSkips uint64
	MinSendGapMs  int64
	MaxSendGapMs  int64
}

type monotonicAudioSender struct {
	logger       *slog.Logger
	opusProvider voice.OpusFrameProvider
	out          voiceOutput
	framePeriod  time.Duration

	ctx       context.Context
	cancel    context.CancelFunc
	openOnce  sync.Once
	closeOnce sync.Once
	done      chan struct{}

	silentFrames         int
	sentSpeakingStop     bool
	sentSpeakingStart    bool
	resyncClock          bool
	consecutiveUnderruns int

	statsMu        sync.Mutex
	lastAudioWrite time.Time
	minSendGapMs   int64
	maxSendGapMs   int64
	hasSendGap     bool

	sentFrames    atomic.Uint64
	sentSilence   atomic.Uint64
	underrunSkips atomic.Uint64
}

func (s *monotonicAudioSender) Open() {
	s.openOnce.Do(func() {
		go s.run()
	})
}

func (s *monotonicAudioSender) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.opusProvider != nil {
			s.opusProvider.Close()
		}
	})
}

func (s *monotonicAudioSender) run() {
	defer close(s.done)
	defer s.logger.Debug("closing audio sender")

	nextTick := time.Now()
	minWait := (s.framePeriod * 75) / 100
	maxPhaseSlip := s.framePeriod

	timer := time.NewTimer(s.framePeriod)
	timer.Stop()
	defer timer.Stop()

	for {
		if s.ctx.Err() != nil {
			return
		}

		s.send()
		if s.ctx.Err() != nil {
			return
		}

		nextTick = nextTick.Add(s.framePeriod)
		now := time.Now()
		wait := nextTick.Sub(now)
		if s.resyncClock || now.Sub(nextTick) > maxPhaseSlip {
			s.resyncClock = false
			// Resync grid cleanly after speaking handshake or a prolonged stall without bursting packets back-to-back.
			nextTick = now.Add(s.framePeriod)
			wait = s.framePeriod
		} else if wait < minWait {
			// Enforce minimum inter-packet spacing so NetEq never sees a catch-up burst.
			wait = minWait
		}
		if wait > 0 {
			timer.Reset(wait)
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
			}
		}
	}
}

func (s *monotonicAudioSender) send() {
	if s.opusProvider == nil || s.out == nil {
		return
	}
	// Only pull frames once the DAVE E2EE session is ready.
	if !s.out.daveReady() {
		return
	}

	var (
		opus   []byte
		active bool
		err    error
	)
	if sp, ok := s.opusProvider.(statefulOpusFrameProvider); ok {
		opus, active, err = sp.ProvideOpusFrameState()
	} else {
		opus, err = s.opusProvider.ProvideOpusFrame()
	}

	if err != nil && !errors.Is(err, io.EOF) {
		s.logger.Error("error while reading opus frame", slog.Any("err", err))
		return
	}

	if len(opus) == 0 {
		prebuffering := false
		if pp, ok := s.opusProvider.(prebufferingOpusFrameProvider); ok {
			prebuffering = pp.IsPrebuffering()
		}
		if prebuffering && !errors.Is(err, io.EOF) {
			s.consecutiveUnderruns = 0
			s.sendPhaseLockSilence()
			return
		}

		if active && !errors.Is(err, io.EOF) {
			s.consecutiveUnderruns++
			if s.consecutiveUnderruns < maxActiveUnderrunTicks {
				s.underrunSkips.Add(1)
				s.sendPhaseLockSilence()
				return
			}
			if s.consecutiveUnderruns == maxActiveUnderrunTicks {
				s.logger.Warn("audio provider stalled during active playback; transitioning to silence",
					slog.Int("consecutive_underruns", s.consecutiveUnderruns),
				)
			}
		} else {
			s.consecutiveUnderruns = 0
		}
		s.clearLastAudioWrite()

		if s.silentFrames > 0 {
			if _, writeErr := s.out.writeOpus(voice.SilenceAudioFrame); writeErr != nil {
				s.handleErr(writeErr)
				return
			}
			s.sentSilence.Add(1)
			s.silentFrames--
			return
		}

		if !s.sentSpeakingStop {
			ctx, cancel := context.WithTimeout(s.ctx, speakingCallTimeout)
			speakErr := s.out.setSpeaking(ctx, voice.SpeakingFlagNone)
			cancel()
			if speakErr != nil {
				s.handleErr(speakErr)
				if s.ctx.Err() != nil {
					return
				}
			}
			s.sentSpeakingStop = true
			s.sentSpeakingStart = false
		}

		if errors.Is(err, io.EOF) {
			s.Close()
		}
		return
	}

	s.consecutiveUnderruns = 0
	if !s.ensureSpeakingStart() {
		return
	}
	s.silentFrames = silenceFramesToSend

	if _, writeErr := s.out.writeOpus(opus); writeErr != nil {
		s.handleErr(writeErr)
		return
	}
	s.sentFrames.Add(1)
	s.recordAudioSendGap(time.Now())
}

func (s *monotonicAudioSender) ensureSpeakingStart() bool {
	if s.sentSpeakingStart {
		return true
	}
	ctx, cancel := context.WithTimeout(s.ctx, speakingCallTimeout)
	speakErr := s.out.setSpeaking(ctx, voice.SpeakingFlagMicrophone)
	cancel()
	if speakErr != nil {
		s.handleErr(speakErr)
		if s.ctx.Err() != nil {
			return false
		}
	}
	s.sentSpeakingStart = true
	s.sentSpeakingStop = false
	s.silentFrames = silenceFramesToSend
	s.resyncClock = true
	return true
}

func (s *monotonicAudioSender) sendPhaseLockSilence() {
	s.clearLastAudioWrite()
	if !s.ensureSpeakingStart() {
		return
	}
	s.silentFrames = silenceFramesToSend
	if _, writeErr := s.out.writeOpus(voice.SilenceAudioFrame); writeErr != nil {
		s.handleErr(writeErr)
		return
	}
	s.sentSilence.Add(1)
}

func (s *monotonicAudioSender) recordAudioSendGap(now time.Time) {
	s.statsMu.Lock()
	if !s.lastAudioWrite.IsZero() {
		gapMs := now.Sub(s.lastAudioWrite).Milliseconds()
		if !s.hasSendGap || gapMs < s.minSendGapMs {
			s.minSendGapMs = gapMs
		}
		if !s.hasSendGap || gapMs > s.maxSendGapMs {
			s.maxSendGapMs = gapMs
		}
		s.hasSendGap = true
	}
	s.lastAudioWrite = now
	s.statsMu.Unlock()
}

func (s *monotonicAudioSender) clearLastAudioWrite() {
	s.statsMu.Lock()
	s.lastAudioWrite = time.Time{}
	s.statsMu.Unlock()
}

func (s *monotonicAudioSender) Stats() senderStats {
	s.statsMu.Lock()
	minGap := s.minSendGapMs
	maxGap := s.maxSendGapMs
	hasGap := s.hasSendGap
	s.statsMu.Unlock()
	if !hasGap {
		minGap = 0
		maxGap = 0
	}
	return senderStats{
		FramesSent:    s.sentFrames.Load(),
		SentSilence:   s.sentSilence.Load(),
		UnderrunSkips: s.underrunSkips.Load(),
		MinSendGapMs:  minGap,
		MaxSendGapMs:  maxGap,
	}
}

func (s *monotonicAudioSender) ResetIntervalStats() {
	s.statsMu.Lock()
	s.lastAudioWrite = time.Time{}
	s.minSendGapMs = 0
	s.maxSendGapMs = 0
	s.hasSendGap = false
	s.statsMu.Unlock()
}

func (s *monotonicAudioSender) handleErr(err error) {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, voice.ErrGatewayNotConnected) || errors.Is(err, context.Canceled) {
		s.Close()
		return
	}
	s.logger.Error("failed to send audio", slog.Any("err", err))
}
