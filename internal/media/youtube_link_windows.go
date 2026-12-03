//go:build windows

package media

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

// YouTubeLinkManager stub on Windows (cookies_file upload & unlink work; live Chrome screencast requires Linux).
type YouTubeLinkManager struct {
	cfg YouTubeLinkConfig
}

func NewYouTubeLinkManager(cfg YouTubeLinkConfig) *YouTubeLinkManager {
	return &YouTubeLinkManager{cfg: cfg}
}

func (m *YouTubeLinkManager) LinkStatus(ctx context.Context, discordUserID string) (bool, string, bool, error) {
	if m.cfg.Store == nil {
		return false, "", false, nil
	}
	linked, label, _, err := m.cfg.Store.UserYouTubeLinkStatus(ctx, discordUserID)
	return linked, label, false, err
}

func (m *YouTubeLinkManager) StartLink(context.Context, string) (*YouTubeLinkSession, error) {
	return nil, fmt.Errorf("interactive YouTube browser login requires Linux/Docker (use /ytlink cookies_file instead)")
}

func (m *YouTubeLinkManager) ImportCookiesFile(ctx context.Context, discordUserID string, r io.Reader) (int, error) {
	return ImportYouTubeCookiesReader(ctx, m.cfg.Store, discordUserID, r)
}

func (m *YouTubeLinkManager) Unlink(ctx context.Context, discordUserID string) error {
	if m.cfg.Store != nil {
		if err := m.cfg.Store.DeleteUserYouTubeCookies(ctx, discordUserID); err != nil {
			return err
		}
	}
	if m.cfg.OnUnlink != nil {
		m.cfg.OnUnlink(discordUserID)
	}
	return nil
}

func (m *YouTubeLinkManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (m *YouTubeLinkManager) Close() error {
	return nil
}
