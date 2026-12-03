//go:build windows

package media

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// YouTubeBrowserConfig configures the headless Chrome YouTube player.
type YouTubeBrowserConfig struct {
	ChromeBin     string
	ChromeDisplay string
	IdleTimeout   time.Duration
	CookieLookup  CookieLookup
	Log           *slog.Logger
}

// YouTubeBrowserPlayer is unsupported on Windows (intended for the Linux Docker container).
type YouTubeBrowserPlayer struct {
	cfg YouTubeBrowserConfig
}

func NewYouTubeBrowserPlayer(cfg YouTubeBrowserConfig) *YouTubeBrowserPlayer {
	return &YouTubeBrowserPlayer{cfg: cfg}
}

func (p *YouTubeBrowserPlayer) Start(
	_ context.Context,
	_ string,
	_ string,
	_ int,
	_ func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return nil, fmt.Errorf("headless Chrome YouTube playback is only supported in the Linux container")
}

func (p *YouTubeBrowserPlayer) StartWithOptions(
	_ context.Context,
	_ StartOptions,
	_ func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return nil, fmt.Errorf("headless Chrome YouTube playback is only supported in the Linux container")
}

func (p *YouTubeBrowserPlayer) ClearUserCookies(string) {}
func (p *YouTubeBrowserPlayer) CloseSink(string)        {}
func (p *YouTubeBrowserPlayer) Close() error            { return nil }
