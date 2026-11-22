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

// PlaybackHandle tracks an active YouTube or SoundCloud audio stream.
type PlaybackHandle struct {
	done     chan struct{}
	stopOnce sync.Once
	volBits  atomic.Uint32
	posMs    atomic.Int64
}

func (h *PlaybackHandle) SetVolume(percent int) {
	if h == nil {
		return
	}
	p := clampVolumePercent(percent)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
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
	_ context.Context,
	_ string,
	_ string,
	_ int,
	_ func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return nil, fmt.Errorf("external PulseAudio playback is only supported in the Linux container")
}
