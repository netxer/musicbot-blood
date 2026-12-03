//go:build !windows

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
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

//go:embed web/ytlink.html
var ytLinkWebFS embed.FS

var ytLinkPageTmpl = template.Must(template.ParseFS(ytLinkWebFS, "web/ytlink.html"))

type ytLinkPageData struct {
	DeviceName     string
	ViewportWidth  int
	ViewportHeight int
	ConfigJSON     template.JS
}

type ytLinkChromeLaunch struct {
	cdp    *cdpClient
	kill   func()
	exited <-chan struct{}
}

type activeYTLink struct {
	token      string
	userID     string
	url        string
	expiresAt  time.Time
	profileDir string
	cdp        *cdpClient
	killChrome func()
	chromeDone <-chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc

	done      chan struct{}
	closeOnce sync.Once

	wsMu    sync.Mutex
	ws      *websocket.Conn
	wsWrite sync.Mutex

	mu           sync.Mutex
	accountLabel string
	err          error
}

func (l *activeYTLink) finish(accountLabel string, err error) {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.accountLabel = accountLabel
		l.err = err
		l.mu.Unlock()

		// Notify connected browser UI before tearing down.
		if err == nil {
			l.sendWSJSON(map[string]any{
				"type":    "linked",
				"account": accountLabel,
			})
		} else {
			l.sendWSJSON(map[string]any{
				"type":    "error",
				"message": err.Error(),
			})
		}

		if l.cancel != nil {
			l.cancel()
		}
		if l.cdp != nil {
			_ = l.cdp.Close()
		}
		if l.killChrome != nil {
			l.killChrome()
		}
		if l.profileDir != "" {
			_ = os.RemoveAll(l.profileDir)
		}

		l.wsMu.Lock()
		ws := l.ws
		l.ws = nil
		l.wsMu.Unlock()
		if ws != nil {
			_ = ws.Close(websocket.StatusNormalClosure, "session finished")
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

func (l *activeYTLink) sendWSJSON(payload any) {
	l.wsMu.Lock()
	ws := l.ws
	l.wsMu.Unlock()
	if ws == nil {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	l.wsWrite.Lock()
	defer l.wsWrite.Unlock()
	wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = ws.Write(wctx, websocket.MessageText, data)
	cancel()
}

// YouTubeLinkManager manages temporary Chrome CDP screencast login sessions for /ytlink
// and persists per-user YouTube cookies directly into SQLite.
type YouTubeLinkManager struct {
	cfg      YouTubeLinkConfig
	log      *slog.Logger
	pollTick time.Duration

	// Optional test seam for launching a mock CDP Chrome target.
	launchChromeFn func(ctx context.Context, profileDir string) (*ytLinkChromeLaunch, error)

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu      sync.Mutex
	byToken map[string]*activeYTLink
	byUser  map[string]*activeYTLink
}

// NewYouTubeLinkManager constructs a YouTubeLinkManager for interactive /ytlink sessions.
func NewYouTubeLinkManager(cfg YouTubeLinkConfig) *YouTubeLinkManager {
	if strings.TrimSpace(cfg.ChromeBin) == "" {
		cfg.ChromeBin = "google-chrome-stable"
	}
	if strings.TrimSpace(cfg.ChromeDisplay) == "" {
		cfg.ChromeDisplay = ":99"
	}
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
	m := &YouTubeLinkManager{
		cfg:        cfg,
		log:        log.With("component", "youtube-link"),
		pollTick:   1 * time.Second,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		byToken:    make(map[string]*activeYTLink),
		byUser:     make(map[string]*activeYTLink),
	}
	m.launchChromeFn = m.launchLoginChrome
	return m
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
	pending = active != nil && time.Now().Before(active.expiresAt)
	m.mu.Unlock()
	return linked, accountLabel, pending, nil
}

// StartLink starts (or reuses) an interactive CDP screencast login session for discordUserID.
func (m *YouTubeLinkManager) StartLink(ctx context.Context, discordUserID string) (*YouTubeLinkSession, error) {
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
		if time.Now().Before(existing.expiresAt) {
			m.mu.Unlock()
			return &YouTubeLinkSession{
				URL:       existing.url,
				ExpiresAt: existing.expiresAt,
				Done:      existing.done,
				Result:    existing.result,
			}, nil
		}
		m.removeLinkLocked(existing)
		m.mu.Unlock()
		existing.finish("", fmt.Errorf("YouTube login link expired"))
		m.mu.Lock()
	}
	if len(m.byToken) >= maxConcurrentYouTubeLinks {
		m.mu.Unlock()
		return nil, fmt.Errorf("too many active YouTube login sessions right now; please try again in a minute")
	}
	m.mu.Unlock()

	profileDir, err := os.MkdirTemp("", "musicbot-ytlink-*")
	if err != nil {
		return nil, fmt.Errorf("create temp login profile: %w", err)
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, fmt.Errorf("generate ytlink token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	expiresAt := time.Now().Add(m.cfg.LinkTTL)
	linkCtx, cancel := context.WithDeadline(m.rootCtx, expiresAt)

	launchCtx, launchCancel := context.WithTimeout(ctx, 20*time.Second)
	launched, err := m.launchChromeFn(launchCtx, profileDir)
	launchCancel()
	if err != nil {
		cancel()
		_ = os.RemoveAll(profileDir)
		return nil, err
	}

	// Enable CDP domains and navigate to YouTube's Google login page.
	setupCtx, setupCancel := context.WithTimeout(ctx, 10*time.Second)
	_, _ = launched.cdp.Call(setupCtx, "Page.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Network.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Runtime.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             ytLinkViewportWidth,
		"height":            ytLinkViewportHeight,
		"deviceScaleFactor": 1,
		"mobile":            false,
	})
	_, navErr := launched.cdp.Call(setupCtx, "Page.navigate", map[string]any{
		"url": ytLoginStartURL,
	})
	setupCancel()
	if navErr != nil {
		cancel()
		_ = launched.cdp.Close()
		if launched.kill != nil {
			launched.kill()
		}
		_ = os.RemoveAll(profileDir)
		return nil, fmt.Errorf("navigate YouTube login page: %w", navErr)
	}

	link := &activeYTLink{
		token:      token,
		userID:     userID,
		url:        baseURL + "/ytlink/" + token,
		expiresAt:  expiresAt,
		profileDir: profileDir,
		cdp:        launched.cdp,
		killChrome: launched.kill,
		chromeDone: launched.exited,
		ctx:        linkCtx,
		cancel:     cancel,
		done:       make(chan struct{}),
	}

	m.mu.Lock()
	if len(m.byToken) >= maxConcurrentYouTubeLinks {
		m.mu.Unlock()
		link.finish("", fmt.Errorf("too many active YouTube login sessions"))
		return nil, fmt.Errorf("too many active YouTube login sessions right now; please try again in a minute")
	}
	m.byToken[token] = link
	m.byUser[userID] = link
	m.mu.Unlock()

	go m.watchLinkCompletion(link)

	m.log.Info("started interactive YouTube link session", slog.String("discord_user_id", userID))
	return &YouTubeLinkSession{
		URL:       link.url,
		ExpiresAt: link.expiresAt,
		Done:      link.done,
		Result:    link.result,
	}, nil
}

// ImportCookiesFile parses an uploaded Netscape cookies.txt in memory and saves it to SQLite.
func (m *YouTubeLinkManager) ImportCookiesFile(ctx context.Context, discordUserID string, r io.Reader) (int, error) {
	count, err := ImportYouTubeCookiesReader(ctx, m.cfg.Store, discordUserID, r)
	if err != nil {
		return 0, err
	}
	// Cancel any pending interactive login for this user since they just linked via upload.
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
	pending := m.byUser[userID]
	m.removeLinkLocked(pending)
	m.mu.Unlock()
	if pending != nil {
		pending.finish("", context.Canceled)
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

// Close terminates all active /ytlink login browsers and cleans up temporary profiles.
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

func (m *YouTubeLinkManager) lookupToken(token string) *activeYTLink {
	m.mu.Lock()
	l := m.byToken[token]
	m.mu.Unlock()
	return l
}

func (m *YouTubeLinkManager) watchLinkCompletion(l *activeYTLink) {
	interval := m.pollTick
	if interval <= 0 {
		interval = 1 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-l.done:
			return
		case <-l.ctx.Done():
			m.mu.Lock()
			m.removeLinkLocked(l)
			m.mu.Unlock()
			if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
				l.finish("", fmt.Errorf("YouTube login link expired; run /ytlink to generate a new link"))
			} else {
				l.finish("", l.ctx.Err())
			}
			return
		case <-l.chromeDone:
			m.mu.Lock()
			m.removeLinkLocked(l)
			m.mu.Unlock()
			l.finish("", fmt.Errorf("YouTube login browser closed before sign-in completed"))
			return
		case <-ticker.C:
			if m.tryCaptureCookies(l) {
				return
			}
		}
	}
}

func (m *YouTubeLinkManager) tryCaptureCookies(l *activeYTLink) bool {
	checkCtx, cancel := context.WithTimeout(l.ctx, 3*time.Second)
	defer cancel()

	var currentURL string
	if err := l.cdp.EvalJSON(checkCtx, `window.location.href || ""`, &currentURL); err != nil {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(currentURL))
	if err != nil || !isYouTubeHost(strings.ToLower(parsed.Hostname())) {
		return false
	}

	raw, err := l.cdp.Call(checkCtx, "Network.getAllCookies", nil)
	if err != nil {
		return false
	}
	var resp struct {
		Cookies []BrowserCookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false
	}

	filtered := FilterYouTubeCookies(resp.Cookies, time.Now())
	if !HasAuthenticatedYouTubeSession(filtered) {
		return false
	}

	// Best-effort read of signed-in YouTube account label.
	var label string
	_ = l.cdp.EvalJSON(checkCtx, `(() => {
		try {
			const cfg = window.ytcfg && typeof window.ytcfg.get === 'function' ? window.ytcfg.get('DATASYNC_ID') : '';
			const btn = document.querySelector('#avatar-btn img');
			if (btn && btn.alt) return String(btn.alt).trim();
			if (cfg) return 'YouTube Account';
		} catch (_) {}
		return '';
	})()`, &label)
	label = strings.TrimSpace(label)
	if label == "" || strings.EqualFold(label, "Avatar image") {
		label = "YouTube Account"
	}

	saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
	saveErr := m.cfg.Store.SaveUserYouTubeCookies(saveCtx, l.userID, label, filtered, time.Now().UTC())
	saveCancel()
	if saveErr != nil {
		m.log.Warn("failed saving captured YouTube cookies to SQLite", slog.String("discord_user_id", l.userID), slog.Any("err", saveErr))
		return false
	}

	m.mu.Lock()
	m.removeLinkLocked(l)
	m.mu.Unlock()

	m.log.Info(
		"captured and stored YouTube cookies in SQLite",
		slog.String("discord_user_id", l.userID),
		slog.String("account_label", label),
		slog.Int("cookie_count", len(filtered)),
	)
	l.finish(label, nil)
	return true
}

// ServeHTTP handles `/ytlink/<token>` (HTML canvas UI) and `/ytlink/ws/<token>` (CDP screencast & input relay).
func (m *YouTubeLinkManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/ytlink/ws/") {
		m.handleWS(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/ytlink/") {
		m.handlePage(w, r)
		return
	}
	http.NotFound(w, r)
}

func (m *YouTubeLinkManager) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/ytlink/")
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	link := m.lookupToken(token)
	if link == nil || time.Now().After(link.expiresAt) {
		http.Error(w, "This YouTube link session has expired or already completed. Run /ytlink in Discord to start a new one.", http.StatusGone)
		return
	}

	cfgBytes, _ := json.Marshal(map[string]any{
		"token":       token,
		"expiresAtMs": link.expiresAt.UnixMilli(),
	})

	var buf bytes.Buffer
	if err := ytLinkPageTmpl.Execute(&buf, ytLinkPageData{
		DeviceName:     m.cfg.DeviceName,
		ViewportWidth:  ytLinkViewportWidth,
		ViewportHeight: ytLinkViewportHeight,
		ConfigJSON:     template.JS(cfgBytes),
	}); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

type ytLinkClientMsg struct {
	Type       string  `json:"type"`
	Action     string  `json:"action"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Button     string  `json:"button"`
	ClickCount int     `json:"clickCount"`
	DeltaX     float64 `json:"deltaX"`
	DeltaY     float64 `json:"deltaY"`
	Key        string  `json:"key"`
	Code       string  `json:"code"`
	KeyCode    int     `json:"keyCode"`
	Modifiers  int     `json:"modifiers"`
	Text       string  `json:"text"`
	URL        string  `json:"url"`
}

func (m *YouTubeLinkManager) handleWS(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/ytlink/ws/")
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	link := m.lookupToken(token)
	if link == nil || time.Now().After(link.expiresAt) {
		http.Error(w, "link session expired", http.StatusGone)
		return
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}

	link.wsMu.Lock()
	prev := link.ws
	link.ws = conn
	link.wsMu.Unlock()
	if prev != nil {
		_ = prev.Close(websocket.StatusNormalClosure, "replaced by new viewer")
	}

	defer func() {
		link.wsMu.Lock()
		if link.ws == conn {
			link.ws = nil
		}
		link.wsMu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}()

	// Register CDP screencast frame relay.
	link.cdp.OnEvent("Page.screencastFrame", func(raw json.RawMessage) {
		var frame struct {
			Data      string `json:"data"`
			SessionID int64  `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			return
		}
		if frame.Data != "" {
			link.sendWSJSON(map[string]any{
				"type": "frame",
				"data": frame.Data,
			})
		}
		go func(sid int64) {
			ackCtx, cancel := context.WithTimeout(link.ctx, 2*time.Second)
			_, _ = link.cdp.Call(ackCtx, "Page.screencastFrameAck", map[string]any{
				"sessionId": sid,
			})
			cancel()
		}(frame.SessionID)
	})

	startCtx, startCancel := context.WithTimeout(link.ctx, 5*time.Second)
	_, _ = link.cdp.Call(startCtx, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       70,
		"maxWidth":      ytLinkViewportWidth,
		"maxHeight":     ytLinkViewportHeight,
		"everyNthFrame": 1,
	})
	startCancel()

	defer func() {
		link.cdp.OnEvent("Page.screencastFrame", nil)
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 1*time.Second)
		_, _ = link.cdp.Call(stopCtx, "Page.stopScreencast", nil)
		stopCancel()
	}()

	for {
		_, data, err := conn.Read(link.ctx)
		if err != nil {
			return
		}
		var msg ytLinkClientMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if m.handleClientInput(link, msg) {
			return
		}
	}
}

func (m *YouTubeLinkManager) handleClientInput(link *activeYTLink, msg ytLinkClientMsg) bool {
	callCtx, cancel := context.WithTimeout(link.ctx, 3*time.Second)
	defer cancel()

	switch msg.Type {
	case "cancel":
		m.mu.Lock()
		m.removeLinkLocked(link)
		m.mu.Unlock()
		link.finish("", fmt.Errorf("YouTube linking cancelled"))
		return true

	case "mouse":
		action := msg.Action
		if action != "mousePressed" && action != "mouseReleased" && action != "mouseMoved" {
			return false
		}
		btn := msg.Button
		if btn == "" {
			btn = "left"
		}
		clickCount := msg.ClickCount
		if clickCount <= 0 && (action == "mousePressed" || action == "mouseReleased") {
			clickCount = 1
		}
		_, _ = link.cdp.Call(callCtx, "Input.dispatchMouseEvent", map[string]any{
			"type":       action,
			"x":          msg.X,
			"y":          msg.Y,
			"button":     btn,
			"clickCount": clickCount,
		})

	case "wheel":
		_, _ = link.cdp.Call(callCtx, "Input.dispatchMouseEvent", map[string]any{
			"type":   "mouseWheel",
			"x":      msg.X,
			"y":      msg.Y,
			"deltaX": msg.DeltaX,
			"deltaY": msg.DeltaY,
		})

	case "text":
		if msg.Text != "" {
			_, _ = link.cdp.Call(callCtx, "Input.insertText", map[string]any{
				"text": msg.Text,
			})
		}

	case "key":
		action := msg.Action
		if action != "keyDown" && action != "keyUp" {
			return false
		}
		params := map[string]any{
			"type":                  action,
			"key":                   msg.Key,
			"code":                  msg.Code,
			"windowsVirtualKeyCode": msg.KeyCode,
			"nativeVirtualKeyCode":  msg.KeyCode,
			"modifiers":             msg.Modifiers,
		}
		if msg.Key == "Enter" && action == "keyDown" {
			params["text"] = "\r"
		}
		_, _ = link.cdp.Call(callCtx, "Input.dispatchKeyEvent", params)

	case "navigate":
		// Restrict navigation button strictly to Google/YouTube login URLs.
		u, err := url.Parse(strings.TrimSpace(msg.URL))
		if err == nil && strings.EqualFold(u.Scheme, "https") {
			h := strings.ToLower(u.Hostname())
			if h == "accounts.google.com" || isYouTubeHost(h) {
				_, _ = link.cdp.Call(callCtx, "Page.navigate", map[string]any{"url": u.String()})
			}
		}
	}
	return false
}

func (m *YouTubeLinkManager) launchLoginChrome(ctx context.Context, profileDir string) (*ytLinkChromeLaunch, error) {
	chromeArgs := []string{
		"--no-sandbox",
		"--disable-setuid-sandbox",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=Translate,MediaRouter,CalculateNativeWinOcclusion",
		fmt.Sprintf("--window-size=%d,%d", ytLinkViewportWidth, ytLinkViewportHeight),
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"about:blank",
	}

	cmd := exec.Command(m.cfg.ChromeBin, chromeArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = withEnvOverrides(
		os.Environ(),
		"DISPLAY="+m.cfg.ChromeDisplay,
		"PULSE_SINK=default_null",
		"PULSE_PROP_OVERRIDE=musicbot.role=ytlink",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Chrome for /ytlink: %w", err)
	}

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	killFn := func() {
		if cmd.Process == nil {
			return
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(1 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			select {
			case <-exited:
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	port, err := waitForDevToolsPort(ctx, profileDir)
	if err != nil {
		killFn()
		return nil, fmt.Errorf("start Chrome CDP for /ytlink: %w (%s)", err, firstLine(stderr.String()))
	}
	wsURL, err := discoverPageWSURL(ctx, port)
	if err != nil {
		killFn()
		return nil, err
	}
	cdp, err := dialCDP(ctx, wsURL)
	if err != nil {
		killFn()
		return nil, err
	}

	return &ytLinkChromeLaunch{
		cdp:    cdp,
		kill:   killFn,
		exited: exited,
	}, nil
}
