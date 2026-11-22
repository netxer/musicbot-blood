package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSpotifyAPIBaseURL = "https://api.spotify.com"
	defaultSpotifyOEmbedURL  = "https://open.spotify.com/oembed"
)

var errNoActiveDevice = errors.New("no active Spotify device")

// ParseTrackOrEpisodeURI parses a Spotify track/episode URL or URI into a canonical Spotify URI.
func ParseTrackOrEpisodeURI(raw string) (uri, kind, id string, err error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	if cleaned == "" {
		return "", "", "", fmt.Errorf("provide a Spotify track or episode URL or URI")
	}

	if strings.HasPrefix(strings.ToLower(cleaned), "spotify:") {
		parts := strings.Split(cleaned, ":")
		if len(parts) != 3 {
			return "", "", "", fmt.Errorf("invalid Spotify URI %q", cleaned)
		}
		kind = strings.ToLower(parts[1])
		id = parts[2]
		if kind != "track" && kind != "episode" {
			return "", "", "", fmt.Errorf("only Spotify track or episode links can be queued (got %s)", kind)
		}
		if !isValidSpotifyID(id) {
			return "", "", "", fmt.Errorf("invalid Spotify %s ID %q", kind, id)
		}
		return "spotify:" + kind + ":" + id, kind, id, nil
	}

	u, parseErr := url.Parse(cleaned)
	if parseErr != nil || u.Scheme == "" || u.Host == "" {
		return "", "", "", fmt.Errorf("invalid Spotify link %q", cleaned)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", "", fmt.Errorf("invalid Spotify URL scheme %q", u.Scheme)
	}

	host := strings.ToLower(u.Hostname())
	if host != "open.spotify.com" && host != "play.spotify.com" {
		return "", "", "", fmt.Errorf("expected an open.spotify.com track or episode link (got %q)", host)
	}

	segs := splitNonEmptyPath(u.Path)
	for len(segs) > 0 {
		low := strings.ToLower(segs[0])
		if low == "embed" || strings.HasPrefix(low, "intl-") {
			segs = segs[1:]
			continue
		}
		break
	}
	if len(segs) < 2 {
		return "", "", "", fmt.Errorf("expected a Spotify track or episode URL path")
	}

	kind = strings.ToLower(segs[0])
	if kind != "track" && kind != "episode" {
		return "", "", "", fmt.Errorf("only Spotify track or episode links can be queued (got %s)", kind)
	}

	id = segs[1]
	if !isValidSpotifyID(id) {
		return "", "", "", fmt.Errorf("invalid Spotify %s ID %q", kind, id)
	}
	return "spotify:" + kind + ":" + id, kind, id, nil
}

func resolveShortSpotifyURL(ctx context.Context, client *http.Client, raw string) (string, error) {
	cleaned := trimAngleBrackets(strings.TrimSpace(raw))
	u, err := url.Parse(cleaned)
	if err != nil || u.Host == "" {
		return cleaned, nil
	}
	host := strings.ToLower(u.Hostname())
	if host != "spotify.link" && host != "spoti.fi" {
		return cleaned, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	resolveClient := *client
	resolveClient.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects resolving short Spotify link")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleaned, nil)
	if err != nil {
		return "", fmt.Errorf("build short link request: %w", err)
	}
	resp, err := resolveClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("resolve short Spotify link: %w", err)
	}
	defer resp.Body.Close()

	if resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.String(), nil
	}
	return cleaned, nil
}

func trimAngleBrackets(s string) string {
	if len(s) >= 2 && s[0] == '<' && s[len(s)-1] == '>' {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func splitNonEmptyPath(p string) []string {
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func isValidSpotifyID(id string) bool {
	if len(id) < 10 || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isDigit := c >= '0' && c <= '9'
		isUpper := c >= 'A' && c <= 'Z'
		isLower := c >= 'a' && c <= 'z'
		if !isDigit && !isUpper && !isLower {
			return false
		}
	}
	return true
}

type playerAPIClient struct {
	httpClient *http.Client
	apiBaseURL string
	oembedURL  string
}

func newPlayerAPIClient(httpClient *http.Client) *playerAPIClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &playerAPIClient{
		httpClient: httpClient,
		apiBaseURL: defaultSpotifyAPIBaseURL,
		oembedURL:  defaultSpotifyOEmbedURL,
	}
}

func (c *playerAPIClient) AddToQueue(ctx context.Context, accessToken, deviceID, uri string) error {
	endpoint := c.apiBaseURL + "/v1/me/player/queue?uri=" + url.QueryEscape(uri)
	if deviceID != "" {
		endpoint += "&device_id=" + url.QueryEscape(deviceID)
	}
	return c.doActionRequest(ctx, http.MethodPost, endpoint, accessToken, nil)
}

func (c *playerAPIClient) StartPlayback(ctx context.Context, accessToken, deviceID, uri string) error {
	return c.ResumePlayback(ctx, accessToken, deviceID, "", uri, 0)
}

func (c *playerAPIClient) Seek(ctx context.Context, accessToken, deviceID string, positionMs int64) error {
	if positionMs < 0 {
		positionMs = 0
	}
	endpoint := c.apiBaseURL + "/v1/me/player/seek?position_ms=" + strconv.FormatInt(positionMs, 10)
	if deviceID != "" {
		endpoint += "&device_id=" + url.QueryEscape(deviceID)
	}
	return c.doActionRequest(ctx, http.MethodPut, endpoint, accessToken, nil)
}

func (c *playerAPIClient) Pause(ctx context.Context, accessToken, deviceID string) error {
	endpoint := c.apiBaseURL + "/v1/me/player/pause"
	if deviceID != "" {
		endpoint += "?device_id=" + url.QueryEscape(deviceID)
	}
	return c.doActionRequest(ctx, http.MethodPut, endpoint, accessToken, nil)
}

type playOffset struct {
	URI string `json:"uri"`
}

type playRequestPayload struct {
	ContextURI string      `json:"context_uri,omitempty"`
	Offset     *playOffset `json:"offset,omitempty"`
	URIs       []string    `json:"uris,omitempty"`
	PositionMs int64       `json:"position_ms,omitempty"`
}

// ResumePlayback resumes Spotify playback from a context/track/position on deviceID,
// falling back to track-only URIs if Spotify rejects a synthetic context URI.
func (c *playerAPIClient) ResumePlayback(
	ctx context.Context,
	accessToken, deviceID, contextURI, trackURI string,
	positionMs int64,
) error {
	if positionMs < 0 {
		positionMs = 0
	}
	endpoint := c.apiBaseURL + "/v1/me/player/play"
	if deviceID != "" {
		endpoint += "?device_id=" + url.QueryEscape(deviceID)
	}

	sendPayload := func(payload playRequestPayload) error {
		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal play request: %w", err)
		}
		return c.doActionRequest(ctx, http.MethodPut, endpoint, accessToken, bytes.NewReader(body))
	}

	switch {
	case contextURI != "" && trackURI != "":
		err := sendPayload(playRequestPayload{
			ContextURI: contextURI,
			Offset:     &playOffset{URI: trackURI},
			PositionMs: positionMs,
		})
		var stErr *apiStatusError
		if errors.As(err, &stErr) && (stErr.StatusCode == http.StatusBadRequest || stErr.StatusCode == http.StatusForbidden) {
			return sendPayload(playRequestPayload{
				URIs:       []string{trackURI},
				PositionMs: positionMs,
			})
		}
		return err
	case trackURI != "":
		return sendPayload(playRequestPayload{
			URIs:       []string{trackURI},
			PositionMs: positionMs,
		})
	case contextURI != "":
		return sendPayload(playRequestPayload{
			ContextURI: contextURI,
			PositionMs: positionMs,
		})
	default:
		return nil
	}
}

type apiStatusError struct {
	StatusCode int
	Message    string
}

func (e *apiStatusError) Error() string {
	return e.Message
}

func (c *playerAPIClient) doActionRequest(ctx context.Context, method, endpoint, accessToken string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fmt.Errorf("build spotify player request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("spotify player request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		return nil
	case http.StatusUnauthorized:
		return ErrAuthExpired
	case http.StatusNotFound:
		return errNoActiveDevice
	default:
		return mapSpotifyAPIError(resp.StatusCode, respBody)
	}
}

func mapSpotifyAPIError(statusCode int, body []byte) error {
	var apiErr struct {
		Error struct {
			Status  int    `json:"status"`
			Message string `json:"message"`
			Reason  string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &apiErr)

	if statusCode == http.StatusForbidden &&
		(strings.EqualFold(apiErr.Error.Reason, "PREMIUM_REQUIRED") ||
			strings.Contains(strings.ToUpper(string(body)), "PREMIUM_REQUIRED")) {
		return ErrPremiumRequired
	}

	msg := strings.TrimSpace(apiErr.Error.Message)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		return &apiStatusError{
			StatusCode: statusCode,
			Message:    fmt.Sprintf("spotify API returned HTTP %d", statusCode),
		}
	}
	return &apiStatusError{
		StatusCode: statusCode,
		Message:    fmt.Sprintf("spotify API HTTP %d: %s", statusCode, msg),
	}
}

// FetchDisplayTitle resolves track/episode title and artist names best-effort for Discord feedback.
func (c *playerAPIClient) FetchDisplayTitle(ctx context.Context, accessToken, kind, id string) (string, []string) {
	title, artists, _, _ := c.FetchTrackMeta(ctx, accessToken, kind, id)
	return title, artists
}

// FetchTrackMeta resolves track/episode title, artists, duration (ms), and thumbnail URL best-effort.
func (c *playerAPIClient) FetchTrackMeta(ctx context.Context, accessToken, kind, id string) (title string, artists []string, durationMs int64, thumbURL string) {
	if t, a, d, th := c.fetchWebAPIMeta(ctx, accessToken, kind, id); t != "" {
		return t, a, d, th
	}
	if t, th := c.fetchOEmbedMeta(ctx, kind, id); t != "" {
		return t, nil, 0, th
	}
	return "", nil, 0, ""
}

func (c *playerAPIClient) fetchWebAPIMeta(ctx context.Context, accessToken, kind, id string) (string, []string, int64, string) {
	if accessToken == "" || (kind != "track" && kind != "episode") {
		return "", nil, 0, ""
	}
	endpoint := fmt.Sprintf("%s/v1/%ss/%s", c.apiBaseURL, kind, url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, 0, ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", nil, 0, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, 0, ""
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", nil, 0, ""
	}

	if kind == "track" {
		var tr struct {
			Name       string `json:"name"`
			DurationMs int64  `json:"duration_ms"`
			Album      struct {
				Images []struct {
					URL string `json:"url"`
				} `json:"images"`
			} `json:"album"`
			Artists []struct {
				Name string `json:"name"`
			} `json:"artists"`
		}
		if err := json.Unmarshal(data, &tr); err != nil {
			return "", nil, 0, ""
		}
		artists := make([]string, 0, len(tr.Artists))
		for _, a := range tr.Artists {
			if a.Name != "" {
				artists = append(artists, a.Name)
			}
		}
		thumb := ""
		if len(tr.Album.Images) > 0 {
			thumb = strings.TrimSpace(tr.Album.Images[0].URL)
		}
		return strings.TrimSpace(tr.Name), artists, tr.DurationMs, thumb
	}

	var ep struct {
		Name       string `json:"name"`
		DurationMs int64  `json:"duration_ms"`
		Images     []struct {
			URL string `json:"url"`
		} `json:"images"`
		Show struct {
			Name string `json:"name"`
		} `json:"show"`
	}
	if err := json.Unmarshal(data, &ep); err != nil {
		return "", nil, 0, ""
	}
	var show []string
	if strings.TrimSpace(ep.Show.Name) != "" {
		show = []string{strings.TrimSpace(ep.Show.Name)}
	}
	thumb := ""
	if len(ep.Images) > 0 {
		thumb = strings.TrimSpace(ep.Images[0].URL)
	}
	return strings.TrimSpace(ep.Name), show, ep.DurationMs, thumb
}

func (c *playerAPIClient) fetchOEmbedMeta(ctx context.Context, kind, id string) (string, string) {
	target := fmt.Sprintf("https://open.spotify.com/%s/%s", kind, id)
	endpoint := c.oembedURL + "?url=" + url.QueryEscape(target)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", ""
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ""
	}

	var out struct {
		Title        string `json:"title"`
		ThumbnailURL string `json:"thumbnail_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return "", ""
	}
	return strings.TrimSpace(out.Title), strings.TrimSpace(out.ThumbnailURL)
}
