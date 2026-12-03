//go:build !windows

package media

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type memYouTubeCookieStore struct {
	mu    sync.Mutex
	users map[string]struct {
		label   string
		cookies []BrowserCookie
		updated time.Time
	}
}

func newMemYouTubeCookieStore() *memYouTubeCookieStore {
	return &memYouTubeCookieStore{
		users: make(map[string]struct {
			label   string
			cookies []BrowserCookie
			updated time.Time
		}),
	}
}

func (s *memYouTubeCookieStore) LoadUserYouTubeCookies(_ context.Context, userIDs ...string) (string, []BrowserCookie, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, uid := range userIDs {
		if rec, ok := s.users[uid]; ok && len(rec.cookies) > 0 {
			cp := append([]BrowserCookie(nil), rec.cookies...)
			return uid, cp, rec.updated, nil
		}
	}
	return "", nil, time.Time{}, nil
}

func (s *memYouTubeCookieStore) SaveUserYouTubeCookies(_ context.Context, discordUserID, accountLabel string, cookies []BrowserCookie, updatedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[discordUserID] = struct {
		label   string
		cookies []BrowserCookie
		updated time.Time
	}{
		label:   accountLabel,
		cookies: append([]BrowserCookie(nil), cookies...),
		updated: updatedAt,
	}
	return nil
}

func (s *memYouTubeCookieStore) DeleteUserYouTubeCookies(_ context.Context, discordUserID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.users, discordUserID)
	return nil
}

func (s *memYouTubeCookieStore) UserYouTubeLinkStatus(_ context.Context, discordUserID string) (bool, string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.users[discordUserID]
	if !ok {
		return false, "", time.Time{}, nil
	}
	return true, rec.label, rec.updated, nil
}

func TestYouTubeLinkManager_ScreencastAndAutoCapture(t *testing.T) {
	var (
		signedIn     atomic.Bool
		dispatchedMu sync.Mutex
		dispatched   []string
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
			case "Page.startScreencast":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
				ev, _ := json.Marshal(map[string]any{
					"method": "Page.screencastFrame",
					"params": map[string]any{"data": "ZmFrZWpwZWc=", "sessionId": 1},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, ev)

			case "Input.dispatchMouseEvent", "Input.insertText":
				dispatchedMu.Lock()
				dispatched = append(dispatched, req.Method)
				dispatchedMu.Unlock()
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)
				// Simulate login completing once user types text.
				if req.Method == "Input.insertText" {
					signedIn.Store(true)
				}

			case "Runtime.evaluate":
				var params struct {
					Expression string `json:"expression"`
				}
				b, _ := json.Marshal(req.Params)
				_ = json.Unmarshal(b, &params)

				val := any("https://accounts.google.com/ServiceLogin")
				if strings.Contains(params.Expression, "location.href") && signedIn.Load() {
					val = "https://www.youtube.com/"
				} else if strings.Contains(params.Expression, "avatar-btn") {
					val = "@testchannel"
				}
				resp, _ := json.Marshal(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{"type": "string", "value": val},
					},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, resp)

			case "Network.getAllCookies":
				var cookies []BrowserCookie
				if signedIn.Load() {
					cookies = []BrowserCookie{
						{Name: "SID", Value: "sid-123", Domain: ".youtube.com", Path: "/", Secure: true},
						{Name: "SAPISID", Value: "sapi-123", Domain: ".youtube.com", Path: "/", Secure: true},
						{Name: "IGNORE", Value: "x", Domain: ".other.example", Path: "/"},
					}
				}
				resp, _ := json.Marshal(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"cookies": cookies},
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
	var unlinkedUser string
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		DeviceName:    "Test Bot",
		LinkTTL:       30 * time.Second,
		Store:         store,
		OnUnlink:      func(uid string) { unlinkedUser = uid },
	})
	mgr.pollTick = 50 * time.Millisecond
	mgr.launchChromeFn = func(ctx context.Context, _ string) (*ytLinkChromeLaunch, error) {
		wsURL := "ws" + strings.TrimPrefix(cdpSrv.URL, "http")
		c, err := dialCDP(ctx, wsURL)
		if err != nil {
			return nil, err
		}
		exited := make(chan struct{})
		var once sync.Once
		return &ytLinkChromeLaunch{
			cdp: c,
			kill: func() {
				once.Do(func() { close(exited) })
			},
			exited: exited,
		}, nil
	}
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	sess, err := mgr.StartLink(ctx, "discord-user-42")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	if !strings.HasPrefix(sess.URL, "https://bot.example.com/ytlink/") {
		t.Fatalf("unexpected link URL: %q", sess.URL)
	}
	token := strings.TrimPrefix(sess.URL, "https://bot.example.com/ytlink/")

	// ServeHTTP renders HTML page for the token.
	httpSrv := httptest.NewServer(mgr)
	defer httpSrv.Close()

	resp, err := http.Get(httpSrv.URL + "/ytlink/" + token)
	if err != nil {
		t.Fatalf("GET /ytlink page error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ytlink status = %d, want 200", resp.StatusCode)
	}

	// Connect viewer WebSocket, verify frame arrives, send mouse + text input, and verify auto-link!
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ytlink/ws/" + token
	viewerConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial viewer ws error: %v", err)
	}
	defer viewerConn.Close(websocket.StatusNormalClosure, "done")

	_, frameBytes, err := viewerConn.Read(ctx)
	if err != nil {
		t.Fatalf("read screencast frame error: %v", err)
	}
	if !strings.Contains(string(frameBytes), "ZmFrZWpwZWc=") {
		t.Fatalf("expected screencast frame payload, got %s", string(frameBytes))
	}

	_ = viewerConn.Write(ctx, websocket.MessageText, []byte(`{"type":"mouse","action":"mousePressed","x":100,"y":200,"button":"left","clickCount":1}`))
	_ = viewerConn.Write(ctx, websocket.MessageText, []byte(`{"type":"text","text":"user@example.com"}`))

	select {
	case <-sess.Done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for auto-capture completion")
	}
	label, resErr := sess.Result()
	if resErr != nil {
		t.Fatalf("Result error: %v", resErr)
	}
	if label != "@testchannel" {
		t.Fatalf("account label = %q, want @testchannel", label)
	}

	// Verify cookies saved to store tied to discord-user-42 and non-YT cookies stripped.
	owner, cookies, _, err := store.LoadUserYouTubeCookies(ctx, "discord-user-42")
	if err != nil || owner != "discord-user-42" || len(cookies) != 2 {
		t.Fatalf("LoadUserYouTubeCookies = (%q, %+v, %v)", owner, cookies, err)
	}

	// Verify Unlink deletes cookies and triggers callback.
	if err := mgr.Unlink(ctx, "discord-user-42"); err != nil {
		t.Fatalf("Unlink error: %v", err)
	}
	if unlinkedUser != "discord-user-42" {
		t.Fatalf("OnUnlink user = %q, want discord-user-42", unlinkedUser)
	}
	linked, _, _, _ := mgr.LinkStatus(ctx, "discord-user-42")
	if linked {
		t.Fatalf("expected unlinked after Unlink()")
	}
}
