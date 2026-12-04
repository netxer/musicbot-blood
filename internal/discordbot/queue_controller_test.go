package discordbot

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

type queueFakeSpotify struct {
	fakeSession
	sinkName       string
	audioOnly      bool
	pauseCount     int
	resumeCount    int
	nextCount      int
	prevCount      int
	seekCalls      []int64
	playTrackCalls []string
	searchCalls    []string
	searchTrackFn  func(ctx context.Context, title, artist string, expectedDurationMs int64) (*spotify.QueueResult, error)
	resetCalls     int
	stopResetCalls int
	muted          bool
}

func (f *queueFakeSpotify) IsAudioOnly() bool     { return f.audioOnly }
func (f *queueFakeSpotify) PulseSinkName() string { return f.sinkName }
func (f *queueFakeSpotify) PauseSpotifyOnly(ctx context.Context) error {
	if f.audioOnly {
		return nil
	}
	return f.Pause(ctx)
}
func (f *queueFakeSpotify) SetSpotifyAudioMuted(_ context.Context, muted bool) error {
	if f.audioOnly {
		return nil
	}
	f.mu.Lock()
	f.muted = muted
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) ResolveSpotifyItem(_ context.Context, rawInput string) (*spotify.QueueResult, error) {
	if f.audioOnly {
		return nil, spotify.ErrNotLinked
	}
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
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
	f.mu.Lock()
	f.playTrackCalls = append(f.playTrackCalls, uri)
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) SearchSpotifyTrack(ctx context.Context, title, artist string, expectedDurationMs int64) (*spotify.QueueResult, error) {
	f.mu.Lock()
	f.searchCalls = append(f.searchCalls, fmt.Sprintf("%s|%s|%d", title, artist, expectedDurationMs))
	fn := f.searchTrackFn
	audioOnly := f.audioOnly
	f.mu.Unlock()
	if audioOnly {
		return nil, spotify.ErrNotLinked
	}
	if fn != nil {
		return fn(ctx, title, artist, expectedDurationMs)
	}
	return nil, spotify.ErrNoMatch
}
func (f *queueFakeSpotify) Pause(context.Context) error {
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
	f.mu.Lock()
	f.pauseCount++
	if f.status != nil {
		f.status.Paused = true
	}
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Resume(context.Context) error {
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
	f.mu.Lock()
	f.resumeCount++
	if f.status != nil {
		f.status.Paused = false
	}
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Seek(_ context.Context, positionMs int64) error {
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
	f.mu.Lock()
	f.seekCalls = append(f.seekCalls, positionMs)
	if f.status != nil && f.status.Track != nil {
		f.status.Track.PositionMs = positionMs
	}
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Next(context.Context) error {
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
	f.mu.Lock()
	f.nextCount++
	f.mu.Unlock()
	return nil
}
func (f *queueFakeSpotify) Previous(context.Context) error {
	if f.audioOnly {
		return spotify.ErrNotLinked
	}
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
	mu        sync.Mutex
	results   map[string]*media.ResolvedTrack
	playlists map[string][]media.ResolvedTrack
	ytMeta    map[string][]media.ResolvedTrack
	scSearch  map[string]*media.ResolvedTrack
	streams   map[string]struct {
		url     string
		headers map[string]string
	}
	calls         []string
	ytMetaCalls   []string
	scSearchCalls []string
	streamCalls   []string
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

func (r *fakeMediaResolver) ResolveInput(ctx context.Context, rawInput string, maxPlaylist int) ([]media.ResolvedTrack, bool, error) {
	r.mu.Lock()
	if pl, ok := r.playlists[rawInput]; ok {
		r.calls = append(r.calls, rawInput)
		limit := maxPlaylist
		if limit <= 0 {
			limit = media.DefaultMaxPlaylistTracks
		}
		if len(pl) > limit {
			pl = pl[:limit]
		}
		out := make([]media.ResolvedTrack, len(pl))
		copy(out, pl)
		r.mu.Unlock()
		return out, true, nil
	}
	r.mu.Unlock()

	src, normalized, _, err := media.ClassifyInput(rawInput)
	if err != nil {
		return nil, false, err
	}
	track, err := r.Resolve(ctx, normalized, src)
	if err != nil {
		return nil, false, err
	}
	return []media.ResolvedTrack{*track}, false, nil
}

func (r *fakeMediaResolver) ResolveStream(_ context.Context, trackURL string) (string, map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streamCalls = append(r.streamCalls, trackURL)
	if st, ok := r.streams[trackURL]; ok {
		return st.url, st.headers, nil
	}
	return "https://cdn.example/stream?u=" + trackURL, map[string]string{"User-Agent": "TestAgent"}, nil
}

func (r *fakeMediaResolver) ResolveYouTubeMetadata(_ context.Context, rawURL string, maxPlaylist int) ([]media.ResolvedTrack, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ytMetaCalls = append(r.ytMetaCalls, rawURL)
	if tracks, ok := r.ytMeta[rawURL]; ok {
		isPl := media.IsPlaylistURL(rawURL) || len(tracks) > 1
		limit := maxPlaylist
		if limit <= 0 {
			limit = media.DefaultMaxPlaylistTracks
		}
		if len(tracks) > limit {
			tracks = tracks[:limit]
		}
		out := make([]media.ResolvedTrack, len(tracks))
		copy(out, tracks)
		return out, isPl, nil
	}
	return nil, false, fmt.Errorf("no YouTube metadata mocked for %s", rawURL)
}

func (r *fakeMediaResolver) ResolveSoundCloudSearch(_ context.Context, query string) (*media.ResolvedTrack, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scSearchCalls = append(r.scSearchCalls, query)
	if rt, ok := r.scSearch[query]; ok {
		if rt == nil {
			return nil, fmt.Errorf("no SoundCloud search match for %q", query)
		}
		cp := *rt
		return &cp, nil
	}
	// If scSearch map is configured explicitly, treat missing keys as miss.
	if r.scSearch != nil {
		return nil, fmt.Errorf("no SoundCloud search match for %q", query)
	}
	return &media.ResolvedTrack{
		Source:     media.SourceSoundCloud,
		URL:        "https://soundcloud.com/search/" + strings.ReplaceAll(strings.ToLower(strings.TrimSpace(query)), " ", "-"),
		Title:      query,
		Artist:     "SoundCloud Artist",
		DurationMs: 180000,
	}, nil
}

func (r *fakeMediaResolver) streamCallCount(trackURL string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, u := range r.streamCalls {
		if u == trackURL {
			n++
		}
	}
	return n
}

type fakeExtPlayer struct {
	mu         sync.Mutex
	started    []string
	opts       []media.StartOptions
	onFinish   []func(naturalEOF bool, err error)
	startErrFn func(media.StartOptions) error
}

func (p *fakeExtPlayer) Start(
	ctx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*media.PlaybackHandle, error) {
	return p.StartWithOptions(ctx, media.StartOptions{
		SinkName:          sinkName,
		TrackURL:          trackURL,
		InitialVolume:     initialVolume,
		NormalizeLoudness: true,
	}, onFinish)
}

func (p *fakeExtPlayer) StartWithOptions(
	_ context.Context,
	opts media.StartOptions,
	onFinish func(naturalEOF bool, err error),
) (*media.PlaybackHandle, error) {
	p.mu.Lock()
	errFn := p.startErrFn
	if errFn == nil {
		p.started = append(p.started, opts.TrackURL)
		p.opts = append(p.opts, opts)
		p.onFinish = append(p.onFinish, onFinish)
	}
	p.mu.Unlock()

	if errFn != nil {
		if err := errFn(opts); err != nil {
			return nil, err
		}
		p.mu.Lock()
		p.started = append(p.started, opts.TrackURL)
		p.opts = append(p.opts, opts)
		p.onFinish = append(p.onFinish, onFinish)
		p.mu.Unlock()
	}

	h := &media.PlaybackHandle{}
	h.SetVolume(opts.InitialVolume)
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

func (p *fakeExtPlayer) lastOpts() media.StartOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.opts) == 0 {
		return media.StartOptions{}
	}
	return p.opts[len(p.opts)-1]
}

func (p *fakeExtPlayer) startCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.opts)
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
			"https://soundcloud.com/dj/sc1": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/sc1",
				Title:      "SC Track 1",
				Artist:     "SC Channel",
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

	// Queue SC #1, Spotify #2, SoundCloud #3 while Song A is actively playing.
	r1, err := qc.EnqueueInput(ctx, "https://soundcloud.com/dj/sc1", "u1")
	if err != nil || r1.StartedNow || r1.QueuePosition != 1 {
		t.Fatalf("enqueue SC #1 = (%+v, %v), want queued at #1", r1, err)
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
	if player.startCount() != 0 {
		t.Fatalf("expected 0 started external tracks while Song A plays, got %d", player.startCount())
	}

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

	// Coordinator must have paused Spotify and started SC #1!
	if !qc.IsPlayingExternal() {
		t.Fatal("expected coordinator to switch to SC #1 after Song A ended")
	}
	if opts := player.lastOpts(); opts.TrackURL != "https://soundcloud.com/dj/sc1" || !opts.NormalizeLoudness {
		t.Fatalf("lastOpts = %+v, want sc1 with NormalizeLoudness=true", opts)
	}
	sp.mu.Lock()
	if sp.pauseCount < 1 {
		t.Fatalf("pauseCount = %d, want >= 1", sp.pauseCount)
	}
	if !sp.muted {
		t.Fatal("expected Chrome/Spotify sink-input to be muted during SoundCloud playback")
	}
	pausesBeforeAutoPlay := sp.pauseCount
	sp.mu.Unlock()

	// Simulate Spotify Web Playback SDK auto-playing Song B after track load finishes while SoundCloud is playing.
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
		t.Fatalf("expected coordinator to re-pause Spotify when it reported unpaused during SoundCloud playback (pauseCount=%d)", sp.pauseCount)
	}
	if !sp.muted {
		t.Fatal("expected Spotify audio to remain muted during SoundCloud playback")
	}
	sp.mu.Unlock()

	// SC #1 finishes naturally -> coordinator pops Spotify #2, unmutes Chrome, and plays via PlayTrackURI.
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

func TestQueueCoordinator_StreamCacheLoudnormAndPrewarm(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: false, Stopped: true}},
		sinkName:    "mb_cache_sink",
		audioOnly:   true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/first": {
				Source:      media.SourceSoundCloud,
				URL:         "https://soundcloud.com/dj/first",
				Title:       "First Song",
				Artist:      "Creator A",
				DurationMs:  180000,
				StreamURL:   "https://cf-hls-media.sndcdn.com/first",
				HTTPHeaders: map[string]string{"Referer": "https://soundcloud.com/"},
				ResolvedAt:  time.Now(),
			},
			"https://soundcloud.com/dj/second": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/second",
				Title:      "Second Song",
				Artist:     "Creator B",
				DurationMs: 200000,
				// No StreamURL on initial resolve (simulates playlist flat entry) -> must pre-warm!
			},
		},
		streams: map[string]struct {
			url     string
			headers map[string]string
		}{
			"https://soundcloud.com/dj/second": {
				url:     "https://cf-hls-media.sndcdn.com/prewarmed",
				headers: map[string]string{"User-Agent": "PrewarmUA"},
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-cache", 85, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	ctx := context.Background()
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/first", "u1", false); err != nil {
		t.Fatalf("Enqueue first: %v", err)
	}

	opts1 := player.lastOpts()
	if opts1.StreamURL != "https://cf-hls-media.sndcdn.com/first" {
		t.Fatalf("first StreamURL = %q, want cached stream URL", opts1.StreamURL)
	}
	if opts1.HTTPHeaders["Referer"] != "https://soundcloud.com/" {
		t.Fatalf("first HTTPHeaders = %v", opts1.HTTPHeaders)
	}
	if !opts1.NormalizeLoudness {
		t.Fatal("expected NormalizeLoudness=true")
	}
	if opts1.InitialVolume != 85 {
		t.Fatalf("InitialVolume = %d, want 85", opts1.InitialVolume)
	}

	// Queue second track at #1 -> triggers background ResolveStream pre-warming!
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/second", "u1", false); err != nil {
		t.Fatalf("Enqueue second: %v", err)
	}
	waitUntil(t, time.Second, func() bool {
		_, _, ok := qc.lookupCachedStream("https://soundcloud.com/dj/second")
		return ok
	})
	if res.streamCallCount("https://soundcloud.com/dj/second") != 1 {
		t.Fatalf("expected 1 ResolveStream call for second track, got %d", res.streamCallCount("https://soundcloud.com/dj/second"))
	}

	// Skip to second track -> must receive the pre-warmed StreamURL + HTTPHeaders!
	if _, err := qc.Skip(ctx); err != nil {
		t.Fatalf("Skip: %v", err)
	}
	opts2 := player.lastOpts()
	if opts2.TrackURL != "https://soundcloud.com/dj/second" ||
		opts2.StreamURL != "https://cf-hls-media.sndcdn.com/prewarmed" ||
		opts2.HTTPHeaders["User-Agent"] != "PrewarmUA" ||
		!opts2.NormalizeLoudness {
		t.Fatalf("pre-warmed start options mismatch: %+v", opts2)
	}
}

func TestQueueCoordinator_PlaylistExpansionPlayNextAndAudioOnlySpotifyError(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "playlist.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: false, Stopped: true}},
		sinkName:    "mb_pl_sink",
		audioOnly:   true,
	}

	fiftyTracks := make([]media.ResolvedTrack, 50)
	for i := range fiftyTracks {
		fiftyTracks[i] = media.ResolvedTrack{
			Source:     media.SourceSoundCloud,
			URL:        fmt.Sprintf("https://soundcloud.com/dj/big-%02d", i+1),
			Title:      fmt.Sprintf("Big %02d", i+1),
			Artist:     "Playlist Artist",
			DurationMs: 120000,
		}
	}

	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/seed": {
				Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/seed", Title: "Seed", DurationMs: 100000,
			},
			"https://soundcloud.com/dj/existing": {
				Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/existing", Title: "Existing", DurationMs: 100000,
			},
		},
		playlists: map[string][]media.ResolvedTrack{
			"https://soundcloud.com/dj/sets/small": {
				{Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/p1", Title: "P1", DurationMs: 100000},
				{Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/p2", Title: "P2", DurationMs: 110000},
				{Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/p3", Title: "P3", DurationMs: 120000},
			},
			"https://soundcloud.com/dj/sets/big": fiftyTracks,
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-pl", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	ctx := context.Background()

	// Audio-only session rejects Spotify link with clear user-facing error.
	if _, err := qc.Enqueue(ctx, "https://open.spotify.com/track/4cOdK2wGLETKBW3PvgPWqT", "u1", false); err == nil || !strings.Contains(err.Error(), "/link") {
		t.Fatalf("expected helpful /link error for Spotify track in audio-only mode, got: %v", err)
	}

	// Start Seed playing, queue Existing at #1.
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/seed", "u1", false); err != nil {
		t.Fatalf("Enqueue seed: %v", err)
	}
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/existing", "u1", false); err != nil {
		t.Fatalf("Enqueue existing: %v", err)
	}

	// Enqueue 3-track playlist with play_next=true -> must preserve P1, P2, P3 order ahead of Existing!
	plRes, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/sets/small", "u2", true)
	if err != nil {
		t.Fatalf("Enqueue play_next playlist: %v", err)
	}
	if !plRes.IsPlaylist || plRes.TrackCount != 3 || plRes.Truncated || !plRes.PlayNext || plRes.StartedNow || plRes.QueuePosition != 1 || plRes.Item.Title != "P1" {
		t.Fatalf("unexpected play_next playlist result: %+v", plRes)
	}

	upcoming, err := st.ListQueue(ctx, "g-pl")
	if err != nil {
		t.Fatalf("ListQueue: %v", err)
	}
	wantTitles := []string{"P1", "P2", "P3", "Existing"}
	if len(upcoming) != len(wantTitles) {
		t.Fatalf("got %d upcoming items, want %d", len(upcoming), len(wantTitles))
	}
	for i, want := range wantTitles {
		if upcoming[i].Title != want {
			t.Fatalf("upcoming[%d].Title = %q, want %q", i, upcoming[i].Title, want)
		}
	}

	// 50-track playlist sets Truncated=true.
	bigRes, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/sets/big", "u3", false)
	if err != nil {
		t.Fatalf("Enqueue big playlist: %v", err)
	}
	if !bigRes.IsPlaylist || bigRes.TrackCount != 50 || !bigRes.Truncated || bigRes.QueuePosition != 5 {
		t.Fatalf("unexpected big playlist result: %+v", bigRes)
	}
}

func TestQueueCoordinator_PauseResumeSeekExternalAndSpotifyFallback(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "controls.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if err := st.UpsertSession(ctx, state.SavedSession{
		GuildID:     "g-ctrl",
		ChannelID:   "ch-1",
		OwnerUserID: "u-1",
		Volume:      80,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{
				Connected: true,
				Stopped:   true,
			},
		},
		sinkName: "mb_ctrl_sink",
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/seekme": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/seekme",
				Title:      "Seekable Song",
				Artist:     "Creator",
				DurationMs: 120000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-ctrl", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	var simPos atomic.Int64
	qc.extPosFn = func(*media.PlaybackHandle) int64 { return simPos.Load() }
	defer qc.Close()

	// When idle in Spotify mode, Pause/Resume/Seek delegate to Spotify session!
	if _, err := qc.Pause(ctx); err != nil {
		t.Fatalf("Spotify fallback Pause: %v", err)
	}
	if _, err := qc.Resume(ctx); err != nil {
		t.Fatalf("Spotify fallback Resume: %v", err)
	}
	if _, err := qc.Seek(ctx, 33000); err != nil {
		t.Fatalf("Spotify fallback Seek: %v", err)
	}
	sp.mu.Lock()
	if sp.pauseCount != 1 || sp.resumeCount != 1 || len(sp.seekCalls) != 1 || sp.seekCalls[0] != 33000 {
		t.Fatalf("unexpected Spotify fallback calls: pause=%d resume=%d seek=%v", sp.pauseCount, sp.resumeCount, sp.seekCalls)
	}
	sp.mu.Unlock()

	// Start external track, advance simulated position to 42s, then Pause.
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/seekme", "u1", false); err != nil {
		t.Fatalf("Enqueue seekme: %v", err)
	}
	simPos.Store(42000)

	if _, err := qc.Pause(ctx); err != nil {
		t.Fatalf("Pause external: %v", err)
	}
	extSt := qc.ExternalStatus()
	if extSt == nil || !extSt.Paused || extSt.PositionMs != 42000 {
		t.Fatalf("ExternalStatus after Pause = %+v, want Paused=true PositionMs=42000", extSt)
	}
	sp.mu.Lock()
	stopResets := sp.stopResetCalls
	stillMuted := sp.muted
	sp.mu.Unlock()
	if stopResets == 0 || !stillMuted {
		t.Fatalf("expected ResetAudioBufferForStop and Spotify still muted while paused (stopResets=%d muted=%v)", stopResets, stillMuted)
	}
	// Verify persisted paused state in SQLite.
	saved, _ := st.GetSession(ctx, "g-ctrl")
	if saved == nil || !saved.ExtPaused || saved.ExtWasPlaying || saved.ExtPositionMs != 42000 || saved.ExtURL != "https://soundcloud.com/dj/seekme" {
		t.Fatalf("persisted paused state mismatch: %+v", saved)
	}

	// Calling old handle's onFinish while paused must NOT auto-advance or resume Spotify!
	player.finishLast(false, nil)
	time.Sleep(30 * time.Millisecond)
	if !qc.IsPlayingExternal() || !qc.ExternalStatus().Paused {
		t.Fatal("stale onFinish from paused handle must not advance or clear paused track")
	}

	// Seek while paused updates pausedPosMs (clamped to durationMs=120000) without starting player!
	startsBeforeSeek := player.startCount()
	if _, err := qc.Seek(ctx, 500000); err != nil {
		t.Fatalf("Seek while paused: %v", err)
	}
	if player.startCount() != startsBeforeSeek {
		t.Fatal("Seek while paused must not restart player")
	}
	if extSt := qc.ExternalStatus(); extSt == nil || !extSt.Paused || extSt.PositionMs != 120000 {
		t.Fatalf("ExternalStatus after clamped Seek while paused = %+v, want PositionMs=120000", extSt)
	}

	// Seek while paused to 75s, then Resume -> must start from StartPosMs=75000!
	if _, err := qc.Seek(ctx, 75000); err != nil {
		t.Fatalf("Seek 75s while paused: %v", err)
	}
	simPos.Store(75000)
	if _, err := qc.Resume(ctx); err != nil {
		t.Fatalf("Resume external: %v", err)
	}
	if opts := player.lastOpts(); opts.StartPosMs != 75000 || !opts.NormalizeLoudness {
		t.Fatalf("Resume StartOptions = %+v, want StartPosMs=75000", opts)
	}
	if extSt := qc.ExternalStatus(); extSt == nil || extSt.Paused || extSt.PositionMs != 75000 {
		t.Fatalf("ExternalStatus after Resume = %+v", extSt)
	}
	saved, _ = st.GetSession(ctx, "g-ctrl")
	if saved == nil || saved.ExtPaused || !saved.ExtWasPlaying || saved.ExtPositionMs != 75000 {
		t.Fatalf("persisted resumed state mismatch: %+v", saved)
	}

	// Seek while playing restarts stream from 90s!
	simPos.Store(90000)
	if _, err := qc.Seek(ctx, 90000); err != nil {
		t.Fatalf("Seek while playing: %v", err)
	}
	if opts := player.lastOpts(); opts.StartPosMs != 90000 {
		t.Fatalf("Seek while playing StartPosMs = %d, want 90000", opts.StartPosMs)
	}
}

func TestQueueCoordinator_MoveShuffleAndPrewarmRefresh(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "reorder.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_reorder",
		audioOnly:   true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/cur": {Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/cur", Title: "Current", StreamURL: "https://cdn/cur", ResolvedAt: time.Now()},
			"https://soundcloud.com/dj/q1":  {Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/q1", Title: "Q1"},
			"https://soundcloud.com/dj/q2":  {Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/q2", Title: "Q2"},
			"https://soundcloud.com/dj/q3":  {Source: media.SourceSoundCloud, URL: "https://soundcloud.com/dj/q3", Title: "Q3"},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-reord", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	ctx := context.Background()
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/dj/cur", "u1", false)
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/dj/q1", "u1", false)
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/dj/q2", "u1", false)
	_, _ = qc.Enqueue(ctx, "https://soundcloud.com/dj/q3", "u1", false)

	// Move #3 (Q3) to #1 -> Q3 becomes head and gets pre-warmed!
	moved, err := qc.Move(ctx, 3, 1)
	if err != nil || moved == nil || moved.Title != "Q3" {
		t.Fatalf("Move(3, 1) = (%+v, %v), want Q3", moved, err)
	}
	waitUntil(t, time.Second, func() bool {
		_, _, ok := qc.lookupCachedStream("https://soundcloud.com/dj/q3")
		return ok
	})

	// Shuffle keeps all 3 items and triggers pre-warm on whichever item is now #1.
	n, err := qc.Shuffle(ctx)
	if err != nil || n != 3 {
		t.Fatalf("Shuffle = (%d, %v), want 3", n, err)
	}
	upcoming, _ := st.ListQueue(ctx, "g-reord")
	if len(upcoming) != 3 {
		t.Fatalf("len(upcoming) = %d, want 3", len(upcoming))
	}
	waitUntil(t, time.Second, func() bool {
		_, _, ok := qc.lookupCachedStream(upcoming[0].URL)
		return ok
	})
}

func TestQueueCoordinator_ExternalPersistenceTickerAndRestore(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "persist.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if err := st.UpsertSession(ctx, state.SavedSession{
		GuildID:     "g-pers",
		ChannelID:   "ch-1",
		OwnerUserID: "u-1",
		Volume:      70,
		AudioOnly:   true,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_pers",
		audioOnly:   true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/pers1": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/pers1",
				Title:      "Persist Song",
				Artist:     "Persist Artist",
				DurationMs: 240000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-pers", 70, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	qc.extPosInterval = 15 * time.Millisecond
	var simPos atomic.Int64
	simPos.Store(55000)
	qc.extPosFn = func(*media.PlaybackHandle) int64 { return simPos.Load() }

	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/pers1", "u1", false); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Wait for periodic UpdateExternalPosition ticker to persist 55000ms.
	waitUntil(t, time.Second, func() bool {
		s, err := st.GetSession(ctx, "g-pers")
		return err == nil && s != nil && s.ExtPositionMs == 55000 && s.ExtWasPlaying && !s.ExtPaused
	})

	// Finish track naturally -> external persistence must be cleared!
	player.finishLast(true, nil)
	waitUntil(t, time.Second, func() bool {
		s, err := st.GetSession(ctx, "g-pers")
		return err == nil && s != nil && s.ExtURL == "" && !s.ExtWasPlaying && !s.ExtPaused
	})
	qc.Close()

	// Test RestoreExternalPlayback for playing track.
	player2 := &fakeExtPlayer{}
	qc2 := newQueueCoordinator("g-pers", 70, st, sp, res, player2, slog.New(slog.DiscardHandler))
	qc2.tailDrainWait = 0
	defer qc2.Close()

	if err := qc2.RestoreExternalPlayback(ctx, state.SavedSession{
		GuildID:       "g-pers",
		ExtSource:     "soundcloud",
		ExtURL:        "https://soundcloud.com/dj/pers1",
		ExtTitle:      "Persist Song",
		ExtArtist:     "Persist Artist",
		ExtDurationMs: 240000,
		ExtPositionMs: 88000,
		ExtWasPlaying: true,
	}); err != nil {
		t.Fatalf("RestoreExternalPlayback (playing): %v", err)
	}
	if opts := player2.lastOpts(); opts.StartPosMs != 88000 || opts.TrackURL != "https://soundcloud.com/dj/pers1" || !opts.NormalizeLoudness {
		t.Fatalf("RestoreExternalPlayback playing opts = %+v", opts)
	}
	if extSt := qc2.ExternalStatus(); extSt == nil || extSt.Paused || extSt.PositionMs != 88000 {
		t.Fatalf("ExternalStatus after playing restore = %+v", extSt)
	}

	// Test RestoreExternalPlayback for paused track -> must NOT invoke player!
	player3 := &fakeExtPlayer{}
	qc3 := newQueueCoordinator("g-pers", 70, st, sp, res, player3, slog.New(slog.DiscardHandler))
	qc3.tailDrainWait = 0
	defer qc3.Close()

	if err := qc3.RestoreExternalPlayback(ctx, state.SavedSession{
		GuildID:       "g-pers",
		ExtSource:     "soundcloud",
		ExtURL:        "https://soundcloud.com/dj/paused-track",
		ExtTitle:      "Paused SC",
		ExtDurationMs: 180000,
		ExtPositionMs: 64000,
		ExtPaused:     true,
	}); err != nil {
		t.Fatalf("RestoreExternalPlayback (paused): %v", err)
	}
	if player3.startCount() != 0 {
		t.Fatalf("paused restore must not start player, got %d starts", player3.startCount())
	}
	if extSt := qc3.ExternalStatus(); extSt == nil || !extSt.Paused || extSt.PositionMs != 64000 {
		t.Fatalf("ExternalStatus after paused restore = %+v", extSt)
	}
	// Resuming the restored paused track starts player at 64000ms!
	if _, err := qc3.Resume(ctx); err != nil {
		t.Fatalf("Resume restored paused track: %v", err)
	}
	if opts := player3.lastOpts(); opts.StartPosMs != 64000 || opts.TrackURL != "https://soundcloud.com/dj/paused-track" {
		t.Fatalf("Resume after paused restore opts = %+v", opts)
	}
}

func TestQueueCoordinator_RecordsExternalBenchmarkRow(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "ext_bench.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowMu := sync.Mutex{}
	now := time.Unix(1760100000, 0).UTC()
	tracker := newSongBenchmarkTrackerWithDeps(
		"g-bench",
		slog.New(slog.DiscardHandler),
		st,
		nil,
		nil,
		func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
		nil,
		0,
	)

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_bench",
		audioOnly:   true,
	}
	res := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/dj/track1": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/track1",
				Title:      "SC Jam",
				Artist:     "", // exercises capitalized source fallback -> "SoundCloud"
				DurationMs: 60000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-bench", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	qc.SetBenchmarkTracker(tracker)
	var simPos atomic.Int64
	qc.extPosFn = func(*media.PlaybackHandle) int64 { return simPos.Load() }

	ctx := context.Background()
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/track1", "u1", false); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Play 20s, pause for 30s, resume, seek to 45s, play 15s, complete!
	nowMu.Lock()
	now = now.Add(20 * time.Second)
	nowMu.Unlock()
	simPos.Store(20000)
	if _, err := qc.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}

	nowMu.Lock()
	now = now.Add(30 * time.Second)
	nowMu.Unlock()
	if _, err := qc.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	nowMu.Lock()
	now = now.Add(5 * time.Second)
	nowMu.Unlock()
	simPos.Store(25000)
	if _, err := qc.Seek(ctx, 45000); err != nil {
		t.Fatalf("Seek: %v", err)
	}

	nowMu.Lock()
	now = now.Add(15 * time.Second)
	nowMu.Unlock()
	simPos.Store(60000)
	player.finishLast(true, nil)

	waitUntil(t, time.Second, func() bool {
		return !qc.IsPlayingExternal()
	})
	qc.Close()
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(ctx, "g-bench", 10)
	if err != nil {
		t.Fatalf("ListSongBenchmarks: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d benchmark rows, want exactly 1 (no duplicates): %+v", len(rows), rows)
	}
	b := rows[0]
	if b.TrackURI != "https://soundcloud.com/dj/track1" || b.TrackName != "SC Jam" || b.Artists != "SoundCloud" {
		t.Fatalf("unexpected external benchmark identity: %+v", b)
	}
	if b.EndReason != "completed" || b.PauseCount != 1 || b.SeekCount != 1 || b.DriftMs != 0 || b.ActualWallMs != 40000 || b.PlayedSpotifyMs != 40000 || b.Anomaly != "" {
		t.Fatalf("unexpected external benchmark metrics: %+v", b)
	}
}

func TestQueueCoordinator_EnqueueReturnsErrorWhenStartFails(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "enqueue_fail.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{sinkName: "sink-fail", audioOnly: true}
	resolver := &fakeMediaResolver{}
	player := &fakeExtPlayer{
		startErrFn: func(media.StartOptions) error {
			return fmt.Errorf("ffmpeg failed to start")
		},
	}

	qc := newQueueCoordinator("g-fail", 80, st, sp, resolver, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	res, err := qc.Enqueue(context.Background(), "https://soundcloud.com/dj/failstart", "u1", false)
	if err == nil {
		t.Fatalf("expected Enqueue to return startup error, got nil (res=%+v)", res)
	}
	if qc.IsManagingQueue() {
		t.Fatal("expected coordinator not to remain in queue-managing mode after startup failure")
	}
}

func TestQueueCoordinator_AdvanceDoesNotWedgeAfterConsecutiveErrors(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "advance_wedge.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sp := &queueFakeSpotify{sinkName: "sink-wedge", audioOnly: true}
	resolver := &fakeMediaResolver{}
	player := &fakeExtPlayer{}

	qc := newQueueCoordinator("g-wedge", 80, st, sp, resolver, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	// Start an initial external track.
	res, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/firsttrack1", "u1", false)
	if err != nil || !res.StartedNow {
		t.Fatalf("initial Enqueue: res=%+v err=%v", res, err)
	}

	// Directly insert 3 Spotify items into the queue (which all fail in audio-only mode before StartWithOptions).
	for i := 1; i <= 3; i++ {
		if _, err := st.Enqueue(ctx, state.QueueItem{
			GuildID:     "g-wedge",
			Source:      string(media.SourceSpotify),
			URL:         fmt.Sprintf("spotify:track:bad%d", i),
			Title:       fmt.Sprintf("Bad Spotify %d", i),
			RequestedBy: "u1",
		}); err != nil {
			t.Fatalf("st.Enqueue %d: %v", i, err)
		}
	}

	// Skipping the external track fails 3 consecutive queued Spotify items and returns an error.
	if _, err := qc.Skip(ctx); err == nil {
		t.Fatal("expected Skip to fail after 3 consecutive unplayable Spotify items in audio-only mode")
	}

	// Coordinator must NOT remain wedged in modeQueueExternal.
	if qc.IsManagingQueue() {
		t.Fatal("coordinator remained wedged in queue-managing mode after consecutive advance failures")
	}

	// A subsequent valid SoundCloud enqueue must auto-start immediately.
	res2, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/nextvalid12", "u1", false)
	if err != nil {
		t.Fatalf("follow-up Enqueue error: %v", err)
	}
	if !res2.StartedNow {
		t.Fatalf("expected follow-up Enqueue to start immediately, got StartedNow=false (pos=%d)", res2.QueuePosition)
	}
}

func TestQueueCoordinator_SeekFailureCleansUpBenchmarkAndPersistence(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "seek_fail.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if err := st.UpsertSession(ctx, state.SavedSession{
		GuildID:     "g-seekfail",
		ChannelID:   "ch-1",
		OwnerUserID: "u1",
		Volume:      80,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	sp := &queueFakeSpotify{sinkName: "sink-seekfail"}
	resolver := &fakeMediaResolver{}
	failSeek := false
	player := &fakeExtPlayer{
		startErrFn: func(opts media.StartOptions) error {
			if failSeek && opts.StartPosMs > 0 {
				return fmt.Errorf("seek stream start failed")
			}
			return nil
		},
	}

	var nowMu sync.Mutex
	now := time.Unix(1760000000, 0).UTC()
	tracker := newSongBenchmarkTrackerWithDeps(
		"g-seekfail",
		slog.New(slog.DiscardHandler),
		st,
		nil,
		nil,
		func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
		nil,
		0,
	)

	qc := newQueueCoordinator("g-seekfail", 80, st, sp, resolver, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	qc.SetBenchmarkTracker(tracker)
	defer qc.Close()

	res, err := qc.Enqueue(ctx, "https://soundcloud.com/dj/seektrack01", "u1", false)
	if err != nil || !res.StartedNow {
		t.Fatalf("Enqueue: res=%+v err=%v", res, err)
	}

	nowMu.Lock()
	now = now.Add(5 * time.Second)
	nowMu.Unlock()

	failSeek = true
	if _, err := qc.Seek(ctx, 30000); err == nil {
		t.Fatal("expected Seek to return error")
	}

	// SQLite external playback state must be cleared.
	saved, err := st.GetSession(ctx, "g-seekfail")
	if err != nil || saved == nil {
		t.Fatalf("GetSession: saved=%+v err=%v", saved, err)
	}
	if saved.ExtWasPlaying || saved.ExtURL != "" {
		t.Fatalf("expected external persistence to be cleared after failed seek, got ExtWasPlaying=%v ExtURL=%q", saved.ExtWasPlaying, saved.ExtURL)
	}

	// Benchmark tracker must no longer be stuck in isExternal=true; subsequent Spotify tracks must be recorded.
	tracker.OnState(newTrackStatus("spotify:track:afterseek", "After Seek", []string{"Artist"}, 180000, 0, false, false, false))
	nowMu.Lock()
	now = now.Add(5 * time.Second)
	nowMu.Unlock()
	tracker.OnState(newTrackStatus("", "", nil, 0, 0, false, false, true))
	tracker.Close("done")

	rows, err := st.ListSongBenchmarks(ctx, "g-seekfail", 10)
	if err != nil {
		t.Fatalf("ListSongBenchmarks: %v", err)
	}
	foundSpotify := false
	for _, r := range rows {
		if r.TrackURI == "spotify:track:afterseek" {
			foundSpotify = true
		}
	}
	if !foundSpotify {
		t.Fatalf("expected Spotify benchmark after failed external seek to be recorded; rows=%+v", rows)
	}
}

func TestQueueCoordinator_YouTubeSingleToSpotifyPriority(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt_sp.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_yt_sp",
		searchTrackFn: func(_ context.Context, title, artist string, expectedDurationMs int64) (*spotify.QueueResult, error) {
			if title != "Get Lucky" || artist != "Daft Punk" || expectedDurationMs != 248000 {
				return nil, fmt.Errorf("unexpected cleaned query: title=%q artist=%q dur=%d", title, artist, expectedDurationMs)
			}
			return &spotify.QueueResult{
				URI:        "spotify:track:69kOkLUCkxIZYexIgSG8rq",
				Title:      "Get Lucky (Radio Edit)",
				Artists:    []string{"Daft Punk", "Pharrell Williams"},
				DurationMs: 248000,
			}, nil
		},
	}
	res := &fakeMediaResolver{
		ytMeta: map[string][]media.ResolvedTrack{
			"https://www.youtube.com/watch?v=5NV6Rdv1a3I": {
				{
					Source:     media.SourceYouTube,
					URL:        "https://www.youtube.com/watch?v=5NV6Rdv1a3I",
					Title:      "Daft Punk - Get Lucky (Official Audio) [4K]",
					Artist:     "DaftPunkVEVO",
					DurationMs: 248000,
				},
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-yt-sp", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	addRes, err := qc.Enqueue(context.Background(), "https://www.youtube.com/watch?v=5NV6Rdv1a3I", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue YouTube -> Spotify: %v", err)
	}
	if !addRes.MatchedFromYouTube || !addRes.StartedNow {
		t.Fatalf("unexpected QueueAddResult: %+v", addRes)
	}
	if addRes.Item.Source != string(media.SourceSpotify) || addRes.Item.URL != "spotify:track:69kOkLUCkxIZYexIgSG8rq" {
		t.Fatalf("expected bridged Spotify item, got %+v", addRes.Item)
	}
	if player.startCount() != 0 {
		t.Fatalf("MediaPlayer must never be called for YouTube->Spotify bridge, got %d starts", player.startCount())
	}
	sp.mu.Lock()
	playCalls := append([]string(nil), sp.playTrackCalls...)
	sp.mu.Unlock()
	if len(playCalls) != 1 || playCalls[0] != "spotify:track:69kOkLUCkxIZYexIgSG8rq" {
		t.Fatalf("PlayTrackURI calls = %v", playCalls)
	}
	msg := formatQueueAddMessage(addRes)
	if !strings.Contains(msg, "(Spotify, matched from YouTube)") {
		t.Fatalf("formatQueueAddMessage = %q, expected '(Spotify, matched from YouTube)'", msg)
	}
}

func TestQueueCoordinator_YouTubeSingleFallbackToSoundCloud(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt_sc_fb.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_yt_fb",
		searchTrackFn: func(context.Context, string, string, int64) (*spotify.QueueResult, error) {
			return nil, spotify.ErrNoMatch
		},
	}
	res := &fakeMediaResolver{
		ytMeta: map[string][]media.ResolvedTrack{
			"https://youtu.be/rare12345": {
				{
					Source:     media.SourceYouTube,
					URL:        "https://www.youtube.com/watch?v=rare12345",
					Title:      "Rare Remix (Official Video)",
					Artist:     "Underground Artist - Topic",
					DurationMs: 195000,
				},
			},
		},
		scSearch: map[string]*media.ResolvedTrack{
			"Rare Remix Underground Artist": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/underground/rare-remix",
				Title:      "Rare Remix",
				Artist:     "Underground Artist",
				DurationMs: 195000,
				StreamURL:  "https://cf.sndcdn.com/rare-remix",
				ResolvedAt: time.Now(),
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-yt-fb", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	addRes, err := qc.Enqueue(context.Background(), "https://youtu.be/rare12345", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue YouTube -> SoundCloud fallback: %v", err)
	}
	if !addRes.MatchedFromYouTube || !addRes.StartedNow {
		t.Fatalf("unexpected QueueAddResult: %+v", addRes)
	}
	if addRes.Item.Source != string(media.SourceSoundCloud) || addRes.Item.URL != "https://soundcloud.com/underground/rare-remix" {
		t.Fatalf("expected SoundCloud fallback item, got %+v", addRes.Item)
	}
	if opts := player.lastOpts(); opts.TrackURL != "https://soundcloud.com/underground/rare-remix" || opts.Source != media.SourceSoundCloud {
		t.Fatalf("expected MediaPlayer to stream SoundCloud URL, got %+v", opts)
	}
	msg := formatQueueAddMessage(addRes)
	if !strings.Contains(msg, "(SoundCloud, matched from YouTube)") {
		t.Fatalf("formatQueueAddMessage = %q, expected '(SoundCloud, matched from YouTube)'", msg)
	}
}

func TestQueueCoordinator_YouTubeSingleAudioOnlySkipsSpotify(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt_ao.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_yt_ao",
		audioOnly:   true,
	}
	res := &fakeMediaResolver{
		ytMeta: map[string][]media.ResolvedTrack{
			"https://www.youtube.com/watch?v=aoTrack11": {
				{
					Source:     media.SourceYouTube,
					URL:        "https://www.youtube.com/watch?v=aoTrack11",
					Title:      "Artist X - Midnight Drive (Lyrics)",
					Artist:     "Uploader",
					DurationMs: 210000,
				},
			},
		},
		scSearch: map[string]*media.ResolvedTrack{
			"Artist X Midnight Drive": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/artistx/midnight-drive",
				Title:      "Midnight Drive",
				Artist:     "Artist X",
				DurationMs: 210000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-yt-ao", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	addRes, err := qc.Enqueue(context.Background(), "https://www.youtube.com/watch?v=aoTrack11", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue YouTube audio-only: %v", err)
	}
	sp.mu.Lock()
	searchCalls := len(sp.searchCalls)
	sp.mu.Unlock()
	if searchCalls != 0 {
		t.Fatalf("expected audio-only session to skip Spotify search, got %d calls", searchCalls)
	}
	if !addRes.MatchedFromYouTube || addRes.Item.Source != string(media.SourceSoundCloud) ||
		addRes.Item.URL != "https://soundcloud.com/artistx/midnight-drive" {
		t.Fatalf("unexpected audio-only bridged result: %+v", addRes)
	}
	if opts := player.lastOpts(); opts.TrackURL != "https://soundcloud.com/artistx/midnight-drive" {
		t.Fatalf("expected SoundCloud stream, got %+v", opts)
	}
}

func TestQueueCoordinator_YouTubePlaylistBridgesOrderAndSkipsUnmatched(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt_pl.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_yt_pl",
		searchTrackFn: func(_ context.Context, title, _ string, _ int64) (*spotify.QueueResult, error) {
			switch title {
			case "First Song":
				return &spotify.QueueResult{URI: "spotify:track:sp1", Title: "First Song", Artists: []string{"Art1"}, DurationMs: 180000}, nil
			case "Third Song":
				return &spotify.QueueResult{URI: "spotify:track:sp3", Title: "Third Song", Artists: []string{"Art3"}, DurationMs: 200000}, nil
			default:
				return nil, spotify.ErrNoMatch
			}
		},
	}
	res := &fakeMediaResolver{
		ytMeta: map[string][]media.ResolvedTrack{
			"https://www.youtube.com/playlist?list=PLbridge": {
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=v1", Title: "First Song", Artist: "Art1", DurationMs: 180000},
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=v2", Title: "Second Song", Artist: "Art2", DurationMs: 190000},
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=vmiss", Title: "Unmatchable Noise", Artist: "Nobody", DurationMs: 60000},
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=v3", Title: "Third Song", Artist: "Art3", DurationMs: 200000},
			},
		},
		scSearch: map[string]*media.ResolvedTrack{
			"Second Song Art2": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/art2/second-song",
				Title:      "Second Song",
				Artist:     "Art2",
				DurationMs: 190000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-yt-pl", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	addRes, err := qc.Enqueue(context.Background(), "https://www.youtube.com/playlist?list=PLbridge", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue YouTube playlist: %v", err)
	}
	if !addRes.MatchedFromYouTube || !addRes.IsPlaylist || addRes.TrackCount != 3 || addRes.SkippedCount != 1 || !addRes.StartedNow {
		t.Fatalf("unexpected playlist QueueAddResult: %+v", addRes)
	}
	if addRes.Item.URL != "spotify:track:sp1" {
		t.Fatalf("expected first track to be spotify:track:sp1, got %+v", addRes.Item)
	}

	upcoming, err := st.ListQueue(context.Background(), "g-yt-pl")
	if err != nil {
		t.Fatalf("ListQueue: %v", err)
	}
	if len(upcoming) != 2 {
		t.Fatalf("len(upcoming) = %d, want 2: %+v", len(upcoming), upcoming)
	}
	if upcoming[0].URL != "https://soundcloud.com/art2/second-song" || upcoming[1].URL != "spotify:track:sp3" {
		t.Fatalf("playlist order mismatch: %+v", upcoming)
	}
	msg := formatQueueAddMessage(addRes)
	if !strings.Contains(msg, "Loaded **3** tracks (matched from YouTube)") || !strings.Contains(msg, "1 skipped — no match") {
		t.Fatalf("formatQueueAddMessage = %q", msg)
	}
}

func TestQueueCoordinator_PlainTextSearchSpotifyPriorityAndSoundCloudFallback(t *testing.T) {
	ctx := context.Background()

	// 1) Linked Spotify session matches plain-text search on Spotify first.
	st1, err := state.Open(filepath.Join(t.TempDir(), "search_sp.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st1.Close() }()

	sp1 := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_search1",
		searchTrackFn: func(_ context.Context, title, artist string, _ int64) (*spotify.QueueResult, error) {
			if title != "daft punk get lucky" || artist != "" {
				return nil, fmt.Errorf("unexpected search args title=%q artist=%q", title, artist)
			}
			return &spotify.QueueResult{
				URI:        "spotify:track:searchHit1",
				Title:      "Get Lucky",
				Artists:    []string{"Daft Punk"},
				DurationMs: 248000,
			}, nil
		},
	}
	res1 := &fakeMediaResolver{scSearch: map[string]*media.ResolvedTrack{}}
	player1 := &fakeExtPlayer{}
	qc1 := newQueueCoordinator("g-s1", 80, st1, sp1, res1, player1, slog.New(slog.DiscardHandler))
	qc1.tailDrainWait = 0
	defer qc1.Close()

	r1, err := qc1.Enqueue(ctx, "daft punk get lucky", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue search (Spotify hit): %v", err)
	}
	if r1.MatchedFromYouTube || r1.Item.Source != string(media.SourceSpotify) || r1.Item.URL != "spotify:track:searchHit1" {
		t.Fatalf("unexpected search Spotify hit: %+v", r1)
	}

	// 2) Linked Spotify misses -> falls back to SoundCloud search.
	st2, err := state.Open(filepath.Join(t.TempDir(), "search_sc.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st2.Close() }()

	sp2 := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_search2",
		searchTrackFn: func(context.Context, string, string, int64) (*spotify.QueueResult, error) {
			return nil, spotify.ErrNoMatch
		},
	}
	res2 := &fakeMediaResolver{
		scSearch: map[string]*media.ResolvedTrack{
			"obscure soundcloud mix": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/dj/obscure-mix",
				Title:      "Obscure Mix",
				Artist:     "DJ",
				DurationMs: 300000,
			},
		},
	}
	player2 := &fakeExtPlayer{}
	qc2 := newQueueCoordinator("g-s2", 80, st2, sp2, res2, player2, slog.New(slog.DiscardHandler))
	qc2.tailDrainWait = 0
	defer qc2.Close()

	r2, err := qc2.Enqueue(ctx, "obscure soundcloud mix", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue search (SoundCloud fallback): %v", err)
	}
	if r2.MatchedFromYouTube || r2.Item.Source != string(media.SourceSoundCloud) || r2.Item.URL != "https://soundcloud.com/dj/obscure-mix" {
		t.Fatalf("unexpected search SoundCloud fallback: %+v", r2)
	}

	// 3) Audio-only mode -> skips Spotify and searches SoundCloud directly.
	sp3 := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true}},
		sinkName:    "mb_search3",
		audioOnly:   true,
	}
	qc3 := newQueueCoordinator("g-s3", 80, st2, sp3, res2, player2, slog.New(slog.DiscardHandler))
	qc3.tailDrainWait = 0
	defer qc3.Close()

	r3, err := qc3.Enqueue(ctx, "obscure soundcloud mix", "u1", false)
	if err != nil || r3.Item.Source != string(media.SourceSoundCloud) {
		t.Fatalf("Enqueue search (audio-only): res=%+v err=%v", r3, err)
	}
	sp3.mu.Lock()
	s3Calls := len(sp3.searchCalls)
	sp3.mu.Unlock()
	if s3Calls != 0 {
		t.Fatalf("expected 0 Spotify search calls in audio-only mode, got %d", s3Calls)
	}
}

func TestQueueCoordinator_LegacyYouTubeHandling(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "legacy_yt.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_legacy",
		searchTrackFn: func(_ context.Context, title, _ string, _ int64) (*spotify.QueueResult, error) {
			return &spotify.QueueResult{
				URI:        "spotify:track:legacyBridged",
				Title:      title,
				Artists:    []string{"Legacy Artist"},
				DurationMs: 180000,
			}, nil
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-legacy", 80, st, sp, &fakeMediaResolver{}, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	// RestoreExternalPlayback rejects legacy ExtSource="youtube" without calling MediaPlayer.
	if err := qc.RestoreExternalPlayback(ctx, state.SavedSession{
		GuildID:       "g-legacy",
		ExtSource:     "youtube",
		ExtURL:        "https://www.youtube.com/watch?v=old1",
		ExtTitle:      "Old YT",
		ExtPositionMs: 10000,
		ExtWasPlaying: true,
	}); err == nil {
		t.Fatal("expected RestoreExternalPlayback to reject legacy YouTube item")
	}
	if player.startCount() != 0 {
		t.Fatalf("MediaPlayer must not be invoked for legacy YouTube restore, got %d", player.startCount())
	}

	// Legacy SourceYouTube item popped from SQLite play_queue is bridged on the fly.
	if _, err := st.Enqueue(ctx, state.QueueItem{
		GuildID:     "g-legacy",
		Source:      string(media.SourceYouTube),
		URL:         "https://www.youtube.com/watch?v=old2",
		Title:       "Legacy Song",
		Artist:      "Legacy Artist",
		DurationMs:  180000,
		RequestedBy: "u1",
	}); err != nil {
		t.Fatalf("st.Enqueue: %v", err)
	}
	qc.transitionMu.Lock()
	err = qc.startNextFromQueueLocked(ctx)
	qc.transitionMu.Unlock()
	if err != nil {
		t.Fatalf("startNextFromQueueLocked legacy YouTube bridge error: %v", err)
	}
	sp.mu.Lock()
	playCalls := append([]string(nil), sp.playTrackCalls...)
	sp.mu.Unlock()
	if len(playCalls) != 1 || playCalls[0] != "spotify:track:legacyBridged" {
		t.Fatalf("expected legacy queue item to bridge to Spotify, playCalls=%v", playCalls)
	}
	if player.startCount() != 0 {
		t.Fatalf("MediaPlayer must not be invoked for YouTube URL, got %d", player.startCount())
	}
}

func TestQueueCoordinator_YouTubeMultiSongVideoExpansion(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "yt_multi_video.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Connected: true, Stopped: true}},
		sinkName:    "mb_yt_multi",
		searchTrackFn: func(_ context.Context, title, artist string, _ int64) (*spotify.QueueResult, error) {
			switch title {
			case "Albibeno":
				return &spotify.QueueResult{
					URI:        "spotify:track:albibeno",
					Title:      "Albibeno",
					Artists:    []string{artist},
					DurationMs: 421000,
				}, nil
			case "Elevation":
				return &spotify.QueueResult{
					URI:        "spotify:track:elevation",
					Title:      "Elevation",
					Artists:    []string{artist},
					DurationMs: 317000,
				}, nil
			default:
				return nil, spotify.ErrNoMatch
			}
		},
	}
	res := &fakeMediaResolver{
		ytMeta: map[string][]media.ResolvedTrack{
			"https://www.youtube.com/watch?v=OB6X1AZgyWo": {
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=OB6X1AZgyWo", Title: "Albibeno", Artist: "Infected Mushroom", DurationMs: 421000},
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=OB6X1AZgyWo", Title: "Hush Mail", Artist: "Infected Mushroom", DurationMs: 418000},
				{Source: media.SourceYouTube, URL: "https://www.youtube.com/watch?v=OB6X1AZgyWo", Title: "Elevation", Artist: "Infected Mushroom", DurationMs: 317000},
			},
		},
		scSearch: map[string]*media.ResolvedTrack{
			"Hush Mail Infected Mushroom": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/infectedmushroom/hush-mail",
				Title:      "Hush Mail",
				Artist:     "Infected Mushroom",
				DurationMs: 418000,
			},
		},
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("g-yt-multi", 80, st, sp, res, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	defer qc.Close()

	addRes, err := qc.Enqueue(context.Background(), "https://www.youtube.com/watch?v=OB6X1AZgyWo", "u1", false)
	if err != nil {
		t.Fatalf("Enqueue multi-song YouTube video: %v", err)
	}
	if !addRes.MatchedFromYouTube || !addRes.IsPlaylist || addRes.TrackCount != 3 || !addRes.StartedNow {
		t.Fatalf("unexpected multi-song QueueAddResult: %+v", addRes)
	}
	if addRes.Item.URL != "spotify:track:albibeno" {
		t.Fatalf("expected first track to start on Spotify, got %+v", addRes.Item)
	}

	upcoming, err := st.ListQueue(context.Background(), "g-yt-multi")
	if err != nil {
		t.Fatalf("ListQueue: %v", err)
	}
	if len(upcoming) != 2 {
		t.Fatalf("len(upcoming) = %d, want 2: %+v", len(upcoming), upcoming)
	}
	if upcoming[0].URL != "https://soundcloud.com/infectedmushroom/hush-mail" || upcoming[1].URL != "spotify:track:elevation" {
		t.Fatalf("unexpected queued order: %+v", upcoming)
	}

	msg := formatQueueAddMessage(addRes)
	if !strings.Contains(msg, "Loaded **3** tracks (matched from YouTube)") || !strings.Contains(msg, "with **2** more queued") {
		t.Fatalf("formatQueueAddMessage = %q", msg)
	}
}
