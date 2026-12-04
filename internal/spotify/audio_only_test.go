package spotify

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"

	"musicbot/internal/audio"
	"musicbot/internal/config"
)

func TestAudioOnlySession_BehaviorAndCleanup(t *testing.T) {
	ctx := context.Background()

	var unloadCalls atomic.Int32
	var unloadedID atomic.Int32
	sess := newAudioOnlySession(
		nil,
		"mb_ao_guild1_abcd",
		42,
		75,
		slog.New(slog.DiscardHandler),
		func(_ context.Context, id int) error {
			unloadCalls.Add(1)
			unloadedID.Store(int32(id))
			return nil
		},
	)

	// Verify optional interface expectations used by discordbot.
	var _ Session = sess
	var _ interface {
		PulseSinkName() string
		IsAudioOnly() bool
		SetAudioBitrate(int) error
		AudioBitrate() int
		AudioStats() audio.Stats
		ResetAudioIntervalStats()
		ResetAudioBuffer()
		ResetAudioBufferForStop()
		PauseSpotifyOnly(context.Context) error
		SetSpotifyAudioMuted(context.Context, bool) error
		ResolveSpotifyItem(context.Context, string) (*QueueResult, error)
		SearchSpotifyTrack(context.Context, string, string, int64) (*QueueResult, error)
		PlayTrackURI(context.Context, string) error
		Seek(context.Context, int64) error
	} = sess

	if !sess.IsAudioOnly() {
		t.Fatal("expected IsAudioOnly() == true")
	}
	if sess.PulseSinkName() != "mb_ao_guild1_abcd" {
		t.Fatalf("PulseSinkName() = %q, want mb_ao_guild1_abcd", sess.PulseSinkName())
	}
	if sess.DeviceName() != "SoundCloud Mode" {
		t.Fatalf("DeviceName() = %q, want SoundCloud Mode", sess.DeviceName())
	}
	if sess.AuthPrompt() != nil {
		t.Fatalf("AuthPrompt() = %v, want nil", sess.AuthPrompt())
	}

	st, err := sess.Status(ctx)
	if err != nil {
		t.Fatalf("Status error: %v", err)
	}
	if st.Connected || !st.Stopped || st.DeviceName != "SoundCloud Mode" || st.Volume != 75 || st.VolumeSteps != 100 || st.Track != nil {
		t.Fatalf("unexpected initial Status: %+v", st)
	}

	// SetVolume clamps and updates Status.
	if err := sess.SetVolume(ctx, 130); err != nil {
		t.Fatalf("SetVolume(130) error: %v", err)
	}
	if st, _ = sess.Status(ctx); st.Volume != 100 {
		t.Fatalf("expected clamped volume 100, got %d", st.Volume)
	}
	if err := sess.SetVolume(ctx, -10); err != nil {
		t.Fatalf("SetVolume(-10) error: %v", err)
	}
	if st, _ = sess.Status(ctx); st.Volume != 0 {
		t.Fatalf("expected clamped volume 0, got %d", st.Volume)
	}
	if err := sess.SetVolume(ctx, 60); err != nil {
		t.Fatalf("SetVolume(60) error: %v", err)
	}
	if st, _ = sess.Status(ctx); st.Volume != 60 {
		t.Fatalf("expected volume 60, got %d", st.Volume)
	}

	// No-op Spotify pause/mute helpers succeed cleanly.
	if err := sess.PauseSpotifyOnly(ctx); err != nil {
		t.Fatalf("PauseSpotifyOnly error: %v", err)
	}
	if err := sess.SetSpotifyAudioMuted(ctx, true); err != nil {
		t.Fatalf("SetSpotifyAudioMuted(true) error: %v", err)
	}
	if err := sess.SetSpotifyAudioMuted(ctx, false); err != nil {
		t.Fatalf("SetSpotifyAudioMuted(false) error: %v", err)
	}

	// Spotify-only actions return ErrNotLinked.
	if _, err := sess.ResolveSpotifyItem(ctx, "spotify:track:123"); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("ResolveSpotifyItem err = %v, want ErrNotLinked", err)
	}
	if _, err := sess.SearchSpotifyTrack(ctx, "Song Title", "Artist", 180000); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("SearchSpotifyTrack err = %v, want ErrNotLinked", err)
	}
	if err := sess.PlayTrackURI(ctx, "spotify:track:123"); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("PlayTrackURI err = %v, want ErrNotLinked", err)
	}
	if _, err := sess.Queue(ctx, "spotify:track:123"); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Queue err = %v, want ErrNotLinked", err)
	}
	if err := sess.ResumePlayback(ctx, "spotify:playlist:1", "spotify:track:1", 5000); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("ResumePlayback err = %v, want ErrNotLinked", err)
	}
	if err := sess.Next(ctx); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Next err = %v, want ErrNotLinked", err)
	}
	if err := sess.Previous(ctx); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Previous err = %v, want ErrNotLinked", err)
	}
	if err := sess.Pause(ctx); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Pause err = %v, want ErrNotLinked", err)
	}
	if err := sess.Resume(ctx); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Resume err = %v, want ErrNotLinked", err)
	}
	if err := sess.Seek(ctx, 1000); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Seek err = %v, want ErrNotLinked", err)
	}

	// Nil-pipeline safety checks.
	if got := sess.AudioBitrate(); got != audio.DefaultOpusBitrate {
		t.Fatalf("AudioBitrate() = %d, want %d", got, audio.DefaultOpusBitrate)
	}
	if err := sess.SetAudioBitrate(128000); err == nil {
		t.Fatal("expected SetAudioBitrate error when pipeline is nil")
	}
	if stats := sess.AudioStats(); stats != (audio.Stats{}) {
		t.Fatalf("AudioStats() = %+v, want zero value", stats)
	}
	sess.ResetAudioIntervalStats()
	sess.ResetAudioBuffer()
	sess.ResetAudioBufferForStop()
	sess.OnStateChange(func(*Status) {})
	if fp := sess.NewFrameProvider(); fp != nil {
		t.Fatalf("NewFrameProvider() = %v, want nil when pipeline is nil", fp)
	}

	// Close unloads sink module exactly once and prevents subsequent SetVolume.
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("second Close error: %v", err)
	}
	if unloadCalls.Load() != 1 || unloadedID.Load() != 42 {
		t.Fatalf("unload calls=%d id=%d, want calls=1 id=42", unloadCalls.Load(), unloadedID.Load())
	}
	if err := sess.SetVolume(ctx, 50); err == nil {
		t.Fatal("expected SetVolume error after Close")
	}
}

func TestAudioOnlyManager_WindowsStub(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only stub verification")
	}
	mgr, err := NewManager(&config.Config{DataDir: t.TempDir()}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewManager error: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	aom, ok := mgr.(AudioOnlyManager)
	if !ok {
		t.Fatalf("Manager %T does not implement AudioOnlyManager", mgr)
	}
	sess, err := aom.StartAudioOnlySession(context.Background(), "guild-1")
	if err == nil || sess != nil {
		t.Fatalf("StartAudioOnlySession on Windows = (%v, %v), want (nil, error)", sess, err)
	}
}
