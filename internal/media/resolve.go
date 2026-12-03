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
	"strconv"
	"strings"
	"time"
)

// DefaultMaxPlaylistTracks is the default cap when expanding YouTube/SoundCloud playlists.
const DefaultMaxPlaylistTracks = 50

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
	StreamURL    string
	HTTPHeaders  map[string]string
	ResolvedAt   time.Time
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

// IsPlaylistURL reports whether raw is a YouTube playlist URL (/playlist?list=... or list=...
// without a single video id) or a SoundCloud set URL (/sets/<slug>).
func IsPlaylistURL(raw string) bool {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	if cleaned == "" {
		return false
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	lowerPath := strings.ToLower(u.Path)
	trimmedPath := strings.TrimRight(lowerPath, "/")

	switch {
	case isYouTubeHost(host):
		q := u.Query()
		listID := strings.TrimSpace(q.Get("list"))
		if listID == "" {
			return false
		}
		if trimmedPath == "/playlist" {
			return true
		}
		if (trimmedPath == "" || trimmedPath == "/watch") && strings.TrimSpace(q.Get("v")) == "" {
			return true
		}
		return false
	case isSoundCloudHost(host):
		idx := strings.Index(lowerPath, "/sets/")
		if idx < 0 {
			return false
		}
		rest := strings.Trim(lowerPath[idx+len("/sets/"):], "/")
		return rest != ""
	default:
		return false
	}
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

func isYtSearchTarget(s string) bool {
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "ytsearch:") || strings.HasPrefix(lower, "ytsearch1:")
}

func trimAngleBrackets(s string) string {
	if len(s) >= 2 && s[0] == '<' && s[len(s)-1] == '>' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// Resolver queries yt-dlp (and/or pure-Go YouTube HTTP resolution when YOUTUBE_BACKEND=browser|auto)
// for YouTube and SoundCloud track metadata.
type Resolver struct {
	YtDlpBin       string
	CookiesPath    string
	YouTubeBackend string // "ytdlp" (default), "browser", or "auto"
	CookieLookup   CookieLookup
	YouTube        *YouTubeResolver
}

// NewResolver returns a Resolver using yt-dlp on PATH and optional cookies file.
func NewResolver(cookiesPath string) *Resolver {
	return &Resolver{
		YtDlpBin:       "yt-dlp",
		CookiesPath:    cookiesPath,
		YouTubeBackend: YouTubeBackendYtDlp,
		YouTube:        NewYouTubeResolver(nil),
	}
}

// NewResolverWithOptions returns a Resolver configured with a YouTube backend and per-user SQLite cookie store.
func NewResolverWithOptions(cookiesPath, youtubeBackend string, cookieLookup CookieLookup) *Resolver {
	return &Resolver{
		YtDlpBin:       "yt-dlp",
		CookiesPath:    cookiesPath,
		YouTubeBackend: NormalizeYouTubeBackend(youtubeBackend),
		CookieLookup:   cookieLookup,
		YouTube:        NewYouTubeResolver(cookieLookup),
	}
}

func (r *Resolver) ytDlpBin() string {
	if r != nil && strings.TrimSpace(r.YtDlpBin) != "" {
		return r.YtDlpBin
	}
	return "yt-dlp"
}

func (r *Resolver) youtubeBackend() string {
	if r == nil {
		return YouTubeBackendYtDlp
	}
	return NormalizeYouTubeBackend(r.YouTubeBackend)
}

func (r *Resolver) youtubeHTTPResolver() *YouTubeResolver {
	if r != nil && r.YouTube != nil {
		return r.YouTube
	}
	var cl CookieLookup
	if r != nil {
		cl = r.CookieLookup
	}
	return NewYouTubeResolver(cl)
}

func (r *Resolver) ytDlpArgsWithCookies(cookieFile string, extra ...string) []string {
	args := make([]string, 0, len(extra)+4)
	if cookieFile != "" {
		if info, err := os.Stat(cookieFile); err == nil && !info.IsDir() {
			args = append(args, "--cookies", cookieFile)
		}
	}
	args = append(args, extra...)
	return args
}

func (r *Resolver) prepareYtDlpCookies(ctx context.Context, isYouTube bool, cookieUserIDs []string) (cookieFile string, usedUserCookies bool, cleanup func()) {
	if r != nil && isYouTube && r.CookieLookup != nil && len(cookieUserIDs) > 0 {
		if _, cookies, _, err := r.CookieLookup.LoadUserYouTubeCookies(ctx, cookieUserIDs...); err == nil && len(cookies) > 0 {
			if tmpPath, cleanFn, wErr := WriteTempNetscapeCookiesFile(cookies); wErr == nil && tmpPath != "" {
				return tmpPath, true, cleanFn
			}
		}
	}
	if r != nil && r.CookiesPath != "" {
		return r.CookiesPath, false, func() {}
	}
	return "", false, func() {}
}

func (r *Resolver) runYtDlp(ctx context.Context, isYouTube bool, usedUserCookies bool, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, r.ytDlpBin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("yt-dlp is not installed in this environment")
		}
		if errText != "" {
			line := firstLine(errText)
			if isYouTube && isYouTubeBotCheckError(line) {
				if !usedUserCookies {
					return nil, fmt.Errorf("YouTube requires sign-in to verify playback. Run `/ytlink` to link a YouTube account (or retry after linking)")
				}
				return nil, fmt.Errorf("YouTube rejected your linked session cookies. Run `/ytlink` again to refresh your YouTube login")
			}
			return nil, fmt.Errorf("failed resolving track: %s", line)
		}
		return nil, fmt.Errorf("failed resolving track: %w", err)
	}

	return stdout.Bytes(), nil
}

func isYouTubeBotCheckError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "confirm you're not a bot") ||
		strings.Contains(lower, "confirm you\u2019re not a bot") ||
		strings.Contains(lower, "sign in to confirm")
}

// Resolve resolves a YouTube URL, SoundCloud URL, or ytsearch1: query into normalized metadata
// and populates StreamURL / HTTPHeaders when a direct HTTP(S) audio stream is available.
func (r *Resolver) Resolve(ctx context.Context, target string, hintSource Source) (*ResolvedTrack, error) {
	return r.ResolveForUser(ctx, target, hintSource)
}

// ResolveForUser resolves a single track or search query, using per-user SQLite YouTube cookies when available.
func (r *Resolver) ResolveForUser(ctx context.Context, target string, hintSource Source, cookieUserIDs ...string) (*ResolvedTrack, error) {
	isYT := hintSource == SourceYouTube || isYtSearchTarget(target)
	if !isYT {
		if _, ok := ExtractYouTubeVideoID(target); ok {
			isYT = true
		}
	}

	backend := r.youtubeBackend()
	if isYT && backend == YouTubeBackendBrowser {
		return r.resolveYouTubeHTTP(ctx, target, cookieUserIDs...)
	}

	cookieFile, usedUserCookies, cleanup := r.prepareYtDlpCookies(ctx, isYT, cookieUserIDs)
	defer cleanup()

	args := r.ytDlpArgsWithCookies(
		cookieFile,
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--skip-download",
		"-f", "bestaudio/best",
		"--default-search", "ytsearch",
		target,
	)
	raw, err := r.runYtDlp(ctx, isYT, usedUserCookies, args...)
	if err != nil {
		if isYT && backend == YouTubeBackendAuto {
			if fallback, fbErr := r.resolveYouTubeHTTP(ctx, target, cookieUserIDs...); fbErr == nil {
				return fallback, nil
			}
		}
		return nil, err
	}

	return parseYtDlpMetadata(raw, hintSource)
}

func (r *Resolver) resolveYouTubeHTTP(ctx context.Context, target string, cookieUserIDs ...string) (*ResolvedTrack, error) {
	yr := r.youtubeHTTPResolver()
	if isYtSearchTarget(target) {
		return yr.ResolveSearch(ctx, target, cookieUserIDs...)
	}
	if _, ok := ExtractYouTubeVideoID(target); ok {
		return yr.ResolveTrack(ctx, target, cookieUserIDs...)
	}
	return yr.ResolveSearch(ctx, target, cookieUserIDs...)
}

// ResolveInput resolves a raw YouTube/SoundCloud URL or plain-text search query.
// YouTube playlists (/playlist?list=...) and SoundCloud sets (/sets/...) are expanded
// up to maxPlaylist tracks (defaulting to 50 when maxPlaylist <= 0) via --flat-playlist.
// Single track URLs and plain-text searches return a 1-element slice with StreamURL and HTTPHeaders populated.
func (r *Resolver) ResolveInput(ctx context.Context, rawInput string, maxPlaylist int) ([]ResolvedTrack, bool, error) {
	return r.ResolveInputForUser(ctx, rawInput, maxPlaylist)
}

// ResolveInputForUser resolves rawInput while preferring YouTube cookies belonging to cookieUserIDs.
func (r *Resolver) ResolveInputForUser(ctx context.Context, rawInput string, maxPlaylist int, cookieUserIDs ...string) ([]ResolvedTrack, bool, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(rawInput))
	if cleaned == "" {
		return nil, false, fmt.Errorf("provide a Spotify, YouTube, or SoundCloud URL, or a search query")
	}

	var (
		src        Source
		normalized string
	)
	if isYtSearchTarget(cleaned) {
		src = SourceYouTube
		normalized = cleaned
	} else {
		var err error
		src, normalized, _, err = ClassifyInput(cleaned)
		if err != nil {
			return nil, false, err
		}
		if src == SourceSpotify {
			return nil, false, fmt.Errorf("Spotify URLs must be resolved via Spotify, not yt-dlp")
		}
	}

	if IsPlaylistURL(normalized) {
		limit := maxPlaylist
		if limit <= 0 {
			limit = DefaultMaxPlaylistTracks
		}
		tracks, err := r.resolvePlaylistForUser(ctx, normalized, src, limit, cookieUserIDs...)
		if err != nil {
			return nil, true, err
		}
		return tracks, true, nil
	}

	track, err := r.ResolveForUser(ctx, normalized, src, cookieUserIDs...)
	if err != nil {
		return nil, false, err
	}
	return []ResolvedTrack{*track}, false, nil
}

func (r *Resolver) resolvePlaylistForUser(ctx context.Context, target string, hintSource Source, maxPlaylist int, cookieUserIDs ...string) ([]ResolvedTrack, error) {
	if maxPlaylist <= 0 {
		maxPlaylist = DefaultMaxPlaylistTracks
	}
	isYT := hintSource == SourceYouTube
	backend := r.youtubeBackend()
	if isYT && backend == YouTubeBackendBrowser {
		return r.youtubeHTTPResolver().ResolvePlaylist(ctx, target, maxPlaylist, cookieUserIDs...)
	}

	cookieFile, usedUserCookies, cleanup := r.prepareYtDlpCookies(ctx, isYT, cookieUserIDs)
	defer cleanup()

	args := r.ytDlpArgsWithCookies(
		cookieFile,
		"--flat-playlist",
		"--playlist-end", strconv.Itoa(maxPlaylist),
		"--dump-single-json",
		"--no-warnings",
		"--skip-download",
		target,
	)
	raw, err := r.runYtDlp(ctx, isYT, usedUserCookies, args...)
	if err != nil {
		if isYT && backend == YouTubeBackendAuto {
			if fallback, fbErr := r.youtubeHTTPResolver().ResolvePlaylist(ctx, target, maxPlaylist, cookieUserIDs...); fbErr == nil {
				return fallback, nil
			}
		}
		return nil, err
	}
	return parseYtDlpPlaylist(raw, hintSource, maxPlaylist)
}

// ResolveStream resolves a direct HTTP(S) audio stream URL and HTTP headers for trackURL,
// suitable for pre-warming the next queued track before the current track finishes.
func (r *Resolver) ResolveStream(ctx context.Context, trackURL string) (string, map[string]string, error) {
	return r.ResolveStreamForUser(ctx, trackURL)
}

// ResolveStreamForUser resolves a direct audio stream URL using per-user SQLite YouTube cookies when available.
func (r *Resolver) ResolveStreamForUser(ctx context.Context, trackURL string, cookieUserIDs ...string) (string, map[string]string, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(trackURL))
	if cleaned == "" {
		return "", nil, fmt.Errorf("missing track URL")
	}
	_, isYT := ExtractYouTubeVideoID(cleaned)
	if isYT && r.youtubeBackend() == YouTubeBackendBrowser {
		return "", nil, nil
	}

	cookieFile, usedUserCookies, cleanup := r.prepareYtDlpCookies(ctx, isYT, cookieUserIDs)
	defer cleanup()

	args := r.ytDlpArgsWithCookies(
		cookieFile,
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--skip-download",
		"-f", "bestaudio/best",
		cleaned,
	)
	raw, err := r.runYtDlp(ctx, isYT, usedUserCookies, args...)
	if err != nil {
		return "", nil, err
	}
	track, err := parseYtDlpMetadata(raw, "")
	if err != nil {
		return "", nil, err
	}
	if track.StreamURL == "" {
		return "", nil, fmt.Errorf("no direct HTTP audio stream URL available")
	}
	return track.StreamURL, track.HTTPHeaders, nil
}

type ytDlpThumbnail struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type ytDlpFormat struct {
	FormatID    string            `json:"format_id"`
	URL         string            `json:"url"`
	Protocol    string            `json:"protocol"`
	Ext         string            `json:"ext"`
	ACodec      string            `json:"acodec"`
	VCodec      string            `json:"vcodec"`
	ABR         float64           `json:"abr"`
	TBR         float64           `json:"tbr"`
	HTTPHeaders map[string]string `json:"http_headers"`
}

type ytDlpInfo struct {
	Type             string            `json:"_type"`
	ID               string            `json:"id"`
	Title            string            `json:"title"`
	Artist           string            `json:"artist"`
	Creator          string            `json:"creator"`
	Uploader         string            `json:"uploader"`
	Channel          string            `json:"channel"`
	Duration         float64           `json:"duration"`
	WebpageURL       string            `json:"webpage_url"`
	OriginalURL      string            `json:"original_url"`
	URL              string            `json:"url"`
	Protocol         string            `json:"protocol"`
	Ext              string            `json:"ext"`
	ACodec           string            `json:"acodec"`
	VCodec           string            `json:"vcodec"`
	HTTPHeaders      map[string]string `json:"http_headers"`
	Thumbnail        string            `json:"thumbnail"`
	Thumbnails       []ytDlpThumbnail  `json:"thumbnails"`
	ExtractorKey     string            `json:"extractor_key"`
	Extractor        string            `json:"extractor"`
	IEKey            string            `json:"ie_key"`
	Availability     string            `json:"availability"`
	RequestedFormats []ytDlpFormat     `json:"requested_formats"`
	Formats          []ytDlpFormat     `json:"formats"`
	Entries          []*ytDlpInfo      `json:"entries"`
}

func parseYtDlpMetadata(raw []byte, hintSource Source) (*ResolvedTrack, error) {
	var info ytDlpInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("parse yt-dlp metadata: %w", err)
	}

	if len(info.Entries) == 0 && (strings.EqualFold(strings.TrimSpace(info.Type), "playlist") || info.Entries != nil) {
		return nil, fmt.Errorf("no matching track found")
	}

	if len(info.Entries) > 0 {
		var first *ytDlpInfo
		for _, e := range info.Entries {
			if e != nil {
				first = e
				break
			}
		}
		if first == nil {
			return nil, fmt.Errorf("no matching track found")
		}
		info = *first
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

	src := detectResolvedSource(firstNonEmpty(info.ExtractorKey, info.IEKey), info.Extractor, canonicalURL, hintSource)
	var durationMs int64
	if info.Duration > 0 {
		durationMs = int64(info.Duration * 1000)
	}

	streamURL, headers := extractStreamInfo(info, canonicalURL)
	var resolvedAt time.Time
	if streamURL != "" {
		resolvedAt = time.Now()
	}

	return &ResolvedTrack{
		Source:       src,
		URL:          canonicalURL,
		Title:        title,
		Artist:       artist,
		DurationMs:   durationMs,
		ThumbnailURL: pickThumbnail(info.Thumbnail, info.Thumbnails),
		StreamURL:    streamURL,
		HTTPHeaders:  headers,
		ResolvedAt:   resolvedAt,
	}, nil
}

func parseYtDlpPlaylist(raw []byte, hintSource Source, maxPlaylist int) ([]ResolvedTrack, error) {
	var info ytDlpInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("parse yt-dlp playlist: %w", err)
	}

	if maxPlaylist <= 0 {
		maxPlaylist = DefaultMaxPlaylistTracks
	}

	if len(info.Entries) == 0 {
		if strings.EqualFold(strings.TrimSpace(info.Type), "playlist") || info.Entries != nil {
			return nil, fmt.Errorf("playlist contains no playable tracks")
		}
		track, err := parseYtDlpMetadata(raw, hintSource)
		if err != nil {
			return nil, fmt.Errorf("playlist contains no playable tracks")
		}
		return []ResolvedTrack{*track}, nil
	}

	tracks := make([]ResolvedTrack, 0, min(len(info.Entries), maxPlaylist))
	for _, entry := range info.Entries {
		if len(tracks) >= maxPlaylist {
			break
		}
		if entry == nil || isUnavailablePlaylistEntry(entry) {
			continue
		}

		canonicalURL := resolvePlaylistEntryURL(entry, info.ExtractorKey, info.Extractor, hintSource)
		if canonicalURL == "" {
			continue
		}

		title := strings.TrimSpace(entry.Title)
		if title == "" {
			title = canonicalURL
		}
		artist := firstNonEmpty(entry.Artist, entry.Creator, entry.Uploader, entry.Channel)
		src := detectResolvedSource(
			firstNonEmpty(entry.ExtractorKey, entry.IEKey, info.ExtractorKey),
			firstNonEmpty(entry.Extractor, info.Extractor),
			canonicalURL,
			hintSource,
		)
		var durationMs int64
		if entry.Duration > 0 {
			durationMs = int64(entry.Duration * 1000)
		}

		tracks = append(tracks, ResolvedTrack{
			Source:       src,
			URL:          canonicalURL,
			Title:        title,
			Artist:       artist,
			DurationMs:   durationMs,
			ThumbnailURL: pickThumbnail(entry.Thumbnail, entry.Thumbnails),
		})
	}

	if len(tracks) == 0 {
		return nil, fmt.Errorf("playlist contains no playable tracks")
	}
	return tracks, nil
}

func isUnavailablePlaylistEntry(e *ytDlpInfo) bool {
	title := strings.ToLower(strings.TrimSpace(e.Title))
	if (title == "[deleted video]" || title == "[private video]" || title == "[unavailable video]") &&
		e.Duration <= 0 &&
		firstNonEmpty(e.Artist, e.Creator, e.Uploader, e.Channel) == "" {
		return true
	}
	avail := strings.ToLower(strings.TrimSpace(e.Availability))
	if avail == "private" && e.Duration <= 0 {
		return true
	}
	return false
}

func resolvePlaylistEntryURL(entry *ytDlpInfo, parentExtKey, parentExt string, hint Source) string {
	candidate := firstNonEmpty(entry.WebpageURL, entry.OriginalURL, entry.URL)
	if isHTTPURL(candidate) {
		return candidate
	}
	id := firstNonEmpty(entry.ID, entry.URL)
	if id == "" {
		return ""
	}
	src := detectResolvedSource(
		firstNonEmpty(entry.ExtractorKey, entry.IEKey, parentExtKey),
		firstNonEmpty(entry.Extractor, parentExt),
		candidate,
		hint,
	)
	if src == SourceYouTube {
		return "https://www.youtube.com/watch?v=" + id
	}
	return ""
}

func extractStreamInfo(info ytDlpInfo, canonicalURL string) (string, map[string]string) {
	if isDirectHTTPStream(info.URL, info.Protocol, info.Ext, canonicalURL) &&
		strings.ToLower(strings.TrimSpace(info.ACodec)) != "none" {
		return strings.TrimSpace(info.URL), cloneHTTPHeaders(info.HTTPHeaders)
	}
	if u, h := pickBestDirectAudioFormat(info.RequestedFormats, canonicalURL, info.HTTPHeaders); u != "" {
		return u, h
	}
	if u, h := pickBestDirectAudioFormat(info.Formats, canonicalURL, info.HTTPHeaders); u != "" {
		return u, h
	}
	return "", nil
}

func pickBestDirectAudioFormat(formats []ytDlpFormat, canonicalURL string, fallbackHeaders map[string]string) (string, map[string]string) {
	bestIdx := -1
	bestTier := 0
	bestABR := -1.0
	bestTBR := -1.0

	for i, f := range formats {
		if !isDirectHTTPStream(f.URL, f.Protocol, f.Ext, canonicalURL) {
			continue
		}
		ac := strings.ToLower(strings.TrimSpace(f.ACodec))
		if ac == "none" {
			continue
		}
		vc := strings.ToLower(strings.TrimSpace(f.VCodec))
		var tier int
		switch {
		case vc == "none" && ac != "":
			tier = 3
		case vc == "none" || vc == "":
			tier = 2
		default:
			tier = 1
		}

		if tier > bestTier ||
			(tier == bestTier && f.ABR > bestABR) ||
			(tier == bestTier && f.ABR == bestABR && f.TBR > bestTBR) {
			bestIdx = i
			bestTier = tier
			bestABR = f.ABR
			bestTBR = f.TBR
		}
	}

	if bestIdx < 0 {
		return "", nil
	}
	best := formats[bestIdx]
	headers := cloneHTTPHeaders(best.HTTPHeaders)
	if len(headers) == 0 {
		headers = cloneHTTPHeaders(fallbackHeaders)
	}
	return strings.TrimSpace(best.URL), headers
}

func isDirectHTTPStream(rawURL, protocol, ext, canonicalURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || trimmed == strings.TrimSpace(canonicalURL) {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}

	host := strings.ToLower(u.Hostname())
	if isYouTubeHost(host) || isSoundCloudHost(host) {
		return false
	}

	proto := strings.ToLower(strings.TrimSpace(protocol))
	if proto != "" && proto != "http" && proto != "https" {
		return false
	}

	lowerExt := strings.ToLower(strings.TrimSpace(ext))
	if lowerExt == "mhtml" || lowerExt == "m3u8" || lowerExt == "mpd" {
		return false
	}

	lowerPath := strings.ToLower(u.Path)
	if strings.HasSuffix(lowerPath, ".m3u8") ||
		strings.HasSuffix(lowerPath, ".mpd") ||
		strings.HasSuffix(lowerPath, ".mhtml") {
		return false
	}

	return true
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "http" || scheme == "https"
}

func cloneHTTPHeaders(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		cleanKey := strings.TrimSpace(k)
		if cleanKey == "" {
			continue
		}
		out[cleanKey] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func pickThumbnail(primary string, thumbs []ytDlpThumbnail) string {
	if s := strings.TrimSpace(primary); s != "" {
		return s
	}
	var bestURL string
	bestArea := -1
	for _, t := range thumbs {
		u := strings.TrimSpace(t.URL)
		if u == "" {
			continue
		}
		area := t.Width * t.Height
		if area >= bestArea {
			bestArea = area
			bestURL = u
		}
	}
	return bestURL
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
