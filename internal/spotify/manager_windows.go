//go:build windows

package spotify

import (
	"context"
	"fmt"
	"log/slog"

	"musicbot/internal/config"
)

type windowsManager struct {
	cfg *config.Config
}

// NewManager creates a per-user Spotify Manager stub on Windows (filesystem LinkStatus/Unlink work;
// live Spotify Connect pipe streaming requires Linux/Docker).
func NewManager(cfg *config.Config, _ *slog.Logger) Manager {
	return &windowsManager{cfg: cfg}
}

func (m *windowsManager) LinkStatus(userID string) (LinkStatus, error) {
	return readLinkStatusFromDisk(m.cfg.DataDir, userID)
}

func (m *windowsManager) StartLink(context.Context, string) (*LinkResult, error) {
	return nil, fmt.Errorf("Spotify Connect linking requires Linux/Unix (run via Docker)")
}

func (m *windowsManager) Unlink(userID string) error {
	return deleteUserData(m.cfg.DataDir, userID)
}

func (m *windowsManager) StartSession(context.Context, string, string) (Session, error) {
	return nil, fmt.Errorf("embedded Spotify Connect pipe daemon requires Linux/Unix (run via Docker)")
}

func (m *windowsManager) Close() error {
	return nil
}
