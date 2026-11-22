package discordbot

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

func newIdleTestBot(t *testing.T, st SessionStore, timeout, checkInterval time.Duration, configured bool) *Bot {
	t.Helper()
	return &Bot{
		cfg:                 &config.Config{SpotifyInitialVolume: 80, IdleLeaveTimeout: timeout},
		store:               st,
		log:                 slog.New(slog.DiscardHandler),
		sessions:            newSessionRegistry(),
		restoredGuilds:      make(map[snowflake.ID]bool),
		emptyLeaveDelay:     30 * time.Second,
		idleLeaveTimeout:    timeout,
		idleLeaveConfigured: configured,
		idleCheckInterval:   checkInterval,
		leaveTimers:         make(map[snowflake.ID]*time.Timer),
		leaveTimerGen:       make(map[snowflake.ID]uint64),
	}
}

func waitForChan(t *testing.T, ch <-chan struct{}, maxWait time.Duration, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(maxWait):
		t.Fatalf("timed out waiting for %s after %s", desc, maxWait)
	}
}

func newTestExternalQueueCoordinator(paused bool) *queueCoordinator {
	ctx, cancel := context.WithCancel(context.Background())
	return &queueCoordinator{
		ctx:    ctx,
		cancel: cancel,
		mode:   modeQueueExternal,
		currentItem: &state.QueueItem{
			Source: "youtube",
			URL:    "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			Title:  "Test Track",
		},
		volume:         80,
		externalPaused: paused,
	}
}

func TestBot_IdleDisconnect_NothingPlaying_Spotify(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "idle_spotify.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	b := newIdleTestBot(t, st, 60*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8101)
	chanID := snowflake.ID(8102)
	userID := snowflake.ID(8103)

	fake := &fakeSession{
		status: &spotify.Status{Connected: true, Stopped: true},
	}
	b.saveNewSession(guildID, chanID, userID, 80, false)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected registered session with active idle monitor")
	}

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect (Spotify nothing playing)")

	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected guild session to be removed after idle timeout")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected Spotify session to be closed after idle timeout")
	}
	saved, err := st.GetSession(context.Background(), guildID.String())
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if saved != nil {
		t.Fatalf("expected persisted session to be deleted after idle disconnect, got %+v", saved)
	}
}

func TestBot_IdleDisconnect_NothingPlaying_AudioOnly(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "idle_audio_only.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	b := newIdleTestBot(t, st, 60*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8201)
	chanID := snowflake.ID(8202)
	userID := snowflake.ID(8203)

	fake := &fakeSession{
		status: &spotify.Status{Connected: false, Stopped: true},
	}
	b.saveNewSession(guildID, chanID, userID, 80, true)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		audioOnly:   true,
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected registered audio-only session with active idle monitor")
	}

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect (audio-only nothing playing)")

	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected audio-only session to be removed after idle timeout")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected audio-only session to be closed after idle timeout")
	}
}

func TestBot_IdleDisconnect_PausedSpotify(t *testing.T) {
	b := newIdleTestBot(t, nil, 60*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8301)

	fake := &fakeSession{
		status: &spotify.Status{
			Connected: true,
			Stopped:   false,
			Paused:    true,
			Track:     &spotify.TrackInfo{URI: "spotify:track:paused123", Name: "Paused Song"},
		},
	}
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8302),
		ownerUserID: snowflake.ID(8303),
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected session with idle monitor")
	}

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect (Spotify paused)")

	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected paused Spotify session to disconnect after idle timeout")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected paused Spotify session to be closed")
	}
}

func TestBot_IdleDisconnect_PausedExternal(t *testing.T) {
	b := newIdleTestBot(t, nil, 60*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8401)

	fake := &fakeSession{status: &spotify.Status{Stopped: true}}
	qc := newTestExternalQueueCoordinator(true)

	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8402),
		ownerUserID: snowflake.ID(8403),
		audioOnly:   true,
		spSession:   fake,
		queue:       qc,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected session with idle monitor")
	}

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect (external YT/SC paused)")

	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected paused external playback session to disconnect after idle timeout")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected session to be closed after paused external idle timeout")
	}
}

func TestBot_IdleDisconnect_ActiveSpotifyStaysConnectedAndResetsTimer(t *testing.T) {
	b := newIdleTestBot(t, nil, 80*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8501)

	fake := &fakeSession{
		status: &spotify.Status{
			Connected: true,
			Stopped:   false,
			Paused:    false,
			Track:     &spotify.TrackInfo{URI: "spotify:track:playing123", Name: "Active Song"},
		},
	}
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8502),
		ownerUserID: snowflake.ID(8503),
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected session with idle monitor")
	}

	// Stay actively playing well past the 80ms timeout.
	time.Sleep(140 * time.Millisecond)
	if _, stillActive := b.sessions.GetByGuild(guildID); !stillActive {
		t.Fatal("expected actively playing Spotify session NOT to disconnect")
	}

	// Pause playback and confirm it disconnects after the idle timeout elapses.
	pausedAt := time.Now()
	fake.mu.Lock()
	fake.status = &spotify.Status{
		Connected: true,
		Stopped:   false,
		Paused:    true,
		Track:     &spotify.TrackInfo{URI: "spotify:track:playing123", Name: "Active Song"},
	}
	fake.mu.Unlock()

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect after pausing Spotify")
	if elapsed := time.Since(pausedAt); elapsed < 50*time.Millisecond {
		t.Fatalf("expected idle timer to reset while playing, disconnected too quickly (%v)", elapsed)
	}
	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected session to disconnect after pausing")
	}
}

func TestBot_IdleDisconnect_ActiveExternalStaysConnectedAndResetsTimer(t *testing.T) {
	b := newIdleTestBot(t, nil, 80*time.Millisecond, 10*time.Millisecond, true)
	guildID := snowflake.ID(8601)

	fake := &fakeSession{status: &spotify.Status{Stopped: true}}
	qc := newTestExternalQueueCoordinator(false)

	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8602),
		ownerUserID: snowflake.ID(8603),
		audioOnly:   true,
		spSession:   fake,
		queue:       qc,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected session with idle monitor")
	}

	// Stay actively playing well past the 80ms timeout.
	time.Sleep(140 * time.Millisecond)
	if _, stillActive := b.sessions.GetByGuild(guildID); !stillActive {
		t.Fatal("expected actively playing external session NOT to disconnect")
	}

	// Pause external playback and confirm it disconnects after a fresh timeout.
	pausedAt := time.Now()
	qc.mu.Lock()
	qc.externalPaused = true
	qc.mu.Unlock()

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect after pausing external playback")
	if elapsed := time.Since(pausedAt); elapsed < 50*time.Millisecond {
		t.Fatalf("expected idle timer to reset while external playback was active, disconnected too quickly (%v)", elapsed)
	}
	if _, stillActive := b.sessions.GetByGuild(guildID); stillActive {
		t.Fatal("expected session to disconnect after pausing external playback")
	}
}

func TestBot_IdleDisconnect_DisabledWhenZero(t *testing.T) {
	b := newIdleTestBot(t, nil, 0, 10*time.Millisecond, true)
	guildID := snowflake.ID(8701)

	fake := &fakeSession{status: &spotify.Status{Stopped: true}}
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8702),
		ownerUserID: snowflake.ID(8703),
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok {
		t.Fatal("expected session to be registered")
	}
	if sess.idle != nil {
		t.Fatal("expected no idle monitor when IdleLeaveTimeout == 0")
	}

	time.Sleep(80 * time.Millisecond)
	if _, stillActive := b.sessions.GetByGuild(guildID); !stillActive {
		t.Fatal("expected session to remain connected when idle disconnect is disabled")
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if closed {
		t.Fatal("expected session not to be closed when idle disconnect is disabled")
	}
}

func TestBot_IdleDisconnect_StopsCleanlyOnEarlyTeardown(t *testing.T) {
	b := newIdleTestBot(t, nil, 5*time.Second, 20*time.Millisecond, true)
	guildID := snowflake.ID(8801)

	fake := &fakeSession{status: &spotify.Status{Stopped: true}}
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   snowflake.ID(8802),
		ownerUserID: snowflake.ID(8803),
		spSession:   fake,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected session with idle monitor")
	}

	// Simulate /leave or Close tearing down the session early.
	b.opMu.Lock()
	popped, ok := b.sessions.PopByGuild(guildID)
	if !ok {
		b.opMu.Unlock()
		t.Fatal("expected PopByGuild to succeed")
	}
	b.teardownSession(context.Background(), popped, "user ran /leave")
	b.opMu.Unlock()

	waitForChan(t, sess.idle.done, 500*time.Millisecond, "idle monitor goroutine exit on early teardown")
}

func TestBot_IdleDisconnect_ClearsPersistedQueue(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "idle_clears_queue.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	guildID := snowflake.ID(8901)
	otherGuildID := snowflake.ID(8999)
	chanID := snowflake.ID(8902)
	userID := snowflake.ID(8903)

	if _, err := st.Enqueue(ctx, state.QueueItem{
		GuildID: guildID.String(),
		Source:  "youtube",
		URL:     "https://www.youtube.com/watch?v=idleQueue001",
		Title:   "Queued Track 1",
	}); err != nil {
		t.Fatalf("Enqueue guild track: %v", err)
	}
	if _, err := st.Enqueue(ctx, state.QueueItem{
		GuildID: otherGuildID.String(),
		Source:  "youtube",
		URL:     "https://www.youtube.com/watch?v=otherGuild01",
		Title:   "Other Guild Track",
	}); err != nil {
		t.Fatalf("Enqueue other guild track: %v", err)
	}

	b := newIdleTestBot(t, st, 60*time.Millisecond, 10*time.Millisecond, true)
	fake := &fakeSession{status: &spotify.Status{Connected: false, Stopped: true}}
	qc := newQueueCoordinator(guildID.String(), 80, st, fake, nil, nil, slog.New(slog.DiscardHandler))
	qc.mu.Lock()
	qc.mode = modeQueueExternal
	qc.currentItem = &state.QueueItem{
		GuildID: guildID.String(),
		Source:  "youtube",
		URL:     "https://www.youtube.com/watch?v=pausedTrack1",
		Title:   "Paused Track",
	}
	qc.externalPaused = true
	qc.mu.Unlock()

	b.saveNewSession(guildID, chanID, userID, 80, true)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		audioOnly:   true,
		spSession:   fake,
		queue:       qc,
	})

	sess, ok := b.sessions.GetByGuild(guildID)
	if !ok || sess.idle == nil {
		t.Fatal("expected registered session with active idle monitor")
	}

	waitForChan(t, sess.idle.done, time.Second, "idle disconnect clearing persisted queue")

	count, err := st.QueueCount(ctx, guildID.String())
	if err != nil {
		t.Fatalf("QueueCount(%s): %v", guildID, err)
	}
	if count != 0 {
		t.Fatalf("expected queue for idle-disconnected guild to be cleared, got %d item(s)", count)
	}

	otherCount, err := st.QueueCount(ctx, otherGuildID.String())
	if err != nil {
		t.Fatalf("QueueCount(%s): %v", otherGuildID, err)
	}
	if otherCount != 1 {
		t.Fatalf("expected other guild queue to remain untouched (1 item), got %d", otherCount)
	}
}

func TestBot_EmptyChannelAutoLeave_ClearsPersistedQueue(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "empty_leave_clears_queue.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	guildID := snowflake.ID(9001)
	otherGuildID := snowflake.ID(9099)
	chanID := snowflake.ID(9002)
	userID := snowflake.ID(9003)

	if _, err := st.Enqueue(ctx, state.QueueItem{
		GuildID: guildID.String(),
		Source:  "youtube",
		URL:     "https://www.youtube.com/watch?v=emptyLeave01",
		Title:   "Stale Track",
	}); err != nil {
		t.Fatalf("Enqueue guild track: %v", err)
	}
	if _, err := st.Enqueue(ctx, state.QueueItem{
		GuildID: otherGuildID.String(),
		Source:  "youtube",
		URL:     "https://www.youtube.com/watch?v=otherGuild02",
		Title:   "Other Guild Track",
	}); err != nil {
		t.Fatalf("Enqueue other guild track: %v", err)
	}

	b := newIdleTestBot(t, st, 0, 10*time.Millisecond, true)
	b.emptyLeaveDelay = 30 * time.Millisecond
	b.listenerCounter = func(_, _, _ snowflake.ID) int { return 0 }

	fake := &fakeSession{status: &spotify.Status{Connected: true, Stopped: false}}
	qc := newQueueCoordinator(guildID.String(), 80, st, fake, nil, nil, slog.New(slog.DiscardHandler))

	b.saveNewSession(guildID, chanID, userID, 80, false)
	b.registerSession(guildSession{
		guildID:     guildID,
		channelID:   chanID,
		ownerUserID: userID,
		spSession:   fake,
		queue:       qc,
	})

	b.scheduleEmptyLeave(guildID, chanID)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		closed := fake.closed
		fake.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed {
		t.Fatal("expected session to be torn down after empty-channel grace period")
	}
	if _, active := b.sessions.GetByGuild(guildID); active {
		t.Fatal("expected session to be removed from registry after empty-channel grace period")
	}

	saved, err := st.GetSession(ctx, guildID.String())
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if saved != nil {
		t.Fatalf("expected saved session to be deleted after empty-channel leave, got %+v", saved)
	}

	count, err := st.QueueCount(ctx, guildID.String())
	if err != nil {
		t.Fatalf("QueueCount(%s): %v", guildID, err)
	}
	if count != 0 {
		t.Fatalf("expected queue for empty-channel auto-leave guild to be cleared, got %d item(s)", count)
	}

	otherCount, err := st.QueueCount(ctx, otherGuildID.String())
	if err != nil {
		t.Fatalf("QueueCount(%s): %v", otherGuildID, err)
	}
	if otherCount != 1 {
		t.Fatalf("expected other guild queue to remain untouched (1 item), got %d", otherCount)
	}
}
