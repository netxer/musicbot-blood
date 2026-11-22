//go:build !windows

package spotify

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"musicbot/internal/audio"
)

var _ AudioOnlyManager = (*ManagerImpl)(nil)

// StartAudioOnlySession starts an isolated PulseAudio null sink, parec monitor capture, and Opus
// audio pipeline without launching Chrome or requiring Spotify OAuth credentials.
func (m *ManagerImpl) StartAudioOnlySession(ctx context.Context, sessionKey string) (Session, error) {
	return m.startAudioOnlySessionWith(
		ctx,
		sessionKey,
		createNullSink,
		startMonitorCapture,
		audio.NewPipeline48kFloat32,
		unloadModule,
	)
}

func (m *ManagerImpl) startAudioOnlySessionWith(
	ctx context.Context,
	sessionKey string,
	createSink func(context.Context, string) (int, error),
	startCapture func(string) (io.ReadCloser, error),
	newPipeline func(io.ReadCloser, *slog.Logger) (*audio.Pipeline, error),
	unload func(context.Context, int) error,
) (Session, error) {
	sessLog := m.log
	if sessLog == nil {
		sessLog = slog.Default()
	}
	sessLog = sessLog.With("session_key", sessionKey, "mode", "audio_only")

	suffix, err := randomHex(4)
	if err != nil {
		return nil, fmt.Errorf("generate sink suffix: %w", err)
	}
	sinkName := fmt.Sprintf("mb_ao_%s_%s", sanitizeKey(sessionKey), suffix)

	sinkModuleID, err := createSink(ctx, sinkName)
	if err != nil {
		return nil, err
	}

	cleanupSink := true
	defer func() {
		if cleanupSink && unload != nil && sinkModuleID > 0 {
			unloadCtx, cancel := context.WithTimeout(context.Background(), sessionStopTimeout)
			_ = unload(unloadCtx, sinkModuleID)
			cancel()
		}
	}()

	capture, err := startCapture(sinkName)
	if err != nil {
		return nil, err
	}

	pipeline, err := newPipeline(capture, sessLog)
	if err != nil {
		_ = capture.Close()
		return nil, err
	}

	initialVol := 80
	if m.cfg != nil {
		initialVol = clampInt(m.cfg.SpotifyInitialVolume, 0, 100)
	}

	cleanupSink = false
	sessLog.Info("started Spotify-free audio-only session", slog.String("pulse_sink", sinkName))
	return newAudioOnlySession(pipeline, sinkName, sinkModuleID, initialVol, sessLog, unload), nil
}
