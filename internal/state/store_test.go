package state

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestStore_CRUDAndReopenPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "musicbot.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}

	ctx := context.Background()

	// Missing guild returns (nil, nil).
	missing, err := st.GetSession(ctx, "999")
	if err != nil {
		t.Fatalf("GetSession missing error: %v", err)
	}
	if missing != nil {
		t.Fatalf("expected nil for missing guild, got %+v", missing)
	}

	now := time.Unix(1760000000, 0).UTC()
	first := SavedSession{
		GuildID:     "100",
		ChannelID:   "200",
		OwnerUserID: "300",
		Volume:      85,
		ContextURI:  "spotify:playlist:abc",
		TrackURI:    "spotify:track:xyz",
		PositionMs:  42123,
		WasPlaying:  true,
		UpdatedAt:   now,
	}
	if err := st.UpsertSession(ctx, first); err != nil {
		t.Fatalf("UpsertSession first error: %v", err)
	}

	second := SavedSession{
		GuildID:     "101",
		ChannelID:   "201",
		OwnerUserID: "301",
		Volume:      50,
		WasPlaying:  false,
		UpdatedAt:   now.Add(10 * time.Second),
	}
	if err := st.UpsertSession(ctx, second); err != nil {
		t.Fatalf("UpsertSession second error: %v", err)
	}

	got, err := st.GetSession(ctx, "100")
	if err != nil || got == nil {
		t.Fatalf("GetSession(100) got=%v err=%v", got, err)
	}
	if got.ChannelID != "200" || got.OwnerUserID != "300" || got.Volume != 85 ||
		got.ContextURI != "spotify:playlist:abc" || got.TrackURI != "spotify:track:xyz" ||
		got.PositionMs != 42123 || !got.WasPlaying || !got.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected GetSession result: %+v", got)
	}

	list, err := st.ListSessions(ctx)
	if err != nil {
		t.Fatalf("ListSessions error: %v", err)
	}
	if len(list) != 2 || list[0].GuildID != "101" || list[1].GuildID != "100" {
		t.Fatalf("unexpected ListSessions ordering/count: %+v", list)
	}

	if err := st.UpdateChannel(ctx, "100", "299"); err != nil {
		t.Fatalf("UpdateChannel error: %v", err)
	}
	if err := st.UpdatePlayback(ctx, "100", 90, "spotify:album:new", "spotify:track:new", 9000, false); err != nil {
		t.Fatalf("UpdatePlayback error: %v", err)
	}

	// Upsert overwrites on conflict.
	if err := st.UpsertSession(ctx, SavedSession{
		GuildID:     "101",
		ChannelID:   "202",
		OwnerUserID: "302",
		Volume:      70,
		TrackURI:    "spotify:track:t2",
		PositionMs:  1500,
		WasPlaying:  true,
	}); err != nil {
		t.Fatalf("UpsertSession conflict update error: %v", err)
	}

	// Close and reopen from disk to verify durability.
	if err := st.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open error: %v", err)
	}
	defer func() { _ = st2.Close() }()

	got100, err := st2.GetSession(ctx, "100")
	if err != nil || got100 == nil {
		t.Fatalf("reopened GetSession(100) got=%v err=%v", got100, err)
	}
	if got100.ChannelID != "299" || got100.Volume != 90 || got100.ContextURI != "spotify:album:new" ||
		got100.TrackURI != "spotify:track:new" || got100.PositionMs != 9000 || got100.WasPlaying {
		t.Fatalf("unexpected reopened session 100: %+v", got100)
	}

	got101, err := st2.GetSession(ctx, "101")
	if err != nil || got101 == nil || got101.ChannelID != "202" || !got101.WasPlaying {
		t.Fatalf("unexpected reopened session 101: %+v err=%v", got101, err)
	}

	if err := st2.DeleteSession(ctx, "100"); err != nil {
		t.Fatalf("DeleteSession error: %v", err)
	}
	deleted, err := st2.GetSession(ctx, "100")
	if err != nil || deleted != nil {
		t.Fatalf("expected nil after DeleteSession, got=%+v err=%v", deleted, err)
	}
}

func TestStore_ConcurrentAccess(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if err := st.UpsertSession(ctx, SavedSession{
		GuildID:     "1",
		ChannelID:   "2",
		OwnerUserID: "3",
		Volume:      80,
	}); err != nil {
		t.Fatalf("seed UpsertSession error: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 20 {
				if err := st.UpdatePlayback(ctx, "1", 50+worker, "ctx", "trk", int64(i*1000), i%2 == 0); err != nil {
					t.Errorf("concurrent UpdatePlayback error: %v", err)
					return
				}
				if _, err := st.GetSession(ctx, "1"); err != nil {
					t.Errorf("concurrent GetSession error: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStore_SongBenchmarksInsertAndList(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "benchmarks.db"))
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	base := time.Unix(1760000100, 0).UTC()

	samples := []SongBenchmark{
		{
			GuildID:            "g1",
			TrackURI:           "spotify:track:t1",
			TrackName:          "Track One",
			Artists:            "Artist A",
			ExpectedDurationMs: 180000,
			PlayedSpotifyMs:    180000,
			ActualWallMs:       180120,
			DriftMs:            120,
			SpeedRatio:         0.9993,
			FramesEncoded:      9006,
			FramesSent:         9005,
			FramesDropped:      0,
			Underruns:          0,
			UnderrunSkips:      0,
			MaxReadGapMs:       24,
			MinSendGapMs:       18,
			MaxSendGapMs:       22,
			MinQueueDepth:      12,
			MaxQueueDepth:      16,
			AvgCPUPct:          7.2,
			PeakCPUPct:         11.4,
			CPUThrottledMs:     0,
			PauseCount:         1,
			SeekCount:          0,
			EndReason:          "completed",
			Anomaly:            "",
			StartedAt:          base,
			EndedAt:            base.Add(3 * time.Minute),
		},
		{
			GuildID:            "g2",
			TrackURI:           "spotify:track:other",
			TrackName:          "Other Guild Track",
			Artists:            "Artist Z",
			ExpectedDurationMs: 120000,
			PlayedSpotifyMs:    60000,
			ActualWallMs:       60000,
			SpeedRatio:         1.0,
			EndReason:          "skipped",
			StartedAt:          base,
			EndedAt:            base.Add(4 * time.Minute),
		},
		{
			GuildID:            "g1",
			TrackURI:           "spotify:track:t2",
			TrackName:          "Track Two",
			Artists:            "Artist B",
			ExpectedDurationMs: 210000,
			PlayedSpotifyMs:    150000,
			ActualWallMs:       154000,
			DriftMs:            4000,
			SpeedRatio:         0.9740,
			FramesEncoded:      7700,
			FramesSent:         7698,
			FramesDropped:      2,
			Underruns:          3,
			UnderrunSkips:      3,
			MaxReadGapMs:       310,
			MinSendGapMs:       17,
			MaxSendGapMs:       95,
			MinQueueDepth:      0,
			MaxQueueDepth:      22,
			AvgCPUPct:          14.5,
			PeakCPUPct:         82.3,
			CPUThrottledMs:     12,
			PauseCount:         0,
			SeekCount:          1,
			EndReason:          "completed",
			Anomaly:            "speed_drift,underruns,dropped,read_gap,send_stall,cpu_spike,cpu_throttled",
			StartedAt:          base.Add(3 * time.Minute),
			EndedAt:            base.Add(6 * time.Minute),
		},
	}

	for _, s := range samples {
		if err := st.InsertSongBenchmark(ctx, s); err != nil {
			t.Fatalf("InsertSongBenchmark(%s) error: %v", s.TrackURI, err)
		}
	}

	// Returns only g1 rows ordered newest-first.
	gotG1, err := st.ListSongBenchmarks(ctx, "g1", 10)
	if err != nil {
		t.Fatalf("ListSongBenchmarks g1 error: %v", err)
	}
	if len(gotG1) != 2 {
		t.Fatalf("len(gotG1) = %d, want 2", len(gotG1))
	}
	if gotG1[0].TrackURI != "spotify:track:t2" || gotG1[1].TrackURI != "spotify:track:t1" {
		t.Fatalf("unexpected ordering: %+v", gotG1)
	}
	if gotG1[0].DriftMs != 4000 || gotG1[0].PeakCPUPct != 82.3 || gotG1[0].CPUThrottledMs != 12 ||
		gotG1[0].SeekCount != 1 || gotG1[0].EndReason != "completed" ||
		gotG1[0].Anomaly != samples[2].Anomaly || !gotG1[0].EndedAt.Equal(samples[2].EndedAt) {
		t.Fatalf("round-trip mismatch on Track Two: %+v", gotG1[0])
	}

	// Limit clamping to 1 returns only the newest benchmark for g1.
	limited, err := st.ListSongBenchmarks(ctx, "g1", 1)
	if err != nil || len(limited) != 1 || limited[0].TrackURI != "spotify:track:t2" {
		t.Fatalf("limit=1 got=%+v err=%v", limited, err)
	}
}

func TestStore_UpdatePosition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pos.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}

	ctx := context.Background()
	initialTime := time.Unix(1760000000, 0).UTC()
	if err := st.UpsertSession(ctx, SavedSession{
		GuildID:     "g-pos",
		ChannelID:   "ch-1",
		OwnerUserID: "usr-1",
		Volume:      75,
		ContextURI:  "spotify:playlist:pl1",
		TrackURI:    "spotify:track:tr1",
		PositionMs:  1000,
		WasPlaying:  true,
		UpdatedAt:   initialTime,
	}); err != nil {
		t.Fatalf("UpsertSession error: %v", err)
	}

	if err := st.UpdatePosition(ctx, "g-pos", 95432); err != nil {
		t.Fatalf("UpdatePosition error: %v", err)
	}
	// Negative position clamps to 0; test normal value survives reopen and keeps metadata intact.
	_ = st.Close()

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open error: %v", err)
	}
	defer func() { _ = st2.Close() }()

	got, err := st2.GetSession(ctx, "g-pos")
	if err != nil || got == nil {
		t.Fatalf("GetSession error=%v got=%v", err, got)
	}
	if got.PositionMs != 95432 || got.ChannelID != "ch-1" || got.OwnerUserID != "usr-1" ||
		got.Volume != 75 || got.ContextURI != "spotify:playlist:pl1" || got.TrackURI != "spotify:track:tr1" ||
		!got.WasPlaying || !got.UpdatedAt.After(initialTime) {
		t.Fatalf("UpdatePosition mutated or failed to persist fields: %+v", got)
	}

	if err := st2.UpdatePosition(ctx, "g-pos", -250); err != nil {
		t.Fatalf("UpdatePosition negative clamp error: %v", err)
	}
	got, _ = st2.GetSession(ctx, "g-pos")
	if got.PositionMs != 0 {
		t.Fatalf("expected negative position to clamp to 0, got %d", got.PositionMs)
	}
}

func TestStore_PlayQueueFIFOAndManagement(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "queue.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}

	ctx := context.Background()

	// Empty queue returns (nil, nil) and count 0.
	empty, err := st.PopNextQueueItem(ctx, "g1")
	if err != nil || empty != nil {
		t.Fatalf("PopNextQueueItem empty = (%v, %v), want (nil, nil)", empty, err)
	}
	cnt, err := st.QueueCount(ctx, "g1")
	if err != nil || cnt != 0 {
		t.Fatalf("QueueCount empty = (%d, %v), want (0, nil)", cnt, err)
	}

	items := []QueueItem{
		{GuildID: "g1", Source: "youtube", URL: "https://www.youtube.com/watch?v=1", Title: "YT 1", Artist: "Ch1", DurationMs: 120000, RequestedBy: "u1"},
		{GuildID: "g1", Source: "spotify", URL: "spotify:track:abc", Title: "SP 2", Artist: "Art2", DurationMs: 180000, RequestedBy: "u2"},
		{GuildID: "g1", Source: "soundcloud", URL: "https://soundcloud.com/a/b", Title: "SC 3", Artist: "Art3", DurationMs: 200000, RequestedBy: "u3"},
		{GuildID: "g2", Source: "youtube", URL: "https://www.youtube.com/watch?v=9", Title: "Other Guild", Artist: "Ch9", DurationMs: 90000, RequestedBy: "u9"},
	}
	for _, it := range items {
		saved, err := st.Enqueue(ctx, it)
		if err != nil || saved.ID <= 0 {
			t.Fatalf("Enqueue(%s) = (%+v, %v)", it.Title, saved, err)
		}
	}

	// Reopen DB to confirm persistence.
	_ = st.Close()
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open error: %v", err)
	}
	defer func() { _ = st2.Close() }()

	list, err := st2.ListQueue(ctx, "g1")
	if err != nil || len(list) != 3 {
		t.Fatalf("ListQueue(g1) len=%d err=%v", len(list), err)
	}
	if list[0].Title != "YT 1" || list[1].Title != "SP 2" || list[2].Title != "SC 3" {
		t.Fatalf("unexpected FIFO order: %+v", list)
	}

	// Remove position 2 ("SP 2").
	removed, err := st2.RemoveQueueItemAt(ctx, "g1", 2)
	if err != nil || removed == nil || removed.Title != "SP 2" {
		t.Fatalf("RemoveQueueItemAt(2) = (%+v, %v)", removed, err)
	}
	// Out-of-range position returns (nil, nil).
	oob, err := st2.RemoveQueueItemAt(ctx, "g1", 99)
	if err != nil || oob != nil {
		t.Fatalf("RemoveQueueItemAt(99) = (%+v, %v)", oob, err)
	}

	// Pop next returns "YT 1".
	popped, err := st2.PopNextQueueItem(ctx, "g1")
	if err != nil || popped == nil || popped.Title != "YT 1" {
		t.Fatalf("PopNextQueueItem = (%+v, %v)", popped, err)
	}

	// Clear remaining ("SC 3") without touching g2.
	cleared, err := st2.ClearQueue(ctx, "g1")
	if err != nil || cleared != 1 {
		t.Fatalf("ClearQueue(g1) = (%d, %v), want (1, nil)", cleared, err)
	}
	g2Count, err := st2.QueueCount(ctx, "g2")
	if err != nil || g2Count != 1 {
		t.Fatalf("QueueCount(g2) = (%d, %v), want (1, nil)", g2Count, err)
	}
}

func TestStore_LegacySchemaMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Create an old-schema database missing audio_only, ext_*, and play_queue.sort_order.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open error: %v", err)
	}
	const oldSchema = `
CREATE TABLE active_sessions (
	guild_id      TEXT PRIMARY KEY,
	channel_id    TEXT NOT NULL,
	owner_user_id TEXT NOT NULL,
	volume        INTEGER NOT NULL DEFAULT 80,
	context_uri   TEXT NOT NULL DEFAULT '',
	track_uri     TEXT NOT NULL DEFAULT '',
	position_ms   INTEGER NOT NULL DEFAULT 0,
	was_playing   INTEGER NOT NULL DEFAULT 0,
	updated_at    INTEGER NOT NULL
);
CREATE TABLE play_queue (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	guild_id      TEXT NOT NULL,
	source        TEXT NOT NULL,
	url           TEXT NOT NULL,
	title         TEXT NOT NULL DEFAULT '',
	artist        TEXT NOT NULL DEFAULT '',
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	thumbnail_url TEXT NOT NULL DEFAULT '',
	requested_by  TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL
);
INSERT INTO active_sessions (guild_id, channel_id, owner_user_id, volume, context_uri, track_uri, position_ms, was_playing, updated_at)
VALUES ('g-old', 'ch-old', 'u-old', 75, 'spotify:playlist:old', 'spotify:track:old', 12345, 1, 1760000000);
INSERT INTO play_queue (guild_id, source, url, title, artist, duration_ms, thumbnail_url, requested_by, created_at)
VALUES
	('g-old', 'youtube', 'https://youtu.be/1', 'First', 'A1', 100000, '', 'u1', 1760000001000),
	('g-old', 'soundcloud', 'https://soundcloud.com/a/2', 'Second', 'A2', 200000, '', 'u2', 1760000002000);`
	if _, err := rawDB.Exec(oldSchema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy schema error: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB error: %v", err)
	}

	// Open with Store.Open() to run idempotent migrations.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated DB error: %v", err)
	}
	ctx := context.Background()

	gotSess, err := st.GetSession(ctx, "g-old")
	if err != nil || gotSess == nil {
		t.Fatalf("GetSession(g-old) = (%+v, %v)", gotSess, err)
	}
	if gotSess.ChannelID != "ch-old" || gotSess.Volume != 75 || gotSess.PositionMs != 12345 || !gotSess.WasPlaying ||
		gotSess.AudioOnly || gotSess.ExtSource != "" || gotSess.ExtURL != "" || gotSess.ExtPositionMs != 0 ||
		gotSess.ExtWasPlaying || gotSess.ExtPaused {
		t.Fatalf("unexpected migrated session: %+v", gotSess)
	}

	items, err := st.ListQueue(ctx, "g-old")
	if err != nil || len(items) != 2 || items[0].Title != "First" || items[1].Title != "Second" {
		t.Fatalf("migrated ListQueue = (%+v, %v)", items, err)
	}

	// Verify backfilled sort_order allows EnqueueFront to place before legacy rows.
	if _, err := st.EnqueueFront(ctx, QueueItem{
		GuildID: "g-old", Source: "youtube", URL: "https://youtu.be/0", Title: "Urgent",
	}); err != nil {
		t.Fatalf("EnqueueFront on migrated DB error: %v", err)
	}

	// Reopen a second time to verify migrations are idempotent and ordering is preserved.
	if err := st.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen migrated DB error: %v", err)
	}
	defer func() { _ = st2.Close() }()

	items2, err := st2.ListQueue(ctx, "g-old")
	if err != nil || len(items2) != 3 {
		t.Fatalf("reopened ListQueue len=%d err=%v", len(items2), err)
	}
	if items2[0].Title != "Urgent" || items2[1].Title != "First" || items2[2].Title != "Second" {
		t.Fatalf("unexpected reopened migrated queue order: %+v", items2)
	}
}

func TestStore_AudioOnlyAndExternalPlaybackPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ext.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}

	ctx := context.Background()
	base := time.Unix(1760000000, 0).UTC()

	// Upsert audio-only session with external playback fields and verify full round-trip.
	seed := SavedSession{
		GuildID:         "g-ao",
		ChannelID:       "ch-ao",
		OwnerUserID:     "u-ao",
		Volume:          80,
		ContextURI:      "spotify:playlist:keep",
		TrackURI:        "spotify:track:keep",
		PositionMs:      33000,
		WasPlaying:      true,
		AudioOnly:       true,
		ExtSource:       "youtube",
		ExtURL:          "https://www.youtube.com/watch?v=abc",
		ExtTitle:        "Initial YT",
		ExtArtist:       "Channel X",
		ExtDurationMs:   240000,
		ExtThumbnailURL: "https://img.example/thumb.jpg",
		ExtPositionMs:   15000,
		ExtWasPlaying:   true,
		ExtPaused:       false,
		UpdatedAt:       base,
	}
	if err := st.UpsertSession(ctx, seed); err != nil {
		t.Fatalf("UpsertSession error: %v", err)
	}

	got, err := st.GetSession(ctx, "g-ao")
	if err != nil || got == nil {
		t.Fatalf("GetSession error=%v got=%v", err, got)
	}
	if !got.AudioOnly || got.ExtSource != "youtube" || got.ExtURL != seed.ExtURL || got.ExtTitle != "Initial YT" ||
		got.ExtArtist != "Channel X" || got.ExtDurationMs != 240000 || got.ExtThumbnailURL != seed.ExtThumbnailURL ||
		got.ExtPositionMs != 15000 || !got.ExtWasPlaying || got.ExtPaused {
		t.Fatalf("UpsertSession/GetSession round-trip mismatch: %+v", got)
	}

	listed, err := st.ListSessions(ctx)
	if err != nil || len(listed) != 1 || !listed[0].AudioOnly || listed[0].ExtTitle != "Initial YT" {
		t.Fatalf("ListSessions round-trip mismatch: %+v err=%v", listed, err)
	}

	// UpdateExternalPlayback replaces ext_* without clobbering Spotify fields or AudioOnly.
	nextItem := &QueueItem{
		Source:       "soundcloud",
		URL:          "https://soundcloud.com/artist/track",
		Title:        "SC Song",
		Artist:       "SC Artist",
		DurationMs:   195000,
		ThumbnailURL: "https://sc.example/cover.png",
	}
	if err := st.UpdateExternalPlayback(ctx, "g-ao", nextItem, 44500, true, true); err != nil {
		t.Fatalf("UpdateExternalPlayback error: %v", err)
	}

	// UpdateExternalPosition updates only ext_position_ms.
	if err := st.UpdateExternalPosition(ctx, "g-ao", 67890); err != nil {
		t.Fatalf("UpdateExternalPosition error: %v", err)
	}

	// Close & reopen to verify durability.
	if err := st.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open error: %v", err)
	}
	defer func() { _ = st2.Close() }()

	got2, err := st2.GetSession(ctx, "g-ao")
	if err != nil || got2 == nil {
		t.Fatalf("reopened GetSession error=%v got=%v", err, got2)
	}
	if !got2.AudioOnly || got2.ContextURI != "spotify:playlist:keep" || got2.TrackURI != "spotify:track:keep" ||
		got2.PositionMs != 33000 || !got2.WasPlaying ||
		got2.ExtSource != "soundcloud" || got2.ExtURL != nextItem.URL || got2.ExtTitle != "SC Song" ||
		got2.ExtArtist != "SC Artist" || got2.ExtDurationMs != 195000 || got2.ExtThumbnailURL != nextItem.ThumbnailURL ||
		got2.ExtPositionMs != 67890 || !got2.ExtWasPlaying || !got2.ExtPaused {
		t.Fatalf("unexpected external playback state after reopen: %+v", got2)
	}

	// Negative external position clamps to 0.
	if err := st2.UpdateExternalPosition(ctx, "g-ao", -100); err != nil {
		t.Fatalf("UpdateExternalPosition negative error: %v", err)
	}
	gotNeg, _ := st2.GetSession(ctx, "g-ao")
	if gotNeg.ExtPositionMs != 0 {
		t.Fatalf("expected negative ext_position_ms to clamp to 0, got %d", gotNeg.ExtPositionMs)
	}

	// Passing nil item clears all ext_* columns while preserving Spotify metadata and AudioOnly.
	if err := st2.UpdateExternalPlayback(ctx, "g-ao", nil, 99999, true, true); err != nil {
		t.Fatalf("UpdateExternalPlayback(nil) error: %v", err)
	}
	cleared, err := st2.GetSession(ctx, "g-ao")
	if err != nil || cleared == nil {
		t.Fatalf("GetSession after clear error=%v got=%v", err, cleared)
	}
	if cleared.ExtSource != "" || cleared.ExtURL != "" || cleared.ExtTitle != "" || cleared.ExtArtist != "" ||
		cleared.ExtDurationMs != 0 || cleared.ExtThumbnailURL != "" || cleared.ExtPositionMs != 0 ||
		cleared.ExtWasPlaying || cleared.ExtPaused {
		t.Fatalf("expected all ext_* columns cleared, got: %+v", cleared)
	}
	if !cleared.AudioOnly || cleared.TrackURI != "spotify:track:keep" || cleared.PositionMs != 33000 {
		t.Fatalf("clearing ext_* mutated non-external fields: %+v", cleared)
	}
}

func TestStore_EnqueueFrontMoveAndShuffle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reorder.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}

	ctx := context.Background()

	// Seed guild g1 and unrelated guild g2.
	for _, title := range []string{"A", "B", "C"} {
		if _, err := st.Enqueue(ctx, QueueItem{GuildID: "g1", Source: "youtube", URL: "u://" + title, Title: title}); err != nil {
			t.Fatalf("Enqueue(%s) error: %v", title, err)
		}
	}
	if _, err := st.Enqueue(ctx, QueueItem{GuildID: "g2", Source: "youtube", URL: "u://other", Title: "Other"}); err != nil {
		t.Fatalf("Enqueue(g2) error: %v", err)
	}

	// EnqueueFront inserts at position #1 repeatedly.
	if _, err := st.EnqueueFront(ctx, QueueItem{GuildID: "g1", Source: "youtube", URL: "u://P1", Title: "P1"}); err != nil {
		t.Fatalf("EnqueueFront(P1) error: %v", err)
	}
	if _, err := st.EnqueueFront(ctx, QueueItem{GuildID: "g1", Source: "youtube", URL: "u://P2", Title: "P2"}); err != nil {
		t.Fatalf("EnqueueFront(P2) error: %v", err)
	}

	titlesOf := func(items []QueueItem) []string {
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = it.Title
		}
		return out
	}

	// Close & reopen to ensure negative/front sort_order survives migration backfill untouched.
	_ = st.Close()
	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	list, err := st.ListQueue(ctx, "g1")
	if err != nil {
		t.Fatalf("ListQueue error: %v", err)
	}
	want := []string{"P2", "P1", "A", "B", "C"}
	if !slices.Equal(titlesOf(list), want) {
		t.Fatalf("after EnqueueFront got %v, want %v", titlesOf(list), want)
	}

	// MoveQueueItem: backward move (5 -> 2): C moves to pos 2 -> [P2, C, P1, A, B].
	moved, err := st.MoveQueueItem(ctx, "g1", 5, 2)
	if err != nil || moved == nil || moved.Title != "C" {
		t.Fatalf("MoveQueueItem(5, 2) = (%+v, %v)", moved, err)
	}
	list, _ = st.ListQueue(ctx, "g1")
	want = []string{"P2", "C", "P1", "A", "B"}
	if !slices.Equal(titlesOf(list), want) {
		t.Fatalf("after Move(5->2) got %v, want %v", titlesOf(list), want)
	}

	// MoveQueueItem: forward move (1 -> 4): P2 moves to pos 4 -> [C, P1, A, P2, B].
	moved, err = st.MoveQueueItem(ctx, "g1", 1, 4)
	if err != nil || moved == nil || moved.Title != "P2" {
		t.Fatalf("MoveQueueItem(1, 4) = (%+v, %v)", moved, err)
	}
	list, _ = st.ListQueue(ctx, "g1")
	want = []string{"C", "P1", "A", "P2", "B"}
	if !slices.Equal(titlesOf(list), want) {
		t.Fatalf("after Move(1->4) got %v, want %v", titlesOf(list), want)
	}

	// Same position returns the item unchanged.
	same, err := st.MoveQueueItem(ctx, "g1", 3, 3)
	if err != nil || same == nil || same.Title != "A" {
		t.Fatalf("MoveQueueItem(3, 3) = (%+v, %v)", same, err)
	}

	// Out-of-range moves return (nil, nil).
	for _, tc := range [][2]int{{0, 1}, {1, 0}, {-1, 2}, {6, 1}, {1, 6}} {
		oob, err := st.MoveQueueItem(ctx, "g1", tc[0], tc[1])
		if err != nil || oob != nil {
			t.Fatalf("MoveQueueItem(%d, %d) = (%+v, %v), want (nil, nil)", tc[0], tc[1], oob, err)
		}
	}

	// PopNextQueueItem & RemoveQueueItemAt respect sort_order.
	popped, err := st.PopNextQueueItem(ctx, "g1")
	if err != nil || popped == nil || popped.Title != "C" {
		t.Fatalf("PopNextQueueItem = (%+v, %v), want C", popped, err)
	}
	removed, err := st.RemoveQueueItemAt(ctx, "g1", 3) // [P1, A, P2, B] -> pos 3 is P2
	if err != nil || removed == nil || removed.Title != "P2" {
		t.Fatalf("RemoveQueueItemAt(3) = (%+v, %v), want P2", removed, err)
	}

	// Empty guild shuffle returns 0.
	nEmpty, err := st.ShuffleQueue(ctx, "g-empty")
	if err != nil || nEmpty != 0 {
		t.Fatalf("ShuffleQueue(empty) = (%d, %v), want (0, nil)", nEmpty, err)
	}

	// Single-item guild shuffle returns 1.
	nOne, err := st.ShuffleQueue(ctx, "g2")
	if err != nil || nOne != 1 {
		t.Fatalf("ShuffleQueue(g2) = (%d, %v), want (1, nil)", nOne, err)
	}

	// Multi-item shuffle preserves exact element set and reorders.
	const shuffleCount = 20
	var expectedTitles []string
	for i := range shuffleCount {
		title := fmt.Sprintf("Track-%02d", i+1)
		expectedTitles = append(expectedTitles, title)
		if _, err := st.Enqueue(ctx, QueueItem{GuildID: "g-shuf", Source: "youtube", URL: "u://" + title, Title: title}); err != nil {
			t.Fatalf("Enqueue(%s) error: %v", title, err)
		}
	}
	shuffledN, err := st.ShuffleQueue(ctx, "g-shuf")
	if err != nil || shuffledN != shuffleCount {
		t.Fatalf("ShuffleQueue(g-shuf) = (%d, %v), want (%d, nil)", shuffledN, err, shuffleCount)
	}

	afterShuf, err := st.ListQueue(ctx, "g-shuf")
	if err != nil || len(afterShuf) != shuffleCount {
		t.Fatalf("ListQueue after shuffle len=%d err=%v", len(afterShuf), err)
	}
	gotTitles := titlesOf(afterShuf)
	if slices.Equal(gotTitles, expectedTitles) {
		t.Fatalf("expected shuffled queue order to differ from sorted order: %v", gotTitles)
	}
	sortedGot := append([]string(nil), gotTitles...)
	slices.Sort(sortedGot)
	if !slices.Equal(sortedGot, expectedTitles) {
		t.Fatalf("shuffle lost or duplicated items: got=%v want=%v", sortedGot, expectedTitles)
	}

	// Verify g2 remained untouched.
	g2List, err := st.ListQueue(ctx, "g2")
	if err != nil || len(g2List) != 1 || g2List[0].Title != "Other" {
		t.Fatalf("g2 mutated by g1/g-shuf ops: %+v err=%v", g2List, err)
	}
}

func TestStore_LastPlaybackPersistenceAnd24hExpiry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "last_playback.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()

	// Missing record returns (nil, nil).
	got, err := st.GetLastPlayback(ctx, "g1")
	if err != nil || got != nil {
		t.Fatalf("GetLastPlayback missing = (%+v, %v), want (nil, nil)", got, err)
	}

	// Save Spotify snapshot with default 24h TTL.
	now := time.Now().UTC().Truncate(time.Second)
	rec := LastPlayback{
		GuildID:     "g1",
		OwnerUserID: "u1",
		Volume:      65,
		ContextURI:  "spotify:playlist:pl1",
		TrackURI:    "spotify:track:tr1",
		TrackTitle:  "Survive",
		TrackArtist: "Rise Against",
		PositionMs:  42000,
		LeftAt:      now,
	}
	if err := st.SaveLastPlayback(ctx, rec); err != nil {
		t.Fatalf("SaveLastPlayback error: %v", err)
	}

	got, err = st.GetLastPlayback(ctx, "g1")
	if err != nil || got == nil {
		t.Fatalf("GetLastPlayback(g1) = (%+v, %v)", got, err)
	}
	if got.TrackURI != "spotify:track:tr1" || got.TrackTitle != "Survive" || got.PositionMs != 42000 || got.Volume != 65 {
		t.Fatalf("unexpected LastPlayback: %+v", got)
	}
	if got.ExpiresAt.Sub(got.LeftAt) != LastPlaybackTTL {
		t.Fatalf("TTL = %v, want %v", got.ExpiresAt.Sub(got.LeftAt), LastPlaybackTTL)
	}

	// Save an already-expired external record for g2.
	expiredRec := LastPlayback{
		GuildID:       "g2",
		OwnerUserID:   "u2",
		Volume:        80,
		AudioOnly:     true,
		ExtSource:     "youtube",
		ExtURL:        "https://www.youtube.com/watch?v=expired1",
		ExtTitle:      "Expired Song",
		ExtPositionMs: 15000,
		LeftAt:        now.Add(-25 * time.Hour),
		ExpiresAt:     now.Add(-1 * time.Hour),
	}
	// Insert expired record directly via SaveLastPlayback (which prunes immediately) or check GetLastPlayback deletion.
	if err := st.SaveLastPlayback(ctx, expiredRec); err != nil {
		t.Fatalf("SaveLastPlayback(expired) error: %v", err)
	}
	gotExp, err := st.GetLastPlayback(ctx, "g2")
	if err != nil || gotExp != nil {
		t.Fatalf("expected expired g2 record to be deleted and return nil, got (%+v, %v)", gotExp, err)
	}

	// Verify expired row was actually deleted from SQLite.
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM last_playback WHERE guild_id = 'g2';`).Scan(&count); err != nil {
		t.Fatalf("count g2: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected expired row deleted from DB, count=%d", count)
	}

	// PruneExpiredLastPlayback removes rows past their 24h expiry.
	pruned, err := st.PruneExpiredLastPlayback(ctx, now.Add(25*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("PruneExpiredLastPlayback(+25h) = (%d, %v), want (1, nil)", pruned, err)
	}
	gotAfterPrune, err := st.GetLastPlayback(ctx, "g1")
	if err != nil || gotAfterPrune != nil {
		t.Fatalf("expected g1 pruned after 24h, got (%+v, %v)", gotAfterPrune, err)
	}
}

func TestStore_PlayHistory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "history.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	base := time.Unix(1760000000, 0).UTC()

	// Record first track.
	inserted, err := st.RecordPlayHistory(ctx, PlayHistoryItem{
		GuildID:     "g1",
		Source:      "spotify",
		URL:         "https://open.spotify.com/track/abc",
		Title:       "Strange Animal",
		Artist:      "Gowan",
		DurationMs:  282000,
		RequestedBy: "u1",
		PlayedAt:    base,
	})
	if err != nil || !inserted {
		t.Fatalf("RecordPlayHistory #1 = (%v, %v), want (true, nil)", inserted, err)
	}

	// Consecutive duplicate (same URL) is suppressed.
	inserted, err = st.RecordPlayHistory(ctx, PlayHistoryItem{
		GuildID:  "g1",
		Source:   "spotify",
		URL:      "https://open.spotify.com/track/ABC",
		Title:    "Strange Animal",
		Artist:   "Gowan",
		PlayedAt: base.Add(10 * time.Second),
	})
	if err != nil || inserted {
		t.Fatalf("RecordPlayHistory duplicate = (%v, %v), want (false, nil)", inserted, err)
	}

	// Second distinct track with special LIKE characters in title.
	inserted, err = st.RecordPlayHistory(ctx, PlayHistoryItem{
		GuildID:     "g1",
		Source:      "youtube",
		URL:         "https://www.youtube.com/watch?v=xyz",
		Title:       "100% Chill_Vibes",
		Artist:      "LoFi Beats",
		DurationMs:  195000,
		RequestedBy: "u2",
		PlayedAt:    base.Add(2 * time.Minute),
	})
	if err != nil || !inserted {
		t.Fatalf("RecordPlayHistory #2 = (%v, %v), want (true, nil)", inserted, err)
	}

	// Re-playing the first track after a different track IS recorded again.
	inserted, err = st.RecordPlayHistory(ctx, PlayHistoryItem{
		GuildID:  "g1",
		Source:   "spotify",
		URL:      "https://open.spotify.com/track/abc",
		Title:    "Strange Animal",
		Artist:   "Gowan",
		PlayedAt: base.Add(5 * time.Minute),
	})
	if err != nil || !inserted {
		t.Fatalf("RecordPlayHistory replay = (%v, %v), want (true, nil)", inserted, err)
	}

	// Different guild stays isolated.
	if _, err := st.RecordPlayHistory(ctx, PlayHistoryItem{
		GuildID:  "g2",
		Source:   "soundcloud",
		URL:      "https://soundcloud.com/other/track",
		Title:    "Other Guild Song",
		Artist:   "Other",
		PlayedAt: base.Add(6 * time.Minute),
	}); err != nil {
		t.Fatalf("RecordPlayHistory g2 error: %v", err)
	}

	// List newest-first.
	rows, err := st.ListPlayHistory(ctx, "g1", "", 10)
	if err != nil {
		t.Fatalf("ListPlayHistory error: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(rows))
	}
	if rows[0].Title != "Strange Animal" || rows[1].Title != "100% Chill_Vibes" || rows[2].Title != "Strange Animal" {
		t.Fatalf("unexpected history order: %+v", rows)
	}
	if rows[1].RequestedBy != "u2" || rows[2].RequestedBy != "u1" {
		t.Fatalf("unexpected RequestedBy values: %+v", rows)
	}

	// Search by artist (case-insensitive).
	byArtist, err := st.ListPlayHistory(ctx, "g1", "lofi", 10)
	if err != nil || len(byArtist) != 1 || byArtist[0].Title != "100% Chill_Vibes" {
		t.Fatalf("ListPlayHistory(lofi) = (%+v, %v)", byArtist, err)
	}

	// Search with SQL LIKE wildcards treated literally.
	byLiteral, err := st.ListPlayHistory(ctx, "g1", "100% chill_", 10)
	if err != nil || len(byLiteral) != 1 || byLiteral[0].Title != "100% Chill_Vibes" {
		t.Fatalf("ListPlayHistory(100%% chill_) = (%+v, %v)", byLiteral, err)
	}

	// Verify cap pruning at MaxPlayHistoryPerGuild.
	for i := 0; i < MaxPlayHistoryPerGuild+15; i++ {
		if _, err := st.RecordPlayHistory(ctx, PlayHistoryItem{
			GuildID:  "g-cap",
			Source:   "youtube",
			URL:      fmt.Sprintf("https://youtu.be/t%d", i),
			Title:    fmt.Sprintf("Track %d", i),
			PlayedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("RecordPlayHistory cap loop %d error: %v", i, err)
		}
	}
	var capCount int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM play_history WHERE guild_id = 'g-cap';`).Scan(&capCount); err != nil {
		t.Fatalf("count g-cap: %v", err)
	}
	if capCount != MaxPlayHistoryPerGuild {
		t.Fatalf("g-cap row count = %d, want %d", capCount, MaxPlayHistoryPerGuild)
	}

	// Cumulative songs_played metric persists beyond MaxPlayHistoryPerGuild pruning.
	total, err := st.GetTotalSongsPlayed(ctx)
	if err != nil {
		t.Fatalf("GetTotalSongsPlayed error: %v", err)
	}
	wantMin := int64(MaxPlayHistoryPerGuild + 15)
	if total < wantMin {
		t.Fatalf("GetTotalSongsPlayed = %d, want >= %d", total, wantMin)
	}
}

func TestStore_YouTubeCookies(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "yt_cookies.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()

	// Unlinked user returns nil / false.
	got, err := st.GetYouTubeCookies(ctx, "user-1")
	if err != nil || got != nil {
		t.Fatalf("GetYouTubeCookies(missing) = (%+v, %v), want (nil, nil)", got, err)
	}
	linked, label, _, err := st.YouTubeLinkStatus(ctx, "user-1")
	if err != nil || linked || label != "" {
		t.Fatalf("YouTubeLinkStatus(missing) = (%v, %q, %v), want (false, \"\", nil)", linked, label, err)
	}

	// Save cookies for user-1 and user-2.
	t1 := time.Unix(1760000100, 0).UTC()
	if err := st.SaveYouTubeCookies(ctx, YouTubeCookieRecord{
		DiscordUserID: "user-1",
		AccountLabel:  "@alice",
		CookiesJSON:   `[{"name":"SID","value":"abc","domain":".youtube.com"}]`,
		UpdatedAt:     t1,
	}); err != nil {
		t.Fatalf("SaveYouTubeCookies(user-1) error: %v", err)
	}
	if err := st.SaveYouTubeCookies(ctx, YouTubeCookieRecord{
		DiscordUserID: "user-2",
		AccountLabel:  "@bob",
		CookiesJSON:   `[{"name":"SID","value":"def","domain":".youtube.com"}]`,
		UpdatedAt:     t1,
	}); err != nil {
		t.Fatalf("SaveYouTubeCookies(user-2) error: %v", err)
	}

	got, err = st.GetYouTubeCookies(ctx, "user-1")
	if err != nil || got == nil {
		t.Fatalf("GetYouTubeCookies(user-1) = (%+v, %v)", got, err)
	}
	if got.AccountLabel != "@alice" || !got.UpdatedAt.Equal(t1) || got.CookiesJSON == "" {
		t.Fatalf("unexpected record: %+v", got)
	}

	// Upsert overwrites user-1 without affecting user-2.
	t2 := t1.Add(10 * time.Minute)
	if err := st.SaveYouTubeCookies(ctx, YouTubeCookieRecord{
		DiscordUserID: "user-1",
		AccountLabel:  "@alice2",
		CookiesJSON:   `[{"name":"SID","value":"xyz","domain":".youtube.com"}]`,
		UpdatedAt:     t2,
	}); err != nil {
		t.Fatalf("SaveYouTubeCookies(upsert) error: %v", err)
	}
	linked, label, updated, err := st.YouTubeLinkStatus(ctx, "user-1")
	if err != nil || !linked || label != "@alice2" || !updated.Equal(t2) {
		t.Fatalf("YouTubeLinkStatus(user-1) = (%v, %q, %v, %v)", linked, label, updated, err)
	}

	// Delete user-1 leaves user-2 intact.
	if err := st.DeleteYouTubeCookies(ctx, "user-1"); err != nil {
		t.Fatalf("DeleteYouTubeCookies(user-1) error: %v", err)
	}
	got, err = st.GetYouTubeCookies(ctx, "user-1")
	if err != nil || got != nil {
		t.Fatalf("GetYouTubeCookies(user-1 after delete) = (%+v, %v)", got, err)
	}
	got2, err := st.GetYouTubeCookies(ctx, "user-2")
	if err != nil || got2 == nil || got2.AccountLabel != "@bob" {
		t.Fatalf("user-2 should remain intact, got (%+v, %v)", got2, err)
	}
}

