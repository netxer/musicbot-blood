package discordbot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
	"musicbot/internal/media"
	"musicbot/internal/spotify"
	"musicbot/internal/state"
)

func TestScheduleDeleteInteractionResponse_DeletesAfterDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	deletedCh := make(chan string, 1)
	b := &Bot{
		restoreCtx:     ctx,
		queDeleteDelay: 25 * time.Millisecond,
		interactionDeleter: func(token string) error {
			deletedCh <- token
			return nil
		},
	}

	b.scheduleDeleteInteractionResponse("tok-que-1", b.queResponseDeleteDelay())

	select {
	case got := <-deletedCh:
		if got != "tok-que-1" {
			t.Fatalf("deleted token = %q, want tok-que-1", got)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for auto-deletion of /que response")
	}
}

func TestScheduleDeleteInteractionResponse_CancelledOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	deletedCh := make(chan string, 1)
	b := &Bot{
		restoreCtx: ctx,
		interactionDeleter: func(token string) error {
			deletedCh <- token
			return nil
		},
	}

	b.scheduleDeleteInteractionResponse("tok-que-2", 200*time.Millisecond)
	cancel()

	select {
	case got := <-deletedCh:
		t.Fatalf("expected deletion to be cancelled on shutdown, got token %q", got)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestNormalizeHistoryURLAndBuildHistoryEmbed(t *testing.T) {
	if got := normalizeHistoryURL("spotify", "spotify:track:3n3Ppam7vgaVa1iaRUc9Lp"); got != "https://open.spotify.com/track/3n3Ppam7vgaVa1iaRUc9Lp" {
		t.Fatalf("normalizeHistoryURL(spotify track) = %q", got)
	}
	if got := normalizeHistoryURL("youtube", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"); got != "https://www.youtube.com/watch?v=dQw4w9WgXcQ" {
		t.Fatalf("normalizeHistoryURL(youtube) = %q", got)
	}

	ts := time.Unix(1760000123, 0).UTC()
	embed := buildHistoryEmbed([]state.PlayHistoryItem{
		{
			Source:      "spotify",
			URL:         "spotify:track:abc123",
			Title:       "Song [Live]",
			Artist:      "Gowan",
			DurationMs:  282000,
			RequestedBy: "42",
			PlayedAt:    ts,
		},
		{
			Source:     "youtube",
			URL:        "https://www.youtube.com/watch?v=vid1",
			Title:      "Chill Mix",
			Artist:     "LoFi",
			DurationMs: 180000,
			PlayedAt:   ts.Add(-time.Minute),
		},
	}, "gowan")

	if !strings.Contains(embed.Title, "gowan") {
		t.Fatalf("embed.Title = %q, expected query", embed.Title)
	}
	if !strings.Contains(embed.Description, `[Song \[Live\]](https://open.spotify.com/track/abc123)`) {
		t.Fatalf("expected escaped markdown link in description, got:\n%s", embed.Description)
	}
	if !strings.Contains(embed.Description, "queued by <@42>") || !strings.Contains(embed.Description, "<t:1760000123:R>") {
		t.Fatalf("expected requester mention and relative timestamp in description, got:\n%s", embed.Description)
	}
	if !strings.Contains(embed.Description, "[Chill Mix](https://www.youtube.com/watch?v=vid1)") {
		t.Fatalf("expected YouTube link in description, got:\n%s", embed.Description)
	}
	if embed.Footer == nil || !strings.Contains(embed.Footer.Text, "Showing 2 song(s)") {
		t.Fatalf("unexpected footer: %+v", embed.Footer)
	}
}

func TestPlayHistory_RecordedFromQueueAndSpotifyStateChanges(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bot_history.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	spSess := &queueFakeSpotify{
		fakeSession: fakeSession{
			status: &spotify.Status{Connected: true, Stopped: true, Volume: 80},
		},
		sinkName: "sink-hist",
	}
	resolver := &fakeMediaResolver{
		results: map[string]*media.ResolvedTrack{
			"https://soundcloud.com/artist/hist1": {
				Source:     media.SourceSoundCloud,
				URL:        "https://soundcloud.com/artist/hist1",
				Title:      "Queued SC Song",
				Artist:     "SC Artist",
				DurationMs: 210000,
			},
		},
	}
	player := &fakeExtPlayer{}

	b := &Bot{
		cfg:             &config.Config{SpotifyInitialVolume: 80},
		store:           st,
		resolver:        resolver,
		extPlayer:       player,
		sessions:        newSessionRegistry(),
		statusMenus:     make(map[snowflake.ID]statusMenuRef),
		lastMenuSpotKey: make(map[snowflake.ID]string),
	}

	guildID := snowflake.ID(7001)
	qc := b.newGuildQueueCoordinator(guildID, 80, spSess, nil)
	defer qc.Close()
	b.attachSessionHooks(guildID, spSess, nil, qc)

	ctx := context.Background()

	// 1) Enqueue a SoundCloud track -> starts immediately and records in play_history.
	if _, err := qc.Enqueue(ctx, "https://soundcloud.com/artist/hist1", "user-123", false); err != nil {
		t.Fatalf("Enqueue SC: %v", err)
	}

	// 2) Finish SC track so Spotify context mode resumes, then emit a Spotify OnStateChange.
	if _, err := qc.Skip(ctx); err != nil {
		t.Fatalf("Skip SC: %v", err)
	}
	spSess.onState(&spotify.Status{
		Connected: true,
		Stopped:   false,
		Paused:    false,
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:spotHist1",
			Name:       "Spotify Direct Track",
			Artists:    []string{"Artist One", "Artist Two"},
			DurationMs: 245000,
		},
	})
	// Duplicate state tick for same Spotify track should not insert a duplicate row.
	spSess.onState(&spotify.Status{
		Connected: true,
		Stopped:   false,
		Paused:    false,
		Track: &spotify.TrackInfo{
			URI:        "spotify:track:spotHist1",
			Name:       "Spotify Direct Track",
			Artists:    []string{"Artist One", "Artist Two"},
			DurationMs: 245000,
		},
	})

	rows, err := st.ListPlayHistory(ctx, guildID.String(), "", 10)
	if err != nil {
		t.Fatalf("ListPlayHistory: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2; rows=%+v", len(rows), rows)
	}
	if rows[0].Title != "Spotify Direct Track" || rows[0].URL != "https://open.spotify.com/track/spotHist1" || rows[0].Artist != "Artist One, Artist Two" {
		t.Fatalf("unexpected newest history row: %+v", rows[0])
	}
	if rows[1].Title != "Queued SC Song" || rows[1].RequestedBy != "user-123" || rows[1].Source != "soundcloud" {
		t.Fatalf("unexpected older history row: %+v", rows[1])
	}
}
