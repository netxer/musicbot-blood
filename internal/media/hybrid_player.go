package media

import (
	"context"
	"log/slog"
	"strings"
)

// Backend names for YouTube resolution and playback.
const (
	YouTubeBackendYtDlp   = "ytdlp"
	YouTubeBackendBrowser = "browser"
	YouTubeBackendAuto    = "auto"
)

// NormalizeYouTubeBackend normalizes a backend string into ytdlp, browser, or auto (defaulting to ytdlp).
func NormalizeYouTubeBackend(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "browser", "chrome":
		return YouTubeBackendBrowser
	case "auto":
		return YouTubeBackendAuto
	default:
		return YouTubeBackendYtDlp
	}
}

// HybridPlayer routes YouTube and SoundCloud playback between PulsePlayer (yt-dlp + ffmpeg)
// and YouTubeBrowserPlayer (headless Chrome via CDP -> PulseAudio) based on Backend.
type HybridPlayer struct {
	Backend string // "ytdlp" (default), "browser", or "auto"
	Pulse   *PulsePlayer
	Browser *YouTubeBrowserPlayer
	Log     *slog.Logger
}

// NewHybridPlayer constructs a HybridPlayer configured for the requested YouTube backend.
func NewHybridPlayer(backend string, pulse *PulsePlayer, browser *YouTubeBrowserPlayer, log *slog.Logger) *HybridPlayer {
	if log == nil {
		log = slog.Default()
	}
	return &HybridPlayer{
		Backend: NormalizeYouTubeBackend(backend),
		Pulse:   pulse,
		Browser: browser,
		Log:     log.With("component", "hybrid-player"),
	}
}

// Start begins streaming trackURL into sinkName.
func (h *HybridPlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return h.StartWithOptions(parentCtx, StartOptions{
		SinkName:          sinkName,
		TrackURL:          trackURL,
		InitialVolume:     initialVolume,
		NormalizeLoudness: true,
	}, onFinish)
}

// StartWithOptions routes YouTube playback according to Backend while always routing SoundCloud to PulsePlayer.
func (h *HybridPlayer) StartWithOptions(
	parentCtx context.Context,
	opts StartOptions,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	isYT := isYouTubeStartOptions(opts)
	backend := NormalizeYouTubeBackend(h.Backend)

	if isYT && backend == YouTubeBackendBrowser && h.Browser != nil {
		return h.Browser.StartWithOptions(parentCtx, opts, onFinish)
	}

	// Auto mode: when yt-dlp resolved a direct StreamURL, stream via lightweight PulsePlayer (loudnorm, zero ads).
	// When StreamURL is empty (e.g., yt-dlp fell back to HTTP resolution due to bot check), stream via headless Chrome.
	if isYT && backend == YouTubeBackendAuto && h.Browser != nil {
		if opts.StreamURL == "" {
			h.Log.Info("routing YouTube track to headless Chrome fallback (no direct yt-dlp stream URL)",
				slog.String("track_url", opts.TrackURL),
			)
			return h.Browser.StartWithOptions(parentCtx, opts, onFinish)
		}
	}

	if h.Pulse != nil {
		return h.Pulse.StartWithOptions(parentCtx, opts, onFinish)
	}
	if isYT && h.Browser != nil {
		return h.Browser.StartWithOptions(parentCtx, opts, onFinish)
	}
	return nil, context.Canceled
}

// ClearUserCookies clears cookies on any live YouTube Chrome instance holding discordUserID's session.
func (h *HybridPlayer) ClearUserCookies(discordUserID string) {
	if h != nil && h.Browser != nil {
		h.Browser.ClearUserCookies(discordUserID)
	}
}

// CloseSink tears down any headless YouTube Chrome instance associated with sinkName.
func (h *HybridPlayer) CloseSink(sinkName string) {
	if h != nil && h.Browser != nil {
		h.Browser.CloseSink(sinkName)
	}
}

// Close tears down all active YouTube Chrome instances on shutdown.
func (h *HybridPlayer) Close() error {
	if h != nil && h.Browser != nil {
		return h.Browser.Close()
	}
	return nil
}

func isYouTubeStartOptions(opts StartOptions) bool {
	if opts.Source == SourceYouTube {
		return true
	}
	if opts.Source == SourceSoundCloud || opts.Source == SourceSpotify {
		return false
	}
	if _, ok := ExtractYouTubeVideoID(opts.TrackURL); ok {
		return true
	}
	if src, _, _, err := ClassifyInput(opts.TrackURL); err == nil && src == SourceYouTube {
		return true
	}
	return false
}
