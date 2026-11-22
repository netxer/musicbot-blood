package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// Source identifies where a queued track originates.
type Source string

const (
	SourceSpotify    Source = "spotify"
	SourceYouTube    Source = "youtube"
	SourceSoundCloud Source = "soundcloud"
)

// Label returns a human-readable platform name for display in Discord.
func (s Source) Label() string {
	switch s {
	case SourceSpotify:
		return "Spotify"
	case SourceYouTube:
		return "YouTube"
	case SourceSoundCloud:
		return "SoundCloud"
	default:
		if s == "" {
			return "Unknown"
		}
		return string(s)
	}
}

// ResolvedTrack holds normalized metadata resolved from YouTube or SoundCloud.
type ResolvedTrack struct {
	Source       Source
	URL          string
	Title        string
	Artist       string
	DurationMs   int64
	ThumbnailURL string
}

// ClassifyInput determines whether raw input is a Spotify link/URI, YouTube URL, SoundCloud URL,
// or a plain-text search query (which defaults to YouTube search).
func ClassifyInput(raw string) (source Source, normalized string, isSearch bool, err error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	if cleaned == "" {
		return "", "", false, fmt.Errorf("provide a Spotify, YouTube, or SoundCloud URL, or a search query")
	}

	if strings.HasPrefix(strings.ToLower(cleaned), "spotify:") {
		return SourceSpotify, cleaned, false, nil
	}

	if u, parseErr := url.Parse(cleaned); parseErr == nil && u.Scheme != "" && u.Host != "" {
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return "", "", false, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
		}
		host := strings.ToLower(u.Hostname())
		switch {
		case isSpotifyHost(host):
			return SourceSpotify, cleaned, false, nil
		case isYouTubeHost(host):
			return SourceYouTube, cleaned, false, nil
		case isSoundCloudHost(host):
			return SourceSoundCloud, cleaned, false, nil
		default:
			return "", "", false, fmt.Errorf("unsupported link host %q (supported: Spotify, YouTube, SoundCloud, or a text search query)", host)
		}
	}

	// Plain-text search query defaults to YouTube.
	return SourceYouTube, "ytsearch1:" + cleaned, true, nil
}

func isSpotifyHost(host string) bool {
	return host == "open.spotify.com" || host == "play.spotify.com" || host == "spotify.link" || host == "spoti.fi"
}

func isYouTubeHost(host string) bool {
	return host == "youtube.com" ||
		strings.HasSuffix(host, ".youtube.com") ||
		host == "youtu.be"
}

func isSoundCloudHost(host string) bool {
	return host == "soundcloud.com" ||
		strings.HasSuffix(host, ".soundcloud.com")
}

func trimAngleBrackets(s string) string {
	if len(s) >= 2 && s[0] == '<' && s[len(s)-1] == '>' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// Resolver queries yt-dlp for YouTube and SoundCloud track metadata.
type Resolver struct {
	YtDlpBin    string
	CookiesPath string
}

// NewResolver returns a Resolver using yt-dlp on PATH and optional cookies file.
func NewResolver(cookiesPath string) *Resolver {
	return &Resolver{
		YtDlpBin:    "yt-dlp",
		CookiesPath: cookiesPath,
	}
}

func (r *Resolver) ytDlpArgs(extra ...string) []string {
	args := make([]string, 0, len(extra)+4)
	if r != nil && r.CookiesPath != "" {
		if info, err := os.Stat(r.CookiesPath); err == nil && !info.IsDir() {
			args = append(args, "--cookies", r.CookiesPath)
		}
	}
	args = append(args, extra...)
	return args
}

// Resolve resolves a YouTube URL, SoundCloud URL, or ytsearch1: query into normalized metadata.
func (r *Resolver) Resolve(ctx context.Context, target string, hintSource Source) (*ResolvedTrack, error) {
	bin := "yt-dlp"
	if r != nil && strings.TrimSpace(r.YtDlpBin) != "" {
		bin = r.YtDlpBin
	}

	args := r.ytDlpArgs(
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--skip-download",
		"--default-search", "ytsearch",
		target,
	)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("yt-dlp is not installed in this environment")
		}
		if errText != "" {
			return nil, fmt.Errorf("failed resolving track: %s", firstLine(errText))
		}
		return nil, fmt.Errorf("failed resolving track: %w", err)
	}

	return parseYtDlpMetadata(stdout.Bytes(), hintSource)
}

type ytDlpInfo struct {
	ID           string      `json:"id"`
	Title        string      `json:"title"`
	Artist       string      `json:"artist"`
	Creator      string      `json:"creator"`
	Uploader     string      `json:"uploader"`
	Channel      string      `json:"channel"`
	Duration     float64     `json:"duration"`
	WebpageURL   string      `json:"webpage_url"`
	OriginalURL  string      `json:"original_url"`
	URL          string      `json:"url"`
	Thumbnail    string      `json:"thumbnail"`
	ExtractorKey string      `json:"extractor_key"`
	Extractor    string      `json:"extractor"`
	Entries      []ytDlpInfo `json:"entries"`
}

func parseYtDlpMetadata(raw []byte, hintSource Source) (*ResolvedTrack, error) {
	var info ytDlpInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("parse yt-dlp metadata: %w", err)
	}

	if len(info.Entries) > 0 {
		info = info.Entries[0]
	}

	canonicalURL := firstNonEmpty(info.WebpageURL, info.OriginalURL, info.URL)
	if canonicalURL == "" {
		return nil, fmt.Errorf("no matching track found")
	}

	title := strings.TrimSpace(info.Title)
	if title == "" {
		title = canonicalURL
	}
	artist := firstNonEmpty(info.Artist, info.Creator, info.Uploader, info.Channel)

	src := detectResolvedSource(info.ExtractorKey, info.Extractor, canonicalURL, hintSource)
	var durationMs int64
	if info.Duration > 0 {
		durationMs = int64(info.Duration * 1000)
	}

	return &ResolvedTrack{
		Source:       src,
		URL:          canonicalURL,
		Title:        title,
		Artist:       artist,
		DurationMs:   durationMs,
		ThumbnailURL: strings.TrimSpace(info.Thumbnail),
	}, nil
}

func detectResolvedSource(extractorKey, extractor, canonicalURL string, hint Source) Source {
	ext := strings.ToLower(extractorKey + " " + extractor)
	switch {
	case strings.Contains(ext, "soundcloud"):
		return SourceSoundCloud
	case strings.Contains(ext, "youtube"):
		return SourceYouTube
	}
	if u, err := url.Parse(canonicalURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if isSoundCloudHost(host) {
			return SourceSoundCloud
		}
		if isYouTubeHost(host) {
			return SourceYouTube
		}
	}
	if hint != "" {
		return hint
	}
	return SourceYouTube
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}
