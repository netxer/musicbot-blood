//go:build windows

package spotify

import (
	"context"
	"fmt"
	"log/slog"

	"musicbot/internal/config"
)

// Service is unsupported on Windows because pipe audio output requires POSIX FIFOs and CGO libopus/libvorbis.
type Service struct{}

// NewService returns a descriptive error on Windows hosts.
func NewService(_ *config.Config, _ *slog.Logger) (*Service, error) {
	return nil, fmt.Errorf("embedded Spotify Connect pipe daemon requires Linux/Unix (run via Docker)")
}

func (s *Service) Run(context.Context) error                  { return nil }
func (s *Service) Close() error                               { return nil }
func (s *Service) DeviceName() string                         { return "" }
func (s *Service) AuthPrompt() *AuthPrompt                    { return nil }
func (s *Service) Status(context.Context) (*Status, error)    { return nil, fmt.Errorf("unsupported on Windows") }
func (s *Service) Pause(context.Context) error                { return nil }
func (s *Service) Resume(context.Context) error               { return nil }
func (s *Service) SetVolume(context.Context, int) error       { return fmt.Errorf("unsupported on Windows") }
