package config

import (
	"log/slog"
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func TestLoadFromLookup_Defaults(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(map[string]string{
		"DISCORD_TOKEN": "bot-secret-token",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DiscordToken != "bot-secret-token" {
		t.Fatalf("DiscordToken = %q", cfg.DiscordToken)
	}
	if len(cfg.GuildIDs) != 0 {
		t.Fatalf("expected empty GuildIDs, got %v", cfg.GuildIDs)
	}
	if cfg.SpotifyDeviceName != "Discord Music Bot" {
		t.Fatalf("SpotifyDeviceName = %q", cfg.SpotifyDeviceName)
	}
	if cfg.SpotifyDeviceType != "speaker" {
		t.Fatalf("SpotifyDeviceType = %q", cfg.SpotifyDeviceType)
	}
	if cfg.SpotifyBitrate != 160 {
		t.Fatalf("SpotifyBitrate = %d", cfg.SpotifyBitrate)
	}
	if cfg.SpotifyInitialVolume != 80 {
		t.Fatalf("SpotifyInitialVolume = %d", cfg.SpotifyInitialVolume)
	}
	if cfg.DataDir != "/data" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.AudioPipeDir != "/tmp" {
		t.Fatalf("AudioPipeDir = %q", cfg.AudioPipeDir)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("LogLevel = %v", cfg.LogLevel)
	}
}

func TestLoadFromLookup_MissingToken(t *testing.T) {
	if _, err := LoadFromLookup(mapLookup(map[string]string{})); err == nil {
		t.Fatal("expected error when DISCORD_TOKEN is missing")
	}
}

func TestLoadFromLookup_GuildFallbackAndDedup(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(map[string]string{
		"DISCORD_TOKEN": "tok",
		"GUILD_ID":      "111111111111111111",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.GuildIDs) != 1 || cfg.GuildIDs[0] != snowflake.ID(111111111111111111) {
		t.Fatalf("unexpected GuildIDs: %v", cfg.GuildIDs)
	}

	cfg, err = LoadFromLookup(mapLookup(map[string]string{
		"DISCORD_TOKEN": "tok",
		"GUILD_IDS":     " 111 , 222 , 111 ",
		"GUILD_ID":      "333",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.GuildIDs) != 2 || cfg.GuildIDs[0] != snowflake.ID(111) || cfg.GuildIDs[1] != snowflake.ID(222) {
		t.Fatalf("expected GUILD_IDS to override GUILD_ID and dedup, got %v", cfg.GuildIDs)
	}
}

func TestLoadFromLookup_AllowListsAndSettings(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(map[string]string{
		"DISCORD_TOKEN":          "tok",
		"ALLOWED_USER_IDS":       "10, 20",
		"ALLOWED_ROLE_IDS":       "30, 40",
		"SPOTIFY_DEVICE_NAME":    "Living Room Bot",
		"SPOTIFY_DEVICE_TYPE":    "Computer",
		"SPOTIFY_BITRATE":        "320",
		"SPOTIFY_INITIAL_VOLUME": "45",
		"DATA_DIR":               "./state",
		"AUDIO_PIPE_PATH":        "/tmp/custom.fifo",
		"LOG_LEVEL":              "debug",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := cfg.AllowedUserIDs[snowflake.ID(20)]; !ok || len(cfg.AllowedUserIDs) != 2 {
		t.Fatalf("unexpected AllowedUserIDs: %v", cfg.AllowedUserIDs)
	}
	if _, ok := cfg.AllowedRoleIDs[snowflake.ID(30)]; !ok || len(cfg.AllowedRoleIDs) != 2 {
		t.Fatalf("unexpected AllowedRoleIDs: %v", cfg.AllowedRoleIDs)
	}
	if cfg.SpotifyDeviceType != "computer" {
		t.Fatalf("expected lowercased device type, got %q", cfg.SpotifyDeviceType)
	}
	if cfg.SpotifyBitrate != 320 || cfg.SpotifyInitialVolume != 45 {
		t.Fatalf("unexpected bitrate/volume: %d/%d", cfg.SpotifyBitrate, cfg.SpotifyInitialVolume)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("unexpected log level: %v", cfg.LogLevel)
	}
	if cfg.AudioPipeDir != "/tmp" {
		t.Fatalf("AudioPipeDir fallback from AUDIO_PIPE_PATH = %q, want /tmp", cfg.AudioPipeDir)
	}

	cfg2, err := LoadFromLookup(mapLookup(map[string]string{
		"DISCORD_TOKEN":   "tok",
		"AUDIO_PIPE_DIR":  "/run/pipes",
		"AUDIO_PIPE_PATH": "/tmp/custom.fifo",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg2.AudioPipeDir != "/run/pipes" {
		t.Fatalf("expected AUDIO_PIPE_DIR to take precedence, got %q", cfg2.AudioPipeDir)
	}
}

func TestLoadFromLookup_ValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"invalid guild id", map[string]string{"DISCORD_TOKEN": "t", "GUILD_IDS": "not-a-snowflake"}},
		{"invalid user id", map[string]string{"DISCORD_TOKEN": "t", "ALLOWED_USER_IDS": "abc"}},
		{"invalid role id", map[string]string{"DISCORD_TOKEN": "t", "ALLOWED_ROLE_IDS": "xyz"}},
		{"bad bitrate", map[string]string{"DISCORD_TOKEN": "t", "SPOTIFY_BITRATE": "128"}},
		{"non-int bitrate", map[string]string{"DISCORD_TOKEN": "t", "SPOTIFY_BITRATE": "high"}},
		{"volume negative", map[string]string{"DISCORD_TOKEN": "t", "SPOTIFY_INITIAL_VOLUME": "-1"}},
		{"volume over 100", map[string]string{"DISCORD_TOKEN": "t", "SPOTIFY_INITIAL_VOLUME": "101"}},
		{"bad log level", map[string]string{"DISCORD_TOKEN": "t", "LOG_LEVEL": "verbose"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFromLookup(mapLookup(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
