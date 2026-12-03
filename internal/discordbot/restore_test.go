package discordbot

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

type fakeSession struct {
	mu          sync.Mutex
	closed      bool
	status      *spotify.Status
	onState     func(*spotify.Status)
	onPosTick   func(spotify.PositionTick)
	volumeCalls []int
	resumeCalls []struct {
		contextURI string
		trackURI   string
		positionMs int64
	}
}

func (f *fakeSession) Status(context.Context) (*spotify.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}
func (f *fakeSession) AuthPrompt() *spotify.AuthPrompt { return nil }
func (f *fakeSession) Pause(context.Context) error     { return nil }
func (f *fakeSession) Resume(context.Context) error    { return nil }
func (f *fakeSession) Next(context.Context) error      { return nil }
func (f *fakeSession) Previous(context.Context) error  { return nil }
func (f *fakeSession) Queue(context.Context, string) (*spotify.QueueResult, error) {
	return nil, nil
}
func (f *fakeSession) ResumePlayback(_ context.Context, contextURI, trackURI string, positionMs int64) error {
	f.mu.Lock()
	f.resumeCalls = append(f.resumeCalls, struct {
		contextURI string
		trackURI   string
		positionMs int64
	}{contextURI: contextURI, trackURI: trackURI, positionMs: positionMs})
	f.mu.Unlock()
	return nil
}
func (f *fakeSession) OnStateChange(fn func(*spotify.Status)) {
	f.mu.Lock()
	f.onState = fn
	f.mu.Unlock()
}
func (f *fakeSession) OnPositionTick(fn func(spotify.PositionTick)) {
	f.mu.Lock()
	f.onPosTick = fn
	f.mu.Unlock()
}
func (f *fakeSession) SetVolume(_ context.Context, percent int) error {
	f.mu.Lock()
	f.volumeCalls = append(f.volumeCalls, percent)
	f.mu.Unlock()
	return nil
}
func (f *fakeSession) DeviceName() string                        { return "TestBot" }
func (f *fakeSession) NewFrameProvider() voice.OpusFrameProvider { return nil }
func (f *fakeSession) Close(context.Context) error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func TestBuildSavedSessionAndVolumeExtraction(t *testing.T) {
	sess := guildSession{
		guildID:     snowflake.ID(111),
		channelID:   snowflake.ID(222),
		ownerUserID: snowflake.ID(333),
	}

	// Nil status falls back to default volume and not playing.
	saved := buildSavedSession(sess, nil, 80)
	if saved.GuildID != "111" || saved.ChannelID != "222" || saved.OwnerUserID != "333" || saved.Volume != 80 || saved.WasPlaying {
		t.Fatalf("unexpected saved session with nil status: %+v", saved)
	}

	// Active playing track captures URI, context, position, volume, and WasPlaying=true.
	stPlaying := &spotify.Status{
		Connected:   true,
		Volume:      65,
		VolumeSteps: 100,
		ContextURI:  "spotify:playlist:abc",
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:xyz",
			PositionMs: 12345,
		},
	}
	savedPlaying := buildSavedSession(sess, stPlaying, 80)
	if savedPlaying.Volume != 65 || savedPlaying.ContextURI != "spotify:playlist:abc" ||
		savedPlaying.TrackURI != "spotify:track:xyz" || savedPlaying.PositionMs != 12345 || !savedPlaying.WasPlaying {
		t.Fatalf("unexpected saved playing session: %+v", savedPlaying)
	}

	// Paused track preserves track/position/volume with WasPlaying=false.
	stPaused := &spotify.Status{
		Connected:   true,
		Paused:      true,
		Volume:      40,
		VolumeSteps: 100,
		ContextURI:  "spotify:playlist:abc",
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:xyz",
			PositionMs: 22222,
		},
	}
	savedPaused := buildSavedSession(sess, stPaused, 80)
	if savedPaused.Volume != 40 || savedPaused.PositionMs != 22222 || savedPaused.WasPlaying {
		t.Fatalf("unexpected saved paused session: %+v", savedPaused)
	}
}

func TestBot_RestoreHelpersAndStateStorePersistence(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("state.Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	b := &Bot{
		cfg:            &config.Config{SpotifyInitialVolume: 80},
		store:          st,
		log:            slog.New(slog.DiscardHandler),
		sessions:       newSessionRegistry(),
		restoredGuilds: make(map[snowflake.ID]bool),
	}

	// markRestoreAttempted returns true once per guild.
	if !b.markRestoreAttempted(100) {
		t.Fatal("first markRestoreAttempted(100) should return true")
	}
	if b.markRestoreAttempted(100) {
		t.Fatal("second markRestoreAttempted(100) should return false")
	}
	if !b.markRestoreAttempted(200) {
		t.Fatal("first markRestoreAttempted(200) should return true")
	}

	guildID := snowflake.ID(555)
	chanID := snowflake.ID(666)
	userID := snowflake.ID(777)

	fake := &fakeSession{
		status: &spotify.Status{
			Connected:   true,
			Volume:      75,
			VolumeSteps: 100,
			ContextURI:  "spotify:album:a1",
			Track: &spotify.TrackInfo{
				URI:        "spotify:track:t1",
				PositionMs: 54321,
			},
		},
	}

	gs := guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		spSession:   fake,
	}
	b.sessions.Set(gs)
	b.saveNewSession(guildID, chanID, userID, 80, false)
	b.attachStatePersistence(guildID, fake)

	// Trigger live state change callback and verify SQLite gets updated.
	fake.mu.Lock()
	cb := fake.onState
	fake.mu.Unlock()
	if cb == nil {
		t.Fatal("expected OnStateChange callback to be registered")
	}
	cb(fake.status)

	ctx := context.Background()
	got, err := st.GetSession(ctx, guildID.String())
	if err != nil || got == nil {
		t.Fatalf("GetSession error=%v got=%v", err, got)
	}
	if got.Volume != 75 || got.ContextURI != "spotify:album:a1" || got.TrackURI != "spotify:track:t1" ||
		got.PositionMs != 54321 || !got.WasPlaying {
		t.Fatalf("unexpected persisted state after OnStateChange: %+v", got)
	}

	// Trigger periodic OnPositionTick and verify SQLite position_ms updates without altering metadata.
	fake.mu.Lock()
	tickCb := fake.onPosTick
	fake.mu.Unlock()
	if tickCb == nil {
		t.Fatal("expected OnPositionTick callback to be registered")
	}
	tickCb(spotify.PositionTick{
		TrackURI:   "spotify:track:t1",
		PositionMs: 112233,
		DurationMs: 240000,
		Paused:     false,
		Loading:    false,
	})
	got, err = st.GetSession(ctx, guildID.String())
	if err != nil || got == nil {
		t.Fatalf("GetSession after tick error=%v got=%v", err, got)
	}
	if got.PositionMs != 112233 || got.ChannelID != chanID.String() || got.TrackURI != "spotify:track:t1" || !got.WasPlaying {
		t.Fatalf("unexpected persisted state after OnPositionTick: %+v", got)
	}

	// Channel move updates SQLite.
	b.updateSavedChannel(guildID, snowflake.ID(667))
	got, _ = st.GetSession(ctx, guildID.String())
	if got.ChannelID != "667" {
		t.Fatalf("ChannelID = %q, want 667", got.ChannelID)
	}

	// Shutdown snapshot saves updated position/state without deleting row.
	fake.mu.Lock()
	fake.status.Track.PositionMs = 99999
	fake.mu.Unlock()
	gs.channelID = snowflake.ID(667)
	b.saveSessionSnapshotForShutdown(gs)
	got, _ = st.GetSession(ctx, guildID.String())
	if got.PositionMs != 99999 {
		t.Fatalf("PositionMs = %d, want 99999 after shutdown snapshot", got.PositionMs)
	}

	// Delete removes row cleanly.
	b.deleteSavedSession(guildID)
	got, err = st.GetSession(ctx, guildID.String())
	if err != nil || got != nil {
		t.Fatalf("expected nil after deleteSavedSession, got=%v err=%v", got, err)
	}
}

func newGraceTestBot(t *testing.T, st SessionStore, delay time.Duration, listeners *atomic.Int32) (*Bot, *fakeSession, snowflake.ID, snowflake.ID) {
	t.Helper()
	guildID := snowflake.ID(9001)
	chanID := snowflake.ID(9002)
	userID := snowflake.ID(9003)

	b := &Bot{
		cfg:             &config.Config{SpotifyInitialVolume: 80},
		store:           st,
		log:             slog.New(slog.DiscardHandler),
		sessions:        newSessionRegistry(),
		restoredGuilds:  make(map[snowflake.ID]bool),
		emptyLeaveDelay: delay,
		leaveTimers:     make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:   make(map[snowflake.ID]uint64),
		listenerCounter: func(_, _, _ snowflake.ID) int {
			return int(listeners.Load())
		},
	}

	fake := &fakeSession{}
	b.sessions.Set(guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		spSession:   fake,
	})
	b.saveNewSession(guildID, chanID, userID, 80, false)
	return b, fake, guildID, chanID
}

func TestBot_EmptyLeaveGracePeriod_CancelsOnRejoin(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "grace_rejoin.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var listeners atomic.Int32
	b, fake, guildID, chanID := newGraceTestBot(t, st, 80*time.Millisecond, &listeners)
	defer b.cancelAllEmptyLeaves()

	b.scheduleEmptyLeave(guildID, chanID)
	time.Sleep(20 * time.Millisecond)

	listeners.Store(1)
	if cancelled := b.cancelEmptyLeave(guildID); !cancelled {
		t.Fatal("expected cancelEmptyLeave to cancel pending timer")
	}

	time.Sleep(100 * time.Millisecond)
	if _, ok := b.sessions.GetByGuild(guildID); !ok {
		t.Fatal("expected session to stay active after listener rejoined within grace period")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if closed {
		t.Fatal("expected session not to be closed after rejoin")
	}
	saved, err := st.GetSession(context.Background(), guildID.String())
	if err != nil || saved == nil {
		t.Fatalf("expected SQLite row to remain intact, got=%v err=%v", saved, err)
	}
}

func TestBot_EmptyLeaveGracePeriod_LeavesAfterDelay(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "grace_leave.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var listeners atomic.Int32
	b, fake, guildID, chanID := newGraceTestBot(t, st, 40*time.Millisecond, &listeners)
	defer b.cancelAllEmptyLeaves()

	b.scheduleEmptyLeave(guildID, chanID)

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		_, stillActive := b.sessions.GetByGuild(guildID)
		fake.mu.Lock()
		isClosed := fake.closed
		fake.mu.Unlock()
		if !stillActive && isClosed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := b.sessions.GetByGuild(guildID); ok {
		t.Fatal("expected session to be removed after grace period elapsed")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected spSession.Close to be called after grace period elapsed")
	}
	saved, err := st.GetSession(context.Background(), guildID.String())
	if err != nil || saved != nil {
		t.Fatalf("expected SQLite row to be deleted after grace leave, got=%v err=%v", saved, err)
	}
}

func TestBot_EmptyLeaveGracePeriod_ReChecksListenersOnExpiry(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "grace_recheck.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var listeners atomic.Int32
	b, fake, guildID, chanID := newGraceTestBot(t, st, 40*time.Millisecond, &listeners)
	defer b.cancelAllEmptyLeaves()

	b.scheduleEmptyLeave(guildID, chanID)
	listeners.Store(1) // listener returned without explicit cancel call before timer fires

	time.Sleep(90 * time.Millisecond)
	if _, ok := b.sessions.GetByGuild(guildID); !ok {
		t.Fatal("expected session to remain active when listeners > 0 at expiry")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if closed {
		t.Fatal("expected session not to close when listeners > 0 at expiry")
	}
	saved, err := st.GetSession(context.Background(), guildID.String())
	if err != nil || saved == nil {
		t.Fatalf("expected SQLite row to remain intact, got=%v err=%v", saved, err)
	}
}

func TestBot_EmptyLeaveGracePeriod_ShutdownPreservesState(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "grace_shutdown.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var listeners atomic.Int32
	b, _, guildID, chanID := newGraceTestBot(t, st, 30*time.Millisecond, &listeners)
	defer b.cancelAllEmptyLeaves()

	b.scheduleEmptyLeave(guildID, chanID)
	b.shuttingDown.Store(true)

	time.Sleep(80 * time.Millisecond)
	saved, err := st.GetSession(context.Background(), guildID.String())
	if err != nil || saved == nil {
		t.Fatalf("expected SQLite row to stay preserved during shutdown, got=%v err=%v", saved, err)
	}
}

func TestClampBitrateToChannel(t *testing.T) {
	if got := clampBitrateToChannel(510000, 96000); got != 96000 {
		t.Fatalf("clampBitrateToChannel(510000, 96000) = %d, want 96000", got)
	}
	if got := clampBitrateToChannel(64000, 96000); got != 64000 {
		t.Fatalf("clampBitrateToChannel(64000, 96000) = %d, want 64000", got)
	}
	if got := clampBitrateToChannel(510000, 384000); got != 384000 {
		t.Fatalf("clampBitrateToChannel(510000, 384000) = %d, want 384000", got)
	}
	if got := clampBitrateToChannel(510000, 0); got != 510000 {
		t.Fatalf("clampBitrateToChannel(510000, 0) = %d, want 510000", got)
	}
}

type fakeSpotifyManager struct {
	mu               sync.Mutex
	linkedUsers      map[string]spotify.LinkStatus
	startCalls       []string
	audioOnlyCalls   []string
	newAudioOnlySess func(sessionKey string) spotify.Session
	newSpotifySess   func(userID, sessionKey string) spotify.Session
}

func (m *fakeSpotifyManager) LinkStatus(userID string) (spotify.LinkStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.linkedUsers != nil {
		if st, ok := m.linkedUsers[userID]; ok {
			return st, nil
		}
	}
	return spotify.LinkStatus{}, nil
}
func (m *fakeSpotifyManager) StartLink(context.Context, string) (*spotify.LinkResult, error) {
	return nil, nil
}
func (m *fakeSpotifyManager) CompleteLinkFromURL(context.Context, string, string) (string, error) {
	return "", nil
}
func (m *fakeSpotifyManager) Unlink(string) error { return nil }
func (m *fakeSpotifyManager) StartSession(_ context.Context, userID, sessionKey string) (spotify.Session, error) {
	m.mu.Lock()
	m.startCalls = append(m.startCalls, userID+":"+sessionKey)
	fn := m.newSpotifySess
	m.mu.Unlock()
	if fn != nil {
		return fn(userID, sessionKey), nil
	}
	return &fakeSession{}, nil
}
func (m *fakeSpotifyManager) StartAudioOnlySession(_ context.Context, sessionKey string) (spotify.Session, error) {
	m.mu.Lock()
	m.audioOnlyCalls = append(m.audioOnlyCalls, sessionKey)
	fn := m.newAudioOnlySess
	m.mu.Unlock()
	if fn != nil {
		return fn(sessionKey), nil
	}
	return &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true, DeviceName: "YouTube / SoundCloud Mode", Volume: 80, VolumeSteps: 100}},
		sinkName:    "mb_ao_" + sessionKey,
		audioOnly:   true,
	}, nil
}
func (m *fakeSpotifyManager) Close() error { return nil }

type basicSpotifyManager struct {
	linked bool
}

func (m *basicSpotifyManager) LinkStatus(string) (spotify.LinkStatus, error) {
	return spotify.LinkStatus{Linked: m.linked}, nil
}
func (m *basicSpotifyManager) StartLink(context.Context, string) (*spotify.LinkResult, error) {
	return nil, nil
}
func (m *basicSpotifyManager) CompleteLinkFromURL(context.Context, string, string) (string, error) {
	return "", nil
}
func (m *basicSpotifyManager) Unlink(string) error { return nil }
func (m *basicSpotifyManager) StartSession(context.Context, string, string) (spotify.Session, error) {
	return &fakeSession{}, nil
}
func (m *basicSpotifyManager) Close() error { return nil }

func TestResolveJoinMode_SpotifyFreeAndLinked(t *testing.T) {
	mgr := &fakeSpotifyManager{
		linkedUsers: map[string]spotify.LinkStatus{
			"linked-user": {Linked: true, Username: "alice"},
		},
	}
	b := &Bot{spotify: mgr}

	ao, err := b.resolveJoinMode("unlinked-user")
	if err != nil || !ao {
		t.Fatalf("resolveJoinMode(unlinked) = (%v, %v), want (true, nil)", ao, err)
	}
	ao, err = b.resolveJoinMode("linked-user")
	if err != nil || ao {
		t.Fatalf("resolveJoinMode(linked) = (%v, %v), want (false, nil)", ao, err)
	}

	// Manager without AudioOnlyManager returns ErrNotLinked for unlinked users.
	bBasic := &Bot{spotify: &basicSpotifyManager{linked: false}}
	if _, err := bBasic.resolveJoinMode("unlinked-user"); err != spotify.ErrNotLinked {
		t.Fatalf("basic manager resolveJoinMode(unlinked) err = %v, want ErrNotLinked", err)
	}
}

func TestBuildSavedSession_AudioOnlyAndExternalSnapshot(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "snap.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp := &queueFakeSpotify{
		fakeSession: fakeSession{status: &spotify.Status{Stopped: true, Volume: 60, VolumeSteps: 100}},
		sinkName:    "mb_snap",
		audioOnly:   true,
	}
	player := &fakeExtPlayer{}
	qc := newQueueCoordinator("111", 60, st, sp, &fakeMediaResolver{}, player, slog.New(slog.DiscardHandler))
	qc.tailDrainWait = 0
	var simPos atomic.Int64
	simPos.Store(47000)
	qc.extPosFn = func(*media.PlaybackHandle) int64 { return simPos.Load() }
	defer qc.Close()

	if err := qc.RestoreExternalPlayback(context.Background(), state.SavedSession{
		GuildID:       "111",
		ExtSource:     "youtube",
		ExtURL:        "https://www.youtube.com/watch?v=snap1",
		ExtTitle:      "Snap Track",
		ExtArtist:     "Snap Artist",
		ExtDurationMs: 180000,
		ExtPositionMs: 47000,
		ExtWasPlaying: true,
	}); err != nil {
		t.Fatalf("RestoreExternalPlayback: %v", err)
	}

	sess := guildSession{
		guildID:     snowflake.ID(111),
		channelID:   snowflake.ID(222),
		ownerUserID: snowflake.ID(333),
		audioOnly:   true,
		spSession:   sp,
		queue:       qc,
	}
	saved := buildSavedSession(sess, nil, 80)
	if !saved.AudioOnly || saved.Volume != 60 || saved.ExtURL != "https://www.youtube.com/watch?v=snap1" ||
		saved.ExtPositionMs != 47000 || !saved.ExtWasPlaying || saved.ExtPaused {
		t.Fatalf("unexpected audio-only playing snapshot: %+v", saved)
	}

	// Pause and check shutdown snapshot preserves paused state!
	if _, err := qc.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	savedPaused := buildSavedSession(sess, nil, 80)
	if !savedPaused.AudioOnly || !savedPaused.ExtPaused || savedPaused.ExtWasPlaying || savedPaused.ExtPositionMs != 47000 {
		t.Fatalf("unexpected audio-only paused snapshot: %+v", savedPaused)
	}
}

func TestTryRestoreGuild_AudioOnlyAndExternalPlayback(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "restore_ao.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	guildPlaying := snowflake.ID(7001)
	guildPaused := snowflake.ID(7002)

	if err := st.UpsertSession(ctx, state.SavedSession{
		GuildID:       guildPlaying.String(),
		ChannelID:     "8001",
		OwnerUserID:   "9001",
		Volume:        65,
		AudioOnly:     true,
		ExtSource:     "youtube",
		ExtURL:        "https://www.youtube.com/watch?v=rest1",
		ExtTitle:      "Restored YT",
		ExtArtist:     "YT Author",
		ExtDurationMs: 200000,
		ExtPositionMs: 92000,
		ExtWasPlaying: true,
	}); err != nil {
		t.Fatalf("UpsertSession playing: %v", err)
	}

	if err := st.UpsertSession(ctx, state.SavedSession{
		GuildID:       guildPaused.String(),
		ChannelID:     "8002",
		OwnerUserID:   "9002",
		Volume:        50,
		AudioOnly:     true,
		ExtSource:     "soundcloud",
		ExtURL:        "https://soundcloud.com/dj/rest2",
		ExtTitle:      "Restored SC Paused",
		ExtDurationMs: 180000,
		ExtPositionMs: 41000,
		ExtPaused:     true,
	}); err != nil {
		t.Fatalf("UpsertSession paused: %v", err)
	}

	mgr := &fakeSpotifyManager{}
	player := &fakeExtPlayer{}
	restoreCtx, restoreCancel := context.WithCancel(context.Background())
	defer restoreCancel()

	b := &Bot{
		cfg:            &config.Config{SpotifyInitialVolume: 80},
		access:         NewAccessControl(nil, nil, nil),
		spotify:        mgr,
		store:          st,
		resolver:       &fakeMediaResolver{},
		extPlayer:      player,
		log:            slog.New(slog.DiscardHandler),
		sessions:       newSessionRegistry(),
		restoreCtx:     restoreCtx,
		restoreCancel:  restoreCancel,
		restoredGuilds: make(map[snowflake.ID]bool),
		listenerCounter: func(_, _, _ snowflake.ID) int {
			return 2
		},
		voiceConnector: func(_ context.Context, _, _ snowflake.ID) (voice.Conn, error) {
			return nil, nil
		},
	}

	// Restore playing audio-only guild session -> starts AudioOnlySession and resumes YT at 92s!
	b.tryRestoreGuild(guildPlaying)
	sess1, ok := b.sessions.GetByGuild(guildPlaying)
	if !ok {
		t.Fatal("expected guildPlaying session to be restored")
	}
	defer b.teardownSession(ctx, sess1, "test done")
	if !sess1.audioOnly {
		t.Fatal("expected restored session to have audioOnly=true")
	}
	if ext := sess1.queue.ExternalStatus(); ext == nil || ext.Paused || ext.Item.URL != "https://www.youtube.com/watch?v=rest1" {
		t.Fatalf("unexpected restored playing external status: %+v", ext)
	}
	if opts := player.lastOpts(); opts.TrackURL != "https://www.youtube.com/watch?v=rest1" || opts.StartPosMs != 92000 || opts.InitialVolume != 65 {
		t.Fatalf("unexpected restored player opts: %+v", opts)
	}

	// Restore paused audio-only guild session -> starts AudioOnlySession, restores paused at 41s without invoking player!
	startsBeforePaused := player.startCount()
	b.tryRestoreGuild(guildPaused)
	sess2, ok := b.sessions.GetByGuild(guildPaused)
	if !ok {
		t.Fatal("expected guildPaused session to be restored")
	}
	defer b.teardownSession(ctx, sess2, "test done")
	if !sess2.audioOnly {
		t.Fatal("expected guildPaused session to have audioOnly=true")
	}
	if player.startCount() != startsBeforePaused {
		t.Fatal("expected paused external restore not to invoke player")
	}
	if ext := sess2.queue.ExternalStatus(); ext == nil || !ext.Paused || ext.PositionMs != 41000 || ext.Item.URL != "https://soundcloud.com/dj/rest2" {
		t.Fatalf("unexpected restored paused external status: %+v", ext)
	}

	mgr.mu.Lock()
	aoCount := len(mgr.audioOnlyCalls)
	spCount := len(mgr.startCalls)
	mgr.mu.Unlock()
	if aoCount != 2 || spCount != 0 {
		t.Fatalf("expected 2 StartAudioOnlySession calls and 0 StartSession calls, got ao=%d sp=%d", aoCount, spCount)
	}
}
