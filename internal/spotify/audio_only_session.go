package spotify

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/voice"

	"musicbot/internal/audio"
)

const (
	audioOnlyDeviceName  = "SoundCloud Mode"
	audioOnlyStopTimeout = 3 * time.Second
)

var _ Session = (*audioOnlySession)(nil)

// audioOnlySession implements a Spotify-free voice session backed solely by a PulseAudio null sink,
// parec capture, and Opus audio pipeline for SoundCloud playback without linking Spotify.
type audioOnlySession struct {
	pipeline     *audio.Pipeline
	sinkName     string
	sinkModuleID int
	deviceName   string
	log          *slog.Logger
	unloadFn     func(context.Context, int) error

	closeOnce sync.Once

	mu     sync.Mutex
	closed bool
	volume int
}

func newAudioOnlySession(
	pipeline *audio.Pipeline,
	sinkName string,
	sinkModuleID int,
	initialVolume int,
	log *slog.Logger,
	unloadFn func(context.Context, int) error,
) *audioOnlySession {
	if log == nil {
		log = slog.Default()
	}
	return &audioOnlySession{
		pipeline:     pipeline,
		sinkName:     sinkName,
		sinkModuleID: sinkModuleID,
		deviceName:   audioOnlyDeviceName,
		log:          log,
		unloadFn:     unloadFn,
		volume:       clampInt(initialVolume, 0, 100),
	}
}

func (s *audioOnlySession) Status(_ context.Context) (*Status, error) {
	s.mu.Lock()
	vol := uint32(s.volume)
	s.mu.Unlock()
	return &Status{
		Connected:   false,
		Stopped:     true,
		DeviceName:  s.deviceName,
		Volume:      vol,
		VolumeSteps: 100,
	}, nil
}

func (s *audioOnlySession) AuthPrompt() *AuthPrompt {
	return nil
}

func (s *audioOnlySession) Pause(_ context.Context) error {
	return ErrNotLinked
}

func (s *audioOnlySession) Resume(_ context.Context) error {
	return ErrNotLinked
}

func (s *audioOnlySession) Next(_ context.Context) error {
	return ErrNotLinked
}

func (s *audioOnlySession) Previous(_ context.Context) error {
	return ErrNotLinked
}

func (s *audioOnlySession) Seek(_ context.Context, _ int64) error {
	return ErrNotLinked
}

func (s *audioOnlySession) Queue(_ context.Context, _ string) (*QueueResult, error) {
	return nil, ErrNotLinked
}

func (s *audioOnlySession) ResumePlayback(_ context.Context, _, _ string, _ int64) error {
	return ErrNotLinked
}

func (s *audioOnlySession) ResolveSpotifyItem(_ context.Context, _ string) (*QueueResult, error) {
	return nil, ErrNotLinked
}

func (s *audioOnlySession) SearchSpotifyTrack(_ context.Context, _, _ string, _ int64) (*QueueResult, error) {
	return nil, ErrNotLinked
}

func (s *audioOnlySession) PlayTrackURI(_ context.Context, _ string) error {
	return ErrNotLinked
}

func (s *audioOnlySession) OnStateChange(_ func(*Status)) {}

func (s *audioOnlySession) SetVolume(_ context.Context, percent int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("audio-only session is closed")
	}
	s.volume = clampInt(percent, 0, 100)
	return nil
}

func (s *audioOnlySession) DeviceName() string {
	return s.deviceName
}

func (s *audioOnlySession) PulseSinkName() string {
	return s.sinkName
}

func (s *audioOnlySession) IsAudioOnly() bool {
	return true
}

func (s *audioOnlySession) SetAudioBitrate(bitrate int) error {
	if s.pipeline == nil {
		return fmt.Errorf("audio pipeline is not initialized")
	}
	return s.pipeline.SetBitrate(bitrate)
}

func (s *audioOnlySession) AudioBitrate() int {
	if s.pipeline == nil {
		return audio.DefaultOpusBitrate
	}
	return s.pipeline.Bitrate()
}

func (s *audioOnlySession) AudioStats() audio.Stats {
	if s.pipeline == nil {
		return audio.Stats{}
	}
	return s.pipeline.Stats()
}

func (s *audioOnlySession) ResetAudioIntervalStats() {
	if s.pipeline != nil {
		s.pipeline.ResetIntervalStats()
	}
}

func (s *audioOnlySession) ResetAudioBuffer() {
	if s.pipeline != nil {
		s.pipeline.ResetBuffer()
	}
}

func (s *audioOnlySession) ResetAudioBufferForStop() {
	if s.pipeline != nil {
		s.pipeline.ResetBufferForStop()
	}
}

func (s *audioOnlySession) PauseSpotifyOnly(_ context.Context) error {
	return nil
}

func (s *audioOnlySession) SetSpotifyAudioMuted(_ context.Context, _ bool) error {
	return nil
}

func (s *audioOnlySession) NewFrameProvider() voice.OpusFrameProvider {
	if s.pipeline == nil {
		return nil
	}
	return s.pipeline.NewFrameProvider()
}

func (s *audioOnlySession) Close(_ context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()

		if s.pipeline != nil {
			if err := s.pipeline.Close(); err != nil {
				closeErr = err
			}
		}

		if s.unloadFn != nil && s.sinkModuleID > 0 {
			unloadCtx, unloadCancel := context.WithTimeout(context.Background(), audioOnlyStopTimeout)
			if err := s.unloadFn(unloadCtx, s.sinkModuleID); err != nil && closeErr == nil {
				closeErr = err
			}
			unloadCancel()
		}
	})
	return closeErr
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
