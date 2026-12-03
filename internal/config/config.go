package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

const (
	defaultDeviceName               = "Discord Music Bot"
	defaultInitialVolume            = 80
	defaultDataDir                  = "/data"
	defaultOAuthListenAddr          = ":8080"
	defaultChromeBin                = "google-chrome-stable"
	defaultChromeDisplay            = ":99"
	defaultIdleLeaveTimeout         = 2 * time.Minute
	defaultYouTubeBackend           = "ytdlp"
	defaultYouTubeChromeIdleTimeout = 5 * time.Minute
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	DiscordToken             string
	GuildIDs                 []snowflake.ID
	AllowedUserIDs           map[snowflake.ID]struct{}
	AllowedRoleIDs           map[snowflake.ID]struct{}
	SpotifyClientID          string
	SpotifyClientSecret      string
	SpotifyRedirectURI       string
	SpotifyOAuthListenAddr   string
	SpotifyDeviceName        string
	SpotifyInitialVolume     int
	ChromeBin                string
	ChromeDisplay            string
	DataDir                  string
	LogLevel                 slog.Level
	IdleLeaveTimeout         time.Duration
	YouTubeBackend           string
	YouTubeChromeIdleTimeout time.Duration
	PublicBaseURL            string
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

	spotifyClientID, _ := lookup("SPOTIFY_CLIENT_ID")
	spotifyClientID = strings.TrimSpace(spotifyClientID)
	if spotifyClientID == "" {
		return nil, fmt.Errorf("SPOTIFY_CLIENT_ID is required")
	}

	spotifyClientSecret, _ := lookup("SPOTIFY_CLIENT_SECRET")
	spotifyClientSecret = strings.TrimSpace(spotifyClientSecret)
	if spotifyClientSecret == "" {
		return nil, fmt.Errorf("SPOTIFY_CLIENT_SECRET is required")
	}

	spotifyRedirectURI, _ := lookup("SPOTIFY_REDIRECT_URI")
	spotifyRedirectURI = strings.TrimSpace(spotifyRedirectURI)
	if spotifyRedirectURI == "" {
		return nil, fmt.Errorf("SPOTIFY_REDIRECT_URI is required")
	}
	if err := validateRedirectURI(spotifyRedirectURI); err != nil {
		return nil, err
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
	oauthListenAddr := stringOrDefault(lookup, "SPOTIFY_OAUTH_LISTEN_ADDR", defaultOAuthListenAddr)
	chromeBin := stringOrDefault(lookup, "CHROME_BIN", defaultChromeBin)
	chromeDisplay := stringOrDefault(lookup, "CHROME_DISPLAY", defaultChromeDisplay)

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

	idleLeaveTimeout := defaultIdleLeaveTimeout
	if raw, ok := lookup("IDLE_LEAVE_TIMEOUT"); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "0" {
			idleLeaveTimeout = 0
		} else {
			parsed, err := time.ParseDuration(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid IDLE_LEAVE_TIMEOUT %q: %w", raw, err)
			}
			if parsed < 0 {
				return nil, fmt.Errorf("IDLE_LEAVE_TIMEOUT must be >= 0 (got %s)", parsed)
			}
			idleLeaveTimeout = parsed
		}
	}

	youtubeBackend := defaultYouTubeBackend
	if raw, ok := lookup("YOUTUBE_BACKEND"); ok && strings.TrimSpace(raw) != "" {
		parsed, err := parseYouTubeBackend(raw)
		if err != nil {
			return nil, err
		}
		youtubeBackend = parsed
	}

	youtubeChromeIdleTimeout := defaultYouTubeChromeIdleTimeout
	if raw, ok := lookup("YOUTUBE_CHROME_IDLE_TIMEOUT"); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "0" {
			youtubeChromeIdleTimeout = 0
		} else {
			parsed, err := time.ParseDuration(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid YOUTUBE_CHROME_IDLE_TIMEOUT %q: %w", raw, err)
			}
			if parsed < 0 {
				return nil, fmt.Errorf("YOUTUBE_CHROME_IDLE_TIMEOUT must be >= 0 (got %s)", parsed)
			}
			youtubeChromeIdleTimeout = parsed
		}
	}

	publicBaseURL, err := resolvePublicBaseURL(lookup, spotifyRedirectURI)
	if err != nil {
		return nil, err
	}

	return &Config{
		DiscordToken:             token,
		GuildIDs:                 guildIDs,
		AllowedUserIDs:           allowedUsers,
		AllowedRoleIDs:           allowedRoles,
		SpotifyClientID:          spotifyClientID,
		SpotifyClientSecret:      spotifyClientSecret,
		SpotifyRedirectURI:       spotifyRedirectURI,
		SpotifyOAuthListenAddr:   oauthListenAddr,
		SpotifyDeviceName:        deviceName,
		SpotifyInitialVolume:     initialVolume,
		ChromeBin:                chromeBin,
		ChromeDisplay:            chromeDisplay,
		DataDir:                  stringOrDefault(lookup, "DATA_DIR", defaultDataDir),
		LogLevel:                 logLevel,
		IdleLeaveTimeout:         idleLeaveTimeout,
		YouTubeBackend:           youtubeBackend,
		YouTubeChromeIdleTimeout: youtubeChromeIdleTimeout,
		PublicBaseURL:            publicBaseURL,
	}, nil
}

func parseYouTubeBackend(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ytdlp", "yt-dlp":
		return "ytdlp", nil
	case "browser", "chrome":
		return "browser", nil
	case "auto":
		return "auto", nil
	default:
		return "", fmt.Errorf("invalid YOUTUBE_BACKEND %q (expected ytdlp, browser, or auto)", raw)
	}
}

func resolvePublicBaseURL(lookup func(string) (string, bool), spotifyRedirectURI string) (string, error) {
	if raw, ok := lookup("PUBLIC_BASE_URL"); ok && strings.TrimSpace(raw) != "" {
		return validatePublicBaseURL(strings.TrimSpace(raw))
	}
	u, err := url.Parse(spotifyRedirectURI)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("derive PUBLIC_BASE_URL from SPOTIFY_REDIRECT_URI %q", spotifyRedirectURI)
	}
	return strings.TrimRight(fmt.Sprintf("%s://%s", strings.ToLower(u.Scheme), u.Host), "/"), nil
}

func validatePublicBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid PUBLIC_BASE_URL %q: %w", raw, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid PUBLIC_BASE_URL %q: host is required", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	switch scheme {
	case "https":
		return strings.TrimRight(u.String(), "/"), nil
	case "http":
		if host == "127.0.0.1" || host == "::1" {
			return strings.TrimRight(u.String(), "/"), nil
		}
		return "", fmt.Errorf("PUBLIC_BASE_URL %q must use https:// (http:// is only permitted for 127.0.0.1 or [::1])", raw)
	default:
		return "", fmt.Errorf("invalid PUBLIC_BASE_URL %q: scheme must be http or https", raw)
	}
}

func validateRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid SPOTIFY_REDIRECT_URI %q: %w", raw, err)
	}
	if u.Host == "" || u.Path == "" {
		return fmt.Errorf("invalid SPOTIFY_REDIRECT_URI %q: host and path are required", raw)
	}

	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())

	switch scheme {
	case "https":
		return nil
	case "http":
		if host == "localhost" {
			return fmt.Errorf("SPOTIFY_REDIRECT_URI %q cannot use http://localhost (Spotify bans http://localhost; use http://127.0.0.1:<port>/..., http://[::1]:<port>/..., or https://...)", raw)
		}
		if host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("SPOTIFY_REDIRECT_URI %q must use https:// (http:// is only permitted for 127.0.0.1 or [::1])", raw)
	default:
		return fmt.Errorf("invalid SPOTIFY_REDIRECT_URI %q: scheme must be http or https", raw)
	}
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
