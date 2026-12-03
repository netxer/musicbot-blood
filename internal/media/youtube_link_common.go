package media

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"
)

const (
	defaultYouTubeLinkTTL     = 5 * time.Minute
	maxConcurrentYouTubeLinks = 2
	ytLinkViewportWidth       = 1280
	ytLinkViewportHeight      = 720
	ytLoginStartURL           = "https://accounts.google.com/ServiceLogin?service=youtube&continue=https%3A%2F%2Fwww.youtube.com%2F"
)

// YouTubeLinkConfig configures the interactive /ytlink CDP browser login manager.
type YouTubeLinkConfig struct {
	ChromeBin     string
	ChromeDisplay string
	PublicBaseURL string
	DeviceName    string
	LinkTTL       time.Duration
	Store         YouTubeCookieStore
	OnUnlink      func(discordUserID string)
	Log           *slog.Logger
}

// YouTubeLinkSession represents an active single-use /ytlink login session.
type YouTubeLinkSession struct {
	URL       string
	ExpiresAt time.Time
	Done      <-chan struct{}
	Result    func() (accountLabel string, err error)
}

// ImportCookiesFile parses a Netscape cookies.txt upload in memory, validates that it contains
// authenticated YouTube session cookies, and saves it into SQLite tied to discordUserID.
func ImportYouTubeCookiesReader(ctx context.Context, store YouTubeCookieStore, discordUserID string, r io.Reader) (int, error) {
	if store == nil {
		return 0, fmt.Errorf("YouTube cookie storage is unavailable")
	}
	if discordUserID == "" {
		return 0, fmt.Errorf("discord user ID is required")
	}
	cookies, err := ParseNetscapeCookies(r)
	if err != nil {
		return 0, err
	}
	if !HasAuthenticatedYouTubeSession(cookies) {
		return 0, fmt.Errorf("cookies file does not contain an authenticated YouTube session (missing SID/SAPISID cookies)")
	}
	if err := store.SaveUserYouTubeCookies(ctx, discordUserID, "Imported Cookies", cookies, time.Now().UTC()); err != nil {
		return 0, err
	}
	return len(cookies), nil
}
