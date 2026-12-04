//go:build !windows

package spotify

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/disgoorg/disgo/voice"

	"musicbot/internal/audio"
	"musicbot/internal/config"
)

const (
	linkFlowTimeout     = 15 * time.Minute
	sessionStartTimeout = 30 * time.Second
	sessionStopTimeout  = 3 * time.Second
	cmdTimeout          = 5 * time.Second
	httpShutdownTimeout = 5 * time.Second
)

//go:embed web/player.html
var playerWebFS embed.FS

var playerPageTmpl = template.Must(template.ParseFS(playerWebFS, "web/player.html"))

type playerPageConfig struct {
	SessionToken  string  `json:"sessionToken"`
	DeviceName    string  `json:"deviceName"`
	InitialVolume float64 `json:"initialVolume"`
}

type pendingLink struct {
	userID    string
	state     string
	url       string
	expiresAt time.Time
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	username string
	err      error
}

func (p *pendingLink) finish(username string, err error) {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.username = username
		p.err = err
		p.mu.Unlock()
		close(p.done)
		if p.cancel != nil {
			p.cancel()
		}
	})
}

func (p *pendingLink) result() (string, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.username, p.err
}

// ManagerImpl manages per-user Spotify OAuth2 credentials and Chrome Web Playback SDK sessions.
type ManagerImpl struct {
	cfg        *config.Config
	log        *slog.Logger
	oauth      *oauthClient
	playerAPI  *playerAPIClient
	rootCtx    context.Context
	rootCancel context.CancelFunc

	oauthSrv        *http.Server
	internalSrv     *http.Server
	internalBaseURL string
	redirectPath    string

	mu             sync.Mutex
	pendingByUser  map[string]*pendingLink
	pendingByState map[string]*pendingLink
	sessions       map[string]*websdkSession
	metricsFn      func() WebMetrics
}

// NewManager initializes the Spotify OAuth2 callback server, internal player server, and session manager.
func NewManager(cfg *config.Config, log *slog.Logger) (Manager, error) {
	if log == nil {
		log = slog.Default()
	}

	parsedRedirect, err := url.Parse(cfg.SpotifyRedirectURI)
	if err != nil {
		return nil, fmt.Errorf("parse SPOTIFY_REDIRECT_URI: %w", err)
	}
	redirectPath := parsedRedirect.Path
	if redirectPath == "" {
		redirectPath = "/"
	}

	oauthLn, err := net.Listen("tcp", cfg.SpotifyOAuthListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen OAuth callback %s: %w", cfg.SpotifyOAuthListenAddr, err)
	}

	internalLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = oauthLn.Close()
		return nil, fmt.Errorf("listen internal player server: %w", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	m := &ManagerImpl{
		cfg:             cfg,
		log:             log.With("component", "spotify-manager"),
		oauth:           newOAuthClient(cfg.SpotifyClientID, cfg.SpotifyClientSecret, cfg.SpotifyRedirectURI, nil),
		playerAPI:       newPlayerAPIClient(nil),
		rootCtx:         rootCtx,
		rootCancel:      rootCancel,
		internalBaseURL: fmt.Sprintf("http://%s", internalLn.Addr().String()),
		redirectPath:    redirectPath,
		pendingByUser:   make(map[string]*pendingLink),
		pendingByState:  make(map[string]*pendingLink),
		sessions:        make(map[string]*websdkSession),
	}

	oauthHandler := newOAuthWebHandler(
		cfg.SpotifyDeviceName,
		redirectPath,
		m.currentMetrics,
		m.handleOAuthCallback,
	)

	internalMux := http.NewServeMux()
	internalMux.HandleFunc("/player/", m.handlePlayerPage)
	internalMux.HandleFunc("/ws/", m.handlePlayerWS)

	m.oauthSrv = &http.Server{
		Handler:           oauthHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	m.internalSrv = &http.Server{
		Handler:           internalMux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if err := m.oauthSrv.Serve(oauthLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.log.Error("OAuth HTTP server failed", slog.Any("err", err))
		}
	}()
	go func() {
		if err := m.internalSrv.Serve(internalLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.log.Error("internal Web Playback SDK HTTP server failed", slog.Any("err", err))
		}
	}()

	m.log.Info(
		"Spotify OAuth callback and internal player servers listening",
		slog.String("oauth_addr", oauthLn.Addr().String()),
		slog.String("redirect_path", redirectPath),
		slog.String("internal_url", m.internalBaseURL),
	)
	return m, nil
}

// SetMetricsFunc registers a callback that supplies live bot metrics for the public landing page.
func (m *ManagerImpl) SetMetricsFunc(fn func() WebMetrics) {
	m.mu.Lock()
	m.metricsFn = fn
	m.mu.Unlock()
}

func (m *ManagerImpl) currentMetrics() WebMetrics {
	m.mu.Lock()
	fn := m.metricsFn
	m.mu.Unlock()
	if fn == nil {
		return WebMetrics{}
	}
	return fn()
}

// LinkStatus returns whether the Discord user has linked Spotify OAuth tokens or an active /link flow.
func (m *ManagerImpl) LinkStatus(userID string) (LinkStatus, error) {
	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return LinkStatus{}, err
	}

	m.mu.Lock()
	p := m.pendingByUser[userID]
	isPending := p != nil && time.Now().Before(p.expiresAt)
	m.mu.Unlock()

	st.Pending = isPending
	return st, nil
}

// StartLink creates or reuses a per-user Spotify OAuth2 authorization link.
func (m *ManagerImpl) StartLink(_ context.Context, userID string) (*LinkResult, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}

	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return nil, err
	}
	if st.Linked {
		return nil, ErrAlreadyLinked
	}

	m.mu.Lock()
	if existing := m.pendingByUser[userID]; existing != nil {
		if time.Now().Before(existing.expiresAt) {
			m.mu.Unlock()
			return &LinkResult{
				Prompt: &AuthPrompt{
					URL:       existing.url,
					ExpiresAt: existing.expiresAt,
				},
				Done:   existing.done,
				Result: existing.result,
			}, nil
		}
		m.removePendingLocked(existing)
		m.mu.Unlock()
		existing.finish("", context.DeadlineExceeded)
		m.mu.Lock()
	}

	state, err := randomHex(16)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("generate oauth state: %w", err)
	}

	expiresAt := time.Now().Add(linkFlowTimeout)
	linkCtx, cancel := context.WithDeadline(m.rootCtx, expiresAt)
	p := &pendingLink{
		userID:    userID,
		state:     state,
		url:       m.oauth.AuthorizeURL(state),
		expiresAt: expiresAt,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	m.pendingByUser[userID] = p
	m.pendingByState[state] = p
	m.mu.Unlock()

	go func(link *pendingLink) {
		<-linkCtx.Done()
		m.mu.Lock()
		m.removePendingLocked(link)
		m.mu.Unlock()
		if errors.Is(linkCtx.Err(), context.DeadlineExceeded) {
			link.finish("", fmt.Errorf("Spotify authorization link expired"))
		} else {
			link.finish("", linkCtx.Err())
		}
	}(p)

	return &LinkResult{
		Prompt: &AuthPrompt{
			URL:       p.url,
			ExpiresAt: p.expiresAt,
		},
		Done:   p.done,
		Result: p.result,
	}, nil
}

// CompleteLinkFromURL completes a pending /link flow manually from a redirected callback URL.
func (m *ManagerImpl) CompleteLinkFromURL(ctx context.Context, userID, rawURL string) (string, error) {
	if err := validateUserID(userID); err != nil {
		return "", err
	}

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.RawQuery == "" {
		return "", fmt.Errorf("invalid callback URL; paste the full redirected URL including ?code=...&state=...")
	}

	q := u.Query()
	return m.completeOAuthParams(ctx, userID, q.Get("state"), q.Get("code"), q.Get("error"), q.Get("error_description"))
}

func (m *ManagerImpl) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	username, err := m.completeOAuthParams(
		r.Context(),
		"",
		q.Get("state"),
		q.Get("code"),
		q.Get("error"),
		q.Get("error_description"),
	)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrPremiumRequired) {
			status = http.StatusForbidden
		}
		renderCallbackPage(w, status, callbackPageData{
			DeviceName: m.cfg.SpotifyDeviceName,
			Success:    false,
			Title:      "Spotify Linking Failed",
			Message:    fmt.Sprintf("Could not link Spotify: %s", err.Error()),
		})
		return
	}

	renderCallbackPage(w, http.StatusOK, callbackPageData{
		DeviceName: m.cfg.SpotifyDeviceName,
		Success:    true,
		Title:      "Spotify Linked",
		Username:   username,
		Message:    "Your Spotify account is now connected and ready for playback.",
	})
}

func (m *ManagerImpl) completeOAuthParams(
	ctx context.Context,
	expectedUserID string,
	state string,
	code string,
	oauthErr string,
	oauthErrDesc string,
) (string, error) {
	state = strings.TrimSpace(state)
	if state == "" {
		return "", fmt.Errorf("missing OAuth state parameter")
	}

	m.mu.Lock()
	p := m.pendingByState[state]
	if p == nil || (expectedUserID != "" && p.userID != expectedUserID) {
		m.mu.Unlock()
		return "", fmt.Errorf("no matching pending /link session found; run /link to generate a new link")
	}
	if time.Now().After(p.expiresAt) {
		m.removePendingLocked(p)
		m.mu.Unlock()
		p.finish("", fmt.Errorf("Spotify authorization link expired"))
		return "", fmt.Errorf("Spotify authorization link expired; run /link again")
	}
	m.removePendingLocked(p)
	m.mu.Unlock()

	if oauthErr != "" {
		desc := strings.TrimSpace(oauthErrDesc)
		if desc == "" {
			desc = oauthErr
		}
		err := fmt.Errorf("spotify authorization denied: %s", desc)
		p.finish("", err)
		return "", err
	}

	code = strings.TrimSpace(code)
	if code == "" {
		err := fmt.Errorf("missing authorization code")
		p.finish("", err)
		return "", err
	}

	tok, err := m.oauth.ExchangeCode(ctx, code)
	if err != nil {
		p.finish("", err)
		return "", err
	}

	if err := saveUserTokens(m.cfg.DataDir, p.userID, tok); err != nil {
		p.finish("", err)
		return "", err
	}

	username := tok.DisplayName
	if username == "" {
		username = tok.SpotifyUserID
	}

	m.log.Info(
		"linked personal Spotify account",
		slog.String("discord_user_id", p.userID),
		slog.String("spotify_user", username),
	)
	p.finish(username, nil)
	return username, nil
}

func (m *ManagerImpl) removePendingLocked(p *pendingLink) {
	if p == nil {
		return
	}
	if cur, ok := m.pendingByState[p.state]; ok && cur == p {
		delete(m.pendingByState, p.state)
	}
	if cur, ok := m.pendingByUser[p.userID]; ok && cur == p {
		delete(m.pendingByUser, p.userID)
	}
}

// Unlink cancels any pending OAuth linking and deletes saved credentials for the user.
func (m *ManagerImpl) Unlink(userID string) error {
	if err := validateUserID(userID); err != nil {
		return err
	}

	m.mu.Lock()
	p := m.pendingByUser[userID]
	m.removePendingLocked(p)
	m.mu.Unlock()

	if p != nil {
		p.finish("", context.Canceled)
	}
	return deleteUserData(m.cfg.DataDir, userID)
}

// StartSession launches an isolated PulseAudio sink, parec capture, Opus pipeline, and Chrome Web Playback SDK player.
func (m *ManagerImpl) StartSession(ctx context.Context, userID, sessionKey string) (Session, error) {
	st, err := readLinkStatusFromDisk(m.cfg.DataDir, userID)
	if err != nil {
		return nil, err
	}
	if !st.Linked {
		return nil, ErrNotLinked
	}

	userLog := m.log.With("discord_user_id", userID, "session_key", sessionKey)
	tokens := NewTokenProvider(m.oauth, m.cfg.DataDir, userID)

	// Fail fast before launching Chrome if the refresh token expired or was revoked.
	if _, err := tokens.AccessToken(ctx); err != nil {
		return nil, err
	}

	suffix, err := randomHex(4)
	if err != nil {
		return nil, fmt.Errorf("generate sink suffix: %w", err)
	}
	sinkName := fmt.Sprintf("mb_%s_%s", sanitizeKey(sessionKey), suffix)

	sinkModuleID, err := createNullSink(ctx, sinkName)
	if err != nil {
		return nil, err
	}

	cleanupSink := true
	defer func() {
		if cleanupSink {
			unloadCtx, cancel := context.WithTimeout(context.Background(), sessionStopTimeout)
			_ = unloadModule(unloadCtx, sinkModuleID)
			cancel()
		}
	}()

	capture, err := startMonitorCapture(sinkName)
	if err != nil {
		return nil, err
	}

	pipeline, err := audio.NewPipeline48kFloat32(capture, userLog)
	if err != nil {
		_ = capture.Close()
		return nil, err
	}

	profileDir, err := os.MkdirTemp("", "musicbot-chrome-*")
	if err != nil {
		_ = pipeline.Close()
		return nil, fmt.Errorf("create temp Chrome profile: %w", err)
	}

	sessionToken, err := randomHex(16)
	if err != nil {
		_ = os.RemoveAll(profileDir)
		_ = pipeline.Close()
		return nil, fmt.Errorf("generate session token: %w", err)
	}

	initialVol := float64(m.cfg.SpotifyInitialVolume) / 100.0
	sess := &websdkSession{
		manager:      m,
		sessionToken: sessionToken,
		deviceName:   m.cfg.SpotifyDeviceName,
		username:     tokens.Username(),
		tokens:       tokens,
		pipeline:     pipeline,
		sinkName:     sinkName,
		sinkModuleID: sinkModuleID,
		profileDir:   profileDir,
		log:          userLog,
		volume:        initialVol,
		stopped:       true,
		readyCh:       make(chan struct{}),
		fatalCh:       make(chan error, 1),
		chromeDone:    make(chan struct{}),
		pendingCmds:   make(map[int64]chan *wsInboundMsg),
		stateNotifyCh: make(chan struct{}),
	}

	m.registerSession(sess)

	playerURL := fmt.Sprintf("%s/player/%s", m.internalBaseURL, sessionToken)
	chromeArgs := []string{
		"--no-sandbox",
		"--disable-setuid-sandbox",
		"--disable-gpu",
		"--autoplay-policy=no-user-gesture-required",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--audio-buffer-size=4096",
		"--disable-features=Translate,MediaRouter,CalculateNativeWinOcclusion",
		"--window-size=800,600",
		"--user-data-dir=" + profileDir,
		"--app=" + playerURL,
	}

	cmd := exec.Command(m.cfg.ChromeBin, chromeArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = withEnvOverrides(
		os.Environ(),
		"DISPLAY="+m.cfg.ChromeDisplay,
		"PULSE_SINK="+sinkName,
		"PULSE_PROP_OVERRIDE=musicbot.role=spotify",
		"PULSE_LATENCY_MSEC=120",
	)
	cmd.Stderr = &sess.chromeStderr

	if err := cmd.Start(); err != nil {
		cleanupSink = false
		_ = sess.Close(context.Background())
		return nil, fmt.Errorf("start %s: %w", m.cfg.ChromeBin, err)
	}
	sess.chromeCmd = cmd
	cleanupSink = false

	go func() {
		err := cmd.Wait()
		sess.mu.Lock()
		sess.chromeExitErr = err
		sess.mu.Unlock()
		close(sess.chromeDone)
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, sessionStartTimeout)
	defer waitCancel()

	select {
	case <-sess.readyCh:
		return sess, nil
	case fatalErr := <-sess.fatalCh:
		_ = sess.Close(context.Background())
		return nil, fatalErr
	case <-sess.chromeDone:
		sess.mu.Lock()
		exitErr := sess.chromeExitErr
		stderrText := strings.TrimSpace(sess.chromeStderr.String())
		sess.mu.Unlock()
		_ = sess.Close(context.Background())
		if stderrText != "" {
			return nil, fmt.Errorf("chrome exited before Web Playback SDK became ready (%v): %s", exitErr, stderrText)
		}
		return nil, fmt.Errorf("chrome exited before Web Playback SDK became ready: %v", exitErr)
	case <-waitCtx.Done():
		_ = sess.Close(context.Background())
		return nil, fmt.Errorf("timed out waiting for Spotify Web Playback SDK (%w)", waitCtx.Err())
	}
}

// Close stops the OAuth callback server, internal player server, and background contexts.
func (m *ManagerImpl) Close() error {
	m.rootCancel()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()

	var firstErr error
	if m.oauthSrv != nil {
		if err := m.oauthSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			firstErr = err
		}
	}
	if m.internalSrv != nil {
		if err := m.internalSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *ManagerImpl) registerSession(sess *websdkSession) {
	m.mu.Lock()
	m.sessions[sess.sessionToken] = sess
	m.mu.Unlock()
}

func (m *ManagerImpl) unregisterSession(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

func (m *ManagerImpl) lookupSession(token string) *websdkSession {
	m.mu.Lock()
	sess := m.sessions[token]
	m.mu.Unlock()
	return sess
}

func (m *ManagerImpl) handlePlayerPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/player/")
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	sess := m.lookupSession(token)
	if sess == nil {
		http.NotFound(w, r)
		return
	}

	sess.mu.Lock()
	vol := sess.volume
	sess.mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	if err := playerPageTmpl.Execute(w, playerPageConfig{
		SessionToken:  token,
		DeviceName:    sess.deviceName,
		InitialVolume: vol,
	}); err != nil {
		m.log.Warn("failed rendering Web Playback SDK page", slog.Any("err", err))
	}
}

func (m *ManagerImpl) handlePlayerWS(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/ws/")
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	sess := m.lookupSession(token)
	if sess == nil {
		http.NotFound(w, r)
		return
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		sess.log.Warn("failed accepting player WebSocket", slog.Any("err", err))
		return
	}
	sess.serveWS(m.rootCtx, conn)
}

type websdkSession struct {
	manager      *ManagerImpl
	sessionToken string
	deviceName   string
	username     string
	tokens       *TokenProvider
	pipeline     *audio.Pipeline
	sinkName     string
	sinkModuleID int
	profileDir   string
	log          *slog.Logger

	chromeCmd     *exec.Cmd
	chromeStderr  lockedBuffer
	chromeDone    chan struct{}
	chromeExitErr error

	readyCh   chan struct{}
	readyOnce sync.Once
	fatalCh   chan error
	fatalOnce sync.Once

	closeOnce sync.Once

	wsWriteMu     sync.Mutex
	mu            sync.Mutex
	closed        bool
	ws            *websocket.Conn
	nextCmdID     int64
	pendingCmds   map[int64]chan *wsInboundMsg
	stateNotifyCh chan struct{}

	connected      bool
	deviceID       string
	stopped        bool
	paused         bool
	buffering      bool
	volume         float64
	contextURI     string
	lastError      string
	track          *TrackInfo
	basePosMs      int64
	stateUpdatedAt time.Time
	onStateChange  func(*Status)
	onPositionTick func(PositionTick)

	// Optional test hooks for deterministic resume verification without Chrome/HTTP.
	testLiveStateFn func(context.Context) (*wsInboundMsg, error)
	testSeekFn      func(context.Context, int64) error
	testPlayTrackFn func(context.Context, string, int64) error
}

type wsInboundMsg struct {
	Type       string   `json:"type"`
	ID         int64    `json:"id"`
	DeviceID   string   `json:"device_id"`
	Kind       string   `json:"kind"`
	Message    string   `json:"message"`
	Level      string   `json:"level"`
	Text       string   `json:"text"`
	OK         bool     `json:"ok"`
	Error      string   `json:"error"`
	Stopped    bool     `json:"stopped"`
	Paused     bool     `json:"paused"`
	Loading    bool     `json:"loading"`
	URI        string   `json:"uri"`
	PositionMs int64    `json:"position_ms"`
	DurationMs int      `json:"duration_ms"`
	ContextURI string   `json:"context_uri"`
	Volume     *float64 `json:"volume"`
	Track      *struct {
		Name     string   `json:"name"`
		Artists  []string `json:"artists"`
		Album    string   `json:"album"`
		CoverURL string   `json:"cover_url"`
		URI      string   `json:"uri"`
	} `json:"track"`
}

func (s *websdkSession) serveWS(ctx context.Context, conn *websocket.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close(websocket.StatusGoingAway, "session closed")
		return
	}
	prev := s.ws
	if prev != nil {
		s.failPendingCmdsLocked()
	}
	s.ws = conn
	s.mu.Unlock()

	if prev != nil {
		_ = prev.Close(websocket.StatusNormalClosure, "replaced")
	}

	defer func() {
		_ = conn.Close(websocket.StatusNormalClosure, "done")
		s.mu.Lock()
		if s.ws == conn {
			s.ws = nil
			s.connected = false
			s.failPendingCmdsLocked()
		}
		s.mu.Unlock()
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg wsInboundMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			s.log.Debug("ignoring malformed WebSocket payload from player", slog.Any("err", err))
			continue
		}
		s.handleWSMessage(ctx, conn, &msg)
	}
}

func (s *websdkSession) handleWSMessage(ctx context.Context, conn *websocket.Conn, msg *wsInboundMsg) {
	switch msg.Type {
	case "token_request":
		go s.respondTokenRequest(ctx, conn, msg.ID)

	case "ready":
		s.mu.Lock()
		s.connected = true
		s.deviceID = msg.DeviceID
		s.lastError = ""
		s.mu.Unlock()
		s.log.Info("Spotify Web Playback SDK ready", slog.String("device_id", msg.DeviceID))
		s.readyOnce.Do(func() { close(s.readyCh) })

	case "not_ready":
		s.mu.Lock()
		s.connected = false
		s.mu.Unlock()
		s.log.Warn("Spotify Web Playback SDK not ready", slog.String("device_id", msg.DeviceID))

	case "error":
		errMsg := strings.TrimSpace(msg.Message)
		if errMsg == "" {
			errMsg = msg.Kind
		}
		s.log.Warn("Spotify Web Playback SDK error", slog.String("kind", msg.Kind), slog.String("message", errMsg))

		s.mu.Lock()
		s.lastError = fmt.Sprintf("%s: %s", msg.Kind, errMsg)
		s.mu.Unlock()

		switch msg.Kind {
		case "authentication_error":
			s.tokens.Invalidate()
			s.signalFatal(fmt.Errorf("%w: %s", ErrAuthExpired, errMsg))
		case "account_error":
			s.signalFatal(fmt.Errorf("%w: %s", ErrPremiumRequired, errMsg))
		case "initialization_error", "autoplay_failed":
			s.signalFatal(fmt.Errorf("spotify web player %s: %s", msg.Kind, errMsg))
		}

	case "state_changed":
		s.applyPlayerState(msg)

	case "position_tick":
		s.applyPositionTick(msg)

	case "cmd_result":
		s.mu.Lock()
		ch := s.pendingCmds[msg.ID]
		delete(s.pendingCmds, msg.ID)
		s.mu.Unlock()
		if ch != nil {
			cp := *msg
			ch <- &cp
		}

	case "console":
		if msg.Level == "error" {
			s.log.Warn("Chrome player console error", slog.String("text", msg.Text))
		} else {
			s.log.Debug("Chrome player console", slog.String("level", msg.Level), slog.String("text", msg.Text))
		}
	}
}

func (s *websdkSession) respondTokenRequest(ctx context.Context, conn *websocket.Conn, reqID int64) {
	tokCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	accessToken, err := s.tokens.AccessToken(tokCtx)
	payload := map[string]any{
		"type": "token_response",
		"id":   reqID,
	}
	if err != nil {
		payload["error"] = err.Error()
		if errors.Is(err, ErrAuthExpired) {
			s.signalFatal(err)
		}
	} else {
		payload["token"] = accessToken
	}

	writeCtx, writeCancel := context.WithTimeout(ctx, cmdTimeout)
	defer writeCancel()
	if writeErr := s.writeWSJSON(writeCtx, conn, payload); writeErr != nil {
		s.log.Debug("failed sending token_response to player", slog.Any("err", writeErr))
	}
}

func (s *websdkSession) applyPlayerState(msg *wsInboundMsg) {
	var (
		shouldResetForTrack bool
		shouldResetForStop  bool
	)
	s.mu.Lock()
	prevURI := ""
	if s.track != nil {
		prevURI = s.track.URI
	}

	if msg.Stopped {
		if !s.stopped {
			shouldResetForStop = true
		}
		s.stopped = true
		s.paused = false
		s.buffering = false
		s.contextURI = ""
		s.track = nil
		s.basePosMs = 0
		s.stateUpdatedAt = time.Now()
	} else {
		newURI := ""
		if msg.Track != nil {
			newURI = msg.Track.URI
		}
		if newURI != "" && newURI != prevURI {
			shouldResetForTrack = true
		}
		s.stopped = false
		s.paused = msg.Paused
		s.buffering = msg.Loading
		s.contextURI = msg.ContextURI
		s.basePosMs = msg.PositionMs
		s.stateUpdatedAt = time.Now()
		if !msg.Paused && !msg.Loading {
			s.lastError = ""
		}
		if msg.Volume != nil && !math.IsNaN(*msg.Volume) {
			s.volume = clampFloat(*msg.Volume, 0, 1)
		}
		if msg.Track != nil {
			s.track = &TrackInfo{
				URI:           msg.Track.URI,
				Name:          msg.Track.Name,
				Artists:       append([]string(nil), msg.Track.Artists...),
				Album:         msg.Track.Album,
				AlbumCoverURL: msg.Track.CoverURL,
				PositionMs:    msg.PositionMs,
				DurationMs:    msg.DurationMs,
			}
		} else {
			s.track = nil
		}
	}
	if s.stateNotifyCh != nil {
		close(s.stateNotifyCh)
		s.stateNotifyCh = make(chan struct{})
	}
	cb := s.onStateChange
	var snap *Status
	if cb != nil {
		snap = s.snapshotStatusLocked()
	}
	s.mu.Unlock()

	if shouldResetForStop {
		s.ResetAudioBufferForStop()
	} else if shouldResetForTrack {
		s.ResetAudioBuffer()
	}
	if cb != nil {
		go cb(snap)
	}
}

func (s *websdkSession) applyPositionTick(msg *wsInboundMsg) {
	if msg.URI == "" {
		return
	}
	s.mu.Lock()
	if s.stopped || s.track == nil || s.track.URI != msg.URI {
		s.mu.Unlock()
		return
	}
	if !msg.Paused && !msg.Loading {
		s.basePosMs = msg.PositionMs
		s.stateUpdatedAt = time.Now()
	}
	cb := s.onPositionTick
	s.mu.Unlock()

	if cb != nil {
		go cb(PositionTick{
			TrackURI:   msg.URI,
			PositionMs: msg.PositionMs,
			DurationMs: msg.DurationMs,
			Paused:     msg.Paused,
			Loading:    msg.Loading,
		})
	}
}

func (s *websdkSession) signalFatal(err error) {
	if err == nil {
		return
	}
	s.fatalOnce.Do(func() {
		select {
		case s.fatalCh <- err:
		default:
		}
	})
}

func (s *websdkSession) writeWSJSON(ctx context.Context, conn *websocket.Conn, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.wsWriteMu.Lock()
	defer s.wsWriteMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, data)
}

func (s *websdkSession) sendCommand(ctx context.Context, action string, extra map[string]any) error {
	res, err := s.sendCommandResult(ctx, action, extra)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	return nil
}

func (s *websdkSession) failPendingCmdsLocked() {
	for id, ch := range s.pendingCmds {
		delete(s.pendingCmds, id)
		close(ch)
	}
}

func (s *websdkSession) sendCommandResult(ctx context.Context, action string, extra map[string]any) (*wsInboundMsg, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("spotify session is closed")
	}
	conn := s.ws
	if conn == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("spotify web player is not connected")
	}
	s.nextCmdID++
	id := s.nextCmdID
	resCh := make(chan *wsInboundMsg, 1)
	if s.pendingCmds == nil {
		s.pendingCmds = make(map[int64]chan *wsInboundMsg)
	}
	s.pendingCmds[id] = resCh
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.pendingCmds, id)
		s.mu.Unlock()
	}()

	payload := map[string]any{
		"type":   "cmd",
		"id":     id,
		"action": action,
	}
	for k, v := range extra {
		payload[k] = v
	}

	if err := s.writeWSJSON(ctx, conn, payload); err != nil {
		return nil, err
	}

	select {
	case res, ok := <-resCh:
		if !ok {
			return nil, fmt.Errorf("spotify web player disconnected while awaiting %s", action)
		}
		if res == nil {
			return nil, fmt.Errorf("empty cmd_result from spotify player")
		}
		return res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *websdkSession) fetchLiveState(ctx context.Context) (*wsInboundMsg, error) {
	if s.testLiveStateFn != nil {
		return s.testLiveStateFn(ctx)
	}
	s.mu.Lock()
	hasWS := s.ws != nil && !s.closed
	s.mu.Unlock()
	if !hasWS {
		return nil, fmt.Errorf("spotify web player is not connected")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	liveCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return s.sendCommandResult(liveCtx, "get_state", nil)
}

func (s *websdkSession) Status(ctx context.Context) (*Status, error) {
	if live, err := s.fetchLiveState(ctx); err == nil && live != nil && live.OK {
		s.mu.Lock()
		if !live.Stopped && s.track != nil && (live.URI == "" || s.track.URI == live.URI) {
			s.basePosMs = live.PositionMs
			s.paused = live.Paused
			s.buffering = live.Loading
			s.stateUpdatedAt = time.Now()
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotStatusLocked(), nil
}

func (s *websdkSession) currentPosMsLocked() int64 {
	if s.track == nil {
		return 0
	}
	pos := s.basePosMs
	if !s.stopped && !s.paused && !s.buffering && !s.stateUpdatedAt.IsZero() {
		pos += time.Since(s.stateUpdatedAt).Milliseconds()
	}
	if pos < 0 {
		pos = 0
	}
	if s.track.DurationMs > 0 && pos > int64(s.track.DurationMs) {
		pos = int64(s.track.DurationMs)
	}
	return pos
}

func (s *websdkSession) snapshotStatusLocked() *Status {
	out := &Status{
		Connected:   s.connected,
		Username:    s.username,
		DeviceName:  s.deviceName,
		Stopped:     s.stopped,
		Paused:      s.paused,
		Buffering:   s.buffering,
		Volume:      uint32(math.Round(s.volume * 100)),
		VolumeSteps: 100,
		ContextURI:  s.contextURI,
		LastError:   s.lastError,
	}
	if s.track != nil {
		cp := *s.track
		cp.Artists = append([]string(nil), s.track.Artists...)
		cp.PositionMs = s.currentPosMsLocked()
		out.Track = &cp
	}
	return out
}

func (s *websdkSession) OnStateChange(fn func(*Status)) {
	s.mu.Lock()
	s.onStateChange = fn
	s.mu.Unlock()
}

func (s *websdkSession) OnPositionTick(fn func(PositionTick)) {
	s.mu.Lock()
	s.onPositionTick = fn
	s.mu.Unlock()
}

func (s *websdkSession) AudioStats() audio.Stats {
	if s.pipeline == nil {
		return audio.Stats{}
	}
	return s.pipeline.Stats()
}

func (s *websdkSession) ResetAudioIntervalStats() {
	if s.pipeline != nil {
		s.pipeline.ResetIntervalStats()
	}
}

func (s *websdkSession) ResetAudioBuffer() {
	if s.pipeline != nil {
		s.pipeline.ResetBuffer()
	}
}

func (s *websdkSession) ResetAudioBufferForStop() {
	if s.pipeline != nil {
		s.pipeline.ResetBufferForStop()
	}
}

func (s *websdkSession) PulseSinkName() string {
	return s.sinkName
}

func (s *websdkSession) IsAudioOnly() bool {
	return false
}

// PauseSpotifyOnly pauses Spotify playback without resetting the shared audio pipeline buffer
// (safe to call while SoundCloud is actively streaming into the same sink).
func (s *websdkSession) PauseSpotifyOnly(ctx context.Context) error {
	if err := s.sendCommand(ctx, "pause", nil); err == nil {
		return nil
	}
	s.mu.Lock()
	deviceID := s.deviceID
	closed := s.closed
	s.mu.Unlock()
	if closed || s.manager == nil || s.manager.playerAPI == nil || s.tokens == nil {
		return fmt.Errorf("spotify session unavailable for pause")
	}
	_, err := s.doWithTokenRetry(ctx, func(tok string) error {
		return s.manager.playerAPI.Pause(ctx, tok, deviceID)
	})
	return err
}

// SetSpotifyAudioMuted mutes or unmutes Chrome's PulseAudio sink-input(s) on this session's sink
// so Spotify audio cannot bleed over SoundCloud playback.
func (s *websdkSession) SetSpotifyAudioMuted(ctx context.Context, muted bool) error {
	var pid int
	if s.chromeCmd != nil && s.chromeCmd.Process != nil {
		pid = s.chromeCmd.Process.Pid
	}
	return setSinkSpotifyInputsMute(ctx, s.sinkName, pid, muted)
}

// ResolveSpotifyItem parses a Spotify track/episode URL or URI and fetches display metadata
// without enqueuing it on Spotify's native queue.
func (s *websdkSession) ResolveSpotifyItem(ctx context.Context, rawInput string) (*QueueResult, error) {
	resolved, err := resolveShortSpotifyURL(ctx, s.manager.playerAPI.httpClient, rawInput)
	if err != nil {
		return nil, err
	}
	uri, kind, id, err := ParseTrackOrEpisodeURI(resolved)
	if err != nil {
		return nil, err
	}
	token, _ := s.tokens.AccessToken(ctx)
	titleCtx, titleCancel := context.WithTimeout(ctx, 3*time.Second)
	title, artists, durationMs, thumbURL := s.manager.playerAPI.FetchTrackMeta(titleCtx, token, kind, id)
	titleCancel()

	return &QueueResult{
		URI:          uri,
		Title:        title,
		Artists:      artists,
		DurationMs:   durationMs,
		ThumbnailURL: thumbURL,
	}, nil
}

// SearchSpotifyTrack searches Spotify for a track matching the given title, artist, and expected duration.
func (s *websdkSession) SearchSpotifyTrack(ctx context.Context, title, artist string, expectedDurationMs int64) (*QueueResult, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("spotify session is closed")
	}
	if s.manager == nil || s.manager.playerAPI == nil || s.tokens == nil {
		return nil, fmt.Errorf("spotify session unavailable for search")
	}

	var res *QueueResult
	_, err := s.doWithTokenRetry(ctx, func(tok string) error {
		var searchErr error
		res, searchErr = s.manager.playerAPI.SearchTrack(ctx, tok, title, artist, expectedDurationMs)
		return searchErr
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// PlayTrackURI starts playback of a single Spotify track or episode URI on this session's device.
func (s *websdkSession) PlayTrackURI(ctx context.Context, uri string) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("spotify session is closed")
	}
	return s.startPlayWithRetries(ctx, "", uri, 0)
}

func (s *websdkSession) SetAudioBitrate(bitrate int) error {
	if s.pipeline == nil {
		return fmt.Errorf("audio pipeline is not initialized")
	}
	return s.pipeline.SetBitrate(bitrate)
}

func (s *websdkSession) AudioBitrate() int {
	if s.pipeline == nil {
		return audio.DefaultOpusBitrate
	}
	return s.pipeline.Bitrate()
}

func (s *websdkSession) AuthPrompt() *AuthPrompt {
	return nil
}

func (s *websdkSession) Pause(ctx context.Context) error {
	err := s.sendCommand(ctx, "pause", nil)
	if err == nil {
		s.ResetAudioBufferForStop()
	}
	return err
}

func (s *websdkSession) Resume(ctx context.Context) error {
	return s.sendCommand(ctx, "resume", nil)
}

func (s *websdkSession) Next(ctx context.Context) error {
	return s.sendCommand(ctx, "next", nil)
}

func (s *websdkSession) Previous(ctx context.Context) error {
	return s.sendCommand(ctx, "previous", nil)
}

func (s *websdkSession) doWithTokenRetry(ctx context.Context, fn func(token string) error) (string, error) {
	token, err := s.tokens.AccessToken(ctx)
	if err != nil {
		return "", err
	}

	err = fn(token)
	if errors.Is(err, ErrAuthExpired) {
		s.tokens.Invalidate()
		freshTok, refreshErr := s.tokens.AccessToken(ctx)
		if refreshErr != nil {
			return "", refreshErr
		}
		token = freshTok
		err = fn(token)
	}
	return token, err
}

func (s *websdkSession) Queue(ctx context.Context, rawInput string) (*QueueResult, error) {
	resolved, err := resolveShortSpotifyURL(ctx, s.manager.playerAPI.httpClient, rawInput)
	if err != nil {
		return nil, err
	}
	uri, kind, id, err := ParseTrackOrEpisodeURI(resolved)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	closed := s.closed
	deviceID := s.deviceID
	stopped := s.stopped
	s.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("spotify session is closed")
	}

	api := s.manager.playerAPI
	var startedDirect bool
	token, err := s.doWithTokenRetry(ctx, func(tok string) error {
		if stopped {
			startedDirect = true
			return api.StartPlayback(ctx, tok, deviceID, uri)
		}
		callErr := api.AddToQueue(ctx, tok, deviceID, uri)
		if errors.Is(callErr, errNoActiveDevice) {
			startedDirect = true
			return api.StartPlayback(ctx, tok, deviceID, uri)
		}
		startedDirect = false
		return callErr
	})
	if err != nil {
		if errors.Is(err, errNoActiveDevice) {
			return nil, fmt.Errorf("Spotify device %q is not active yet; try again in a moment", s.deviceName)
		}
		return nil, err
	}

	titleCtx, titleCancel := context.WithTimeout(ctx, 2*time.Second)
	title, artists := api.FetchDisplayTitle(titleCtx, token, kind, id)
	titleCancel()

	return &QueueResult{
		URI:           uri,
		Title:         title,
		Artists:       artists,
		StartedDirect: startedDirect,
	}, nil
}

func (s *websdkSession) Seek(ctx context.Context, positionMs int64) error {
	if positionMs < 0 {
		positionMs = 0
	}
	if s.testSeekFn != nil {
		return s.testSeekFn(ctx, positionMs)
	}

	s.mu.Lock()
	closed := s.closed
	deviceID := s.deviceID
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("spotify session is closed")
	}

	if err := s.sendCommand(ctx, "seek", map[string]any{"position_ms": positionMs}); err == nil {
		s.mu.Lock()
		if !s.stopped && s.track != nil {
			s.basePosMs = positionMs
			s.stateUpdatedAt = time.Now()
		}
		s.mu.Unlock()
		s.ResetAudioBuffer()
		return nil
	}

	if s.manager == nil || s.manager.playerAPI == nil || s.tokens == nil {
		return fmt.Errorf("spotify web player seek failed and Web API unavailable")
	}
	_, apiErr := s.doWithTokenRetry(ctx, func(tok string) error {
		return s.manager.playerAPI.Seek(ctx, tok, deviceID, positionMs)
	})
	if apiErr == nil {
		s.ResetAudioBuffer()
	}
	return apiErr
}

func (s *websdkSession) ResumePlayback(ctx context.Context, contextURI, trackURI string, positionMs int64) error {
	if contextURI == "" && trackURI == "" {
		return nil
	}
	if positionMs < 0 {
		positionMs = 0
	}

	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("spotify session is closed")
	}

	if err := s.startPlayWithRetries(ctx, contextURI, trackURI, positionMs); err != nil {
		return err
	}

	if positionMs > 2000 {
		if err := s.ensureResumedPosition(ctx, contextURI, trackURI, positionMs); err != nil {
			return err
		}
	}
	return nil
}

func (s *websdkSession) startPlayWithRetries(ctx context.Context, contextURI, trackURI string, positionMs int64) error {
	if contextURI == "" && trackURI != "" && s.testPlayTrackFn != nil {
		return s.testPlayTrackFn(ctx, trackURI, positionMs)
	}

	s.mu.Lock()
	deviceID := s.deviceID
	s.mu.Unlock()

	api := s.manager.playerAPI
	backoffs := []time.Duration{
		500 * time.Millisecond,
		1000 * time.Millisecond,
		1500 * time.Millisecond,
		2000 * time.Millisecond,
	}

	var err error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		_, err = s.doWithTokenRetry(ctx, func(tok string) error {
			return api.ResumePlayback(ctx, tok, deviceID, contextURI, trackURI, positionMs)
		})
		if !errors.Is(err, errNoActiveDevice) || attempt == len(backoffs) {
			break
		}

		timer := time.NewTimer(backoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if errors.Is(err, errNoActiveDevice) {
		return fmt.Errorf("Spotify device %q is not active yet; try again in a moment", s.deviceName)
	}
	return err
}

func (s *websdkSession) ensureResumedPosition(ctx context.Context, contextURI, trackURI string, positionMs int64) error {
	activeURI, _, activeOK := s.waitForTrackState(ctx, "", 3500*time.Millisecond)

	if trackURI != "" && (!activeOK || activeURI != trackURI) && contextURI != "" {
		if s.log != nil {
			s.log.Warn(
				"resumed context landed on different track; retrying direct track playback",
				slog.String("expected_uri", trackURI),
				slog.String("actual_uri", activeURI),
				slog.Int64("position_ms", positionMs),
			)
		}
		if playErr := s.startPlayWithRetries(ctx, "", trackURI, positionMs); playErr != nil {
			if s.log != nil {
				s.log.Warn("direct track fallback during resume failed", slog.String("track_uri", trackURI), slog.Any("err", playErr))
			}
		} else {
			_, _, _ = s.waitForTrackState(ctx, trackURI, 2500*time.Millisecond)
		}
	}

	_, landedPos := s.readLandedPosition(ctx)
	if absDiffInt64(landedPos, positionMs) <= 3000 {
		if s.log != nil {
			s.log.Info(
				"verified resumed playback position",
				slog.String("track_uri", trackURI),
				slog.Int64("target_ms", positionMs),
				slog.Int64("landed_ms", landedPos),
			)
		}
		return nil
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		notifyCh := s.snapshotNotifyCh()

		seekCtx, seekCancel := context.WithTimeout(ctx, 3*time.Second)
		seekErr := s.Seek(seekCtx, positionMs)
		seekCancel()
		if seekErr != nil && s.log != nil {
			s.log.Warn(
				"seek attempt during resume failed",
				slog.Int("attempt", attempt),
				slog.Int64("target_ms", positionMs),
				slog.Any("err", seekErr),
			)
		}

		s.waitNotifyOrDelay(ctx, notifyCh, 350*time.Millisecond)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		_, landedPos = s.readLandedPosition(ctx)
		if seekErr == nil && absDiffInt64(landedPos, positionMs) <= 4000 {
			if s.log != nil {
				s.log.Info(
					"corrected resumed playback position via seek",
					slog.String("track_uri", trackURI),
					slog.Int64("target_ms", positionMs),
					slog.Int64("landed_ms", landedPos),
					slog.Int("attempt", attempt),
				)
			}
			return nil
		}
	}

	if s.log != nil {
		s.log.Warn(
			"resumed playback position remained off after seek retries",
			slog.String("track_uri", trackURI),
			slog.Int64("target_ms", positionMs),
			slog.Int64("landed_ms", landedPos),
		)
	}
	return nil
}

func (s *websdkSession) waitForTrackState(ctx context.Context, expectedURI string, maxWait time.Duration) (string, int64, bool) {
	deadline := time.Now().Add(maxWait)
	for {
		s.mu.Lock()
		closed := s.closed
		ready := !closed && !s.stopped && !s.buffering && s.track != nil && s.track.URI != "" &&
			(expectedURI == "" || s.track.URI == expectedURI)
		var curURI string
		var curPos int64
		if ready {
			curURI = s.track.URI
			curPos = s.currentPosMsLocked()
		}
		ch := s.stateNotifyCh
		s.mu.Unlock()

		if ready {
			return curURI, curPos, true
		}
		if closed {
			return "", 0, false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return "", 0, false
		}
		timer := time.NewTimer(rem)
		if ch == nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", 0, false
			case <-timer.C:
				return "", 0, false
			}
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, false
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return "", 0, false
		}
	}
}

func (s *websdkSession) readLandedPosition(ctx context.Context) (string, int64) {
	if live, err := s.fetchLiveState(ctx); err == nil && live != nil && live.OK && !live.Stopped {
		return live.URI, live.PositionMs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.track == nil {
		return "", 0
	}
	return s.track.URI, s.currentPosMsLocked()
}

func (s *websdkSession) snapshotNotifyCh() <-chan struct{} {
	s.mu.Lock()
	ch := s.stateNotifyCh
	s.mu.Unlock()
	return ch
}

func (s *websdkSession) waitNotifyOrDelay(ctx context.Context, ch <-chan struct{}, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	if ch == nil {
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return
	}
	select {
	case <-ctx.Done():
	case <-ch:
	case <-timer.C:
	}
}

func absDiffInt64(a, b int64) int64 {
	if a >= b {
		return a - b
	}
	return b - a
}

func (s *websdkSession) SetVolume(ctx context.Context, percent int) error {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	vol := float64(percent) / 100.0
	if err := s.sendCommand(ctx, "set_volume", map[string]any{"volume": vol}); err != nil {
		return err
	}
	s.mu.Lock()
	s.volume = vol
	s.mu.Unlock()
	return nil
}

func (s *websdkSession) DeviceName() string {
	return s.deviceName
}

func (s *websdkSession) NewFrameProvider() voice.OpusFrameProvider {
	return s.pipeline.NewFrameProvider()
}

func (s *websdkSession) Close(_ context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		discCtx, discCancel := context.WithTimeout(context.Background(), 1*time.Second)
		_ = s.sendCommand(discCtx, "disconnect", nil)
		discCancel()

		s.mu.Lock()
		s.closed = true
		conn := s.ws
		s.ws = nil
		for id, ch := range s.pendingCmds {
			delete(s.pendingCmds, id)
			ch <- &wsInboundMsg{OK: false, Error: "spotify session closed"}
		}
		if s.stateNotifyCh != nil {
			close(s.stateNotifyCh)
			s.stateNotifyCh = nil
		}
		s.mu.Unlock()

		s.manager.unregisterSession(s.sessionToken)
		if conn != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "session closed")
		}

		s.stopChromeProcess()

		if s.pipeline != nil {
			if err := s.pipeline.Close(); err != nil {
				closeErr = err
			}
		}

		unloadCtx, unloadCancel := context.WithTimeout(context.Background(), sessionStopTimeout)
		if err := unloadModule(unloadCtx, s.sinkModuleID); err != nil && closeErr == nil {
			closeErr = err
		}
		unloadCancel()

		if s.profileDir != "" {
			if err := os.RemoveAll(s.profileDir); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (s *websdkSession) stopChromeProcess() {
	if s.chromeCmd == nil || s.chromeCmd.Process == nil {
		return
	}
	select {
	case <-s.chromeDone:
		return
	default:
	}

	pid := s.chromeCmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-s.chromeDone:
		return
	case <-time.After(2 * time.Second):
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-s.chromeDone:
	case <-time.After(1 * time.Second):
	}
}

func sanitizeKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "guild"
	}
	return b.String()
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func withEnvOverrides(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, ov := range overrides {
		if idx := strings.IndexByte(ov, '='); idx > 0 {
			keys[ov[:idx]] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			if _, drop := keys[entry[:idx]]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	return append(out, overrides...)
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
