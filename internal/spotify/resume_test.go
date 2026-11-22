//go:build !windows

package spotify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func newTestWebSDKSession(apiBaseURL string) *websdkSession {
	c := newPlayerAPIClient(nil)
	if apiBaseURL != "" {
		c.apiBaseURL = apiBaseURL
	}
	return &websdkSession{
		manager: &ManagerImpl{
			playerAPI: c,
		},
		deviceName:    "TestBot",
		deviceID:      "dev-test",
		tokens:        staticTestTokenProvider("tok-test"),
		log:           slog.New(slog.DiscardHandler),
		stopped:       true,
		stateNotifyCh: make(chan struct{}),
		pendingCmds:   make(map[int64]chan *wsInboundMsg),
	}
}

func staticTestTokenProvider(tok string) *TokenProvider {
	return &TokenProvider{
		cached: &UserTokens{
			AccessToken: tok,
			ExpiresAt:   time.Now().Add(time.Hour),
		},
	}
}

func applyTestTrackState(s *websdkSession, contextURI, trackURI string, posMs int64, paused, loading bool) {
	s.applyPlayerState(&wsInboundMsg{
		Stopped:    false,
		Paused:     paused,
		Loading:    loading,
		ContextURI: contextURI,
		PositionMs: posMs,
		DurationMs: 240000,
		Track: &struct {
			Name     string   `json:"name"`
			Artists  []string `json:"artists"`
			Album    string   `json:"album"`
			CoverURL string   `json:"cover_url"`
			URI      string   `json:"uri"`
		}{
			Name: "Test Track",
			URI:  trackURI,
		},
	})
}

func TestWebSDKSession_ResumePlayback_SeeksWhenLandedAtZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/me/player/play" && r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := newTestWebSDKSession(srv.URL)

	var (
		mu       sync.Mutex
		seekPos  []int64
		livePos  int64
		trackURI = "spotify:track:resume0"
	)

	s.testLiveStateFn = func(context.Context) (*wsInboundMsg, error) {
		mu.Lock()
		p := livePos
		mu.Unlock()
		return &wsInboundMsg{
			OK:         true,
			Stopped:    false,
			URI:        trackURI,
			PositionMs: p,
			DurationMs: 240000,
		}, nil
	}

	s.testSeekFn = func(_ context.Context, posMs int64) error {
		mu.Lock()
		seekPos = append(seekPos, posMs)
		livePos = posMs
		mu.Unlock()
		applyTestTrackState(s, "", trackURI, posMs, false, false)
		return nil
	}

	// Simulate SDK emitting initial state at 0ms shortly after /play starts.
	go func() {
		time.Sleep(25 * time.Millisecond)
		applyTestTrackState(s, "", trackURI, 0, false, false)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.ResumePlayback(ctx, "", trackURI, 104843); err != nil {
		t.Fatalf("ResumePlayback error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seekPos) != 1 || seekPos[0] != 104843 {
		t.Fatalf("seek calls = %v, want [104843]", seekPos)
	}
	if livePos != 104843 {
		t.Fatalf("final livePos = %d, want 104843", livePos)
	}
}

func TestWebSDKSession_ResumePlayback_NoSeekWhenWithinTolerance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/me/player/play" && r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := newTestWebSDKSession(srv.URL)
	trackURI := "spotify:track:ok"

	var seekCalls int
	s.testLiveStateFn = func(context.Context) (*wsInboundMsg, error) {
		return &wsInboundMsg{
			OK:         true,
			Stopped:    false,
			URI:        trackURI,
			PositionMs: 105100,
			DurationMs: 240000,
		}, nil
	}
	s.testSeekFn = func(_ context.Context, _ int64) error {
		seekCalls++
		return nil
	}

	applyTestTrackState(s, "spotify:playlist:p1", trackURI, 105100, false, false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.ResumePlayback(ctx, "spotify:playlist:p1", trackURI, 104843); err != nil {
		t.Fatalf("ResumePlayback error: %v", err)
	}
	if seekCalls != 0 {
		t.Fatalf("expected 0 seek calls when within tolerance, got %d", seekCalls)
	}
}

func TestWebSDKSession_ResumePlayback_WrongContextTrackFallsBackAndSeeks(t *testing.T) {
	var playPayloads []playRequestPayload
	var playMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/me/player/play" && r.Method == http.MethodPut {
			raw, _ := io.ReadAll(r.Body)
			var p playRequestPayload
			_ = json.Unmarshal(raw, &p)
			playMu.Lock()
			playPayloads = append(playPayloads, p)
			playMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := newTestWebSDKSession(srv.URL)
	wantTrack := "spotify:track:wanted"
	wrongTrack := "spotify:track:wrong"

	var (
		mu          sync.Mutex
		liveURI     = wrongTrack
		livePos     int64
		fallbackHit bool
		seekPos     []int64
	)

	s.testLiveStateFn = func(context.Context) (*wsInboundMsg, error) {
		mu.Lock()
		defer mu.Unlock()
		return &wsInboundMsg{
			OK:         true,
			Stopped:    false,
			URI:        liveURI,
			PositionMs: livePos,
			DurationMs: 240000,
		}, nil
	}

	s.testPlayTrackFn = func(_ context.Context, uri string, posMs int64) error {
		mu.Lock()
		fallbackHit = uri == wantTrack && posMs == 90000
		liveURI = uri
		livePos = 0 // Simulate Web Playback SDK ignoring position_ms on fallback start too
		mu.Unlock()
		applyTestTrackState(s, "", uri, 0, false, false)
		return nil
	}

	s.testSeekFn = func(_ context.Context, posMs int64) error {
		mu.Lock()
		seekPos = append(seekPos, posMs)
		livePos = posMs
		mu.Unlock()
		applyTestTrackState(s, "", wantTrack, posMs, false, false)
		return nil
	}

	// Simulate playlist play landing on wrong track first.
	applyTestTrackState(s, "spotify:playlist:p1", wrongTrack, 0, false, false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.ResumePlayback(ctx, "spotify:playlist:p1", wantTrack, 90000); err != nil {
		t.Fatalf("ResumePlayback error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !fallbackHit {
		t.Fatal("expected direct trackURI fallback when context landed on wrong track")
	}
	if len(seekPos) != 1 || seekPos[0] != 90000 {
		t.Fatalf("seek calls = %v, want [90000]", seekPos)
	}
	playMu.Lock()
	defer playMu.Unlock()
	if len(playPayloads) != 1 || playPayloads[0].ContextURI != "spotify:playlist:p1" {
		t.Fatalf("unexpected initial playPayloads: %+v", playPayloads)
	}
}

func TestWebSDKSession_StatusRefreshesLivePosition(t *testing.T) {
	s := newTestWebSDKSession("")
	trackURI := "spotify:track:live"
	applyTestTrackState(s, "", trackURI, 1000, false, false)

	s.testLiveStateFn = func(context.Context) (*wsInboundMsg, error) {
		return &wsInboundMsg{
			OK:         true,
			Stopped:    false,
			URI:        trackURI,
			PositionMs: 67890,
			Paused:     false,
			Loading:    false,
		}, nil
	}

	st, err := s.Status(context.Background())
	if err != nil || st == nil || st.Track == nil {
		t.Fatalf("Status error=%v st=%+v", err, st)
	}
	if st.Track.PositionMs < 67890 || st.Track.PositionMs > 68500 {
		t.Fatalf("PositionMs = %d, want ~67890 from live state", st.Track.PositionMs)
	}
}
