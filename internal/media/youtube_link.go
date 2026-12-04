package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultYouTubeLinkTTL     = 5 * time.Minute
	maxConcurrentYouTubeLinks = 16
	maxYTProxyHTMLBytes       = 10 * 1024 * 1024
	maxYTProxyBodyBytes       = 32 * 1024 * 1024
	ytLinkRoutingCookieName   = "musicbot_ytlink"
	ytLoginStartHost          = "accounts.google.com"
	ytLoginStartPath          = "/ServiceLogin?service=youtube&continue=https%3A%2F%2Fwww.youtube.com%2F"
)

//go:embed web/ytlink.html
var ytLinkWebFS embed.FS

var ytLinkPageTmpl = template.Must(template.ParseFS(ytLinkWebFS, "web/ytlink.html"))

type ytLinkPageData struct {
	DeviceName string
	Success    bool
	Title      string
	Heading    string
	Account    string
	Message    string
}

// YouTubeLinkConfig configures the temporary HTTPS login reverse-proxy manager for /ytlink.
type YouTubeLinkConfig struct {
	PublicBaseURL string
	DeviceName    string
	LinkTTL       time.Duration
	Store         YouTubeCookieStore
	OnUnlink      func(discordUserID string)
	Log           *slog.Logger
}

// YouTubeLinkSession represents an active single-use /ytlink login session.
type YouTubeLinkSession struct {
	URL       string
	ExpiresAt time.Time
	Done      <-chan struct{}
	Result    func() (accountLabel string, err error)
}

// ImportYouTubeCookiesReader parses a Netscape cookies.txt upload in memory, validates that it contains
// authenticated YouTube session cookies, and saves it into SQLite tied to discordUserID.
func ImportYouTubeCookiesReader(ctx context.Context, store YouTubeCookieStore, discordUserID string, r io.Reader) (int, error) {
	if store == nil {
		return 0, fmt.Errorf("YouTube cookie storage is unavailable")
	}
	if discordUserID == "" {
		return 0, fmt.Errorf("discord user ID is required")
	}
	cookies, err := ParseNetscapeCookies(r)
	if err != nil {
		return 0, err
	}
	if !HasAuthenticatedYouTubeSession(cookies) {
		return 0, fmt.Errorf("cookies file does not contain an authenticated YouTube session (missing SID/SAPISID cookies)")
	}
	if err := store.SaveUserYouTubeCookies(ctx, discordUserID, "Imported Cookies", cookies, time.Now().UTC()); err != nil {
		return 0, err
	}
	return len(cookies), nil
}

type ytCookieKey struct {
	domain string
	path   string
	name   string
}

type ytJarCookie struct {
	cookie   BrowserCookie
	hostOnly bool
}

// ytProxyCookieJar stores upstream cookies per /ytlink session without leaking them to the user's browser.
type ytProxyCookieJar struct {
	mu      sync.Mutex
	entries map[ytCookieKey]ytJarCookie
}

func newYTProxyCookieJar() *ytProxyCookieJar {
	return &ytProxyCookieJar{
		entries: make(map[ytCookieKey]ytJarCookie),
	}
}

func (j *ytProxyCookieJar) Store(reqHost, reqPath string, cookies []*http.Cookie, now time.Time) {
	if len(cookies) == 0 {
		return
	}
	normReqHost := normalizeHostname(reqHost)
	if normReqHost == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}

	j.mu.Lock()
	defer j.mu.Unlock()

	for _, c := range cookies {
		if c == nil {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}

		domain := normReqHost
		hostOnly := true
		if rawDom := strings.TrimSpace(c.Domain); rawDom != "" {
			trimmed := strings.TrimPrefix(strings.ToLower(rawDom), ".")
			if trimmed == "" {
				continue
			}
			// RFC 6265 §5.3 step 6: reject Set-Cookie domains that reqHost does not domain-match.
			if normReqHost != trimmed && !strings.HasSuffix(normReqHost, "."+trimmed) {
				continue
			}
			domain = "." + trimmed
			hostOnly = false
		}

		path := strings.TrimSpace(c.Path)
		if path == "" || !strings.HasPrefix(path, "/") {
			path = defaultCookiePath(reqPath)
		}

		key := ytCookieKey{domain: domain, path: path, name: name}

		var expires float64
		switch {
		case c.MaxAge < 0:
			delete(j.entries, key)
			continue
		case c.MaxAge > 0:
			expires = float64(now.Add(time.Duration(c.MaxAge) * time.Second).Unix())
		case !c.Expires.IsZero():
			if !c.Expires.After(now) {
				delete(j.entries, key)
				continue
			}
			expires = float64(c.Expires.Unix())
		}

		var sameSite string
		switch c.SameSite {
		case http.SameSiteStrictMode:
			sameSite = "Strict"
		case http.SameSiteLaxMode:
			sameSite = "Lax"
		case http.SameSiteNoneMode:
			sameSite = "None"
		}

		j.entries[key] = ytJarCookie{
			hostOnly: hostOnly,
			cookie: BrowserCookie{
				Name:     name,
				Value:    c.Value,
				Domain:   domain,
				Path:     path,
				Expires:  expires,
				HTTPOnly: c.HttpOnly,
				Secure:   c.Secure,
				SameSite: sameSite,
			},
		}
	}
}

func (j *ytProxyCookieJar) CookieHeader(targetHost, targetPath string, now time.Time) string {
	normHost := normalizeHostname(targetHost)
	if normHost == "" {
		return ""
	}
	if targetPath == "" || !strings.HasPrefix(targetPath, "/") {
		targetPath = "/"
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowUnix := float64(now.Unix())

	j.mu.Lock()
	var matched []ytJarCookie
	for key, entry := range j.entries {
		if entry.cookie.Expires > 0 && entry.cookie.Expires <= nowUnix {
			delete(j.entries, key)
			continue
		}
		if entry.hostOnly {
			if normHost != entry.cookie.Domain {
				continue
			}
		} else if !cookieDomainMatchesHost(entry.cookie.Domain, normHost) {
			continue
		}
		if !cookiePathMatches(entry.cookie.Path, targetPath) {
			continue
		}
		matched = append(matched, entry)
	}
	j.mu.Unlock()

	if len(matched) == 0 {
		return ""
	}

	// RFC 6265 §5.4: longer cookie paths take precedence.
	sort.Slice(matched, func(i, k int) bool {
		if len(matched[i].cookie.Path) != len(matched[k].cookie.Path) {
			return len(matched[i].cookie.Path) > len(matched[k].cookie.Path)
		}
		return matched[i].cookie.Name < matched[k].cookie.Name
	})

	parts := make([]string, 0, len(matched))
	for _, entry := range matched {
		name := sanitizeCookieLineToken(entry.cookie.Name)
		if name == "" {
			continue
		}
		parts = append(parts, name+"="+sanitizeCookieLineToken(entry.cookie.Value))
	}
	return strings.Join(parts, "; ")
}

func (j *ytProxyCookieJar) All() []BrowserCookie {
	j.mu.Lock()
	out := make([]BrowserCookie, 0, len(j.entries))
	for _, entry := range j.entries {
		out = append(out, entry.cookie)
	}
	j.mu.Unlock()

	sort.Slice(out, func(i, k int) bool {
		if out[i].Domain != out[k].Domain {
			return out[i].Domain < out[k].Domain
		}
		if out[i].Path != out[k].Path {
			return out[i].Path < out[k].Path
		}
		return out[i].Name < out[k].Name
	})
	return out
}

func defaultCookiePath(reqPath string) string {
	if reqPath == "" || reqPath[0] != '/' {
		return "/"
	}
	idx := strings.LastIndexByte(reqPath, '/')
	if idx <= 0 {
		return "/"
	}
	return reqPath[:idx]
}

func cookiePathMatches(cookiePath, reqPath string) bool {
	if cookiePath == "" {
		cookiePath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		if strings.HasSuffix(cookiePath, "/") {
			return true
		}
		return reqPath[len(cookiePath)] == '/'
	}
	return false
}

type activeYTLink struct {
	token     string
	userID    string
	url       string
	expiresAt time.Time
	jar       *ytProxyCookieJar
	ctx       context.Context
	cancel    context.CancelFunc

	done      chan struct{}
	closeOnce sync.Once

	completeMu sync.Mutex
	completed  bool

	passiveMu          sync.Mutex
	passiveInFlight    bool
	lastPassiveAttempt time.Time

	mu           sync.Mutex
	accountLabel string
	err          error
}

func (l *activeYTLink) beginPassiveAttempt(cooldown time.Duration) bool {
	l.passiveMu.Lock()
	defer l.passiveMu.Unlock()
	if l.passiveInFlight {
		return false
	}
	if !l.lastPassiveAttempt.IsZero() && time.Since(l.lastPassiveAttempt) < cooldown {
		return false
	}
	l.passiveInFlight = true
	l.lastPassiveAttempt = time.Now()
	return true
}

func (l *activeYTLink) endPassiveAttempt() {
	l.passiveMu.Lock()
	l.passiveInFlight = false
	l.passiveMu.Unlock()
}

func (l *activeYTLink) finish(accountLabel string, err error) {
	l.finishWithCancel(accountLabel, err, true)
}

func (l *activeYTLink) finishWithCancel(accountLabel string, err error, cancelCtx bool) {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.accountLabel = accountLabel
		l.err = err
		l.mu.Unlock()

		if cancelCtx && l.cancel != nil {
			l.cancel()
		}
		close(l.done)
	})
}

func (l *activeYTLink) result() (string, error) {
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accountLabel, l.err
}

// YouTubeLinkManager serves temporary single-use HTTPS reverse-proxy login sessions for /ytlink
// directly to the user's browser and persists captured YouTube cookies in SQLite.
type YouTubeLinkManager struct {
	cfg               YouTubeLinkConfig
	log               *slog.Logger
	upstreamTransport http.RoundTripper

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu      sync.Mutex
	byToken map[string]*activeYTLink
	byUser  map[string]*activeYTLink
}

// NewYouTubeLinkManager constructs a YouTubeLinkManager for proxied /ytlink login sessions.
func NewYouTubeLinkManager(cfg YouTubeLinkConfig) *YouTubeLinkManager {
	if strings.TrimSpace(cfg.DeviceName) == "" {
		cfg.DeviceName = "Discord Music Bot"
	}
	if cfg.LinkTTL <= 0 {
		cfg.LinkTTL = defaultYouTubeLinkTTL
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &YouTubeLinkManager{
		cfg:               cfg,
		log:               log.With("component", "youtube-link"),
		upstreamTransport: transport,
		rootCtx:           rootCtx,
		rootCancel:        rootCancel,
		byToken:           make(map[string]*activeYTLink),
		byUser:            make(map[string]*activeYTLink),
	}
}

// LinkStatus reports whether discordUserID has linked YouTube cookies in SQLite or a pending /ytlink session.
func (m *YouTubeLinkManager) LinkStatus(ctx context.Context, discordUserID string) (linked bool, accountLabel string, pending bool, err error) {
	if m.cfg.Store != nil {
		linked, accountLabel, _, err = m.cfg.Store.UserYouTubeLinkStatus(ctx, discordUserID)
		if err != nil {
			return false, "", false, err
		}
	}
	m.mu.Lock()
	active := m.byUser[discordUserID]
	pending = active != nil && !active.isCompleted() && time.Now().Before(active.expiresAt)
	m.mu.Unlock()
	return linked, accountLabel, pending, nil
}

// StartLink starts (or reuses) a single-use proxied HTTPS login session for discordUserID.
func (m *YouTubeLinkManager) StartLink(_ context.Context, discordUserID string) (*YouTubeLinkSession, error) {
	userID := strings.TrimSpace(discordUserID)
	if userID == "" {
		return nil, fmt.Errorf("discord user ID is required")
	}
	if m.cfg.Store == nil {
		return nil, fmt.Errorf("YouTube cookie storage is unavailable")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(m.cfg.PublicBaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("PUBLIC_BASE_URL (or SPOTIFY_REDIRECT_URI) is not configured")
	}

	m.mu.Lock()
	if existing := m.byUser[userID]; existing != nil {
		if !existing.isCompleted() && time.Now().Before(existing.expiresAt) {
			m.mu.Unlock()
			return &YouTubeLinkSession{
				URL:       existing.url,
				ExpiresAt: existing.expiresAt,
				Done:      existing.done,
				Result:    existing.result,
			}, nil
		}
	}
	stale := m.removeUserLinksLocked(userID)
	m.mu.Unlock()
	for _, l := range stale {
		l.finish("", fmt.Errorf("YouTube login link expired"))
		if l.cancel != nil {
			l.cancel()
		}
	}
	m.mu.Lock()
	if len(m.byToken) >= maxConcurrentYouTubeLinks {
		m.mu.Unlock()
		return nil, fmt.Errorf("too many active YouTube login sessions right now; please try again in a minute")
	}
	m.mu.Unlock()

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("generate ytlink token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	expiresAt := time.Now().Add(m.cfg.LinkTTL)
	linkCtx, cancel := context.WithDeadline(m.rootCtx, expiresAt)

	link := &activeYTLink{
		token:     token,
		userID:    userID,
		url:       baseURL + "/ytlink/" + token,
		expiresAt: expiresAt,
		jar:       newYTProxyCookieJar(),
		ctx:       linkCtx,
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	m.mu.Lock()
	if len(m.byToken) >= maxConcurrentYouTubeLinks {
		m.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("too many active YouTube login sessions right now; please try again in a minute")
	}
	m.byToken[token] = link
	m.byUser[userID] = link
	m.mu.Unlock()

	go m.watchExpiry(link)

	m.log.Info("started proxied YouTube link session", slog.String("discord_user_id", userID))
	return &YouTubeLinkSession{
		URL:       link.url,
		ExpiresAt: link.expiresAt,
		Done:      link.done,
		Result:    link.result,
	}, nil
}

func (m *YouTubeLinkManager) watchExpiry(l *activeYTLink) {
	<-l.ctx.Done()
	m.mu.Lock()
	m.removeLinkLocked(l)
	m.mu.Unlock()

	if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
		l.finish("", fmt.Errorf("YouTube login link expired; run /ytlink to generate a new link"))
	} else {
		l.finish("", l.ctx.Err())
	}
}

// ImportCookiesFile parses an uploaded Netscape cookies.txt in memory and saves it to SQLite.
func (m *YouTubeLinkManager) ImportCookiesFile(ctx context.Context, discordUserID string, r io.Reader) (int, error) {
	count, err := ImportYouTubeCookiesReader(ctx, m.cfg.Store, discordUserID, r)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	pending := m.byUser[discordUserID]
	m.removeLinkLocked(pending)
	m.mu.Unlock()
	if pending != nil {
		pending.finish("Imported Cookies", nil)
	}
	return count, nil
}

// Unlink cancels any pending /ytlink session, deletes the user's SQLite cookies, and notifies callbacks.
func (m *YouTubeLinkManager) Unlink(ctx context.Context, discordUserID string) error {
	userID := strings.TrimSpace(discordUserID)
	if userID == "" {
		return fmt.Errorf("discord user ID is required")
	}
	m.mu.Lock()
	removed := m.removeUserLinksLocked(userID)
	m.mu.Unlock()
	for _, l := range removed {
		l.finish("", context.Canceled)
		if l.cancel != nil {
			l.cancel()
		}
	}
	if m.cfg.Store != nil {
		if err := m.cfg.Store.DeleteUserYouTubeCookies(ctx, userID); err != nil {
			return err
		}
	}
	if m.cfg.OnUnlink != nil {
		m.cfg.OnUnlink(userID)
	}
	return nil
}

// Close cancels all active /ytlink proxy sessions.
func (m *YouTubeLinkManager) Close() error {
	m.rootCancel()
	m.mu.Lock()
	links := make([]*activeYTLink, 0, len(m.byToken))
	for _, l := range m.byToken {
		links = append(links, l)
	}
	clear(m.byToken)
	clear(m.byUser)
	m.mu.Unlock()

	for _, l := range links {
		l.finish("", context.Canceled)
	}
	return nil
}

func (m *YouTubeLinkManager) removeLinkLocked(l *activeYTLink) {
	if l == nil {
		return
	}
	if cur, ok := m.byToken[l.token]; ok && cur == l {
		delete(m.byToken, l.token)
	}
	if cur, ok := m.byUser[l.userID]; ok && cur == l {
		delete(m.byUser, l.userID)
	}
}

func (m *YouTubeLinkManager) removeUserLinksLocked(userID string) []*activeYTLink {
	var removed []*activeYTLink
	if l := m.byUser[userID]; l != nil {
		m.removeLinkLocked(l)
		removed = append(removed, l)
	}
	for tok, l := range m.byToken {
		if l.userID == userID {
			delete(m.byToken, tok)
			removed = append(removed, l)
		}
	}
	return removed
}

func (m *YouTubeLinkManager) lookupToken(token string) *activeYTLink {
	if token == "" {
		return nil
	}
	m.mu.Lock()
	l := m.byToken[token]
	m.mu.Unlock()
	if l == nil || time.Now().After(l.expiresAt) {
		return nil
	}
	return l
}

// CanHandleProxyFallback reports whether r is a root-relative subresource or AJAX request
// belonging to an active /ytlink proxy session (via Referer or routing cookie).
func (m *YouTubeLinkManager) CanHandleProxyFallback(r *http.Request) bool {
	if m == nil || r == nil {
		return false
	}
	_, _, ok := m.resolveProxyFallback(r)
	return ok
}

func (m *YouTubeLinkManager) resolveProxyFallback(r *http.Request) (*activeYTLink, string, bool) {
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		if refURL, err := url.Parse(ref); err == nil {
			if tok, host, _, ok := parseYTProxyPath(refURL.Path); ok {
				if link := m.lookupToken(tok); link != nil {
					if normHost, allowed := isAllowedYTLoginProxyHost(host); allowed {
						return link, normHost, true
					}
				}
			}
		}
	}
	if c, err := r.Cookie(ytLinkRoutingCookieName); err == nil {
		tok, host, ok := strings.Cut(strings.TrimSpace(c.Value), "|")
		if ok {
			if link := m.lookupToken(tok); link != nil {
				if normHost, allowed := isAllowedYTLoginProxyHost(host); allowed {
					return link, normHost, true
				}
			}
		}
	}
	return nil, "", false
}

func parseYTProxyPath(p string) (token, host, upstreamPath string, ok bool) {
	if !strings.HasPrefix(p, "/ytlink/") {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(p, "/ytlink/")
	idx := strings.Index(rest, "/p/")
	if idx <= 0 {
		return "", "", "", false
	}
	token = rest[:idx]
	if strings.Contains(token, "/") {
		return "", "", "", false
	}
	after := rest[idx+len("/p/"):]
	if after == "" {
		return "", "", "", false
	}
	if slash := strings.IndexByte(after, '/'); slash >= 0 {
		host = after[:slash]
		upstreamPath = after[slash:]
	} else {
		host = after
		upstreamPath = "/"
	}
	if upstreamPath == "" {
		upstreamPath = "/"
	}
	return token, host, upstreamPath, host != ""
}

// ServeHTTP handles `/ytlink/<token>` entrypoints, `/ytlink/<token>/p/<host>/...` proxied requests,
// and root-relative fallback requests when associated with an active /ytlink session.
func (m *YouTubeLinkManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/ytlink/") {
		if token, targetHost, upstreamPath, ok := parseYTProxyPath(r.URL.Path); ok {
			link := m.lookupToken(token)
			if link == nil {
				m.renderStatusPage(w, http.StatusGone, ytLinkPageData{
					DeviceName: m.cfg.DeviceName,
					Success:    false,
					Title:      "YouTube Link Expired",
					Heading:    "YouTube Link Expired",
					Message:    "This YouTube login link has expired or already been used.",
				})
				return
			}
			normHost, allowed := isAllowedYTLoginProxyHost(targetHost)
			if !allowed {
				http.Error(w, "forbidden proxy target", http.StatusForbidden)
				return
			}
			m.proxyRequest(w, r, link, normHost, upstreamPath)
			return
		}

		token := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ytlink/"), "/")
		if token == "" || strings.Contains(token, "/") {
			http.NotFound(w, r)
			return
		}
		m.handleEntry(w, r, token)
		return
	}

	if r.URL.Path == "/ytlink" {
		http.NotFound(w, r)
		return
	}

	if link, normHost, ok := m.resolveProxyFallback(r); ok {
		upstreamPath := r.URL.Path
		if upstreamPath == "" {
			upstreamPath = "/"
		}
		m.proxyRequest(w, r, link, normHost, upstreamPath)
		return
	}

	http.NotFound(w, r)
}

func (m *YouTubeLinkManager) handleEntry(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	link := m.lookupToken(token)
	if link == nil {
		m.renderStatusPage(w, http.StatusGone, ytLinkPageData{
			DeviceName: m.cfg.DeviceName,
			Success:    false,
			Title:      "YouTube Link Expired",
			Heading:    "YouTube Link Expired",
			Message:    "This YouTube login link has expired or already been used.",
		})
		return
	}
	if link.isCompleted() {
		if r.Method == http.MethodGet {
			m.renderCompletedAndConsume(w, r, link)
		} else {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		}
		return
	}

	m.setRoutingCookie(w, r, link, ytLoginStartHost)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	http.Redirect(w, r, "/ytlink/"+link.token+"/p/"+ytLoginStartHost+ytLoginStartPath, http.StatusFound)
}

func (m *YouTubeLinkManager) setRoutingCookie(w http.ResponseWriter, r *http.Request, link *activeYTLink, host string) {
	maxAge := int(time.Until(link.expiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     ytLinkRoutingCookieName,
		Value:    link.token + "|" + host,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   m.isSecureRequest(r),
	})
}

func (m *YouTubeLinkManager) clearRoutingCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     ytLinkRoutingCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   m.isSecureRequest(r),
	})
}

func (m *YouTubeLinkManager) isSecureRequest(r *http.Request) bool {
	if r != nil {
		if r.TLS != nil {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.cfg.PublicBaseURL)), "https://")
}

func (m *YouTubeLinkManager) proxyOriginForRequest(r *http.Request) string {
	if pub, err := url.Parse(strings.TrimSpace(m.cfg.PublicBaseURL)); err == nil && pub.Scheme != "" && pub.Host != "" {
		return strings.ToLower(pub.Scheme) + "://" + pub.Host
	}
	if r != nil {
		reqHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
		if reqHost == "" {
			reqHost = strings.TrimSpace(r.Host)
		}
		if reqHost != "" {
			scheme := "http"
			if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
				scheme = "https"
			}
			return scheme + "://" + reqHost
		}
	}
	return ""
}

func (m *YouTubeLinkManager) proxyRequest(w http.ResponseWriter, r *http.Request, link *activeYTLink, targetHost, upstreamPath string) {
	upstreamURL := &url.URL{
		Scheme:   "https",
		Host:     targetHost,
		Path:     upstreamPath,
		RawQuery: r.URL.RawQuery,
	}
	if escaped := r.URL.EscapedPath(); escaped != "" {
		if _, _, ep, ok := parseYTProxyPath(escaped); ok {
			upstreamURL.RawPath = ep
		}
	}

	var reqBody io.Reader
	var contentLength int64 = -1
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxYTProxyBodyBytes+1))
		if err != nil {
			http.Error(w, "failed reading request body", http.StatusBadRequest)
			return
		}
		if int64(len(bodyBytes)) > maxYTProxyBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if len(bodyBytes) > 0 && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
			bodyBytes = unproxyFormBody(bodyBytes, link.token)
		}
		reqBody = bytes.NewReader(bodyBytes)
		contentLength = int64(len(bodyBytes))
	}

	reqCtx, cancel := context.WithTimeout(link.ctx, 30*time.Second)
	defer cancel()

	secFetchDest := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")))
	isDocGET := r.Method == http.MethodGet && (secFetchDest == "" || secFetchDest == "document")

	if link.isCompleted() {
		if isDocGET {
			m.renderCompletedAndConsume(w, r, link)
			return
		}
		http.Error(w, "YouTube link session already completed", http.StatusGone)
		return
	}

	upReq, err := http.NewRequestWithContext(reqCtx, r.Method, upstreamURL.String(), reqBody)
	if err != nil {
		http.Error(w, "invalid upstream request", http.StatusBadRequest)
		return
	}
	if contentLength >= 0 {
		upReq.ContentLength = contentLength
	}
	upReq.Host = targetHost

	copySanitizedRequestHeaders(upReq.Header, r.Header, targetHost, link.token)
	if cookieHdr := link.jar.CookieHeader(targetHost, upstreamPath, time.Now()); cookieHdr != "" {
		upReq.Header.Set("Cookie", cookieHdr)
	}

	client := &http.Client{
		Transport: m.upstreamTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Do(upReq)
	if err != nil {
		m.log.Debug("ytlink upstream request failed", slog.String("host", targetHost), slog.Any("err", err))
		http.Error(w, "upstream login service unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	link.jar.Store(targetHost, upstreamPath, resp.Cookies(), time.Now())

	// Update routing cookie to track the latest active upstream host for subresource fallbacks.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		m.setRoutingCookie(w, r, link, targetHost)
	}

	// Rewrite 3xx redirect Location headers before sending to browser.
	rewrittenLocation := ""
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := strings.TrimSpace(resp.Header.Get("Location")); loc != "" {
			parsedLoc, err := upstreamURL.Parse(loc)
			if err != nil || !strings.EqualFold(parsedLoc.Scheme, "https") {
				http.Error(w, "forbidden redirect target", http.StatusForbidden)
				return
			}
			locHost, allowed := isAllowedYTLoginProxyHost(parsedLoc.Host)
			if !allowed {
				http.Error(w, "forbidden redirect host", http.StatusForbidden)
				return
			}
			m.setRoutingCookie(w, r, link, locHost)
			rewrittenLocation = buildProxyURL(link.token, locHost, parsedLoc)
		}
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isHTML := strings.Contains(contentType, "text/html")
	isJSONResponse := strings.Contains(contentType, "json") ||
		(strings.Contains(contentType, "text/plain") && strings.Contains(strings.ToLower(upstreamPath), "batchexecute"))

	// Check if signed-in YouTube finished loading on a top-level HTML document GET.
	if isDocGET && isHTML && isYTCompletionHost(targetHost) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		filtered := FilterYouTubeCookies(link.jar.All(), time.Now())
		if hasAuthenticatedYouTubeDomainSession(filtered) {
			bodySample, readErr := io.ReadAll(io.LimitReader(resp.Body, maxYTProxyHTMLBytes+1))
			if m.tryCompleteLink(w, r, link, filtered, bodySample, true) {
				return
			}
			if readErr == nil || errors.Is(readErr, io.EOF) {
				resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(bodySample), resp.Body))
			}
		}
	}

	// If the session jar now holds authenticated .google.com cookies without .youtube.com cookies
	// (e.g. after a Google CheckCookie/batchexecute step whose client-side JS may navigate away),
	// follow YouTube's passive SetSID flow server-side using the same jar and save immediately.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && (isHTML || isJSONResponse) {
		allCookies := link.jar.All()
		if hasAuthenticatedGoogleSession(allCookies) && !hasAuthenticatedYouTubeDomainSession(allCookies) {
			if link.beginPassiveAttempt(15 * time.Second) {
				ytCookies, label, ok := m.fetchYouTubeCookiesServerSide(reqCtx, link, client, r.Header)
				link.endPassiveAttempt()
				if ok {
					if m.tryCompleteLink(w, r, link, ytCookies, []byte(label), isDocGET && isHTML) && isDocGET && isHTML {
						return
					}
				}
			}
		}
	}

	copySanitizedResponseHeaders(w.Header(), resp.Header)
	if rewrittenLocation != "" {
		w.Header().Set("Location", rewrittenLocation)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")

	if isHTML && r.Method != http.MethodHead {
		rawHTML, err := io.ReadAll(io.LimitReader(resp.Body, maxYTProxyHTMLBytes+1))
		if err != nil {
			http.Error(w, "failed reading upstream response", http.StatusBadGateway)
			return
		}
		if int64(len(rawHTML)) > maxYTProxyHTMLBytes {
			rawHTML = rawHTML[:maxYTProxyHTMLBytes]
		}
		rewritten := rewriteProxiedHTML(rawHTML, link.token, targetHost, upstreamPath)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rewritten)
		return
	}

	if isJSONResponse && r.Method != http.MethodHead {
		rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxYTProxyHTMLBytes+1))
		if err != nil {
			http.Error(w, "failed reading upstream response", http.StatusBadGateway)
			return
		}
		if int64(len(rawBody)) > maxYTProxyHTMLBytes {
			rawBody = rawBody[:maxYTProxyHTMLBytes]
		}
		rewritten := rewriteProxiedJSON(rawBody, m.proxyOriginForRequest(r), link.token)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rewritten)
		return
	}

	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxYTProxyBodyBytes))
	}
}

func (l *activeYTLink) isCompleted() bool {
	l.completeMu.Lock()
	defer l.completeMu.Unlock()
	return l.completed
}

func (m *YouTubeLinkManager) renderCompletedAndConsume(w http.ResponseWriter, r *http.Request, link *activeYTLink) {
	link.mu.Lock()
	label := link.accountLabel
	link.mu.Unlock()
	if label == "" {
		label = "YouTube Account"
	}

	m.mu.Lock()
	m.removeLinkLocked(link)
	m.mu.Unlock()
	if link.cancel != nil {
		link.cancel()
	}

	m.clearRoutingCookie(w, r)
	m.renderStatusPage(w, http.StatusOK, ytLinkPageData{
		DeviceName: m.cfg.DeviceName,
		Success:    true,
		Title:      "YouTube Linked",
		Heading:    "YouTube Linked",
		Account:    label,
		Message:    "Your YouTube session cookies have been captured and saved to your Discord account.",
	})
}

func (m *YouTubeLinkManager) tryCompleteLink(
	w http.ResponseWriter,
	r *http.Request,
	link *activeYTLink,
	filtered []BrowserCookie,
	htmlBody []byte,
	renderAndConsume bool,
) bool {
	link.completeMu.Lock()
	if link.completed {
		link.completeMu.Unlock()
		return false
	}
	link.completed = true
	link.completeMu.Unlock()

	label := extractYouTubeAccountLabel(htmlBody)
	if label == "YouTube Account" && len(htmlBody) > 0 && !bytes.Contains(htmlBody, []byte("<")) {
		if s := strings.TrimSpace(string(htmlBody)); s != "" {
			label = s
		}
	}
	saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
	saveErr := m.cfg.Store.SaveUserYouTubeCookies(saveCtx, link.userID, label, filtered, time.Now().UTC())
	saveCancel()
	if saveErr != nil {
		link.completeMu.Lock()
		link.completed = false
		link.completeMu.Unlock()
		m.log.Warn("failed saving captured YouTube cookies to SQLite", slog.String("discord_user_id", link.userID), slog.Any("err", saveErr))
		return false
	}

	m.log.Info(
		"captured and stored YouTube cookies in SQLite via HTTPS proxy",
		slog.String("discord_user_id", link.userID),
		slog.String("account_label", label),
		slog.Int("cookie_count", len(filtered)),
	)

	if renderAndConsume {
		m.mu.Lock()
		m.removeLinkLocked(link)
		m.mu.Unlock()

		m.clearRoutingCookie(w, r)
		m.renderStatusPage(w, http.StatusOK, ytLinkPageData{
			DeviceName: m.cfg.DeviceName,
			Success:    true,
			Title:      "YouTube Linked",
			Heading:    "YouTube Linked",
			Account:    label,
			Message:    "Your YouTube session cookies have been captured and saved to your Discord account.",
		})
		link.finish(label, nil)
	} else {
		m.mu.Lock()
		if cur, ok := m.byUser[link.userID]; ok && cur == link {
			delete(m.byUser, link.userID)
		}
		m.mu.Unlock()
		link.finishWithCancel(label, nil, false)
	}
	return true
}

func (m *YouTubeLinkManager) fetchYouTubeCookiesServerSide(ctx context.Context, link *activeYTLink, client *http.Client, browserHeaders http.Header) ([]BrowserCookie, string, bool) {
	curURL, _ := url.Parse("https://accounts.google.com/ServiceLogin?service=youtube&passive=true&continue=" + url.QueryEscape("https://www.youtube.com/signin?action_handle_signin=true"))
	var lastHTML []byte
	for hop := 0; hop < 8 && curURL != nil; hop++ {
		if !strings.EqualFold(curURL.Scheme, "https") {
			break
		}
		normHost, allowed := isAllowedYTLoginProxyHost(curURL.Host)
		if !allowed {
			break
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, curURL.String(), nil)
		if err != nil {
			break
		}
		req.Host = normHost
		if ua := strings.TrimSpace(browserHeaders.Get("User-Agent")); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		if al := strings.TrimSpace(browserHeaders.Get("Accept-Language")); al != "" {
			req.Header.Set("Accept-Language", al)
		}
		if cookieHdr := link.jar.CookieHeader(normHost, curURL.Path, time.Now()); cookieHdr != "" {
			req.Header.Set("Cookie", cookieHdr)
		}
		resp, err := client.Do(req)
		if err != nil {
			break
		}
		link.jar.Store(normHost, curURL.Path, resp.Cookies(), time.Now())
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_ = resp.Body.Close()
			if loc == "" {
				break
			}
			nextURL, err := curURL.Parse(loc)
			if err != nil {
				break
			}
			curURL = nextURL
			continue
		}
		if isYTCompletionHost(normHost) && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			lastHTML, _ = io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		}
		_ = resp.Body.Close()
		break
	}

	filtered := FilterYouTubeCookies(link.jar.All(), time.Now())
	if !hasAuthenticatedYouTubeDomainSession(filtered) {
		return nil, "", false
	}
	return filtered, extractYouTubeAccountLabel(lastHTML), true
}

func hasAuthenticatedGoogleSession(cookies []BrowserCookie) bool {
	return hasAuthCookiePairForDomain(cookies, func(d string) bool {
		return d == "google.com" || strings.HasSuffix(d, ".google.com")
	})
}

func hasAuthenticatedYouTubeDomainSession(cookies []BrowserCookie) bool {
	return hasAuthCookiePairForDomain(cookies, func(d string) bool {
		return d == "youtube.com" || strings.HasSuffix(d, ".youtube.com")
	})
}

func hasAuthCookiePairForDomain(cookies []BrowserCookie, matchDomain func(string) bool) bool {
	var hasSID, hasSAPISID bool
	for _, c := range cookies {
		if strings.TrimSpace(c.Value) == "" {
			continue
		}
		d := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(c.Domain)), ".")
		if !matchDomain(d) {
			continue
		}
		switch strings.TrimSpace(c.Name) {
		case "SID", "__Secure-3PSID", "__Secure-1PSID":
			hasSID = true
		case "SAPISID", "__Secure-3PAPISID", "__Secure-1PAPISID", "LOGIN_INFO":
			hasSAPISID = true
		}
	}
	return hasSID && hasSAPISID
}

func (m *YouTubeLinkManager) renderStatusPage(w http.ResponseWriter, statusCode int, data ytLinkPageData) {
	var buf bytes.Buffer
	if err := ytLinkPageTmpl.Execute(&buf, data); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_, _ = w.Write(buf.Bytes())
}

// isAllowedYTLoginProxyHost enforces a strict HTTPS-only SSRF allowlist for YouTube/Google login hosts.
func isAllowedYTLoginProxyHost(rawHost string) (string, bool) {
	h := strings.TrimSpace(rawHost)
	if h == "" || strings.ContainsAny(h, " \t\r\n/@\\?#") {
		return "", false
	}
	if strings.Contains(h, ":") {
		hostPart, portPart, err := net.SplitHostPort(h)
		if err != nil || portPart != "443" {
			return "", false
		}
		h = hostPart
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return "", false
	}
	if net.ParseIP(h) != nil {
		return "", false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return "", false
	}

	switch {
	case h == "youtube.com" || strings.HasSuffix(h, ".youtube.com"):
		return h, true
	case h == "google.com" || strings.HasSuffix(h, ".google.com"):
		return h, true
	case strings.HasSuffix(h, ".googleapis.com"):
		return h, true
	case strings.HasSuffix(h, ".gstatic.com"):
		return h, true
	case strings.HasSuffix(h, ".googleusercontent.com"):
		return h, true
	case strings.HasSuffix(h, ".ggpht.com"):
		return h, true
	case strings.HasSuffix(h, ".ytimg.com"):
		return h, true
	default:
		return "", false
	}
}

func isYTCompletionHost(host string) bool {
	h := normalizeHostname(host)
	return (h == "youtube.com" || strings.HasSuffix(h, ".youtube.com")) &&
		h != "accounts.youtube.com" &&
		h != "consent.youtube.com"
}

func normalizeHostname(host string) string {
	h := strings.TrimSpace(host)
	if strings.Contains(h, ":") {
		if splitHost, _, err := net.SplitHostPort(h); err == nil {
			h = splitHost
		}
	}
	return strings.ToLower(strings.TrimSpace(h))
}

func buildProxyURL(token, host string, u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	var b strings.Builder
	b.WriteString("/ytlink/")
	b.WriteString(token)
	b.WriteString("/p/")
	b.WriteString(host)
	b.WriteString(p)
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(u.EscapedFragment())
	}
	return b.String()
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailers":            true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Proxy-Connection":    true,
}

func copySanitizedRequestHeaders(dst, src http.Header, targetHost, token string) {
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if hopByHopHeaders[canon] {
			continue
		}
		switch canon {
		case "Host", "Cookie", "Accept-Encoding", "Content-Length", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded":
			continue
		case "Origin":
			dst.Set("Origin", "https://"+targetHost)
		case "Referer":
			if len(vals) > 0 {
				if rewritten := rewriteRefererHeader(vals[0], token, targetHost); rewritten != "" {
					dst.Set("Referer", rewritten)
				}
			}
		default:
			for _, v := range vals {
				dst.Add(canon, v)
			}
		}
	}
}

func rewriteRefererHeader(rawRef, token, fallbackHost string) string {
	u, err := url.Parse(strings.TrimSpace(rawRef))
	if err != nil {
		return ""
	}
	if tok, refHost, refPath, ok := parseYTProxyPath(u.Path); ok && tok == token {
		if normHost, allowed := isAllowedYTLoginProxyHost(refHost); allowed {
			out := "https://" + normHost + refPath
			if u.RawQuery != "" {
				out += "?" + u.RawQuery
			}
			return out
		}
	}
	return "https://" + fallbackHost + "/"
}

var strippedResponseHeaders = map[string]bool{
	"Set-Cookie":                          true,
	"Content-Length":                      true,
	"Content-Encoding":                    true,
	"Content-Security-Policy":             true,
	"Content-Security-Policy-Report-Only": true,
	"X-Frame-Options":                     true,
	"Strict-Transport-Security":           true,
	"Cross-Origin-Opener-Policy":          true,
	"Cross-Origin-Embedder-Policy":        true,
	"Cross-Origin-Resource-Policy":        true,
	"Clear-Site-Data":                     true,
	"Public-Key-Pins":                     true,
	"Alt-Svc":                             true,
	"Report-To":                           true,
	"Reporting-Endpoints":                 true,
	"Nel":                                 true,
	"Accept-Ch":                           true,
	"Critical-Ch":                         true,
}

func copySanitizedResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if hopByHopHeaders[canon] || strippedResponseHeaders[canon] {
			continue
		}
		for _, v := range vals {
			dst.Add(canon, v)
		}
	}
}

func unproxyFormBody(body []byte, token string) []byte {
	marker := "/ytlink/" + token + "/p/"
	if !bytes.Contains(body, []byte(marker)) && !bytes.Contains(body, []byte(url.QueryEscape(marker))) {
		return body
	}
	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return body
	}
	changed := false
	for k, list := range vals {
		for i, v := range list {
			if unproxied, ok := unproxyURLString(v, token); ok {
				list[i] = unproxied
				changed = true
			}
		}
		vals[k] = list
	}
	if !changed {
		return body
	}
	return []byte(vals.Encode())
}

func unproxyURLString(raw, token string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw, false
	}
	tok, host, upPath, ok := parseYTProxyPath(u.Path)
	if !ok || tok != token {
		return raw, false
	}
	normHost, allowed := isAllowedYTLoginProxyHost(host)
	if !allowed {
		return raw, false
	}
	out := "https://" + normHost + upPath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + u.EscapedFragment()
	}
	return out, true
}

var (
	htmlAttrRegex       = regexp.MustCompile(`(?i)(\b(?:href|src|action|formaction|poster|data-src)\s*=\s*)(?:"([^"]*)"|'([^']*)')`)
	metaCSPRefreshRegex = regexp.MustCompile(`(?is)<meta\b[^>]*http-equiv\s*=\s*["']?\s*(?:content-security-policy(?:-report-only)?|refresh)\s*["']?[^>]*>`)
	metaRefreshURLRegex = regexp.MustCompile(`(?i)(content\s*=\s*["'][^"']*?\burl\s*=\s*)([^"'\s>]+)`)
	headOpenTagRegex    = regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>`)
	ytHandleRegex         = regexp.MustCompile(`"(?:channelHandle|handle)"\s*:\s*"(@[^"\\]{1,64})"`)
	ytCanonURLRegex       = regexp.MustCompile(`"canonicalBaseUrl"\s*:\s*"/(@[^"\\]{1,64})"`)
	scriptOriginPlainRe   = regexp.MustCompile(`(^|[\s"'` + "`" + `\[(,])https://([a-zA-Z0-9.-]+(?::443)?)(/|\z|["'` + "`" + `\s?#,)\]])`)
	scriptOriginSlashRe   = regexp.MustCompile(`(^|[\s"'` + "`" + `\[(,])https:\\/\\/([a-zA-Z0-9.-]+(?::443)?)(\\/|\z|["'` + "`" + `\s?#,)\]])`)
	scriptOriginUnicodeRe = regexp.MustCompile(`(?i)(^|[\s"'` + "`" + `\[(,])https:\\u002f\\u002f([a-zA-Z0-9.-]+(?::443)?)(\\u002f|\z|["'` + "`" + `\s?#,)\]])`)
)

func rewriteProxiedJSON(raw []byte, proxyOrigin, token string) []byte {
	plainPrefix := proxyOrigin + "/ytlink/" + token + "/p/"
	slashPrefix := strings.ReplaceAll(proxyOrigin, "/", `\/`) + `\/ytlink\/` + token + `\/p\/`
	unicodePrefix := strings.ReplaceAll(proxyOrigin, "/", `\u002F`) + `\u002Fytlink\u002F` + token + `\u002Fp\u002F`

	s := string(raw)
	s = scriptOriginPlainRe.ReplaceAllStringFunc(s, func(m string) string {
		subs := scriptOriginPlainRe.FindStringSubmatch(m)
		if len(subs) != 4 {
			return m
		}
		if normHost, ok := isAllowedYTLoginProxyHost(subs[2]); ok {
			return subs[1] + plainPrefix + normHost + subs[3]
		}
		return m
	})
	s = scriptOriginSlashRe.ReplaceAllStringFunc(s, func(m string) string {
		subs := scriptOriginSlashRe.FindStringSubmatch(m)
		if len(subs) != 4 {
			return m
		}
		if normHost, ok := isAllowedYTLoginProxyHost(subs[2]); ok {
			return subs[1] + slashPrefix + normHost + subs[3]
		}
		return m
	})
	s = scriptOriginUnicodeRe.ReplaceAllStringFunc(s, func(m string) string {
		subs := scriptOriginUnicodeRe.FindStringSubmatch(m)
		if len(subs) != 4 {
			return m
		}
		if normHost, ok := isAllowedYTLoginProxyHost(subs[2]); ok {
			return subs[1] + unicodePrefix + normHost + subs[3]
		}
		return m
	})
	return []byte(s)
}

func extractYouTubeAccountLabel(htmlBody []byte) string {
	if len(htmlBody) > 0 {
		if m := ytHandleRegex.FindSubmatch(htmlBody); len(m) == 2 {
			if s := strings.TrimSpace(string(m[1])); s != "" {
				return s
			}
		}
		if m := ytCanonURLRegex.FindSubmatch(htmlBody); len(m) == 2 {
			if s := strings.TrimSpace(string(m[1])); s != "" {
				return s
			}
		}
	}
	return "YouTube Account"
}

func rewriteProxiedHTML(raw []byte, token, currentHost, currentPath string) []byte {
	// Strip or rewrite <meta http-equiv="Content-Security-Policy"...> and meta refresh tags.
	cleaned := metaCSPRefreshRegex.ReplaceAllFunc(raw, func(tag []byte) []byte {
		lower := strings.ToLower(string(tag))
		if strings.Contains(lower, "content-security-policy") {
			return nil
		}
		return metaRefreshURLRegex.ReplaceAllFunc(tag, func(m []byte) []byte {
			subs := metaRefreshURLRegex.FindSubmatch(m)
			if len(subs) != 3 {
				return m
			}
			rewritten := rewriteHTMLURLValue(string(subs[2]), token, currentHost, currentPath)
			return append(append([]byte{}, subs[1]...), rewritten...)
		})
	})

	rewritten := htmlAttrRegex.ReplaceAllFunc(cleaned, func(match []byte) []byte {
		subs := htmlAttrRegex.FindSubmatch(match)
		if len(subs) != 4 {
			return match
		}
		prefix := subs[1]
		quote := byte('"')
		val := string(subs[2])
		if len(subs[2]) == 0 && len(subs[3]) > 0 {
			quote = '\''
			val = string(subs[3])
		} else if bytes.Contains(match[len(prefix):], []byte("'")) && len(subs[2]) == 0 {
			quote = '\''
		}
		newVal := rewriteHTMLURLValue(val, token, currentHost, currentPath)
		if newVal == val {
			return match
		}
		var out bytes.Buffer
		out.Write(prefix)
		out.WriteByte(quote)
		out.WriteString(newVal)
		out.WriteByte(quote)
		return out.Bytes()
	})

	hook := buildProxyHookScript(token, currentHost, currentPath)
	if loc := headOpenTagRegex.FindIndex(rewritten); loc != nil {
		var out bytes.Buffer
		out.Grow(len(rewritten) + len(hook))
		out.Write(rewritten[:loc[1]])
		out.WriteString(hook)
		out.Write(rewritten[loc[1]:])
		return out.Bytes()
	}
	return rewritten
}

func rewriteHTMLURLValue(rawVal, token, currentHost, currentPath string) string {
	val := strings.TrimSpace(rawVal)
	if val == "" || strings.HasPrefix(val, "#") {
		return rawVal
	}
	lower := strings.ToLower(val)
	if strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "blob:") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "about:") {
		return rawVal
	}
	if strings.HasPrefix(val, "/ytlink/"+token+"/p/") {
		return rawVal
	}

	if strings.HasPrefix(val, "//") {
		u, err := url.Parse("https:" + val)
		if err != nil {
			return rawVal
		}
		if normHost, ok := isAllowedYTLoginProxyHost(u.Host); ok {
			return buildProxyURL(token, normHost, u)
		}
		return rawVal
	}

	if strings.HasPrefix(lower, "https://") {
		u, err := url.Parse(val)
		if err != nil {
			return rawVal
		}
		if normHost, ok := isAllowedYTLoginProxyHost(u.Host); ok {
			return buildProxyURL(token, normHost, u)
		}
		return rawVal
	}

	if strings.HasPrefix(val, "/") {
		return "/ytlink/" + token + "/p/" + currentHost + val
	}

	_ = currentPath
	return rawVal
}

func buildProxyHookScript(token, currentHost, currentPath string) string {
	cfgJSON, _ := json.Marshal(struct {
		Token string `json:"token"`
		Host  string `json:"host"`
		Path  string `json:"path"`
	}{
		Token: token,
		Host:  currentHost,
		Path:  currentPath,
	})
	return `<script>(function(){` +
		`var C=` + string(cfgJSON) + `;` +
		`var P="/ytlink/"+C.token+"/p/";` +
		`function okHost(h){` +
		`h=(h||"").toLowerCase();` +
		`if(!h)return false;` +
		`return h==="youtube.com"||h.endsWith(".youtube.com")||` +
		`h==="google.com"||h.endsWith(".google.com")||` +
		`h.endsWith(".googleapis.com")||h.endsWith(".gstatic.com")||` +
		`h.endsWith(".googleusercontent.com")||h.endsWith(".ggpht.com")||` +
		`h.endsWith(".ytimg.com");` +
		`}` +
		`function rw(raw){` +
		`if(typeof raw!=="string")return raw;` +
		`var s=raw.trim();` +
		`if(!s||s[0]==="#"||/^(?:data|blob|javascript|mailto|about):/i.test(s))return raw;` +
		`if(s.indexOf(P)===0||s.indexOf(location.origin+P)===0)return raw;` +
		`try{` +
		`if(s[0]==="/"){` +
		`if(s[1]==="/"){` +
		`var pu=new URL("https:"+s);` +
		`if(okHost(pu.hostname))return location.origin+P+pu.hostname+pu.pathname+pu.search+pu.hash;` +
		`return raw;` +
		`}` +
		`return location.origin+P+C.host+s;` +
		`}` +
		`var u=new URL(s,"https://"+C.host+C.path);` +
		`if(u.origin===location.origin){` +
		`if(u.pathname.indexOf(P)===0)return raw;` +
		`return location.origin+P+C.host+u.pathname+u.search+u.hash;` +
		`}` +
		`if(u.protocol==="https:"&&okHost(u.hostname)){` +
		`return location.origin+P+u.hostname+u.pathname+u.search+u.hash;` +
		`}` +
		`}catch(_){}` +
		`return raw;` +
		`}` +
		`if(window.fetch){` +
		`var of=window.fetch;` +
		`window.fetch=function(input,init){` +
		`if(typeof input==="string"){input=rw(input);}` +
		`else if(input&&typeof Request!=="undefined"&&input instanceof Request){` +
		`var nu=rw(input.url);` +
		`if(nu!==input.url){input=new Request(nu,input);}` +
		`}` +
		`return of.call(this,input,init);` +
		`};` +
		`}` +
		`if(window.XMLHttpRequest){` +
		`var xo=XMLHttpRequest.prototype.open;` +
		`XMLHttpRequest.prototype.open=function(m,u){` +
		`var args=Array.prototype.slice.call(arguments);` +
		`if(typeof u==="string"){args[1]=rw(u);}` +
		`return xo.apply(this,args);` +
		`};` +
		`}` +
		`if(navigator.sendBeacon){` +
		`var sb=navigator.sendBeacon.bind(navigator);` +
		`navigator.sendBeacon=function(u,d){return sb(rw(u),d);};` +
		`}` +
		`var wo=window.open;` +
		`window.open=function(u,t,f){return wo.call(window,typeof u==="string"?rw(u):u,t,f);};` +
		`var ps=history.pushState,rs=history.replaceState;` +
		`history.pushState=function(s,t,u){if(typeof u==="string")u=rw(u);return ps.call(this,s,t,u);};` +
		`history.replaceState=function(s,t,u){if(typeof u==="string")u=rw(u);return rs.call(this,s,t,u);};` +
		`document.addEventListener("click",function(e){` +
		`var a=e.target&&e.target.closest?e.target.closest("a[href]"):null;` +
		`if(!a)return;` +
		`var h=a.getAttribute("href");` +
		`if(h){var nh=rw(h);if(nh!==h)a.setAttribute("href",nh);}` +
		`},true);` +
		`document.addEventListener("submit",function(e){` +
		`var f=e.target;` +
		`if(!f||!f.getAttribute)return;` +
		`var act=f.getAttribute("action");` +
		`if(act){var na=rw(act);if(na!==act)f.setAttribute("action",na);}` +
		`},true);` +
		`if(window.HTMLFormElement&&HTMLFormElement.prototype.submit){` +
		`var fs=HTMLFormElement.prototype.submit;` +
		`HTMLFormElement.prototype.submit=function(){` +
		`var act=this.getAttribute("action");` +
		`if(act){var na=rw(act);if(na!==act)this.setAttribute("action",na);}` +
		`return fs.apply(this,arguments);` +
		`};` +
		`}` +
		`})();</script>`
}
