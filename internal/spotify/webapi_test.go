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

func TestPlayerAPIClient_SearchTrack(t *testing.T) {
	t.Run("exact_match_and_query_params", func(t *testing.T) {
		var gotAuth, gotPath, gotQ, gotType, gotLimit string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			gotQ = r.URL.Query().Get("q")
			gotType = r.URL.Query().Get("type")
			gotLimit = r.URL.Query().Get("limit")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": map[string]any{
					"items": []map[string]any{
						{
							"uri":         "spotify:track:exact1",
							"name":        "Midnight City",
							"duration_ms": 243000,
							"artists":     []map[string]string{{"name": "M83"}},
							"album": map[string]any{
								"images": []map[string]string{{"url": "https://i.scdn.co/image/m83.jpg"}},
							},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c := newPlayerAPIClient(srv.Client())
		c.apiBaseURL = srv.URL

		res, err := c.SearchTrack(context.Background(), "tok-search", "Midnight City", "M83", 244000)
		if err != nil {
			t.Fatalf("SearchTrack error: %v", err)
		}
		if gotAuth != "Bearer tok-search" || gotPath != "/v1/search" || gotQ != "Midnight City M83" || gotType != "track" || gotLimit != "5" {
			t.Fatalf("unexpected request: auth=%q path=%q q=%q type=%q limit=%q", gotAuth, gotPath, gotQ, gotType, gotLimit)
		}
		if res.URI != "spotify:track:exact1" || res.Title != "Midnight City" || len(res.Artists) != 1 || res.Artists[0] != "M83" || res.DurationMs != 243000 || res.ThumbnailURL != "https://i.scdn.co/image/m83.jpg" {
			t.Fatalf("unexpected QueueResult: %+v", res)
		}
	})

	t.Run("title_artist_fallback_to_title_only", func(t *testing.T) {
		var queries []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			queries = append(queries, q)
			if q == "Blinding Lights TheWeekndOfficialVEVO" {
				_ = json.NewEncoder(w).Encode(map[string]any{"tracks": map[string]any{"items": []any{}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": map[string]any{
					"items": []map[string]any{
						{
							"uri":         "spotify:track:blinding1",
							"name":        "Blinding Lights",
							"duration_ms": 200040,
							"artists":     []map[string]string{{"name": "The Weeknd"}},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c := newPlayerAPIClient(srv.Client())
		c.apiBaseURL = srv.URL

		res, err := c.SearchTrack(context.Background(), "tok", "Blinding Lights", "TheWeekndOfficialVEVO", 200000)
		if err != nil {
			t.Fatalf("SearchTrack fallback error: %v", err)
		}
		if len(queries) != 2 || queries[0] != "Blinding Lights TheWeekndOfficialVEVO" || queries[1] != "Blinding Lights" {
			t.Fatalf("expected 2 queries [combined, title], got %v", queries)
		}
		if res.URI != "spotify:track:blinding1" {
			t.Fatalf("unexpected URI %q", res.URI)
		}
	})

	t.Run("scoring_prefers_original_over_remix_and_snippet", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": map[string]any{
					"items": []map[string]any{
						{
							// Rank 0: remix with far duration
							"uri":         "spotify:track:remix",
							"name":        "Bohemian Rhapsody - Club Remix",
							"duration_ms": 480000,
							"artists":     []map[string]string{{"name": "Queen"}},
						},
						{
							// Rank 1: 30s snippet (penalized >90s diff)
							"uri":         "spotify:track:snippet",
							"name":        "Bohemian Rhapsody",
							"duration_ms": 30000,
							"artists":     []map[string]string{{"name": "Queen"}},
						},
						{
							// Rank 2: exact title + artist + matching duration
							"uri":         "spotify:track:original",
							"name":        "Bohemian Rhapsody",
							"duration_ms": 354000,
							"artists":     []map[string]string{{"name": "Queen"}},
						},
					},
				},
			})
		}))
		defer srv.Close()

		c := newPlayerAPIClient(srv.Client())
		c.apiBaseURL = srv.URL

		res, err := c.SearchTrack(context.Background(), "tok", "Bohemian Rhapsody", "Queen", 355000)
		if err != nil {
			t.Fatalf("SearchTrack error: %v", err)
		}
		if res.URI != "spotify:track:original" {
			t.Fatalf("picked %q (%q), want spotify:track:original", res.URI, res.Title)
		}
	})

	t.Run("errors_and_empty_results", func(t *testing.T) {
		statusCode := http.StatusUnauthorized
		body := `{"error":{"status":401,"message":"The access token expired"}}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(statusCode)
			_, _ = io.WriteString(w, body)
		}))
		defer srv.Close()

		c := newPlayerAPIClient(srv.Client())
		c.apiBaseURL = srv.URL
		ctx := context.Background()

		// Empty title and artist short-circuits with ErrNoMatch.
		if _, err := c.SearchTrack(ctx, "tok", "   ", "", 0); !errors.Is(err, ErrNoMatch) {
			t.Fatalf("empty input err = %v, want ErrNoMatch", err)
		}

		// 401 -> ErrAuthExpired.
		if _, err := c.SearchTrack(ctx, "bad-tok", "Song", "Artist", 0); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("401 err = %v, want ErrAuthExpired", err)
		}

		// 429 -> apiStatusError.
		statusCode = http.StatusTooManyRequests
		body = `{"error":{"status":429,"message":"API rate limit exceeded"}}`
		_, err := c.SearchTrack(ctx, "tok", "Song", "Artist", 0)
		var apiErr *apiStatusError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("429 err = %v, want *apiStatusError with 429", err)
		}

		// Empty items (or items missing uri/name) -> ErrNoMatch.
		statusCode = http.StatusOK
		body = `{"tracks":{"items":[{"uri":"","name":"No URI"},{"uri":"spotify:track:noname","name":""}]}}`
		if _, err := c.SearchTrack(ctx, "tok", "Song", "", 0); !errors.Is(err, ErrNoMatch) {
			t.Fatalf("empty items err = %v, want ErrNoMatch", err)
		}

		// Non-matching candidate with zero title-token overlap -> ErrNoMatch (allows SoundCloud fallback).
		body = `{"tracks":{"items":[{"uri":"spotify:track:unrelated","name":"Completely Different Track","duration_ms":180000,"artists":[{"name":"Random Artist"}]}]}}`
		if _, err := c.SearchTrack(ctx, "tok", "Gameplay Commentary Vlog", "GamerChannel", 180000); !errors.Is(err, ErrNoMatch) {
			t.Fatalf("unrelated track err = %v, want ErrNoMatch", err)
		}
	})
}
