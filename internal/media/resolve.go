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

const errYouTubeStreamingDisabled = "YouTube audio streaming is disabled; match metadata on Spotify or SoundCloud instead"

// Source identifies where a queued track originates.
type Source string

const (
	SourceSpotify    Source = "spotify"
	SourceYouTube    Source = "youtube"
	SourceSoundCloud Source = "soundcloud"
	SourceSearch     Source = "search"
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
	case SourceSearch:
		return "Search"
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

// ClassifyInput determines whether raw input is a Spotify link/URI, SoundCloud URL,
// YouTube URL, or a plain-text search query.
func ClassifyInput(raw string) (source Source, normalized string, isSearch bool, err error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	if cleaned == "" {
		return "", "", false, fmt.Errorf("provide a Spotify, SoundCloud, or YouTube URL, or a search query")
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
		case isSoundCloudHost(host):
			return SourceSoundCloud, cleaned, false, nil
		case isYouTubeHost(host):
			return SourceYouTube, cleaned, false, nil
		default:
			return "", "", false, fmt.Errorf("unsupported link host %q (supported: Spotify, SoundCloud, YouTube links, or a text search query)", host)
		}
	}

	return SourceSearch, cleaned, true, nil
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

func isSCSearchTarget(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "scsearch:") || strings.HasPrefix(lower, "scsearch1:")
}

// IsYouTubeURL reports whether raw is a YouTube video or playlist URL.
func IsYouTubeURL(raw string) bool {
	return isYouTubeURL(raw)
}

func isYouTubeURL(raw string) bool {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	if cleaned == "" {
		return false
	}
	if _, ok := ExtractYouTubeVideoID(cleaned); ok {
		return true
	}
	if u, err := url.Parse(cleaned); err == nil && u.Host != "" {
		return isYouTubeHost(strings.ToLower(u.Hostname()))
	}
	return false
}

func isYouTubeTarget(hintSource Source, raw string) bool {
	if hintSource == SourceYouTube {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(lower, "ytsearch:") || strings.HasPrefix(lower, "ytsearch1:") {
		return true
	}
	return isYouTubeURL(raw)
}

func trimAngleBrackets(s string) string {
	if len(s) >= 2 && s[0] == '<' && s[len(s)-1] == '>' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// Resolver queries yt-dlp for SoundCloud audio/metadata and YouTubeResolver for HTTP YouTube metadata.
type Resolver struct {
	YtDlpBin    string
	CookiesPath string
	YouTube     *YouTubeResolver
}

// NewResolver returns a Resolver using yt-dlp on PATH, optional cookies file, and an HTTP YouTube metadata resolver.
func NewResolver(cookiesPath string) *Resolver {
	return &Resolver{
		YtDlpBin:    "yt-dlp",
		CookiesPath: cookiesPath,
		YouTube:     NewYouTubeResolver(),
	}
}

func (r *Resolver) ytDlpBin() string {
	if r != nil && strings.TrimSpace(r.YtDlpBin) != "" {
		return r.YtDlpBin
	}
	return "yt-dlp"
}

func (r *Resolver) cookiesPath() string {
	if r == nil {
		return ""
	}
	return r.CookiesPath
}

func (r *Resolver) youtubeHTTPResolver() *YouTubeResolver {
	if r != nil && r.YouTube != nil {
		return r.YouTube
	}
	return NewYouTubeResolver()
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

func (r *Resolver) runYtDlp(ctx context.Context, args ...string) ([]byte, error) {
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
			return nil, fmt.Errorf("failed resolving track: %s", firstLine(errText))
		}
		return nil, fmt.Errorf("failed resolving track: %w", err)
	}

	return stdout.Bytes(), nil
}

// ResolveYouTubeMetadata resolves YouTube video or playlist metadata via HTTP (never invoking yt-dlp).
func (r *Resolver) ResolveYouTubeMetadata(ctx context.Context, rawURL string, maxPlaylist int) ([]ResolvedTrack, bool, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(rawURL))
	if cleaned == "" {
		return nil, false, fmt.Errorf("missing YouTube URL")
	}
	yr := r.youtubeHTTPResolver()
	if IsPlaylistURL(cleaned) {
		tracks, err := yr.ResolvePlaylist(ctx, cleaned, maxPlaylist)
		if err != nil {
			return nil, true, err
		}
		return tracks, true, nil
	}
	track, multi, err := yr.ResolveVideoTracks(ctx, cleaned, maxPlaylist)
	if err != nil {
		return nil, false, err
	}
	return track, multi, nil
}

// ResolveSoundCloudSearch searches SoundCloud for query via yt-dlp (scsearch1:) and returns the top track.
func (r *Resolver) ResolveSoundCloudSearch(ctx context.Context, query string) (*ResolvedTrack, error) {
	q := strings.TrimSpace(query)
	lower := strings.ToLower(q)
	switch {
	case strings.HasPrefix(lower, "scsearch1:"):
		q = strings.TrimSpace(q[len("scsearch1:"):])
	case strings.HasPrefix(lower, "scsearch:"):
		q = strings.TrimSpace(q[len("scsearch:"):])
	}
	if q == "" {
		return nil, fmt.Errorf("empty SoundCloud search query")
	}
	return r.Resolve(ctx, "scsearch1:"+q, SourceSoundCloud)
}

// Resolve resolves a SoundCloud URL or scsearch1: query into normalized metadata
// and populates StreamURL / HTTPHeaders when a direct HTTP(S) audio stream is available.
// YouTube targets are rejected.
func (r *Resolver) Resolve(ctx context.Context, target string, hintSource Source) (*ResolvedTrack, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(target))
	if cleaned == "" {
		return nil, fmt.Errorf("missing track target")
	}
	if isYouTubeTarget(hintSource, cleaned) {
		return nil, errors.New(errYouTubeStreamingDisabled)
	}

	args := r.ytDlpArgsWithCookies(
		r.cookiesPath(),
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--skip-download",
		"-f", "bestaudio/best",
		"--default-search", "scsearch",
		cleaned,
	)
	raw, err := r.runYtDlp(ctx, args...)
	if err != nil {
		return nil, err
	}

	track, err := parseYtDlpMetadata(raw, hintSource)
	if err != nil {
		return nil, err
	}
	if track.Source == SourceYouTube || isYouTubeURL(track.URL) {
		return nil, errors.New(errYouTubeStreamingDisabled)
	}
	return track, nil
}

// ResolveInput resolves a SoundCloud URL, SoundCloud set (/sets/...), or search query (via SoundCloud search).
// Spotify and YouTube URLs are rejected because they must be handled via Spotify/metadata matching.
func (r *Resolver) ResolveInput(ctx context.Context, rawInput string, maxPlaylist int) ([]ResolvedTrack, bool, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(rawInput))
	if cleaned == "" {
		return nil, false, fmt.Errorf("provide a Spotify, SoundCloud, or YouTube URL, or a search query")
	}

	if isSCSearchTarget(cleaned) {
		track, err := r.ResolveSoundCloudSearch(ctx, cleaned)
		if err != nil {
			return nil, false, err
		}
		return []ResolvedTrack{*track}, false, nil
	}

	src, normalized, _, err := ClassifyInput(cleaned)
	if err != nil {
		return nil, false, err
	}

	switch src {
	case SourceSearch:
		track, err := r.ResolveSoundCloudSearch(ctx, normalized)
		if err != nil {
			return nil, false, err
		}
		return []ResolvedTrack{*track}, false, nil
	case SourceSoundCloud:
		if IsPlaylistURL(normalized) {
			limit := maxPlaylist
			if limit <= 0 {
				limit = DefaultMaxPlaylistTracks
			}
			tracks, err := r.resolvePlaylist(ctx, normalized, SourceSoundCloud, limit)
			if err != nil {
				return nil, true, err
			}
			return tracks, true, nil
		}
		track, err := r.Resolve(ctx, normalized, SourceSoundCloud)
		if err != nil {
			return nil, false, err
		}
		return []ResolvedTrack{*track}, false, nil
	case SourceSpotify:
		return nil, false, fmt.Errorf("Spotify URLs must be resolved via Spotify, not yt-dlp")
	case SourceYouTube:
		return nil, false, fmt.Errorf("YouTube links must be resolved via metadata matching on Spotify or SoundCloud")
	default:
		return nil, false, fmt.Errorf("unsupported input source %q", src)
	}
}

func (r *Resolver) resolvePlaylist(ctx context.Context, target string, hintSource Source, maxPlaylist int) ([]ResolvedTrack, error) {
	if maxPlaylist <= 0 {
		maxPlaylist = DefaultMaxPlaylistTracks
	}
	if isYouTubeTarget(hintSource, target) {
		return nil, errors.New(errYouTubeStreamingDisabled)
	}

	args := r.ytDlpArgsWithCookies(
		r.cookiesPath(),
		"--flat-playlist",
		"--playlist-end", strconv.Itoa(maxPlaylist),
		"--dump-single-json",
		"--no-warnings",
		"--skip-download",
		target,
	)
	raw, err := r.runYtDlp(ctx, args...)
	if err != nil {
		return nil, err
	}
	tracks, err := parseYtDlpPlaylist(raw, hintSource, maxPlaylist)
	if err != nil {
		return nil, err
	}
	for _, tr := range tracks {
		if tr.Source == SourceYouTube || isYouTubeURL(tr.URL) {
			return nil, errors.New(errYouTubeStreamingDisabled)
		}
	}
	return tracks, nil
}

// ResolveStream resolves a direct HTTP(S) audio stream URL and HTTP headers for a SoundCloud trackURL,
// suitable for pre-warming the next queued track before the current track finishes.
func (r *Resolver) ResolveStream(ctx context.Context, trackURL string) (string, map[string]string, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(trackURL))
	if cleaned == "" {
		return "", nil, fmt.Errorf("missing track URL")
	}
	if isYouTubeURL(cleaned) {
		return "", nil, errors.New(errYouTubeStreamingDisabled)
	}

	args := r.ytDlpArgsWithCookies(
		r.cookiesPath(),
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--skip-download",
		"-f", "bestaudio/best",
		cleaned,
	)
	raw, err := r.runYtDlp(ctx, args...)
	if err != nil {
		return "", nil, err
	}
	track, err := parseYtDlpMetadata(raw, "")
	if err != nil {
		return "", nil, err
	}
	if track.Source == SourceYouTube || isYouTubeURL(track.URL) {
		return "", nil, errors.New(errYouTubeStreamingDisabled)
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
	return ""
}

// DedupeNonEmptyStrings preserves order while removing blanks and duplicates.
func DedupeNonEmptyStrings(items ...string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
