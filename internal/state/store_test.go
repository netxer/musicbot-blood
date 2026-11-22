package state

import (
	"context"
	"path/filepath"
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
