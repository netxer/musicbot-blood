package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultYouTubeBaseURL = "https://www.youtube.com"
	youtubeDesktopUA      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxYouTubeHTMLBytes   = 8 * 1024 * 1024 // 8 MiB safety cap
)

// YouTubeResolver resolves YouTube tracks, plain-text searches, and playlists
// directly over HTTP (using ytInitialPlayerResponse / ytInitialData / oEmbed)
// without invoking yt-dlp.
type YouTubeResolver struct {
	HTTPClient   *http.Client
	BaseURL      string
	CookieLookup CookieLookup
}

// NewYouTubeResolver returns a YouTubeResolver with sensible HTTP defaults.
func NewYouTubeResolver(cookieLookup CookieLookup) *YouTubeResolver {
	return &YouTubeResolver{
		HTTPClient:   &http.Client{Timeout: 15 * time.Second},
		BaseURL:      defaultYouTubeBaseURL,
		CookieLookup: cookieLookup,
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

func (r *YouTubeResolver) fetchPage(ctx context.Context, rawURL string, cookieUserIDs []string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", youtubeDesktopUA)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	cookies := BaselineYouTubeConsentCookies()
	if r != nil && r.CookieLookup != nil && len(cookieUserIDs) > 0 {
		if _, userCookies, _, cErr := r.CookieLookup.LoadUserYouTubeCookies(ctx, cookieUserIDs...); cErr == nil && len(userCookies) > 0 {
			cookies = append(userCookies, cookies...)
		}
	}
	if u, parseErr := url.Parse(rawURL); parseErr == nil {
		host := u.Hostname()
		if host == "127.0.0.1" || host == "localhost" {
			// Match .youtube.com cookies during local httptest fixtures.
			host = "www.youtube.com"
		}
		if hdr := FormatCookieHeader(cookies, host); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}
	}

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
func (r *YouTubeResolver) ResolveTrack(ctx context.Context, rawURL string, cookieUserIDs ...string) (*ResolvedTrack, error) {
	videoID, ok := ExtractYouTubeVideoID(rawURL)
	if !ok {
		return nil, fmt.Errorf("invalid YouTube video URL %q", rawURL)
	}
	canonical := CanonicalYouTubeURL(videoID)
	watchURL := r.baseURL() + "/watch?v=" + url.QueryEscape(videoID)

	var track *ResolvedTrack
	if body, status, err := r.fetchPage(ctx, watchURL, cookieUserIDs); err == nil && status >= 200 && status < 400 {
		if parsed, parseErr := parseYouTubeWatchHTML(body, videoID, canonical); parseErr == nil {
			track = parsed
		}
	}

	if track == nil {
		oembedURL := r.baseURL() + "/oembed?url=" + url.QueryEscape(canonical) + "&format=json"
		if body, status, err := r.fetchPage(ctx, oembedURL, cookieUserIDs); err == nil && status == http.StatusOK {
			if parsed, parseErr := parseYouTubeOEmbed(body, canonical); parseErr == nil {
				track = parsed
			}
		}
	}

	if track == nil {
		return nil, fmt.Errorf("failed resolving YouTube track metadata for %s", canonical)
	}
	return track, nil
}

// ResolveSearch searches YouTube for query and returns the top matching video.
func (r *YouTubeResolver) ResolveSearch(ctx context.Context, query string, cookieUserIDs ...string) (*ResolvedTrack, error) {
	q := strings.TrimSpace(query)
	lower := strings.ToLower(q)
	switch {
	case strings.HasPrefix(lower, "ytsearch1:"):
		q = strings.TrimSpace(q[len("ytsearch1:"):])
	case strings.HasPrefix(lower, "ytsearch:"):
		q = strings.TrimSpace(q[len("ytsearch:"):])
	}
	if q == "" {
		return nil, fmt.Errorf("empty YouTube search query")
	}

	// sp=EgIQAQ%3D%3D restricts results to videos.
	searchURL := r.baseURL() + "/results?search_query=" + url.QueryEscape(q) + "&sp=EgIQAQ%253D%253D"
	body, status, err := r.fetchPage(ctx, searchURL, cookieUserIDs)
	if err != nil {
		return nil, fmt.Errorf("youtube search request failed: %w", err)
	}
	if status < 200 || status >= 400 {
		return nil, fmt.Errorf("youtube search returned HTTP %d", status)
	}

	track, err := parseYouTubeSearchHTML(body)
	if err != nil {
		return nil, err
	}
	return track, nil
}

// ResolvePlaylist expands a YouTube playlist URL up to maxPlaylist tracks without yt-dlp.
func (r *YouTubeResolver) ResolvePlaylist(ctx context.Context, rawURL string, maxPlaylist int, cookieUserIDs ...string) ([]ResolvedTrack, error) {
	listID, ok := ExtractYouTubePlaylistID(rawURL)
	if !ok {
		return nil, fmt.Errorf("invalid YouTube playlist URL %q", rawURL)
	}
	if maxPlaylist <= 0 {
		maxPlaylist = DefaultMaxPlaylistTracks
	}

	playlistURL := r.baseURL() + "/playlist?list=" + url.QueryEscape(listID)
	body, status, err := r.fetchPage(ctx, playlistURL, cookieUserIDs)
	if err != nil {
		return nil, fmt.Errorf("youtube playlist request failed: %w", err)
	}
	if status < 200 || status >= 400 {
		return nil, fmt.Errorf("youtube playlist returned HTTP %d", status)
	}

	return parseYouTubePlaylistHTML(body, maxPlaylist)
}

type ytPlayerResponse struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		VideoID       string `json:"videoId"`
		Title         string `json:"title"`
		Author        string `json:"author"`
		LengthSeconds string `json:"lengthSeconds"`
		Thumbnail     struct {
			Thumbnails []ytDlpThumbnail `json:"thumbnails"`
		} `json:"thumbnail"`
	} `json:"videoDetails"`
}

func parseYouTubeWatchHTML(htmlBody []byte, videoID, canonicalURL string) (*ResolvedTrack, error) {
	rawJSON, ok := extractAssignedJSON(string(htmlBody), "ytInitialPlayerResponse")
	if !ok {
		return nil, fmt.Errorf("ytInitialPlayerResponse not found")
	}
	var resp ytPlayerResponse
	if err := json.Unmarshal([]byte(rawJSON), &resp); err != nil {
		return nil, fmt.Errorf("parse ytInitialPlayerResponse: %w", err)
	}

	title := strings.TrimSpace(resp.VideoDetails.Title)
	if title == "" {
		return nil, fmt.Errorf("video title missing in ytInitialPlayerResponse")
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
	}, nil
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

func parseYouTubeSearchHTML(htmlBody []byte) (*ResolvedTrack, error) {
	rawJSON, ok := extractAssignedJSON(string(htmlBody), "ytInitialData")
	if !ok {
		return nil, fmt.Errorf("no matching track found")
	}
	var root any
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil {
		return nil, fmt.Errorf("parse youtube search data: %w", err)
	}

	var found *ResolvedTrack
	walkJSONForKey(root, "videoRenderer", func(val any) bool {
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
		title := vr.Title.String()
		if title == "" {
			return false
		}
		found = &ResolvedTrack{
			Source:       SourceYouTube,
			URL:          CanonicalYouTubeURL(vr.VideoID),
			Title:        title,
			Artist:       firstNonEmpty(vr.OwnerText.String(), vr.LongByline.String(), vr.ShortByline.String()),
			DurationMs:   parseYouTubeLengthMs(vr.LengthSeconds, vr.LengthText.String()),
			ThumbnailURL: pickThumbnail("", vr.Thumbnail.Thumbnails),
		}
		return true
	})

	if found == nil {
		return nil, fmt.Errorf("no matching track found")
	}
	return found, nil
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
