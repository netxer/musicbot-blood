package spotify

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOAuthWebHandler_LandingHealthAndCallback(t *testing.T) {
	callbackCalled := false
	metrics := WebMetrics{
		Servers:        12,
		ActiveSessions: 3,
		SongsPlayed:    1420,
		Uptime:         2*time.Hour + 15*time.Minute,
		InviteURL:      "https://discord.com/oauth2/authorize?client_id=123456&permissions=3146752&integration_type=0&scope=bot%20applications.commands",
	}
	h := newOAuthWebHandler("Sinofage MusicBot", "/callback", func() WebMetrics { return metrics }, func(w http.ResponseWriter, r *http.Request) {
		callbackCalled = true
		renderCallbackPage(w, http.StatusOK, callbackPageData{
			DeviceName: "Sinofage MusicBot",
			Success:    true,
			Title:      "Spotify Linked",
			Username:   "Alice <script>",
			Message:    "Your Spotify account is now connected and ready for playback.",
		})
	})

	t.Run("GET root serves landing page with live metrics", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html", ct)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing X-Content-Type-Options: nosniff")
		}
		body := rec.Body.String()
		for _, want := range []string{"Sinofage MusicBot", "/link", "1,420", "12", "2h 15m", "Add to Discord", html.EscapeString(metrics.InviteURL)} {
			if !strings.Contains(body, want) {
				t.Fatalf("landing page missing %q", want)
			}
		}
	})

	t.Run("GET invite redirects to Discord OAuth2 URL", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/invite", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
		}
		if loc := rec.Header().Get("Location"); loc != metrics.InviteURL {
			t.Fatalf("Location = %q, want %q", loc, metrics.InviteURL)
		}
	})

	t.Run("GET api stats returns JSON metrics", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		var got statsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal /api/stats: %v", err)
		}
		if got.Servers != 12 || got.ActiveSessions != 3 || got.SongsPlayed != 1420 || got.UptimeSeconds != int64((2*time.Hour+15*time.Minute)/time.Second) {
			t.Fatalf("unexpected /api/stats payload: %+v", got)
		}
	})

	t.Run("HEAD root returns 200 with empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD body len = %d, want 0", rec.Body.Len())
		}
	})

	t.Run("POST root returns 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("GET healthz returns ok", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Body.String() != "ok\n" {
			t.Fatalf("body = %q, want %q", rec.Body.String(), "ok\n")
		}
	})

	t.Run("GET callback routes to callback handler and escapes HTML", func(t *testing.T) {
		callbackCalled = false
		req := httptest.NewRequest(http.MethodGet, "/callback?code=abc&state=xyz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if !callbackCalled {
			t.Fatalf("expected callback handler to be called")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("Referrer-Policy = %q, want no-referrer", rec.Header().Get("Referrer-Policy"))
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
		body := rec.Body.String()
		if strings.Contains(body, "<script>") || !strings.Contains(body, "Alice &lt;script&gt;") {
			t.Fatalf("username was not properly HTML-escaped")
		}
	})

	t.Run("POST callback returns 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/callback", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("unknown path returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/missing", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
	})
}

func TestOAuthWebHandler_RootRedirectPath(t *testing.T) {
	callbackCalled := false
	h := newOAuthWebHandler("", "/", nil, func(w http.ResponseWriter, r *http.Request) {
		callbackCalled = true
		renderCallbackPage(w, http.StatusBadRequest, callbackPageData{
			Success: false,
			Title:   "Spotify Linking Failed",
			Message: "Could not link Spotify: expired",
		})
	})

	// Plain GET / renders landing page instead of failing with missing OAuth state.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if callbackCalled {
		t.Fatalf("plain GET / should render landing page, not invoke callback")
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Discord Music Bot") {
		t.Fatalf("unexpected landing response: status=%d", rec.Code)
	}

	// GET /?code=...&state=... invokes the OAuth callback handler.
	req = httptest.NewRequest(http.MethodGet, "/?code=abc&state=xyz", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !callbackCalled {
		t.Fatalf("GET / with OAuth params should invoke callback")
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Spotify Linking Failed") {
		t.Fatalf("unexpected callback error response: status=%d", rec.Code)
	}

	// GET /invite returns 404 when InviteURL is empty/unavailable, and rejects unsafe URLs.
	req = httptest.NewRequest(http.MethodGet, "/invite", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /invite without InviteURL status = %d, want %d", rec.Code, http.StatusNotFound)
	}

	unsafeHandler := newOAuthWebHandler("", "/callback", func() WebMetrics {
		return WebMetrics{InviteURL: "javascript:alert(1)"}
	}, nil)
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	unsafeHandler.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "Add to Discord") || strings.Contains(rec.Body.String(), "javascript:") {
		t.Fatalf("unsafe InviteURL should be rejected from landing page")
	}
	req = httptest.NewRequest(http.MethodGet, "/invite", nil)
	rec = httptest.NewRecorder()
	unsafeHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /invite with unsafe InviteURL status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestOAuthWebPages_NoContinuousAnimationsOrBackdropBlur(t *testing.T) {
	h := newOAuthWebHandler("Discord Music Bot", "/callback", nil, func(w http.ResponseWriter, r *http.Request) {
		renderCallbackPage(w, http.StatusOK, callbackPageData{
			DeviceName: "Discord Music Bot",
			Success:    true,
			Title:      "Spotify Linked",
			Username:   "Alice",
			Message:    "Connected.",
		})
	})

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "landing", path: "/"},
		{name: "callback", path: "/callback?code=abc&state=xyz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			body := strings.ToLower(rec.Body.String())
			for _, forbidden := range []string{"infinite", "@keyframes", "backdrop-filter", "requestanimationframe", "backdrop-blur"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("%s page contains GPU-draining CSS %q", tc.name, forbidden)
				}
			}
		})
	}
}

type fakeYTLinkFallbackHandler struct {
	allowFallback bool
	servedPath    string
}

func (f *fakeYTLinkFallbackHandler) CanHandleProxyFallback(r *http.Request) bool {
	return f.allowFallback && r.URL.Path == "/_/AccountSettings"
}

func (f *fakeYTLinkFallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.servedPath = r.URL.Path
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("proxied:" + r.URL.Path))
}

func TestOAuthWebHandler_YTLinkFallbackDelegation(t *testing.T) {
	yt := &fakeYTLinkFallbackHandler{allowFallback: true}
	h := newOAuthWebHandlerWithExtras("Discord Music Bot", "/callback", nil, nil, func() http.Handler {
		return yt
	})

	// Explicit /ytlink/... path goes straight to yt handler.
	req := httptest.NewRequest(http.MethodGet, "/ytlink/abc", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || yt.servedPath != "/ytlink/abc" {
		t.Fatalf("explicit /ytlink route = (%d, %q)", rec.Code, yt.servedPath)
	}

	// Unprefixed root-relative fallback delegates when CanHandleProxyFallback returns true.
	req = httptest.NewRequest(http.MethodGet, "/_/AccountSettings", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "proxied:/_/AccountSettings" {
		t.Fatalf("fallback route = (%d, %q)", rec.Code, rec.Body.String())
	}

	// Non-matching path still returns 404.
	req = httptest.NewRequest(http.MethodGet, "/unknown", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", rec.Code)
	}
}
