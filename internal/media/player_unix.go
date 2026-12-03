//go:build !windows

package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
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

	// Optional live-control hooks (populated by headless Chrome YouTube playback and tests).
	setVolFn func(percent int)
	pauseFn  func(ctx context.Context) (int64, error)
	resumeFn func(ctx context.Context) error
	seekFn   func(ctx context.Context, posMs int64) error
}

// NewLivePlaybackHandle builds a PlaybackHandle backed by live controller callbacks (e.g., Chrome CDP).
func NewLivePlaybackHandle(
	cancel context.CancelFunc,
	done chan struct{},
	initialVolume int,
	initialPosMs int64,
	setVolFn func(int),
	pauseFn func(context.Context) (int64, error),
	resumeFn func(context.Context) error,
	seekFn func(context.Context, int64) error,
) *PlaybackHandle {
	h := &PlaybackHandle{
		cancel:    cancel,
		done:      done,
		startedAt: time.Now(),
		setVolFn:  setVolFn,
		pauseFn:   pauseFn,
		resumeFn:  resumeFn,
		seekFn:    seekFn,
	}
	p := clampVolumePercent(initialVolume)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
	if initialPosMs > 0 {
		h.posMs.Store(initialPosMs)
	}
	return h
}

// SupportsLiveControl reports whether this handle supports instant in-place Pause, Resume, and Seek
// without stopping and restarting the stream.
func (h *PlaybackHandle) SupportsLiveControl() bool {
	return h != nil && h.pauseFn != nil && h.resumeFn != nil && h.seekFn != nil
}

// Pause pauses live playback in place and returns the current playback position in milliseconds.
func (h *PlaybackHandle) Pause(ctx context.Context) (int64, error) {
	if h == nil || h.pauseFn == nil {
		return 0, fmt.Errorf("live pause is not supported on this playback handle")
	}
	pos, err := h.pauseFn(ctx)
	if err == nil && pos >= 0 {
		h.posMs.Store(pos)
	}
	return pos, err
}

// Resume resumes live playback in place.
func (h *PlaybackHandle) Resume(ctx context.Context) error {
	if h == nil || h.resumeFn == nil {
		return fmt.Errorf("live resume is not supported on this playback handle")
	}
	return h.resumeFn(ctx)
}

// Seek seeks live playback in place to posMs milliseconds.
func (h *PlaybackHandle) Seek(ctx context.Context, posMs int64) error {
	if h == nil || h.seekFn == nil {
		return fmt.Errorf("live seek is not supported on this playback handle")
	}
	if posMs < 0 {
		posMs = 0
	}
	if err := h.seekFn(ctx, posMs); err != nil {
		return err
	}
	h.posMs.Store(posMs)
	return nil
}

// SetVolume updates playback gain (0-100%) live in real time.
func (h *PlaybackHandle) SetVolume(percent int) {
	if h == nil {
		return
	}
	p := clampVolumePercent(percent)
	h.volBits.Store(math.Float32bits(float32(p) / 100.0))
	if h.setVolFn != nil {
		h.setVolFn(p)
	}
}

// PositionMs returns the estimated elapsed playback position in milliseconds.
func (h *PlaybackHandle) PositionMs() int64 {
	if h == nil {
		return 0
	}
	return h.posMs.Load()
}

// Stop terminates playback cleanly and waits for the stream goroutine to exit.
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
	if h == nil {
		return nil
	}
	return h.done
}

// PulsePlayer streams YouTube and SoundCloud audio into a guild's PulseAudio null sink.
type PulsePlayer struct {
	YtDlpBin     string
	FFmpegBin    string
	PacatBin     string
	CookiesPath  string
	CookieLookup CookieLookup
	Log          *slog.Logger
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

func (p *PulsePlayer) ytDlpBin() string {
	if p != nil && strings.TrimSpace(p.YtDlpBin) != "" {
		return p.YtDlpBin
	}
	return "yt-dlp"
}

func (p *PulsePlayer) ffmpegBin() string {
	if p != nil && strings.TrimSpace(p.FFmpegBin) != "" {
		return p.FFmpegBin
	}
	return "ffmpeg"
}

func (p *PulsePlayer) pacatBin() string {
	if p != nil && strings.TrimSpace(p.PacatBin) != "" {
		return p.PacatBin
	}
	return "pacat"
}

func (p *PulsePlayer) cookiesPath() string {
	if p == nil {
		return ""
	}
	return p.CookiesPath
}

func (p *PulsePlayer) logger() *slog.Logger {
	if p != nil && p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// Start begins streaming trackURL into sinkName at initialVolume (0-100%) with loudness normalization enabled.
// onFinish is invoked when the stream completes naturally or errors (not when Stop() is called).
func (p *PulsePlayer) Start(
	parentCtx context.Context,
	sinkName string,
	trackURL string,
	initialVolume int,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	return p.StartWithOptions(parentCtx, StartOptions{
		SinkName:          sinkName,
		TrackURL:          trackURL,
		InitialVolume:     initialVolume,
		NormalizeLoudness: true,
	}, onFinish)
}

// StartWithOptions begins streaming audio into opts.SinkName.
// When opts.StreamURL is provided, it tries direct ffmpeg HTTP(S) streaming first and transparently
// falls back inside the same goroutine to yt-dlp | ffmpeg if zero audio bytes were produced.
func (p *PulsePlayer) StartWithOptions(
	parentCtx context.Context,
	opts StartOptions,
	onFinish func(naturalEOF bool, err error),
) (*PlaybackHandle, error) {
	opts.SinkName = strings.TrimSpace(opts.SinkName)
	opts.TrackURL = strings.TrimSpace(opts.TrackURL)
	opts.StreamURL = strings.TrimSpace(opts.StreamURL)
	if opts.StartPosMs < 0 {
		opts.StartPosMs = 0
	}

	if opts.SinkName == "" {
		return nil, fmt.Errorf("missing PulseAudio sink name")
	}
	if opts.TrackURL == "" && opts.StreamURL == "" {
		return nil, fmt.Errorf("missing track URL")
	}

	ctx, cancel := context.WithCancel(parentCtx)
	handle := &PlaybackHandle{
		cancel:    cancel,
		done:      make(chan struct{}),
		startedAt: time.Now(),
	}
	handle.SetVolume(opts.InitialVolume)
	handle.posMs.Store(calcPositionMs(opts.StartPosMs, 0))

	paCmd := exec.Command(
		p.pacatBin(),
		"--playback",
		"--raw",
		"--format=float32le",
		"--rate=48000",
		"--channels=2",
		"--latency-msec=120",
		"--process-time-msec=20",
		"--device="+opts.SinkName,
		"--client-name=musicbot-ext",
	)
	paCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var paStderr bytes.Buffer
	paCmd.Stderr = &paStderr

	paIn, err := paCmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pacat stdin pipe: %w", err)
	}
	if err := paCmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start pacat: %w", err)
	}

	useDirect := opts.StreamURL != ""
	var (
		ytCmd        *exec.Cmd
		ytOut        io.ReadCloser
		ytStderr     bytes.Buffer
		ytCookiesFin func()
		ffCmd        *exec.Cmd
		ffOut        io.ReadCloser
		ffStderr     bytes.Buffer
	)

	if useDirect {
		ffCmd = exec.Command(p.ffmpegBin(), buildDirectFFmpegArgs(opts)...)
		ffCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		ffCmd.Stderr = &ffStderr

		ffOut, err = ffCmd.StdoutPipe()
		if err != nil {
			_ = paIn.Close()
			killProcessGroup(paCmd)
			_ = paCmd.Wait()
			cancel()
			return nil, fmt.Errorf("ffmpeg stdout pipe: %w", err)
		}
		if err := ffCmd.Start(); err != nil {
			_ = paIn.Close()
			killProcessGroup(paCmd)
			_ = paCmd.Wait()
			cancel()
			return nil, fmt.Errorf("start ffmpeg: %w", err)
		}
	} else {
		ytCmd, ytOut, ffCmd, ffOut, ytCookiesFin, err = p.startPipeStage(ctx, opts, &ytStderr, &ffStderr)
		if err != nil {
			_ = paIn.Close()
			killProcessGroup(paCmd)
			_ = paCmd.Wait()
			cancel()
			return nil, err
		}
	}

	go func() {
		defer close(handle.done)
		defer cancel()
		if ytCookiesFin != nil {
			defer ytCookiesFin()
		}

		paWatcherDone := make(chan struct{})
		paWatcherExited := make(chan struct{})
		go func() {
			defer close(paWatcherExited)
			select {
			case <-ctx.Done():
				_ = paIn.Close()
				killProcessGroup(paCmd)
			case <-paWatcherDone:
			}
		}()

		pumpPCM := func(r io.ReadCloser) (int64, error) {
			buf := make([]byte, PCMFrameBytes48kFloat32)
			var (
				copyErr    error
				bytesTotal int64
			)
			for {
				n, rerr := io.ReadFull(r, buf)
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
						handle.posMs.Store(calcPositionMs(opts.StartPosMs, bytesTotal))
					}
				}
				if rerr != nil {
					if rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
						copyErr = rerr
					}
					break
				}
			}
			_ = r.Close()
			return bytesTotal, copyErr
		}

		var (
			bytesTotal int64
			copyErr    error
			ytErr      error
			ffErr      error
			stageErr   error
		)

		if useDirect {
			stopFFWatch := watchAndKill(ctx, ffCmd)
			bytesTotal, copyErr = pumpPCM(ffOut)
			ffErr = ffCmd.Wait()
			stopFFWatch()

			// Transparently fall back to yt-dlp | ffmpeg if direct HTTP streaming yielded zero bytes
			// (e.g. expired stream URL or HTTP 403) and playback was not stopped.
			if bytesTotal == 0 && !handle.stopped.Load() && ctx.Err() == nil && opts.TrackURL != "" {
				p.logger().Warn(
					"direct stream produced no audio; falling back to yt-dlp pipeline",
					"track_url", opts.TrackURL,
					"ffmpeg_err", ffErr,
					"ffmpeg_stderr", firstLine(ffStderr.String()),
				)
				copyErr = nil
				ffErr = nil
				ytStderr.Reset()
				ffStderr.Reset()

				fbYtCmd, fbYtOut, fbFfCmd, fbFfOut, fbCookiesFin, err := p.startPipeStage(ctx, opts, &ytStderr, &ffStderr)
				if err != nil {
					stageErr = err
				} else {
					stopFBWatch := watchAndKill(ctx, fbYtCmd, fbFfCmd)
					bytesTotal, copyErr = pumpPCM(fbFfOut)
					ffErr = fbFfCmd.Wait()
					_ = fbYtOut.Close()
					ytErr = fbYtCmd.Wait()
					stopFBWatch()
					if fbCookiesFin != nil {
						fbCookiesFin()
					}
				}
			}
		} else {
			stopPipeWatch := watchAndKill(ctx, ytCmd, ffCmd)
			bytesTotal, copyErr = pumpPCM(ffOut)
			ffErr = ffCmd.Wait()
			_ = ytOut.Close()
			ytErr = ytCmd.Wait()
			stopPipeWatch()
		}

		_ = paIn.Close()
		paErr := paCmd.Wait()
		close(paWatcherDone)
		<-paWatcherExited

		if handle.stopped.Load() || ctx.Err() != nil {
			return
		}

		var playErr error
		if stageErr != nil {
			playErr = stageErr
		} else if bytesTotal == 0 {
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

func (p *PulsePlayer) resolveCookiesFileForRun(ctx context.Context, opts StartOptions) (string, func()) {
	if p != nil && p.CookieLookup != nil && len(opts.CookieUserIDs) > 0 {
		isYT := opts.Source == SourceYouTube
		if !isYT && opts.TrackURL != "" {
			if src, _, _, err := ClassifyInput(opts.TrackURL); err == nil && src == SourceYouTube {
				isYT = true
			}
		}
		if isYT {
			if _, cookies, _, err := p.CookieLookup.LoadUserYouTubeCookies(ctx, opts.CookieUserIDs...); err == nil && len(cookies) > 0 {
				if tmpPath, cleanup, wErr := WriteTempNetscapeCookiesFile(cookies); wErr == nil && tmpPath != "" {
					return tmpPath, cleanup
				}
			}
		}
	}
	return p.cookiesPath(), func() {}
}

func (p *PulsePlayer) startPipeStage(
	ctx context.Context,
	opts StartOptions,
	ytStderr *bytes.Buffer,
	ffStderr *bytes.Buffer,
) (*exec.Cmd, io.ReadCloser, *exec.Cmd, io.ReadCloser, func(), error) {
	cookieFile, cleanupCookies := p.resolveCookiesFileForRun(ctx, opts)
	ytCmd := exec.Command(p.ytDlpBin(), buildYtDlpStreamArgs(cookieFile, opts.TrackURL)...)
	ytCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ytCmd.Stderr = ytStderr

	ffCmd := exec.Command(p.ffmpegBin(), buildPipeFFmpegArgs(opts)...)
	ffCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ffCmd.Stderr = ffStderr

	ytOut, err := ytCmd.StdoutPipe()
	if err != nil {
		cleanupCookies()
		return nil, nil, nil, nil, nil, fmt.Errorf("yt-dlp stdout pipe: %w", err)
	}
	ffCmd.Stdin = ytOut

	ffOut, err := ffCmd.StdoutPipe()
	if err != nil {
		_ = ytOut.Close()
		cleanupCookies()
		return nil, nil, nil, nil, nil, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}

	if err := ffCmd.Start(); err != nil {
		_ = ytOut.Close()
		_ = ffOut.Close()
		cleanupCookies()
		return nil, nil, nil, nil, nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	if err := ytCmd.Start(); err != nil {
		killProcessGroup(ffCmd)
		_ = ffCmd.Wait()
		_ = ytOut.Close()
		cleanupCookies()
		return nil, nil, nil, nil, nil, fmt.Errorf("start yt-dlp: %w", err)
	}

	return ytCmd, ytOut, ffCmd, ffOut, cleanupCookies, nil
}

func watchAndKill(ctx context.Context, cmds ...*exec.Cmd) func() {
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			for _, cmd := range cmds {
				killProcessGroup(cmd)
			}
		case <-done:
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
