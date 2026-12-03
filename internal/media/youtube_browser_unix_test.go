//go:build !windows

package media

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestYouTubeBrowserPlayer_FullLifecycleReuseAndCookieSwitching(t *testing.T) {
	var (
		mu             sync.Mutex
		launchCount    int
		navigatedURLs  []string
		clearedCount   int
		setCookieUsers []string
		pausedCalls    int
		resumedCalls   int
		seekedCalls    int
		probeState     = ytPlayerProbeState{
			Ready:         true,
			State:         1,
			AdShowing:     false,
			CurrentTimeMs: 4000,
			DurationMs:    120000,
		}
	)

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req cdpRequest
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}

			switch req.Method {
			case "Page.navigate":
				var p struct {
					URL string `json:"url"`
				}
				b, _ := json.Marshal(req.Params)
				_ = json.Unmarshal(b, &p)
				mu.Lock()
				navigatedURLs = append(navigatedURLs, p.URL)
				mu.Unlock()
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)

			case "Network.clearBrowserCookies":
				mu.Lock()
				clearedCount++
				mu.Unlock()
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)

			case "Network.setCookies":
				var p struct {
					Cookies []struct {
						Name  string `json:"name"`
						Value string `json:"value"`
					} `json:"cookies"`
				}
				b, _ := json.Marshal(req.Params)
				_ = json.Unmarshal(b, &p)
				mu.Lock()
				for _, c := range p.Cookies {
					if c.Name == "SID" {
						setCookieUsers = append(setCookieUsers, c.Value)
					}
				}
				mu.Unlock()
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)

			case "Runtime.evaluate":
				var p struct {
					Expression string `json:"expression"`
				}
				b, _ := json.Marshal(req.Params)
				_ = json.Unmarshal(b, &p)

				var val any
				switch {
				case strings.Contains(p.Expression, "pauseVideo"):
					mu.Lock()
					pausedCalls++
					val = probeState.CurrentTimeMs
					mu.Unlock()
				case strings.Contains(p.Expression, "seekTo") && !strings.Contains(p.Expression, "adShowing"):
					mu.Lock()
					seekedCalls++
					mu.Unlock()
				case strings.Contains(p.Expression, "playVideo") && !strings.Contains(p.Expression, "adShowing"):
					mu.Lock()
					resumedCalls++
					mu.Unlock()
				case strings.Contains(p.Expression, "adShowing"):
					mu.Lock()
					val = probeState
					mu.Unlock()
				default:
					val = nil
				}
				resp, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{"type": "object", "value": val},
					},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)

			default:
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
			}
		}
	}))
	defer cdpSrv.Close()

	store := newMemYouTubeCookieStore()
	now := time.Now().UTC()
	_ = store.SaveUserYouTubeCookies(context.Background(), "u1", "Alice", []BrowserCookie{
		{Name: "SID", Value: "alice-sid", Domain: ".youtube.com", Path: "/"},
		{Name: "SAPISID", Value: "alice-sapi", Domain: ".youtube.com", Path: "/"},
	}, now)
	_ = store.SaveUserYouTubeCookies(context.Background(), "u2", "Bob", []BrowserCookie{
		{Name: "SID", Value: "bob-sid", Domain: ".youtube.com", Path: "/"},
		{Name: "SAPISID", Value: "bob-sapi", Domain: ".youtube.com", Path: "/"},
	}, now)

	player := NewYouTubeBrowserPlayer(YouTubeBrowserConfig{
		IdleTimeout:  200 * time.Millisecond,
		CookieLookup: store,
	})
	player.pollInterval = 25 * time.Millisecond
	player.launchChromeFn = func(ctx context.Context, _, _ string) (*ytBrowserChromeLaunch, error) {
		mu.Lock()
		launchCount++
		mu.Unlock()
		wsURL := "ws" + strings.TrimPrefix(cdpSrv.URL, "http")
		c, err := dialCDP(ctx, wsURL)
		if err != nil {
			return nil, err
		}
		exited := make(chan struct{})
		var once sync.Once
		return &ytBrowserChromeLaunch{
			cdp:    c,
			kill:   func() { once.Do(func() { close(exited) }) },
			exited: exited,
		}, nil
	}
	defer func() { _ = player.Close() }()

	// Track 1 for user u1.
	var gotDuration atomic.Int64
	done1 := make(chan struct{})
	var eof1 bool
	var err1 error
	h1, err := player.StartWithOptions(context.Background(), StartOptions{
		Source:        SourceYouTube,
		SinkName:      "sink_g1",
		TrackURL:      "https://youtu.be/dQw4w9WgXcQ",
		CookieUserIDs: []string{"u1"},
		InitialVolume: 80,
		OnDuration:    func(d int64) { gotDuration.Store(d) },
	}, func(naturalEOF bool, playErr error) {
		eof1 = naturalEOF
		err1 = playErr
		close(done1)
	})
	if err != nil {
		t.Fatalf("StartWithOptions #1 error: %v", err)
	}
	if !h1.SupportsLiveControl() {
		t.Fatalf("expected SupportsLiveControl() == true")
	}

	// Wait for poll loop to observe playing state & backfill duration.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && gotDuration.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if gotDuration.Load() != 120000 {
		t.Fatalf("OnDuration = %d, want 120000", gotDuration.Load())
	}

	// Exercise live Pause, Seek, Resume, SetVolume.
	pos, err := h1.Pause(context.Background())
	if err != nil || pos != 4000 {
		t.Fatalf("Pause = (%d, %v), want (4000, nil)", pos, err)
	}
	if err := h1.Seek(context.Background(), 30000); err != nil {
		t.Fatalf("Seek error: %v", err)
	}
	if err := h1.Resume(context.Background()); err != nil {
		t.Fatalf("Resume error: %v", err)
	}
	h1.SetVolume(55)

	// Trigger natural EOF.
	mu.Lock()
	probeState.State = 0
	probeState.Ended = true
	probeState.CurrentTimeMs = 120000
	mu.Unlock()

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Track 1 natural EOF")
	}
	<-h1.Done()
	if !eof1 || err1 != nil {
		t.Fatalf("Track 1 finish = (eof=%v, err=%v), want (true, nil)", eof1, err1)
	}

	// Track 2 for user u2 on the SAME sink reuses Chrome and switches cookies cleanly!
	mu.Lock()
	probeState = ytPlayerProbeState{
		Ready:         true,
		State:         1,
		CurrentTimeMs: 1000,
		DurationMs:    60000,
	}
	mu.Unlock()

	h2, err := player.StartWithOptions(context.Background(), StartOptions{
		Source:        SourceYouTube,
		SinkName:      "sink_g1",
		TrackURL:      "https://www.youtube.com/watch?v=aCz8mXA524o",
		CookieUserIDs: []string{"u2"},
		InitialVolume: 70,
	}, nil)
	if err != nil {
		t.Fatalf("StartWithOptions #2 error: %v", err)
	}
	h2.Stop()

	mu.Lock()
	gotLaunches := launchCount
	gotCleared := clearedCount
	gotCookieUsers := append([]string(nil), setCookieUsers...)
	gotPaused := pausedCalls
	gotResumed := resumedCalls
	gotSeeked := seekedCalls
	gotNavs := append([]string(nil), navigatedURLs...)
	mu.Unlock()

	if gotLaunches != 1 {
		t.Fatalf("Chrome launchCount = %d, want 1 (reused across tracks)", gotLaunches)
	}
	if gotCleared < 2 {
		t.Fatalf("expected Network.clearBrowserCookies called on user switch, count=%d", gotCleared)
	}
	if len(gotCookieUsers) < 2 || gotCookieUsers[0] != "alice-sid" || gotCookieUsers[1] != "bob-sid" {
		t.Fatalf("cookie switch sequence = %v, want [alice-sid bob-sid]", gotCookieUsers)
	}
	if gotPaused != 1 || gotResumed != 1 || gotSeeked != 1 {
		t.Fatalf("live control counts paused=%d resumed=%d seeked=%d", gotPaused, gotResumed, gotSeeked)
	}
	if !strings.Contains(strings.Join(gotNavs, ","), "about:blank") {
		t.Fatalf("expected tab parked on about:blank after stop/EOF, navs=%v", gotNavs)
	}

	// Wait for idle timeout to automatically tear down the parked Chrome instance.
	time.Sleep(350 * time.Millisecond)
	player.mu.Lock()
	remaining := len(player.instances)
	player.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected idle Chrome instance closed after IdleTimeout, remaining=%d", remaining)
	}
}

func TestResolver_EphemeralDBCookiesAndBotCheckHint(t *testing.T) {
	store := newMemYouTubeCookieStore()
	_ = store.SaveUserYouTubeCookies(context.Background(), "u1", "Alice", []BrowserCookie{
		{Name: "SID", Value: "db-cookie-val", Domain: ".youtube.com", Path: "/", Secure: true},
		{Name: "SAPISID", Value: "db-sapi-val", Domain: ".youtube.com", Path: "/", Secure: true},
	}, time.Now().UTC())

	capturedPathFile := filepath.Join(t.TempDir(), "cookie_path.txt")
	capturedBodyFile := filepath.Join(t.TempDir(), "cookie_body.txt")
	fakeYtDlp := writeUnixScript(t, "yt-dlp", fmt.Sprintf(`
COOKIE_FILE=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--cookies" ]; then
    COOKIE_FILE="$2"
    shift 2
    continue
  fi
  shift
done
if [ -z "$COOKIE_FILE" ]; then
  echo "ERROR: [youtube] aCz8mXA524o: Sign in to confirm you're not a bot." >&2
  exit 1
fi
printf '%%s' "$COOKIE_FILE" > %q
cat "$COOKIE_FILE" > %q
printf '{"id":"aCz8mXA524o","title":"Test Song","uploader":"Artist","duration":180,"webpage_url":"https://www.youtube.com/watch?v=aCz8mXA524o","url":"https://rr1.googlevideo.com/videoplayback","protocol":"https","acodec":"opus","vcodec":"none"}'
`, capturedPathFile, capturedBodyFile))

	resolver := NewResolverWithOptions("", YouTubeBackendYtDlp, store)
	resolver.YtDlpBin = fakeYtDlp

	// Unlinked user hits bot-check and gets actionable /ytlink message.
	_, _, err := resolver.ResolveInputForUser(context.Background(), "https://www.youtube.com/watch?v=aCz8mXA524o", 50, "unlinked-user")
	if err == nil || !strings.Contains(err.Error(), "/ytlink") {
		t.Fatalf("expected /ytlink hint on bot check, got %v", err)
	}

	// Linked user u1 succeeds using ephemeral temp file which is deleted immediately after yt-dlp exits!
	tracks, isPl, err := resolver.ResolveInputForUser(context.Background(), "https://www.youtube.com/watch?v=aCz8mXA524o", 50, "u1")
	if err != nil || isPl || len(tracks) != 1 {
		t.Fatalf("ResolveInputForUser(u1) = (%+v, %v, %v)", tracks, isPl, err)
	}
	if tracks[0].StreamURL == "" {
		t.Fatalf("expected direct StreamURL populated in ytdlp mode")
	}

	tmpCookiePathBytes, err := os.ReadFile(capturedPathFile)
	if err != nil {
		t.Fatalf("read captured cookie path: %v", err)
	}
	tmpCookiePath := strings.TrimSpace(string(tmpCookiePathBytes))
	if tmpCookiePath == "" {
		t.Fatalf("expected --cookies temp path passed to yt-dlp")
	}
	if _, statErr := os.Stat(tmpCookiePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected ephemeral cookie temp file %q to be deleted after yt-dlp exits", tmpCookiePath)
	}
	bodyBytes, _ := os.ReadFile(capturedBodyFile)
	if !strings.Contains(string(bodyBytes), "db-cookie-val") {
		t.Fatalf("expected temp cookie file to contain DB cookie value, got: %s", string(bodyBytes))
	}
}
