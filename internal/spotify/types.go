package spotify

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/disgoorg/disgo/voice"
)

var (
	// ErrAlreadyLinked indicates the Discord user already has saved Spotify credentials.
	ErrAlreadyLinked = errors.New("spotify account already linked")
	// ErrNotLinked indicates the Discord user has not linked a Spotify account yet.
	ErrNotLinked = errors.New("spotify account not linked")
	// ErrAuthExpired indicates saved Spotify credentials were rejected or expired.
	ErrAuthExpired = errors.New("spotify credentials expired or revoked")
	// ErrPremiumRequired indicates the Spotify account does not have an active Premium subscription.
	ErrPremiumRequired = errors.New("spotify premium subscription required")
)

// Controller abstracts playback control and status for an active Spotify Connect session.
type Controller interface {
	Status(ctx context.Context) (*Status, error)
	AuthPrompt() *AuthPrompt
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Next(ctx context.Context) error
	Previous(ctx context.Context) error
	Queue(ctx context.Context, rawInput string) (*QueueResult, error)
	ResumePlayback(ctx context.Context, contextURI, trackURI string, positionMs int64) error
	OnStateChange(fn func(*Status))
	SetVolume(ctx context.Context, percent int) error
	DeviceName() string
}

// QueueResult describes a track or episode queued or started on the active Spotify device.
type QueueResult struct {
	URI           string
	Title         string
	Artists       []string
	DurationMs    int64
	ThumbnailURL  string
	StartedDirect bool
}

// Session represents an active on-demand per-user Spotify Connect session + audio pipeline.
type Session interface {
	Controller
	NewFrameProvider() voice.OpusFrameProvider
	Close(ctx context.Context) error
}

// LinkStatus describes whether a Discord user has linked a Spotify account.
type LinkStatus struct {
	Linked   bool
	Username string
	Pending  bool
}

// LinkResult holds an active Device Auth pairing prompt and a completion handle.
type LinkResult struct {
	Prompt *AuthPrompt
	Done   <-chan struct{}
	Result func() (username string, err error)
}

// Manager coordinates per-user Spotify linking (/link, /unlink) and on-demand streaming sessions.
type Manager interface {
	LinkStatus(userID string) (LinkStatus, error)
	StartLink(ctx context.Context, userID string) (*LinkResult, error)
	CompleteLinkFromURL(ctx context.Context, userID, rawURL string) (string, error)
	Unlink(userID string) error
	StartSession(ctx context.Context, userID, sessionKey string) (Session, error)
	Close() error
}

// AudioOnlyManager is an optional Manager extension that starts a Spotify-free audio session
// (PulseAudio null sink + parec + Opus pipeline only) for YouTube/SoundCloud playback without linking Spotify.
type AudioOnlyManager interface {
	StartAudioOnlySession(ctx context.Context, sessionKey string) (Session, error)
}

// WebMetrics holds live bot statistics displayed on the public web landing page.
type WebMetrics struct {
	Servers        int
	ActiveSessions int
	SongsPlayed    int64
	Uptime         time.Duration
	InviteURL      string
}

// WebMetricsManager is an optional Manager extension for wiring live bot metrics
// into the public OAuth web server.
type WebMetricsManager interface {
	SetMetricsFunc(fn func() WebMetrics)
}

// YouTubeLinkHandlerManager is an optional Manager extension for mounting the /ytlink
// interactive login handler on the existing public HTTP server.
type YouTubeLinkHandlerManager interface {
	SetYouTubeLinkHandler(h http.Handler)
}

// AuthPrompt holds pending Spotify Device Authorization pairing details.
type AuthPrompt struct {
	URL       string
	Code      string
	ExpiresAt time.Time
}

// TrackInfo describes the currently loaded Spotify track or episode.
type TrackInfo struct {
	URI           string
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
	ContextURI  string
	LastError   string
	Track       *TrackInfo
}

// PositionTick carries periodic playback position heartbeats from the Web Playback SDK.
type PositionTick struct {
	TrackURI   string
	PositionMs int64
	DurationMs int
	Paused     bool
	Loading    bool
}
