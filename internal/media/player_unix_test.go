//go:build !windows

package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeUnixScript(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

func TestPulsePlayerDirectStreamSuccessAndPositionOffset(t *testing.T) {
	pcmPath := filepath.Join(t.TempDir(), "pcm.bin")
	if err := os.WriteFile(pcmPath, make([]byte, PCMFrameBytes48kFloat32*5), 0o600); err != nil {
		t.Fatalf("write pcm fixture: %v", err)
	}

	ytMarker := filepath.Join(t.TempDir(), "yt-called")
	player := &PulsePlayer{
		PacatBin:  writeUnixScript(t, "pacat", "cat >/dev/null"),
		FFmpegBin: writeUnixScript(t, "ffmpeg", fmt.Sprintf("cat %q", pcmPath)),
		YtDlpBin:  writeUnixScript(t, "yt-dlp", fmt.Sprintf("touch %q; exit 1", ytMarker)),
	}

	doneCh := make(chan struct{})
	var (
		gotEOF bool
		gotErr error
	)
	handle, err := player.StartWithOptions(context.Background(), StartOptions{
		SinkName:          "test_sink",
		Source:            SourceSoundCloud,
		TrackURL:          "https://soundcloud.com/artist/track-one",
		StreamURL:         "https://cf-media.sndcdn.com/track-one.mp3",
		HTTPHeaders:       map[string]string{"User-Agent": "TestUA"},
		StartPosMs:        12000,
		InitialVolume:     100,
		NormalizeLoudness: true,
	}, func(naturalEOF bool, playErr error) {
		gotEOF = naturalEOF
		gotErr = playErr
		close(doneCh)
	})
	if err != nil {
		t.Fatalf("StartWithOptions error: %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		handle.Stop()
		t.Fatalf("timed out waiting for direct playback to finish")
	}
	<-handle.Done()

	if !gotEOF || gotErr != nil {
		t.Fatalf("onFinish got (eof=%v, err=%v), want (true, nil)", gotEOF, gotErr)
	}
	if got := handle.PositionMs(); got != 12100 {
		t.Fatalf("PositionMs() = %d, want 12100", got)
	}
	if _, err := os.Stat(ytMarker); err == nil {
		t.Fatalf("yt-dlp should not have been invoked when direct stream succeeded")
	}
}

func TestPulsePlayerDirectStreamFallbackToYtDlp(t *testing.T) {
	pcmPath := filepath.Join(t.TempDir(), "pcm.bin")
	if err := os.WriteFile(pcmPath, make([]byte, PCMFrameBytes48kFloat32*3), 0o600); err != nil {
		t.Fatalf("write pcm fixture: %v", err)
	}

	// Direct invocation fails with 403 and zero stdout bytes; pipe invocation (-i pipe:0) copies stdin to stdout.
	ffScript := `
case "$*" in
  *"pipe:0"*)
    cat
    exit 0
    ;;
  *)
    echo "HTTP error 403 Forbidden" >&2
    exit 1
    ;;
esac
`
	player := &PulsePlayer{
		PacatBin:  writeUnixScript(t, "pacat", "cat >/dev/null"),
		FFmpegBin: writeUnixScript(t, "ffmpeg", ffScript),
		YtDlpBin:  writeUnixScript(t, "yt-dlp", fmt.Sprintf("cat %q", pcmPath)),
	}

	doneCh := make(chan struct{})
	var (
		gotEOF bool
		gotErr error
	)
	handle, err := player.StartWithOptions(context.Background(), StartOptions{
		SinkName:          "test_sink",
		Source:            SourceSoundCloud,
		TrackURL:          "https://soundcloud.com/artist/track-two",
		StreamURL:         "https://cf-media.sndcdn.com/expired.mp3",
		StartPosMs:        5000,
		InitialVolume:     50,
		NormalizeLoudness: true,
	}, func(naturalEOF bool, playErr error) {
		gotEOF = naturalEOF
		gotErr = playErr
		close(doneCh)
	})
	if err != nil {
		t.Fatalf("StartWithOptions error: %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		handle.Stop()
		t.Fatalf("timed out waiting for fallback playback to finish")
	}
	<-handle.Done()

	if !gotEOF || gotErr != nil {
		t.Fatalf("fallback onFinish got (eof=%v, err=%v), want (true, nil)", gotEOF, gotErr)
	}
	if got := handle.PositionMs(); got != 5060 {
		t.Fatalf("PositionMs() = %d, want 5060", got)
	}
}

func TestPulsePlayerStopSuppressesOnFinish(t *testing.T) {
	player := &PulsePlayer{
		PacatBin:  writeUnixScript(t, "pacat", "cat >/dev/null"),
		FFmpegBin: writeUnixScript(t, "ffmpeg", "sleep 10"),
		YtDlpBin:  writeUnixScript(t, "yt-dlp", "sleep 10"),
	}

	var finished atomic.Bool
	handle, err := player.StartWithOptions(context.Background(), StartOptions{
		SinkName:      "test_sink",
		Source:        SourceSoundCloud,
		TrackURL:      "https://soundcloud.com/artist/track-three",
		StreamURL:     "https://cf-media.sndcdn.com/track-three.mp3",
		StartPosMs:    1000,
		InitialVolume: 100,
	}, func(bool, error) {
		finished.Store(true)
	})
	if err != nil {
		t.Fatalf("StartWithOptions error: %v", err)
	}

	handle.Stop()
	if finished.Load() {
		t.Fatalf("onFinish should not be called after Stop()")
	}
}

func TestPulsePlayerUnixRejectsYouTubeBeforeStartingProcesses(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pacat-called")
	player := &PulsePlayer{
		PacatBin: writeUnixScript(t, "pacat", fmt.Sprintf("touch %q; cat >/dev/null", marker)),
	}
	if _, err := player.StartWithOptions(context.Background(), StartOptions{
		SinkName: "test_sink",
		Source:   SourceYouTube,
		TrackURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
	}, nil); err == nil || !strings.Contains(err.Error(), "YouTube audio streaming is disabled") {
		t.Fatalf("expected YouTube disabled error, got: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("pacat should not be spawned when YouTube is rejected")
	}
}
