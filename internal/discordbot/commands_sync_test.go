package discordbot

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"musicbot/internal/config"
)

func TestRegisterCommandsClearsGlobalAndSyncsConfiguredGuilds(t *testing.T) {
	gid1 := snowflake.ID(1001)
	gid2 := snowflake.ID(1002)

	var (
		mu          sync.Mutex
		globalCalls [][]discord.ApplicationCommandCreate
		guildCalls  = make(map[snowflake.ID]int)
	)

	b := &Bot{
		cfg:    &config.Config{GuildIDs: []snowflake.ID{gid1, gid2}},
		access: NewAccessControl([]snowflake.ID{gid1, gid2}, nil, nil),
		log:    slog.Default(),
		globalCommandSetter: func(commands []discord.ApplicationCommandCreate) error {
			mu.Lock()
			globalCalls = append(globalCalls, commands)
			mu.Unlock()
			return nil
		},
		guildCommandSetter: func(guildID snowflake.ID, commands []discord.ApplicationCommandCreate) error {
			if len(commands) == 0 {
				t.Errorf("expected non-empty commands for allowed guild %s", guildID)
			}
			mu.Lock()
			guildCalls[guildID]++
			mu.Unlock()
			return nil
		},
	}

	if err := b.registerCommands(); err != nil {
		t.Fatalf("registerCommands() error = %v", err)
	}

	if len(globalCalls) != 1 || len(globalCalls[0]) != 0 {
		t.Fatalf("expected 1 global clear call with 0 commands, got %d calls", len(globalCalls))
	}
	if guildCalls[gid1] != 1 || guildCalls[gid2] != 1 {
		t.Fatalf("expected 1 sync per configured guild, got %v", guildCalls)
	}
}

func TestAutoSyncGuildCommandsOnReadyAndJoin(t *testing.T) {
	gidExisting := snowflake.ID(2001)
	gidNew := snowflake.ID(2002)

	var (
		mu         sync.Mutex
		guildCalls = make(map[snowflake.ID][]int)
	)
	done := make(chan snowflake.ID, 4)

	b := &Bot{
		cfg:    &config.Config{},
		access: NewAccessControl(nil, nil, nil),
		log:    slog.Default(),
		guildCommandSetter: func(guildID snowflake.ID, commands []discord.ApplicationCommandCreate) error {
			mu.Lock()
			guildCalls[guildID] = append(guildCalls[guildID], len(commands))
			mu.Unlock()
			done <- guildID
			return nil
		},
	}

	// GuildReady registers commands for existing guild.
	b.onGuildReady(&events.GuildReady{GenericGuild: &events.GenericGuild{GuildID: gidExisting}})
	select {
	case got := <-done:
		if got != gidExisting {
			t.Fatalf("expected sync for %s, got %s", gidExisting, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for GuildReady command sync")
	}

	// Duplicate GuildReady for the same guild is deduplicated.
	b.onGuildReady(&events.GuildReady{GenericGuild: &events.GenericGuild{GuildID: gidExisting}})
	select {
	case got := <-done:
		t.Fatalf("unexpected duplicate sync for %s", got)
	case <-time.After(100 * time.Millisecond):
	}

	// GuildJoin registers commands for a newly joined guild.
	b.onGuildJoin(&events.GuildJoin{GenericGuild: &events.GenericGuild{GuildID: gidNew}})
	select {
	case got := <-done:
		if got != gidNew {
			t.Fatalf("expected sync for %s, got %s", gidNew, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for GuildJoin command sync")
	}

	// Re-joining an already-synced guild forces a fresh sync.
	b.onGuildJoin(&events.GuildJoin{GenericGuild: &events.GenericGuild{GuildID: gidExisting}})
	select {
	case got := <-done:
		if got != gidExisting {
			t.Fatalf("expected forced sync for %s, got %s", gidExisting, got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forced GuildJoin command sync")
	}

	wantCount := len(slashCommands())
	mu.Lock()
	defer mu.Unlock()
	if len(guildCalls[gidExisting]) != 2 || guildCalls[gidExisting][0] != wantCount || guildCalls[gidExisting][1] != wantCount {
		t.Fatalf("unexpected sync history for existing guild: %v (want two calls of %d)", guildCalls[gidExisting], wantCount)
	}
	if len(guildCalls[gidNew]) != 1 || guildCalls[gidNew][0] != wantCount {
		t.Fatalf("unexpected sync history for new guild: %v (want one call of %d)", guildCalls[gidNew], wantCount)
	}
}

func TestSyncGuildCommandsRespectsAllowlistAndRetriesOnError(t *testing.T) {
	allowedGuild := snowflake.ID(3001)
	disallowedGuild := snowflake.ID(3002)

	var (
		mu       sync.Mutex
		attempts int
		counts   = make(map[snowflake.ID]int)
	)

	b := &Bot{
		cfg:    &config.Config{GuildIDs: []snowflake.ID{allowedGuild}},
		access: NewAccessControl([]snowflake.ID{allowedGuild}, nil, nil),
		log:    slog.Default(),
		guildCommandSetter: func(guildID snowflake.ID, commands []discord.ApplicationCommandCreate) error {
			mu.Lock()
			defer mu.Unlock()
			if guildID == allowedGuild {
				attempts++
				if attempts == 1 {
					return errors.New("temporary discord error")
				}
			}
			counts[guildID] = len(commands)
			return nil
		},
	}

	// First attempt fails -> should not mark guild as synced.
	if err := b.syncGuildCommands(allowedGuild, false); err == nil {
		t.Fatal("expected first sync attempt to fail")
	}
	// Retry succeeds.
	if err := b.syncGuildCommands(allowedGuild, false); err != nil {
		t.Fatalf("expected retry sync to succeed, got %v", err)
	}

	// Disallowed guild gets cleared (0 commands).
	if err := b.syncGuildCommands(disallowedGuild, false); err != nil {
		t.Fatalf("expected disallowed guild clear to succeed, got %v", err)
	}

	if counts[allowedGuild] != len(slashCommands()) {
		t.Fatalf("expected %d commands for allowed guild, got %d", len(slashCommands()), counts[allowedGuild])
	}
	if counts[disallowedGuild] != 0 {
		t.Fatalf("expected 0 commands for disallowed guild, got %d", counts[disallowedGuild])
	}
}
