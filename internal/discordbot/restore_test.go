package discordbot

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

type fakeSession struct {
	mu          sync.Mutex
	status      *spotify.Status
	onState     func(*spotify.Status)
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
func (f *fakeSession) AuthPrompt() *spotify.AuthPrompt         { return nil }
func (f *fakeSession) Pause(context.Context) error               { return nil }
func (f *fakeSession) Resume(context.Context) error              { return nil }
func (f *fakeSession) Next(context.Context) error                { return nil }
func (f *fakeSession) Previous(context.Context) error            { return nil }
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
func (f *fakeSession) SetVolume(_ context.Context, percent int) error {
	f.mu.Lock()
	f.volumeCalls = append(f.volumeCalls, percent)
	f.mu.Unlock()
	return nil
}
func (f *fakeSession) DeviceName() string                  { return "TestBot" }
func (f *fakeSession) NewFrameProvider() voice.OpusFrameProvider { return nil }
func (f *fakeSession) Close(context.Context) error         { return nil }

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
	b.saveNewSession(guildID, chanID, userID, 80)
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
