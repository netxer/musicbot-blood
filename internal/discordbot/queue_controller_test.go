package discordbot

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

type queueFakeSpotify struct {
	fakeSession
	sinkName       string
	pauseCount     int
	nextCount      int
	prevCount      int
	playTrackCalls []string
	resetCalls     int
	stopResetCalls int
	muted          bool
}

func (f *queueFakeSpotify) PulseSinkName() string { return f.sinkName }
func (f *queueFakeSpotify) PauseSpotifyOnly(ctx context.Context) error {
	return f.Pause(ctx)
}
func (f *queueFakeSpotify) SetSpotifyAudioMuted(_ context.Context, muted bool) error {
	f.mu.Lock()
	f.muted = muted
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) ResolveSpotifyItem(_ context.Context, rawInput string) (*spotify.QueueResult, error) {
	uri, _, _, err := spotify.ParseTrackOrEpisodeURI(rawInput)
	if err != nil {
		return nil, err
	}
	return &spotify.QueueResult{
		URI:        uri,
		Title:      "Queued Spotify Song",
		Artists:    []string{"Spotify Artist"},
		DurationMs: 180000,
	}, nil
}
func (f *queueFakeSpotify) PlayTrackURI(_ context.Context, uri string) error {
	f.mu.Lock()
	f.playTrackCalls = append(f.playTrackCalls, uri)
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Pause(context.Context) error {
	f.mu.Lock()
	f.pauseCount++
	if f.status != nil {
		f.status.Paused = true
	}
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Next(context.Context) error {
	f.mu.Lock()
	f.nextCount++
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Previous(context.Context) error {
	f.mu.Lock()
	f.prevCount++
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) ResetAudioBuffer() {
	f.mu.Lock()
	f.resetCalls++
	f.mu.Unlock()
}
func (f *queueFakeSpotify) ResetAudioBufferForStop() {
	f.mu.Lock()
	f.stopResetCalls++
	f.mu.Unlock()
}

type fakeMediaResolver struct {
	mu      sync.Mutex
	results map[string]*media.ResolvedTrack
	calls   []string
}

func (r *fakeMediaResolver) Resolve(_ context.Context, target string, hintSource media.Source) (*media.ResolvedTrack, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, target)
	if res, ok := r.results[target]; ok {
		cp := *res
		return &cp, nil
	}
	return &media.ResolvedTrack{
		Source:     hintSource,
		URL:        target,
		Title:      "Resolved " + target,
		Artist:     "Test Creator",
		DurationMs: 120000,
	}, nil
}

type fakeExtPlayer struct {
	mu       sync.Mutex
	started  []string
	onFinish []func(naturalEOF bool, err error)
}

func (p *fakeExtPlayer) Start(
	_ context.Context,
	_ string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*media.PlaybackHandle, error) {
	p.mu.Lock()
	p.started = append(p.started, trackURL)
	p.onFinish = append(p.onFinish, onFinish)
	p.mu.Unlock()

	h := &media.PlaybackHandle{}
	h.SetVolume(initialVolume)
	return h, nil
}

func (p *fakeExtPlayer) finishLast(naturalEOF bool, err error) {
	p.mu.Lock()
	var fn func(bool, error)
	if len(p.onFinish) > 0 {
		fn = p.onFinish[len(p.onFinish)-1]
	}
	p.mu.Unlock()
	if fn != nil {
		fn(naturalEOF, err)
	}
}

func TestQueueCoordinator_UnifiedFIFOAndSpotifyResume(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{
				Connected:  true,
				Stopped:    false,
				Paused:     false,
				ContextURI: "spotify:playlist:main",
				Track: &spotify.TrackInfo{
					URI:        "spotify:track:songA",
					Name:       "Song A",
					PositionMs: 60000,
					DurationMs: 180000,
				},
			},
		},
		sinkName: "mb_g1_test",
	}

	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://www.youtube.com/watch?v=yt1": {
				Source:     media.SourceYouTube,
				URL:        "https://www.youtube.com/watch?v=yt1",
				Title:      "YT Track 1",
				Artist:     "YT Channel",
				DurationMs: 150000,
			},
			"https://soundcloud.com/dj/sc3": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/sc3",
				Title:      "SC Track 3",
				Artist:     "SC Artist",
				DurationMs: 200000,
			},
		},
	}
	player := &fakeExtPlayer{}

	qc := newQueueCoordinator("g1", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	ctx := context.Background()

	// Seed Spotify state so coordinator knows Song A is playing.
	qc.OnSpotifyState(sp.status)

	// Queue YT #1, Spotify #2, SoundCloud #3 while Song A is actively playing.
	r1, err := qc.EnqueueInput(ctx, "https://www.youtube.com/watch?v=yt1", "u1")
	if err != nil || r1.StartedNow || r1.QueuePosition != 1 {
		t.Fatalf("enqueue YT #1 = (%+v, %v), want queued at #1", r1, err)
	}
	r2, err := qc.EnqueueInput(ctx, "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT", "u2")
	if err != nil || r2.StartedNow || r2.QueuePosition != 2 {
		t.Fatalf("enqueue Spotify #2 = (%+v, %v), want queued at #2", r2, err)
	}
	r3, err := qc.EnqueueInput(ctx, "https://soundcloud.com/dj/sc3", "u3")
	if err != nil || r3.StartedNow || r3.QueuePosition != 3 {
		t.Fatalf("enqueue SC #3 = (%+v, %v), want queued at #3", r3, err)
	}

	// External player must NOT have interrupted Song A yet.
	player.mu.Lock()
	if len(player.started) != 0 {
		t.Fatalf("expected 0 started external tracks while Song A plays, got %v", player.started)
	}
	player.mu.Unlock()

	// Song A finishes naturally -> Spotify advances to Song B in the playlist.
	qc.OnSpotifyState(&spotify.Status{
		Connected:  true,
		Stopped:    false,
		Paused:     false,
		ContextURI: "spotify:playlist:main",
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:songB",
			Name:       "Song B",
			PositionMs: 0,
			DurationMs: 190000,
		},
	})

	// Coordinator must have paused Spotify and started YT #1!
	if !qc.IsPlayingExternal() {
		t.Fatal("expected coordinator to switch to YT #1 after Song A ended")
	}
	player.mu.Lock()
	if len(player.started) != 1 || player.started[0] != "https://www.youtube.com/watch?v=yt1" {
		t.Fatalf("started external tracks = %v, want [yt1]", player.started)
	}
	player.mu.Unlock()
	sp.mu.Lock()
	if sp.pauseCount < 1 {
		t.Fatalf("pauseCount = %d, want >= 1", sp.pauseCount)
	}
	if !sp.muted {
		t.Fatal("expected Chrome/Spotify sink-input to be muted during YouTube playback")
	}
	pausesBeforeAutoPlay := sp.pauseCount
	sp.mu.Unlock()

	// Simulate Spotify Web Playback SDK auto-playing Song B after track load finishes while YouTube is playing.
	qc.OnSpotifyState(&spotify.Status{
		Connected:  true,
		Stopped:    false,
		Paused:     false,
		ContextURI: "spotify:playlist:main",
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:songB",
			Name:       "Song B",
			PositionMs: 120,
			DurationMs: 190000,
		},
	})
	sp.mu.Lock()
	if sp.pauseCount <= pausesBeforeAutoPlay {
		t.Fatalf("expected coordinator to re-pause Spotify when it reported unpaused during YouTube playback (pauseCount=%d)", sp.pauseCount)
	}
	if !sp.muted {
		t.Fatal("expected Spotify audio to remain muted during YouTube playback")
	}
	sp.mu.Unlock()

	// YT #1 finishes naturally -> coordinator pops Spotify #2, unmutes Chrome, and plays via PlayTrackURI.
	player.finishLast(true, nil)
	waitUntil(t, time.Second, func() bool {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return len(sp.playTrackCalls) == 1
	})
	sp.mu.Lock()
	if sp.muted {
		t.Fatal("expected Spotify audio to be unmuted when switching to queued Spotify track")
	}
	if sp.playTrackCalls[0] != "spotify:track:4cOdK2wGLETKBW3PvgPWqT" {
		t.Fatalf("playTrackCalls = %v, want [spotify:track:4cOdK2wGLETKBW3PvgPWqT]", sp.playTrackCalls)
	}
	sp.mu.Unlock()

	// Simulate Spotify #2 playing and finishing (pausing back at 0ms).
	qc.OnSpotifyState(&spotify.Status{
		Connected: true,
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:4cOdK2wGLETKBW3PvgPWqT",
			PositionMs: 178000,
			DurationMs: 180000,
		},
	})
	qc.OnSpotifyState(&spotify.Status{
		Connected: true,
		Paused:    true,
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:4cOdK2wGLETKBW3PvgPWqT",
			PositionMs: 0,
			DurationMs: 180000,
		},
	})

	// Coordinator must now start SoundCloud #3!
	if !qc.IsPlayingExternal() {
		t.Fatal("expected coordinator to advance to SoundCloud #3 after queued Spotify track ended")
	}
	player.mu.Lock()
	if len(player.started) != 2 || player.started[1] != "https://soundcloud.com/dj/sc3" {
		t.Fatalf("started external tracks = %v, want [yt1, sc3]", player.started)
	}
	player.mu.Unlock()

	// SoundCloud #3 finishes naturally -> DB queue is empty -> resumes Spotify Playlist at Song B!
	player.finishLast(true, nil)
	waitUntil(t, time.Second, func() bool {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return len(sp.resumeCalls) == 1
	})
	sp.mu.Lock()
	rc := sp.resumeCalls[0]
	sp.mu.Unlock()
	if rc.contextURI != "spotify:playlist:main" || rc.trackURI != "spotify:track:songB" || rc.positionMs != 0 {
		t.Fatalf("ResumePlayback call = %+v, want {spotify:playlist:main, spotify:track:songB, 0}", rc)
	}
	if qc.IsManagingQueue() {
		t.Fatal("expected coordinator to return to modeSpotifyContext after queue drained")
	}
}

func TestQueueCoordinator_IdleImmediateStartAndSkip(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "idle.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{Connected: true, Stopped: true},
		},
		sinkName: "mb_g2_test",
	}
	res := &fakeMediaResolver{}
	player := &fakeExtPlayer{}

	qc := newQueueCoordinator("g2", 75, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	ctx := context.Background()

	// Plain text search while idle starts immediately!
	r1, err := qc.EnqueueInput(ctx, "lofi hip hop beats", "u1")
	if err != nil || !r1.StartedNow || r1.QueuePosition != 0 {
		t.Fatalf("idle enqueue = (%+v, %v), want StartedNow=true", r1, err)
	}
	if !qc.IsPlayingExternal() {
		t.Fatal("expected immediate external playback when idle")
	}

	// Queue a second item while first is playing -> queued at #1.
	r2, err := qc.EnqueueInput(ctx, "https://soundcloud.com/a/b", "u2")
	if err != nil || r2.StartedNow || r2.QueuePosition != 1 {
		t.Fatalf("second enqueue = (%+v, %v), want queued at #1", r2, err)
	}

	// Skip first -> immediately plays SoundCloud #2.
	msg, err := qc.Skip(ctx)
	if err != nil || msg == "" {
		t.Fatalf("Skip error=%v msg=%q", err, msg)
	}
	player.mu.Lock()
	if len(player.started) != 2 || player.started[1] != "https://soundcloud.com/a/b" {
		t.Fatalf("started after skip = %v", player.started)
	}
	player.mu.Unlock()
}
