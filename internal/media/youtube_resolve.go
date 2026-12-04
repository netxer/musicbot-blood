package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	defaultYouTubeBaseURL = "https://www.youtube.com"
	youtubeDesktopUA      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	youtubeConsentCookies = "CONSENT=YES+cb.20210328-17-p0.en+FX+634; SOCS=CAI"
	maxYouTubeHTMLBytes   = 8 * 1024 * 1024 // 8 MiB safety cap
)

// YouTubeResolver resolves YouTube track and playlist metadata directly over HTTP
// (using oEmbed, ytInitialPlayerResponse, and ytInitialData) without invoking yt-dlp.
type YouTubeResolver struct {
	HTTPClient *http.Client
	BaseURL    string
}

// NewYouTubeResolver returns a YouTubeResolver with sensible HTTP defaults.
func NewYouTubeResolver() *YouTubeResolver {
	return &YouTubeResolver{
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
		BaseURL:    defaultYouTubeBaseURL,
	}
}

func (r *YouTubeResolver) httpClient() *http.Client {
	if r != nil && r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (r *YouTubeResolver) baseURL() string {
	if r != nil && strings.TrimSpace(r.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(r.BaseURL), "/")
	}
	return defaultYouTubeBaseURL
}

// ExtractYouTubeVideoID extracts the 11-character (or standard) video ID from YouTube URLs
// including youtube.com/watch?v=, youtu.be/<id>, music.youtube.com/watch?v=, /shorts/, /live/, and /embed/.
func ExtractYouTubeVideoID(rawURL string) (string, bool) {
	cleaned := trimAngleBrackets(strings.TrimSpace(rawURL))
	if cleaned == "" {
		return "", false
	}
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if !isYouTubeHost(host) {
		return "", false
	}

	if host == "youtu.be" {
		id := strings.Trim(u.Path, "/")
		if idx := strings.IndexByte(id, '/'); idx >= 0 {
			id = id[:idx]
		}
		if isValidYouTubeID(id) {
			return id, true
		}
		return "", false
	}

	if v := strings.TrimSpace(u.Query().Get("v")); isValidYouTubeID(v) {
		return v, true
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 {
		switch strings.ToLower(parts[0]) {
		case "shorts", "live", "embed", "v":
			if isValidYouTubeID(parts[1]) {
				return parts[1], true
			}
		}
	}
	return "", false
}

// ExtractYouTubePlaylistID extracts the `list` parameter from a YouTube playlist URL.
func ExtractYouTubePlaylistID(rawURL string) (string, bool) {
	cleaned := trimAngleBrackets(strings.TrimSpace(rawURL))
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" || !isYouTubeHost(strings.ToLower(u.Hostname())) {
		return "", false
	}
	listID := strings.TrimSpace(u.Query().Get("list"))
	if listID == "" {
		return "", false
	}
	return listID, true
}

// CanonicalYouTubeURL returns the canonical watch URL for videoID.
func CanonicalYouTubeURL(videoID string) string {
	return "https://www.youtube.com/watch?v=" + url.QueryEscape(strings.TrimSpace(videoID))
}

func isValidYouTubeID(id string) bool {
	if len(id) < 6 || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (r *YouTubeResolver) fetchPage(ctx context.Context, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", youtubeDesktopUA)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept", "application/json,text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Cookie", youtubeConsentCookies)

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxYouTubeHTMLBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// ResolveTrack resolves metadata for a single YouTube video URL without yt-dlp.
// It queries YouTube oEmbed first (fast JSON, avoids bot-detection on VPS IPs) and
// falls back to watch HTML parsing when oEmbed fails.
func (r *YouTubeResolver) ResolveTrack(ctx context.Context, rawURL string) (*ResolvedTrack, error) {
	videoID, ok := ExtractYouTubeVideoID(rawURL)
	if !ok {
		return nil, fmt.Errorf("invalid YouTube video URL %q", rawURL)
	}
	canonical := CanonicalYouTubeURL(videoID)

	oembedURL := r.baseURL() + "/oembed?url=" + url.QueryEscape(canonical) + "&format=json"
	if body, status, err := r.fetchPage(ctx, oembedURL); err == nil && status == http.StatusOK {
		if parsed, parseErr := parseYouTubeOEmbed(body, canonical); parseErr == nil {
			return parsed, nil
		}
	}

	watchURL := r.baseURL() + "/watch?v=" + url.QueryEscape(videoID)
	if body, status, err := r.fetchPage(ctx, watchURL); err == nil && status >= 200 && status < 400 {
		if parsed, parseErr := parseYouTubeWatchHTML(body, videoID, canonical); parseErr == nil {
			return parsed, nil
		}
	}

	return nil, fmt.Errorf("failed resolving YouTube track metadata for %s", canonical)
}

// ResolveVideoTracks resolves a single YouTube video URL, automatically expanding
// multi-song uploads (full albums, mixes, compilations with chapters or timestamped
// description tracklists) into individual track metadata entries.
func (r *YouTubeResolver) ResolveVideoTracks(ctx context.Context, rawURL string, maxTracks int) ([]ResolvedTrack, bool, error) {
	videoID, ok := ExtractYouTubeVideoID(rawURL)
	if !ok {
		return nil, false, fmt.Errorf("invalid YouTube video URL %q", rawURL)
	}
	if maxTracks <= 0 {
		maxTracks = DefaultMaxPlaylistTracks
	}
	canonical := CanonicalYouTubeURL(videoID)

	watchURL := r.baseURL() + "/watch?v=" + url.QueryEscape(videoID)
	if body, status, err := r.fetchPage(ctx, watchURL); err == nil && status >= 200 && status < 400 {
		if parentTrack, shortDesc, parseErr := parseYouTubeWatchDetails(body, videoID, canonical); parseErr == nil {
			if tracks := extractMultiTrackEntries(body, shortDesc, parentTrack, maxTracks); len(tracks) >= 2 {
				return tracks, true, nil
			}
			return []ResolvedTrack{*parentTrack}, false, nil
		}
	}

	oembedURL := r.baseURL() + "/oembed?url=" + url.QueryEscape(canonical) + "&format=json"
	if body, status, err := r.fetchPage(ctx, oembedURL); err == nil && status == http.StatusOK {
		if parsed, parseErr := parseYouTubeOEmbed(body, canonical); parseErr == nil {
			return []ResolvedTrack{*parsed}, false, nil
		}
	}

	return nil, false, fmt.Errorf("failed resolving YouTube track metadata for %s", canonical)
}
// ResolvePlaylist expands a YouTube playlist URL up to maxPlaylist tracks without yt-dlp.
func (r *YouTubeResolver) ResolvePlaylist(ctx context.Context, rawURL string, maxPlaylist int) ([]ResolvedTrack, error) {
	listID, ok := ExtractYouTubePlaylistID(rawURL)
	if !ok {
		return nil, fmt.Errorf("invalid YouTube playlist URL %q", rawURL)
	}
	if maxPlaylist <= 0 {
		maxPlaylist = DefaultMaxPlaylistTracks
	}

	playlistURL := r.baseURL() + "/playlist?list=" + url.QueryEscape(listID)
	body, status, err := r.fetchPage(ctx, playlistURL)
	if err != nil {
		return nil, fmt.Errorf("youtube playlist request failed: %w", err)
	}
	if status < 200 || status >= 400 {
		return nil, fmt.Errorf("youtube playlist returned HTTP %d", status)
	}

	return parseYouTubePlaylistHTML(body, maxPlaylist)
}

var (
	ytTitleTagRe       = regexp.MustCompile(`(\([^()]*\)|\[[^\[\]]*\])`)
	ytTitleSeparators  = []string{" - ", " – ", " — "}
	ytPreservedTagWord = map[string]struct{}{
		"remix":        {},
		"acoustic":     {},
		"live":         {},
		"feat":         {},
		"feat.":        {},
		"ft":           {},
		"ft.":          {},
		"featuring":    {},
		"cover":        {},
		"instrumental": {},
		"slowed":       {},
		"reverb":       {},
		"nightcore":    {},
		"unplugged":    {},
		"demo":         {},
		"edit":         {},
		"session":      {},
		"version":      {},
		"mix":          {},
		"dub":          {},
		"extended":     {},
		"radio":        {},
		"vip":          {},
		"sped":         {},
	}
	ytNoisyTagWord = map[string]struct{}{
		"official":   {},
		"music":      {},
		"video":      {},
		"audio":      {},
		"lyric":      {},
		"lyrics":     {},
		"visualizer": {},
		"visualiser": {},
		"hd":         {},
		"hq":         {},
		"4k":         {},
		"1080p":      {},
		"720p":       {},
		"mv":         {},
		"only":       {},
		"remaster":   {},
		"remastered": {},
		"full":       {},
		"clip":       {},
		"track":      {},
	}
	ytStrongNoisyTagWord = map[string]struct{}{
		"official":   {},
		"video":      {},
		"audio":      {},
		"lyric":      {},
		"lyrics":     {},
		"visualizer": {},
		"visualiser": {},
		"hd":         {},
		"hq":         {},
		"4k":         {},
		"1080p":      {},
		"720p":       {},
		"mv":         {},
	}
)

// CleanYouTubeMetadata strips YouTube-specific noise (e.g. " - Topic", "(Official Video)",
// "[4K]", VEVO/Official channel suffixes) and extracts Artist - Song pairs when present,
// returning normalized search queries suitable for Spotify or SoundCloud matching.
func CleanYouTubeMetadata(rawTitle, rawArtist string) (cleanTitle, cleanArtist, primaryQuery, fallbackQuery string) {
	artist, hadTopicSuffix := stripYouTubeTopicSuffix(collapseWhitespace(rawArtist))
	title := stripNoisyYouTubeTitleTags(collapseWhitespace(rawTitle))

	if !hadTopicSuffix {
		if left, right, ok := splitArtistSongTitle(title); ok {
			cleanArtist = left
			cleanTitle = right
			primaryQuery = collapseWhitespace(cleanArtist + " " + cleanTitle)
			fallbackQuery = cleanTitle
			return cleanTitle, cleanArtist, primaryQuery, fallbackQuery
		}
	}

	cleanTitle = title
	if hadTopicSuffix {
		cleanArtist = artist
	} else {
		cleanArtist = stripGenericChannelSuffixes(artist)
	}
	if cleanTitle == "" {
		return "", cleanArtist, cleanArtist, ""
	}
	if cleanArtist == "" || strings.Contains(strings.ToLower(cleanTitle), strings.ToLower(cleanArtist)) {
		primaryQuery = cleanTitle
	} else {
		primaryQuery = collapseWhitespace(cleanTitle + " " + cleanArtist)
	}
	fallbackQuery = cleanTitle
	return cleanTitle, cleanArtist, primaryQuery, fallbackQuery
}

func stripNoisyYouTubeTitleTags(title string) string {
	cur := title
	for i := 0; i < 4; i++ {
		next := ytTitleTagRe.ReplaceAllStringFunc(cur, func(match string) string {
			if len(match) < 2 {
				return match
			}
			inner := match[1 : len(match)-1]
			if isNoisyYouTubeTag(inner) {
				return ""
			}
			return match
		})
		next = collapseWhitespace(next)
		if next == cur {
			break
		}
		cur = next
	}
	return cur
}

func isNoisyYouTubeTag(inner string) bool {
	s := strings.ToLower(collapseWhitespace(inner))
	if s == "" {
		return true
	}
	s = strings.ReplaceAll(s, "m/v", "mv")
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '/' || r == '|' || r == ',' || r == '-' || r == '&' || r == '+'
	})
	if len(tokens) == 0 {
		return true
	}
	hasStrongNoisy := false
	for _, tok := range tokens {
		if _, preserve := ytPreservedTagWord[tok]; preserve {
			return false
		}
		if _, noisy := ytNoisyTagWord[tok]; !noisy {
			return false
		}
		if _, strong := ytStrongNoisyTagWord[tok]; strong {
			hasStrongNoisy = true
		}
	}
	return hasStrongNoisy
}

func splitArtistSongTitle(title string) (artist, song string, ok bool) {
	bestIdx := -1
	bestSepLen := 0
	for _, sep := range ytTitleSeparators {
		if idx := strings.Index(title, sep); idx >= 0 {
			if bestIdx < 0 || idx < bestIdx {
				bestIdx = idx
				bestSepLen = len(sep)
			}
		}
	}
	if bestIdx < 0 {
		return "", "", false
	}
	left := collapseWhitespace(title[:bestIdx])
	right := collapseWhitespace(title[bestIdx+bestSepLen:])
	if left == "" || right == "" {
		return "", "", false
	}
	return left, right, true
}

func stripYouTubeTopicSuffix(artist string) (string, bool) {
	a := collapseWhitespace(artist)
	const suffix = " - topic"
	if len(a) >= len(suffix) && strings.EqualFold(a[len(a)-len(suffix):], suffix) {
		return collapseWhitespace(a[:len(a)-len(suffix)]), true
	}
	return a, false
}

func stripGenericChannelSuffixes(artist string) string {
	a, _ := stripYouTubeTopicSuffix(artist)
	for {
		next := a
		lower := strings.ToLower(next)
		switch {
		case lower == "official" || lower == "vevo":
			next = ""
		case strings.HasSuffix(lower, " - official"):
			next = next[:len(next)-len(" - official")]
		case strings.HasSuffix(lower, " official channel"):
			next = next[:len(next)-len(" official channel")]
		case strings.HasSuffix(lower, " official music"):
			next = next[:len(next)-len(" official music")]
		case strings.HasSuffix(lower, " official"):
			next = next[:len(next)-len(" official")]
		case strings.HasSuffix(lower, " vevo"):
			next = next[:len(next)-len(" vevo")]
		case strings.HasSuffix(lower, "vevo"):
			next = next[:len(next)-len("vevo")]
		}
		next = collapseWhitespace(next)
		if next == a {
			break
		}
		a = next
	}
	return a
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

type ytPlayerResponse struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		VideoID          string `json:"videoId"`
		Title            string `json:"title"`
		Author           string `json:"author"`
		LengthSeconds    string `json:"lengthSeconds"`
		ShortDescription string `json:"shortDescription"`
		Thumbnail        struct {
			Thumbnails []ytDlpThumbnail `json:"thumbnails"`
		} `json:"thumbnail"`
	} `json:"videoDetails"`
}

func parseYouTubeWatchHTML(htmlBody []byte, videoID, canonicalURL string) (*ResolvedTrack, error) {
	track, _, err := parseYouTubeWatchDetails(htmlBody, videoID, canonicalURL)
	return track, err
}

func parseYouTubeWatchDetails(htmlBody []byte, videoID, canonicalURL string) (*ResolvedTrack, string, error) {
	rawJSON, ok := extractAssignedJSON(string(htmlBody), "ytInitialPlayerResponse")
	if !ok {
		return nil, "", fmt.Errorf("ytInitialPlayerResponse not found")
	}
	var resp ytPlayerResponse
	if err := json.Unmarshal([]byte(rawJSON), &resp); err != nil {
		return nil, "", fmt.Errorf("parse ytInitialPlayerResponse: %w", err)
	}

	title := strings.TrimSpace(resp.VideoDetails.Title)
	if title == "" {
		return nil, "", fmt.Errorf("video title missing in ytInitialPlayerResponse")
	}
	var durMs int64
	if secs, err := strconv.ParseInt(strings.TrimSpace(resp.VideoDetails.LengthSeconds), 10, 64); err == nil && secs > 0 {
		durMs = secs * 1000
	}
	if resp.VideoDetails.VideoID != "" {
		canonicalURL = CanonicalYouTubeURL(resp.VideoDetails.VideoID)
	} else if videoID != "" {
		canonicalURL = CanonicalYouTubeURL(videoID)
	}

	return &ResolvedTrack{
		Source:       SourceYouTube,
		URL:          canonicalURL,
		Title:        title,
		Artist:       strings.TrimSpace(resp.VideoDetails.Author),
		DurationMs:   durMs,
		ThumbnailURL: pickThumbnail("", resp.VideoDetails.Thumbnail.Thumbnails),
	}, resp.VideoDetails.ShortDescription, nil
}

type ytOEmbedResponse struct {
	Title        string `json:"title"`
	AuthorName   string `json:"author_name"`
	ThumbnailURL string `json:"thumbnail_url"`
}

func parseYouTubeOEmbed(body []byte, canonicalURL string) (*ResolvedTrack, error) {
	var oe ytOEmbedResponse
	if err := json.Unmarshal(body, &oe); err != nil {
		return nil, err
	}
	title := strings.TrimSpace(oe.Title)
	if title == "" {
		return nil, fmt.Errorf("empty oembed title")
	}
	return &ResolvedTrack{
		Source:       SourceYouTube,
		URL:          canonicalURL,
		Title:        title,
		Artist:       strings.TrimSpace(oe.AuthorName),
		ThumbnailURL: strings.TrimSpace(oe.ThumbnailURL),
	}, nil
}

type ytTextField struct {
	SimpleText string `json:"simpleText"`
	Runs       []struct {
		Text string `json:"text"`
	} `json:"runs"`
}

func (f ytTextField) String() string {
	if s := strings.TrimSpace(f.SimpleText); s != "" {
		return s
	}
	if len(f.Runs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, r := range f.Runs {
		b.WriteString(r.Text)
	}
	return strings.TrimSpace(b.String())
}

type ytVideoRenderer struct {
	VideoID       string      `json:"videoId"`
	Title         ytTextField `json:"title"`
	OwnerText     ytTextField `json:"ownerText"`
	LongByline    ytTextField `json:"longBylineText"`
	ShortByline   ytTextField `json:"shortBylineText"`
	LengthText    ytTextField `json:"lengthText"`
	LengthSeconds string      `json:"lengthSeconds"`
	IsPlayable    *bool       `json:"isPlayable"`
	Thumbnail     struct {
		Thumbnails []ytDlpThumbnail `json:"thumbnails"`
	} `json:"thumbnail"`
}

func parseYouTubePlaylistHTML(htmlBody []byte, maxPlaylist int) ([]ResolvedTrack, error) {
	rawJSON, ok := extractAssignedJSON(string(htmlBody), "ytInitialData")
	if !ok {
		return nil, fmt.Errorf("playlist contains no playable tracks")
	}
	var root any
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil {
		return nil, fmt.Errorf("parse youtube playlist data: %w", err)
	}

	tracks := make([]ResolvedTrack, 0, min(maxPlaylist, 50))
	seen := make(map[string]struct{}, maxPlaylist)

	walkJSONForKey(root, "playlistVideoRenderer", func(val any) bool {
		if len(tracks) >= maxPlaylist {
			return true
		}
		b, err := json.Marshal(val)
		if err != nil {
			return false
		}
		var vr ytVideoRenderer
		if err := json.Unmarshal(b, &vr); err != nil {
			return false
		}
		if !isValidYouTubeID(vr.VideoID) {
			return false
		}
		if vr.IsPlayable != nil && !*vr.IsPlayable {
			return false
		}
		if _, dup := seen[vr.VideoID]; dup {
			return false
		}
		title := vr.Title.String()
		lowerTitle := strings.ToLower(title)
		if title == "" || lowerTitle == "[deleted video]" || lowerTitle == "[private video]" || lowerTitle == "[unavailable video]" {
			return false
		}
		seen[vr.VideoID] = struct{}{}
		tracks = append(tracks, ResolvedTrack{
			Source:       SourceYouTube,
			URL:          CanonicalYouTubeURL(vr.VideoID),
			Title:        title,
			Artist:       firstNonEmpty(vr.ShortByline.String(), vr.OwnerText.String(), vr.LongByline.String()),
			DurationMs:   parseYouTubeLengthMs(vr.LengthSeconds, vr.LengthText.String()),
			ThumbnailURL: pickThumbnail("", vr.Thumbnail.Thumbnails),
		})
		return len(tracks) >= maxPlaylist
	})

	if len(tracks) == 0 {
		return nil, fmt.Errorf("playlist contains no playable tracks")
	}
	return tracks, nil
}

func walkJSONForKey(node any, key string, visit func(any) bool) bool {
	switch typed := node.(type) {
	case map[string]any:
		if v, ok := typed[key]; ok {
			if visit(v) {
				return true
			}
		}
		for _, v := range typed {
			if walkJSONForKey(v, key, visit) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if walkJSONForKey(item, key, visit) {
				return true
			}
		}
	}
	return false
}

func parseYouTubeLengthMs(lengthSeconds, lengthText string) int64 {
	if s := strings.TrimSpace(lengthSeconds); s != "" {
		if secs, err := strconv.ParseInt(s, 10, 64); err == nil && secs > 0 {
			return secs * 1000
		}
	}
	txt := strings.TrimSpace(lengthText)
	if txt == "" {
		return 0
	}
	parts := strings.Split(txt, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	var totalSec int64
	for _, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || v < 0 {
			return 0
		}
		totalSec = totalSec*60 + v
	}
	return totalSec * 1000
}

type ytChapterEntry struct {
	StartMs int64
	Title   string
}

type ytChapterRenderer struct {
	Title                ytTextField `json:"title"`
	TimeRangeStartMillis any         `json:"timeRangeStartMillis"`
}

var (
	ytTrackNumStrongRe  = regexp.MustCompile(`(?i)^\s*(?:(?:track\s*)?#?\d{1,3}\s*[.)\]:]\s+|\[\d{1,3}\]\s+)`)
	ytTrackNumDashRe    = regexp.MustCompile(`^\s*(\d{1,2})\s*[-–—]\s+(.+)$`)
	ytDescStartTSRe     = regexp.MustCompile(`^\s*(?:\d{1,3}\s*[.)\]:]\s*)?[\[\(]?((?:\d+:)?\d{1,2}:\d{2})[\]\)]?(?:\s*[-–—:|]\s*|\s+)(.+?)\s*$`)
	ytDescEndTSRe       = regexp.MustCompile(`^\s*(.+?)\s+[\[\(]?((?:\d+:)?\d{1,2}:\d{2})[\]\)]?\s*$`)
	ytVerseStructureRe  = regexp.MustCompile(`^(?:verse|chorus|pre-chorus|post-chorus|bridge|hook|drop)\s*\d*$`)
	ytBookendLabelSet   = map[string]struct{}{
		"intro":              {},
		"outro":              {},
		"credits":            {},
		"end credits":        {},
		"subscribe":          {},
		"thanks for watching": {},
		"end screen":         {},
	}
	ytStructureLabelSet = map[string]struct{}{
		"intro":               {},
		"outro":               {},
		"verse":               {},
		"chorus":              {},
		"pre-chorus":          {},
		"prechorus":           {},
		"post-chorus":         {},
		"postchorus":          {},
		"bridge":              {},
		"hook":                {},
		"breakdown":           {},
		"solo":                {},
		"guitar solo":         {},
		"drum solo":           {},
		"drop":                {},
		"build up":            {},
		"buildup":             {},
		"credits":             {},
		"end credits":         {},
		"subscribe":           {},
		"sponsor":             {},
		"thanks for watching": {},
		"end screen":          {},
	}
)

func extractMultiTrackEntries(htmlBody []byte, shortDesc string, parent *ResolvedTrack, maxTracks int) []ResolvedTrack {
	if parent == nil {
		return nil
	}
	entries := parseYouTubeChaptersHTML(htmlBody)
	if len(entries) < 2 {
		entries = parseDescriptionTracklist(shortDesc)
	}
	if len(entries) < 2 {
		return nil
	}
	return buildMultiTrackList(entries, parent, maxTracks)
}

func parseYouTubeChaptersHTML(htmlBody []byte) []ytChapterEntry {
	rawJSON, ok := extractAssignedJSON(string(htmlBody), "ytInitialData")
	if !ok {
		return nil
	}
	var root any
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil {
		return nil
	}

	byStart := make(map[int64]string)
	walkJSONForKey(root, "chapterRenderer", func(val any) bool {
		b, err := json.Marshal(val)
		if err != nil {
			return false
		}
		var cr ytChapterRenderer
		if err := json.Unmarshal(b, &cr); err != nil {
			return false
		}
		startMs, ok := parseJSONMillis(cr.TimeRangeStartMillis)
		if !ok || startMs < 0 {
			return false
		}
		title := collapseWhitespace(cr.Title.String())
		if title == "" {
			return false
		}
		if _, exists := byStart[startMs]; !exists {
			byStart[startMs] = title
		}
		return false
	})

	if len(byStart) < 2 {
		return nil
	}
	out := make([]ytChapterEntry, 0, len(byStart))
	for startMs, title := range byStart {
		out = append(out, ytChapterEntry{StartMs: startMs, Title: title})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartMs < out[j].StartMs
	})
	return out
}

func parseJSONMillis(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case string:
		ms, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return ms, true
	default:
		return 0, false
	}
}

func parseDescriptionTracklist(desc string) []ytChapterEntry {
	if strings.TrimSpace(desc) == "" {
		return nil
	}
	lines := strings.Split(desc, "\n")
	var entries []ytChapterEntry
	var prevStartMs int64 = -1
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var tsStr, label string
		if m := ytDescStartTSRe.FindStringSubmatch(line); len(m) == 3 {
			tsStr, label = m[1], m[2]
		} else if m := ytDescEndTSRe.FindStringSubmatch(line); len(m) == 3 {
			label, tsStr = m[1], m[2]
		} else {
			continue
		}
		if strings.Contains(strings.ToLower(label), "http://") || strings.Contains(strings.ToLower(label), "https://") {
			continue
		}
		startMs, ok := parseTimestampToMs(tsStr)
		if !ok || startMs < prevStartMs {
			continue
		}
		if startMs == prevStartMs && prevStartMs >= 0 {
			continue
		}
		label = collapseWhitespace(label)
		if label == "" {
			continue
		}
		prevStartMs = startMs
		entries = append(entries, ytChapterEntry{
			StartMs: startMs,
			Title:   label,
		})
	}
	if len(entries) < 2 {
		return nil
	}
	return entries
}

func parseTimestampToMs(ts string) (int64, bool) {
	parts := strings.Split(strings.TrimSpace(ts), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	vals := make([]int64, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		vals[i] = v
	}
	if len(vals) == 2 {
		if vals[1] >= 60 {
			return 0, false
		}
		return (vals[0]*60 + vals[1]) * 1000, true
	}
	if vals[1] >= 60 || vals[2] >= 60 {
		return 0, false
	}
	return (vals[0]*3600 + vals[1]*60 + vals[2]) * 1000, true
}

func buildMultiTrackList(rawEntries []ytChapterEntry, parent *ResolvedTrack, maxTracks int) []ResolvedTrack {
	if len(rawEntries) < 2 || parent == nil {
		return nil
	}
	if maxTracks <= 0 {
		maxTracks = DefaultMaxPlaylistTracks
	}

	type timedEntry struct {
		title      string
		durationMs int64
	}

	stripDashPrefix := countDashTrackNumbers(rawEntries) >= 2

	timed := make([]timedEntry, 0, len(rawEntries))
	structureMatches := 0
	for i, e := range rawEntries {
		var durMs int64
		if i+1 < len(rawEntries) {
			if d := rawEntries[i+1].StartMs - e.StartMs; d > 0 {
				durMs = d
			}
		} else if parent.DurationMs > e.StartMs {
			durMs = parent.DurationMs - e.StartMs
		}

		cleaned := stripChapterTrackNumber(e.Title, stripDashPrefix)
		if cleaned == "" {
			continue
		}
		normLabel := normalizeStructureLabel(cleaned)
		if isSongStructureLabel(normLabel) {
			structureMatches++
		}
		if durMs > 0 && durMs < 20_000 && isBookendLabel(normLabel) {
			continue
		}
		timed = append(timed, timedEntry{title: cleaned, durationMs: durMs})
	}

	if len(timed) < 2 {
		return nil
	}
	if structureMatches >= 2 || float64(structureMatches)/float64(len(timed)) >= 0.40 {
		return nil
	}

	const (
		minMultiSongVideoMs = 6 * 60 * 1000
		minTrackDurationMs  = 45 * 1000
	)
	if parent.DurationMs > 0 && parent.DurationMs < minMultiSongVideoMs && !looksLikeMultiSongTitle(parent.Title) {
		return nil
	}

	qualifying := 0
	for _, t := range timed {
		if t.durationMs == 0 || t.durationMs >= minTrackDurationMs {
			qualifying++
		}
	}
	if qualifying < 2 {
		return nil
	}

	_, defaultArtist, _, _ := CleanYouTubeMetadata(parent.Title, parent.Artist)
	if defaultArtist == "" {
		defaultArtist = strings.TrimSpace(parent.Artist)
	}

	capCount := min(len(timed), maxTracks)
	out := make([]ResolvedTrack, 0, capCount)
	for i := 0; i < capCount; i++ {
		t := timed[i]
		title := t.title
		artist := defaultArtist
		if left, right, ok := splitArtistSongTitle(t.title); ok {
			artist = left
			title = right
		}
		out = append(out, ResolvedTrack{
			Source:       SourceYouTube,
			URL:          parent.URL,
			Title:        title,
			Artist:       artist,
			DurationMs:   t.durationMs,
			ThumbnailURL: parent.ThumbnailURL,
		})
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

func countDashTrackNumbers(entries []ytChapterEntry) int {
	n := 0
	for _, e := range entries {
		if ytTrackNumDashRe.MatchString(e.Title) {
			n++
		}
	}
	return n
}

func stripChapterTrackNumber(title string, stripDashPrefix bool) string {
	s := collapseWhitespace(title)
	if loc := ytTrackNumStrongRe.FindStringIndex(s); loc != nil && loc[0] == 0 {
		s = collapseWhitespace(s[loc[1]:])
	}
	if m := ytTrackNumDashRe.FindStringSubmatch(s); len(m) == 3 {
		numStr, rest := m[1], m[2]
		isZeroPadded := len(numStr) >= 2 && numStr[0] == '0'
		if isZeroPadded || stripDashPrefix {
			s = collapseWhitespace(rest)
		}
	}
	return s
}

func normalizeStructureLabel(s string) string {
	lower := strings.ToLower(collapseWhitespace(s))
	return strings.Trim(lower, ":-.!?()[] ")
}

func isSongStructureLabel(norm string) bool {
	if _, ok := ytStructureLabelSet[norm]; ok {
		return true
	}
	return ytVerseStructureRe.MatchString(norm)
}

func isBookendLabel(norm string) bool {
	_, ok := ytBookendLabelSet[norm]
	return ok
}

func looksLikeMultiSongTitle(title string) bool {
	lower := strings.ToLower(collapseWhitespace(title))
	for _, phrase := range []string{
		"full album", "greatest hits", "best of", "double cd", "live set", "dj set",
		"compilation", "megamix", "soundtrack", "discography", "non-stop", "nonstop",
		"playlist", "album",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	for _, tok := range strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		switch tok {
		case "mix", "ep", "ost":
			return true
		}
	}
	return false
}

// extractAssignedJSON locates a JS object assignment like `var ytInitialData = {...};`
// or `ytInitialPlayerResponse = {...};` and returns the balanced JSON object string.
func extractAssignedJSON(html, varName string) (string, bool) {
	searchFrom := 0
	for {
		idx := strings.Index(html[searchFrom:], varName)
		if idx < 0 {
			return "", false
		}
		pos := searchFrom + idx + len(varName)
		searchFrom = pos

		// Skip optional whitespace and require '=' next.
		for pos < len(html) && (html[pos] == ' ' || html[pos] == '\t' || html[pos] == '\r' || html[pos] == '\n') {
			pos++
		}
		if pos >= len(html) || html[pos] != '=' {
			continue
		}
		pos++
		for pos < len(html) && (html[pos] == ' ' || html[pos] == '\t' || html[pos] == '\r' || html[pos] == '\n') {
			pos++
		}
		if pos >= len(html) || html[pos] != '{' {
			continue
		}

		end, ok := findBalancedJSONObjectEnd(html, pos)
		if ok {
			return html[pos : end+1], true
		}
	}
}

func findBalancedJSONObjectEnd(s string, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}
