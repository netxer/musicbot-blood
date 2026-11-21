package config

import (
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/disgoorg/snowflake/v2"
)

const (
	defaultDeviceName    = "Discord Music Bot"
	defaultDeviceType    = "speaker"
	defaultBitrate       = 160
	defaultInitialVolume = 80
	defaultDataDir       = "/data"
	defaultAudioPipeDir  = "/tmp"
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	DiscordToken         string
	GuildIDs             []snowflake.ID
	AllowedUserIDs       map[snowflake.ID]struct{}
	AllowedRoleIDs       map[snowflake.ID]struct{}
	SpotifyDeviceName    string
	SpotifyDeviceType    string
	SpotifyBitrate       int
	SpotifyInitialVolume int
	DataDir              string
	AudioPipeDir         string
	LogLevel             slog.Level
}

// LoadFromEnv reads and validates configuration from process environment variables.
func LoadFromEnv() (*Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadFromLookup reads and validates configuration using the supplied env lookup function.
func LoadFromLookup(lookup func(string) (string, bool)) (*Config, error) {
	token, _ := lookup("DISCORD_TOKEN")
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("DISCORD_TOKEN is required")
	}

	rawGuilds, _ := lookup("GUILD_IDS")
	if strings.TrimSpace(rawGuilds) == "" {
		rawGuilds, _ = lookup("GUILD_ID")
	}
	guildIDs, err := parseSnowflakeList(rawGuilds)
	if err != nil {
		return nil, fmt.Errorf("invalid GUILD_IDS/GUILD_ID: %w", err)
	}

	rawUsers, _ := lookup("ALLOWED_USER_IDS")
	allowedUsers, err := parseSnowflakeSet(rawUsers)
	if err != nil {
		return nil, fmt.Errorf("invalid ALLOWED_USER_IDS: %w", err)
	}

	rawRoles, _ := lookup("ALLOWED_ROLE_IDS")
	allowedRoles, err := parseSnowflakeSet(rawRoles)
	if err != nil {
		return nil, fmt.Errorf("invalid ALLOWED_ROLE_IDS: %w", err)
	}

	deviceName := stringOrDefault(lookup, "SPOTIFY_DEVICE_NAME", defaultDeviceName)
	deviceType := strings.ToLower(stringOrDefault(lookup, "SPOTIFY_DEVICE_TYPE", defaultDeviceType))

	bitrate := defaultBitrate
	if raw, ok := lookup("SPOTIFY_BITRATE"); ok && strings.TrimSpace(raw) != "" {
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid SPOTIFY_BITRATE %q: %w", raw, err)
		}
		switch parsed {
		case 96, 160, 320:
			bitrate = parsed
		default:
			return nil, fmt.Errorf("SPOTIFY_BITRATE must be 96, 160, or 320 (got %d)", parsed)
		}
	}

	initialVolume := defaultInitialVolume
	if raw, ok := lookup("SPOTIFY_INITIAL_VOLUME"); ok && strings.TrimSpace(raw) != "" {
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid SPOTIFY_INITIAL_VOLUME %q: %w", raw, err)
		}
		if parsed < 0 || parsed > 100 {
			return nil, fmt.Errorf("SPOTIFY_INITIAL_VOLUME must be between 0 and 100 (got %d)", parsed)
		}
		initialVolume = parsed
	}

	logLevel := slog.LevelInfo
	if raw, ok := lookup("LOG_LEVEL"); ok && strings.TrimSpace(raw) != "" {
		parsed, err := parseLogLevel(raw)
		if err != nil {
			return nil, err
		}
		logLevel = parsed
	}

	audioPipeDir := defaultAudioPipeDir
	if raw, ok := lookup("AUDIO_PIPE_DIR"); ok && strings.TrimSpace(raw) != "" {
		audioPipeDir = strings.TrimSpace(raw)
	} else if rawPath, ok := lookup("AUDIO_PIPE_PATH"); ok && strings.TrimSpace(rawPath) != "" {
		trimmed := strings.TrimSpace(rawPath)
		if strings.Contains(trimmed, "\\") {
			audioPipeDir = filepath.Dir(trimmed)
		} else {
			audioPipeDir = path.Dir(trimmed)
		}
	}

	return &Config{
		DiscordToken:         token,
		GuildIDs:             guildIDs,
		AllowedUserIDs:       allowedUsers,
		AllowedRoleIDs:       allowedRoles,
		SpotifyDeviceName:    deviceName,
		SpotifyDeviceType:    deviceType,
		SpotifyBitrate:       bitrate,
		SpotifyInitialVolume: initialVolume,
		DataDir:              stringOrDefault(lookup, "DATA_DIR", defaultDataDir),
		AudioPipeDir:         audioPipeDir,
		LogLevel:             logLevel,
	}, nil
}

func stringOrDefault(lookup func(string) (string, bool), key, def string) string {
	if raw, ok := lookup(key); ok && strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	return def
}

func parseSnowflakeList(raw string) ([]snowflake.ID, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[snowflake.ID]struct{}, len(parts))
	out := make([]snowflake.ID, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		id, err := snowflake.Parse(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid snowflake %q: %w", trimmed, err)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func parseSnowflakeSet(raw string) (map[snowflake.ID]struct{}, error) {
	list, err := parseSnowflakeList(raw)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	set := make(map[snowflake.ID]struct{}, len(list))
	for _, id := range list {
		set[id] = struct{}{}
	}
	return set, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid LOG_LEVEL %q (expected debug, info, warn, or error)", raw)
	}
}
