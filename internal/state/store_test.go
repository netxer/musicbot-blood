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
