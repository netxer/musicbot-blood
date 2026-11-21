package spotify

import (
	"context"
	"time"
)

// Controller abstracts the embedded Spotify Connect receiver for the Discord bot layer.
type Controller interface {
	Status(ctx context.Context) (*Status, error)
	AuthPrompt() *AuthPrompt
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	SetVolume(ctx context.Context, percent int) error
	DeviceName() string
}

// AuthPrompt holds pending Spotify Device Authorization pairing details.
type AuthPrompt struct {
	URL       string
	Code      string
	ExpiresAt time.Time
}

// TrackInfo describes the currently loaded Spotify track or episode.
type TrackInfo struct {
	Name          string
	Artists       []string
	Album         string
	AlbumCoverURL string
	PositionMs    int64
	DurationMs    int
}

// Status represents a snapshot of Spotify Connect session and playback state.
type Status struct {
	Connected   bool
	Username    string
	DeviceName  string
	Stopped     bool
	Paused      bool
	Buffering   bool
	Volume      uint32
	VolumeSteps uint32
	Track       *TrackInfo
}
