//go:build !windows

package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultYTBrowserIdleTimeout  = 5 * time.Minute
	defaultYTBrowserPollInterval = 250 * time.Millisecond
	defaultYTBrowserStartTimeout = 25 * time.Second
)

var ytAdBlockedURLPatterns = []string{
	"*://*.doubleclick.net/*",
	"*://*.googlesyndication.com/*",
	"*://*.googleadservices.com/*",
	"*://googleads.g.doubleclick.net/*",
	"*://www.youtube.com/api/stats/ads*",
	"*://www.youtube.com/pagead/*",
	"*://www.youtube.com/ptracking*",
	"*://www.youtube.com/get_midroll_*",
}

// YouTubeBrowserConfig configures the per-guild lazy-spawned headless Chrome YouTube player.
type YouTubeBrowserConfig struct {
	ChromeBin     string
	ChromeDisplay string
	IdleTimeout   time.Duration
	CookieLookup  CookieLookup
	Log           *slog.Logger
}

type ytBrowserChromeLaunch struct {
	cdp    *cdpClient
	kill   func()
	exited <-chan struct{}
}

type ytChromeInstance struct {
	sinkName   string
	profileDir string
	cdp        *cdpClient
	killChrome func()
	exited     <-chan struct{}

	mu              sync.Mutex
	closed          bool
	inUse           bool
	idleTimer       *time.Timer
	cookieInit      bool
	cookieOwnerID   string
	cookieUpdatedAt time.Time
	activeCancel    context.CancelFunc
}

func (inst *ytChromeInstance) close() {
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return
	}
	inst.closed = true
	if inst.idleTimer != nil {
		inst.idleTimer.Stop()
		inst.idleTimer = nil
	}
	cancel := inst.activeCancel
	inst.activeCancel = nil
	inst.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if inst.cdp != nil {
		_ = inst.cdp.Close()
	}
	if inst.killChrome != nil {
		inst.killChrome()
	}
	if inst.profileDir != "" {
		_ = os.RemoveAll(inst.profileDir)
	}
}

// YouTubeBrowserPlayer streams YouTube audio into per-guild PulseAudio null sinks using
// lazy-spawned headless Google Chrome instances controlled via CDP.
type YouTubeBrowserPlayer struct {
	cfg          YouTubeBrowserConfig
	log          *slog.Logger
	pollInterval time.Duration
	startTimeout time.Duration

	// Optional test seam for launching a mock CDP Chrome target.
	launchChromeFn func(ctx context.Context, sinkName, profileDir string) (*ytBrowserChromeLaunch, error)

	mu        sync.Mutex
	closed    bool
	instances map[string]*ytChromeInstance
}

// NewYouTubeBrowserPlayer creates a YouTubeBrowserPlayer for Linux/Docker environments.
func NewYouTubeBrowserPlayer(cfg YouTubeBrowserConfig) *YouTubeBrowserPlayer {
	if strings.TrimSpace(cfg.ChromeBin) == "" {
		cfg.ChromeBin = "google-chrome-stable"
	}
	if strings.TrimSpace(cfg.ChromeDisplay) == "" {
		cfg.ChromeDisplay = ":99"
	}
	if cfg.IdleTimeout < 0 {
		cfg.IdleTimeout = defaultYTBrowserIdleTimeout
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	p := &YouTubeBrowserPlayer{
		cfg:          cfg,
		log:          log.With("component", "youtube-browser"),
		pollInterval: defaultYTBrowserPollInterval,
		startTimeout: defaultYTBrowserStartTimeout,
		instances:    make(map[string]*ytChromeInstance),
	}
	p.launchChromeFn = p.launchChrome
	return p
}

// Start begins streaming a YouTube URL into sinkName using the guild's headless Chrome instance.
func (p *YouTubeBrowserPlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return p.StartWithOptions(parentCtx, StartOptions{
		Source:        SourceYouTube,
		SinkName:      sinkName,
		TrackURL:      trackURL,
		InitialVolume: initialVolume,
	}, onFinish)
}

type ytPlayerProbeState struct {
	Ready         bool   `json:"ready"`
	State         int    `json:"state"`
	AdShowing     bool   `json:"adShowing"`
	CurrentTimeMs int64  `json:"currentTimeMs"`
	DurationMs    int64  `json:"durationMs"`
	Paused        bool   `json:"paused"`
	Ended         bool   `json:"ended"`
	ErrorCode     int    `json:"errorCode"`
	ErrorMessage  string `json:"errorMessage"`
}

// StartWithOptions opens opts.TrackURL in a per-sink Chrome instance (reusing an existing warm
// instance if available), applies per-user SQLite cookies, enables ad blocking/muting, and
// returns a live-controllable PlaybackHandle.
func (p *YouTubeBrowserPlayer) StartWithOptions(
	parentCtx context.Context,
	opts StartOptions,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	sinkName := strings.TrimSpace(opts.SinkName)
	trackURL := strings.TrimSpace(opts.TrackURL)
	if sinkName == "" {
		return nil, fmt.Errorf("missing PulseAudio sink name")
	}
	if trackURL == "" {
		return nil, fmt.Errorf("missing track URL")
	}
	if videoID, ok := ExtractYouTubeVideoID(trackURL); ok {
		trackURL = CanonicalYouTubeURL(videoID)
	}
	if opts.StartPosMs < 0 {
		opts.StartPosMs = 0
	}

	inst, err := p.acquireInstance(parentCtx, sinkName)
	if err != nil {
		return nil, err
	}

	// Stop any previous playback loop on this sink's Chrome before starting the new track.
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return nil, fmt.Errorf("YouTube browser instance closed")
	}
	if inst.idleTimer != nil {
		inst.idleTimer.Stop()
		inst.idleTimer = nil
	}
	prevCancel := inst.activeCancel
	inst.inUse = true
	inst.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

	if err := p.syncInstanceCookies(parentCtx, inst, opts.CookieUserIDs); err != nil {
		p.log.Warn("failed syncing YouTube cookies to Chrome", slog.String("sink", sinkName), slog.Any("err", err))
	}

	navCtx, navCancel := context.WithTimeout(parentCtx, 10*time.Second)
	_, navErr := inst.cdp.Call(navCtx, "Page.navigate", map[string]any{"url": trackURL})
	navCancel()
	if navErr != nil {
		// Instance may have died; drop it and retry once on a fresh Chrome instance.
		p.removeAndCloseInstance(sinkName, inst)
		inst, err = p.acquireInstance(parentCtx, sinkName)
		if err != nil {
			return nil, fmt.Errorf("restart YouTube Chrome after navigate failure: %w", err)
		}
		inst.mu.Lock()
		inst.inUse = true
		inst.mu.Unlock()
		_ = p.syncInstanceCookies(parentCtx, inst, opts.CookieUserIDs)
		navCtx2, navCancel2 := context.WithTimeout(parentCtx, 10*time.Second)
		_, navErr = inst.cdp.Call(navCtx2, "Page.navigate", map[string]any{"url": trackURL})
		navCancel2()
		if navErr != nil {
			p.removeAndCloseInstance(sinkName, inst)
			return nil, fmt.Errorf("navigate YouTube track in Chrome: %w", navErr)
		}
	}

	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})

	inst.mu.Lock()
	inst.activeCancel = cancel
	inst.mu.Unlock()

	var (
		targetVol     atomic.Int32
		userPaused    atomic.Bool
		seekPendingMs atomic.Int64
		seekApplied   atomic.Bool
		reportedDur   atomic.Bool
	)
	targetVol.Store(int32(clampVolumePercent(opts.InitialVolume)))
	if opts.StartPosMs > 0 {
		seekPendingMs.Store(opts.StartPosMs)
	} else {
		seekApplied.Store(true)
	}

	applyVolume := func(pct int) {
		pVal := clampVolumePercent(pct)
		targetVol.Store(int32(pVal))
		go func(v int) {
			cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
			defer ccancel()
			expr := fmt.Sprintf(`(() => {
				const p = document.getElementById('movie_player');
				const vid = document.querySelector('video');
				const isAd = p && (p.classList.contains('ad-showing') || p.classList.contains('ad-interrupting'));
				if (p && typeof p.setVolume === 'function') p.setVolume(%d);
				if (vid) {
					vid.volume = %f;
					if (!isAd) {
						vid.muted = %v;
						if (%d > 0 && p && typeof p.unMute === 'function') p.unMute();
					}
				}
			})()`, v, float64(v)/100.0, v == 0, v)
			_ = inst.cdp.EvalJSON(cctx, expr, nil)
		}(pVal)
	}

	pauseFn := func(callCtx context.Context) (int64, error) {
		userPaused.Store(true)
		var posMs int64
		cctx, ccancel := context.WithTimeout(callCtx, 3*time.Second)
		defer ccancel()
		err := inst.cdp.EvalJSON(cctx, `(() => {
			const p = document.getElementById('movie_player');
			const vid = document.querySelector('video');
			let pos = 0;
			if (p && typeof p.getCurrentTime === 'function') pos = Math.round((Number(p.getCurrentTime()) || 0) * 1000);
			else if (vid) pos = Math.round((Number(vid.currentTime) || 0) * 1000);
			if (p && typeof p.pauseVideo === 'function') p.pauseVideo();
			else if (vid) vid.pause();
			return pos;
		})()`, &posMs)
		return posMs, err
	}

	resumeFn := func(callCtx context.Context) error {
		userPaused.Store(false)
		cctx, ccancel := context.WithTimeout(callCtx, 3*time.Second)
		defer ccancel()
		return inst.cdp.EvalJSON(cctx, `(() => {
			const p = document.getElementById('movie_player');
			const vid = document.querySelector('video');
			if (p && typeof p.playVideo === 'function') p.playVideo();
			else if (vid) vid.play();
		})()`, nil)
	}

	seekFn := func(callCtx context.Context, posMs int64) error {
		seekApplied.Store(true)
		cctx, ccancel := context.WithTimeout(callCtx, 3*time.Second)
		defer ccancel()
		sec := float64(posMs) / 1000.0
		return inst.cdp.EvalJSON(cctx, fmt.Sprintf(`(() => {
			const p = document.getElementById('movie_player');
			const vid = document.querySelector('video');
			if (p && typeof p.seekTo === 'function') p.seekTo(%f, true);
			else if (vid) vid.currentTime = %f;
		})()`, sec, sec), nil)
	}

	handle := NewLivePlaybackHandle(cancel, done, opts.InitialVolume, opts.StartPosMs, applyVolume, pauseFn, resumeFn, seekFn)

	go func() {
		defer close(done)
		defer cancel()

		pollInterval := p.pollInterval
		if pollInterval <= 0 {
			pollInterval = defaultYTBrowserPollInterval
		}
		startTimeout := p.startTimeout
		if startTimeout <= 0 {
			startTimeout = defaultYTBrowserStartTimeout
		}

		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()

		startedAt := time.Now()
		var (
			observedPlaying bool
			naturalEOF      bool
			playErr         error
			instanceDied    bool
		)

		for {
			select {
			case <-ctx.Done():
				goto finish
			case <-inst.exited:
				instanceDied = true
				playErr = fmt.Errorf("YouTube Chrome process exited unexpectedly")
				goto finish
			case <-inst.cdp.Done():
				instanceDied = true
				playErr = fmt.Errorf("YouTube Chrome CDP connection closed")
				goto finish
			case <-ticker.C:
			}

			probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
			var st ytPlayerProbeState
			probeExpr := buildYTPlayerProbeJS(int(targetVol.Load()), userPaused.Load(), !seekApplied.Load(), float64(seekPendingMs.Load())/1000.0)
			err := inst.cdp.EvalJSON(probeCtx, probeExpr, &st)
			probeCancel()
			if err != nil {
				if ctx.Err() != nil {
					goto finish
				}
				continue
			}

			if st.ErrorMessage != "" {
				playErr = formatYouTubeBrowserError(st.ErrorMessage, len(opts.CookieUserIDs) > 0)
				goto finish
			}

			if !st.AdShowing {
				if !seekApplied.Load() && st.Ready && (st.State == 1 || st.State == 2 || st.State == 3) {
					seekApplied.Store(true)
				}
				if st.DurationMs > 0 && !reportedDur.Swap(true) && opts.OnDuration != nil {
					opts.OnDuration(st.DurationMs)
				}
				if st.State == 1 || (st.Ready && !st.Paused && !st.Ended && st.CurrentTimeMs > 0) {
					observedPlaying = true
				}
				if st.CurrentTimeMs >= 0 && (observedPlaying || st.CurrentTimeMs > 0) {
					handle.posMs.Store(st.CurrentTimeMs)
				}

				nearTail := st.DurationMs > 0 && st.CurrentTimeMs >= st.DurationMs-1500
				if observedPlaying && (st.State == 0 || st.Ended || (st.Paused && nearTail && !userPaused.Load())) {
					naturalEOF = true
					goto finish
				}
			}

			if !observedPlaying && !st.AdShowing && !userPaused.Load() && time.Since(startedAt) >= startTimeout {
				playErr = fmt.Errorf("timed out waiting for YouTube playback to start in Chrome")
				goto finish
			}
		}

	finish:
		if instanceDied {
			p.removeAndCloseInstance(sinkName, inst)
		} else {
			p.parkInstance(sinkName, inst, cancel)
		}

		if handle.stopped.Load() || parentCtx.Err() != nil {
			return
		}
		if onFinish != nil {
			onFinish(naturalEOF && playErr == nil, playErr)
		}
	}()

	return handle, nil
}

func (p *YouTubeBrowserPlayer) parkInstance(sinkName string, inst *ytChromeInstance, myCancel context.CancelFunc) {
	// Navigate to about:blank so Chrome stops decoding video/audio and autoplay cannot fire.
	parkCtx, parkCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = inst.cdp.EvalJSON(parkCtx, `(() => {
		const p = document.getElementById('movie_player');
		const vid = document.querySelector('video');
		if (p && typeof p.stopVideo === 'function') p.stopVideo();
		if (vid) { vid.pause(); vid.muted = true; }
	})()`, nil)
	_, _ = inst.cdp.Call(parkCtx, "Page.navigate", map[string]any{"url": "about:blank"})
	parkCancel()

	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return
	}
	inst.inUse = false
	if inst.idleTimer != nil {
		inst.idleTimer.Stop()
		inst.idleTimer = nil
	}
	if p.cfg.IdleTimeout > 0 {
		inst.idleTimer = time.AfterFunc(p.cfg.IdleTimeout, func() {
			p.log.Info("closing idle YouTube Chrome instance", slog.String("sink", sinkName))
			p.removeAndCloseInstance(sinkName, inst)
		})
	}
	inst.mu.Unlock()
	_ = myCancel
}

func (p *YouTubeBrowserPlayer) acquireInstance(ctx context.Context, sinkName string) (*ytChromeInstance, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("YouTube browser player is closed")
	}
	existing := p.instances[sinkName]
	p.mu.Unlock()

	if existing != nil {
		select {
		case <-existing.exited:
			p.removeAndCloseInstance(sinkName, existing)
		case <-existing.cdp.Done():
			p.removeAndCloseInstance(sinkName, existing)
		default:
			return existing, nil
		}
	}

	profileDir, err := os.MkdirTemp("", "musicbot-yt-*")
	if err != nil {
		return nil, fmt.Errorf("create temp YouTube Chrome profile: %w", err)
	}

	launchCtx, launchCancel := context.WithTimeout(ctx, 20*time.Second)
	launched, err := p.launchChromeFn(launchCtx, sinkName, profileDir)
	launchCancel()
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, err
	}

	setupCtx, setupCancel := context.WithTimeout(ctx, 5*time.Second)
	_, _ = launched.cdp.Call(setupCtx, "Page.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Network.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Runtime.enable", nil)
	_, _ = launched.cdp.Call(setupCtx, "Network.setBlockedURLs", map[string]any{
		"urls": ytAdBlockedURLPatterns,
	})
	setupCancel()

	inst := &ytChromeInstance{
		sinkName:   sinkName,
		profileDir: profileDir,
		cdp:        launched.cdp,
		killChrome: launched.kill,
		exited:     launched.exited,
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		inst.close()
		return nil, fmt.Errorf("YouTube browser player is closed")
	}
	if prev := p.instances[sinkName]; prev != nil {
		p.mu.Unlock()
		inst.close()
		return prev, nil
	}
	p.instances[sinkName] = inst
	p.mu.Unlock()

	p.log.Info("launched headless YouTube Chrome instance", slog.String("sink", sinkName))
	return inst, nil
}

func (p *YouTubeBrowserPlayer) syncInstanceCookies(ctx context.Context, inst *ytChromeInstance, userIDs []string) error {
	var (
		ownerID   string
		cookies   []BrowserCookie
		updatedAt time.Time
		err       error
	)
	if p.cfg.CookieLookup != nil && len(userIDs) > 0 {
		ownerID, cookies, updatedAt, err = p.cfg.CookieLookup.LoadUserYouTubeCookies(ctx, userIDs...)
		if err != nil {
			return err
		}
	}

	inst.mu.Lock()
	unchanged := inst.cookieInit && inst.cookieOwnerID == ownerID && inst.cookieUpdatedAt.Equal(updatedAt)
	inst.mu.Unlock()
	if unchanged {
		return nil
	}

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if _, err := inst.cdp.Call(cctx, "Network.clearBrowserCookies", nil); err != nil {
		return err
	}
	toSet := append([]BrowserCookie{}, BaselineYouTubeConsentCookies()...)
	if len(cookies) > 0 {
		toSet = append(toSet, cookies...)
	}
	if params := ToCDPCookieParams(toSet); len(params) > 0 {
		if _, err := inst.cdp.Call(cctx, "Network.setCookies", map[string]any{"cookies": params}); err != nil {
			return err
		}
	}

	inst.mu.Lock()
	inst.cookieInit = true
	inst.cookieOwnerID = ownerID
	inst.cookieUpdatedAt = updatedAt
	inst.mu.Unlock()
	return nil
}

// ClearUserCookies clears browser cookies on any live Chrome instance currently holding discordUserID's session.
func (p *YouTubeBrowserPlayer) ClearUserCookies(discordUserID string) {
	uid := strings.TrimSpace(discordUserID)
	if uid == "" {
		return
	}
	p.mu.Lock()
	list := make([]*ytChromeInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	p.mu.Unlock()

	for _, inst := range list {
		inst.mu.Lock()
		matches := inst.cookieOwnerID == uid
		if matches {
			inst.cookieOwnerID = ""
			inst.cookieUpdatedAt = time.Time{}
			inst.cookieInit = false
		}
		inst.mu.Unlock()
		if matches && inst.cdp != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = inst.cdp.Call(cctx, "Network.clearBrowserCookies", nil)
			cancel()
		}
	}
}

// CloseSink tears down the headless Chrome instance associated with sinkName.
func (p *YouTubeBrowserPlayer) CloseSink(sinkName string) {
	sinkName = strings.TrimSpace(sinkName)
	if sinkName == "" {
		return
	}
	p.mu.Lock()
	inst := p.instances[sinkName]
	delete(p.instances, sinkName)
	p.mu.Unlock()
	if inst != nil {
		inst.close()
	}
}

func (p *YouTubeBrowserPlayer) removeAndCloseInstance(sinkName string, target *ytChromeInstance) {
	p.mu.Lock()
	if cur, ok := p.instances[sinkName]; ok && cur == target {
		delete(p.instances, sinkName)
	}
	p.mu.Unlock()
	if target != nil {
		target.close()
	}
}

// Close tears down all active YouTube Chrome instances cleanly.
func (p *YouTubeBrowserPlayer) Close() error {
	p.mu.Lock()
	p.closed = true
	all := make([]*ytChromeInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		all = append(all, inst)
	}
	clear(p.instances)
	p.mu.Unlock()

	for _, inst := range all {
		inst.close()
	}
	return nil
}

func (p *YouTubeBrowserPlayer) launchChrome(ctx context.Context, sinkName, profileDir string) (*ytBrowserChromeLaunch, error) {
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
		"--disable-blink-features=AutomationControlled",
		"--audio-buffer-size=4096",
		"--disk-cache-size=52428800",
		"--media-cache-size=52428800",
		"--disable-features=Translate,MediaRouter,CalculateNativeWinOcclusion",
		"--window-size=1280,720",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"about:blank",
	}

	cmd := exec.Command(p.cfg.ChromeBin, chromeArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = withEnvOverrides(
		os.Environ(),
		"DISPLAY="+p.cfg.ChromeDisplay,
		"PULSE_SINK="+sinkName,
		"PULSE_PROP_OVERRIDE=musicbot.role=youtube",
		"PULSE_LATENCY_MSEC=120",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s for YouTube: %w", p.cfg.ChromeBin, err)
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
		return nil, fmt.Errorf("wait for YouTube Chrome CDP: %w (%s)", err, firstLine(stderr.String()))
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

	return &ytBrowserChromeLaunch{
		cdp:    cdp,
		kill:   killFn,
		exited: exited,
	}, nil
}

func buildYTPlayerProbeJS(targetVolume int, userPaused bool, needsInitialSeek bool, initialSeekSec float64) string {
	return fmt.Sprintf(`(() => {
		const out = {
			ready: false, state: -1, adShowing: false,
			currentTimeMs: 0, durationMs: 0, paused: false,
			ended: false, errorCode: 0, errorMessage: ""
		};
		try {
			// Dismiss consent banner buttons if any appear.
			const consentBtn = document.querySelector('form[action*="consent"] button, button[aria-label*="Accept all"]');
			if (consentBtn) { try { consentBtn.click(); } catch (_) {} }

			const p = document.getElementById('movie_player');
			const vid = document.querySelector('video');

			// Inspect playability errors first.
			if (p && typeof p.getPlayerResponse === 'function') {
				const pr = p.getPlayerResponse();
				if (pr && pr.playabilityStatus) {
					const st = String(pr.playabilityStatus.status || '').toUpperCase();
					if (st === 'ERROR' || st === 'UNPLAYABLE' || st === 'LOGIN_REQUIRED') {
						out.errorMessage = String(pr.playabilityStatus.reason || st);
						return out;
					}
				}
			}
			const errEl = document.querySelector('.ytp-error-content-wrap-reason, yt-playability-error-supported-renderers #reason');
			if (errEl && errEl.textContent && errEl.textContent.trim()) {
				out.errorMessage = errEl.textContent.trim();
				return out;
			}

			if (!p && !vid) return out;
			out.ready = true;

			// Disable YouTube Autoplay toggle so YouTube never advances to recommendations.
			const autoToggle = document.querySelector('.ytp-autonav-toggle-button[aria-checked="true"]');
			if (autoToggle) { try { autoToggle.click(); } catch (_) {} }

			const isAd = Boolean(
				(p && (p.classList.contains('ad-showing') || p.classList.contains('ad-interrupting'))) ||
				(p && typeof p.getAdState === 'function' && p.getAdState() === 1)
			);
			out.adShowing = isAd;

			if (isAd) {
				if (vid) vid.muted = true;
				const skipBtn = document.querySelector('.ytp-skip-ad-button, .ytp-ad-skip-button, .ytp-ad-skip-button-modern, .ytp-ad-skip-button-container button');
				if (skipBtn) { try { skipBtn.click(); } catch (_) {} }
				return out;
			}

			// Cap video resolution to 144p (tiny) to minimize CPU while keeping full Opus audio.
			if (p && !window.__mbQualitySet) {
				try {
					if (typeof p.setPlaybackQualityRange === 'function') p.setPlaybackQualityRange('tiny', 'tiny');
					if (typeof p.setPlaybackQuality === 'function') p.setPlaybackQuality('tiny');
					window.__mbQualitySet = true;
				} catch (_) {}
			}

			// Apply initial seek once content begins.
			if (%v && %f > 0 && !window.__mbInitialSeekDone) {
				try {
					if (p && typeof p.seekTo === 'function') p.seekTo(%f, true);
					else if (vid) vid.currentTime = %f;
					window.__mbInitialSeekDone = true;
				} catch (_) {}
			}

			// Apply target volume and ensure unmuted when volume > 0.
			if (p && typeof p.setVolume === 'function') p.setVolume(%d);
			if (vid) {
				vid.volume = %f;
				vid.muted = %v;
				if (%d > 0 && p && typeof p.unMute === 'function') p.unMute();
			}

			const state = (p && typeof p.getPlayerState === 'function') ? Number(p.getPlayerState()) : (vid ? (vid.ended ? 0 : (vid.paused ? 2 : 1)) : -1);
			out.state = Number.isFinite(state) ? state : -1;
			out.paused = vid ? Boolean(vid.paused) : (out.state === 2);
			out.ended = vid ? Boolean(vid.ended) : (out.state === 0);

			if (!%v && (out.state === -1 || out.state === 5 || (out.state === 2 && !out.ended))) {
				if (p && typeof p.playVideo === 'function') p.playVideo();
				else if (vid) { vid.play().catch(() => {}); }
			}

			const curSec = (p && typeof p.getCurrentTime === 'function') ? Number(p.getCurrentTime()) : (vid ? Number(vid.currentTime) : 0);
			const durSec = (p && typeof p.getDuration === 'function') ? Number(p.getDuration()) : (vid ? Number(vid.duration) : 0);
			if (Number.isFinite(curSec) && curSec >= 0) out.currentTimeMs = Math.round(curSec * 1000);
			if (Number.isFinite(durSec) && durSec > 0) out.durationMs = Math.round(durSec * 1000);
		} catch (e) {
			out.errorMessage = String(e && e.message ? e.message : e);
		}
		return out;
	})()`,
		needsInitialSeek, initialSeekSec, initialSeekSec, initialSeekSec,
		targetVolume, float64(targetVolume)/100.0, targetVolume == 0, targetVolume,
		userPaused,
	)
}

func formatYouTubeBrowserError(reason string, hasUserCookies bool) error {
	clean := strings.TrimSpace(reason)
	lower := strings.ToLower(clean)
	if strings.Contains(lower, "bot") || strings.Contains(lower, "sign in") || strings.Contains(lower, "login_required") {
		if !hasUserCookies {
			return fmt.Errorf("YouTube requested sign-in (%s). Run `/ytlink` to link a YouTube account", clean)
		}
		return fmt.Errorf("YouTube rejected the linked session (%s). Run `/ytlink` again to refresh your cookies", clean)
	}
	return fmt.Errorf("YouTube playback error: %s", clean)
}

// Keep encoding/json referenced cleanly if unused in future refactors.
var _ = json.Valid
