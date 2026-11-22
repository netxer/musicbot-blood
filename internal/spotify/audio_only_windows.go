//go:build windows

package spotify

import (
	"context"
	"fmt"
)

var _ AudioOnlyManager = (*windowsManager)(nil)

// StartAudioOnlySession returns an error on Windows because PulseAudio + libopus streaming requires Linux/Unix.
func (m *windowsManager) StartAudioOnlySession(context.Context, string) (Session, error) {
	return nil, fmt.Errorf("audio-only PulseAudio session requires Linux/Unix (run via Docker)")
}
