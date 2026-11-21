//go:build !windows

package spotify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/devgianlu/go-librespot/daemon"

	"musicbot/internal/config"
)

const audioCacheSizeLimitBytes = 128 * 1024 * 1024 // 128 MiB per user

// Service wraps go-librespot's embedded daemon.App using device_auth and pipe output.
type Service struct {
	app        *daemon.App
	bridge     *Bridge
	deviceName string
	log        *slog.Logger
}

// newUserService constructs an embedded Spotify Connect receiver for one user session.
func newUserService(cfg *config.Config, statePath, cacheDir, pipePath string, log *slog.Logger) (*Service, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, fmt.Errorf("create user state directory: %w", err)
	}

	store := NewFileStateStore(statePath)
	bridge := NewBridge(log)

	dCfg := &daemon.Config{
		DeviceName:                   cfg.SpotifyDeviceName,
		DeviceType:                   cfg.SpotifyDeviceType,
		AudioBackend:                 "pipe",
		AudioOutputPipe:              pipePath,
		AudioOutputPipeFormat:        "s16le",
		AudioOutputPipeWaitForReader: false,
		Bitrate:                      cfg.SpotifyBitrate,
		VolumeSteps:                  100,
		InitialVolume:                uint32(cfg.SpotifyInitialVolume),
		ExternalVolume:               false,
		ZeroconfEnabled:              false,
		Credentials: daemon.CredentialsConfig{
			Type: "device_auth",
		},
		Cache: daemon.CacheConfig{
			Enabled:   true,
			Dir:       cacheDir,
			SizeLimit: audioCacheSizeLimitBytes,
		},
		Metadata: daemon.MetadataConfig{
			Enabled:   true,
			MaxTracks: 100,
		},
	}

	app, err := daemon.New(&daemon.Options{
		Logger:     NewSlogAdapter(log),
		Config:     dCfg,
		StateStore: store,
		APIServer:  bridge,
	})
	if err != nil {
		_ = bridge.Close()
		return nil, fmt.Errorf("init go-librespot daemon: %w", err)
	}

	return &Service{
		app:        app,
		bridge:     bridge,
		deviceName: cfg.SpotifyDeviceName,
		log:        log,
	}, nil
}

// Ready is closed once Spotify Connect playback is ready.
func (s *Service) Ready() <-chan struct{} {
	return s.bridge.Ready()
}

// AuthRequired is closed if stored credentials failed and device_auth was prompted.
func (s *Service) AuthRequired() <-chan struct{} {
	return s.bridge.AuthRequired()
}

// Run blocks while serving the Spotify Connect session until ctx is cancelled or a fatal error occurs.
func (s *Service) Run(ctx context.Context) error {
	return s.app.Run(ctx)
}

// Close shuts down the Spotify Connect receiver.
func (s *Service) Close() error {
	return s.app.Close()
}

// DeviceName returns the configured Spotify Connect display name.
func (s *Service) DeviceName() string {
	return s.deviceName
}

// AuthPrompt returns the active Device Authorization prompt if login is waiting.
func (s *Service) AuthPrompt() *AuthPrompt {
	code := s.bridge.AuthCode()
	if code == nil {
		return nil
	}
	return &AuthPrompt{
		URL:       code.Url,
		Code:      code.Code,
		ExpiresAt: code.ExpiresAt,
	}
}

// Status queries the current Spotify session and track status.
func (s *Service) Status(ctx context.Context) (*Status, error) {
	raw, err := s.bridge.Do(ctx, daemon.ApiRequestTypeStatus, nil)
	if err != nil {
		if errors.Is(err, daemon.ErrNoSession) || errors.Is(err, errBridgeClosed) {
			return &Status{
				Connected:  false,
				DeviceName: s.deviceName,
			}, nil
		}
		return nil, err
	}

	st, ok := raw.(*daemon.ApiStatus)
	if !ok || st == nil {
		return &Status{Connected: false, DeviceName: s.deviceName}, nil
	}

	out := &Status{
		Connected:   true,
		Username:    st.Username,
		DeviceName:  st.DeviceName,
		Stopped:     st.Stopped,
		Paused:      st.Paused,
		Buffering:   st.Buffering,
		Volume:      st.Volume,
		VolumeSteps: st.VolumeSteps,
	}
	if st.Track != nil {
		var coverURL string
		if st.Track.AlbumCoverUrl != nil {
			coverURL = *st.Track.AlbumCoverUrl
		}
		out.Track = &TrackInfo{
			Name:          st.Track.Name,
			Artists:       append([]string(nil), st.Track.ArtistNames...),
			Album:         st.Track.AlbumName,
			AlbumCoverURL: coverURL,
			PositionMs:    st.Track.Position,
			DurationMs:    st.Track.Duration,
		}
	}
	return out, nil
}

// Pause pauses Spotify playback if a session is active.
func (s *Service) Pause(ctx context.Context) error {
	_, err := s.bridge.Do(ctx, daemon.ApiRequestTypePause, nil)
	if errors.Is(err, daemon.ErrNoSession) || errors.Is(err, errBridgeClosed) {
		return nil
	}
	return err
}

// Resume resumes Spotify playback if a session is active.
func (s *Service) Resume(ctx context.Context) error {
	_, err := s.bridge.Do(ctx, daemon.ApiRequestTypeResume, nil)
	return err
}

// SetVolume updates the Spotify Connect volume (0-100).
func (s *Service) SetVolume(ctx context.Context, percent int) error {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	_, err := s.bridge.Do(ctx, daemon.ApiRequestTypeSetVolume, daemon.ApiSetVolume{
		Volume:   int32(percent),
		Relative: false,
	})
	return err
}
