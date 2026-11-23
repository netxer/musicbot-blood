package discordbot

import (
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

func TestSessionRegistry_IndependentGuildsAndLifecycle(t *testing.T) {
	reg := newSessionRegistry()

	s1 := guildSession{guildID: 100, channelID: 101, ownerUserID: 1}
	s2 := guildSession{guildID: 200, channelID: 201, ownerUserID: 2}

	reg.Set(s1)
	reg.Set(s2)

	got1, ok := reg.GetByGuild(100)
	if !ok || got1.ownerUserID != 1 || got1.channelID != 101 {
		t.Fatalf("unexpected GetByGuild(100): %+v ok=%v", got1, ok)
	}
	got2, ok := reg.GetByUser(2)
	if !ok || got2.guildID != 200 || got2.channelID != 201 {
		t.Fatalf("unexpected GetByUser(2): %+v ok=%v", got2, ok)
	}

	if !reg.UpdateChannel(100, 102) {
		t.Fatal("expected UpdateChannel(100) to succeed")
	}
	if reg.UpdateChannel(999, 102) {
		t.Fatal("expected UpdateChannel(999) to return false")
	}
	got1, _ = reg.GetByGuild(100)
	if got1.channelID != 102 {
		t.Fatalf("channelID = %d, want 102", got1.channelID)
	}

	// Popping guild 100 must leave guild 200 / user 2 intact.
	popped, ok := reg.PopByGuild(100)
	if !ok || popped.guildID != 100 {
		t.Fatalf("unexpected PopByGuild(100): %+v ok=%v", popped, ok)
	}
	if _, ok := reg.GetByUser(1); ok {
		t.Fatal("expected user 1 to be cleared when guild 100 popped")
	}
	if _, ok := reg.GetByGuild(200); !ok {
		t.Fatal("expected guild 200 to remain active")
	}

	popped2, ok := reg.PopByUser(2)
	if !ok || popped2.guildID != 200 {
		t.Fatalf("unexpected PopByUser(2): %+v ok=%v", popped2, ok)
	}
	if _, ok := reg.GetByGuild(200); ok {
		t.Fatal("expected guild 200 to be cleared after PopByUser(2)")
	}

	// PopAll clears everything.
	reg.Set(guildSession{guildID: snowflake.ID(300), channelID: 301, ownerUserID: 3})
	reg.Set(guildSession{guildID: snowflake.ID(400), channelID: 401, ownerUserID: 4})
	all := reg.PopAll()
	if len(all) != 2 {
		t.Fatalf("expected 2 sessions from PopAll, got %d", len(all))
	}
	if reg.Count() != 0 {
		t.Fatalf("expected Count() = 0 after PopAll, got %d", reg.Count())
	}
	if len(reg.PopAll()) != 0 {
		t.Fatal("expected registry to be empty after PopAll")
	}
}

func TestSessionRegistry_Count(t *testing.T) {
	reg := newSessionRegistry()
	if reg.Count() != 0 {
		t.Fatalf("initial Count() = %d, want 0", reg.Count())
	}
	reg.Set(guildSession{guildID: 1, channelID: 10, ownerUserID: 100})
	reg.Set(guildSession{guildID: 2, channelID: 20, ownerUserID: 200})
	if reg.Count() != 2 {
		t.Fatalf("Count() = %d, want 2", reg.Count())
	}
	reg.PopByGuild(1)
	if reg.Count() != 1 {
		t.Fatalf("Count() after pop = %d, want 1", reg.Count())
	}
}
