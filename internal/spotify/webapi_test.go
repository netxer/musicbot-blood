package spotify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseTrackOrEpisodeURI(t *testing.T) {
	valid := []struct {
		in       string
		wantURI  string
		wantKind string
		wantID   string
	}{
		{
			in:       "https://open.spotify.com/track/1wC3rXC305hGINI0cBFrK6?si=930edf69f74f4ad7",
			wantURI:  "spotify:track:1wC3rXC305hGINI0cBFrK6",
			wantKind: "track",
			wantID:   "1wC3rXC305hGINI0cBFrK6",
		},
		{
			in:       "https://open.spotify.com/intl-en/track/1wC3rXC305hGINI0cBFrK6?si=abc",
			wantURI:  "spotify:track:1wC3rXC305hGINI0cBFrK6",
			wantKind: "track",
			wantID:   "1wC3rXC305hGINI0cBFrK6",
		},
		{
			in:       "https://open.spotify.com/embed/episode/4rOoJ6Egrf8K2IrywzwOMk",
			wantURI:  "spotify:episode:4rOoJ6Egrf8K2IrywzwOMk",
			wantKind: "episode",
			wantID:   "4rOoJ6Egrf8K2IrywzwOMk",
		},
		{
			in:       "<https://open.spotify.com/track/1wC3rXC305hGINI0cBFrK6>",
			wantURI:  "spotify:track:1wC3rXC305hGINI0cBFrK6",
			wantKind: "track",
			wantID:   "1wC3rXC305hGINI0cBFrK6",
		},
		{
			in:       "spotify:track:1wC3rXC305hGINI0cBFrK6",
			wantURI:  "spotify:track:1wC3rXC305hGINI0cBFrK6",
			wantKind: "track",
			wantID:   "1wC3rXC305hGINI0cBFrK6",
		},
	}

	for _, tc := range valid {
		uri, kind, id, err := ParseTrackOrEpisodeURI(tc.in)
		if err != nil {
			t.Fatalf("ParseTrackOrEpisodeURI(%q) unexpected error: %v", tc.in, err)
		}
		if uri != tc.wantURI || kind != tc.wantKind || id != tc.wantID {
			t.Fatalf("ParseTrackOrEpisodeURI(%q) = (%q, %q, %q), want (%q, %q, %q)", tc.in, uri, kind, id, tc.wantURI, tc.wantKind, tc.wantID)
		}
	}

	invalid := []string{
		"",
		"   ",
		"https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M",
		"https://open.spotify.com/album/1DFixLWuPkv3KT3TnV35m3",
		"https://open.spotify.com/artist/0OdUWJ0sBjDrqHygGUXeCF",
		"spotify:album:1DFixLWuPkv3KT3TnV35m3",
		"https://youtube.com/watch?v=dQw4w9WgXcQ",
		"https://open.spotify.com/track/bad",
		"not a url",
	}

	for _, raw := range invalid {
		if _, _, _, err := ParseTrackOrEpisodeURI(raw); err == nil {
			t.Fatalf("ParseTrackOrEpisodeURI(%q) expected error, got nil", raw)
		}
	}
}

func TestPlayerAPIClient_QueueAndPlay(t *testing.T) {
	queueStatus := http.StatusNoContent
	queueBody := ""
	playStatus := http.StatusNoContent
	var lastPlayMethod, lastPlayPath, lastPlayBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/me/player/queue":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Query().Get("uri") != "spotify:track:1wC3rXC305hGINI0cBFrK6" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Query().Get("device_id") != "dev-1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(queueStatus)
			if queueBody != "" {
				_, _ = io.WriteString(w, queueBody)
			}
		case "/v1/me/player/play":
			lastPlayMethod = r.Method
			lastPlayPath = r.URL.RequestURI()
			rawBody, _ := io.ReadAll(r.Body)
			lastPlayBody = string(rawBody)
			w.WriteHeader(playStatus)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newPlayerAPIClient(srv.Client())
	c.apiBaseURL = srv.URL

	ctx := context.Background()
	uri := "spotify:track:1wC3rXC305hGINI0cBFrK6"

	// 204 and 200 both succeed.
	if err := c.AddToQueue(ctx, "tok-1", "dev-1", uri); err != nil {
		t.Fatalf("AddToQueue 204 error: %v", err)
	}
	queueStatus = http.StatusOK
	if err := c.AddToQueue(ctx, "tok-1", "dev-1", uri); err != nil {
		t.Fatalf("AddToQueue 200 error: %v", err)
	}

	// 404 maps to errNoActiveDevice.
	queueStatus = http.StatusNotFound
	if err := c.AddToQueue(ctx, "tok-1", "dev-1", uri); !errors.Is(err, errNoActiveDevice) {
		t.Fatalf("expected errNoActiveDevice, got %v", err)
	}

	// 401 maps to ErrAuthExpired.
	if err := c.AddToQueue(ctx, "bad-tok", "dev-1", uri); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}

	// 403 PREMIUM_REQUIRED maps to ErrPremiumRequired.
	queueStatus = http.StatusForbidden
	queueBody = `{"error":{"status":403,"message":"Player command failed: Premium required","reason":"PREMIUM_REQUIRED"}}`
	if err := c.AddToQueue(ctx, "tok-1", "dev-1", uri); !errors.Is(err, ErrPremiumRequired) {
		t.Fatalf("expected ErrPremiumRequired, got %v", err)
	}

	// StartPlayback sends PUT /v1/me/player/play?device_id=... with JSON {"uris":[uri]}.
	if err := c.StartPlayback(ctx, "tok-1", "dev-1", uri); err != nil {
		t.Fatalf("StartPlayback error: %v", err)
	}
	if lastPlayMethod != http.MethodPut || lastPlayPath != "/v1/me/player/play?device_id=dev-1" {
		t.Fatalf("unexpected StartPlayback request: %s %s", lastPlayMethod, lastPlayPath)
	}
	var payload struct {
		URIs []string `json:"uris"`
	}
	if err := json.Unmarshal([]byte(lastPlayBody), &payload); err != nil || len(payload.URIs) != 1 || payload.URIs[0] != uri {
		t.Fatalf("unexpected StartPlayback body: %q", lastPlayBody)
	}
}

func TestPlayerAPIClient_FetchDisplayTitle(t *testing.T) {
	apiStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/tracks/"):
			if apiStatus != http.StatusOK {
				w.WriteHeader(apiStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "Track Title",
				"artists": []map[string]string{
					{"name": "Artist One"},
					{"name": "Artist Two"},
				},
			})
		case r.URL.Path == "/oembed":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"title": "Fallback Title",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newPlayerAPIClient(srv.Client())
	c.apiBaseURL = srv.URL
	c.oembedURL = srv.URL + "/oembed"

	title, artists := c.FetchDisplayTitle(context.Background(), "tok", "track", "1wC3rXC305hGINI0cBFrK6")
	if title != "Track Title" || len(artists) != 2 || artists[0] != "Artist One" {
		t.Fatalf("FetchDisplayTitle Web API got (%q, %v)", title, artists)
	}

	apiStatus = http.StatusForbidden
	title, artists = c.FetchDisplayTitle(context.Background(), "tok", "track", "1wC3rXC305hGINI0cBFrK6")
	if title != "Fallback Title" || len(artists) != 0 {
		t.Fatalf("FetchDisplayTitle oEmbed fallback got (%q, %v)", title, artists)
	}
}

func TestPlayerAPIClient_ResumePlayback(t *testing.T) {
	var requests []playRequestPayload
	rejectContext := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me/player/play" || r.Method != http.MethodPut {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload playRequestPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, payload)
		if rejectContext && payload.ContextURI != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"status":400,"message":"Invalid context"}}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newPlayerAPIClient(srv.Client())
	c.apiBaseURL = srv.URL
	ctx := context.Background()

	// 1. Context + track + position_ms.
	if err := c.ResumePlayback(ctx, "tok", "dev-1", "spotify:playlist:pl1", "spotify:track:t1", 45000); err != nil {
		t.Fatalf("ResumePlayback with context error: %v", err)
	}
	if len(requests) != 1 || requests[0].ContextURI != "spotify:playlist:pl1" ||
		requests[0].Offset == nil || requests[0].Offset.URI != "spotify:track:t1" ||
		requests[0].PositionMs != 45000 {
		t.Fatalf("unexpected context resume payload: %+v", requests)
	}

	// 2. Fallback from HTTP 400 on synthetic context to track-only uris + position_ms.
	requests = nil
	rejectContext = true
	if err := c.ResumePlayback(ctx, "tok", "dev-1", "spotify:station:mix", "spotify:track:t2", 12000); err != nil {
		t.Fatalf("ResumePlayback context fallback error: %v", err)
	}
	if len(requests) != 2 || len(requests[1].URIs) != 1 || requests[1].URIs[0] != "spotify:track:t2" || requests[1].PositionMs != 12000 {
		t.Fatalf("expected fallback to track uris with position_ms, got %+v", requests)
	}

	// 3. Track-only without context.
	requests = nil
	rejectContext = false
	if err := c.ResumePlayback(ctx, "tok", "dev-1", "", "spotify:track:t3", 30000); err != nil {
		t.Fatalf("ResumePlayback track-only error: %v", err)
	}
	if len(requests) != 1 || len(requests[0].URIs) != 1 || requests[0].URIs[0] != "spotify:track:t3" || requests[0].PositionMs != 30000 {
		t.Fatalf("unexpected track-only payload: %+v", requests)
	}
}

func TestPlayerAPIClient_Seek(t *testing.T) {
	statusCode := http.StatusNoContent
	var gotMethod, gotPath, gotPos, gotDev string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-seek" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotPos = r.URL.Query().Get("position_ms")
		gotDev = r.URL.Query().Get("device_id")
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	c := newPlayerAPIClient(srv.Client())
	c.apiBaseURL = srv.URL
	ctx := context.Background()

	if err := c.Seek(ctx, "tok-seek", "dev-9", 98765); err != nil {
		t.Fatalf("Seek 204 error: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/v1/me/player/seek" || gotPos != "98765" || gotDev != "dev-9" {
		t.Fatalf("unexpected Seek request: method=%s path=%s pos=%s dev=%s", gotMethod, gotPath, gotPos, gotDev)
	}

	// Negative position clamps to 0.
	if err := c.Seek(ctx, "tok-seek", "", -50); err != nil {
		t.Fatalf("Seek clamp error: %v", err)
	}
	if gotPos != "0" || gotDev != "" {
		t.Fatalf("expected clamped pos=0 and empty dev, got pos=%s dev=%s", gotPos, gotDev)
	}

	if err := c.Seek(ctx, "bad-tok", "dev-9", 1000); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on 401, got %v", err)
	}

	statusCode = http.StatusNotFound
	if err := c.Seek(ctx, "tok-seek", "dev-9", 1000); !errors.Is(err, errNoActiveDevice) {
		t.Fatalf("expected errNoActiveDevice on 404, got %v", err)
	}
}
