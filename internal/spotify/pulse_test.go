//go:build !windows

package spotify

import (
	"slices"
	"testing"
)

func TestSelectSpotifySinkInputs(t *testing.T) {
	sample := `
Sink Input #10
	Sink: 3
	Properties:
		application.name = "Google Chrome"
		application.process.id = "1001"
		musicbot.role = "spotify"

Sink Input #11
	Sink: 3
	Properties:
		application.name = "Google Chrome"
		application.process.id = "2002"
		musicbot.role = "external"

Sink Input #12
	Sink: 3
	Properties:
		application.name = "musicbot-ext"
		application.process.id = "3003"

Sink Input #13
	Sink: 4
	Properties:
		application.name = "Google Chrome"
		application.process.id = "4004"
		musicbot.role = "spotify"

Sink Input #14
	Sink: 3
	Properties:
		application.name = "Google Chrome"
		application.process.id = "1002"
`

	got := selectSpotifySinkInputs(sample, "3", 1000, func(procPID, targetPGID int) bool {
		return procPID == 1002 && targetPGID == 1000
	})
	want := []string{"10", "14"}
	if !slices.Equal(got, want) {
		t.Fatalf("selectSpotifySinkInputs = %v, want %v", got, want)
	}

	// Input #14 is NOT muted when it belongs to another process group.
	got2 := selectSpotifySinkInputs(sample, "3", 1000, func(procPID, targetPGID int) bool {
		return false
	})
	want2 := []string{"10"}
	if !slices.Equal(got2, want2) {
		t.Fatalf("selectSpotifySinkInputs (non-matching pgid) = %v, want %v", got2, want2)
	}
}
