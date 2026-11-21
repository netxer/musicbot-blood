//go:build !windows

package audio

import (
	"fmt"

	"gopkg.in/hraban/opus.v2"
)

func newOpusEncoder() (FrameEncoder, error) {
	enc, err := opus.NewEncoder(OutputSampleRate, Channels, opus.AppAudio)
	if err != nil {
		return nil, fmt.Errorf("init opus encoder: %w", err)
	}
	if err := enc.SetBitrate(128000); err != nil {
		return nil, fmt.Errorf("set opus bitrate: %w", err)
	}
	if err := enc.SetInBandFEC(true); err != nil {
		return nil, fmt.Errorf("set opus in-band FEC: %w", err)
	}
	return enc, nil
}
