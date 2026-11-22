//go:build !windows

package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// PlaybackHandle tracks a running YouTube or SoundCloud audio stream targeting a PulseAudio sink.
type PlaybackHandle struct {
	cancel    context.CancelFunc
	done      chan struct{}
	stopOnce  sync.Once
	stopped   atomic.Bool
	volBits   atomic.Uint32
	posMs     atomic.Int64
	startedAt time.Time
}

// SetVolume updates playback gain (0-100%) live in real time.
func (h *PlaybackHandle) SetVolume(percent int) {
	if h == nil {
		return
	}
	p := clampVolumePercent(percent)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
}

// PositionMs returns the estimated elapsed playback position in milliseconds.
func (h *PlaybackHandle) PositionMs() int64 {
	if h == nil {
		return 0
	}
	return h.posMs.Load()
}

// Stop terminates yt-dlp, ffmpeg, and pacat cleanly and waits for the stream goroutine to exit.
func (h *PlaybackHandle) Stop() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		h.stopped.Store(true)
		if h.cancel != nil {
			h.cancel()
		}
	})
	if h.done != nil {
		<-h.done
	}
}

// Done returns a channel closed when playback stops or finishes.
func (h *PlaybackHandle) Done() <-chan struct{} {
	return h.done
}

// PulsePlayer streams YouTube and SoundCloud audio into a guild's PulseAudio null sink.
type PulsePlayer struct {
	YtDlpBin    string
	FFmpegBin   string
	PacatBin    string
	CookiesPath string
	Log         *slog.Logger
}

// NewPulsePlayer creates a PulsePlayer using yt-dlp, ffmpeg, and pacat from PATH.
func NewPulsePlayer(cookiesPath string, log *slog.Logger) *PulsePlayer {
	if log == nil {
		log = slog.Default()
	}
	return &PulsePlayer{
		YtDlpBin:    "yt-dlp",
		FFmpegBin:   "ffmpeg",
		PacatBin:    "pacat",
		CookiesPath: cookiesPath,
		Log:         log,
	}
}

// Start begins streaming trackURL into sinkName at initialVolume (0-100%).
// onFinish is invoked when the stream completes naturally or errors (not when Stop() is called).
func (p *PulsePlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	if strings.TrimSpace(sinkName) == "" {
		return nil, fmt.Errorf("missing PulseAudio sink name")
	}
	if strings.TrimSpace(trackURL) == "" {
		return nil, fmt.Errorf("missing track URL")
	}

	ctx, cancel := context.WithCancel(parentCtx)
	handle := &PlaybackHandle{
		cancel:    cancel,
		done:      make(chan struct{}),
		startedAt: time.Now(),
	}
	handle.SetVolume(initialVolume)

	ytArgs := make([]string, 0, 10)
	if p.CookiesPath != "" {
		if info, err := os.Stat(p.CookiesPath); err == nil && !info.IsDir() {
			ytArgs = append(ytArgs, "--cookies", p.CookiesPath)
		}
	}
	ytArgs = append(ytArgs,
		"--no-playlist",
		"--no-warnings",
		"-f", "bestaudio/best",
		"-o", "-",
		trackURL,
	)

	ytCmd := exec.Command(p.YtDlpBin, ytArgs...)
	ytCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var ytStderr bytes.Buffer
	ytCmd.Stderr = &ytStderr

	ffCmd := exec.Command(
		p.FFmpegBin,
		"-hide_banner",
		"-loglevel", "error",
		"-i", "pipe:0",
		"-vn", "-sn", "-dn",
		"-f", "f32le",
		"-acodec", "pcm_f32le",
		"-ar", "48000",
		"-ac", "2",
		"pipe:1",
	)
	ffCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var ffStderr bytes.Buffer
	ffCmd.Stderr = &ffStderr

	paCmd := exec.Command(
		p.PacatBin,
		"--playback",
		"--raw",
		"--format=float32le",
		"--rate=48000",
		"--channels=2",
		"--latency-msec=120",
		"--process-time-msec=20",
		"--device="+sinkName,
		"--client-name=musicbot-ext",
	)
	paCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var paStderr bytes.Buffer
	paCmd.Stderr = &paStderr

	ytOut, err := ytCmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("yt-dlp stdout pipe: %w", err)
	}
	ffCmd.Stdin = ytOut

	ffOut, err := ffCmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}

	paIn, err := paCmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pacat stdin pipe: %w", err)
	}

	if err := paCmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start pacat: %w", err)
	}
	if err := ffCmd.Start(); err != nil {
		killProcessGroup(paCmd)
		_ = paCmd.Wait()
		cancel()
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	if err := ytCmd.Start(); err != nil {
		killProcessGroup(ffCmd)
		killProcessGroup(paCmd)
		_ = ffCmd.Wait()
		_ = paCmd.Wait()
		cancel()
		return nil, fmt.Errorf("start yt-dlp: %w", err)
	}

	go func() {
		defer close(handle.done)
		defer cancel()

		stopWatcherDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = paIn.Close()
				killProcessGroup(ytCmd)
				killProcessGroup(ffCmd)
				killProcessGroup(paCmd)
			case <-stopWatcherDone:
			}
		}()

		buf := make([]byte, PCMFrameBytes48kFloat32)
		var (
			copyErr    error
			bytesTotal int64
		)
		for {
			n, rerr := io.ReadFull(ffOut, buf)
			if n > 0 {
				// Keep sample-aligned (4-byte float32 stereo pairs = 8 bytes).
				aligned := n - (n % 8)
				if aligned > 0 {
					gain := math.Float32frombits(handle.volBits.Load())
					scaleFloat32PCMInPlace(buf[:aligned], gain)
					if _, werr := paIn.Write(buf[:aligned]); werr != nil {
						copyErr = werr
						break
					}
					bytesTotal += int64(aligned)
					handle.posMs.Store((bytesTotal * 1000) / (48000 * 2 * 4))
				}
			}
			if rerr != nil {
				if rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
					copyErr = rerr
				}
				break
			}
		}

		_ = paIn.Close()
		_ = ffOut.Close()

		ytErr := ytCmd.Wait()
		ffErr := ffCmd.Wait()
		paErr := paCmd.Wait()
		close(stopWatcherDone)

		if handle.stopped.Load() || ctx.Err() != nil {
			return
		}

		var playErr error
		if bytesTotal == 0 {
			switch {
			case ytErr != nil:
				playErr = fmt.Errorf("yt-dlp failed: %w (%s)", ytErr, firstLine(ytStderr.String()))
			case ffErr != nil:
				playErr = fmt.Errorf("ffmpeg failed: %w (%s)", ffErr, firstLine(ffStderr.String()))
			case paErr != nil:
				playErr = fmt.Errorf("pacat failed: %w (%s)", paErr, firstLine(paStderr.String()))
			case copyErr != nil:
				playErr = copyErr
			default:
				playErr = fmt.Errorf("stream produced no audio data")
			}
		} else if copyErr != nil {
			playErr = copyErr
		}

		if onFinish != nil {
			onFinish(playErr == nil, playErr)
		}
	}()

	return handle, nil
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
