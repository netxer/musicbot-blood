package media

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFormatFFmpegHeaders(t *testing.T) {
	if got := formatFFmpegHeaders(nil); got != "" {
		t.Fatalf("nil headers = %q, want empty", got)
	}
	if got := formatFFmpegHeaders(map[string]string{}); got != "" {
		t.Fatalf("empty headers = %q, want empty", got)
	}
	if got := formatFFmpegHeaders(map[string]string{"   ": "ignored"}); got != "" {
		t.Fatalf("blank-key headers = %q, want empty", got)
	}

	got := formatFFmpegHeaders(map[string]string{
		"User-Agent": "Mozilla/5.0\r\nInjected: bad",
		"Accept":     "*/*",
		"Referer":    "https://soundcloud.com/",
	})
	want := "Accept: */*\r\nReferer: https://soundcloud.com/\r\nUser-Agent: Mozilla/5.0Injected: bad\r\n"
	if got != want {
		t.Fatalf("formatFFmpegHeaders = %q, want %q", got, want)
	}
}

func TestBuildDirectFFmpegArgs(t *testing.T) {
	t.Run("full options with headers, seek before -i, and loudnorm", func(t *testing.T) {
		opts := StartOptions{
			SinkName:  "guild_sink",
			TrackURL:  "https://soundcloud.com/artist/track-name",
			StreamURL: "https://cf-media.sndcdn.com/track-128.mp3",
			HTTPHeaders: map[string]string{
				"User-Agent": "Mozilla/5.0",
				"Accept":     "*/*",
			},
			StartPosMs:        42500,
			InitialVolume:     80,
			NormalizeLoudness: true,
		}
		args := buildDirectFFmpegArgs(opts)

		want := []string{
			"-hide_banner",
			"-loglevel", "error",
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "5",
			"-headers", "Accept: */*\r\nUser-Agent: Mozilla/5.0\r\n",
			"-ss", "42.500",
			"-i", "https://cf-media.sndcdn.com/track-128.mp3",
			"-vn", "-sn", "-dn",
			"-af", "loudnorm=I=-14:TP=-1.5:LRA=11",
			"-f", "f32le",
			"-acodec", "pcm_f32le",
			"-ar", "48000",
			"-ac", "2",
			"pipe:1",
		}
		if !slices.Equal(args, want) {
			t.Fatalf("buildDirectFFmpegArgs =\n%#v\nwant:\n%#v", args, want)
		}

		ssIdx := slices.Index(args, "-ss")
		hdrIdx := slices.Index(args, "-headers")
		iIdx := slices.Index(args, "-i")
		afIdx := slices.Index(args, "-af")
		if !(hdrIdx >= 0 && hdrIdx < iIdx && ssIdx >= 0 && ssIdx < iIdx && afIdx > iIdx) {
			t.Fatalf("unexpected flag ordering: hdr=%d ss=%d i=%d af=%d", hdrIdx, ssIdx, iIdx, afIdx)
		}
	})

	t.Run("minimal options without headers, seek, or loudnorm", func(t *testing.T) {
		opts := StartOptions{
			StreamURL:         "https://cf-media.sndcdn.com/track.mp3",
			StartPosMs:        -500,
			NormalizeLoudness: false,
		}
		args := buildDirectFFmpegArgs(opts)
		for _, forbidden := range []string{"-headers", "-ss", "-af"} {
			if slices.Contains(args, forbidden) {
				t.Fatalf("unexpected flag %q in args: %#v", forbidden, args)
			}
		}
		if !slices.Contains(args, "-reconnect") || !slices.Contains(args, "https://cf-media.sndcdn.com/track.mp3") {
			t.Fatalf("missing reconnect or stream URL in args: %#v", args)
		}
	})
}

func TestBuildPipeFFmpegArgs(t *testing.T) {
	t.Run("with seek after -i pipe:0 and loudnorm", func(t *testing.T) {
		opts := StartOptions{
			TrackURL:          "https://soundcloud.com/artist/track-name",
			StartPosMs:        90250,
			NormalizeLoudness: true,
		}
		args := buildPipeFFmpegArgs(opts)
		want := []string{
			"-hide_banner",
			"-loglevel", "error",
			"-i", "pipe:0",
			"-ss", "90.250",
			"-vn", "-sn", "-dn",
			"-af", "loudnorm=I=-14:TP=-1.5:LRA=11",
			"-f", "f32le",
			"-acodec", "pcm_f32le",
			"-ar", "48000",
			"-ac", "2",
			"pipe:1",
		}
		if !slices.Equal(args, want) {
			t.Fatalf("buildPipeFFmpegArgs =\n%#v\nwant:\n%#v", args, want)
		}
	})

	t.Run("without seek and without loudnorm", func(t *testing.T) {
		args := buildPipeFFmpegArgs(StartOptions{
			TrackURL:          "https://soundcloud.com/a/b",
			StartPosMs:        0,
			NormalizeLoudness: false,
		})
		for _, forbidden := range []string{"-ss", "-af"} {
			if slices.Contains(args, forbidden) {
				t.Fatalf("unexpected flag %q in pipe args: %#v", forbidden, args)
			}
		}
	})
}

func TestBuildYtDlpStreamArgs(t *testing.T) {
	argsNoCookies := buildYtDlpStreamArgs("", "https://soundcloud.com/artist/track")
	wantNoCookies := []string{
		"--no-playlist",
		"--no-warnings",
		"-f", "bestaudio/best",
		"-o", "-",
		"https://soundcloud.com/artist/track",
	}
	if !slices.Equal(argsNoCookies, wantNoCookies) {
		t.Fatalf("got %#v, want %#v", argsNoCookies, wantNoCookies)
	}

	dir := t.TempDir()
	// Directories must not be passed as --cookies.
	if slices.Contains(buildYtDlpStreamArgs(dir, "https://soundcloud.com/artist/track"), "--cookies") {
		t.Fatalf("directory should not be passed as --cookies")
	}

	cookieFile := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(cookieFile, []byte("# Netscape HTTP Cookie File\n"), 0o600); err != nil {
		t.Fatalf("write cookies file: %v", err)
	}
	argsWithCookies := buildYtDlpStreamArgs(cookieFile, "https://soundcloud.com/artist/track")
	if len(argsWithCookies) < 2 || argsWithCookies[0] != "--cookies" || argsWithCookies[1] != cookieFile {
		t.Fatalf("expected --cookies %q prefix, got %#v", cookieFile, argsWithCookies)
	}
}

func TestPulsePlayerRejectsYouTube(t *testing.T) {
	p := NewPulsePlayer("", nil)
	cases := []StartOptions{
		{SinkName: "guild_sink", Source: SourceYouTube, TrackURL: "https://soundcloud.com/artist/track"},
		{SinkName: "guild_sink", Source: SourceSoundCloud, TrackURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		{SinkName: "guild_sink", TrackURL: "https://youtu.be/dQw4w9WgXcQ"},
		{SinkName: "guild_sink", TrackURL: "https://music.youtube.com/watch?v=dQw4w9WgXcQ"},
	}
	for _, opts := range cases {
		if _, err := p.StartWithOptions(context.Background(), opts, nil); err == nil || !strings.Contains(err.Error(), "YouTube audio streaming is disabled") {
			t.Fatalf("StartWithOptions(%+v) error = %v, want YouTube disabled error", opts, err)
		}
	}
}

func TestCalcPositionMs(t *testing.T) {
	tests := []struct {
		name       string
		startPosMs int64
		bytesTotal int64
		wantMs     int64
	}{
		{name: "zero start and zero bytes", startPosMs: 0, bytesTotal: 0, wantMs: 0},
		{name: "one 20ms frame from start", startPosMs: 0, bytesTotal: PCMFrameBytes48kFloat32, wantMs: 20},
		{name: "one second from start", startPosMs: 0, bytesTotal: PCMBytesPerSecond48kFloat32, wantMs: 1000},
		{name: "seek offset before first byte", startPosMs: 45000, bytesTotal: 0, wantMs: 45000},
		{name: "seek offset plus streamed audio", startPosMs: 45000, bytesTotal: 12*PCMBytesPerSecond48kFloat32 + 5*PCMFrameBytes48kFloat32, wantMs: 57100},
		{name: "negative start clamped to zero", startPosMs: -1000, bytesTotal: PCMBytesPerSecond48kFloat32, wantMs: 1000},
		{name: "negative bytes ignored", startPosMs: 15000, bytesTotal: -7680, wantMs: 15000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := calcPositionMs(tc.startPosMs, tc.bytesTotal); got != tc.wantMs {
				t.Fatalf("calcPositionMs(%d, %d) = %d, want %d", tc.startPosMs, tc.bytesTotal, got, tc.wantMs)
			}
		})
	}
}

func TestPlaybackHandleNilSafetyAndPosition(t *testing.T) {
	var nilHandle *PlaybackHandle
	nilHandle.SetVolume(50)
	nilHandle.Stop()
	if got := nilHandle.PositionMs(); got != 0 {
		t.Fatalf("nil handle PositionMs() = %d, want 0", got)
	}
	if nilHandle.Done() != nil {
		t.Fatalf("nil handle Done() should be nil")
	}

	// Zero-value handle (nil cancel & nil done) must be safe for Stop/PositionMs/SetVolume.
	h := &PlaybackHandle{}
	h.SetVolume(150)
	h.SetVolume(-10)
	h.posMs.Store(calcPositionMs(30000, 2*PCMBytesPerSecond48kFloat32))
	if got := h.PositionMs(); got != 32000 {
		t.Fatalf("PositionMs() = %d, want 32000", got)
	}
	h.Stop()
	h.Stop()
}
