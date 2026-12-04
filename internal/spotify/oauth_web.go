package spotify

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html web/callback.html
var oauthWebFS embed.FS

var (
	landingPageTmpl  = template.Must(template.ParseFS(oauthWebFS, "web/index.html"))
	callbackPageTmpl = template.Must(template.ParseFS(oauthWebFS, "web/callback.html"))
)

type landingPageData struct {
	DeviceName     string
	Servers        string
	SongsPlayed    string
	ActiveSessions string
	Uptime         string
	InviteURL      string
}

type callbackPageData struct {
	DeviceName string
	Success    bool
	Title      string
	Username   string
	Message    string
}

type statsResponse struct {
	Servers        int   `json:"servers"`
	ActiveSessions int   `json:"active_sessions"`
	SongsPlayed    int64 `json:"songs_played"`
	UptimeSeconds  int64 `json:"uptime_seconds"`
}

func normalizeDeviceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Discord Music Bot"
	}
	return name
}

func normalizeRedirectPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "/"
	}
	if !strings.HasPrefix(path, "/") {
		return "/" + path
	}
	return path
}

func hasOAuthQueryParams(r *http.Request) bool {
	q := r.URL.Query()
	return q.Has("code") || q.Has("state") || q.Has("error")
}

func formatCount(n int64) string {
	if n < 0 {
		n = 0
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func safeDiscordInviteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "https://discord.com/oauth2/authorize?") {
		return ""
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return ""
	}
	return trimmed
}

func formatUptime(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	totalMins := int64(d / time.Minute)
	if totalMins < 1 {
		return "<1m"
	}
	days := totalMins / (60 * 24)
	hours := (totalMins % (60 * 24)) / 60
	mins := totalMins % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}

// newOAuthWebHandler builds the HTTP handler for the public OAuth server.
// It serves a landing page at "/", health checks at "/healthz", live JSON
// metrics at "/api/stats", and the Spotify OAuth callback at redirectPath.
// When redirectPath is "/", requests carrying OAuth query parameters (code,
// state, or error) are routed to onCallback while plain visits render the
// landing page.
func newOAuthWebHandler(deviceName, redirectPath string, getMetrics func() WebMetrics, onCallback http.HandlerFunc) http.Handler {
	return newOAuthWebHandlerWithExtras(deviceName, redirectPath, getMetrics, onCallback, nil)
}

func newOAuthWebHandlerWithExtras(
	deviceName, redirectPath string,
	getMetrics func() WebMetrics,
	onCallback http.HandlerFunc,
	getYTLinkHandler func() http.Handler,
) http.Handler {
	brand := normalizeDeviceName(deviceName)
	cbPath := normalizeRedirectPath(redirectPath)
	readMetrics := func() WebMetrics {
		if getMetrics == nil {
			return WebMetrics{}
		}
		return getMetrics()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ytlink/") || r.URL.Path == "/ytlink" {
			if getYTLinkHandler != nil {
				if h := getYTLinkHandler(); h != nil {
					h.ServeHTTP(w, r)
					return
				}
			}
			http.NotFound(w, r)
			return
		}

		switch r.URL.Path {
		case "/healthz":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("ok\n"))
			}

		case "/api/stats":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			m := readMetrics()
			payload, err := json.Marshal(statsResponse{
				Servers:        max(0, m.Servers),
				ActiveSessions: max(0, m.ActiveSessions),
				SongsPlayed:    max(0, m.SongsPlayed),
				UptimeSeconds:  max(0, int64(m.Uptime/time.Second)),
			})
			if err != nil {
				http.Error(w, "internal server error", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(payload)
			}

		case "/":
			if cbPath == "/" && hasOAuthQueryParams(r) {
				serveOAuthCallback(w, r, onCallback)
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			m := readMetrics()
			renderLandingPage(w, r, landingPageData{
				DeviceName:     brand,
				Servers:        formatCount(int64(m.Servers)),
				SongsPlayed:    formatCount(m.SongsPlayed),
				ActiveSessions: formatCount(int64(m.ActiveSessions)),
				Uptime:         formatUptime(m.Uptime),
				InviteURL:      safeDiscordInviteURL(m.InviteURL),
			})

		case "/invite":
			if cbPath == "/invite" {
				serveOAuthCallback(w, r, onCallback)
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			inviteURL := safeDiscordInviteURL(readMetrics().InviteURL)
			if inviteURL == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, inviteURL, http.StatusFound)

		case cbPath:
			serveOAuthCallback(w, r, onCallback)

		default:
			if getYTLinkHandler != nil {
				if h := getYTLinkHandler(); h != nil {
					if fb, ok := h.(interface{ CanHandleProxyFallback(*http.Request) bool }); ok && fb.CanHandleProxyFallback(r) {
						h.ServeHTTP(w, r)
						return
					}
				}
			}
			http.NotFound(w, r)
		}
	})
}

func serveOAuthCallback(w http.ResponseWriter, r *http.Request, onCallback http.HandlerFunc) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if onCallback == nil {
		http.NotFound(w, r)
		return
	}
	onCallback(w, r)
}

func renderLandingPage(w http.ResponseWriter, r *http.Request, data landingPageData) {
	var buf bytes.Buffer
	if err := landingPageTmpl.Execute(&buf, data); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func renderCallbackPage(w http.ResponseWriter, status int, data callbackPageData) {
	data.DeviceName = normalizeDeviceName(data.DeviceName)
	var buf bytes.Buffer
	if err := callbackPageTmpl.Execute(&buf, data); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
