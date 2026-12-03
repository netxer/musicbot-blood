package config

import (
	"log/slog"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func baseValidEnv() map[string]string {
	return map[string]string{
		"DISCORD_TOKEN":         "bot-secret-token",
		"SPOTIFY_CLIENT_ID":     "sp-client-id",
		"SPOTIFY_CLIENT_SECRET": "sp-client-secret",
		"SPOTIFY_REDIRECT_URI":  "http://127.0.0.1:8080/callback",
	}
}

func TestLoadFromLookup_Defaults(t *testing.T) {
	cfg, err := LoadFromLookup(mapLookup(baseValidEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DiscordToken != "bot-secret-token" {
		t.Fatalf("DiscordToken = %q", cfg.DiscordToken)
	}
	if cfg.SpotifyClientID != "sp-client-id" || cfg.SpotifyClientSecret != "sp-client-secret" {
		t.Fatalf("unexpected Spotify credentials: %q / %q", cfg.SpotifyClientID, cfg.SpotifyClientSecret)
	}
	if cfg.SpotifyRedirectURI != "http://127.0.0.1:8080/callback" {
		t.Fatalf("SpotifyRedirectURI = %q", cfg.SpotifyRedirectURI)
	}
	if cfg.SpotifyOAuthListenAddr != ":8080" {
		t.Fatalf("SpotifyOAuthListenAddr = %q", cfg.SpotifyOAuthListenAddr)
	}
	if cfg.ChromeBin != "google-chrome-stable" {
		t.Fatalf("ChromeBin = %q", cfg.ChromeBin)
	}
	if cfg.ChromeDisplay != ":99" {
		t.Fatalf("ChromeDisplay = %q", cfg.ChromeDisplay)
	}
	if len(cfg.GuildIDs) != 0 {
		t.Fatalf("expected empty GuildIDs, got %v", cfg.GuildIDs)
	}
	if cfg.SpotifyDeviceName != "Discord Music Bot" {
		t.Fatalf("SpotifyDeviceName = %q", cfg.SpotifyDeviceName)
	}
	if cfg.SpotifyInitialVolume != 80 {
		t.Fatalf("SpotifyInitialVolume = %d", cfg.SpotifyInitialVolume)
	}
	if cfg.DataDir != "/data" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("LogLevel = %v", cfg.LogLevel)
	}
	if cfg.IdleLeaveTimeout != 2*time.Minute {
		t.Fatalf("IdleLeaveTimeout = %v, want 2m", cfg.IdleLeaveTimeout)
	}
	if cfg.YouTubeBackend != "ytdlp" {
		t.Fatalf("YouTubeBackend = %q, want ytdlp", cfg.YouTubeBackend)
	}
	if cfg.YouTubeChromeIdleTimeout != 5*time.Minute {
		t.Fatalf("YouTubeChromeIdleTimeout = %v, want 5m", cfg.YouTubeChromeIdleTimeout)
	}
	if cfg.PublicBaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("PublicBaseURL = %q, want http://127.0.0.1:8080", cfg.PublicBaseURL)
	}
}

func TestLoadFromLookup_MissingRequiredVars(t *testing.T) {
	required := []string{"DISCORD_TOKEN", "SPOTIFY_CLIENT_ID", "SPOTIFY_CLIENT_SECRET", "SPOTIFY_REDIRECT_URI"}
	for _, key := range required {
		t.Run("missing_"+key, func(t *testing.T) {
			env := baseValidEnv()
			delete(env, key)
			if _, err := LoadFromLookup(mapLookup(env)); err == nil {
				t.Fatalf("expected error when %s is missing", key)
			}
		})
	}
}

func TestLoadFromLookup_GuildFallbackAndDedup(t *testing.T) {
	env := baseValidEnv()
	env["GUILD_ID"] = "111111111111111111"
	cfg, err := LoadFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.GuildIDs) != 1 || cfg.GuildIDs[0] != snowflake.ID(111111111111111111) {
		t.Fatalf("unexpected GuildIDs: %v", cfg.GuildIDs)
	}

	env["GUILD_IDS"] = " 111 , 222 , 111 "
	env["GUILD_ID"] = "333"
	cfg, err = LoadFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.GuildIDs) != 2 || cfg.GuildIDs[0] != snowflake.ID(111) || cfg.GuildIDs[1] != snowflake.ID(222) {
		t.Fatalf("expected GUILD_IDS to override GUILD_ID and dedup, got %v", cfg.GuildIDs)
	}
}

func TestLoadFromLookup_AllowListsAndSettings(t *testing.T) {
	env := baseValidEnv()
	env["ALLOWED_USER_IDS"] = "10, 20"
	env["ALLOWED_ROLE_IDS"] = "30, 40"
	env["SPOTIFY_DEVICE_NAME"] = "Living Room Bot"
	env["SPOTIFY_INITIAL_VOLUME"] = "45"
	env["SPOTIFY_OAUTH_LISTEN_ADDR"] = "127.0.0.1:9090"
	env["CHROME_BIN"] = "/opt/chrome/chrome"
	env["CHROME_DISPLAY"] = ":42"
	env["DATA_DIR"] = "./state"
	env["LOG_LEVEL"] = "debug"
	// Legacy env vars from go-librespot should be harmlessly ignored.
	env["SPOTIFY_DEVICE_TYPE"] = "speaker"
	env["SPOTIFY_BITRATE"] = "160"
	env["AUDIO_PIPE_DIR"] = "/tmp"

	cfg, err := LoadFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := cfg.AllowedUserIDs[snowflake.ID(20)]; !ok || len(cfg.AllowedUserIDs) != 2 {
		t.Fatalf("unexpected AllowedUserIDs: %v", cfg.AllowedUserIDs)
	}
	if _, ok := cfg.AllowedRoleIDs[snowflake.ID(30)]; !ok || len(cfg.AllowedRoleIDs) != 2 {
		t.Fatalf("unexpected AllowedRoleIDs: %v", cfg.AllowedRoleIDs)
	}
	if cfg.SpotifyDeviceName != "Living Room Bot" || cfg.SpotifyInitialVolume != 45 {
		t.Fatalf("unexpected device/volume: %q/%d", cfg.SpotifyDeviceName, cfg.SpotifyInitialVolume)
	}
	if cfg.SpotifyOAuthListenAddr != "127.0.0.1:9090" || cfg.ChromeBin != "/opt/chrome/chrome" || cfg.ChromeDisplay != ":42" {
		t.Fatalf("unexpected oauth/chrome settings: %+v", cfg)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("unexpected log level: %v", cfg.LogLevel)
	}
}

func TestLoadFromLookup_RedirectURIValidation(t *testing.T) {
	accepted := []string{
		"http://127.0.0.1:8080/callback",
		"http://[::1]:8080/callback",
		"https://bot.example.com/callback",
		"https://localhost:5000/callback",
	}
	for _, uri := range accepted {
		t.Run("accept_"+uri, func(t *testing.T) {
			env := baseValidEnv()
			env["SPOTIFY_REDIRECT_URI"] = uri
			if _, err := LoadFromLookup(mapLookup(env)); err != nil {
				t.Fatalf("expected %q to be accepted, got error: %v", uri, err)
			}
		})
	}

	rejected := []string{
		"http://localhost:8080/callback",
		"http://LOCALHOST/callback",
		"http://example.com/callback",
		"http://127.0.0.1:8080",
		"ftp://127.0.0.1:8080/callback",
		"not-a-url",
	}
	for _, uri := range rejected {
		t.Run("reject_"+uri, func(t *testing.T) {
			env := baseValidEnv()
			env["SPOTIFY_REDIRECT_URI"] = uri
			if _, err := LoadFromLookup(mapLookup(env)); err == nil {
				t.Fatalf("expected %q to be rejected", uri)
			}
		})
	}
}

func TestLoadFromLookup_ValidationErrors(t *testing.T) {
	withEnv := func(k, v string) map[string]string {
		env := baseValidEnv()
		env[k] = v
		return env
	}
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"invalid guild id", withEnv("GUILD_IDS", "not-a-snowflake")},
		{"invalid user id", withEnv("ALLOWED_USER_IDS", "abc")},
		{"invalid role id", withEnv("ALLOWED_ROLE_IDS", "xyz")},
		{"volume negative", withEnv("SPOTIFY_INITIAL_VOLUME", "-1")},
		{"volume over 100", withEnv("SPOTIFY_INITIAL_VOLUME", "101")},
		{"bad log level", withEnv("LOG_LEVEL", "verbose")},
		{"idle timeout negative", withEnv("IDLE_LEAVE_TIMEOUT", "-1m")},
		{"idle timeout negative seconds", withEnv("IDLE_LEAVE_TIMEOUT", "-5s")},
		{"idle timeout invalid", withEnv("IDLE_LEAVE_TIMEOUT", "not-a-duration")},
		{"idle timeout missing unit", withEnv("IDLE_LEAVE_TIMEOUT", "120")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFromLookup(mapLookup(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadFromLookup_IdleLeaveTimeout(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"custom minutes", "5m", 5 * time.Minute},
		{"custom seconds", "90s", 90 * time.Second},
		{"disabled zero", "0", 0},
		{"disabled zero seconds", "0s", 0},
		{"trimmed whitespace", " 3m30s ", 3*time.Minute + 30*time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := baseValidEnv()
			env["IDLE_LEAVE_TIMEOUT"] = tc.raw
			cfg, err := LoadFromLookup(mapLookup(env))
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if cfg.IdleLeaveTimeout != tc.want {
				t.Fatalf("IdleLeaveTimeout = %v, want %v", cfg.IdleLeaveTimeout, tc.want)
			}
		})
	}
}

func TestLoadFromLookup_YouTubeSettings(t *testing.T) {
	backends := []struct {
		raw  string
		want string
	}{
		{"ytdlp", "ytdlp"},
		{"YT-DLP", "ytdlp"},
		{"browser", "browser"},
		{"chrome", "browser"},
		{"auto", "auto"},
	}
	for _, tc := range backends {
		t.Run("backend_"+tc.raw, func(t *testing.T) {
			env := baseValidEnv()
			env["YOUTUBE_BACKEND"] = tc.raw
			cfg, err := LoadFromLookup(mapLookup(env))
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if cfg.YouTubeBackend != tc.want {
				t.Fatalf("YouTubeBackend = %q, want %q", cfg.YouTubeBackend, tc.want)
			}
		})
	}

	t.Run("invalid backend", func(t *testing.T) {
		env := baseValidEnv()
		env["YOUTUBE_BACKEND"] = "selenium"
		if _, err := LoadFromLookup(mapLookup(env)); err == nil {
			t.Fatalf("expected error for invalid YOUTUBE_BACKEND")
		}
	})

	t.Run("chrome idle timeout", func(t *testing.T) {
		env := baseValidEnv()
		env["YOUTUBE_CHROME_IDLE_TIMEOUT"] = "0"
		cfg, err := LoadFromLookup(mapLookup(env))
		if err != nil || cfg.YouTubeChromeIdleTimeout != 0 {
			t.Fatalf("got (%v, %v), want (0, nil)", cfg, err)
		}

		env["YOUTUBE_CHROME_IDLE_TIMEOUT"] = "10m"
		cfg, err = LoadFromLookup(mapLookup(env))
		if err != nil || cfg.YouTubeChromeIdleTimeout != 10*time.Minute {
			t.Fatalf("got (%v, %v), want (10m, nil)", cfg, err)
		}

		env["YOUTUBE_CHROME_IDLE_TIMEOUT"] = "-5s"
		if _, err := LoadFromLookup(mapLookup(env)); err == nil {
			t.Fatalf("expected error for negative YOUTUBE_CHROME_IDLE_TIMEOUT")
		}
	})

	t.Run("public base url", func(t *testing.T) {
		env := baseValidEnv()
		env["PUBLIC_BASE_URL"] = "https://music.example.com/"
		cfg, err := LoadFromLookup(mapLookup(env))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.PublicBaseURL != "https://music.example.com" {
			t.Fatalf("PublicBaseURL = %q, want https://music.example.com", cfg.PublicBaseURL)
		}

		env["PUBLIC_BASE_URL"] = "http://music.example.com"
		if _, err := LoadFromLookup(mapLookup(env)); err == nil {
			t.Fatalf("expected non-loopback http PUBLIC_BASE_URL to be rejected")
		}
	})
}

