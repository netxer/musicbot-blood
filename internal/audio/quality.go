package audio

import (
	"fmt"
	"strings"
)

const (
	MinOpusBitrate     = 64000
	MaxOpusBitrate     = 510000
	DefaultOpusBitrate = MaxOpusBitrate
)

// QualityPreset represents a named Discord Opus encoder bitrate option.
type QualityPreset struct {
	Key     string
	Label   string
	Bitrate int
}

// QualityPresets lists supported /quality choices from highest to lowest bitrate.
var QualityPresets = []QualityPreset{
	{Key: "max", Label: "Max (510 kbps)", Bitrate: 510000},
	{Key: "ultra", Label: "Ultra (384 kbps)", Bitrate: 384000},
	{Key: "very_high", Label: "Very High (256 kbps)", Bitrate: 256000},
	{Key: "high", Label: "High (128 kbps)", Bitrate: 128000},
	{Key: "standard", Label: "Standard (96 kbps)", Bitrate: 96000},
	{Key: "low", Label: "Low (64 kbps)", Bitrate: 64000},
}

// ParseQualityPreset resolves a preset key (case-insensitive) into a QualityPreset.
func ParseQualityPreset(raw string) (QualityPreset, bool) {
	key := strings.ToLower(strings.TrimSpace(raw))
	for _, p := range QualityPresets {
		if p.Key == key {
			return p, true
		}
	}
	return QualityPreset{}, false
}

// QualityLabel returns a human-readable label for bitrate (bps).
func QualityLabel(bitrate int) string {
	for _, p := range QualityPresets {
		if p.Bitrate == bitrate {
			return p.Label
		}
	}
	return fmt.Sprintf("%d kbps", bitrate/1000)
}
