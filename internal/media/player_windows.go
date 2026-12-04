//go:build windows

package media

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
)

// PlaybackHandle tracks an active SoundCloud audio stream.
type PlaybackHandle struct {
	done     chan struct{}
	stopOnce sync.Once
	volBits  atomic.Uint32
	posMs    atomic.Int64

	setVolFn func(int)
	pauseFn  func(context.Context) (int64, error)
	resumeFn func(context.Context) error
	seekFn   func(context.Context, int64) error
}

func NewLivePlaybackHandle(
	_ context.CancelFunc,
	done chan struct{},
	initialVolume int,
	initialPosMs int64,
	setVolFn func(int),
	pauseFn func(context.Context) (int64, error),
	resumeFn func(context.Context) error,
	seekFn func(context.Context, int64) error,
) *PlaybackHandle {
	h := &PlaybackHandle{
		done:     done,
		setVolFn: setVolFn,
		pauseFn:  pauseFn,
		resumeFn: resumeFn,
		seekFn:   seekFn,
	}
	p := clampVolumePercent(initialVolume)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
	if initialPosMs > 0 {
		h.posMs.Store(initialPosMs)
	}
	return h
}

func (h *PlaybackHandle) SupportsLiveControl() bool {
	return h != nil && h.pauseFn != nil && h.resumeFn != nil && h.seekFn != nil
}

func (h *PlaybackHandle) Pause(ctx context.Context) (int64, error) {
	if h == nil || h.pauseFn == nil {
		return 0, fmt.Errorf("live pause is not supported on this playback handle")
	}
	pos, err := h.pauseFn(ctx)
	if err == nil && pos >= 0 {
		h.posMs.Store(pos)
	}
	return pos, err
}

func (h *PlaybackHandle) Resume(ctx context.Context) error {
	if h == nil || h.resumeFn == nil {
		return fmt.Errorf("live resume is not supported on this playback handle")
	}
	return h.resumeFn(ctx)
}

func (h *PlaybackHandle) Seek(ctx context.Context, posMs int64) error {
	if h == nil || h.seekFn == nil {
		return fmt.Errorf("live seek is not supported on this playback handle")
	}
	if posMs < 0 {
		posMs = 0
	}
	if err := h.seekFn(ctx, posMs); err != nil {
		return err
	}
	h.posMs.Store(posMs)
	return nil
}

func (h *PlaybackHandle) SetVolume(percent int) {
	if h == nil {
		return
	}
	p := clampVolumePercent(percent)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
	if h.setVolFn != nil {
		h.setVolFn(p)
	}
}

func (h *PlaybackHandle) PositionMs() int64 {
	if h == nil {
		return 0
	}
	return h.posMs.Load()
}

func (h *PlaybackHandle) Stop() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		if h.done != nil {
			close(h.done)
		}
	})
}

func (h *PlaybackHandle) Done() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.done
}

// PulsePlayer is unsupported on Windows (intended for the Linux Docker container).
type PulsePlayer struct {
	CookiesPath string
	Log         *slog.Logger
}

func NewPulsePlayer(cookiesPath string, log *slog.Logger) *PulsePlayer {
	return &PulsePlayer{CookiesPath: cookiesPath, Log: log}
}

func (p *PulsePlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return p.StartWithOptions(parentCtx, StartOptions{
		SinkName:          sinkName,
		TrackURL:          trackURL,
		InitialVolume:     initialVolume,
		NormalizeLoudness: true,
	}, onFinish)
}

func (p *PulsePlayer) StartWithOptions(
	_ context.Context,
	opts StartOptions,
	_ func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	if isYouTubeTarget(opts.Source, opts.TrackURL) {
		return nil, fmt.Errorf("YouTube audio streaming is disabled; use Spotify or SoundCloud")
	}
	return nil, fmt.Errorf("external PulseAudio playback is only supported in the Linux container")
}
