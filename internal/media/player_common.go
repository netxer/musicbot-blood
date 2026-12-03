package media

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

const (
	// PCMBytesPerSecond48kFloat32 is stereo 48 kHz float32le PCM throughput in bytes/second.
	PCMBytesPerSecond48kFloat32 = 48000 * 2 * 4

	// LoudnessFilter is the single-pass EBU R128 loudness normalization filter applied by ffmpeg.
	LoudnessFilter = "loudnorm=I=-14:TP=-1.5:LRA=11"
)

// StartOptions configures external audio playback into a PulseAudio sink.
type StartOptions struct {
	Source            Source
	GuildID           string
	SinkName          string
	TrackURL          string
	StreamURL         string
	HTTPHeaders       map[string]string
	CookieUserIDs     []string
	StartPosMs        int64
	InitialVolume     int
	NormalizeLoudness bool
	OnDuration        func(durationMs int64)
}

// formatFFmpegHeaders serializes HTTP headers into deterministic CRLF-delimited lines
// suitable for ffmpeg's -headers option.
func formatFFmpegHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	cleaned := make(map[string]string, len(headers))
	keys := make([]string, 0, len(headers))
	for k, v := range headers {
		ck := sanitizeHeaderToken(k)
		if ck == "" {
			continue
		}
		if _, exists := cleaned[ck]; !exists {
			keys = append(keys, ck)
		}
		cleaned[ck] = sanitizeHeaderToken(v)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(cleaned[k])
		b.WriteString("\r\n")
	}
	return b.String()
}

func sanitizeHeaderToken(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.TrimSpace(s)
}

func formatFFmpegSeekSeconds(startPosMs int64) string {
	if startPosMs <= 0 {
		return ""
	}
	return fmt.Sprintf("%.3f", float64(startPosMs)/1000.0)
}

// buildDirectFFmpegArgs constructs ffmpeg arguments for direct HTTP(S) stream playback
// with HTTP reconnects, optional headers, fast input seek (-ss before -i), and optional loudnorm.
func buildDirectFFmpegArgs(opts StartOptions) []string {
	args := make([]string, 0, 28)
	args = append(args,
		"-hide_banner",
		"-loglevel", "error",
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
	)
	if hdr := formatFFmpegHeaders(opts.HTTPHeaders); hdr != "" {
		args = append(args, "-headers", hdr)
	}
	if ss := formatFFmpegSeekSeconds(opts.StartPosMs); ss != "" {
		args = append(args, "-ss", ss)
	}
	args = append(args,
		"-i", strings.TrimSpace(opts.StreamURL),
		"-vn", "-sn", "-dn",
	)
	if opts.NormalizeLoudness {
		args = append(args, "-af", LoudnessFilter)
	}
	args = append(args,
		"-f", "f32le",
		"-acodec", "pcm_f32le",
		"-ar", "48000",
		"-ac", "2",
		"pipe:1",
	)
	return args
}

// buildPipeFFmpegArgs constructs ffmpeg arguments for reading audio from yt-dlp via pipe:0,
// applying output seek (-ss after -i pipe:0) and optional loudnorm.
func buildPipeFFmpegArgs(opts StartOptions) []string {
	args := make([]string, 0, 22)
	args = append(args,
		"-hide_banner",
		"-loglevel", "error",
		"-i", "pipe:0",
	)
	if ss := formatFFmpegSeekSeconds(opts.StartPosMs); ss != "" {
		args = append(args, "-ss", ss)
	}
	args = append(args, "-vn", "-sn", "-dn")
	if opts.NormalizeLoudness {
		args = append(args, "-af", LoudnessFilter)
	}
	args = append(args,
		"-f", "f32le",
		"-acodec", "pcm_f32le",
		"-ar", "48000",
		"-ac", "2",
		"pipe:1",
	)
	return args
}

// buildYtDlpStreamArgs constructs yt-dlp arguments for piping bestaudio/best to stdout.
func buildYtDlpStreamArgs(cookiesPath, trackURL string) []string {
	args := make([]string, 0, 10)
	if cookiesPath != "" {
		if info, err := os.Stat(cookiesPath); err == nil && !info.IsDir() {
			args = append(args, "--cookies", cookiesPath)
		}
	}
	args = append(args,
		"--no-playlist",
		"--no-warnings",
		"-f", "bestaudio/best",
		"-o", "-",
		strings.TrimSpace(trackURL),
	)
	return args
}

// calcPositionMs computes total playback position in milliseconds from an initial seek offset
// and the number of streamed 48 kHz stereo float32le PCM bytes.
func calcPositionMs(startPosMs, bytesTotal int64) int64 {
	if startPosMs < 0 {
		startPosMs = 0
	}
	if bytesTotal <= 0 {
		return startPosMs
	}
	streamedMs := (bytesTotal * 1000) / PCMBytesPerSecond48kFloat32
	return startPosMs + streamedMs
}
